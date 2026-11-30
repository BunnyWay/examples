package web

import (
	"context"
	"errors"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"minicdn/internal/store"
)

func zoneValues(name string, hostnames ...string) url.Values {
	return url.Values{
		"name":          {name},
		"hostnames":     {strings.Join(hostnames, "\n")},
		"origin_url":    {"https://origin.example.test/"},
		"ttl":           {"1h"},
		"enabled":       {"on"},
		"cache_enabled": {"on"},
		"auto_tls":      {"on"},
		"header_name":   {"X-Test", ""},
		"header_value":  {"yes", ""},
	}
}

func TestZoneFormLifecycle(t *testing.T) {
	st := testStore(t)
	_, ts := testServer(t, Config{AnycastIP: "203.0.113.9"})
	b := newBrowser(t, ts)
	b.login()
	ctx := context.Background()

	name := uniqueName("form")
	deleteZoneByName(t, st, name)
	host := name + ".example.test"

	// Create.
	res, _ := b.post("/zones", zoneValues(name, host, "  WWW."+host+"  "))
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("create: status %d, want 303", res.StatusCode)
	}
	loc := res.Header.Get("Location")
	if !strings.HasSuffix(loc, "?created") {
		t.Fatalf("create: Location %q", loc)
	}
	zonePath := strings.TrimSuffix(loc, "?created")

	zones, _ := st.ListZones(ctx)
	var z store.Zone
	for _, zz := range zones {
		if zz.Name == name {
			z = zz
		}
	}
	if z.ID == 0 {
		t.Fatal("zone not stored")
	}
	if z.OriginURL != "https://origin.example.test" || z.CacheTTLSeconds != 3600 || len(z.Hostnames) != 2 {
		t.Errorf("stored zone = %+v", z)
	}
	if len(z.ResponseHeaders) != 1 || z.ResponseHeaders[0] != (store.Header{Name: "X-Test", Value: "yes"}) {
		t.Errorf("headers = %+v, want one X-Test header (blank rows dropped)", z.ResponseHeaders)
	}
	if z.ServeStale || z.Compression {
		t.Error("unchecked boxes were stored as true")
	}

	// The zone page shows DNS instructions and the test command.
	res, body := b.get(loc)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("zone page: status %d", res.StatusCode)
	}
	for _, want := range []string{"Zone created.", "curl -sI --resolve " + host + ":80:203.0.113.9 http://" + host + "/", "A 203.0.113.9"} {
		if !strings.Contains(body, want) {
			t.Errorf("zone page lacks %q", want)
		}
	}

	// Edit: the form shows the TTL the way it was typed.
	_, body = b.get(zonePath + "/edit")
	if !strings.Contains(body, `name="ttl" class="mono" value="1h"`) {
		t.Error("edit form does not show the TTL as 1h")
	}
	v := zoneValues(name, host)
	v.Set("ttl", "7d")
	v.Set("serve_stale", "on")
	if res, _ := b.post(zonePath, v); res.StatusCode != http.StatusSeeOther {
		t.Fatalf("update: status %d", res.StatusCode)
	}
	z, _ = st.GetZone(ctx, z.ID)
	if z.CacheTTLSeconds != 7*86400 || !z.ServeStale || len(z.Hostnames) != 1 {
		t.Errorf("after update: ttl=%d serve_stale=%v hostnames=%v", z.CacheTTLSeconds, z.ServeStale, z.Hostnames)
	}

	// Disable and enable.
	b.post(zonePath+"/enabled", url.Values{"enabled": {"false"}})
	if z, _ = st.GetZone(ctx, z.ID); z.Enabled {
		t.Error("zone still enabled")
	}
	b.post(zonePath+"/enabled", url.Values{"enabled": {"true"}})
	if z, _ = st.GetZone(ctx, z.ID); !z.Enabled {
		t.Error("zone not enabled again")
	}

	// Delete needs the name typed.
	res, body = b.post(zonePath+"/delete", url.Values{"confirm": {"wrong"}})
	if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "Type the zone name exactly") {
		t.Errorf("delete with wrong name: status %d", res.StatusCode)
	}
	if _, err := st.GetZone(ctx, z.ID); err != nil {
		t.Fatal("zone deleted without confirmation")
	}
	res, _ = b.post(zonePath+"/delete", url.Values{"confirm": {name}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("delete: status %d", res.StatusCode)
	}
	if _, err := st.GetZone(ctx, z.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("after delete: %v, want ErrNotFound", err)
	}
	if res, _ := b.get(zonePath); res.StatusCode != http.StatusNotFound {
		t.Errorf("deleted zone page: status %d, want 404", res.StatusCode)
	}
}

func TestZoneFormValidation(t *testing.T) {
	testStore(t)
	_, ts := testServer(t, Config{})
	b := newBrowser(t, ts)
	b.login()

	v := url.Values{
		"name":       {"Not A Slug"},
		"hostnames":  {"192.0.2.1\nok.example.test"},
		"origin_url": {"ftp://origin.example.test"},
		"ttl":        {"1 week"},
	}
	res, body := b.post("/zones", v)
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422", res.StatusCode)
	}
	body = html.UnescapeString(body)
	for _, want := range []string{
		"Nothing was saved.",
		`value="Not A Slug"`,         // input preserved
		"192.0.2.1\nok.example.test", // textarea preserved
		`value="ftp://origin.example.test"`,
		`value="1 week"`,
		"Name must be 1-40 characters",
		"IP addresses are not allowed",
		"Origin URL must start with http:// or https://.",
		"Default TTL must be a number of seconds",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("response lacks %q", want)
		}
	}
}

func TestZoneFormConflict(t *testing.T) {
	st := testStore(t)
	_, ts := testServer(t, Config{})
	b := newBrowser(t, ts)
	b.login()
	existing := createZone(t, st, "taken")

	name := uniqueName("conflict")
	deleteZoneByName(t, st, name)
	res, body := b.post("/zones", zoneValues(name, existing.Hostnames[0]))
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("status %d, want 422", res.StatusCode)
	}
	want := existing.Hostnames[0] + " is already used by zone &#34;" + existing.Name + "&#34;."
	if !strings.Contains(body, want) {
		t.Errorf("response lacks %q", want)
	}

	// Same zone name.
	res, body = b.post("/zones", zoneValues(existing.Name, name+".example.test"))
	if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(body, "is already taken") {
		t.Errorf("duplicate name: status %d", res.StatusCode)
	}
}

func TestRetryTLS(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	srv, ts := testServer(t, Config{ACMEEnabled: true})
	woken := 0
	srv.wakeACME = func() { woken++ }
	b := newBrowser(t, ts)
	b.login()

	z := createZone(t, st, "retry")
	host := z.Hostnames[0]
	for range 3 {
		if err := st.MarkCertificateFailed(ctx, host, "boom", time.Now().Add(6*time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	_, body := b.get("/zones/" + itoa(z.ID))
	if !strings.Contains(body, "Retry now") || !strings.Contains(body, "boom") {
		t.Error("zone page does not show the failure and a retry button")
	}

	res, _ := b.post("/zones/"+itoa(z.ID)+"/tls/retry", url.Values{"hostname": {host}})
	if res.StatusCode != http.StatusSeeOther {
		t.Fatalf("status %d", res.StatusCode)
	}
	c, _ := st.GetCertificate(ctx, host)
	if c.Attempts != 0 || !c.NextAttemptAt.IsZero() || woken != 1 {
		t.Errorf("after retry: attempts=%d next=%v woken=%d; want 0, zero, 1", c.Attempts, c.NextAttemptAt, woken)
	}

	// A hostname of another zone is refused.
	if res, _ := b.post("/zones/"+itoa(z.ID)+"/tls/retry", url.Values{"hostname": {"other.example.test"}}); res.StatusCode != http.StatusBadRequest {
		t.Errorf("foreign hostname: status %d, want 400", res.StatusCode)
	}
}

func TestZoneSaveWakesWorker(t *testing.T) {
	st := testStore(t)
	srv, ts := testServer(t, Config{ACMEEnabled: true, APIToken: testToken})
	woken := 0
	srv.wakeACME = func() { woken++ }
	b := newBrowser(t, ts)
	b.login()

	name := uniqueName("wake")
	deleteZoneByName(t, st, name)
	host := name + ".example.test"
	res, _ := b.post("/zones", zoneValues(name, host))
	zonePath := strings.TrimSuffix(res.Header.Get("Location"), "?created")

	steps := []struct {
		what   string
		save   func()
		wantUp int
	}{
		{"create with auto TLS", func() {}, 1},
		{"edit without hostname change", func() {
			v := zoneValues(name, host)
			v.Set("ttl", "2h")
			b.post(zonePath, v)
		}, 1},
		{"add a hostname", func() { b.post(zonePath, zoneValues(name, host, "www."+host)) }, 2},
		{"disable", func() { b.post(zonePath+"/enabled", url.Values{"enabled": {"false"}}) }, 2},
		{"enable", func() { b.post(zonePath+"/enabled", url.Values{"enabled": {"true"}}) }, 3},
		{"API: unrelated field", func() {
			apiClient{t, ts.URL, testToken}.call("PUT", "/zones/"+strings.TrimPrefix(zonePath, "/zones/"), `{"serve_stale":true}`, nil)
		}, 3},
		{"API: new hostnames", func() {
			apiClient{t, ts.URL, testToken}.call("PUT", "/zones/"+strings.TrimPrefix(zonePath, "/zones/"), `{"hostnames":["`+host+`"]}`, nil)
		}, 4},
	}
	for _, step := range steps {
		step.save()
		if woken != step.wantUp {
			t.Errorf("after %s: worker woken %d times, want %d", step.what, woken, step.wantUp)
		}
	}
}

// A zone cannot claim the admin hostname, through the UI or the API, when
// created or when edited.
func TestZoneCannotClaimAdminHostname(t *testing.T) {
	testStore(t)
	ctx := context.Background()
	st, err := store.Open(ctx, os.Getenv("MINICDN_TEST_DB_URL"), os.Getenv("MINICDN_TEST_DB_TOKEN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	admin := uniqueName("admin") + ".example.test"
	st.SetAdminHostname(admin)
	_, ts := testServerWithStore(t, st, Config{APIToken: testToken}, httptest.NewServer)
	b := newBrowser(t, ts)
	b.login()
	api := apiClient{t, ts.URL, testToken}
	want := admin + " is the hostname of the admin UI (ADMIN_HOSTNAME) and cannot be used by a zone"

	name := uniqueName("claim")
	deleteZoneByName(t, st, name)
	res, body := b.post("/zones", zoneValues(name, "OK."+name+".example.test", strings.ToUpper(admin)))
	if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(html.UnescapeString(body), want+".") {
		t.Errorf("UI create: status %d, want 422 and %q", res.StatusCode, want)
	}

	var e errorBody
	code := api.call("POST", "/zones", `{"name":"`+name+`","origin_url":"https://origin.example.test","hostnames":["`+admin+`"]}`, &e)
	if code != http.StatusUnprocessableEntity || len(e.Error.Fields) != 1 ||
		e.Error.Fields[0].Field != "hostnames" || e.Error.Fields[0].Message != want {
		t.Errorf("API create: %d %+v", code, e.Error)
	}

	z := createZone(t, st, "claim")
	res, body = b.post("/zones/"+itoa(z.ID), zoneValues(z.Name, z.Hostnames[0], admin))
	if res.StatusCode != http.StatusUnprocessableEntity || !strings.Contains(html.UnescapeString(body), want+".") {
		t.Errorf("UI update: status %d, want 422 and %q", res.StatusCode, want)
	}
	e = errorBody{}
	code = api.call("PUT", "/zones/"+itoa(z.ID), `{"hostnames":["`+admin+`"]}`, &e)
	if code != http.StatusUnprocessableEntity || len(e.Error.Fields) != 1 || e.Error.Fields[0].Message != want {
		t.Errorf("API update: %d %+v", code, e.Error)
	}
	if got, _ := st.GetZone(ctx, z.ID); slices.Contains(got.Hostnames, admin) {
		t.Error("the admin hostname was stored on the zone")
	}
}
