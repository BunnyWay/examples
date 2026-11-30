package store

import (
	"context"
	"os"
	"sync"
	"testing"
	"time"
)

// The migration tests need a database they may wipe, separate from the
// shared test database:
//
//	docker run -d --rm --name minicdn-migrate-test -p 18083:8080 ghcr.io/tursodatabase/libsql-server:latest
//	MINICDN_TEST_EMPTY_DB_URL=http://127.0.0.1:18083 go test ./internal/store -run Migrat
func emptyStore(t *testing.T) *Store {
	t.Helper()
	url := os.Getenv("MINICDN_TEST_EMPTY_DB_URL")
	if url == "" {
		t.Skip("MINICDN_TEST_EMPTY_DB_URL not set")
	}
	s, err := Open(context.Background(), url, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	wipe(t, s)
	return s
}

// wipe drops every trigger and table (their indexes go with them).
func wipe(t *testing.T, s *Store) {
	t.Helper()
	ctx := context.Background()
	for _, kind := range []string{"trigger", "table"} {
		rows, err := s.db.QueryContext(ctx,
			`SELECT name FROM sqlite_master WHERE type = ? AND name NOT LIKE 'sqlite_%'`, kind)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for rows.Next() {
			var name string
			rows.Scan(&name)
			names = append(names, name)
		}
		rows.Close()
		for _, name := range names {
			if _, err := s.db.ExecContext(ctx, `DROP `+kind+` "`+name+`"`); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// Every region runs a control plane, so on a fresh database several
// instances migrate at the same moment. All must succeed, and every
// migration must be applied exactly once.
func TestConcurrentMigrate(t *testing.T) {
	base := emptyStore(t)
	url := os.Getenv("MINICDN_TEST_EMPTY_DB_URL")
	const instances = 6

	for round := range 5 {
		wipe(t, base)
		stores := make([]*Store, instances)
		for i := range stores {
			s, err := Open(context.Background(), url, "")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			stores[i] = s
		}

		var wg sync.WaitGroup
		errs := make([]error, instances)
		start := make(chan struct{})
		for i, s := range stores {
			wg.Go(func() {
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				errs[i] = s.Migrate(ctx)
			})
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Errorf("round %d: instance %d: %v", round, i, err)
			}
		}

		ctx := context.Background()
		var applied, distinct int
		err := base.db.QueryRowContext(ctx,
			`SELECT COUNT(*), COUNT(DISTINCT version) FROM schema_migrations`).Scan(&applied, &distinct)
		if err != nil {
			t.Fatal(err)
		}
		if applied != len(migrations) || distinct != len(migrations) {
			t.Errorf("round %d: %d migration rows (%d distinct), want %d", round, applied, distinct, len(migrations))
		}
		v, err := base.Versions(ctx)
		if err != nil || v.ConfigVersion != 1 {
			t.Errorf("round %d: versions = %+v, %v; want config version 1", round, v, err)
		}
	}
}

// Migration 2 adds the platform metadata to nodes that already exist.
func TestMigrationAddsNodeMetadata(t *testing.T) {
	s := emptyStore(t)
	ctx := context.Background()
	if err := s.migrate(ctx, 1); err != nil {
		t.Fatal(err)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO nodes (id, region, started_at, last_seen, config_version,
			last_purge_id, status, error, cache_bytes, nginx_version)
		VALUES ('old-node', 'DE', 1, 1, 1, 0, 'ok', '', 0, 'nginx/1.30.0')`)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v != len(migrations) {
		t.Fatalf("schema version = %d, %v", v, err)
	}
	nodes, err := s.ListNodes(ctx)
	if err != nil || len(nodes) != 1 {
		t.Fatalf("ListNodes = %v, %v", nodes, err)
	}
	if n := nodes[0]; n.ID != "old-node" || n.PodID != "" || n.PublicEndpoints != "" {
		t.Errorf("migrated node = %+v", n)
	}
}
