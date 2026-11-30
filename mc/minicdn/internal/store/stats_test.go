package store

import (
	"context"
	"math/rand/v2"
	"testing"
	"time"
)

func TestStats(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	a := createZone(t, s, newZone("stats-a"))
	b := createZone(t, s, newZone("stats-b"))

	// A random hour in 2001 keeps this run's rows apart from other runs.
	base := time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(rand.IntN(365*24)) * time.Hour)
	node := unique("node")
	one := Traffic{Requests: 1, Hits: 1, Bytes: 100, S2xx: 1}

	batch := []TrafficRow{
		{ZoneID: a.ID, NodeID: node, Minute: base.Add(10 * time.Second), Traffic: one},
		{ZoneID: a.ID, NodeID: node, Minute: base.Add(50 * time.Second), Traffic: one}, // same minute, same batch
		{ZoneID: a.ID, NodeID: "other-" + node, Minute: base, Traffic: one},
		{ZoneID: a.ID, NodeID: node, Minute: base.Add(5 * time.Minute), Traffic: Traffic{Requests: 2, S5xx: 2}},
		{ZoneID: b.ID, NodeID: node, Minute: base, Traffic: Traffic{Requests: 7, S4xx: 7}},
	}
	// Flushing the same batch twice must double every counter.
	for range 2 {
		if err := s.AddStats(ctx, batch); err != nil {
			t.Fatalf("AddStats: %v", err)
		}
	}

	var requests int64
	err := s.db.QueryRowContext(ctx, `SELECT requests FROM stats_minute WHERE zone_id = ? AND node_id = ? AND minute = ?`,
		a.ID, node, base.Unix()).Scan(&requests)
	if err != nil || requests != 4 {
		t.Errorf("requests of one zone/node/minute = %d, %v; want 4", requests, err)
	}

	from, to := base, base.Add(time.Hour)
	totals, err := s.ZoneTotals(ctx, from, to)
	if err != nil {
		t.Fatalf("ZoneTotals: %v", err)
	}
	wantTotals := map[int64]Traffic{
		a.ID: {Requests: 10, Hits: 6, Bytes: 600, S2xx: 6, S5xx: 4},
		b.ID: {Requests: 14, S4xx: 14},
	}
	if len(totals) != 2 {
		t.Fatalf("ZoneTotals = %+v, want 2 zones", totals)
	}
	for _, got := range totals {
		if got.Traffic != wantTotals[got.ZoneID] {
			t.Errorf("zone %d totals = %+v, want %+v", got.ZoneID, got.Traffic, wantTotals[got.ZoneID])
		}
	}

	series, err := s.TrafficSeries(ctx, a.ID, from, to, time.Minute)
	if err != nil {
		t.Fatalf("TrafficSeries: %v", err)
	}
	wantSeries := []TrafficPoint{
		{Time: base, Traffic: Traffic{Requests: 6, Hits: 6, Bytes: 600, S2xx: 6}},
		{Time: base.Add(5 * time.Minute), Traffic: Traffic{Requests: 4, S5xx: 4}},
	}
	assertSeries(t, "zone a per minute", series, wantSeries)

	series, err = s.TrafficSeries(ctx, 0, from, to, time.Hour)
	if err != nil {
		t.Fatalf("TrafficSeries(all): %v", err)
	}
	wantSeries = []TrafficPoint{
		{Time: base, Traffic: Traffic{Requests: 24, Hits: 6, Bytes: 600, S2xx: 6, S4xx: 14, S5xx: 4}},
	}
	assertSeries(t, "all zones per hour", series, wantSeries)

	if _, err := s.PruneStats(ctx, base.Add(time.Minute)); err != nil {
		t.Fatalf("PruneStats: %v", err)
	}
	series, err = s.TrafficSeries(ctx, a.ID, from, to, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(series) != 1 || !series[0].Time.Equal(base.Add(5*time.Minute)) {
		t.Errorf("after prune series = %+v, want only the minute at +5m", series)
	}
}

func assertSeries(t *testing.T, name string, got, want []TrafficPoint) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %d points %+v, want %d", name, len(got), got, len(want))
	}
	for i := range want {
		if !got[i].Time.Equal(want[i].Time) || got[i].Traffic != want[i].Traffic {
			t.Errorf("%s[%d] = %+v, want %+v", name, i, got[i], want[i])
		}
	}
}
