package store

import (
	"context"
	"errors"
	"testing"
)

func TestPurgeLog(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	z := createZone(t, s, newZone("purge"))

	before, err := s.MaxPurgeID(ctx)
	if err != nil {
		t.Fatalf("MaxPurgeID: %v", err)
	}

	inputs := []struct {
		kind    PurgeKind
		pattern string
		want    string
	}{
		{PurgeURL, "/index.html", "/index.html"},
		{PurgePrefix, "/img/*", "/img/"},
		{PurgeURL, "/app.js?v=2", "/app.js?v=2"},
	}
	var ids []int64
	for _, in := range inputs {
		p, err := s.CreatePurge(ctx, z.ID, in.kind, in.pattern)
		if err != nil {
			t.Fatalf("CreatePurge(%s, %q): %v", in.kind, in.pattern, err)
		}
		if p.Pattern != in.want || p.ZoneID != z.ID || p.CreatedAt.IsZero() {
			t.Errorf("CreatePurge(%s, %q) = %+v, want pattern %q", in.kind, in.pattern, p, in.want)
		}
		ids = append(ids, p.ID)
	}

	after, err := s.PurgesAfter(ctx, before, 1000)
	if err != nil {
		t.Fatalf("PurgesAfter: %v", err)
	}
	var ours []Purge
	for _, p := range after {
		if p.ZoneID == z.ID {
			ours = append(ours, p)
		}
	}
	if len(ours) != len(inputs) {
		t.Fatalf("PurgesAfter returned %d purges of the zone, want %d", len(ours), len(inputs))
	}
	for i, p := range ours {
		if p.ID != ids[i] || p.Kind != inputs[i].kind || p.Pattern != inputs[i].want {
			t.Errorf("PurgesAfter[%d] = %+v, want id %d", i, p, ids[i])
		}
	}
	for i := 1; i < len(after); i++ {
		if after[i].ID <= after[i-1].ID {
			t.Errorf("PurgesAfter not in ascending id order: %d after %d", after[i].ID, after[i-1].ID)
		}
	}

	if limited, err := s.PurgesAfter(ctx, ids[0], 1); err != nil || len(limited) != 1 || limited[0].ID <= ids[0] {
		t.Errorf("PurgesAfter(%d, 1) = %+v, %v", ids[0], limited, err)
	}

	recent, err := s.RecentPurges(ctx, z.ID, 2)
	if err != nil {
		t.Fatalf("RecentPurges: %v", err)
	}
	if len(recent) != 2 || recent[0].ID != ids[2] || recent[1].ID != ids[1] {
		t.Errorf("RecentPurges = %+v, want ids %d, %d", recent, ids[2], ids[1])
	}

	if max, err := s.MaxPurgeID(ctx); err != nil || max < ids[2] {
		t.Errorf("MaxPurgeID = %d, %v; want >= %d", max, err, ids[2])
	}
}

func TestPurgeAll(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	z := createZone(t, s, newZone("purge-all"))

	for want := int64(2); want <= 3; want++ {
		p, err := s.CreatePurge(ctx, z.ID, PurgeAll, "ignored")
		if err != nil {
			t.Fatalf("CreatePurge(all): %v", err)
		}
		if p.Kind != PurgeAll || p.Pattern != "" || p.ZoneID != z.ID {
			t.Errorf("purge = %+v", p)
		}
		got, err := s.GetZone(ctx, z.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.CacheVersion != want {
			t.Errorf("CacheVersion = %d, want %d", got.CacheVersion, want)
		}
	}
}

func TestPurgeErrors(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	z := createZone(t, s, newZone("purge-err"))

	if _, err := s.CreatePurge(ctx, -1, PurgeURL, "/a"); !errors.Is(err, ErrNotFound) {
		t.Errorf("purge of missing zone error = %v, want ErrNotFound", err)
	}
	if _, err := s.PurgeZone(ctx, -1); !errors.Is(err, ErrNotFound) {
		t.Errorf("purge all of missing zone error = %v, want ErrNotFound", err)
	}

	tests := []struct {
		kind    PurgeKind
		pattern string
	}{
		{PurgeURL, "no-slash"},
		{PurgeURL, "/a b"},
		{PurgePrefix, "/a\n"},
		{"regex", "/.*"},
	}
	for _, tt := range tests {
		_, err := s.CreatePurge(ctx, z.ID, tt.kind, tt.pattern)
		var verrs ValidationErrors
		if !errors.As(err, &verrs) {
			t.Errorf("CreatePurge(%s, %q) error = %v, want ValidationErrors", tt.kind, tt.pattern, err)
		}
	}
}
