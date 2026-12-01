package web

import (
	"crypto/tls"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestUnauthenticatedAccess(t *testing.T) {
	_, ts := testServer(t, Config{})
	b := newBrowser(t, ts)

	tests := []struct {
		method, path string
		want         int
		location     string
	}{
		{"GET", "/", http.StatusSeeOther, "/login?next=%2F"},
		{"GET", "/zones?x=1", http.StatusSeeOther, "/login?next=%2Fzones%3Fx%3D1"},
		{"GET", "/nodes", http.StatusSeeOther, "/login?next=%2Fnodes"},
		{"GET", "/live/nodes", http.StatusUnauthorized, ""},
		{"POST", "/zones", http.StatusSeeOther, "/login?next=%2F"},
		{"GET", "/login", http.StatusOK, ""},
		{"GET", "/healthz", http.StatusOK, ""},
		{"GET", "/static/style.css", http.StatusOK, ""},
	}
	for _, tt := range tests {
		var res *http.Response
		if tt.method == "POST" {
			res, _ = b.post(tt.path, url.Values{})
		} else {
			res, _ = b.get(tt.path)
		}
		if res.StatusCode != tt.want {
			t.Errorf("%s %s: status %d, want %d", tt.method, tt.path, res.StatusCode, tt.want)
		}
		if loc := res.Header.Get("Location"); loc != tt.location {
			t.Errorf("%s %s: Location %q, want %q", tt.method, tt.path, loc, tt.location)
		}
	}
}

func TestLogin(t *testing.T) {
	_, ts := testServer(t, Config{})

	t.Run("wrong password", func(t *testing.T) {
		b := newBrowser(t, ts)
		res, body := b.post("/login", url.Values{"password": {"nope"}})
		if res.StatusCode != http.StatusUnauthorized {
			t.Errorf("status %d, want 401", res.StatusCode)
		}
		if len(res.Cookies()) != 0 {
			t.Error("a cookie was set after a failed login")
		}
		if !strings.Contains(body, "Wrong password.") {
			t.Error("error message missing")
		}
	})

	t.Run("redirects to next", func(t *testing.T) {
		b := newBrowser(t, ts)
		res, _ := b.post("/login", url.Values{"password": {testPassword}, "next": {"/nodes"}})
		if loc := res.Header.Get("Location"); loc != "/nodes" {
			t.Errorf("Location %q, want /nodes", loc)
		}
		c := res.Cookies()[0]
		if !c.HttpOnly || c.SameSite != http.SameSiteLaxMode || c.Secure {
			t.Errorf("cookie flags: HttpOnly=%v SameSite=%v Secure=%v; want true, Lax, false over plain HTTP",
				c.HttpOnly, c.SameSite, c.Secure)
		}
		res, _ = b.get("/nodes")
		if res.StatusCode != http.StatusOK {
			t.Errorf("after login: status %d, want 200", res.StatusCode)
		}
	})

	t.Run("X-Forwarded-Proto is ignored", func(t *testing.T) {
		b := newBrowser(t, ts)
		req, _ := http.NewRequest("POST", ts.URL+"/login", strings.NewReader("password="+testPassword))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("X-Forwarded-Proto", "https")
		res, _ := b.do(req)
		if c := res.Cookies(); len(c) == 0 || c[0].Secure {
			t.Error("want a non-Secure cookie: the request came over plain HTTP, whatever the header says")
		}
		if res.Header.Get("Strict-Transport-Security") != "" {
			t.Error("HSTS sent over plain HTTP")
		}
	})

	t.Run("secure cookie over TLS", func(t *testing.T) {
		_, tlsServer := testServerWithStore(t, testStore(t), Config{}, httptest.NewTLSServer)
		b := newBrowser(t, tlsServer)
		res, _ := b.post("/login", url.Values{"password": {testPassword}})
		if c := res.Cookies(); len(c) == 0 || !c[0].Secure {
			t.Error("cookie not Secure although the request arrived over HTTPS")
		}
		if res.Header.Get("Strict-Transport-Security") == "" {
			t.Error("no HSTS header over HTTPS")
		}
	})

	t.Run("logout", func(t *testing.T) {
		b := newBrowser(t, ts)
		b.login()
		res, _ := b.post("/logout", url.Values{})
		if res.StatusCode != http.StatusSeeOther {
			t.Fatalf("logout: status %d", res.StatusCode)
		}
		if res, _ := b.get("/zones"); res.StatusCode != http.StatusSeeOther {
			t.Errorf("after logout: status %d, want a redirect to login", res.StatusCode)
		}
	})
}

func TestLoginThrottling(t *testing.T) {
	srv, ts := testServer(t, Config{})
	b := newBrowser(t, ts)
	for i := range loginMaxFailures {
		if res, _ := b.post("/login", url.Values{"password": {"wrong"}}); res.StatusCode != http.StatusUnauthorized {
			t.Fatalf("attempt %d: status %d, want 401", i+1, res.StatusCode)
		}
	}
	// Even the right password is refused now.
	res, body := b.post("/login", url.Values{"password": {testPassword}})
	if res.StatusCode != http.StatusTooManyRequests || len(res.Cookies()) != 0 {
		t.Fatalf("after %d failures: status %d, want 429 and no cookie", loginMaxFailures, res.StatusCode)
	}
	if !strings.Contains(body, "Too many failed attempts") {
		t.Error("throttle message missing")
	}

	// A made-up X-Forwarded-For does not get the client a fresh count.
	req, _ := http.NewRequest("POST", ts.URL+"/login", strings.NewReader("password="+testPassword))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Forwarded-For", "198.51.100.99")
	if res, _ := b.do(req); res.StatusCode != http.StatusTooManyRequests {
		t.Errorf("with a forged X-Forwarded-For: status %d, want 429", res.StatusCode)
	}

	// A client at another address is not affected. Every test client
	// connects from 127.0.0.1, so this one is served directly.
	rec := httptest.NewRecorder()
	other := httptest.NewRequest("POST", "/login", strings.NewReader("password="+testPassword))
	other.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	other.RemoteAddr = "192.0.2.50:40000"
	srv.ServeHTTP(rec, other)
	if rec.Code != http.StatusSeeOther {
		t.Errorf("another client: status %d, want 303", rec.Code)
	}
}

func TestSessionCookieTampering(t *testing.T) {
	srv, ts := testServer(t, Config{})
	secret, err := testStore(t).GetMeta(t.Context(), "session_secret")
	if err != nil {
		t.Fatal(err)
	}
	value, _ := srv.sessions.issue(time.Now())
	expiry, rest, _ := strings.Cut(value, ".")

	tests := map[string]string{
		"valid":            value,
		"altered expiry":   "9999999999." + rest,
		"altered sig":      value[:len(value)-2] + "xx",
		"no signature":     expiry + "." + strings.Split(rest, ".")[0],
		"garbage":          "hello",
		"other password":   mustIssue(newSessions(secret, "other-password")),
		"expired (signed)": expiredCookie(srv.sessions),
	}
	for name, cookie := range tests {
		t.Run(name, func(t *testing.T) {
			req, _ := http.NewRequest("GET", ts.URL+"/zones", nil)
			req.AddCookie(&http.Cookie{Name: sessionCookie, Value: cookie})
			res, _ := newBrowser(t, ts).do(req)
			want := http.StatusSeeOther
			if name == "valid" {
				want = http.StatusOK
			}
			if res.StatusCode != want {
				t.Errorf("status %d, want %d", res.StatusCode, want)
			}
		})
	}
}

func mustIssue(s *sessions) string {
	v, _ := s.issue(time.Now())
	return v
}

func expiredCookie(s *sessions) string {
	v, _ := s.issue(time.Now().Add(-sessionLifetime - time.Minute))
	return v
}

func TestCSRF(t *testing.T) {
	st := testStore(t)
	_, ts := testServer(t, Config{})
	z := createZone(t, st, "csrf")
	b := newBrowser(t, ts)
	b.login()

	// Another session's token must not work either.
	other := newBrowser(t, ts)
	other.login()

	path := "/zones/" + itoa(z.ID) + "/purge"
	for name, token := range map[string]string{"missing": "", "wrong": "abc", "other session": other.csrf} {
		res, _ := b.post(path, url.Values{"csrf": {token}, "kind": {"all"}})
		if res.StatusCode != http.StatusForbidden {
			t.Errorf("%s token: status %d, want 403", name, res.StatusCode)
		}
	}
	if res, _ := b.post(path, url.Values{"kind": {"all"}}); res.StatusCode != http.StatusSeeOther {
		t.Errorf("valid token: status %d, want 303", res.StatusCode)
	}
}

func TestSecurityHeaders(t *testing.T) {
	_, ts := testServer(t, Config{})
	res, _ := newBrowser(t, ts).get("/login")
	for header, want := range map[string]string{
		"X-Content-Type-Options": "nosniff",
		"X-Frame-Options":        "DENY",
		"Referrer-Policy":        "same-origin",
		"Cache-Control":          "no-store",
	} {
		if got := res.Header.Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	csp := res.Header.Get("Content-Security-Policy")
	for _, directive := range []string{"default-src 'none'", "script-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(csp, directive) {
			t.Errorf("CSP %q lacks %q", csp, directive)
		}
	}
}

func TestSafeNext(t *testing.T) {
	tests := map[string]string{
		"/zones/1":           "/zones/1",
		"":                   "/",
		"https://evil.test/": "/",
		"//evil.test/":       "/",
		"/\\evil.test":       "/",
		"zones":              "/",
	}
	for in, want := range tests {
		if got := safeNext(in); got != want {
			t.Errorf("safeNext(%q) = %q, want %q", in, got, want)
		}
	}
}

// Nothing sits in front of the admin server, so forwarded headers come
// from the client and must not change who it is or how it connected.
func TestClientIP(t *testing.T) {
	tests := []struct {
		xff, remote, want string
	}{
		{"", "192.0.2.1:5555", "192.0.2.1"},
		{"198.51.100.7", "192.0.2.1:5555", "192.0.2.1"},
		{"1.1.1.1, 198.51.100.7", "192.0.2.1:5555", "192.0.2.1"},
		{"", "[2001:db8::1]:443", "2001:db8::1"},
	}
	for _, tt := range tests {
		r, _ := http.NewRequest("GET", "/", nil)
		r.RemoteAddr = tt.remote
		if tt.xff != "" {
			r.Header.Set("X-Forwarded-For", tt.xff)
		}
		if got := clientIP(r); got != tt.want {
			t.Errorf("clientIP(xff=%q, remote=%q) = %q, want %q", tt.xff, tt.remote, got, tt.want)
		}
	}
}

func TestIsHTTPS(t *testing.T) {
	r, _ := http.NewRequest("GET", "/", nil)
	r.Header.Set("X-Forwarded-Proto", "https")
	if isHTTPS(r) {
		t.Error("isHTTPS trusts X-Forwarded-Proto on a plain connection")
	}
	r.TLS = &tls.ConnectionState{}
	r.Header.Set("X-Forwarded-Proto", "http")
	if !isHTTPS(r) {
		t.Error("isHTTPS is false on a TLS connection")
	}
}
