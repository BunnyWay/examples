package store

import (
	"context"
	"fmt"
)

// Versions is what an edge polls every few seconds to decide whether it has
// work to do.
type Versions struct {
	// ConfigVersion changes whenever zones, hostnames or certificate
	// material change.
	ConfigVersion int64
	// MaxPurgeID is the ID of the newest purge (0 if none).
	MaxPurgeID int64
}

// Versions reads the config version and the newest purge ID in a single
// round trip.
func (s *Store) Versions(ctx context.Context) (Versions, error) {
	var v Versions
	err := s.db.QueryRowContext(ctx, `
		SELECT
			(SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'config_version'),
			(SELECT COALESCE(MAX(id), 0) FROM purges)`).Scan(&v.ConfigVersion, &v.MaxPurgeID)
	if err != nil {
		return Versions{}, fmt.Errorf("read versions: %w", err)
	}
	return v, nil
}

// Snapshot is everything an edge needs to render its nginx configuration.
type Snapshot struct {
	ConfigVersion int64
	Zones         []Zone        // enabled zones only, with hostnames
	Certificates  []Certificate // every certificate that has material
}

// Snapshot returns the current edge configuration.
//
// The driver offers no read-only transaction over HTTP, so the version is
// read before the data. A write that lands in between makes the data newer
// than the version, never older, and the edge simply sees the version change
// again on its next poll and re-renders. Reading the version last could
// instead hide a change forever.
//
// A certificate is included as long as it has material, even while its
// renewal is pending or failing, so edges keep serving the old certificate.
func (s *Store) Snapshot(ctx context.Context) (Snapshot, error) {
	var snap Snapshot
	err := s.db.QueryRowContext(ctx,
		`SELECT CAST(value AS INTEGER) FROM meta WHERE key = 'config_version'`).Scan(&snap.ConfigVersion)
	if err != nil {
		return Snapshot{}, fmt.Errorf("snapshot: read config version: %w", err)
	}

	snap.Zones, err = listZones(ctx, s.db, `SELECT `+zoneColumns+` FROM zones WHERE enabled = 1 ORDER BY name`)
	if err != nil {
		return Snapshot{}, fmt.Errorf("snapshot: list zones: %w", err)
	}

	snap.Certificates, err = listCertificates(ctx, s.db, `WHERE cert_pem <> '' ORDER BY hostname`)
	if err != nil {
		return Snapshot{}, fmt.Errorf("snapshot: list certificates: %w", err)
	}
	return snap, nil
}
