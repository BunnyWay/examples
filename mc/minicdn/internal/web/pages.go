package web

import (
	"context"
	"net/http"
	"strconv"
	"time"

	"minicdn/internal/store"
)

const (
	trafficWindow = 24 * time.Hour
	recentPurges  = 15
)

// zoneRow is one line of a zone table.
type zoneRow struct {
	store.Zone
	Traffic   store.Traffic
	TLSIssued int
}

func (s *Server) zoneRows(ctx context.Context, now time.Time) ([]zoneRow, error) {
	zones, err := s.store.ListZones(ctx)
	if err != nil {
		return nil, err
	}
	totals, err := s.store.ZoneTotals(ctx, now.Add(-trafficWindow), now)
	if err != nil {
		return nil, err
	}
	certs, err := s.certificates(ctx)
	if err != nil {
		return nil, err
	}
	byZone := make(map[int64]store.Traffic, len(totals))
	for _, t := range totals {
		byZone[t.ZoneID] = t.Traffic
	}
	rows := make([]zoneRow, len(zones))
	for i, z := range zones {
		rows[i] = zoneRow{Zone: z, Traffic: byZone[z.ID]}
		for _, h := range z.Hostnames {
			if c, ok := certs[h]; ok && c.CertPEM != "" && c.NotAfter.After(now) {
				rows[i].TLSIssued++
			}
		}
	}
	return rows, nil
}

func (s *Server) certificates(ctx context.Context) (map[string]store.Certificate, error) {
	list, err := s.store.ListCertificates(ctx)
	if err != nil {
		return nil, err
	}
	certs := make(map[string]store.Certificate, len(list))
	for _, c := range list {
		certs[c.Hostname] = c
	}
	return certs, nil
}

func (s *Server) health(ctx context.Context, now time.Time) (health, error) {
	v, err := s.store.Versions(ctx)
	if err != nil {
		return health{}, err
	}
	nodes, err := s.store.ListNodes(ctx)
	if err != nil {
		return health{}, err
	}
	return summarise(viewNodes(nodes, v.ConfigVersion, now), v.ConfigVersion), nil
}

// traffic loads the traffic of one zone (0 for all zones) in the window
// ending at now.
func (s *Server) traffic(ctx context.Context, zoneID int64, window time.Duration, now time.Time) (traffic, error) {
	from, step := buckets(window, now)
	points, err := s.store.TrafficSeries(ctx, zoneID, from, now, step)
	if err != nil {
		return traffic{}, err
	}
	return newTraffic(points, window, now), nil
}

type overviewPage struct {
	layout
	Traffic traffic
	Zones   []zoneRow
	Health  health
}

func (s *Server) handleOverview(w http.ResponseWriter, r *http.Request) {
	p, err := s.overview(r)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "overview.html", p)
}

func (s *Server) overview(r *http.Request) (overviewPage, error) {
	ctx := r.Context()
	l, err := s.layout(r, "Overview", "overview")
	if err != nil {
		return overviewPage{}, err
	}
	p := overviewPage{layout: l}
	if p.Traffic, err = s.traffic(ctx, 0, trafficWindow, l.Now); err != nil {
		return p, err
	}
	if p.Zones, err = s.zoneRows(ctx, l.Now); err != nil {
		return p, err
	}
	p.Health, err = s.health(ctx, l.Now)
	return p, err
}

type zonesPage struct {
	layout
	Notice string
	Zones  []zoneRow
}

func (s *Server) handleZones(w http.ResponseWriter, r *http.Request) {
	l, err := s.layout(r, "Zones", "zones")
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	rows, err := s.zoneRows(r.Context(), l.Now)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "zones.html", zonesPage{layout: l, Notice: notice(r), Zones: rows})
}

// hostnamesFragment is the hostname table of a zone: DNS and TLS state.
type hostnamesFragment struct {
	ZoneID      int64
	CSRF        string
	AnycastIP   string
	ACMEEnabled bool
	AutoTLS     bool
	Hosts       []tlsView
}

func (s *Server) hostnames(ctx context.Context, z store.Zone, csrf string, now time.Time) (hostnamesFragment, error) {
	certs, err := s.certificates(ctx)
	if err != nil {
		return hostnamesFragment{}, err
	}
	return hostnamesFragment{
		ZoneID:      z.ID,
		CSRF:        csrf,
		AnycastIP:   s.cfg.AnycastIP,
		ACMEEnabled: s.cfg.ACMEEnabled,
		AutoTLS:     z.AutoTLS,
		Hosts:       viewTLS(z, certs, s.cfg.ACMEEnabled, now),
	}, nil
}

type purgesFragment struct {
	Purges []purgeView
	Live   int
}

// Pending reports whether a purge is still spreading; the live script then
// polls faster, which also makes the observed purge time tighter.
func (f purgesFragment) Pending() bool {
	for _, p := range f.Purges {
		if p.Total > 0 && !p.Complete() {
			return true
		}
	}
	return false
}

func (s *Server) purgeList(ctx context.Context, zoneID int64, h health, now time.Time) (purgesFragment, error) {
	purges, err := s.store.RecentPurges(ctx, zoneID, recentPurges)
	if err != nil {
		return purgesFragment{}, err
	}
	return purgesFragment{Purges: s.viewPurges(purges, h.Nodes, now), Live: h.Live}, nil
}

type zonePage struct {
	layout
	Zone      store.Zone
	AnycastIP string
	Notice    string
	Traffic   traffic
	Hostnames hostnamesFragment
	Health    health
	Purges    purgesFragment
	PurgeForm purgeForm
}

func (s *Server) handleZone(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zoneFromPath(w, r)
	if !ok {
		return
	}
	s.renderZone(w, r, http.StatusOK, z, purgeForm{Kind: "url"})
}

// renderZone renders the zone page; the purge handler reuses it to show a
// rejected purge with the user's input.
func (s *Server) renderZone(w http.ResponseWriter, r *http.Request, status int, z store.Zone, pf purgeForm) {
	p, err := s.zonePage(r, z)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	p.PurgeForm = pf
	s.render(w, r, status, "zone.html", p)
}

func (s *Server) zonePage(r *http.Request, z store.Zone) (zonePage, error) {
	ctx := r.Context()
	l, err := s.layout(r, z.Name, "zones")
	if err != nil {
		return zonePage{}, err
	}
	p := zonePage{layout: l, Zone: z, AnycastIP: s.cfg.AnycastIP, Notice: notice(r)}
	if p.Traffic, err = s.traffic(ctx, z.ID, trafficWindow, l.Now); err != nil {
		return p, err
	}
	if p.Hostnames, err = s.hostnames(ctx, z, l.CSRF, l.Now); err != nil {
		return p, err
	}
	if p.Health, err = s.health(ctx, l.Now); err != nil {
		return p, err
	}
	p.Purges, err = s.purgeList(ctx, z.ID, p.Health, l.Now)
	return p, err
}

// notice turns the query parameters set by our redirects into a one-line
// confirmation. (Query parameters instead of a flash cookie: nothing to
// store, and a reload shows the same page.)
func notice(r *http.Request) string {
	q := r.URL.Query()
	switch {
	case q.Has("created"):
		return "Zone created. Edges pick it up within a few seconds."
	case q.Has("saved"):
		return "Saved. Edges pick up the change within a few seconds."
	case q.Has("enabled"):
		return "Zone enabled."
	case q.Has("disabled"):
		return "Zone disabled. Edges stop serving its hostnames within a few seconds."
	case q.Has("purged"):
		if id, err := strconv.ParseInt(q.Get("purged"), 10, 64); err == nil {
			return "Purge #" + strconv.FormatInt(id, 10) + " queued."
		}
	case q.Has("retry"):
		return "Certificate retry scheduled."
	case q.Has("deleted"):
		return "Zone deleted."
	}
	return ""
}

type nodesPage struct {
	layout
	Health health
}

func (s *Server) handleNodes(w http.ResponseWriter, r *http.Request) {
	l, err := s.layout(r, "Nodes", "nodes")
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	h, err := s.health(r.Context(), l.Now)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "nodes.html", nodesPage{layout: l, Health: h})
}

// Live fragments. Each renders exactly the block the full page renders, so
// there is a single template for each.

func (s *Server) handleLiveNodes(w http.ResponseWriter, r *http.Request) {
	h, err := s.health(r.Context(), time.Now())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderFragment(w, r, "nodes", h)
}

func (s *Server) handleLiveHealth(w http.ResponseWriter, r *http.Request) {
	h, err := s.health(r.Context(), time.Now())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderFragment(w, r, "health", h)
}

func (s *Server) handleLiveHostnames(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zoneFromPath(w, r)
	if !ok {
		return
	}
	f, err := s.hostnames(r.Context(), z, s.sessions.csrfToken(sessionID(r.Context())), time.Now())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderFragment(w, r, "hostnames", f)
}

func (s *Server) handleLivePropagation(w http.ResponseWriter, r *http.Request) {
	h, err := s.health(r.Context(), time.Now())
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderFragment(w, r, "propagation", h)
}

func (s *Server) handleLivePurges(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	now := time.Now()
	h, err := s.health(r.Context(), now)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	f, err := s.purgeList(r.Context(), id, h, now)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderFragment(w, r, "purges", f)
}
