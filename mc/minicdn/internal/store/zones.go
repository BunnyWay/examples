package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Zone is one site served by the CDN: a set of hostnames in front of an
// origin, plus caching options.
type Zone struct {
	ID        int64    `json:"id"`
	Name      string   `json:"name"`
	Hostnames []string `json:"hostnames"`
	OriginURL string   `json:"origin_url"`
	// OriginHost is the Host header sent to the origin; empty means the
	// origin URL's own host.
	OriginHost   string `json:"origin_host"`
	Enabled      bool   `json:"enabled"`
	CacheEnabled bool   `json:"cache_enabled"`
	// CacheTTLSeconds applies when the origin sends no caching headers, or
	// always when OverrideOriginTTL is set.
	CacheTTLSeconds   int  `json:"cache_ttl_seconds"`
	OverrideOriginTTL bool `json:"override_origin_ttl"`
	IgnoreQueryString bool `json:"ignore_query_string"`
	ServeStale        bool `json:"serve_stale"`
	Compression       bool `json:"compression"`
	ForceHTTPS        bool `json:"force_https"`
	AutoTLS           bool `json:"auto_tls"`
	// CacheVersion is part of the nginx cache key; PurgeAll increments it.
	CacheVersion    int64     `json:"cache_version"`
	ResponseHeaders []Header  `json:"response_headers"`
	CreatedAt       time.Time `json:"created_at"`
	UpdatedAt       time.Time `json:"updated_at"`
}

// Header is a response header added to every response of a zone.
type Header struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// zoneColumns selects a zone row plus its hostnames as a JSON array, so a
// zone and its hostnames are always read together in one consistent query.
const zoneColumns = `
	id, name, origin_url, origin_host, enabled, cache_enabled, cache_ttl_seconds,
	override_origin_ttl, ignore_query_string, serve_stale, compression,
	force_https, auto_tls, cache_version, response_headers, created_at, updated_at,
	(SELECT json_group_array(hostname)
	   FROM (SELECT hostname FROM hostnames WHERE zone_id = zones.id ORDER BY hostname))`

func scanZone(row interface{ Scan(...any) error }) (Zone, error) {
	var (
		z                    Zone
		headers, hostnames   string
		createdAt, updatedAt int64
	)
	err := row.Scan(&z.ID, &z.Name, &z.OriginURL, &z.OriginHost, &z.Enabled,
		&z.CacheEnabled, &z.CacheTTLSeconds, &z.OverrideOriginTTL,
		&z.IgnoreQueryString, &z.ServeStale, &z.Compression, &z.ForceHTTPS,
		&z.AutoTLS, &z.CacheVersion, &headers, &createdAt, &updatedAt, &hostnames)
	if err != nil {
		return Zone{}, err
	}
	if err := json.Unmarshal([]byte(headers), &z.ResponseHeaders); err != nil {
		return Zone{}, fmt.Errorf("zone %d: decode response_headers: %w", z.ID, err)
	}
	if err := json.Unmarshal([]byte(hostnames), &z.Hostnames); err != nil {
		return Zone{}, fmt.Errorf("zone %d: decode hostnames: %w", z.ID, err)
	}
	z.CreatedAt = fromUnix(createdAt)
	z.UpdatedAt = fromUnix(updatedAt)
	return z, nil
}

// ListZones returns all zones ordered by name.
func (s *Store) ListZones(ctx context.Context) ([]Zone, error) {
	zones, err := listZones(ctx, s.db, `SELECT `+zoneColumns+` FROM zones ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list zones: %w", err)
	}
	return zones, nil
}

func listZones(ctx context.Context, q querier, query string) ([]Zone, error) {
	rows, err := q.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var zones []Zone
	for rows.Next() {
		z, err := scanZone(rows)
		if err != nil {
			return nil, err
		}
		zones = append(zones, z)
	}
	return zones, rows.Err()
}

// GetZone returns the zone with the given id, or ErrNotFound.
func (s *Store) GetZone(ctx context.Context, id int64) (Zone, error) {
	z, err := getZone(ctx, s.db, id)
	if err != nil {
		return Zone{}, fmt.Errorf("get zone %d: %w", id, err)
	}
	return z, nil
}

func getZone(ctx context.Context, q querier, id int64) (Zone, error) {
	z, err := scanZone(q.QueryRowContext(ctx, `SELECT `+zoneColumns+` FROM zones WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Zone{}, ErrNotFound
	}
	return z, err
}

// CreateZone validates z, inserts it with its hostnames and updates z with
// the stored values (ID, CacheVersion, timestamps).
func (s *Store) CreateZone(ctx context.Context, z *Zone) error {
	if err := s.validateZone(z); err != nil {
		return err
	}
	headers, err := json.Marshal(z.ResponseHeaders)
	if err != nil {
		return err
	}
	now := time.Now().Unix()

	err = s.inTx(ctx, func(tx querier) error {
		if err := checkHostnamesFree(ctx, tx, 0, z.Hostnames); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			INSERT INTO zones (name, origin_url, origin_host, enabled, cache_enabled,
				cache_ttl_seconds, override_origin_ttl, ignore_query_string, serve_stale,
				compression, force_https, auto_tls, response_headers, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			z.Name, z.OriginURL, z.OriginHost, z.Enabled, z.CacheEnabled,
			z.CacheTTLSeconds, z.OverrideOriginTTL, z.IgnoreQueryString, z.ServeStale,
			z.Compression, z.ForceHTTPS, z.AutoTLS, string(headers), now, now)
		if err != nil {
			return zoneWriteError(err, z.Name)
		}
		id, err := res.LastInsertId()
		if err != nil {
			return err
		}
		if err := insertHostnames(ctx, tx, id, z.Hostnames); err != nil {
			return err
		}
		*z, err = getZone(ctx, tx, id)
		return err
	})
	if err != nil {
		return fmt.Errorf("create zone: %w", err)
	}
	return nil
}

// UpdateZone validates z and overwrites the stored zone with id z.ID,
// replacing its hostnames and response headers. CacheVersion is not
// changed here; use PurgeAll. z is updated with the stored values.
func (s *Store) UpdateZone(ctx context.Context, z *Zone) error {
	if err := s.validateZone(z); err != nil {
		return err
	}
	headers, err := json.Marshal(z.ResponseHeaders)
	if err != nil {
		return err
	}

	err = s.inTx(ctx, func(tx querier) error {
		if err := checkHostnamesFree(ctx, tx, z.ID, z.Hostnames); err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `
			UPDATE zones SET name = ?, origin_url = ?, origin_host = ?, enabled = ?,
				cache_enabled = ?, cache_ttl_seconds = ?, override_origin_ttl = ?,
				ignore_query_string = ?, serve_stale = ?, compression = ?,
				force_https = ?, auto_tls = ?, response_headers = ?, updated_at = ?
			WHERE id = ?`,
			z.Name, z.OriginURL, z.OriginHost, z.Enabled, z.CacheEnabled,
			z.CacheTTLSeconds, z.OverrideOriginTTL, z.IgnoreQueryString, z.ServeStale,
			z.Compression, z.ForceHTTPS, z.AutoTLS, string(headers), time.Now().Unix(), z.ID)
		if err != nil {
			return zoneWriteError(err, z.Name)
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrNotFound
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM hostnames WHERE zone_id = ?`, z.ID); err != nil {
			return err
		}
		if err := insertHostnames(ctx, tx, z.ID, z.Hostnames); err != nil {
			return err
		}
		if err := s.deleteOrphans(ctx, tx); err != nil {
			return err
		}
		*z, err = getZone(ctx, tx, z.ID)
		return err
	})
	if err != nil {
		return fmt.Errorf("update zone: %w", err)
	}
	return nil
}

// DeleteZone removes a zone together with its hostnames, purge log, traffic
// statistics and the certificates and ACME challenges of its hostnames.
func (s *Store) DeleteZone(ctx context.Context, id int64) error {
	err := s.inTx(ctx, func(tx querier) error {
		res, err := tx.ExecContext(ctx, `DELETE FROM zones WHERE id = ?`, id)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrNotFound
		}
		// Children are deleted explicitly instead of relying on ON DELETE
		// CASCADE, because foreign key enforcement is a per-connection
		// setting we cannot guarantee over HTTP.
		for _, stmt := range []string{
			`DELETE FROM hostnames WHERE zone_id = ?`,
			`DELETE FROM purges WHERE zone_id = ?`,
			`DELETE FROM stats_minute WHERE zone_id = ?`,
		} {
			if _, err := tx.ExecContext(ctx, stmt, id); err != nil {
				return err
			}
		}
		return s.deleteOrphans(ctx, tx)
	})
	if err != nil {
		return fmt.Errorf("delete zone %d: %w", id, err)
	}
	return nil
}

// checkHostnamesFree returns a ConflictError naming the zone that already
// owns one of hostnames. zoneID is the zone being saved (0 for a new zone).
func checkHostnamesFree(ctx context.Context, q querier, zoneID int64, hostnames []string) error {
	args := []any{zoneID}
	for _, h := range hostnames {
		args = append(args, h)
	}
	var hostname, zoneName string
	err := q.QueryRowContext(ctx, `
		SELECT h.hostname, z.name FROM hostnames h JOIN zones z ON z.id = h.zone_id
		WHERE h.zone_id <> ? AND h.hostname IN (`+placeholders(len(hostnames))+`)
		ORDER BY h.hostname LIMIT 1`, args...).Scan(&hostname, &zoneName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	return &ConflictError{
		Field: "hostnames",
		Msg:   fmt.Sprintf("%s is already used by zone %q", hostname, zoneName),
	}
}

func insertHostnames(ctx context.Context, tx querier, zoneID int64, hostnames []string) error {
	var args []any
	for _, h := range hostnames {
		args = append(args, h, zoneID)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO hostnames (hostname, zone_id) VALUES `+valueRows(len(hostnames), 2), args...)
	if isUniqueViolation(err, "hostnames.hostname") {
		// Only reachable if another writer claimed the hostname after
		// checkHostnamesFree ran.
		return &ConflictError{Field: "hostnames", Msg: "a hostname is already used by another zone"}
	}
	return err
}

// deleteOrphans removes certificates and challenges whose hostname no
// longer belongs to any zone. The admin hostname belongs to no zone but is
// still in use, so it is kept.
func (s *Store) deleteOrphans(ctx context.Context, tx querier) error {
	for _, stmt := range []string{
		`DELETE FROM certificates WHERE hostname NOT IN (SELECT hostname FROM hostnames) AND hostname <> ?`,
		`DELETE FROM acme_challenges WHERE hostname NOT IN (SELECT hostname FROM hostnames) AND hostname <> ?`,
	} {
		if _, err := tx.ExecContext(ctx, stmt, s.adminHostname); err != nil {
			return err
		}
	}
	return nil
}

// validateZone is z.Validate plus the one rule that depends on the store's
// configuration: a zone cannot claim the admin hostname, which would hand
// its certificate (and its traffic on the edges) to that zone.
func (s *Store) validateZone(z *Zone) error {
	err := z.Validate()
	if s.adminHostname == "" || !slices.Contains(z.Hostnames, s.adminHostname) {
		return err
	}
	var errs ValidationErrors
	errors.As(err, &errs)
	errs.add("hostnames", "%s is the hostname of the admin UI (ADMIN_HOSTNAME) and cannot be used by a zone", s.adminHostname)
	return errs
}

func zoneWriteError(err error, name string) error {
	if isUniqueViolation(err, "zones.name") {
		return &ConflictError{Field: "name", Msg: fmt.Sprintf("zone name %q is already taken", name)}
	}
	return err
}
