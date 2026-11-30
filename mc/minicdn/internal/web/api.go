package web

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"minicdn/internal/store"
)

// The JSON API mirrors the UI for scripts and CI: zones, purges, nodes,
// stats. Every error has the same shape:
//
//	{"error": {"code": "validation_failed", "message": "...",
//	           "fields": [{"field": "origin_url", "message": "..."}]}}

type apiError struct {
	Code    string       `json:"code"`
	Message string       `json:"message"`
	Fields  []fieldError `json:"fields,omitempty"`
}

type fieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	enc.Encode(v)
}

func writeAPIError(w http.ResponseWriter, status int, code, msg string, fields []fieldError) {
	writeJSON(w, status, map[string]apiError{"error": {Code: code, Message: msg, Fields: fields}})
}

// apiStoreError maps store errors to status codes.
func (s *Server) apiStoreError(w http.ResponseWriter, r *http.Request, err error) {
	var verrs store.ValidationErrors
	var conflict *store.ConflictError
	switch {
	case errors.As(err, &verrs):
		fields := make([]fieldError, len(verrs))
		for i, e := range verrs {
			fields[i] = fieldError{Field: e.Field, Message: e.Msg}
		}
		writeAPIError(w, http.StatusUnprocessableEntity, "validation_failed", "the request has invalid fields", fields)
	case errors.As(err, &conflict):
		writeAPIError(w, http.StatusConflict, "conflict", conflict.Msg,
			[]fieldError{{Field: conflict.Field, Message: conflict.Msg}})
	case errors.Is(err, store.ErrNotFound):
		writeAPIError(w, http.StatusNotFound, "not_found", "no such zone", nil)
	default:
		s.log.Error("api request failed", "method", r.Method, "path", r.URL.Path, "err", err)
		writeAPIError(w, http.StatusInternalServerError, "internal", "internal error, see the control plane logs", nil)
	}
}

// requireToken checks the bearer token. Without API_TOKEN the API does not
// exist, so we answer 404 rather than invite token guessing.
func (s *Server) requireToken(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.APIToken == "" {
			writeAPIError(w, http.StatusNotFound, "api_disabled", "the API is disabled; set API_TOKEN to enable it", nil)
			return
		}
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		got := sha256.Sum256([]byte(token))
		want := sha256.Sum256([]byte(s.cfg.APIToken))
		if !ok || subtle.ConstantTimeCompare(got[:], want[:]) != 1 {
			w.Header().Set("WWW-Authenticate", `Bearer realm="minicdn"`)
			writeAPIError(w, http.StatusUnauthorized, "unauthorized", "missing or invalid bearer token", nil)
			return
		}
		next(w, r)
	}
}

// decodeJSON reads a JSON body into v, rejecting unknown fields so typos do
// not silently do nothing.
func decodeJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		writeAPIError(w, http.StatusBadRequest, "bad_request", "invalid JSON body: "+err.Error(), nil)
		return false
	}
	return true
}

func (s *Server) apiZone(w http.ResponseWriter, r *http.Request) (store.Zone, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "not_found", "no such zone", nil)
		return store.Zone{}, false
	}
	z, err := s.store.GetZone(r.Context(), id)
	if err != nil {
		s.apiStoreError(w, r, err)
		return store.Zone{}, false
	}
	return z, true
}

func (s *Server) apiListZones(w http.ResponseWriter, r *http.Request) {
	zones, err := s.store.ListZones(r.Context())
	if err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	if zones == nil {
		zones = []store.Zone{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"zones": zones})
}

// apiCreateZone starts from the same defaults as the UI form, so a minimal
// request needs only name, hostnames and origin_url.
func (s *Server) apiCreateZone(w http.ResponseWriter, r *http.Request) {
	z := newZoneDefaults
	if !decodeJSON(w, r, &z) {
		return
	}
	z.ID = 0
	if err := s.store.CreateZone(r.Context(), &z); err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	s.log.Info("zone created", "zone", z.Name, "id", z.ID, "via", "api")
	s.zoneSaved(store.Zone{}, z)
	w.Header().Set("Location", fmt.Sprintf("/api/v1/zones/%d", z.ID))
	writeJSON(w, http.StatusCreated, z)
}

func (s *Server) apiGetZone(w http.ResponseWriter, r *http.Request) {
	if z, ok := s.apiZone(w, r); ok {
		writeJSON(w, http.StatusOK, z)
	}
}

// apiUpdateZone decodes the body over the stored zone: fields that are left
// out keep their current value. Read-only fields (id, cache_version,
// timestamps) are accepted, so a GET response can be edited and sent back,
// but ignored.
func (s *Server) apiUpdateZone(w http.ResponseWriter, r *http.Request) {
	z, ok := s.apiZone(w, r)
	if !ok {
		return
	}
	old := z
	old.Hostnames = slices.Clone(z.Hostnames) // decoding reuses the slice
	if !decodeJSON(w, r, &z) {
		return
	}
	z.ID = old.ID
	if err := s.store.UpdateZone(r.Context(), &z); err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	s.log.Info("zone updated", "zone", z.Name, "id", z.ID, "via", "api")
	s.zoneSaved(old, z)
	writeJSON(w, http.StatusOK, z)
}

func (s *Server) apiDeleteZone(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeAPIError(w, http.StatusNotFound, "not_found", "no such zone", nil)
		return
	}
	if err := s.store.DeleteZone(r.Context(), id); err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	s.log.Info("zone deleted", "id", id, "via", "api")
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) apiPurge(w http.ResponseWriter, r *http.Request) {
	z, ok := s.apiZone(w, r)
	if !ok {
		return
	}
	var req struct {
		Kind    store.PurgeKind `json:"kind"`
		Pattern string          `json:"pattern"`
	}
	if !decodeJSON(w, r, &req) {
		return
	}
	p, err := s.purge(r, z, req.Kind, req.Pattern)
	if err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	writeJSON(w, http.StatusCreated, p)
}

type apiPurge struct {
	store.Purge
	NodesDone  int  `json:"nodes_done"`
	NodesTotal int  `json:"nodes_total"` // live nodes
	Complete   bool `json:"complete"`
	// TookSeconds is an upper bound on the time to reach every live node,
	// known only if the control plane saw the purge both incomplete and
	// complete (by this or an earlier request); otherwise null.
	TookSeconds *float64 `json:"took_seconds"`
}

func (s *Server) apiListPurges(w http.ResponseWriter, r *http.Request) {
	z, ok := s.apiZone(w, r)
	if !ok {
		return
	}
	now := time.Now()
	h, err := s.health(r.Context(), now)
	if err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	purges, err := s.store.RecentPurges(r.Context(), z.ID, 50)
	if err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	out := []apiPurge{}
	for _, p := range s.viewPurges(purges, h.Nodes, now) {
		ap := apiPurge{Purge: p.Purge, NodesDone: p.Done, NodesTotal: p.Total, Complete: p.Complete()}
		if p.Took > 0 {
			secs := p.Took.Seconds()
			ap.TookSeconds = &secs
		}
		out = append(out, ap)
	}
	writeJSON(w, http.StatusOK, map[string]any{"purges": out})
}

type apiNode struct {
	store.Node
	State                 string `json:"state"`
	ConfigVersionsBehind  int64  `json:"config_versions_behind"`
	SecondsSinceHeartbeat int64  `json:"seconds_since_heartbeat"`
}

func (s *Server) apiNodes(w http.ResponseWriter, r *http.Request) {
	now := time.Now()
	h, err := s.health(r.Context(), now)
	if err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	out := []apiNode{}
	for _, n := range h.Nodes {
		out = append(out, apiNode{
			Node:                  n.Node,
			State:                 n.State,
			ConfigVersionsBehind:  n.Behind,
			SecondsSinceHeartbeat: int64(now.Sub(n.LastSeen).Seconds()),
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"nodes": out})
}

// apiRegions lists the regions that have reported in. It cannot list
// regions that are deployed but have never sent a heartbeat.
func (s *Server) apiRegions(w http.ResponseWriter, r *http.Request) {
	h, err := s.health(r.Context(), time.Now())
	if err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"regions": regionsJSON(h.Regions)})
}

// regionsJSON never returns nil, so the API shows [] rather than null.
func regionsJSON(regions []regionView) []regionView {
	if regions == nil {
		return []regionView{}
	}
	return regions
}

func (s *Server) apiStats(w http.ResponseWriter, r *http.Request) {
	z, ok := s.apiZone(w, r)
	if !ok {
		return
	}
	hours := 24
	if v := r.URL.Query().Get("hours"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 30*24 {
			writeAPIError(w, http.StatusBadRequest, "bad_request", "hours must be between 1 and 720", nil)
			return
		}
		hours = n
	}
	t, err := s.traffic(r.Context(), z.ID, time.Duration(hours)*time.Hour, time.Now())
	if err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"zone_id":      z.ID,
		"from":         t.From.UTC(),
		"to":           t.To.UTC(),
		"step_seconds": int(t.Step.Seconds()),
		"totals":       t.Totals,
		"series":       t.Buckets,
	})
}

func (s *Server) apiStatus(w http.ResponseWriter, r *http.Request) {
	v, err := s.store.Versions(r.Context())
	if err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	h, err := s.health(r.Context(), time.Now())
	if err != nil {
		s.apiStoreError(w, r, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"config_version":      v.ConfigVersion,
		"max_purge_id":        v.MaxPurgeID,
		"nodes":               len(h.Nodes),
		"nodes_live":          h.Live,
		"nodes_config_synced": h.Applied,
		"regions_live":        h.LiveRegions,
		"regions":             regionsJSON(h.Regions),
	})
}
