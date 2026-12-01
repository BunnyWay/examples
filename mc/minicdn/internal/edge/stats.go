package edge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"sync"
	"time"

	"minicdn/internal/store"
)

// nginx sends one access log line per request over UDP syslog to the agent:
// no log files to rotate, and nginx never blocks on a slow consumer. UDP on
// localhost can drop lines under heavy load; for traffic graphs that is an
// acceptable trade.

// maxPendingRows bounds the counters kept while the database is
// unreachable. Beyond it, traffic for new (zone, minute) pairs is dropped.
const maxPendingRows = 10000

// accessLine is one line of the minicdn_stats log_format.
type accessLine struct {
	Zone   string  `json:"zone"`
	Status int     `json:"status"`
	Bytes  int64   `json:"bytes"`
	Cache  string  `json:"cache"`
	TS     float64 `json:"ts"` // $msec: unix time with millisecond resolution
}

// parseAccessLog extracts the JSON payload from a syslog message such as
// `<190>Nov 17 10:00:00 minicdn: {"zone":"3",...}`.
func parseAccessLog(msg []byte) (accessLine, error) {
	i := bytes.IndexByte(msg, '{')
	if i < 0 {
		return accessLine{}, errors.New("no JSON payload")
	}
	var l accessLine
	if err := json.Unmarshal(bytes.TrimSpace(msg[i:]), &l); err != nil {
		return accessLine{}, err
	}
	return l, nil
}

type statsKey struct {
	zoneID int64
	minute int64 // unix seconds, truncated to the minute
}

// stats aggregates access log lines into per-zone, per-minute counters.
type stats struct {
	mu      sync.Mutex
	pending map[statsKey]*store.Traffic
	dropped int64
}

func newStats() *stats {
	return &stats{pending: make(map[statsKey]*store.Traffic)}
}

func (s *stats) add(l accessLine) {
	zoneID, err := strconv.ParseInt(l.Zone, 10, 64)
	if err != nil || zoneID <= 0 {
		return // not a zone request
	}
	key := statsKey{zoneID: zoneID, minute: int64(l.TS) / 60 * 60}

	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.pending[key]
	if t == nil {
		if len(s.pending) >= maxPendingRows {
			s.dropped++
			return
		}
		t = &store.Traffic{}
		s.pending[key] = t
	}
	t.Requests++
	t.Bytes += l.Bytes
	switch l.Cache {
	case "HIT", "STALE", "UPDATING", "REVALIDATED":
		t.Hits++
	}
	switch l.Status / 100 {
	case 2:
		t.S2xx++
	case 3:
		t.S3xx++
	case 4:
		t.S4xx++
	case 5:
		t.S5xx++
	}
}

// take returns the pending counters as rows and resets them.
func (s *stats) take(nodeID string) []store.TrafficRow {
	s.mu.Lock()
	defer s.mu.Unlock()
	rows := make([]store.TrafficRow, 0, len(s.pending))
	for k, t := range s.pending {
		rows = append(rows, store.TrafficRow{ZoneID: k.zoneID, NodeID: nodeID, Minute: time.Unix(k.minute, 0), Traffic: *t})
	}
	s.pending = make(map[statsKey]*store.Traffic)
	return rows
}

// restore puts rows back after a failed flush, adding them to anything
// counted in the meantime.
func (s *stats) restore(rows []store.TrafficRow) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range rows {
		key := statsKey{zoneID: r.ZoneID, minute: r.Minute.Unix()}
		t := s.pending[key]
		if t == nil {
			t = &store.Traffic{}
			s.pending[key] = t
		}
		t.Requests += r.Requests
		t.Hits += r.Hits
		t.Bytes += r.Bytes
		t.S2xx += r.S2xx
		t.S3xx += r.S3xx
		t.S4xx += r.S4xx
		t.S5xx += r.S5xx
	}
}

// listen reads syslog datagrams from conn until it is closed.
func (s *stats) listen(conn net.PacketConn) {
	buf := make([]byte, 64*1024)
	for {
		n, _, err := conn.ReadFrom(buf)
		if err != nil {
			return
		}
		if l, err := parseAccessLog(buf[:n]); err == nil {
			s.add(l)
		}
	}
}

// flush writes the pending counters to the database. On failure they are
// kept for the next attempt; AddStats adds to existing rows, so partial
// minutes from several flushes sum up correctly.
func (s *stats) flush(ctx context.Context, db *store.Store, nodeID string) error {
	rows := s.take(nodeID)
	if len(rows) == 0 {
		return nil
	}
	if err := db.AddStats(ctx, rows); err != nil {
		s.restore(rows)
		return fmt.Errorf("flush %d stats rows: %w", len(rows), err)
	}
	return nil
}
