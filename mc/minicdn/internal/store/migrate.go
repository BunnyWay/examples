package store

import (
	"context"
	"fmt"
	"time"
)

// bumpConfigVersion is the body of every trigger that marks the edge
// configuration as changed. Doing it in triggers means no code path can
// forget it.
const bumpConfigVersion = `UPDATE meta SET value = CAST(value AS INTEGER) + 1 WHERE key = 'config_version';`

// migrations is append-only: migrations[i] brings the schema to version i+1.
// Each statement is its own string because trigger bodies contain semicolons.
var migrations = [][]string{
	{
		`CREATE TABLE meta (
			key   TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)`,
		`INSERT INTO meta (key, value) VALUES ('config_version', '1')`,

		`CREATE TABLE zones (
			id                  INTEGER PRIMARY KEY AUTOINCREMENT,
			name                TEXT NOT NULL UNIQUE,
			origin_url          TEXT NOT NULL,
			origin_host         TEXT NOT NULL DEFAULT '',
			enabled             INTEGER NOT NULL,
			cache_enabled       INTEGER NOT NULL,
			cache_ttl_seconds   INTEGER NOT NULL,
			override_origin_ttl INTEGER NOT NULL,
			ignore_query_string INTEGER NOT NULL,
			serve_stale         INTEGER NOT NULL,
			compression         INTEGER NOT NULL,
			force_https         INTEGER NOT NULL,
			auto_tls            INTEGER NOT NULL,
			cache_version       INTEGER NOT NULL DEFAULT 1,
			response_headers    TEXT NOT NULL DEFAULT '[]',
			created_at          INTEGER NOT NULL,
			updated_at          INTEGER NOT NULL
		)`,

		// The cascade is a safety net only: foreign_keys is a per-connection
		// pragma, so the code deletes child rows explicitly.
		`CREATE TABLE hostnames (
			hostname TEXT PRIMARY KEY,
			zone_id  INTEGER NOT NULL REFERENCES zones (id) ON DELETE CASCADE
		)`,
		`CREATE INDEX hostnames_zone_id ON hostnames (zone_id)`,

		`CREATE TABLE certificates (
			hostname        TEXT PRIMARY KEY,
			cert_pem        TEXT NOT NULL DEFAULT '',
			key_pem         TEXT NOT NULL DEFAULT '',
			not_after       INTEGER NOT NULL DEFAULT 0,
			issued_at       INTEGER NOT NULL DEFAULT 0,
			status          TEXT NOT NULL CHECK (status IN ('pending', 'issued', 'failed')),
			last_error      TEXT NOT NULL DEFAULT '',
			attempts        INTEGER NOT NULL DEFAULT 0,
			next_attempt_at INTEGER NOT NULL DEFAULT 0,
			updated_at      INTEGER NOT NULL
		)`,

		`CREATE TABLE acme_challenges (
			token      TEXT PRIMARY KEY,
			key_auth   TEXT NOT NULL,
			hostname   TEXT NOT NULL,
			created_at INTEGER NOT NULL
		)`,

		// AUTOINCREMENT guarantees ids are never reused, so an edge's "last
		// applied purge id" stays meaningful even after rows are deleted.
		`CREATE TABLE purges (
			id         INTEGER PRIMARY KEY AUTOINCREMENT,
			zone_id    INTEGER NOT NULL,
			kind       TEXT NOT NULL CHECK (kind IN ('url', 'prefix', 'all')),
			pattern    TEXT NOT NULL DEFAULT '',
			created_at INTEGER NOT NULL
		)`,
		`CREATE INDEX purges_zone_id ON purges (zone_id, id)`,

		`CREATE TABLE nodes (
			id             TEXT PRIMARY KEY,
			region         TEXT NOT NULL,
			started_at     INTEGER NOT NULL,
			last_seen      INTEGER NOT NULL,
			config_version INTEGER NOT NULL,
			last_purge_id  INTEGER NOT NULL,
			status         TEXT NOT NULL,
			error          TEXT NOT NULL,
			cache_bytes    INTEGER NOT NULL,
			nginx_version  TEXT NOT NULL
		)`,

		// No foreign key: an edge may flush counters for a zone that was
		// deleted a moment ago, and that must not fail the whole batch.
		`CREATE TABLE stats_minute (
			zone_id  INTEGER NOT NULL,
			node_id  TEXT NOT NULL,
			minute   INTEGER NOT NULL,
			requests INTEGER NOT NULL,
			hits     INTEGER NOT NULL,
			bytes    INTEGER NOT NULL,
			s2xx     INTEGER NOT NULL,
			s3xx     INTEGER NOT NULL,
			s4xx     INTEGER NOT NULL,
			s5xx     INTEGER NOT NULL,
			PRIMARY KEY (zone_id, node_id, minute)
		)`,
		`CREATE INDEX stats_minute_minute ON stats_minute (minute)`,

		`CREATE TRIGGER zones_insert AFTER INSERT ON zones BEGIN ` + bumpConfigVersion + ` END`,
		`CREATE TRIGGER zones_update AFTER UPDATE ON zones BEGIN ` + bumpConfigVersion + ` END`,
		`CREATE TRIGGER zones_delete AFTER DELETE ON zones BEGIN ` + bumpConfigVersion + ` END`,
		`CREATE TRIGGER hostnames_insert AFTER INSERT ON hostnames BEGIN ` + bumpConfigVersion + ` END`,
		`CREATE TRIGGER hostnames_update AFTER UPDATE ON hostnames BEGIN ` + bumpConfigVersion + ` END`,
		`CREATE TRIGGER hostnames_delete AFTER DELETE ON hostnames BEGIN ` + bumpConfigVersion + ` END`,
		`CREATE TRIGGER certificates_insert AFTER INSERT ON certificates BEGIN ` + bumpConfigVersion + ` END`,
		`CREATE TRIGGER certificates_delete AFTER DELETE ON certificates BEGIN ` + bumpConfigVersion + ` END`,
		// Status, error and retry bookkeeping change often and do not affect
		// nginx, so only a change of the certificate material counts.
		`CREATE TRIGGER certificates_update AFTER UPDATE OF cert_pem, key_pem ON certificates
			WHEN OLD.cert_pem IS NOT NEW.cert_pem OR OLD.key_pem IS NOT NEW.key_pem
			BEGIN ` + bumpConfigVersion + ` END`,
	},
	{
		// What the platform tells each container about itself (Magic
		// Containers app metadata), reported with every heartbeat.
		`ALTER TABLE nodes ADD COLUMN app_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE nodes ADD COLUMN pod_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE nodes ADD COLUMN zone TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE nodes ADD COLUMN pod_ip TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE nodes ADD COLUMN host_ip TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE nodes ADD COLUMN public_endpoints TEXT NOT NULL DEFAULT ''`,
	},
}

// Migrate brings the schema up to date. It is safe to run on every start,
// and from several instances at once: each migration re-checks, inside its
// write transaction, whether another instance applied it first. Only the
// control plane should call it; edges use WaitForSchema.
func (s *Store) Migrate(ctx context.Context) error {
	return s.migrate(ctx, len(migrations))
}

// migrate applies migrations up to and including version target.
func (s *Store) migrate(ctx context.Context, target int) error {
	_, err := s.db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			version    INTEGER PRIMARY KEY,
			applied_at INTEGER NOT NULL
		)`)
	if err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	current, err := s.SchemaVersion(ctx)
	if err != nil {
		return err
	}
	for i := current; i < target; i++ {
		version := i + 1
		err := s.inTx(ctx, func(tx querier) error {
			// BEGIN IMMEDIATE holds the write lock, so this answer cannot
			// change before we commit.
			var done bool
			err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) > 0 FROM schema_migrations WHERE version = ?`, version).Scan(&done)
			if err != nil || done {
				return err
			}
			for _, stmt := range migrations[i] {
				if _, err := tx.ExecContext(ctx, stmt); err != nil {
					return err
				}
			}
			_, err = tx.ExecContext(ctx,
				`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
				version, time.Now().Unix())
			return err
		})
		if err != nil {
			return fmt.Errorf("apply migration %d: %w", version, err)
		}
	}
	return nil
}

// SchemaVersion returns the version of the newest applied migration, or 0
// for an empty database.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var exists bool
	err := s.db.QueryRowContext(ctx, `
		SELECT COUNT(*) > 0 FROM sqlite_master
		WHERE type = 'table' AND name = 'schema_migrations'`).Scan(&exists)
	if err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	if !exists {
		return 0, nil
	}

	var version int
	err = s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) FROM schema_migrations`).Scan(&version)
	if err != nil {
		return 0, fmt.Errorf("read schema version: %w", err)
	}
	return version, nil
}

// WaitForSchema blocks until the control plane has migrated the database to
// at least the version this binary was built with, checking every interval.
// Errors while checking are retried until ctx is done.
func (s *Store) WaitForSchema(ctx context.Context, interval time.Duration) error {
	want := len(migrations)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		version, err := s.SchemaVersion(ctx)
		if err == nil && version >= want {
			return nil
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("waiting for schema version %d (have %d, last error: %v): %w",
				want, version, err, ctx.Err())
		case <-ticker.C:
		}
	}
}
