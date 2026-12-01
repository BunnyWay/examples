// Package store is the shared database layer of minicdn. The control plane
// writes zones, purges and certificates through it; the edges read their
// configuration and report heartbeats and traffic through it. The database
// (libSQL over HTTP) is the only link between the two.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/tursodatabase/libsql-client-go/libsql"
)

// ErrNotFound is returned when the requested row does not exist.
var ErrNotFound = errors.New("not found")

// ConflictError reports a uniqueness conflict, such as a zone name that is
// already taken. Field names the input field the UI should highlight.
type ConflictError struct {
	Field string
	Msg   string
}

func (e *ConflictError) Error() string { return e.Field + ": " + e.Msg }

// Store wraps the database connection pool.
type Store struct {
	db *sql.DB

	// adminHostname is the control plane's own hostname (ADMIN_HOSTNAME),
	// or "". See SetAdminHostname.
	adminHostname string
}

// SetAdminHostname tells the store which hostname the admin UI is served
// on. That hostname gets a certificate like a zone hostname, but belongs
// to no zone: zones may not claim it, and its certificate and challenges
// are not removed as orphans when zones change. hostname must already be
// normalized (see NormalizeHostname). Call it right after Open, before the
// store is shared with other goroutines.
func (s *Store) SetAdminHostname(hostname string) {
	s.adminHostname = hostname
}

// Open connects to a libSQL database, e.g. "libsql://<id>.lite.bunnydb.net"
// in production or "http://localhost:8080" for a local sqld. authToken may be
// empty for servers that do not require one.
func Open(ctx context.Context, url, authToken string) (*Store, error) {
	installPipelineHostFix() // see pipelinehost.go
	var opts []libsql.Option
	if authToken != "" {
		// Equivalent to appending ?authToken=..., but keeps the secret out of
		// the URL string (and out of any error message that echoes it).
		opts = append(opts, libsql.WithAuthToken(authToken))
	}
	connector, err := libsql.NewConnector(url, opts...)
	if err != nil {
		return nil, fmt.Errorf("open database: %w", err)
	}
	db := sql.OpenDB(connector)

	// Every connection is an HTTP "stream" on the server. A handful is
	// plenty, and recycling idle ones early avoids reusing a stream the
	// server has already expired.
	db.SetMaxOpenConns(8)
	db.SetMaxIdleConns(4)
	db.SetConnMaxIdleTime(5 * time.Second)

	pingCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := db.PingContext(pingCtx); err != nil {
		db.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}
	return &Store{db: db}, nil
}

// Close closes the connection pool.
func (s *Store) Close() error {
	return s.db.Close()
}

// GetMeta returns the value stored under key in the meta table.
func (s *Store) GetMeta(ctx context.Context, key string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("get meta %q: %w", key, err)
	}
	return value, nil
}

// SetMeta stores value under key, replacing any previous value.
func (s *Store) SetMeta(ctx context.Context, key, value string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO meta (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	if err != nil {
		return fmt.Errorf("set meta %q: %w", key, err)
	}
	return nil
}

// EnsureMeta returns the value stored under key if valid accepts it.
// Otherwise it stores a new value from create and returns that. The check
// is repeated under the write lock, so when several instances call it at
// once with the same valid function, create runs once and all of them get
// the same value.
func (s *Store) EnsureMeta(ctx context.Context, key string, valid func(string) bool, create func() (string, error)) (string, error) {
	// The common case, a valid value, needs no write lock.
	if value, err := s.GetMeta(ctx, key); err == nil && valid(value) {
		return value, nil
	} else if err != nil && !errors.Is(err, ErrNotFound) {
		return "", err
	}

	var value string
	err := s.inTx(ctx, func(tx querier) error {
		err := tx.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = ?`, key).Scan(&value)
		if err == nil && valid(value) {
			return nil // another instance got here first
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if value, err = create(); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO meta (key, value) VALUES (?, ?)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
		return err
	})
	if err != nil {
		return "", fmt.Errorf("ensure meta %q: %w", key, err)
	}
	return value, nil
}

// querier is satisfied by *sql.DB and *sql.Conn, so helpers can run inside
// or outside a transaction.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// inTx runs fn in a write transaction. Over HTTP every statement is a round
// trip, so transactions are kept short.
//
// We issue BEGIN IMMEDIATE ourselves instead of using db.BeginTx: BeginTx
// sends a plain BEGIN, which starts as a reader, and SQLite then fails the
// first write with "database is locked" when another writer is active
// instead of waiting for it.
func (s *Store) inTx(ctx context.Context, fn func(tx querier) error) error {
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()

	if _, err := conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return err
	}
	err = fn(conn)
	if err == nil {
		_, err = conn.ExecContext(ctx, "COMMIT")
	}
	if err != nil {
		// ctx may be the reason we failed, so roll back without it. If even
		// that fails, drop the connection so the open transaction is not
		// reused by the pool.
		if _, rbErr := conn.ExecContext(context.WithoutCancel(ctx), "ROLLBACK"); rbErr != nil {
			_ = conn.Raw(func(any) error { return driver.ErrBadConn })
		}
		return err
	}
	return nil
}

// isUniqueViolation reports whether err is a UNIQUE constraint failure on
// column ("table.column"). The driver only gives us the SQLite message text.
func isUniqueViolation(err error, column string) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed: "+column)
}

// Timestamps are stored as unix seconds; 0 means "not set".

func toUnix(t time.Time) int64 {
	if t.IsZero() {
		return 0
	}
	return t.Unix()
}

func fromUnix(sec int64) time.Time {
	if sec == 0 {
		return time.Time{}
	}
	return time.Unix(sec, 0).UTC()
}

// placeholders returns n comma-separated question marks: "?, ?, ?".
func placeholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?, ", n), ", ")
}

// valueRows returns the VALUES list for a multi-row insert:
// valueRows(2, 3) is "(?, ?, ?), (?, ?, ?)".
func valueRows(rows, cols int) string {
	return strings.TrimSuffix(strings.Repeat("("+placeholders(cols)+"), ", rows), ", ")
}
