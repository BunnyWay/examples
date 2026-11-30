package web

import (
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"minicdn/internal/store"
)

// Edges heartbeat every few seconds. A node that has been quiet for a while
// is flagged, and one that has been quiet for longer no longer counts when
// we ask "has every node applied this?".
const (
	nodeStaleAfter   = 30 * time.Second
	nodeOfflineAfter = 2 * time.Minute
)

// nodeView is a node plus what we conclude from its heartbeat.
type nodeView struct {
	store.Node
	State  string // ok, stale, offline, or the status the edge reported
	Tone   string // ok, warn, bad, off: the colour of the status dot
	Behind int64  // config versions not yet applied
}

func (n nodeView) Live() bool { return n.State != "offline" }

func viewNodes(nodes []store.Node, configVersion int64, now time.Time) []nodeView {
	views := make([]nodeView, len(nodes))
	for i, n := range nodes {
		v := nodeView{Node: n, Behind: max(configVersion-n.ConfigVersion, 0)}
		quiet := now.Sub(n.LastSeen)
		switch {
		case quiet > nodeOfflineAfter:
			v.State, v.Tone = "offline", "bad"
		case quiet > nodeStaleAfter:
			v.State, v.Tone = "stale", "warn"
		case n.Status == "" || n.Status == "ok":
			v.State, v.Tone = "ok", "ok"
		case n.Status == "error" || n.Status == "failed":
			v.State, v.Tone = n.Status, "bad"
		default:
			v.State, v.Tone = n.Status, "warn"
		}
		views[i] = v
	}
	return views
}

// regionView is one region and how many of its instances are reporting.
// Only regions that have reported in are known: the deployed region list
// lives in the deploy config, which the app cannot see.
type regionView struct {
	Region string `json:"region"`
	Live   int    `json:"nodes_live"`
	Total  int    `json:"nodes_total"`
	State  string `json:"state"` // online, stale, degraded, offline
	Tone   string `json:"-"`
}

// viewRegions groups nodes by region. A region is online while all its live
// nodes are healthy, stale when every live node has gone quiet, degraded
// for any other mix, and offline when none of its nodes is live.
func viewRegions(nodes []nodeView) []regionView {
	var regions []regionView
	index := make(map[string]int)
	healthy := make(map[string]int)
	stale := make(map[string]int)
	for _, n := range nodes {
		i, ok := index[n.Region]
		if !ok {
			i = len(regions)
			index[n.Region] = i
			regions = append(regions, regionView{Region: n.Region})
		}
		regions[i].Total++
		if !n.Live() {
			continue
		}
		regions[i].Live++
		switch n.State {
		case "ok":
			healthy[n.Region]++
		case "stale":
			stale[n.Region]++
		}
	}
	for i, r := range regions {
		switch {
		case r.Live == 0:
			regions[i].State, regions[i].Tone = "offline", "bad"
		case healthy[r.Region] == r.Live:
			regions[i].State, regions[i].Tone = "online", "ok"
		case stale[r.Region] == r.Live:
			regions[i].State, regions[i].Tone = "stale", "warn"
		default:
			regions[i].State, regions[i].Tone = "degraded", "warn"
		}
	}
	slices.SortFunc(regions, func(a, b regionView) int { return strings.Compare(a.Region, b.Region) })
	return regions
}

// health summarises all nodes for the overview and the top of the nodes page.
type health struct {
	Nodes         []nodeView
	Regions       []regionView
	LiveRegions   int // regions with at least one live node
	ConfigVersion int64
	Live          int
	OK            int
	Stale         int
	Offline       int
	Applied       int        // live nodes running the current config
	Laggards      []nodeView // live nodes that are not
}

func summarise(nodes []nodeView, configVersion int64) health {
	h := health{Nodes: nodes, Regions: viewRegions(nodes), ConfigVersion: configVersion}
	for _, r := range h.Regions {
		if r.Live > 0 {
			h.LiveRegions++
		}
	}
	for _, n := range nodes {
		switch n.State {
		case "offline":
			h.Offline++
			continue
		case "stale":
			h.Stale++
		case "ok":
			h.OK++
		}
		h.Live++
		if n.Behind == 0 {
			h.Applied++
		} else {
			h.Laggards = append(h.Laggards, n)
		}
	}
	return h
}

// purgeView is a purge plus how far it has spread among live nodes.
type purgeView struct {
	store.Purge
	Done  int
	Total int
	// Took is an upper bound on how long the purge took to reach every
	// live node; zero when unknown (see purgeTracker).
	Took time.Duration
}

func (p purgeView) Complete() bool { return p.Total > 0 && p.Done == p.Total }

func (s *Server) viewPurges(purges []store.Purge, nodes []nodeView, now time.Time) []purgeView {
	views := make([]purgeView, len(purges))
	for i, p := range purges {
		v := purgeView{Purge: p}
		for _, n := range nodes {
			if !n.Live() {
				continue
			}
			v.Total++
			if n.LastPurgeID >= p.ID {
				v.Done++
			}
		}
		v.Took = s.purges.observe(p, v.Complete(), now)
		views[i] = v
	}
	return views
}

// purgeTracker times purges. Edges report only the last purge they
// applied, not when, so the control plane can only time a purge it watched:
// one it saw incomplete on an earlier check and complete on a later one.
// The time shown is then an upper bound, as tight as the polling interval.
// A purge first seen already complete gets no time at all.
type purgeTracker struct {
	mu         sync.Mutex
	incomplete map[int64]bool          // seen incomplete, not yet complete
	took       map[int64]time.Duration // observed; 0 means unknown
}

func newPurgeTracker() *purgeTracker {
	return &purgeTracker{
		incomplete: make(map[int64]bool),
		took:       make(map[int64]time.Duration),
	}
}

// observe records the state of p at now and returns how long it took to
// reach every live node, or 0 if that is unknown or not yet the case.
func (t *purgeTracker) observe(p store.Purge, complete bool, now time.Time) time.Duration {
	t.mu.Lock()
	defer t.mu.Unlock()
	if took, ok := t.took[p.ID]; ok {
		return took
	}
	if !complete {
		t.incomplete[p.ID] = true
		t.prune()
		return 0
	}
	var took time.Duration
	if t.incomplete[p.ID] {
		took = max(now.Sub(p.CreatedAt), time.Second)
		delete(t.incomplete, p.ID)
	}
	t.took[p.ID] = took
	t.prune()
	return took
}

// prune keeps memory bounded by forgetting the oldest purges; recent ones
// are the only ones anybody watches.
func (t *purgeTracker) prune() {
	const keep = 5000
	if len(t.took)+len(t.incomplete) > 2*keep {
		ids := slices.AppendSeq(slices.Collect(maps.Keys(t.took)), maps.Keys(t.incomplete))
		slices.Sort(ids)
		for _, id := range ids[:len(ids)-keep] {
			delete(t.took, id)
			delete(t.incomplete, id)
		}
	}
}

// tlsView is the certificate state of one hostname, in words.
type tlsView struct {
	Hostname string
	State    string // off, none, issued, waiting, pending, failed
	Tone     string
	Cert     store.Certificate
	// Renewing is set when a valid certificate is being replaced.
	Renewing bool
	CanRetry bool
}

func viewTLS(z store.Zone, certs map[string]store.Certificate, acmeEnabled bool, now time.Time) []tlsView {
	views := make([]tlsView, len(z.Hostnames))
	for i, h := range z.Hostnames {
		c, ok := certs[h]
		v := tlsView{Hostname: h, Cert: c}
		hasCert := ok && c.CertPEM != "" && c.NotAfter.After(now)
		switch {
		case !z.AutoTLS:
			v.State, v.Tone = "off", "off"
		case !ok:
			v.State, v.Tone = "none", "off"
		case c.Status == store.CertIssued:
			v.State, v.Tone = "issued", "ok"
		case c.Status == store.CertFailed:
			v.State, v.Tone = "failed", "bad"
			v.CanRetry = true
		case c.LastError != "":
			// Deferred without contacting the CA: DNS not pointed at the
			// edges yet, no live edge, or the CA is unreachable. Nothing is
			// wrong with the certificate itself, so this is not a failure.
			v.State, v.Tone = "waiting", "off"
			v.CanRetry = true
		default:
			v.State, v.Tone = "pending", "warn"
		}
		if hasCert && v.State != "issued" && v.State != "off" {
			// The old certificate is still being served.
			v.Renewing = true
		}
		if !acmeEnabled {
			v.CanRetry = false
		}
		views[i] = v
	}
	return views
}
