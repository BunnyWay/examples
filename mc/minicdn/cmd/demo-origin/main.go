// Command demo-origin is a tiny origin server for trying out minicdn. Every
// response shows when it was rendered and how many requests the origin has
// handled so far, so you can see at a glance whether a response came from
// the CDN's cache (the numbers stay the same) or from the origin.
package main

import (
	"encoding/json"
	"fmt"
	"html"
	"log/slog"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

var handled atomic.Int64 // requests the origin has served

func main() {
	addr := os.Getenv("ADDR")
	if addr == "" {
		addr = ":9000"
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", home)
	mux.HandleFunc("GET /nocache", noCache)
	mux.HandleFunc("GET /private", private)
	mux.HandleFunc("GET /slow", slow)
	mux.HandleFunc("GET /status/{code}", status)
	mux.HandleFunc("GET /img/{name}", image)
	mux.HandleFunc("GET /headers", headers)
	mux.HandleFunc("GET /stats", stats)

	slog.Info("demo origin listening", "addr", addr)
	srv := &http.Server{Addr: addr, Handler: logRequests(mux), ReadHeaderTimeout: 10 * time.Second}
	if err := srv.ListenAndServe(); err != nil {
		slog.Error("server stopped", "err", err)
		os.Exit(1)
	}
}

// logRequests counts and logs every request that reaches the origin. With a
// warm cache, this log goes quiet.
func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/stats" {
			handled.Add(1)
		}
		slog.Info("request", "method", r.Method, "uri", r.URL.RequestURI(), "host", r.Host,
			"x_forwarded_for", r.Header.Get("X-Forwarded-For"),
			"x_forwarded_proto", r.Header.Get("X-Forwarded-Proto"))
		next.ServeHTTP(w, r)
	})
}

// stamp is the line every body carries.
func stamp() string {
	return fmt.Sprintf("rendered at %s, origin request #%d",
		time.Now().UTC().Format("15:04:05.000"), handled.Load())
}

func home(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=60")
	fmt.Fprintf(w, `<!doctype html>
<html>
<head><title>minicdn demo origin</title></head>
<body style="font-family: system-ui, sans-serif; max-width: 40rem; margin: 2rem auto">
<h1>Hello from the origin</h1>
<p><b>%s</b></p>
<p>This page is cacheable for 60 seconds (<code>Cache-Control: public, max-age=60</code>).
Reload it through the CDN: while it is cached, the time and the request number above
stay the same and the <code>X-Cache</code> response header says <code>HIT</code>.</p>
<ul>
<li><a href="/nocache">/nocache</a>: no caching headers, the zone's default TTL applies</li>
<li><a href="/private">/private</a>: <code>Cache-Control: private</code>, never cached</li>
<li><a href="/slow?ms=1500">/slow?ms=1500</a>: a slow response, to see request collapsing</li>
<li><a href="/status/404">/status/404</a>: any status code</li>
<li><a href="/img/bunny.svg">/img/bunny.svg</a>: an image cached for a day</li>
<li><a href="/headers">/headers</a>: the request headers the origin received</li>
<li><a href="/stats">/stats</a>: how many requests reached the origin</li>
</ul>
</body>
</html>
`, html.EscapeString(stamp()))
}

func noCache(w http.ResponseWriter, r *http.Request) {
	fmt.Fprintf(w, "no caching headers: %s\n", stamp())
}

func private(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "private")
	fmt.Fprintf(w, "private: %s\n", stamp())
}

func slow(w http.ResponseWriter, r *http.Request) {
	ms, err := strconv.Atoi(r.URL.Query().Get("ms"))
	if err != nil || ms < 0 || ms > 30000 {
		ms = 1000
	}
	time.Sleep(time.Duration(ms) * time.Millisecond)
	w.Header().Set("Cache-Control", "public, max-age=60")
	fmt.Fprintf(w, "slow (%d ms): %s\n", ms, stamp())
}

func status(w http.ResponseWriter, r *http.Request) {
	code, err := strconv.Atoi(r.PathValue("code"))
	if err != nil || code < 200 || code > 599 {
		http.Error(w, "status must be 200-599", http.StatusBadRequest)
		return
	}
	w.WriteHeader(code)
	fmt.Fprintf(w, "status %d: %s\n", code, stamp())
}

func image(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/svg+xml")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	fmt.Fprintf(w, `<svg xmlns="http://www.w3.org/2000/svg" width="480" height="120">
<rect width="480" height="120" fill="#ff8a00"/>
<text x="20" y="50" font-family="sans-serif" font-size="24" fill="#fff">%s</text>
<text x="20" y="90" font-family="sans-serif" font-size="16" fill="#fff">%s</text>
</svg>
`, html.EscapeString(r.PathValue("name")), html.EscapeString(stamp()))
}

func headers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	names := make([]string, 0, len(r.Header))
	for name := range r.Header {
		names = append(names, name)
	}
	sort.Strings(names)
	fmt.Fprintf(w, "%s %s %s\nHost: %s\n", r.Method, r.URL.RequestURI(), r.Proto, r.Host)
	for _, name := range names {
		fmt.Fprintf(w, "%s: %s\n", name, strings.Join(r.Header[name], ", "))
	}
	fmt.Fprintf(w, "\n%s\n", stamp())
}

func stats(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	json.NewEncoder(w).Encode(map[string]int64{"requests": handled.Load()})
}
