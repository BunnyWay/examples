package store

import (
	"context"
	"fmt"
	"time"
)

// Traffic holds request counters.
type Traffic struct {
	Requests int64 `json:"requests"`
	Hits     int64 `json:"hits"` // served from cache
	Bytes    int64 `json:"bytes"`
	S2xx     int64 `json:"s2xx"`
	S3xx     int64 `json:"s3xx"`
	S4xx     int64 `json:"s4xx"`
	S5xx     int64 `json:"s5xx"`
}

// TrafficRow is the traffic of one zone on one node during one minute.
type TrafficRow struct {
	ZoneID int64
	NodeID string
	Minute time.Time // truncated to the minute when stored
	Traffic
}

// ZoneTraffic is the total traffic of one zone.
type ZoneTraffic struct {
	ZoneID int64 `json:"zone_id"`
	Traffic
}

// TrafficPoint is the traffic of one time bucket.
type TrafficPoint struct {
	Time time.Time `json:"time"` // start of the bucket
	Traffic
}

// statsBatchSize keeps a multi-row insert well below SQLite's limit on bound
// parameters (10 per row).
const statsBatchSize = 500

// AddStats adds rows to the per-minute counters. Rows for the same zone,
// node and minute are summed, so an edge can flush partial minutes.
func (s *Store) AddStats(ctx context.Context, rows []TrafficRow) error {
	if len(rows) == 0 {
		return nil
	}
	err := s.inTx(ctx, func(tx querier) error {
		for start := 0; start < len(rows); start += statsBatchSize {
			batch := rows[start:min(start+statsBatchSize, len(rows))]
			args := make([]any, 0, len(batch)*10)
			for _, r := range batch {
				args = append(args, r.ZoneID, r.NodeID, r.Minute.Truncate(time.Minute).Unix(),
					r.Requests, r.Hits, r.Bytes, r.S2xx, r.S3xx, r.S4xx, r.S5xx)
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO stats_minute (zone_id, node_id, minute, requests, hits, bytes,
					s2xx, s3xx, s4xx, s5xx)
				VALUES `+valueRows(len(batch), 10)+`
				ON CONFLICT (zone_id, node_id, minute) DO UPDATE SET
					requests = requests + excluded.requests,
					hits = hits + excluded.hits,
					bytes = bytes + excluded.bytes,
					s2xx = s2xx + excluded.s2xx,
					s3xx = s3xx + excluded.s3xx,
					s4xx = s4xx + excluded.s4xx,
					s5xx = s5xx + excluded.s5xx`, args...)
			if err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("add stats: %w", err)
	}
	return nil
}

const trafficSums = `SUM(requests), SUM(hits), SUM(bytes), SUM(s2xx), SUM(s3xx), SUM(s4xx), SUM(s5xx)`

// ZoneTotals returns the traffic per zone in [from, to), summed over all
// nodes. Zones without traffic are omitted.
func (s *Store) ZoneTotals(ctx context.Context, from, to time.Time) ([]ZoneTraffic, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT zone_id, `+trafficSums+` FROM stats_minute
		WHERE minute >= ? AND minute < ?
		GROUP BY zone_id ORDER BY zone_id`, from.Unix(), to.Unix())
	if err != nil {
		return nil, fmt.Errorf("zone totals: %w", err)
	}
	defer rows.Close()

	var totals []ZoneTraffic
	for rows.Next() {
		var t ZoneTraffic
		if err := rows.Scan(&t.ZoneID, &t.Requests, &t.Hits, &t.Bytes,
			&t.S2xx, &t.S3xx, &t.S4xx, &t.S5xx); err != nil {
			return nil, err
		}
		totals = append(totals, t)
	}
	return totals, rows.Err()
}

// TrafficSeries returns the traffic in [from, to) grouped into buckets of
// step (at least one minute), summed over all nodes. zoneID 0 means all
// zones. Buckets without traffic are omitted.
func (s *Store) TrafficSeries(ctx context.Context, zoneID int64, from, to time.Time, step time.Duration) ([]TrafficPoint, error) {
	stepSec := max(int64(step/time.Second), 60)
	rows, err := s.db.QueryContext(ctx, `
		SELECT (minute / ?) * ? AS bucket, `+trafficSums+` FROM stats_minute
		WHERE minute >= ? AND minute < ? AND (? = 0 OR zone_id = ?)
		GROUP BY bucket ORDER BY bucket`,
		stepSec, stepSec, from.Unix(), to.Unix(), zoneID, zoneID)
	if err != nil {
		return nil, fmt.Errorf("traffic series: %w", err)
	}
	defer rows.Close()

	var points []TrafficPoint
	for rows.Next() {
		var (
			p      TrafficPoint
			bucket int64
		)
		if err := rows.Scan(&bucket, &p.Requests, &p.Hits, &p.Bytes,
			&p.S2xx, &p.S3xx, &p.S4xx, &p.S5xx); err != nil {
			return nil, err
		}
		p.Time = fromUnix(bucket)
		points = append(points, p)
	}
	return points, rows.Err()
}

// PruneStats deletes counters for minutes before cutoff and returns how many
// rows were removed.
func (s *Store) PruneStats(ctx context.Context, cutoff time.Time) (int64, error) {
	return s.prune(ctx, `DELETE FROM stats_minute WHERE minute < ?`, cutoff)
}
