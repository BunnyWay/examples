package store

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestGetOrCreateMeta(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := unique("test-meta")

	got, err := s.GetOrCreateMeta(ctx, key, "first")
	if err != nil || got != "first" {
		t.Fatalf("GetOrCreateMeta = %q, %v; want first", got, err)
	}
	got, err = s.GetOrCreateMeta(ctx, key, "second")
	if err != nil || got != "first" {
		t.Fatalf("second GetOrCreateMeta = %q, %v; want the stored value first", got, err)
	}
}

func TestClaimCertificate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	z := createZone(t, s, newZone("claim"))
	host := z.Hostnames[0]

	ok, err := s.ClaimCertificate(ctx, host, time.Now().Add(10*time.Minute), time.Now())
	if err != nil || !ok {
		t.Fatalf("first claim = %v, %v; want true", ok, err)
	}
	ok, err = s.ClaimCertificate(ctx, host, time.Now().Add(10*time.Minute), time.Now())
	if err != nil || ok {
		t.Fatalf("second claim while held = %v, %v; want false", ok, err)
	}

	// An abandoned claim (retry time in the past) can be taken over.
	if err := s.MarkCertificatePending(ctx, host, time.Now().Add(-time.Minute)); err != nil {
		t.Fatal(err)
	}
	ok, err = s.ClaimCertificate(ctx, host, time.Now().Add(10*time.Minute), time.Now())
	if err != nil || !ok {
		t.Fatalf("claim after expiry = %v, %v; want true", ok, err)
	}

	// A failed attempt is claimable too.
	if err := s.MarkCertificateFailed(ctx, host, "boom", time.Now()); err != nil {
		t.Fatal(err)
	}
	ok, err = s.ClaimCertificate(ctx, host, time.Now().Add(10*time.Minute), time.Now())
	if err != nil || !ok {
		t.Fatalf("claim after failure = %v, %v; want true", ok, err)
	}

	// Another instance finished the order meanwhile: a certificate valid
	// beyond the renewal point must not be ordered again.
	if err := s.SaveIssuedCertificate(ctx, host, "CERT", "KEY", time.Now().Add(60*24*time.Hour)); err != nil {
		t.Fatal(err)
	}
	ok, err = s.ClaimCertificate(ctx, host, time.Now().Add(10*time.Minute), time.Now().Add(30*24*time.Hour))
	if err != nil || ok {
		t.Fatalf("claim of a valid certificate = %v, %v; want false", ok, err)
	}
	// ... but one that is due for renewal can be claimed.
	ok, err = s.ClaimCertificate(ctx, host, time.Now().Add(10*time.Minute), time.Now().Add(90*24*time.Hour))
	if err != nil || !ok {
		t.Fatalf("claim of a certificate due for renewal = %v, %v; want true", ok, err)
	}

	// A defer from another instance must not overwrite a live claim.
	if err := s.DeferCertificate(ctx, host, "no live edge nodes", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if c, err := s.GetCertificate(ctx, host); err != nil || c.LastError != "" {
		t.Fatalf("defer overwrote a live claim: error=%q, %v", c.LastError, err)
	}
}

func TestDeferAndResetCertificate(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	z := createZone(t, s, newZone("defer"))
	host := z.Hostnames[0]

	if err := s.ResetCertificateBackoff(ctx, host); !errors.Is(err, ErrNotFound) {
		t.Fatalf("reset without row = %v; want ErrNotFound", err)
	}

	for range 3 {
		if err := s.MarkCertificateFailed(ctx, host, "boom", time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.DeferCertificate(ctx, host, "no live edge nodes", time.Now().Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	c, err := s.GetCertificate(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != CertPending || c.LastError != "no live edge nodes" || c.Attempts != 3 {
		t.Fatalf("after defer: status=%s error=%q attempts=%d; want pending, reason, 3 attempts kept",
			c.Status, c.LastError, c.Attempts)
	}

	if err := s.ResetCertificateBackoff(ctx, host); err != nil {
		t.Fatal(err)
	}
	c, err = s.GetCertificate(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	if c.Attempts != 0 || !c.NextAttemptAt.IsZero() {
		t.Fatalf("after reset: attempts=%d next=%v; want 0 and zero time", c.Attempts, c.NextAttemptAt)
	}
}
