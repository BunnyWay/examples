package edge

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"os"
	"slices"
	"testing"
	"time"

	"minicdn/internal/store"
)

// TestLeaveAfterHeartbeatsStop follows the graceful shutdown order of Run:
// stop the heartbeat loop, then leave. No heartbeat may re-create the row.
// It needs a database, like the store tests (MINICDN_TEST_DB_URL).
func TestLeaveAfterHeartbeatsStop(t *testing.T) {
	url := os.Getenv("MINICDN_TEST_DB_URL")
	if url == "" {
		t.Skip("MINICDN_TEST_DB_URL not set")
	}
	ctx := context.Background()
	db, err := store.Open(ctx, url, "")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.Migrate(ctx); err != nil {
		t.Fatal(err)
	}

	id := fmt.Sprintf("leave-test-%08x", rand.Uint32())
	a := &Agent{
		cfg:           Config{NodeID: id, Region: "test"},
		log:           slog.New(slog.NewTextHandler(io.Discard, nil)),
		stats:         newStats(),
		heartbeatWake: make(chan struct{}, 1),
	}
	a.db.Store(db)
	listed := func() bool {
		nodes, err := db.ListNodes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return slices.ContainsFunc(nodes, func(n store.Node) bool { return n.ID == id })
	}

	loopCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		a.heartbeatLoop(loopCtx, db)
		close(done)
	}()
	for !listed() {
		time.Sleep(20 * time.Millisecond)
	}

	wake(a.heartbeatWake) // a heartbeat queued right at shutdown
	cancel()
	<-done
	a.leave()

	time.Sleep(200 * time.Millisecond)
	if listed() {
		t.Error("node is still registered after a graceful shutdown")
	}
}
