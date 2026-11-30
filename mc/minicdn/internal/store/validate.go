package store

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"
)

// Zone values end up inside the nginx configuration, so validation is
// deliberately strict: every accepted value is built from a small set of
// characters that cannot terminate a directive, open a block or reference an
// nginx variable.

const (
	maxHostnames      = 20
	maxHeaders        = 20
	maxHeaderName     = 64
	maxHeaderValue    = 512
	maxCacheTTL       = 365 * 24 * 60 * 60
	maxPurgePattern   = 2048
	maxZoneNameLength = 40
)

// ValidationError describes one invalid input field.
type ValidationError struct {
	Field string
	Msg   string
}

// ValidationErrors is every problem found in one input. All validation
// failures in this package are returned as ValidationErrors.
type ValidationErrors []ValidationError

func (e ValidationErrors) Error() string {
	msgs := make([]string, len(e))
	for i, v := range e {
		msgs[i] = v.Field + ": " + v.Msg
	}
	return "invalid input: " + strings.Join(msgs, "; ")
}

func (e *ValidationErrors) add(field, format string, args ...any) {
	*e = append(*e, ValidationError{Field: field, Msg: fmt.Sprintf(format, args...)})
}

// err returns e as an error, or nil if there are no problems. (Returning a
// nil ValidationErrors directly would produce a non-nil error interface.)
func (e ValidationErrors) err() error {
	if len(e) == 0 {
		return nil
	}
	return e
}

// hopByHopHeaders cannot be set by users: they are managed by nginx itself
// and setting them would break the connection or the response framing.
var hopByHopHeaders = map[string]bool{
	"connection":          true,
	"content-encoding":    true,
	"content-length":      true,
	"host":                true,
	"keep-alive":          true,
	"proxy-authenticate":  true,
	"proxy-authorization": true,
	"proxy-connection":    true,
	"te":                  true,
	"trailer":             true,
	"transfer-encoding":   true,
	"upgrade":             true,
}

// Validate normalizes z in place (trims, lowercases, removes a trailing
// slash from the origin) and reports every invalid field.
func (z *Zone) Validate() error {
	var errs ValidationErrors

	z.Name = strings.ToLower(strings.TrimSpace(z.Name))
	if !isSlug(z.Name) {
		errs.add("name", "must be 1-%d characters of a-z, 0-9 and -", maxZoneNameLength)
	}

	z.Hostnames = normalizeHostnames(z.Hostnames, &errs)

	if origin, msg := normalizeOriginURL(z.OriginURL); msg != "" {
		errs.add("origin_url", "%s", msg)
	} else {
		z.OriginURL = origin
	}

	z.OriginHost = strings.ToLower(strings.TrimSpace(z.OriginHost))
	if z.OriginHost != "" && !isHostPort(z.OriginHost) {
		errs.add("origin_host", "must be empty or a hostname with an optional :port")
	}

	if z.CacheTTLSeconds < 0 || z.CacheTTLSeconds > maxCacheTTL {
		errs.add("cache_ttl_seconds", "must be between 0 and %d", maxCacheTTL)
	}

	z.ResponseHeaders = normalizeHeaders(z.ResponseHeaders, &errs)

	return errs.err()
}

func normalizeHostnames(in []string, errs *ValidationErrors) []string {
	seen := make(map[string]bool)
	var out []string
	for _, h := range in {
		h = strings.ToLower(strings.TrimSpace(h))
		switch {
		case h == "":
			continue // tolerate blank lines from a textarea
		case seen[h]:
			errs.add("hostnames", "%q is listed twice", h)
		default:
			if msg := hostnameProblem(h); msg != "" {
				errs.add("hostnames", "%s", msg)
			}
		}
		seen[h] = true
		out = append(out, h)
	}
	if len(out) == 0 {
		errs.add("hostnames", "at least one hostname is required")
	}
	if len(out) > maxHostnames {
		errs.add("hostnames", "at most %d hostnames are allowed", maxHostnames)
	}
	return out
}

// hostnameProblem explains why the lowercase hostname h cannot be served,
// or returns "" if it is fine.
func hostnameProblem(h string) string {
	switch {
	case strings.HasPrefix(h, "*."):
		return fmt.Sprintf("%q: wildcards are not supported", h)
	case net.ParseIP(h) != nil:
		return fmt.Sprintf("%q: IP addresses are not allowed, use a domain name", h)
	case !isPublicHostname(h):
		return fmt.Sprintf("%q is not a valid domain name (internationalized names must use the xn-- form)", h)
	}
	return ""
}

// NormalizeHostname trims and lowercases h and checks it with the same rules
// as a zone hostname. It is used for hostnames that come from the
// environment rather than from a zone, such as ADMIN_HOSTNAME.
func NormalizeHostname(h string) (string, error) {
	h = strings.ToLower(strings.TrimSpace(h))
	if msg := hostnameProblem(h); msg != "" {
		return "", errors.New(msg)
	}
	return h, nil
}

// normalizeOriginURL returns the canonical "scheme://host[:port]" form of
// raw, or a message explaining why it is invalid. The result is rebuilt from
// parsed parts rather than echoing the input.
func normalizeOriginURL(raw string) (string, string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "is required"
	}
	if strings.ContainsAny(raw, "?#") {
		return "", "must not contain a query string or fragment"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "is not a valid URL"
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "must start with http:// or https://"
	}
	if u.User != nil {
		return "", "must not contain a username or password"
	}
	if u.Opaque != "" || (u.Path != "" && u.Path != "/") {
		return "", "must not contain a path, only scheme://host[:port]"
	}
	host := strings.ToLower(u.Host)
	if !isHostPort(host) {
		return "", "has an invalid host or port"
	}
	return scheme + "://" + host, ""
}

func normalizeHeaders(in []Header, errs *ValidationErrors) []Header {
	if len(in) > maxHeaders {
		errs.add("response_headers", "at most %d headers are allowed", maxHeaders)
	}
	out := make([]Header, 0, len(in))
	for i, h := range in {
		h.Name = strings.TrimSpace(h.Name)
		h.Value = strings.TrimSpace(h.Value)
		switch {
		case !isToken(h.Name) || len(h.Name) > maxHeaderName:
			errs.add("response_headers", "header %d: name must be 1-%d characters of A-Z, a-z, 0-9 and -", i+1, maxHeaderName)
		case hopByHopHeaders[strings.ToLower(h.Name)]:
			errs.add("response_headers", "header %d: %s cannot be set", i+1, h.Name)
		}
		switch {
		case h.Value == "":
			errs.add("response_headers", "header %d: value is required", i+1)
		case len(h.Value) > maxHeaderValue:
			errs.add("response_headers", "header %d: value must be at most %d bytes", i+1, maxHeaderValue)
		case !isSafeHeaderValue(h.Value):
			errs.add("response_headers", `header %d: value may only contain printable ASCII without " \ $ { } ;`, i+1)
		}
		out = append(out, h)
	}
	return out
}

// validatePurgePattern checks a url or prefix purge pattern and returns it
// normalized (a prefix loses its optional trailing "*").
func validatePurgePattern(kind PurgeKind, pattern string) (string, error) {
	var errs ValidationErrors
	if kind == PurgePrefix {
		pattern = strings.TrimSuffix(pattern, "*")
	}
	switch {
	case !strings.HasPrefix(pattern, "/"):
		errs.add("pattern", "must start with /")
	case len(pattern) > maxPurgePattern:
		errs.add("pattern", "must be at most %d bytes", maxPurgePattern)
	case !isVisibleASCII(pattern):
		errs.add("pattern", "must not contain spaces, control or non-ASCII characters (percent-encode them)")
	}
	return pattern, errs.err()
}

func isSlug(s string) bool {
	if len(s) == 0 || len(s) > maxZoneNameLength {
		return false
	}
	for _, c := range []byte(s) {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

// isDNSName reports whether s is a lowercase RFC 1123 host name.
func isDNSName(s string) bool {
	if len(s) == 0 || len(s) > 253 {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if len(label) == 0 || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range []byte(label) {
			if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	return true
}

// isPublicHostname is a DNS name with at least two labels whose top-level
// label is not numeric (which also rules out IPv4 addresses).
func isPublicHostname(s string) bool {
	if !isDNSName(s) || !strings.Contains(s, ".") {
		return false
	}
	tld := s[strings.LastIndex(s, ".")+1:]
	_, err := strconv.Atoi(tld)
	return err != nil
}

// isHostPort accepts "host", "host:port", "[ipv6]" and "[ipv6]:port", where
// host is a DNS name or an IP address.
func isHostPort(s string) bool {
	host := s
	if h, port, err := net.SplitHostPort(s); err == nil {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return false
		}
		host = h
	} else if strings.HasPrefix(s, "[") && strings.HasSuffix(s, "]") {
		host = s[1 : len(s)-1]
	}
	return isDNSName(host) || net.ParseIP(host) != nil
}

// isToken reports whether s is a header name made of letters, digits and -.
func isToken(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range []byte(s) {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-') {
			return false
		}
	}
	return true
}

func isSafeHeaderValue(s string) bool {
	for _, c := range []byte(s) {
		if c < 0x20 || c > 0x7e || strings.IndexByte(`"\${};`, c) >= 0 {
			return false
		}
	}
	return true
}

// isVisibleASCII reports whether s contains only printable ASCII without
// spaces.
func isVisibleASCII(s string) bool {
	for _, c := range []byte(s) {
		if c <= 0x20 || c > 0x7e {
			return false
		}
	}
	return true
}
