package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestZoneCRUD(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	in := newZone("crud")
	in.Hostnames = []string{"B." + in.Name + ".example.test", "a." + in.Name + ".example.test"}
	in.OriginURL = "https://origin.example.test/"
	in.ResponseHeaders = []Header{{Name: "X-Served-By", Value: "minicdn"}}
	z := createZone(t, s, in)

	if z.ID == 0 || z.CacheVersion != 1 || z.CreatedAt.IsZero() || z.UpdatedAt.IsZero() {
		t.Errorf("created zone = %+v, want ID, CacheVersion 1 and timestamps set", z)
	}
	wantHosts := []string{"a." + in.Name + ".example.test", "b." + in.Name + ".example.test"}
	if !slices.Equal(z.Hostnames, wantHosts) {
		t.Errorf("Hostnames = %v, want %v", z.Hostnames, wantHosts)
	}

	got, err := s.GetZone(ctx, z.ID)
	if err != nil {
		t.Fatalf("GetZone: %v", err)
	}
	if got.Name != z.Name || got.OriginURL != "https://origin.example.test" ||
		!got.Enabled || !got.AutoTLS || got.ServeStale || got.CacheTTLSeconds != 3600 ||
		!slices.Equal(got.Hostnames, wantHosts) ||
		!slices.Equal(got.ResponseHeaders, in.ResponseHeaders) {
		t.Errorf("GetZone = %+v", got)
	}

	zones, err := s.ListZones(ctx)
	if err != nil {
		t.Fatalf("ListZones: %v", err)
	}
	if !slices.ContainsFunc(zones, func(l Zone) bool { return l.ID == z.ID && len(l.Hostnames) == 2 }) {
		t.Errorf("ListZones does not contain zone %d with its hostnames", z.ID)
	}

	// Update replaces hostnames and headers but keeps id and cache version.
	z.Hostnames = []string{"c." + z.Name + ".example.test"}
	z.ResponseHeaders = nil
	z.ServeStale = true
	z.Enabled = false
	z.CacheVersion = 99 // ignored
	if err := s.UpdateZone(ctx, &z); err != nil {
		t.Fatalf("UpdateZone: %v", err)
	}
	got, err = s.GetZone(ctx, z.ID)
	if err != nil {
		t.Fatalf("GetZone: %v", err)
	}
	if !slices.Equal(got.Hostnames, z.Hostnames) || len(got.ResponseHeaders) != 0 ||
		!got.ServeStale || got.Enabled || got.CacheVersion != 1 {
		t.Errorf("after update GetZone = %+v", got)
	}

	if err := s.DeleteZone(ctx, z.ID); err != nil {
		t.Fatalf("DeleteZone: %v", err)
	}
	if _, err := s.GetZone(ctx, z.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetZone after delete error = %v, want ErrNotFound", err)
	}
	if err := s.DeleteZone(ctx, z.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("second DeleteZone error = %v, want ErrNotFound", err)
	}
}

func TestZoneNotFound(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	if _, err := s.GetZone(ctx, -1); !errors.Is(err, ErrNotFound) {
		t.Errorf("GetZone error = %v, want ErrNotFound", err)
	}
	z := newZone("missing")
	z.ID = -1
	if err := s.UpdateZone(ctx, &z); !errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateZone error = %v, want ErrNotFound", err)
	}
}

func TestZoneConflicts(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	a := createZone(t, s, newZone("conflict-a"))
	b := createZone(t, s, newZone("conflict-b"))
	versionBefore := configVersion(t, s)

	tests := []struct {
		name    string
		save    func() error
		field   string
		mention string
	}{
		{"create with taken name", func() error {
			z := newZone("x")
			z.Name = a.Name
			return s.CreateZone(ctx, &z)
		}, "name", a.Name},
		{"create with taken hostname", func() error {
			z := newZone("x")
			z.Hostnames = append(z.Hostnames, a.Hostnames[0])
			return s.CreateZone(ctx, &z)
		}, "hostnames", a.Name},
		{"rename to taken name", func() error {
			z := b
			z.Name = a.Name
			return s.UpdateZone(ctx, &z)
		}, "name", a.Name},
		{"take hostname of other zone", func() error {
			z := b
			z.Hostnames = []string{a.Hostnames[0]}
			return s.UpdateZone(ctx, &z)
		}, "hostnames", a.Hostnames[0]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := tt.save()
			var conflict *ConflictError
			if !errors.As(err, &conflict) {
				t.Fatalf("error = %v, want ConflictError", err)
			}
			if conflict.Field != tt.field || !strings.Contains(conflict.Msg, tt.mention) {
				t.Errorf("conflict = %+v, want field %q mentioning %q", conflict, tt.field, tt.mention)
			}
		})
	}

	// Failed saves are rolled back completely.
	if v := configVersion(t, s); v != versionBefore {
		t.Errorf("config_version changed from %d to %d by failed saves", versionBefore, v)
	}
	got, err := s.GetZone(ctx, b.ID)
	if err != nil || got.Name != b.Name || !slices.Equal(got.Hostnames, b.Hostnames) {
		t.Errorf("zone b changed after failed updates: %+v, %v", got, err)
	}

	// Keeping your own hostnames is not a conflict.
	b.CacheTTLSeconds = 10
	if err := s.UpdateZone(ctx, &b); err != nil {
		t.Errorf("UpdateZone keeping own hostnames: %v", err)
	}
}

func TestCreateZoneRejectsInvalidInput(t *testing.T) {
	s := testStore(t)
	z := newZone("invalid")
	z.Hostnames = []string{"evil.example.test;\n}"}
	err := s.CreateZone(context.Background(), &z)
	var verrs ValidationErrors
	if !errors.As(err, &verrs) {
		t.Fatalf("CreateZone error = %v, want ValidationErrors", err)
	}
}

func TestDeleteZoneRemovesEverything(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	z := createZone(t, s, newZone("cascade"))
	other := createZone(t, s, newZone("cascade-other"))
	host := z.Hostnames[0]
	token := unique("token")
	otherToken := unique("token")

	if _, err := s.CreatePurge(ctx, z.ID, PurgeURL, "/a"); err != nil {
		t.Fatal(err)
	}
	if err := s.AddStats(ctx, []TrafficRow{{ZoneID: z.ID, NodeID: "n1", Minute: time.Now(), Traffic: Traffic{Requests: 1}}}); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveIssuedCertificate(ctx, host, "CERT", "KEY", time.Now().Add(90*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveIssuedCertificate(ctx, other.Hostnames[0], "CERT", "KEY", time.Now().Add(90*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutChallenge(ctx, token, "auth", host); err != nil {
		t.Fatal(err)
	}
	if err := s.PutChallenge(ctx, otherToken, "auth", other.Hostnames[0]); err != nil {
		t.Fatal(err)
	}

	if err := s.DeleteZone(ctx, z.ID); err != nil {
		t.Fatalf("DeleteZone: %v", err)
	}

	leftovers := []struct {
		query string
		arg   any
	}{
		{`SELECT COUNT(*) FROM hostnames WHERE zone_id = ?`, z.ID},
		{`SELECT COUNT(*) FROM purges WHERE zone_id = ?`, z.ID},
		{`SELECT COUNT(*) FROM stats_minute WHERE zone_id = ?`, z.ID},
		{`SELECT COUNT(*) FROM certificates WHERE hostname = ?`, host},
		{`SELECT COUNT(*) FROM acme_challenges WHERE hostname = ?`, host},
	}
	for _, l := range leftovers {
		var n int
		if err := s.db.QueryRowContext(ctx, l.query, l.arg).Scan(&n); err != nil {
			t.Fatalf("%s: %v", l.query, err)
		}
		if n != 0 {
			t.Errorf("%s = %d, want 0", l.query, n)
		}
	}

	// The other zone's certificate and challenge are untouched.
	if _, err := s.GetCertificate(ctx, other.Hostnames[0]); err != nil {
		t.Errorf("other zone's certificate: %v", err)
	}
	if _, err := s.GetChallenge(ctx, otherToken); err != nil {
		t.Errorf("other zone's challenge: %v", err)
	}
}

func TestUpdateZoneRemovesCertificatesOfDroppedHostnames(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	z := newZone("drop")
	kept, dropped := "kept."+z.Name+".example.test", "dropped."+z.Name+".example.test"
	z.Hostnames = []string{kept, dropped}
	z = createZone(t, s, z)
	for _, h := range z.Hostnames {
		if err := s.SaveIssuedCertificate(ctx, h, "CERT", "KEY", time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}

	z.Hostnames = []string{kept}
	if err := s.UpdateZone(ctx, &z); err != nil {
		t.Fatalf("UpdateZone: %v", err)
	}
	if _, err := s.GetCertificate(ctx, kept); err != nil {
		t.Errorf("certificate of kept hostname: %v", err)
	}
	if _, err := s.GetCertificate(ctx, dropped); !errors.Is(err, ErrNotFound) {
		t.Errorf("certificate of dropped hostname error = %v, want ErrNotFound", err)
	}
}

// TestConcurrentWrites guards against "database is locked" errors when
// transactions and single-statement writes from several clients overlap.
func TestConcurrentWrites(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	node := unique("node")

	var wg sync.WaitGroup
	errs := make(chan error, 60)
	for range 20 {
		wg.Add(2)
		go func() {
			defer wg.Done()
			z := newZone("concurrent")
			if err := s.CreateZone(ctx, &z); err != nil {
				errs <- err
				return
			}
			errs <- s.DeleteZone(ctx, z.ID)
		}()
		go func() {
			defer wg.Done()
			errs <- s.Heartbeat(ctx, Node{ID: node, Region: "test"})
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, node); err != nil {
		t.Fatal(err)
	}
}
