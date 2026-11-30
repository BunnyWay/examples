package acme

import (
	"context"
	"io"
	"log/slog"
	"os"
	"testing"

	"minicdn/internal/store"
)

// TestPebble runs the real order flow against Pebble, the ACME test CA.
// With PEBBLE_VA_ALWAYS_VALID=1 Pebble skips the HTTP-01 request, so no edge
// is needed:
//
//	docker run -d --rm --name minicdn-pebble -p 14000:14000 -e PEBBLE_VA_ALWAYS_VALID=1 ghcr.io/letsencrypt/pebble
//	MINICDN_TEST_PEBBLE_URL=https://127.0.0.1:14000/dir MINICDN_TEST_DB_URL=... go test ./internal/acme -run Pebble
func TestPebble(t *testing.T) {
	dir := os.Getenv("MINICDN_TEST_PEBBLE_URL")
	if dir == "" {
		t.Skip("MINICDN_TEST_PEBBLE_URL not set")
	}
	st := testStore(t)
	ctx := context.Background()
	host := testZone(t, st)

	w := NewWorker(st, Config{DirectoryURL: dir, InsecureSkipVerify: true},
		slog.New(slog.NewTextHandler(io.Discard, nil)))
	w.fetch = edgeFetcher(st)     // no edge here; pretend DNS is fine
	client, err := w.account(ctx) // registers the account with Pebble
	if err != nil {
		t.Fatal(err)
	}
	if err := w.process(ctx, client, "", host); err != nil {
		t.Fatal(err)
	}
	c, err := st.GetCertificate(ctx, host)
	if err != nil {
		t.Fatal(err)
	}
	if c.Status != store.CertIssued {
		t.Fatalf("status = %s, error = %q; want issued", c.Status, c.LastError)
	}
	t.Logf("issued %s, valid until %s", host, c.NotAfter)
}
