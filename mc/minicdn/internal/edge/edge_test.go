package edge

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"minicdn/internal/nginxconf"
	"minicdn/internal/store"
)

func TestParseAccessLog(t *testing.T) {
	msg := []byte(`<190>Nov 17 10:00:00 minicdn: {"zone":"3","status":200,"bytes":1234,"cache":"HIT","rt":0.001,"ts":1763373600.123}`)
	l, err := parseAccessLog(msg)
	if err != nil {
		t.Fatal(err)
	}
	want := accessLine{Zone: "3", Status: 200, Bytes: 1234, Cache: "HIT", TS: 1763373600.123}
	if l != want {
		t.Errorf("got %+v, want %+v", l, want)
	}

	for _, bad := range []string{"", "<190>Nov 17 minicdn: hello", `<190>x: {"zone":`} {
		if _, err := parseAccessLog([]byte(bad)); err == nil {
			t.Errorf("parseAccessLog(%q) succeeded", bad)
		}
	}
}

func TestStatsAggregation(t *testing.T) {
	s := newStats()
	const ts = 1763373600 // a whole minute
	lines := []accessLine{
		{Zone: "1", Status: 200, Bytes: 100, Cache: "HIT", TS: ts + 1},
		{Zone: "1", Status: 200, Bytes: 100, Cache: "MISS", TS: ts + 2},
		{Zone: "1", Status: 304, Bytes: 10, Cache: "REVALIDATED", TS: ts + 3},
		{Zone: "1", Status: 502, Bytes: 10, Cache: "STALE", TS: ts + 59.9},
		{Zone: "1", Status: 404, Bytes: 10, Cache: "", TS: ts + 60}, // next minute
		{Zone: "2", Status: 200, Bytes: 5, Cache: "UPDATING", TS: ts},
		{Zone: "", Status: 404, Bytes: 5, TS: ts}, // default server: not counted
	}
	for _, l := range lines {
		s.add(l)
	}
	rows := s.take("n1")
	got := make(map[statsKey]store.Traffic)
	for _, r := range rows {
		if r.NodeID != "n1" {
			t.Errorf("node = %q", r.NodeID)
		}
		got[statsKey{r.ZoneID, r.Minute.Unix()}] = r.Traffic
	}
	want := map[statsKey]store.Traffic{
		{1, ts}:      {Requests: 4, Hits: 3, Bytes: 220, S2xx: 2, S3xx: 1, S5xx: 1},
		{1, ts + 60}: {Requests: 1, Bytes: 10, S4xx: 1},
		{2, ts}:      {Requests: 1, Hits: 1, Bytes: 5, S2xx: 1},
	}
	if len(got) != len(want) {
		t.Fatalf("got %d rows, want %d: %+v", len(got), len(want), got)
	}
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%+v: got %+v, want %+v", k, got[k], w)
		}
	}

	// A failed flush puts the rows back and they add up with new traffic.
	s.restore(rows)
	s.add(accessLine{Zone: "2", Status: 200, Bytes: 5, Cache: "MISS", TS: ts})
	for _, r := range s.take("n1") {
		if r.ZoneID == 2 && (r.Requests != 2 || r.Hits != 1 || r.Bytes != 10) {
			t.Errorf("after restore: %+v", r.Traffic)
		}
	}
	if rows := s.take("n1"); len(rows) != 0 {
		t.Errorf("take after take returned %d rows", len(rows))
	}
}

func TestStatsBounded(t *testing.T) {
	s := newStats()
	for i := range maxPendingRows + 10 {
		s.add(accessLine{Zone: "1", Status: 200, TS: float64(i * 60)})
	}
	if len(s.pending) != maxPendingRows || s.dropped != 10 {
		t.Errorf("pending = %d, dropped = %d", len(s.pending), s.dropped)
	}
}

func TestPurgeState(t *testing.T) {
	st := purgeState{path: filepath.Join(t.TempDir(), "last-purge-id")}
	if _, ok, err := st.load(); ok || err != nil {
		t.Fatalf("new node: ok=%v err=%v", ok, err)
	}
	if err := st.save(42); err != nil {
		t.Fatal(err)
	}
	id, ok, err := st.load()
	if id != 42 || !ok || err != nil {
		t.Errorf("load = %d, %v, %v", id, ok, err)
	}
}

func TestPlanPurges(t *testing.T) {
	const cacheDir = "/c"
	view := purgeView{
		zones: map[int64]zoneKeys{
			1: {CacheVersion: 4},
			2: {CacheVersion: 1, IgnoreQueryString: true},
		},
		horizon: 12,
	}
	purges := []store.Purge{
		{ID: 10, ZoneID: 1, Kind: store.PurgeURL, Pattern: "/a?x=1"},
		{ID: 11, ZoneID: 2, Kind: store.PurgeURL, Pattern: "/b?x=1"},
		{ID: 12, ZoneID: 1, Kind: store.PurgeAll},
		{ID: 13, ZoneID: 9, Kind: store.PurgeURL, Pattern: "/gone"}, // zone not configured
		{ID: 14, ZoneID: 1, Kind: store.PurgePrefix, Pattern: "/img/"},
		{ID: 15, ZoneID: 2, Kind: store.PurgeAll}, // newer than the applied config
		{ID: 16, ZoneID: 1, Kind: store.PurgeURL, Pattern: "/c"},
	}
	plan := planPurges(purges, view, cacheDir)

	wantFiles := []string{
		nginxconf.CacheFile(cacheDir, "z1v4:/a?x=1"),
		nginxconf.CacheFile(cacheDir, "z2v1:/b"), // query ignored
	}
	if !slices.Equal(plan.files, wantFiles) {
		t.Errorf("files = %v, want %v", plan.files, wantFiles)
	}
	if !slices.Equal(plan.prefixes, []string{"z1v4:/img/"}) {
		t.Errorf("prefixes = %v", plan.prefixes)
	}
	if plan.lastID != 14 || !plan.blocked {
		t.Errorf("lastID = %d, blocked = %v; want 14, true", plan.lastID, plan.blocked)
	}

	view.horizon = 15
	if plan := planPurges(purges, view, cacheDir); plan.lastID != 16 || plan.blocked {
		t.Errorf("with horizon 15: lastID = %d, blocked = %v", plan.lastID, plan.blocked)
	}
}

// writeCacheFile writes a file laid out like an nginx cache entry: a binary
// header, the KEY line, then the response.
func writeCacheFile(t *testing.T, dir, key string) string {
	t.Helper()
	path := nginxconf.CacheFile(dir, key)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	data := append(make([]byte, 300), "\nKEY: "+key+"\nHTTP/1.1 200 OK\r\n\r\nbody"...)
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestPurgePrefixes(t *testing.T) {
	dir := t.TempDir()
	keep := []string{
		writeCacheFile(t, dir, "z1v4:/css/a.css"),
		writeCacheFile(t, dir, "z1v3:/img/old.png"), // other cache version
		writeCacheFile(t, dir, "z11v4:/img/a.png"),  // other zone, same digits
	}
	gone := []string{
		writeCacheFile(t, dir, "z1v4:/img/a.png"),
		writeCacheFile(t, dir, "z1v4:/img/b/c.png?x=1"),
		writeCacheFile(t, dir, "z2v1:/x"),
	}
	// A temporary file nginx is still writing must be left alone.
	tmp := filepath.Join(dir, "0", "00", "0123456789abcdef0123456789abcdef.0000000001")
	os.MkdirAll(filepath.Dir(tmp), 0o755)
	os.WriteFile(tmp, []byte("\nKEY: z1v4:/img/tmp\n"), 0o644)

	n, err := purgePrefixes(context.Background(), dir, []string{"z1v4:/img/", "z2v1:/"})
	if err != nil {
		t.Fatal(err)
	}
	if n != len(gone) {
		t.Errorf("deleted %d files, want %d", n, len(gone))
	}
	for _, p := range gone {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s still exists", p)
		}
	}
	for _, p := range append(keep, tmp) {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s was deleted", p)
		}
	}
}

func TestReadCacheKeyLongKey(t *testing.T) {
	dir := t.TempDir()
	long := "z1v1:/" + strings.Repeat("segment/", 1000)
	path := writeCacheFile(t, dir, long)
	key, err := readCacheKey(path, make([]byte, cacheHeaderRead))
	if err != nil {
		t.Fatal(err)
	}
	if len(key) < 2048 || long[:len(key)] != key {
		t.Errorf("truncated key has length %d and must be a prefix of the real key", len(key))
	}
}

func TestParseResolvConf(t *testing.T) {
	conf := []byte(`# generated
search example.internal
nameserver 127.0.0.11
nameserver 2001:4860:4860::8888
nameserver fe80::1%eth0
nameserver not-an-ip
options ndots:0
`)
	want := []string{"127.0.0.11", "[2001:4860:4860::8888]"}
	if got := parseResolvConf(conf); !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

func TestConfigFromEnv(t *testing.T) {
	env := map[string]string{
		"BUNNY_DATABASE_URL": "http://db:8080",
		"BUNNYNET_MC_PODID":  "pod-1",
		"BUNNYNET_MC_REGION": "DE",
		"BUNNYNET_MC_ZONE":   "de-fsn-1",
		"BUNNYNET_MC_PODIP":  "10.1.2.3",
	}
	cfg, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.NodeID != "pod-1" || cfg.Region != "DE" || cfg.PollInterval != 5*time.Second ||
		cfg.CacheMaxSize != "8g" || cfg.ConfDir != "/data/conf" || cfg.CacheDir != "/data/cache" ||
		cfg.Platform.PodID != "pod-1" || cfg.Platform.Zone != "de-fsn-1" || cfg.Platform.PodIP != "10.1.2.3" {
		t.Errorf("unexpected config %+v", cfg)
	}

	env["NODE_ID"], env["NODE_REGION"] = "n1", "AMS"
	if cfg, _ := ConfigFromEnv(func(k string) string { return env[k] }); cfg.NodeID != "n1" || cfg.Region != "AMS" {
		t.Errorf("explicit NODE_ID/NODE_REGION ignored: %+v", cfg)
	}

	for key, bad := range map[string]string{
		"BUNNY_DATABASE_URL": "",
		"POLL_INTERVAL":      "soon",
		"CACHE_MAX_SIZE":     "8 GB",
		"CONF_DIR":           "relative/path",
	} {
		e := map[string]string{"BUNNY_DATABASE_URL": "http://db:8080", key: bad}
		if _, err := ConfigFromEnv(func(k string) string { return e[k] }); err == nil {
			t.Errorf("%s=%q accepted", key, bad)
		}
	}
}

func TestReleases(t *testing.T) {
	r := releases{dir: t.TempDir()}
	if _, ok, err := r.current(); ok || err != nil {
		t.Fatalf("empty volume: ok=%v err=%v", ok, err)
	}
	var dirs []string
	for v := range int64(8) {
		dir := r.newDir(v)
		files := []nginxconf.File{{Path: "nginx.conf", Data: []byte("x"), Mode: 0o644}, {Path: "certs/a.key", Data: []byte("k"), Mode: 0o600}}
		if err := r.write(dir, files, releaseMeta{ConfigVersion: v}); err != nil {
			t.Fatal(err)
		}
		if err := r.activate(dir); err != nil {
			t.Fatal(err)
		}
		if err := r.prune(); err != nil {
			t.Fatal(err)
		}
		dirs = append(dirs, dir)
	}
	meta, ok, err := r.current()
	if !ok || err != nil || meta.ConfigVersion != 7 {
		t.Errorf("current = %+v, %v, %v", meta, ok, err)
	}
	if info, err := os.Stat(filepath.Join(r.currentLink(), "certs/a.key")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("key file: %v, %v", info, err)
	}
	entries, _ := os.ReadDir(filepath.Join(r.dir, "releases"))
	if len(entries) != keepReleases {
		t.Errorf("%d releases kept, want %d", len(entries), keepReleases)
	}
	if _, err := os.Stat(dirs[0]); !os.IsNotExist(err) {
		t.Error("oldest release was not pruned")
	}
}

func TestWakeCoalesces(t *testing.T) {
	ch := make(chan struct{}, 1)
	for range 5 {
		wake(ch) // must never block, even with nobody receiving
	}
	<-ch
	select {
	case <-ch:
		t.Error("a burst of wakes left more than one pending")
	default:
	}
}
