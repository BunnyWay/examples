package web

import (
	"strings"
	"testing"
	"time"

	"minicdn/internal/store"
)

func TestTTL(t *testing.T) {
	parse := []struct {
		in      string
		want    int
		wantErr bool
	}{
		{"3600", 3600, false},
		{"0", 0, false},
		{"90s", 90, false},
		{"15m", 900, false},
		{" 1H ", 3600, false},
		{"7d", 604800, false},
		{"", 0, true},
		{"1w", 0, true},
		{"-5", 0, true},
		{"1h30m", 0, true},
		{"99999999999d", 0, true},
	}
	for _, tt := range parse {
		got, err := parseTTL(tt.in)
		if (err != nil) != tt.wantErr || got != tt.want {
			t.Errorf("parseTTL(%q) = %d, %v; want %d, error %v", tt.in, got, err, tt.want, tt.wantErr)
		}
	}

	format := map[int]string{0: "0", 45: "45s", 60: "1m", 5400: "90m", 3600: "1h", 86400: "1d", 604800: "7d", 3601: "3601s"}
	for in, want := range format {
		if got := formatTTL(in); got != want {
			t.Errorf("formatTTL(%d) = %q, want %q", in, got, want)
		}
		if back, err := parseTTL(want); err != nil || back != in {
			t.Errorf("round trip of %d via %q = %d, %v", in, want, back, err)
		}
	}
}

func TestHumanNumbers(t *testing.T) {
	counts := map[int64]string{0: "0", 999: "999", 1000: "1k", 12_400: "12.4k", 999_999: "1000k", 3_200_000: "3.2M", 150_000_000: "150M"}
	for in, want := range counts {
		if got := humanCount(in); got != want {
			t.Errorf("humanCount(%d) = %q, want %q", in, got, want)
		}
	}
	bytes := map[int64]string{0: "0 B", 512: "512 B", 1500: "1.5 kB", 3_200_000_000: "3.2 GB"}
	for in, want := range bytes {
		if got := humanBytes(in); got != want {
			t.Errorf("humanBytes(%d) = %q, want %q", in, got, want)
		}
	}
	if got := exactCount(1234567); got != "1,234,567" {
		t.Errorf("exactCount = %q", got)
	}
	if got := ratio(971, 1000); got != "97.1%" {
		t.Errorf("ratio = %q", got)
	}
	if got := ratio(0, 0); got != "–" {
		t.Errorf("ratio(0, 0) = %q", got)
	}
	now := time.Now()
	if got := ago(now, now.Add(-12*time.Second)); got != "12s ago" {
		t.Errorf("ago = %q", got)
	}
	if got := ago(now, time.Time{}); got != "never" {
		t.Errorf("ago(zero) = %q", got)
	}
}

func TestTrafficBuckets(t *testing.T) {
	now := time.Date(2026, 11, 17, 14, 7, 0, 0, time.UTC)
	points := []store.TrafficPoint{
		{Time: time.Date(2026, 11, 17, 13, 30, 0, 0, time.UTC), Traffic: store.Traffic{Requests: 10, Hits: 9, S5xx: 1}},
		{Time: time.Date(2026, 11, 17, 2, 0, 0, 0, time.UTC), Traffic: store.Traffic{Requests: 5}},
	}
	tr := newTraffic(points, 24*time.Hour, now)
	if tr.Step != 30*time.Minute || len(tr.Buckets) != 48 {
		t.Fatalf("step %v with %d buckets, want 30m and 48", tr.Step, len(tr.Buckets))
	}
	if !tr.Buckets[0].Time.Equal(time.Date(2026, 11, 16, 14, 30, 0, 0, time.UTC)) {
		t.Errorf("first bucket at %v", tr.Buckets[0].Time)
	}
	if tr.Totals.Requests != 15 || tr.Totals.Hits != 9 || tr.Totals.S5xx != 1 {
		t.Errorf("totals = %+v", tr.Totals)
	}
	svg := string(tr.Chart())
	if !strings.HasPrefix(svg, "<svg") || strings.Count(svg, `class="hit"`) != 1 || strings.Count(svg, `class="miss"`) != 2 {
		t.Errorf("unexpected chart: %s", svg)
	}

	if empty := newTraffic(nil, 24*time.Hour, now); empty.Chart() != "" {
		t.Error("a chart without traffic should render nothing (the template shows an empty state)")
	}
}

func TestNodeStates(t *testing.T) {
	now := time.Now()
	nodes := []store.Node{
		{ID: "a", LastSeen: now.Add(-5 * time.Second), Status: "ok", ConfigVersion: 10, LastPurgeID: 7},
		{ID: "b", LastSeen: now.Add(-45 * time.Second), Status: "ok", ConfigVersion: 9, LastPurgeID: 5},
		{ID: "c", LastSeen: now.Add(-10 * time.Minute), Status: "ok", ConfigVersion: 3},
		{ID: "d", LastSeen: now, Status: "error", Error: "nginx -t failed", ConfigVersion: 10, LastPurgeID: 7},
	}
	views := viewNodes(nodes, 10, now)
	wantStates := []string{"ok", "stale", "offline", "error"}
	for i, v := range views {
		if v.State != wantStates[i] {
			t.Errorf("node %s: state %q, want %q", v.ID, v.State, wantStates[i])
		}
	}
	h := summarise(views, 10)
	if h.Live != 3 || h.Applied != 2 || len(h.Laggards) != 1 || h.Laggards[0].ID != "b" || h.Offline != 1 {
		t.Errorf("summary = live %d applied %d laggards %d offline %d", h.Live, h.Applied, len(h.Laggards), h.Offline)
	}

	srv := &Server{purges: newPurgeTracker()}
	purges := srv.viewPurges([]store.Purge{{ID: 6, CreatedAt: now.Add(-3 * time.Second)}, {ID: 7, CreatedAt: now}}, views, now)
	if purges[0].Done != 2 || purges[0].Total != 3 || purges[0].Complete() {
		t.Errorf("purge 6: %d/%d", purges[0].Done, purges[0].Total)
	}
	views[1].LastPurgeID = 7
	purges = srv.viewPurges([]store.Purge{{ID: 6, CreatedAt: now.Add(-3 * time.Second)}}, views, now)
	if !purges[0].Complete() || purges[0].Took != 3*time.Second {
		t.Errorf("purge 6 after catch-up: complete=%v took=%v", purges[0].Complete(), purges[0].Took)
	}

	// Purge 5 is first seen when every live node has applied it already, so
	// how long it took is unknown.
	purges = srv.viewPurges([]store.Purge{{ID: 5, CreatedAt: now.Add(-30 * time.Second)}}, views, now)
	if !purges[0].Complete() || purges[0].Took != 0 {
		t.Errorf("purge first seen complete: took=%v, want unknown (0)", purges[0].Took)
	}
}

func TestRegions(t *testing.T) {
	now := time.Now()
	node := func(region string, quiet time.Duration, status string) store.Node {
		return store.Node{ID: region + "-" + status, Region: region, LastSeen: now.Add(-quiet), Status: status}
	}
	tests := []struct {
		name  string
		nodes []store.Node
		want  []regionView // Tone ignored
		live  int
	}{
		{name: "empty", nodes: nil, want: nil},
		{
			name:  "all live",
			nodes: []store.Node{node("NY", time.Second, "ok"), node("DE", time.Second, "ok")},
			want:  []regionView{{Region: "DE", Live: 1, Total: 1, State: "online"}, {Region: "NY", Live: 1, Total: 1, State: "online"}},
			live:  2,
		},
		{
			name:  "one stale",
			nodes: []store.Node{node("DE", time.Second, "ok"), node("NY", time.Minute, "ok")},
			want:  []regionView{{Region: "DE", Live: 1, Total: 1, State: "online"}, {Region: "NY", Live: 1, Total: 1, State: "stale"}},
			live:  2,
		},
		{
			name: "one region fully offline",
			nodes: []store.Node{
				node("DE", time.Second, "ok"),
				node("SG", 10*time.Minute, "ok"), node("SG", time.Hour, "degraded"),
			},
			want: []regionView{{Region: "DE", Live: 1, Total: 1, State: "online"}, {Region: "SG", Live: 0, Total: 2, State: "offline"}},
			live: 1,
		},
		{
			name:  "mixed instances in one region",
			nodes: []store.Node{node("DE", time.Second, "ok"), node("DE", time.Second, "degraded"), node("DE", time.Hour, "ok")},
			want:  []regionView{{Region: "DE", Live: 2, Total: 3, State: "degraded"}},
			live:  1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := summarise(viewNodes(tt.nodes, 1, now), 1)
			if len(h.Regions) != len(tt.want) {
				t.Fatalf("regions = %+v, want %+v", h.Regions, tt.want)
			}
			for i, r := range h.Regions {
				r.Tone = ""
				if r != tt.want[i] {
					t.Errorf("region %d = %+v, want %+v", i, r, tt.want[i])
				}
			}
			if h.LiveRegions != tt.live {
				t.Errorf("live regions = %d, want %d", h.LiveRegions, tt.live)
			}
		})
	}
}

// A node that deregisters (graceful shutdown) while a purge is in flight
// stops counting: the purge completes on the remaining nodes.
func TestPurgeCompletesWhenNodeLeaves(t *testing.T) {
	now := time.Now()
	nodes := []store.Node{
		{ID: "de", Region: "DE", LastSeen: now, Status: "ok", LastPurgeID: 9, ConfigVersion: 1},
		{ID: "ny", Region: "NY", LastSeen: now, Status: "ok", LastPurgeID: 9, ConfigVersion: 1},
		{ID: "sg", Region: "SG", LastSeen: now, Status: "ok", LastPurgeID: 8, ConfigVersion: 1},
	}
	srv := &Server{purges: newPurgeTracker()}
	purge := store.Purge{ID: 9, CreatedAt: now.Add(-4 * time.Second)}

	p := srv.viewPurges([]store.Purge{purge}, viewNodes(nodes, 1, now), now)[0]
	if p.Complete() || p.Done != 2 || p.Total != 3 {
		t.Fatalf("before: %d/%d complete=%v", p.Done, p.Total, p.Complete())
	}

	h := summarise(viewNodes(nodes[:2], 1, now), 1) // sg deregistered
	p = srv.viewPurges([]store.Purge{purge}, h.Nodes, now)[0]
	if !p.Complete() || p.Done != 2 || p.Total != 2 || p.Took != 4*time.Second {
		t.Errorf("after: %d/%d complete=%v took=%v", p.Done, p.Total, p.Complete(), p.Took)
	}
	if len(h.Regions) != 2 || h.LiveRegions != 2 || h.Live != 2 || h.Applied != 2 {
		t.Errorf("after: regions=%+v live=%d applied=%d", h.Regions, h.Live, h.Applied)
	}
}

// TestNodesTable renders the nodes fragment (the same template serves the
// full page and the live refresh): the pod id is shown only when it differs
// from the node id, and the error line only when a node has an error.
func TestNodesTable(t *testing.T) {
	pages, err := parseTemplates()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	nodes := []store.Node{
		{ID: "mc-pod-1", PodID: "mc-pod-1", Region: "DE", LastSeen: now, Status: "ok", ConfigVersion: 3,
			NginxVersion: "nginx/1.27.0", PublicEndpoints: "203.0.113.7:30594,192.0.2.10:80,<b>:443"},
		{ID: "edge-ny", PodID: "pod-xyz", Region: "NY", LastSeen: now, Status: "error", ConfigVersion: 3,
			Error: "nginx -t failed: unknown directive \"proxy_cache_pathx\""},
	}
	var buf strings.Builder
	if err := pages["fragments.html"].ExecuteTemplate(&buf, "nodes", summarise(viewNodes(nodes, 3, now), 3)); err != nil {
		t.Fatal(err)
	}
	html := buf.String()

	rows := strings.Split(html, "<tr")
	row := func(id string) string {
		for _, r := range rows {
			if strings.Contains(r, ">"+id) {
				return r
			}
		}
		t.Fatalf("no row for node %s", id)
		return ""
	}
	if r := row("mc-pod-1"); strings.Contains(r, "pod mc-pod-1") || !strings.Contains(r, "nginx/1.27.0") || !strings.Contains(r, "203.0.113.7:30594,") {
		t.Errorf("node whose pod id equals its id: want endpoints and nginx, no pod line; got %s", r)
	}
	// The endpoints may wrap only after a comma, and stay escaped.
	if r := row("mc-pod-1"); !strings.Contains(r, ">203.0.113.7:30594,<wbr>192.0.2.10:80,<wbr>&lt;b&gt;:443</span> · nginx/1.27.0</div>") {
		t.Errorf("second line: want endpoints · nginx; got %s", r)
	}
	if r := row("edge-ny"); !strings.Contains(r, `<div class="muted node-meta">pod pod-xyz</div>`) {
		t.Errorf("node with its own pod id: want a second line with just %q; got %s", "pod pod-xyz", r)
	}
	if n := strings.Count(html, `class="node-error"`); n != 1 {
		t.Errorf("%d error lines, want 1 (only edge-ny has an error)", n)
	}
	if !strings.Contains(html, "unknown directive &#34;proxy_cache_pathx&#34;") {
		t.Error("error text missing or not escaped")
	}
	if n := strings.Count(html, `class="has-error"`); n != 1 {
		t.Errorf("%d rows marked has-error, want 1", n)
	}
	if strings.Contains(html, "<th>pod</th>") || strings.Contains(html, "last error</th>") || strings.Contains(html, "<th>nginx</th>") {
		t.Error("pod, nginx and last error are no longer columns")
	}
}

func TestCommaBreaks(t *testing.T) {
	tests := map[string]string{
		"":                  "",
		"203.0.113.7:30594": "203.0.113.7:30594",
		"a:1,b:2,c:3":       "a:1,<wbr>b:2,<wbr>c:3",
		`<script>,"x"&y`:    "&lt;script&gt;,<wbr>&#34;x&#34;&amp;y",
		"trailing,":         "trailing,<wbr>",
	}
	for in, want := range tests {
		if got := string(commaBreaks(in)); got != want {
			t.Errorf("commaBreaks(%q) = %q, want %q", in, got, want)
		}
	}
}
