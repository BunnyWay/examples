package nginxconf

import (
	"regexp"
	"strings"
	"testing"

	"minicdn/internal/store"
)

func testSettings() Settings {
	return Settings{
		Dir:          "/data/conf/releases/v7",
		CacheDir:     "/data/cache",
		CacheMaxSize: "8g",
		Region:       "AMS",
		NodeID:       "node-1",
		Workers:      2,
		Resolvers:    []string{"127.0.0.11", "[2001:db8::1]:53"},
		AgentAddr:    "127.0.0.1:9180",
		LogAddr:      "127.0.0.1:5514",
		TrustedCA:    "/etc/ssl/certs/ca-certificates.crt",
	}
}

func testZone() store.Zone {
	return store.Zone{
		ID:              3,
		Name:            "shop",
		Hostnames:       []string{"shop.example.com", "www.shop.example.com"},
		OriginURL:       "http://origin.internal:8080",
		Enabled:         true,
		CacheEnabled:    true,
		CacheTTLSeconds: 300,
		CacheVersion:    5,
	}
}

func render(t *testing.T, snap store.Snapshot) map[string]string {
	t.Helper()
	files, err := Render(snap, testSettings())
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	out := make(map[string]string)
	for _, f := range files {
		out[f.Path] = string(f.Data)
	}
	return out
}

func renderZoneConf(t *testing.T, z store.Zone, certs ...string) string {
	t.Helper()
	snap := store.Snapshot{ConfigVersion: 7, Zones: []store.Zone{z}}
	for _, h := range certs {
		snap.Certificates = append(snap.Certificates, store.Certificate{Hostname: h, CertPEM: "CERT", KeyPEM: "KEY"})
	}
	return render(t, snap)[zoneFile(z.ID)]
}

func TestRenderMain(t *testing.T) {
	conf := render(t, store.Snapshot{ConfigVersion: 7})[MainFile]
	for _, want := range []string{
		"daemon off;",
		"worker_processes 2;",
		"server_tokens off;",
		`resolver 127.0.0.11 [2001:db8::1]:53 valid=30s ipv6=off;`,
		`proxy_cache_path "/data/cache" levels=1:2 keys_zone=minicdn:64m max_size=8g inactive=7d use_temp_path=off;`,
		`log_format minicdn_stats escape=json`,
		"listen 80 default_server;",
		"listen 443 ssl default_server;",
		"ssl_reject_handshake on;",
		`return 404 "unknown hostname\n";`,
		"location ^~ /.well-known/acme-challenge/",
		"proxy_pass http://127.0.0.1:9180;",
		`include "/data/conf/releases/v7/zones/*.conf";`,
	} {
		if !strings.Contains(conf, want) {
			t.Errorf("nginx.conf lacks %q", want)
		}
	}
}

func TestRenderZoneOptions(t *testing.T) {
	tests := []struct {
		name    string
		modify  func(*store.Zone)
		certs   []string
		want    []string
		notWant []string
	}{
		{
			name: "defaults",
			want: []string{
				`server_name "shop.example.com" "www.shop.example.com";`,
				"set $minicdn_zone 3;",
				"access_log syslog:server=127.0.0.1:5514,tag=minicdn,nohostname minicdn_stats;",
				`add_header X-Edge "AMS node-1" always;`,
				"add_header X-Cache $upstream_cache_status always;",
				`set $minicdn_origin "origin.internal:8080";`,
				"proxy_pass http://$minicdn_origin;",
				`proxy_set_header Host "origin.internal:8080";`,
				"proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;",
				"proxy_set_header X-Forwarded-Proto $scheme;",
				"proxy_http_version 1.1;",
				"proxy_cache minicdn;",
				`proxy_cache_key "z3v5:$request_uri";`,
				"proxy_cache_valid 200 301 302 300s;",
				"proxy_cache_valid 404 10s;",
				"proxy_cache_lock on;",
				"proxy_cache_revalidate on;",
				"location ^~ /.well-known/acme-challenge/",
			},
			notWant: []string{"listen 443", "proxy_ignore_headers", "proxy_cache_use_stale", "gzip", "return 301", "proxy_ssl"},
		},
		{
			name:    "cache disabled",
			modify:  func(z *store.Zone) { z.CacheEnabled = false },
			want:    []string{`add_header X-Cache "DISABLED" always;`},
			notWant: []string{"proxy_cache ", "proxy_cache_key"},
		},
		{
			name:    "ttl zero leaves caching to the origin",
			modify:  func(z *store.Zone) { z.CacheTTLSeconds = 0 },
			notWant: []string{"proxy_cache_valid 200"},
		},
		{
			name:   "ignore query string",
			modify: func(z *store.Zone) { z.IgnoreQueryString = true },
			want:   []string{`proxy_cache_key "z3v5:$minicdn_path";`},
		},
		{
			name:   "override origin ttl",
			modify: func(z *store.Zone) { z.OverrideOriginTTL = true },
			want:   []string{"proxy_ignore_headers Cache-Control Expires X-Accel-Expires;"},
		},
		{
			name:   "serve stale",
			modify: func(z *store.Zone) { z.ServeStale = true },
			want: []string{
				"proxy_cache_use_stale error timeout updating http_500 http_502 http_503 http_504;",
				"proxy_cache_background_update on;",
			},
		},
		{
			name:   "compression",
			modify: func(z *store.Zone) { z.Compression = true },
			want:   []string{"gzip on;", "gzip_vary on;", "gzip_proxied any;", `proxy_set_header Accept-Encoding "";`},
		},
		{
			name: "custom headers",
			modify: func(z *store.Zone) {
				z.ResponseHeaders = []store.Header{{Name: "X-Frame-Options", Value: "DENY"}, {Name: "Cache-Tag", Value: "a, b"}}
			},
			want: []string{`add_header "X-Frame-Options" "DENY" always;`, `add_header "Cache-Tag" "a, b" always;`},
		},
		{
			name:   "origin host override",
			modify: func(z *store.Zone) { z.OriginHost = "www.origin.example" },
			want:   []string{`proxy_set_header Host "www.origin.example";`},
		},
		{
			name:   "https origin",
			modify: func(z *store.Zone) { z.OriginURL = "https://origin.example:8443" },
			want: []string{
				"proxy_pass https://$minicdn_origin;",
				"proxy_ssl_server_name on;",
				`proxy_ssl_name "origin.example";`,
				"proxy_ssl_verify on;",
			},
		},
		{
			name:   "ipv6 origin",
			modify: func(z *store.Zone) { z.OriginURL = "http://[2001:db8::5]:8080" },
			want:   []string{`set $minicdn_origin "[2001:db8::5]:8080";`},
		},
		{
			name:  "certificate adds an https server per hostname",
			certs: []string{"shop.example.com"},
			want: []string{
				"listen 443 ssl;",
				"http2 on;",
				`ssl_certificate "/data/conf/releases/v7/certs/shop.example.com.crt";`,
				`ssl_certificate_key "/data/conf/releases/v7/certs/shop.example.com.key";`,
			},
			notWant: []string{"return 301", "www.shop.example.com.crt"},
		},
		{
			name:   "force https redirects only hostnames with a certificate",
			modify: func(z *store.Zone) { z.ForceHTTPS = true },
			certs:  []string{"shop.example.com"},
			want: []string{
				// The hostname without a certificate is still proxied over HTTP.
				"listen 80;\n    server_name \"www.shop.example.com\";",
				"listen 80;\n    server_name \"shop.example.com\";",
				"return 301 https://$host$request_uri;",
			},
		},
		{
			name:    "force https without any certificate does not redirect",
			modify:  func(z *store.Zone) { z.ForceHTTPS = true },
			notWant: []string{"return 301", "listen 443"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			z := testZone()
			if tt.modify != nil {
				tt.modify(&z)
			}
			conf := renderZoneConf(t, z, tt.certs...)
			for _, want := range tt.want {
				if !strings.Contains(conf, want) {
					t.Errorf("zone config lacks %q\n%s", want, conf)
				}
			}
			for _, bad := range tt.notWant {
				if strings.Contains(conf, bad) {
					t.Errorf("zone config contains %q\n%s", bad, conf)
				}
			}
		})
	}
}

// Every location in a zone must leave add_header to the server level, or it
// would silently drop X-Cache, X-Edge and the custom headers.
func TestNoAddHeaderInLocations(t *testing.T) {
	z := testZone()
	z.ForceHTTPS = true
	z.ResponseHeaders = []store.Header{{Name: "X-A", Value: "1"}}
	conf := renderZoneConf(t, z, "shop.example.com")
	depth := 0
	for _, line := range strings.Split(conf, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "add_header") && depth != 1 {
			t.Errorf("add_header at depth %d: %s", depth, line)
		}
		depth += strings.Count(line, "{") - strings.Count(line, "}")
	}
}

func TestRenderCertificateFiles(t *testing.T) {
	z := testZone()
	snap := store.Snapshot{
		Zones: []store.Zone{z},
		Certificates: []store.Certificate{
			{Hostname: "shop.example.com", CertPEM: "CERT", KeyPEM: "KEY"},
			{Hostname: "other.example.com", CertPEM: "X", KeyPEM: "Y"}, // not in any zone
		},
	}
	files, err := Render(snap, testSettings())
	if err != nil {
		t.Fatal(err)
	}
	modes := make(map[string]uint32)
	for _, f := range files {
		modes[f.Path] = f.Mode
	}
	if modes["certs/shop.example.com.key"] != 0o600 {
		t.Errorf("key mode = %o, want 600", modes["certs/shop.example.com.key"])
	}
	if modes["certs/shop.example.com.crt"] == 0 {
		t.Error("certificate file missing")
	}
	if _, ok := modes["certs/other.example.com.crt"]; ok {
		t.Error("certificate of a hostname outside every zone was written")
	}
}

func TestRenderRejectsHostileInput(t *testing.T) {
	hostile := []string{`a"b`, `a\b`, "a$b", "a;b", "a{b", "a}b", "a\nb", "a\rb", "a\x00b", "a\tb", "é"}
	for _, v := range hostile {
		cases := map[string]func(*store.Zone, *Settings){
			"header value": func(z *store.Zone, _ *Settings) { z.ResponseHeaders = []store.Header{{Name: "X-A", Value: v}} },
			"header name":  func(z *store.Zone, _ *Settings) { z.ResponseHeaders = []store.Header{{Name: v, Value: "x"}} },
			"hostname":     func(z *store.Zone, _ *Settings) { z.Hostnames = []string{"ok.example.com", v} },
			"origin host":  func(z *store.Zone, _ *Settings) { z.OriginHost = v },
			"origin url":   func(z *store.Zone, _ *Settings) { z.OriginURL = "http://" + v },
			"zone name":    func(z *store.Zone, _ *Settings) { z.Name = v },
			"region":       func(_ *store.Zone, s *Settings) { s.Region = v },
			"node id":      func(_ *store.Zone, s *Settings) { s.NodeID = v },
			"cache dir":    func(_ *store.Zone, s *Settings) { s.CacheDir = "/data/" + v },
			"release dir":  func(_ *store.Zone, s *Settings) { s.Dir = "/data/" + v },
			"resolver":     func(_ *store.Zone, s *Settings) { s.Resolvers = []string{v} },
			"cache size":   func(_ *store.Zone, s *Settings) { s.CacheMaxSize = "8g" + v },
		}
		for name, modify := range cases {
			z, s := testZone(), testSettings()
			modify(&z, &s)
			_, err := Render(store.Snapshot{Zones: []store.Zone{z}}, s)
			if err == nil {
				t.Errorf("%s %q: Render accepted it", name, v)
			}
		}
	}

	// Values that are valid strings but would change nginx semantics.
	for name, modify := range map[string]func(*store.Zone){
		"regex server name":    func(z *store.Zone) { z.Hostnames = []string{"~^.*$"} },
		"wildcard server name": func(z *store.Zone) { z.Hostnames = []string{"*.example.com"} },
		"path in hostname":     func(z *store.Zone) { z.Hostnames = []string{"../../etc/passwd"} },
		"origin with path":     func(z *store.Zone) { z.OriginURL = "http://origin.example/x" },
		"origin scheme":        func(z *store.Zone) { z.OriginURL = "file:///etc/passwd" },
		"bare ipv6 origin":     func(z *store.Zone) { z.OriginHost = "2001:db8::1" },
	} {
		z := testZone()
		modify(&z)
		if _, err := Render(store.Snapshot{Zones: []store.Zone{z}}, testSettings()); err == nil {
			t.Errorf("%s: Render accepted it", name)
		}
	}
}

// The proxy_cache_key the renderer writes, with nginx's variables
// substituted, must equal what CacheKey computes for the purger.
func TestCacheKeyMatchesRenderedConfig(t *testing.T) {
	keyRe := regexp.MustCompile(`proxy_cache_key "([^"]*)";`)
	requestURIs := []string{"/", "/a/b.css", "/a?x=1&y=2", "/%7Euser/?q=a%20b", "/p?"}
	for _, ignoreQuery := range []bool{false, true} {
		z := testZone()
		z.IgnoreQueryString = ignoreQuery
		m := keyRe.FindStringSubmatch(renderZoneConf(t, z))
		if m == nil {
			t.Fatal("no proxy_cache_key in config")
		}
		for _, uri := range requestURIs {
			path, _, _ := strings.Cut(uri, "?") // what the $minicdn_path map yields
			nginxKey := strings.NewReplacer("$request_uri", uri, "$minicdn_path", path).Replace(m[1])
			if got := CacheKey(z.ID, z.CacheVersion, ignoreQuery, uri); got != nginxKey {
				t.Errorf("ignoreQuery=%v %q: CacheKey = %q, nginx key = %q", ignoreQuery, uri, got, nginxKey)
			}
		}
	}
}

func TestCacheFile(t *testing.T) {
	// levels=1:2 means: last hex digit / the two digits before it / full hash.
	// (A real nginx cache file is the oracle in the edge package's nginx test.)
	got := CacheFile("/data/cache", "z1v1:/hello")
	re := regexp.MustCompile(`^/data/cache/([0-9a-f])/([0-9a-f]{2})/([0-9a-f]{32})$`)
	m := re.FindStringSubmatch(got)
	if m == nil {
		t.Fatalf("CacheFile = %q", got)
	}
	if m[3][31:] != m[1] || m[3][29:31] != m[2] {
		t.Errorf("CacheFile = %q: directories do not match the hash", got)
	}
}

func TestValidSize(t *testing.T) {
	for s, want := range map[string]bool{"8g": true, "512m": true, "1024": true, "10K": true, "": false, "8gb": false, "1.5g": false, "-1g": false} {
		if ValidSize(s) != want {
			t.Errorf("ValidSize(%q) = %v", s, !want)
		}
	}
}
