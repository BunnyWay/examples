package acme

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	mrand "math/rand/v2"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	xacme "golang.org/x/crypto/acme"

	"minicdn/internal/store"
)

// Like the store tests, these run against a real sqld:
//
//	MINICDN_TEST_DB_URL=http://127.0.0.1:18081 go test ./internal/acme

var (
	sharedStore *store.Store
	sharedErr   error
	sharedOnce  sync.Once
)

func testStore(t *testing.T) *store.Store {
	t.Helper()
	url := os.Getenv("MINICDN_TEST_DB_URL")
	if url == "" {
		t.Skip("MINICDN_TEST_DB_URL not set")
	}
	sharedOnce.Do(func() {
		ctx := context.Background()
		sharedStore, sharedErr = store.Open(ctx, url, os.Getenv("MINICDN_TEST_DB_TOKEN"))
		if sharedErr == nil {
			sharedErr = sharedStore.Migrate(ctx)
		}
	})
	if sharedErr != nil {
		t.Fatalf("open test database: %v", sharedErr)
	}
	return sharedStore
}

// testZone creates an auto-TLS zone with one unique hostname and deletes it
// when the test ends.
func testZone(t *testing.T, st *store.Store) string {
	t.Helper()
	name := fmt.Sprintf("acme-%08x", mrand.Uint32())
	z := store.Zone{
		Name:            name,
		Hostnames:       []string{name + ".example.test"},
		OriginURL:       "https://origin.example.test",
		Enabled:         true,
		CacheEnabled:    true,
		CacheTTLSeconds: 3600,
		AutoTLS:         true,
	}
	if err := st.CreateZone(context.Background(), &z); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DeleteZone(context.Background(), z.ID) })
	return z.Hostnames[0]
}

func newTestWorker(st *store.Store, client Client) *Worker {
	w := NewWorker(st, Config{DirectoryURL: "https://ca.invalid/dir"}, slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.client = client
	w.fetch = edgeFetcher(st)
	return w
}

// edgeFetcher answers challenge URLs from the database, like an edge does.
func edgeFetcher(st *store.Store) Fetcher {
	return func(ctx context.Context, url string) (string, error) {
		token := url[strings.LastIndexByte(url, '/')+1:]
		c, err := st.GetChallenge(ctx, token)
		if err != nil {
			return "", fmt.Errorf("HTTP 404 for the test challenge")
		}
		return c.KeyAuth, nil
	}
}

// fakeCA implements Client. It checks that the challenge response is in the
// database when the challenge is accepted, which is what a real CA would
// fetch from an edge.
type fakeCA struct {
	st        *store.Store
	acceptErr error

	accepted     bool
	challengeSet bool // the challenge row existed at Accept time
}

const fakeToken = "tok"

func (f *fakeCA) AuthorizeOrder(ctx context.Context, id []xacme.AuthzID, opt ...xacme.OrderOption) (*xacme.Order, error) {
	return &xacme.Order{URI: "order", Status: xacme.StatusPending, AuthzURLs: []string{"authz"}, FinalizeURL: "finalize"}, nil
}

func (f *fakeCA) GetAuthorization(ctx context.Context, url string) (*xacme.Authorization, error) {
	return &xacme.Authorization{
		URI:    url,
		Status: xacme.StatusPending,
		Challenges: []*xacme.Challenge{
			{Type: "dns-01", Token: "other"},
			{Type: "http-01", Token: fakeToken, URI: "chal"},
		},
	}, nil
}

func (f *fakeCA) HTTP01ChallengeResponse(token string) (string, error) {
	return token + ".thumbprint", nil
}

func (f *fakeCA) Accept(ctx context.Context, chal *xacme.Challenge) (*xacme.Challenge, error) {
	f.accepted = true
	c, err := f.st.GetChallenge(ctx, chal.Token)
	f.challengeSet = err == nil && c.KeyAuth == fakeToken+".thumbprint"
	if f.acceptErr != nil {
		return nil, f.acceptErr
	}
	return chal, nil
}

func (f *fakeCA) WaitAuthorization(ctx context.Context, url string) (*xacme.Authorization, error) {
	return &xacme.Authorization{URI: url, Status: xacme.StatusValid}, nil
}

func (f *fakeCA) WaitOrder(ctx context.Context, url string) (*xacme.Order, error) {
	return &xacme.Order{URI: url, Status: xacme.StatusReady, FinalizeURL: "finalize"}, nil
}

func (f *fakeCA) FetchCert(ctx context.Context, url string, bundle bool) ([][]byte, error) {
	return nil, errors.New("not used")
}

// CreateOrderCert signs the CSR with a throwaway CA key.
func (f *fakeCA) CreateOrderCert(ctx context.Context, url string, csrDER []byte, bundle bool) ([][]byte, string, error) {
	csr, err := x509.ParseCertificateRequest(csrDER)
	if err != nil {
		return nil, "", err
	}
	caKey, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: csr.DNSNames[0]},
		DNSNames:     csr.DNSNames,
		NotBefore:    time.Now(),
		NotAfter:     time.Now().Add(90 * 24 * time.Hour),
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, csr.PublicKey, caKey)
	return [][]byte{der}, "cert", err
}

func TestIssueSuccess(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	host := testZone(t, st)
	ca := &fakeCA{st: st}

	if err := newTestWorker(st, ca).process(ctx, ca, "", host); err != nil {
		t.Fatal(err)
	}

	if !ca.challengeSet {
		t.Error("challenge response was not in the database when the challenge was accepted")
	}
	if _, err := st.GetChallenge(ctx, fakeToken); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("challenge not cleaned up: %v", err)
	}

	c, err := st.GetCertificate(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != store.CertIssued {
		t.Fatalf("status = %s, want issued (error %q)", c.Status, c.LastError)
	}
	if time.Until(c.NotAfter) < 89*24*time.Hour {
		t.Errorf("not_after = %v, want about 90 days from now", c.NotAfter)
	}
	block, _ := pem.Decode([]byte(c.CertPEM))
	if block == nil || block.Type != "CERTIFICATE" {
		t.Fatalf("cert PEM does not start with a certificate: %q", c.CertPEM)
	}
	keyBlock, _ := pem.Decode([]byte(c.KeyPEM))
	if keyBlock == nil {
		t.Fatal("key PEM missing")
	}
	key, err := x509.ParseECPrivateKey(keyBlock.Bytes)
	if err != nil {
		t.Fatal(err)
	}
	if key.Curve != elliptic.P256() {
		t.Errorf("key curve = %v, want P-256", key.Curve.Params().Name)
	}
}

func TestIssueFailureBacksOff(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	host := testZone(t, st)
	ca := &fakeCA{st: st, acceptErr: errors.New("connection refused")}
	w := newTestWorker(st, ca)

	for i, want := range []time.Duration{5 * time.Minute, 15 * time.Minute} {
		if err := w.process(ctx, ca, "", host); err != nil {
			t.Fatal(err)
		}
		c, err := st.GetCertificate(ctx, host)
		if err != nil {
			t.Fatal(err)
		}
		if c.Status != store.CertFailed || c.Attempts != i+1 {
			t.Fatalf("attempt %d: status=%s attempts=%d, want failed and %d", i+1, c.Status, c.Attempts, i+1)
		}
		if got := time.Until(c.NextAttemptAt); got < want-time.Minute || got > want+time.Minute {
			t.Errorf("attempt %d: next attempt in %v, want about %v", i+1, got, want)
		}
		if c.LastError == "" {
			t.Error("last error not recorded")
		}
		if _, err := st.GetChallenge(ctx, fakeToken); !errors.Is(err, store.ErrNotFound) {
			t.Errorf("challenge not cleaned up after failure: %v", err)
		}
	}
}

func TestNoLiveEdgesDefers(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	host := testZone(t, st)
	ca := &fakeCA{st: st}

	if err := newTestWorker(st, ca).process(ctx, ca, "waiting for a live edge node", host); err != nil {
		t.Fatal(err)
	}
	if ca.accepted {
		t.Error("contacted the CA although no edge could answer the challenge")
	}
	c, err := st.GetCertificate(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != store.CertPending || c.Attempts != 0 || c.LastError == "" {
		t.Errorf("status=%s attempts=%d error=%q; want pending, 0 attempts and a reason", c.Status, c.Attempts, c.LastError)
	}
}

func TestClaimedHostnameIsSkipped(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	host := testZone(t, st)
	if _, err := st.ClaimCertificate(ctx, host, time.Now().Add(time.Hour), time.Now()); err != nil {
		t.Fatal(err)
	}
	ca := &fakeCA{st: st}
	if err := newTestWorker(st, ca).process(ctx, ca, "", host); err != nil {
		t.Fatal(err)
	}
	if ca.accepted {
		t.Error("issued a hostname another attempt holds")
	}
}

func TestEdgesLive(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	err := st.Heartbeat(ctx, store.Node{ID: fmt.Sprintf("acme-test-%08x", mrand.Uint32()), Region: "test", StartedAt: time.Now()})
	if err != nil {
		t.Fatal(err)
	}
	w := newTestWorker(st, nil)
	if live, err := w.edgesLive(ctx); err != nil || !live {
		t.Errorf("edgesLive right after a heartbeat = %v, %v; want true", live, err)
	}
	w.now = func() time.Time { return time.Now().Add(time.Hour) }
	if live, err := w.edgesLive(ctx); err != nil || live {
		t.Errorf("edgesLive an hour later = %v, %v; want false", live, err)
	}
}

func TestBackoff(t *testing.T) {
	tests := []struct {
		attempts int
		want     time.Duration
	}{
		{0, 5 * time.Minute},
		{1, 15 * time.Minute},
		{2, time.Hour},
		{3, 6 * time.Hour},
		{4, 24 * time.Hour},
		{50, 24 * time.Hour},
	}
	for _, tt := range tests {
		if got := Backoff(tt.attempts); got != tt.want {
			t.Errorf("Backoff(%d) = %v, want %v", tt.attempts, got, tt.want)
		}
	}
}

func TestPreflight(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()

	tests := []struct {
		name       string
		fetch      func(st *store.Store) Fetcher
		wantIssued bool
		wantReason string
	}{
		{"reaches the edges", edgeFetcher, true, ""},
		{"points elsewhere", func(*store.Store) Fetcher {
			return func(context.Context, string) (string, error) { return "<html>parked domain</html>", nil }
		}, false, "answered the test challenge wrongly"},
		{"unreachable", func(*store.Store) Fetcher {
			return func(context.Context, string) (string, error) { return "", errors.New("its name does not resolve") }
		}, false, "its name does not resolve. Point its A record at 203.0.113.7."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			host := testZone(t, st)
			ca := &fakeCA{st: st}
			w := newTestWorker(st, ca)
			w.cfg.AnycastIP = "203.0.113.7"
			var fetched string
			inner := tt.fetch(st)
			w.fetch = func(ctx context.Context, url string) (string, error) {
				fetched = url
				return inner(ctx, url)
			}

			if err := w.process(ctx, ca, "", host); err != nil {
				t.Fatal(err)
			}
			if !strings.HasPrefix(fetched, "http://"+host+"/.well-known/acme-challenge/") {
				t.Errorf("fetched %q", fetched)
			}
			token := fetched[strings.LastIndexByte(fetched, '/')+1:]
			if _, err := st.GetChallenge(ctx, token); !errors.Is(err, store.ErrNotFound) {
				t.Errorf("test challenge not cleaned up: %v", err)
			}

			c, err := st.GetCertificate(ctx, host)
			if err != nil {
				t.Fatal(err)
			}
			if tt.wantIssued {
				if c.Status != store.CertIssued || !ca.accepted {
					t.Errorf("status %s, CA contacted %v; want issued", c.Status, ca.accepted)
				}
				return
			}
			if ca.accepted {
				t.Error("contacted the CA although the hostname does not reach the edges")
			}
			if c.Status != store.CertPending || c.Attempts != 0 || !strings.Contains(c.LastError, tt.wantReason) {
				t.Errorf("status=%s attempts=%d error=%q; want pending, 0 attempts, reason containing %q",
					c.Status, c.Attempts, c.LastError, tt.wantReason)
			}
			if wait := time.Until(c.NextAttemptAt); wait <= 0 || wait > 2*time.Minute {
				t.Errorf("next check in %v, want about a minute", wait)
			}
		})
	}
}

// The admin hostname belongs to no zone, yet the worker issues its
// certificate like any zone hostname's.
func TestIssuesAdminHostname(t *testing.T) {
	testStore(t)
	ctx := context.Background()
	st, err := store.Open(ctx, os.Getenv("MINICDN_TEST_DB_URL"), os.Getenv("MINICDN_TEST_DB_TOKEN"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	admin := fmt.Sprintf("admin-%08x.example.test", mrand.Uint32())
	st.SetAdminHostname(admin)
	t.Cleanup(func() { st.DeleteCertificate(context.Background(), admin) })

	node := fmt.Sprintf("acme-test-%08x", mrand.Uint32())
	if err := st.Heartbeat(ctx, store.Node{ID: node, Region: "test", StartedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.DeleteNode(context.Background(), node) })

	ca := &fakeCA{st: st}
	if err := newTestWorker(st, ca).RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	c, err := st.GetCertificate(ctx, admin)
	if err != nil || c.Status != store.CertIssued || c.CertPEM == "" {
		t.Fatalf("admin certificate after a run: %+v, %v", c, err)
	}
}
