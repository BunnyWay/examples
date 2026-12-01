package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// adminStore opens a separate store with an admin hostname, so the shared
// test store stays without one.
func adminStore(t *testing.T) (*Store, string) {
	t.Helper()
	testStore(t) // skips without a database, and migrates it
	s, err := Open(context.Background(), os.Getenv("MINICDN_TEST_DB_URL"), os.Getenv("MINICDN_TEST_DB_TOKEN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	admin := unique("admin") + ".example.test"
	s.SetAdminHostname(admin)
	t.Cleanup(func() {
		// Nothing else removes it: it belongs to no zone.
		testStore(t).DeleteCertificate(context.Background(), admin)
	})
	return s, admin
}

func TestAdminHostnameNeedsCertificate(t *testing.T) {
	s, admin := adminStore(t)
	ctx := context.Background()

	needs := func() bool {
		t.Helper()
		hosts, err := s.HostnamesNeedingCertificate(ctx, 30*24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(hosts, admin)
	}
	if !needs() {
		t.Error("admin hostname without a certificate is not in the work list")
	}
	if err := s.SaveIssuedCertificate(ctx, admin, "C", "K", time.Now().Add(60*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if needs() {
		t.Error("admin hostname with a fresh certificate is in the work list")
	}
	if err := s.SaveIssuedCertificate(ctx, admin, "C", "K", time.Now().Add(10*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if !needs() {
		t.Error("admin hostname with an expiring certificate is not in the work list")
	}

	// The shared store has no admin hostname, so it does not ask for one.
	hosts, err := testStore(t).HostnamesNeedingCertificate(ctx, 30*24*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(hosts, "") {
		t.Error("an empty hostname is in the work list")
	}
}

// Zone changes delete the certificates and challenges of hostnames that no
// zone uses any more. The admin hostname's must survive that.
func TestZoneChangesKeepAdminCertificate(t *testing.T) {
	s, admin := adminStore(t)
	ctx := context.Background()
	if err := s.SaveIssuedCertificate(ctx, admin, "C", "K", time.Now().Add(60*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := s.PutChallenge(ctx, unique("token"), "auth", admin); err != nil {
		t.Fatal(err)
	}

	z := createZone(t, s, newZone("adminkeep"))
	z.Hostnames = []string{"other." + z.Hostnames[0]}
	if err := s.UpdateZone(ctx, &z); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteZone(ctx, z.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetCertificate(ctx, admin); err != nil {
		t.Errorf("admin certificate after zone update and delete: %v", err)
	}
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM acme_challenges WHERE hostname = ?`, admin).Scan(&n); err != nil || n != 1 {
		t.Errorf("admin challenges after zone changes: %d (%v), want 1", n, err)
	}
	s.db.ExecContext(ctx, `DELETE FROM acme_challenges WHERE hostname = ?`, admin)
}

func TestZoneCannotClaimAdminHostname(t *testing.T) {
	s, admin := adminStore(t)
	ctx := context.Background()

	z := newZone("adminclaim")
	z.Hostnames = append(z.Hostnames, " "+admin+" ")
	err := s.CreateZone(ctx, &z)
	var verrs ValidationErrors
	if !errors.As(err, &verrs) || len(verrs) != 1 || verrs[0].Field != "hostnames" {
		t.Fatalf("CreateZone with the admin hostname: %v, want one hostnames validation error", err)
	}

	// Other problems are reported together with it.
	z = newZone("adminclaim")
	z.Hostnames = append(z.Hostnames, admin)
	z.OriginURL = "ftp://x"
	if err := s.CreateZone(ctx, &z); !errors.As(err, &verrs) || len(verrs) != 2 {
		t.Errorf("CreateZone with two problems: %v", err)
	}

	z = createZone(t, s, newZone("adminclaim"))
	z.Hostnames = []string{admin}
	if err := s.UpdateZone(ctx, &z); !errors.As(err, &verrs) || verrs[0].Field != "hostnames" {
		t.Errorf("UpdateZone with the admin hostname: %v", err)
	}
}

func TestNormalizeHostname(t *testing.T) {
	if h, err := NormalizeHostname("  Admin.Example.COM "); err != nil || h != "admin.example.com" {
		t.Errorf("NormalizeHostname = %q, %v", h, err)
	}
	for _, bad := range []string{"localhost", "*.example.com", "192.0.2.1", "a_b.example.com", "example.com:8443"} {
		if _, err := NormalizeHostname(bad); err == nil {
			t.Errorf("NormalizeHostname(%q) accepted", bad)
		}
	}
}

// Instances start together and must agree on one value: create runs once.
func TestEnsureMetaConcurrent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := unique("ensure")
	t.Cleanup(func() { s.db.ExecContext(ctx, `DELETE FROM meta WHERE key = ?`, key) })

	var created atomic.Int32
	values := make([]string, 8)
	errs := make([]error, len(values))
	var wg sync.WaitGroup
	for i := range values {
		wg.Go(func() {
			values[i], errs[i] = s.EnsureMeta(ctx, key,
				func(v string) bool { return v != "" },
				func() (string, error) { return fmt.Sprintf("value-%d", created.Add(1)), nil })
		})
	}
	wg.Wait()
	for i := range values {
		if errs[i] != nil || values[i] != values[0] {
			t.Errorf("caller %d: %q, %v; caller 0 got %q", i, values[i], errs[i], values[0])
		}
	}
	if n := created.Load(); n != 1 {
		t.Errorf("create ran %d times, want 1", n)
	}

	// A value that is no longer valid is replaced.
	v, err := s.EnsureMeta(ctx, key, func(v string) bool { return v == "new" },
		func() (string, error) { return "new", nil })
	if err != nil || v != "new" {
		t.Errorf("replacement: %q, %v", v, err)
	}
	if stored, _ := s.GetMeta(ctx, key); stored != "new" {
		t.Errorf("stored %q after replacement", stored)
	}
}
