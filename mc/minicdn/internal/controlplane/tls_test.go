package controlplane

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"sync"
	"testing"
	"time"

	"minicdn/internal/store"
)

// Like the store tests, these run against a real sqld:
//
//	MINICDN_TEST_DB_URL=http://127.0.0.1:18081 go test ./internal/controlplane
//
// They share the one shared self-signed certificate of the test database,
// so they must not run in parallel.

func testStore(t *testing.T) *store.Store {
	t.Helper()
	url := os.Getenv("MINICDN_TEST_DB_URL")
	if url == "" {
		t.Skip("MINICDN_TEST_DB_URL not set")
	}
	ctx := context.Background()
	st, err := store.Open(ctx, url, os.Getenv("MINICDN_TEST_DB_TOKEN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	// Start every test without a shared certificate. An empty value is
	// never valid, so the next load replaces it.
	if err := st.SetMeta(ctx, selfSignedKey, ""); err != nil {
		t.Fatal(err)
	}
	return st
}

func discardLog() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func fingerprint(c *tls.Certificate) [32]byte { return sha256.Sum256(c.Certificate[0]) }

func randomHostname() string { return fmt.Sprintf("admin-%08x.example.test", rand.Uint32()) }

// The certificate gets better as more becomes available: in-memory before
// the database, then the shared self-signed one, then the issued one.
func TestCertificateSelectionOrder(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	admin := randomHostname()
	st.SetAdminHostname(admin)
	t.Cleanup(func() { st.DeleteCertificate(context.Background(), admin) })
	cfg := Config{AdminHostname: admin, AnycastIP: "203.0.113.5"}

	src, err := newCertSource(cfg, discardLog())
	if err != nil {
		t.Fatal(err)
	}
	ephemeral, _ := src.GetCertificate(nil)
	for _, name := range []string{admin, "203.0.113.5", "localhost", "127.0.0.1", "::1"} {
		if err := ephemeral.Leaf.VerifyHostname(name); err != nil {
			t.Errorf("ephemeral certificate: %v", err)
		}
	}

	kind, shared, err := loadAdminCertificate(ctx, st, admin, src.names, time.Now(), discardLog())
	if err != nil || kind != certShared {
		t.Fatalf("without an issued certificate: %q, %v; want %q", kind, err, certShared)
	}
	if fingerprint(shared) == fingerprint(ephemeral) {
		t.Error("the shared certificate is the ephemeral one")
	}
	if shared.Leaf.PublicKeyAlgorithm.String() != "ECDSA" {
		t.Errorf("key algorithm %s, want ECDSA", shared.Leaf.PublicKeyAlgorithm)
	}

	// A pending first issuance has no material yet: still self-signed.
	if err := st.MarkCertificatePending(ctx, admin, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if kind, _, _ := loadAdminCertificate(ctx, st, admin, src.names, time.Now(), discardLog()); kind != certShared {
		t.Errorf("with a pending certificate: %q, want %q", kind, certShared)
	}

	// Stand-in for a Let's Encrypt certificate: any valid pair will do.
	certPEM, keyPEM, err := newSelfSigned([]string{admin}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SaveIssuedCertificate(ctx, admin, string(certPEM), string(keyPEM), time.Now().Add(selfSignedLifetime)); err != nil {
		t.Fatal(err)
	}
	kind, issued, err := loadAdminCertificate(ctx, st, admin, src.names, time.Now(), discardLog())
	if err != nil || kind != certIssued {
		t.Fatalf("with an issued certificate: %q, %v; want %q", kind, err, certIssued)
	}
	if fingerprint(issued) == fingerprint(shared) {
		t.Error("the issued certificate is the shared one")
	}

	// An expired issued certificate is no better than a self-signed one.
	later := time.Now().Add(selfSignedLifetime + time.Hour)
	kind, _, err = loadAdminCertificate(ctx, st, admin, src.names, later, discardLog())
	if err != nil || kind != certShared {
		t.Errorf("with an expired issued certificate: %q, %v; want %q", kind, err, certShared)
	}

	// The refresh loop switches the served certificate.
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { src.run(runCtx, st, admin); close(done) }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if served, _ := src.GetCertificate(nil); fingerprint(served) == fingerprint(issued) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the refresh loop did not switch to the issued certificate")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// Every instance boots at once; they must all end up with one certificate.
func TestSharedCertificateConverges(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	names := selfSignedNames(Config{AdminHostname: randomHostname()})

	const instances = 8
	prints := make([][32]byte, instances)
	errs := make([]error, instances)
	var wg sync.WaitGroup
	for i := range instances {
		wg.Go(func() {
			// Separate stores, like separate instances.
			own, err := store.Open(ctx, os.Getenv("MINICDN_TEST_DB_URL"), os.Getenv("MINICDN_TEST_DB_TOKEN"))
			if err != nil {
				errs[i] = err
				return
			}
			defer own.Close()
			var cert *tls.Certificate
			_, cert, errs[i] = loadAdminCertificate(ctx, own, "", names, time.Now(), discardLog())
			if cert != nil {
				prints[i] = fingerprint(cert)
			}
		})
	}
	wg.Wait()
	for i := range instances {
		if errs[i] != nil || prints[i] != prints[0] {
			t.Errorf("instance %d: %x, %v; instance 0 got %x", i, prints[i], errs[i], prints[0])
		}
	}
	stored, err := st.GetMeta(ctx, selfSignedKey)
	if err != nil {
		t.Fatal(err)
	}
	cert, err := tls.X509KeyPair([]byte(stored), []byte(stored))
	if err != nil || fingerprint(&cert) != prints[0] {
		t.Errorf("stored certificate differs from the one served (%v)", err)
	}
}

// The shared certificate is replaced when it stops covering the configured
// names or is about to expire, and kept otherwise.
func TestSharedCertificateReplacement(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	load := func(cfg Config, now time.Time) *tls.Certificate {
		t.Helper()
		kind, cert, err := loadAdminCertificate(ctx, st, "", selfSignedNames(cfg), now, discardLog())
		if err != nil || kind != certShared {
			t.Fatalf("load: %q, %v", kind, err)
		}
		return cert
	}
	now := time.Now()
	first := load(Config{}, now)
	if again := load(Config{}, now); fingerprint(again) != fingerprint(first) {
		t.Error("an unchanged configuration replaced the certificate")
	}

	admin := randomHostname()
	withHost := load(Config{AdminHostname: admin}, now)
	if fingerprint(withHost) == fingerprint(first) || withHost.Leaf.VerifyHostname(admin) != nil {
		t.Error("a new ADMIN_HOSTNAME did not get a certificate covering it")
	}

	withIP := load(Config{AdminHostname: admin, AnycastIP: "203.0.113.5"}, now)
	if fingerprint(withIP) == fingerprint(withHost) || withIP.Leaf.VerifyHostname("203.0.113.5") != nil {
		t.Error("a new EDGE_ANYCAST_IP did not get a certificate covering it")
	}
	if !withIP.Leaf.IPAddresses[0].Equal(net.ParseIP("203.0.113.5")) {
		t.Errorf("IP SANs = %v", withIP.Leaf.IPAddresses)
	}

	// Within 30 days of expiry it is renewed.
	soon := withIP.Leaf.NotAfter.Add(-selfSignedRenewBefore + time.Hour)
	if renewed := load(Config{AdminHostname: admin, AnycastIP: "203.0.113.5"}, soon); fingerprint(renewed) == fingerprint(withIP) {
		t.Error("a certificate expiring within 30 days was kept")
	}
}

// With a database, Run soon serves the shared certificate.
func TestRunServesSharedCertificate(t *testing.T) {
	st := testStore(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	cfg := Config{
		ListenAddr:    addr,
		DatabaseURL:   os.Getenv("MINICDN_TEST_DB_URL"),
		DatabaseToken: os.Getenv("MINICDN_TEST_DB_TOKEN"),
		AdminPassword: "long-enough",
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Run(ctx, cfg, discardLog()) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Run = %v", err)
		}
	}()

	client := &http.Client{Transport: &http.Transport{
		TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		DisableKeepAlives: true,
	}}
	deadline := time.Now().Add(10 * time.Second)
	for {
		stored, _ := st.GetMeta(context.Background(), selfSignedKey)
		res, err := client.Get("https://" + addr + "/healthz")
		if err == nil {
			res.Body.Close()
			want, perr := tls.X509KeyPair([]byte(stored), []byte(stored))
			if perr == nil && res.StatusCode == http.StatusOK &&
				sha256.Sum256(res.TLS.PeerCertificates[0].Raw) == fingerprint(&want) {
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("Run did not serve the shared certificate (last error %v)", err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
