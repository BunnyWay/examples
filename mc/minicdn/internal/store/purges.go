package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// PurgeKind says how a purge pattern is matched.
type PurgeKind string

const (
	PurgeURL    PurgeKind = "url"    // one exact path (and query string)
	PurgePrefix PurgeKind = "prefix" // every path starting with the pattern
	PurgeAll    PurgeKind = "all"    // the whole zone
)

// Purge is one entry of the append-only purge log. Edges apply every entry
// with an ID greater than the last one they applied.
type Purge struct {
	ID        int64     `json:"id"`
	ZoneID    int64     `json:"zone_id"`
	Kind      PurgeKind `json:"kind"`
	Pattern   string    `json:"pattern"`
	CreatedAt time.Time `json:"created_at"`
}

// CreatePurge logs a purge for a zone. For PurgeURL and PurgePrefix the
// pattern is validated and normalized; for PurgeAll it is ignored and the
// call is the same as PurgeZone.
func (s *Store) CreatePurge(ctx context.Context, zoneID int64, kind PurgeKind, pattern string) (Purge, error) {
	switch kind {
	case PurgeAll:
		return s.PurgeZone(ctx, zoneID)
	case PurgeURL, PurgePrefix:
	default:
		return Purge{}, ValidationErrors{{Field: "kind", Msg: "must be url, prefix or all"}}
	}
	pattern, err := validatePurgePattern(kind, pattern)
	if err != nil {
		return Purge{}, err
	}

	// INSERT ... SELECT inserts nothing when the zone does not exist.
	p, err := scanPurge(s.db.QueryRowContext(ctx, `
		INSERT INTO purges (zone_id, kind, pattern, created_at)
		SELECT id, ?, ?, ? FROM zones WHERE id = ?
		RETURNING id, zone_id, kind, pattern, created_at`,
		kind, pattern, time.Now().Unix(), zoneID))
	if errors.Is(err, sql.ErrNoRows) {
		return Purge{}, fmt.Errorf("purge zone %d: %w", zoneID, ErrNotFound)
	}
	if err != nil {
		return Purge{}, fmt.Errorf("purge zone %d: %w", zoneID, err)
	}
	return p, nil
}

// PurgeZone invalidates a whole zone. Incrementing cache_version changes
// every cache key at once (and, via the zones trigger, the config version),
// so edges stop serving old objects as soon as they reload. The logged
// "all" entry lets edges also free the disk space.
func (s *Store) PurgeZone(ctx context.Context, zoneID int64) (Purge, error) {
	var p Purge
	err := s.inTx(ctx, func(tx querier) error {
		res, err := tx.ExecContext(ctx, `UPDATE zones SET cache_version = cache_version + 1 WHERE id = ?`, zoneID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrNotFound
		}
		p, err = scanPurge(tx.QueryRowContext(ctx, `
			INSERT INTO purges (zone_id, kind, pattern, created_at) VALUES (?, 'all', '', ?)
			RETURNING id, zone_id, kind, pattern, created_at`,
			zoneID, time.Now().Unix()))
		return err
	})
	if err != nil {
		return Purge{}, fmt.Errorf("purge zone %d: %w", zoneID, err)
	}
	return p, nil
}

// RecentPurges returns the newest purges of a zone, newest first.
func (s *Store) RecentPurges(ctx context.Context, zoneID int64, limit int) ([]Purge, error) {
	purges, err := listPurges(ctx, s.db, `
		SELECT id, zone_id, kind, pattern, created_at FROM purges
		WHERE zone_id = ? ORDER BY id DESC LIMIT ?`, zoneID, limit)
	if err != nil {
		return nil, fmt.Errorf("list purges of zone %d: %w", zoneID, err)
	}
	return purges, nil
}

// PurgesAfter returns up to limit purges with an ID greater than afterID, in
// the order they were created.
func (s *Store) PurgesAfter(ctx context.Context, afterID int64, limit int) ([]Purge, error) {
	purges, err := listPurges(ctx, s.db, `
		SELECT id, zone_id, kind, pattern, created_at FROM purges
		WHERE id > ? ORDER BY id LIMIT ?`, afterID, limit)
	if err != nil {
		return nil, fmt.Errorf("list purges after %d: %w", afterID, err)
	}
	return purges, nil
}

// MaxPurgeID returns the ID of the newest purge, or 0 if there is none.
func (s *Store) MaxPurgeID(ctx context.Context) (int64, error) {
	var id int64
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id), 0) FROM purges`).Scan(&id); err != nil {
		return 0, fmt.Errorf("max purge id: %w", err)
	}
	return id, nil
}

func listPurges(ctx context.Context, q querier, query string, args ...any) ([]Purge, error) {
	rows, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var purges []Purge
	for rows.Next() {
		p, err := scanPurge(rows)
		if err != nil {
			return nil, err
		}
		purges = append(purges, p)
	}
	return purges, rows.Err()
}

func scanPurge(row interface{ Scan(...any) error }) (Purge, error) {
	var (
		p         Purge
		createdAt int64
	)
	if err := row.Scan(&p.ID, &p.ZoneID, &p.Kind, &p.Pattern, &createdAt); err != nil {
		return Purge{}, err
	}
	p.CreatedAt = fromUnix(createdAt)
	return p, nil
}
