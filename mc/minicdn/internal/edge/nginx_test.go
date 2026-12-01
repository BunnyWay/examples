package edge

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"minicdn/internal/nginxconf"
	"minicdn/internal/store"
)

// TestRealNginx renders a configuration, runs a real nginx with it and uses
// the cache files nginx writes as the oracle for the cache key and on-disk
// path computation the purger relies on. nginx must listen on port 80, so
// the test only runs as root where nginx is installed, e.g.:
//
//	docker run --rm -v "$PWD":/src -w /src golang:1.25-alpine \
//	    sh -c 'apk add -q nginx && go test -run RealNginx -v ./internal/edge'
func TestRealNginx(t *testing.T) {
	if _, err := exec.LookPath("nginx"); err != nil || os.Geteuid() != 0 {
		t.Skip("needs nginx and root")
	}

	var originHits atomic.Int64
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		w.Header().Set("Cache-Control", "public, max-age=60")
		fmt.Fprintf(w, "hello %s\n", r.URL.RequestURI())
	}))
	defer origin.Close()

	dir := t.TempDir()
	// nginx workers run unprivileged and must reach the cache directory.
	os.Chmod(dir, 0o755)
	os.Chmod(filepath.Dir(dir), 0o755)
	cacheDir := filepath.Join(dir, "cache")
	os.MkdirAll(cacheDir, 0o755)
	if u, err := user.Lookup("nginx"); err == nil {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		os.Chown(cacheDir, uid, gid)
	}

	zones := []store.Zone{
		{ID: 1, Name: "plain", Hostnames: []string{"plain.test"}, OriginURL: origin.URL, CacheEnabled: true, CacheTTLSeconds: 60, CacheVersion: 3},
		{ID: 2, Name: "noqs", Hostnames: []string{"noqs.test"}, OriginURL: origin.URL, CacheEnabled: true, CacheTTLSeconds: 60, CacheVersion: 1, IgnoreQueryString: true},
	}
	rel := releases{dir: filepath.Join(dir, "conf")}

	// The configuration of a node without any zone must be valid too.
	emptyDir := rel.newDir(0)
	files, err := nginxconf.Render(store.Snapshot{}, nginxconf.Settings{
		Dir: emptyDir, CacheDir: cacheDir, CacheMaxSize: "100m", Resolvers: []string{"127.0.0.1"},
		AgentAddr: agentAddr, LogAddr: logAddr,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rel.write(emptyDir, files, releaseMeta{}); err != nil {
		t.Fatal(err)
	}
	if err := testNginxConfig(context.Background(), filepath.Join(emptyDir, nginxconf.MainFile)); err != nil {
		t.Fatalf("empty config: %v", err)
	}

	releaseDir := rel.newDir(1)
	files, err = nginxconf.Render(store.Snapshot{ConfigVersion: 1, Zones: zones}, nginxconf.Settings{
		Dir: releaseDir, CacheDir: cacheDir, CacheMaxSize: "100m", Region: "TEST", Workers: 1,
		Resolvers: []string{"127.0.0.1"}, AgentAddr: agentAddr, LogAddr: logAddr,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rel.write(releaseDir, files, releaseMeta{ConfigVersion: 1}); err != nil {
		t.Fatal(err)
	}
	if err := rel.activate(releaseDir); err != nil {
		t.Fatal(err)
	}
	if err := testNginxConfig(context.Background(), rel.mainConf()); err != nil {
		t.Fatal(err)
	}
	// Receive the access log like the agent does.
	conn, err := net.ListenPacket("udp", logAddr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	st := newStats()
	go st.listen(conn)

	n, err := startNginx(rel.mainConf())
	if err != nil {
		t.Fatal(err)
	}
	defer n.stop(5 * time.Second)

	get := func(host, uri string) string {
		t.Helper()
		var lastErr error
		for range 50 { // nginx may still be starting
			req, _ := http.NewRequest("GET", "http://127.0.0.1"+uri, nil)
			req.Host = host
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				lastErr = err
				time.Sleep(100 * time.Millisecond)
				continue
			}
			io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			return resp.Header.Get("X-Cache")
		}
		t.Fatalf("GET %s%s: %v", host, uri, lastErr)
		return ""
	}
	waitFile := func(path string) {
		t.Helper()
		for range 50 {
			if _, err := os.Stat(path); err == nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
		t.Fatalf("nginx did not create %s", path)
	}

	// URL purge: the computed path is exactly the file nginx wrote.
	uri := "/a/b.css?v=1&x=%7E"
	if got := get("plain.test", uri); got != "MISS" {
		t.Errorf("first request: X-Cache = %q", got)
	}
	key := nginxconf.CacheKey(1, 3, false, uri)
	file := nginxconf.CacheFile(cacheDir, key)
	waitFile(file)
	if stored, err := readCacheKey(file, make([]byte, cacheHeaderRead)); err != nil || stored != key {
		t.Errorf("key in cache file = %q (%v), want %q", stored, err, key)
	}
	if got := get("plain.test", uri); got != "HIT" {
		t.Errorf("second request: X-Cache = %q", got)
	}
	if err := removeCacheFile(file); err != nil {
		t.Fatal(err)
	}
	if got := get("plain.test", uri); got != "MISS" {
		t.Errorf("after URL purge: X-Cache = %q", got)
	}

	// ignore_query_string: different queries share one file keyed by path.
	get("noqs.test", "/p?a=1")
	waitFile(nginxconf.CacheFile(cacheDir, nginxconf.CacheKey(2, 1, true, "/p?a=2")))
	if got := get("noqs.test", "/p?b=2"); got != "HIT" {
		t.Errorf("ignore_query_string: X-Cache = %q", got)
	}

	// Prefix purge reads keys from the files nginx wrote.
	get("plain.test", "/img/1.png")
	get("plain.test", "/img/2.png")
	waitFile(nginxconf.CacheFile(cacheDir, nginxconf.CacheKey(1, 3, false, "/img/2.png")))
	hits := originHits.Load()
	deleted, err := purgePrefixes(context.Background(), cacheDir, []string{nginxconf.CacheKeyPrefix(1, 3) + "/img/"})
	if err != nil || deleted != 2 {
		t.Errorf("prefix purge deleted %d files (%v), want 2", deleted, err)
	}
	if got := get("plain.test", "/img/1.png"); got != "MISS" {
		t.Errorf("after prefix purge: X-Cache = %q", got)
	}
	if got := get("plain.test", "/a/b.css?v=1&x=%7E"); got != "HIT" {
		t.Errorf("object outside the prefix: X-Cache = %q", got)
	}
	if originHits.Load() != hits+1 {
		t.Errorf("origin saw %d requests after the purge, want 1", originHits.Load()-hits)
	}

	// A reload returns once the old workers stopped taking connections.
	before := n.workers()
	if len(before) == 0 {
		t.Fatal("no nginx workers found in /proc")
	}
	if err := n.reload(context.Background()); err != nil {
		t.Fatal(err)
	}
	for pid := range n.workers() {
		if before[pid] {
			t.Errorf("worker %d from before the reload still accepts connections", pid)
		}
	}
	if got := get("plain.test", "/a/b.css?v=1&x=%7E"); got != "HIT" {
		t.Errorf("after reload: X-Cache = %q", got)
	}

	// Access log lines arrived over syslog and were counted per zone.
	time.Sleep(300 * time.Millisecond)
	counts := make(map[int64]store.Traffic)
	for _, r := range st.take("test") {
		c := counts[r.ZoneID]
		c.Requests += r.Requests
		c.Hits += r.Hits
		counts[r.ZoneID] = c
	}
	if c := counts[1]; c.Requests != 8 || c.Hits != 3 {
		t.Errorf("zone 1 stats: %+v, want 8 requests, 3 hits", c)
	}
	if c := counts[2]; c.Requests != 2 || c.Hits != 1 {
		t.Errorf("zone 2 stats: %+v, want 2 requests, 1 hit", c)
	}
}
