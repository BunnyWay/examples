package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"minicdn/internal/store"
)

func TestPurgePattern(t *testing.T) {
	z := store.Zone{Hostnames: []string{"example.com", "www.example.com"}}
	tests := []struct {
		kind    store.PurgeKind
		input   string
		want    string
		wantErr string
	}{
		{store.PurgeURL, "/img/logo.png", "/img/logo.png", ""},
		{store.PurgeURL, "  /api?page=2  ", "/api?page=2", ""},
		{store.PurgeURL, "/page#section", "/page", ""},
		{store.PurgeURL, "https://www.example.com/img/logo.png", "/img/logo.png", ""},
		{store.PurgeURL, "HTTP://WWW.EXAMPLE.COM/api?page=2&x=%20", "/api?page=2&x=%20", ""},
		{store.PurgeURL, "https://example.com", "/", ""},
		{store.PurgeURL, "https://example.com:8443/a?b", "/a?b", ""},
		{store.PurgeURL, "https://example.com/a?", "/a?", ""},
		{store.PurgeURL, "www.example.com/css/site.css", "/css/site.css", ""},
		{store.PurgePrefix, "https://example.com/img/", "/img/", ""},
		{store.PurgeAll, "ignored", "", ""},
		{store.PurgeURL, "", "", "is required"},
		{store.PurgeURL, "https://evil.example.org/x", "", "evil.example.org, which is not a hostname of this zone"},
		{store.PurgeURL, "img/logo.png", "", "must start with /"},
		{store.PurgeURL, "ftp://example.com/x", "", "must start with /"},
	}
	for _, tt := range tests {
		got, err := purgePattern(z, tt.kind, tt.input)
		if tt.wantErr != "" {
			var verrs store.ValidationErrors
			if !errors.As(err, &verrs) || !strings.Contains(verrs[0].Msg, tt.wantErr) {
				t.Errorf("purgePattern(%s, %q) error = %v, want validation error containing %q", tt.kind, tt.input, err, tt.wantErr)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("purgePattern(%s, %q) = %q, %v; want %q", tt.kind, tt.input, got, err, tt.want)
		}
	}
}

func TestPurgeForm(t *testing.T) {
	st := testStore(t)
	_, ts := testServer(t, Config{})
	b := newBrowser(t, ts)
	b.login()
	z := createZone(t, st, "purge")
	path := "/zones/" + itoa(z.ID) + "/purge"

	tests := []struct {
		kind, pattern string
		wantKind      store.PurgeKind
		wantPattern   string
	}{
		{"url", "https://" + z.Hostnames[1] + "/a.css?v=2", store.PurgeURL, "/a.css?v=2"},
		{"prefix", "/img/*", store.PurgePrefix, "/img/"},
		{"all", "", store.PurgeAll, ""},
	}
	for _, tt := range tests {
		res, _ := b.post(path, url.Values{"kind": {tt.kind}, "pattern": {tt.pattern}})
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("purge %s %q: status %d", tt.kind, tt.pattern, res.StatusCode)
		}
		purges, err := st.RecentPurges(context.Background(), z.ID, 1)
		if err != nil || len(purges) != 1 {
			t.Fatalf("RecentPurges: %v, %v", purges, err)
		}
		if p := purges[0]; p.Kind != tt.wantKind || p.Pattern != tt.wantPattern {
			t.Errorf("purge %s %q stored as %s %q, want %s %q", tt.kind, tt.pattern, p.Kind, p.Pattern, tt.wantKind, tt.wantPattern)
		}
		if want := "?purged=" + itoa(purges[0].ID); !strings.Contains(res.Header.Get("Location"), want) {
			t.Errorf("Location %q lacks %q", res.Header.Get("Location"), want)
		}
	}

	// A rejected purge shows the error and keeps the input.
	res, body := b.post(path, url.Values{"kind": {"url"}, "pattern": {"https://elsewhere.example.org/x"}})
	if res.StatusCode != http.StatusUnprocessableEntity {
		t.Fatalf("invalid purge: status %d, want 422", res.StatusCode)
	}
	for _, want := range []string{"Path is on elsewhere.example.org", `value="https://elsewhere.example.org/x"`} {
		if !strings.Contains(body, want) {
			t.Errorf("response lacks %q", want)
		}
	}
}
