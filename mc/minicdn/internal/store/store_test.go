package store

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"sync"
	"testing"
	"time"
)

// Database tests run against a real libSQL server (sqld), e.g.:
//
//	docker run -d --rm --name minicdn-store-test -p 18080:8080 ghcr.io/tursodatabase/libsql-server:latest
//	MINICDN_TEST_DB_URL=http://127.0.0.1:18080 go test ./internal/store
//
// Tests share one database and must not run in parallel: the trigger tests
// compare config_version before and after an operation. Every test uses
// unique names so the suite can run repeatedly against the same server.

var (
	sharedStore *Store
	sharedErr   error
	sharedOnce  sync.Once
)

func testStore(t *testing.T) *Store {
	t.Helper()
	url := os.Getenv("MINICDN_TEST_DB_URL")
	if url == "" {
		t.Skip("MINICDN_TEST_DB_URL not set")
	}
	sharedOnce.Do(func() {
		ctx := context.Background()
		sharedStore, sharedErr = Open(ctx, url, os.Getenv("MINICDN_TEST_DB_TOKEN"))
		if sharedErr == nil {
			sharedErr = sharedStore.Migrate(ctx)
		}
	})
	if sharedErr != nil {
		t.Fatalf("open test database: %v", sharedErr)
	}
	return sharedStore
}

// unique returns prefix plus a random suffix, valid as a zone name.
func unique(prefix string) string {
	return fmt.Sprintf("%s-%08x", prefix, rand.Uint32())
}

// newZone returns a valid zone with a unique name and one hostname.
func newZone(prefix string) Zone {
	name := unique(prefix)
	return Zone{
		Name:            name,
		Hostnames:       []string{name + ".example.test"},
		OriginURL:       "https://origin.example.test",
		Enabled:         true,
		CacheEnabled:    true,
		CacheTTLSeconds: 3600,
		AutoTLS:         true,
	}
}

// createZone stores z and deletes it when the test ends.
func createZone(t *testing.T, s *Store, z Zone) Zone {
	t.Helper()
	if err := s.CreateZone(context.Background(), &z); err != nil {
		t.Fatalf("CreateZone(%s): %v", z.Name, err)
	}
	t.Cleanup(func() {
		err := s.DeleteZone(context.Background(), z.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			t.Errorf("cleanup: DeleteZone(%d): %v", z.ID, err)
		}
	})
	return z
}

func configVersion(t *testing.T, s *Store) int64 {
	t.Helper()
	v, err := s.Versions(context.Background())
	if err != nil {
		t.Fatalf("Versions: %v", err)
	}
	return v.ConfigVersion
}

func TestMigrateIsIdempotent(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if err := s.Migrate(ctx); err != nil {
			t.Fatalf("Migrate run %d: %v", i+1, err)
		}
	}
	version, err := s.SchemaVersion(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if version != len(migrations) {
		t.Errorf("SchemaVersion = %d, want %d", version, len(migrations))
	}

	waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.WaitForSchema(waitCtx, 100*time.Millisecond); err != nil {
		t.Errorf("WaitForSchema: %v", err)
	}
}

func TestMeta(t *testing.T) {
	s := testStore(t)
	ctx := context.Background()
	key := unique("test-key")

	if _, err := s.GetMeta(ctx, key); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GetMeta(missing) error = %v, want ErrNotFound", err)
	}
	for _, value := range []string{"first", "second; with 'quotes'"} {
		if err := s.SetMeta(ctx, key, value); err != nil {
			t.Fatalf("SetMeta: %v", err)
		}
		got, err := s.GetMeta(ctx, key)
		if err != nil || got != value {
			t.Errorf("GetMeta = %q, %v; want %q", got, err, value)
		}
	}
}
