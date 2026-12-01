package web

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"minicdn/internal/store"
)

// Tests that need a database run against a real sqld, like the store tests:
//
//	docker run -d --rm --name minicdn-cp-dev -p 18081:8080 ghcr.io/tursodatabase/libsql-server:latest
//	MINICDN_TEST_DB_URL=http://127.0.0.1:18081 go test ./internal/web

const (
	testPassword = "test-password"
	testToken    = "test-api-token"
)

var (
	sharedStore *store.Store
	sharedErr   error
	sharedOnce  sync.Once
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	dbURL := os.Getenv("MINICDN_TEST_DB_URL")
	if dbURL == "" {
		t.Skip("MINICDN_TEST_DB_URL not set")
	}
	sharedOnce.Do(func() {
		ctx := context.Background()
		sharedStore, sharedErr = store.Open(ctx, dbURL, os.Getenv("MINICDN_TEST_DB_TOKEN"))
		if sharedErr == nil {
			sharedErr = sharedStore.Migrate(ctx)
		}
	})
	if sharedErr != nil {
		t.Fatalf("open test database: %v", sharedErr)
	}
	return sharedStore
}

// testServer starts the UI and API on an httptest server.
func testServer(t *testing.T, cfg Config) (*Server, *httptest.Server) {
	t.Helper()
	return testServerWithStore(t, testStore(t), cfg, httptest.NewServer)
}

// testServerWithStore is testServer with a given store, served by start
// (httptest.NewServer or httptest.NewTLSServer).
func testServerWithStore(t *testing.T, st *store.Store, cfg Config, start func(http.Handler) *httptest.Server) (*Server, *httptest.Server) {
	t.Helper()
	if cfg.AdminPassword == "" {
		cfg.AdminPassword = testPassword
	}
	srv, err := New(context.Background(), st, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), nil)
	if err != nil {
		t.Fatal(err)
	}
	ts := start(srv)
	t.Cleanup(ts.Close)
	return srv, ts
}

// browser is a cookie-keeping client that does not follow redirects, so
// tests can assert on them.
type browser struct {
	t    *testing.T
	base string
	http *http.Client
	csrf string
}

func newBrowser(t *testing.T, ts *httptest.Server) *browser {
	jar, _ := cookiejar.New(nil)
	return &browser{
		t:    t,
		base: ts.URL,
		http: &http.Client{
			// Trusts the test certificate when ts is a TLS server.
			Transport: ts.Client().Transport,
			Jar:       jar,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

func (b *browser) do(req *http.Request) (*http.Response, string) {
	b.t.Helper()
	res, err := b.http.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res, string(body)
}

func (b *browser) get(path string) (*http.Response, string) {
	b.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, b.base+path, nil)
	return b.do(req)
}

// post submits a form, adding the CSRF token unless form sets "csrf".
func (b *browser) post(path string, form url.Values) (*http.Response, string) {
	b.t.Helper()
	if _, ok := form["csrf"]; !ok && b.csrf != "" {
		form.Set("csrf", b.csrf)
	}
	req, _ := http.NewRequest(http.MethodPost, b.base+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return b.do(req)
}

var csrfField = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// login logs in and picks up the CSRF token from a page.
func (b *browser) login() {
	b.t.Helper()
	res, _ := b.post("/login", url.Values{"password": {testPassword}})
	if res.StatusCode != http.StatusSeeOther {
		b.t.Fatalf("login: status %d, want 303", res.StatusCode)
	}
	_, body := b.get("/zones/new")
	m := csrfField.FindStringSubmatch(body)
	if m == nil {
		b.t.Fatal("no CSRF token on /zones/new")
	}
	b.csrf = m[1]
}

func itoa(id int64) string { return strconv.FormatInt(id, 10) }

// uniqueName returns a valid, unused zone name.
func uniqueName(prefix string) string {
	return fmt.Sprintf("%s-%08x", prefix, rand.Uint32())
}

// createZone stores a zone directly and deletes it when the test ends.
func createZone(t *testing.T, st *store.Store, prefix string) store.Zone {
	t.Helper()
	name := uniqueName(prefix)
	z := store.Zone{
		Name:            name,
		Hostnames:       []string{name + ".example.test", "www." + name + ".example.test"},
		OriginURL:       "https://origin.example.test",
		Enabled:         true,
		CacheEnabled:    true,
		CacheTTLSeconds: 3600,
		AutoTLS:         true,
	}
	if err := st.CreateZone(context.Background(), &z); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DeleteZone(context.Background(), z.ID) })
	return z
}

// deleteZoneByName cleans up zones created through the UI or API.
func deleteZoneByName(t *testing.T, st *store.Store, name string) {
	t.Cleanup(func() {
		zones, _ := st.ListZones(context.Background())
		for _, z := range zones {
			if z.Name == name {
				st.DeleteZone(context.Background(), z.ID)
			}
		}
	})
}
