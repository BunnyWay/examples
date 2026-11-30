package store

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

func validZone() Zone {
	return Zone{
		Name:            "blog",
		Hostnames:       []string{"cdn.example.com"},
		OriginURL:       "https://origin.example.com",
		CacheTTLSeconds: 60,
	}
}

func TestValidateNormalizes(t *testing.T) {
	z := Zone{
		Name:            "  My-Blog ",
		Hostnames:       []string{" CDN.Example.com ", "", "www.example.com"},
		OriginURL:       " HTTPS://Origin.Example.com:8443/ ",
		OriginHost:      " Origin.Example.com ",
		ResponseHeaders: []Header{{Name: " X-Frame-Options ", Value: " DENY "}},
	}
	if err := z.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	want := Zone{
		Name:            "my-blog",
		Hostnames:       []string{"cdn.example.com", "www.example.com"},
		OriginURL:       "https://origin.example.com:8443",
		OriginHost:      "origin.example.com",
		ResponseHeaders: []Header{{Name: "X-Frame-Options", Value: "DENY"}},
	}
	if z.Name != want.Name || !slices.Equal(z.Hostnames, want.Hostnames) ||
		z.OriginURL != want.OriginURL || z.OriginHost != want.OriginHost ||
		!slices.Equal(z.ResponseHeaders, want.ResponseHeaders) {
		t.Errorf("normalized zone = %+v\nwant %+v", z, want)
	}
}

func TestValidateAccepts(t *testing.T) {
	tests := []struct {
		name   string
		modify func(*Zone)
	}{
		{"http origin", func(z *Zone) { z.OriginURL = "http://origin.example.com" }},
		{"origin with port", func(z *Zone) { z.OriginURL = "http://origin.example.com:8080" }},
		{"ipv4 origin", func(z *Zone) { z.OriginURL = "http://203.0.113.10:8080" }},
		{"ipv6 origin", func(z *Zone) { z.OriginURL = "http://[2001:db8::1]:8080" }},
		{"single-label origin", func(z *Zone) { z.OriginURL = "http://backend:3000" }},
		{"origin host with port", func(z *Zone) { z.OriginHost = "www.example.com:443" }},
		{"ttl zero", func(z *Zone) { z.CacheTTLSeconds = 0 }},
		{"ttl one year", func(z *Zone) { z.CacheTTLSeconds = 31536000 }},
		{"punycode hostname", func(z *Zone) { z.Hostnames = []string{"xn--bcher-kva.example"} }},
		{"20 hostnames", func(z *Zone) { z.Hostnames = hostnames(20) }},
		{"name of 40 chars", func(z *Zone) { z.Name = strings.Repeat("a", 40) }},
		{"cache-control header", func(z *Zone) {
			z.ResponseHeaders = []Header{{Name: "Cache-Control", Value: "public, max-age=60"}}
		}},
		{"csp header", func(z *Zone) {
			z.ResponseHeaders = []Header{{Name: "Content-Security-Policy", Value: "default-src 'self' https://cdn.example.com"}}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			z := validZone()
			tt.modify(&z)
			if err := z.Validate(); err != nil {
				t.Errorf("Validate: %v", err)
			}
		})
	}
}

func TestValidateRejects(t *testing.T) {
	tests := []struct {
		name   string
		field  string
		modify func(*Zone)
	}{
		{"empty name", "name", func(z *Zone) { z.Name = "" }},
		{"name with space", "name", func(z *Zone) { z.Name = "my blog" }},
		{"name with underscore", "name", func(z *Zone) { z.Name = "my_blog" }},
		{"name with semicolon", "name", func(z *Zone) { z.Name = "blog;" }},
		{"name with brace", "name", func(z *Zone) { z.Name = "blog}" }},
		{"name with unicode", "name", func(z *Zone) { z.Name = "blög" }},
		{"name too long", "name", func(z *Zone) { z.Name = strings.Repeat("a", 41) }},

		{"no hostnames", "hostnames", func(z *Zone) { z.Hostnames = nil }},
		{"only blank hostnames", "hostnames", func(z *Zone) { z.Hostnames = []string{" ", ""} }},
		{"too many hostnames", "hostnames", func(z *Zone) { z.Hostnames = hostnames(21) }},
		{"duplicate hostname", "hostnames", func(z *Zone) { z.Hostnames = []string{"a.example.com", "A.example.com"} }},
		{"wildcard", "hostnames", func(z *Zone) { z.Hostnames = []string{"*.example.com"} }},
		{"ipv4 hostname", "hostnames", func(z *Zone) { z.Hostnames = []string{"192.0.2.1"} }},
		{"ipv6 hostname", "hostnames", func(z *Zone) { z.Hostnames = []string{"2001:db8::1"} }},
		{"single label", "hostnames", func(z *Zone) { z.Hostnames = []string{"localhost"} }},
		{"hostname with newline", "hostnames", func(z *Zone) { z.Hostnames = []string{"a.example.com\nserver_name evil.com"} }},
		{"hostname with semicolon", "hostnames", func(z *Zone) { z.Hostnames = []string{"a.example.com;"} }},
		{"hostname with brace", "hostnames", func(z *Zone) { z.Hostnames = []string{"a.example.com}"} }},
		{"hostname with variable", "hostnames", func(z *Zone) { z.Hostnames = []string{"$host.example.com"} }},
		{"hostname with quote", "hostnames", func(z *Zone) { z.Hostnames = []string{`a"b.example.com`} }},
		{"hostname with port", "hostnames", func(z *Zone) { z.Hostnames = []string{"a.example.com:8080"} }},
		{"unicode hostname", "hostnames", func(z *Zone) { z.Hostnames = []string{"bücher.example"} }},
		{"label starts with dash", "hostnames", func(z *Zone) { z.Hostnames = []string{"-a.example.com"} }},
		{"empty label", "hostnames", func(z *Zone) { z.Hostnames = []string{"a..example.com"} }},
		{"trailing dot", "hostnames", func(z *Zone) { z.Hostnames = []string{"a.example.com."} }},
		{"label too long", "hostnames", func(z *Zone) { z.Hostnames = []string{strings.Repeat("a", 64) + ".example.com"} }},
		{"hostname too long", "hostnames", func(z *Zone) { z.Hostnames = []string{strings.Repeat("abcdefghi.", 26) + "com"} }},

		{"empty origin", "origin_url", func(z *Zone) { z.OriginURL = "" }},
		{"no scheme", "origin_url", func(z *Zone) { z.OriginURL = "origin.example.com" }},
		{"ftp origin", "origin_url", func(z *Zone) { z.OriginURL = "ftp://origin.example.com" }},
		{"origin with path", "origin_url", func(z *Zone) { z.OriginURL = "https://origin.example.com/app" }},
		{"origin with query", "origin_url", func(z *Zone) { z.OriginURL = "https://origin.example.com?a=1" }},
		{"origin with empty query", "origin_url", func(z *Zone) { z.OriginURL = "https://origin.example.com/?" }},
		{"origin with fragment", "origin_url", func(z *Zone) { z.OriginURL = "https://origin.example.com#x" }},
		{"origin with userinfo", "origin_url", func(z *Zone) { z.OriginURL = "https://user:pass@origin.example.com" }},
		{"origin with semicolon", "origin_url", func(z *Zone) { z.OriginURL = "https://origin.example.com;return 200" }},
		{"origin with brace", "origin_url", func(z *Zone) { z.OriginURL = "https://origin.example.com}" }},
		{"origin with variable", "origin_url", func(z *Zone) { z.OriginURL = "https://$host" }},
		{"origin with newline", "origin_url", func(z *Zone) { z.OriginURL = "https://origin.example.com\n;" }},
		{"origin with space", "origin_url", func(z *Zone) { z.OriginURL = "https://origin example.com" }},
		{"origin with bad port", "origin_url", func(z *Zone) { z.OriginURL = "https://origin.example.com:99999" }},
		{"origin with empty port", "origin_url", func(z *Zone) { z.OriginURL = "https://origin.example.com:" }},
		{"origin with unicode host", "origin_url", func(z *Zone) { z.OriginURL = "https://bücher.example" }},
		{"opaque origin", "origin_url", func(z *Zone) { z.OriginURL = "http:origin.example.com" }},

		{"origin host with path", "origin_host", func(z *Zone) { z.OriginHost = "example.com/x" }},
		{"origin host with semicolon", "origin_host", func(z *Zone) { z.OriginHost = "example.com;" }},
		{"origin host with variable", "origin_host", func(z *Zone) { z.OriginHost = "$http_host" }},
		{"origin host with quote", "origin_host", func(z *Zone) { z.OriginHost = `example.com"` }},
		{"origin host with newline", "origin_host", func(z *Zone) { z.OriginHost = "example.com\r\nX: y" }},
		{"origin host with bad port", "origin_host", func(z *Zone) { z.OriginHost = "example.com:0" }},

		{"negative ttl", "cache_ttl_seconds", func(z *Zone) { z.CacheTTLSeconds = -1 }},
		{"ttl over a year", "cache_ttl_seconds", func(z *Zone) { z.CacheTTLSeconds = 31536001 }},

		{"header name with space", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X Foo", "a"}} }},
		{"header name with colon", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-Foo:", "a"}} }},
		{"header name with semicolon", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-Foo;", "a"}} }},
		{"header name unicode", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-Föo", "a"}} }},
		{"empty header name", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"", "a"}} }},
		{"header name too long", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{strings.Repeat("X", 65), "a"}} }},
		{"content-length", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"Content-Length", "1"}} }},
		{"transfer-encoding", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"transfer-encoding", "chunked"}} }},
		{"connection", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"CONNECTION", "close"}} }},
		{"host", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"Host", "a"}} }},
		{"value with quote", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", `a"; return 200 "x`}} }},
		{"value with backslash", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", `a\`}} }},
		{"value with variable", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", "$remote_addr"}} }},
		{"value with brace", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", "a}"}} }},
		{"value with open brace", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", "${x}"}} }},
		{"value with semicolon", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", "a; b"}} }},
		{"value with newline", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", "a\nb"}} }},
		{"value with tab", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", "a\tb"}} }},
		{"value with NUL", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", "a\x00b"}} }},
		{"value with unicode", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", "café"}} }},
		{"empty value", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", " "}} }},
		{"value too long", "response_headers", func(z *Zone) { z.ResponseHeaders = []Header{{"X-A", strings.Repeat("a", 513)}} }},
		{"too many headers", "response_headers", func(z *Zone) {
			for range 21 {
				z.ResponseHeaders = append(z.ResponseHeaders, Header{"X-A", "a"})
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			z := validZone()
			tt.modify(&z)
			err := z.Validate()
			var verrs ValidationErrors
			if !errors.As(err, &verrs) {
				t.Fatalf("Validate error = %v, want ValidationErrors", err)
			}
			if len(verrs) != 1 || verrs[0].Field != tt.field {
				t.Errorf("Validate errors = %v, want exactly one for field %q", verrs, tt.field)
			}
		})
	}
}

func TestValidateReportsAllFields(t *testing.T) {
	z := Zone{Name: "Bad Name", OriginURL: "ftp://x", CacheTTLSeconds: -5}
	var verrs ValidationErrors
	if !errors.As(z.Validate(), &verrs) {
		t.Fatal("expected ValidationErrors")
	}
	var fields []string
	for _, v := range verrs {
		fields = append(fields, v.Field)
	}
	want := []string{"name", "hostnames", "origin_url", "cache_ttl_seconds"}
	if !slices.Equal(fields, want) {
		t.Errorf("fields = %v, want %v", fields, want)
	}
}

func TestValidatePurgePattern(t *testing.T) {
	tests := []struct {
		kind    PurgeKind
		pattern string
		want    string // normalized pattern; empty means invalid
	}{
		{PurgeURL, "/", "/"},
		{PurgeURL, "/a/b.css?v=1", "/a/b.css?v=1"},
		{PurgeURL, "/caf%C3%A9", "/caf%C3%A9"},
		{PurgePrefix, "/images/", "/images/"},
		{PurgePrefix, "/images/*", "/images/"},
		{PurgeURL, "", ""},
		{PurgeURL, "a/b", ""},
		{PurgeURL, "https://example.com/a", ""},
		{PurgeURL, "/a b", ""},
		{PurgeURL, "/a\nb", ""},
		{PurgeURL, "/a\tb", ""},
		{PurgeURL, "/a\x00", ""},
		{PurgeURL, "/café", ""},
		{PurgeURL, "/" + strings.Repeat("a", 2048), ""},
		{PurgePrefix, "*", ""},
	}
	for _, tt := range tests {
		got, err := validatePurgePattern(tt.kind, tt.pattern)
		switch {
		case tt.want == "" && err == nil:
			t.Errorf("validatePurgePattern(%s, %q) = %q, want error", tt.kind, tt.pattern, got)
		case tt.want != "" && (err != nil || got != tt.want):
			t.Errorf("validatePurgePattern(%s, %q) = %q, %v; want %q", tt.kind, tt.pattern, got, err, tt.want)
		}
	}
}

func hostnames(n int) []string {
	var hs []string
	for i := range n {
		hs = append(hs, "h"+strings.Repeat("x", i)+".example.com")
	}
	return hs
}
