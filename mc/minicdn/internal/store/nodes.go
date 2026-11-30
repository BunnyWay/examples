package store

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// Node is the latest heartbeat of one edge container.
type Node struct {
	ID            string    `json:"id"`
	Region        string    `json:"region"`
	StartedAt     time.Time `json:"started_at"`
	LastSeen      time.Time `json:"last_seen"`
	ConfigVersion int64     `json:"config_version"`
	LastPurgeID   int64     `json:"last_purge_id"`
	Status        string    `json:"status"`
	Error         string    `json:"error"`
	CacheBytes    int64     `json:"cache_bytes"`
	NginxVersion  string    `json:"nginx_version"`

	// Platform metadata (Magic Containers injects BUNNYNET_MC_* variables).
	// Opaque strings, empty when not running there.
	AppID           string `json:"app_id"`
	PodID           string `json:"pod_id"`
	Zone            string `json:"zone"`
	PodIP           string `json:"pod_ip"`
	HostIP          string `json:"host_ip"`
	PublicEndpoints string `json:"public_endpoints"`
}

// Heartbeat values come from the environment of the reporting container;
// they are capped so a bad value cannot bloat the table or the UI.
const (
	maxNodeField     = 128
	maxNodeEndpoints = 1024
	maxNodeError     = 2000
)

// clip shortens s to at most n bytes without splitting a UTF-8 character.
func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}

// Heartbeat inserts or replaces the row of node n. LastSeen is set to now.
func (s *Store) Heartbeat(ctx context.Context, n Node) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO nodes (id, region, started_at, last_seen, config_version,
			last_purge_id, status, error, cache_bytes, nginx_version,
			app_id, pod_id, zone, pod_ip, host_ip, public_endpoints)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET
			region = excluded.region, started_at = excluded.started_at,
			last_seen = excluded.last_seen, config_version = excluded.config_version,
			last_purge_id = excluded.last_purge_id, status = excluded.status,
			error = excluded.error, cache_bytes = excluded.cache_bytes,
			nginx_version = excluded.nginx_version, app_id = excluded.app_id,
			pod_id = excluded.pod_id, zone = excluded.zone, pod_ip = excluded.pod_ip,
			host_ip = excluded.host_ip, public_endpoints = excluded.public_endpoints`,
		clip(n.ID, maxNodeField), clip(n.Region, maxNodeField), toUnix(n.StartedAt),
		time.Now().Unix(), n.ConfigVersion, n.LastPurgeID, clip(n.Status, maxNodeField),
		clip(n.Error, maxNodeError), n.CacheBytes, clip(n.NginxVersion, maxNodeField),
		clip(n.AppID, maxNodeField), clip(n.PodID, maxNodeField), clip(n.Zone, maxNodeField),
		clip(n.PodIP, maxNodeField), clip(n.HostIP, maxNodeField),
		clip(n.PublicEndpoints, maxNodeEndpoints))
	if err != nil {
		return fmt.Errorf("heartbeat %s: %w", n.ID, err)
	}
	return nil
}

// ListNodes returns all nodes ordered by region and ID.
func (s *Store) ListNodes(ctx context.Context) ([]Node, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, region, started_at, last_seen, config_version, last_purge_id,
			status, error, cache_bytes, nginx_version,
			app_id, pod_id, zone, pod_ip, host_ip, public_endpoints
		FROM nodes ORDER BY region, id`)
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	defer rows.Close()

	var nodes []Node
	for rows.Next() {
		var (
			n                   Node
			startedAt, lastSeen int64
		)
		err := rows.Scan(&n.ID, &n.Region, &startedAt, &lastSeen, &n.ConfigVersion,
			&n.LastPurgeID, &n.Status, &n.Error, &n.CacheBytes, &n.NginxVersion,
			&n.AppID, &n.PodID, &n.Zone, &n.PodIP, &n.HostIP, &n.PublicEndpoints)
		if err != nil {
			return nil, err
		}
		n.StartedAt = fromUnix(startedAt)
		n.LastSeen = fromUnix(lastSeen)
		nodes = append(nodes, n)
	}
	return nodes, rows.Err()
}

// DeleteNode removes the row of node id, if any. An edge calls it when it
// shuts down gracefully, so a replaced instance disappears at once instead
// of lingering as stale and then offline.
func (s *Store) DeleteNode(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM nodes WHERE id = ?`, id); err != nil {
		return fmt.Errorf("delete node %s: %w", id, err)
	}
	return nil
}

// PruneNodes deletes nodes not seen since cutoff and returns how many were
// removed.
func (s *Store) PruneNodes(ctx context.Context, cutoff time.Time) (int64, error) {
	return s.prune(ctx, `DELETE FROM nodes WHERE last_seen < ?`, cutoff)
}
