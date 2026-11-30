package web

import (
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"minicdn/internal/store"
)

// zoneForm is the zone form as the user typed it, so a rejected form can be
// shown again exactly as submitted, with errors next to each field.
type zoneForm struct {
	Name       string
	Hostnames  string // one per line
	OriginURL  string
	OriginHost string
	TTL        string

	Enabled           bool
	CacheEnabled      bool
	OverrideOriginTTL bool
	IgnoreQueryString bool
	ServeStale        bool
	Compression       bool
	ForceHTTPS        bool
	AutoTLS           bool

	Headers []store.Header
	Errors  map[string][]string // by store field name
}

// newZoneDefaults are sensible settings for a typical website.
var newZoneDefaults = store.Zone{
	Enabled:         true,
	CacheEnabled:    true,
	CacheTTLSeconds: 3600,
	ServeStale:      true,
	Compression:     true,
	AutoTLS:         true,
}

func formFromZone(z store.Zone) zoneForm {
	return zoneForm{
		Name:              z.Name,
		Hostnames:         strings.Join(z.Hostnames, "\n"),
		OriginURL:         z.OriginURL,
		OriginHost:        z.OriginHost,
		TTL:               formatTTL(z.CacheTTLSeconds),
		Enabled:           z.Enabled,
		CacheEnabled:      z.CacheEnabled,
		OverrideOriginTTL: z.OverrideOriginTTL,
		IgnoreQueryString: z.IgnoreQueryString,
		ServeStale:        z.ServeStale,
		Compression:       z.Compression,
		ForceHTTPS:        z.ForceHTTPS,
		AutoTLS:           z.AutoTLS,
		Headers:           z.ResponseHeaders,
	}
}

// parseZoneForm reads the submitted form into a zone (for the store to
// validate) and a zoneForm (to show again if it is rejected).
func parseZoneForm(r *http.Request) (store.Zone, zoneForm) {
	f := zoneForm{
		Name:              r.PostFormValue("name"),
		Hostnames:         r.PostFormValue("hostnames"),
		OriginURL:         r.PostFormValue("origin_url"),
		OriginHost:        r.PostFormValue("origin_host"),
		TTL:               r.PostFormValue("ttl"),
		Enabled:           r.PostFormValue("enabled") != "",
		CacheEnabled:      r.PostFormValue("cache_enabled") != "",
		OverrideOriginTTL: r.PostFormValue("override_origin_ttl") != "",
		IgnoreQueryString: r.PostFormValue("ignore_query_string") != "",
		ServeStale:        r.PostFormValue("serve_stale") != "",
		Compression:       r.PostFormValue("compression") != "",
		ForceHTTPS:        r.PostFormValue("force_https") != "",
		AutoTLS:           r.PostFormValue("auto_tls") != "",
		Errors:            map[string][]string{},
	}

	// Header rows arrive as parallel lists; rows left blank are dropped.
	names, values := r.PostForm["header_name"], r.PostForm["header_value"]
	for i := range min(len(names), len(values)) {
		if strings.TrimSpace(names[i]) == "" && strings.TrimSpace(values[i]) == "" {
			continue
		}
		f.Headers = append(f.Headers, store.Header{Name: names[i], Value: values[i]})
	}

	z := store.Zone{
		Name:              f.Name,
		Hostnames:         strings.Fields(f.Hostnames),
		OriginURL:         f.OriginURL,
		OriginHost:        f.OriginHost,
		Enabled:           f.Enabled,
		CacheEnabled:      f.CacheEnabled,
		OverrideOriginTTL: f.OverrideOriginTTL,
		IgnoreQueryString: f.IgnoreQueryString,
		ServeStale:        f.ServeStale,
		Compression:       f.Compression,
		ForceHTTPS:        f.ForceHTTPS,
		AutoTLS:           f.AutoTLS,
		ResponseHeaders:   slices.Clone(f.Headers),
	}
	ttl, err := parseTTL(f.TTL)
	if err != nil {
		f.Errors["cache_ttl_seconds"] = []string{"Default TTL " + err.Error() + "."}
	}
	z.CacheTTLSeconds = ttl
	return z, f
}

// addStoreError files a validation or conflict error under its field and
// reports whether err was one of those.
func (f *zoneForm) addStoreError(err error) bool {
	var verrs store.ValidationErrors
	var conflict *store.ConflictError
	switch {
	case errors.As(err, &verrs):
		for _, e := range verrs {
			f.Errors[e.Field] = append(f.Errors[e.Field], sentence(fieldLabels[e.Field], e.Msg))
		}
	case errors.As(err, &conflict):
		f.Errors[conflict.Field] = append(f.Errors[conflict.Field], sentence("", conflict.Msg))
	default:
		return false
	}
	return true
}

var fieldLabels = map[string]string{
	"name":              "Name",
	"origin_url":        "Origin URL",
	"origin_host":       "Origin host header",
	"cache_ttl_seconds": "Default TTL",
}

// sentence turns a store message like "must start with http://" into
// "Origin URL must start with http://.".
func sentence(label, msg string) string {
	first, _, _ := strings.Cut(msg, " ")
	switch {
	case label != "":
		msg = label + " " + msg
	case msg != "" && !strings.ContainsAny(first, `."`):
		// Capitalise "at least one ...", but not a hostname like "example.com".
		msg = strings.ToUpper(msg[:1]) + msg[1:]
	}
	if !strings.HasSuffix(msg, ".") {
		msg += "."
	}
	return msg
}

// zoneSaved wakes the certificate worker when saving z (old is the zone
// before, or the zero Zone for a new one) can make a hostname need a
// certificate, so issuance starts now instead of at the next tick.
func (s *Server) zoneSaved(old, z store.Zone) {
	if !z.Enabled || !z.AutoTLS {
		return
	}
	if !old.Enabled || !old.AutoTLS || !slices.Equal(old.Hostnames, z.Hostnames) {
		s.wakeACME()
	}
}

type zoneFormPage struct {
	layout
	ZoneID int64 // 0 for a new zone
	Form   zoneForm
}

func (s *Server) handleNewZone(w http.ResponseWriter, r *http.Request) {
	s.renderZoneForm(w, r, http.StatusOK, 0, formFromZone(newZoneDefaults))
}

func (s *Server) handleCreateZone(w http.ResponseWriter, r *http.Request) {
	z, f := parseZoneForm(r)
	if len(f.Errors) == 0 {
		err := s.store.CreateZone(r.Context(), &z)
		if err == nil {
			s.log.Info("zone created", "zone", z.Name, "id", z.ID)
			s.zoneSaved(store.Zone{}, z)
			http.Redirect(w, r, fmt.Sprintf("/zones/%d?created", z.ID), http.StatusSeeOther)
			return
		}
		if !f.addStoreError(err) {
			s.serverError(w, r, err)
			return
		}
	} else {
		// Validate anyway so every problem is reported at once.
		f.addStoreError(z.Validate())
	}
	s.renderZoneForm(w, r, http.StatusUnprocessableEntity, 0, f)
}

func (s *Server) handleEditZone(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zoneFromPath(w, r)
	if !ok {
		return
	}
	s.renderZoneForm(w, r, http.StatusOK, z.ID, formFromZone(z))
}

func (s *Server) handleUpdateZone(w http.ResponseWriter, r *http.Request) {
	old, ok := s.zoneFromPath(w, r)
	if !ok {
		return
	}
	z, f := parseZoneForm(r)
	z.ID = old.ID
	if len(f.Errors) == 0 {
		err := s.store.UpdateZone(r.Context(), &z)
		if err == nil {
			s.log.Info("zone updated", "zone", z.Name, "id", z.ID)
			s.zoneSaved(old, z)
			http.Redirect(w, r, fmt.Sprintf("/zones/%d?saved", z.ID), http.StatusSeeOther)
			return
		}
		if !f.addStoreError(err) {
			s.serverError(w, r, err)
			return
		}
	} else {
		f.addStoreError(z.Validate())
	}
	s.renderZoneForm(w, r, http.StatusUnprocessableEntity, old.ID, f)
}

func (s *Server) renderZoneForm(w http.ResponseWriter, r *http.Request, status int, id int64, f zoneForm) {
	title := "New zone"
	if id != 0 {
		title = "Edit " + f.Name
	}
	l, err := s.layout(r, title, "zones")
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, status, "zone_form.html", zoneFormPage{layout: l, ZoneID: id, Form: f})
}

func (s *Server) handleSetEnabled(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zoneFromPath(w, r)
	if !ok {
		return
	}
	old := z
	z.Enabled = r.PostFormValue("enabled") == "true"
	if err := s.store.UpdateZone(r.Context(), &z); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.zoneSaved(old, z)
	s.log.Info("zone enabled changed", "zone", z.Name, "enabled", z.Enabled)
	state := "disabled"
	if z.Enabled {
		state = "enabled"
	}
	http.Redirect(w, r, fmt.Sprintf("/zones/%d?%s", z.ID, state), http.StatusSeeOther)
}

type deletePage struct {
	layout
	Zone  store.Zone
	Error string
}

func (s *Server) handleDeleteForm(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zoneFromPath(w, r)
	if !ok {
		return
	}
	s.renderDelete(w, r, http.StatusOK, z, "")
}

// handleDeleteZone requires the zone name to be typed, which makes deleting
// the wrong zone by a stray click impossible without needing JavaScript.
func (s *Server) handleDeleteZone(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zoneFromPath(w, r)
	if !ok {
		return
	}
	if strings.TrimSpace(r.PostFormValue("confirm")) != z.Name {
		s.renderDelete(w, r, http.StatusUnprocessableEntity, z, "Type the zone name exactly to confirm.")
		return
	}
	if err := s.store.DeleteZone(r.Context(), z.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	s.log.Info("zone deleted", "zone", z.Name, "id", z.ID)
	http.Redirect(w, r, "/zones?deleted", http.StatusSeeOther)
}

func (s *Server) renderDelete(w http.ResponseWriter, r *http.Request, status int, z store.Zone, msg string) {
	l, err := s.layout(r, "Delete "+z.Name, "zones")
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, status, "zone_delete.html", deletePage{layout: l, Zone: z, Error: msg})
}

func (s *Server) handleRetryTLS(w http.ResponseWriter, r *http.Request) {
	z, ok := s.zoneFromPath(w, r)
	if !ok {
		return
	}
	host := r.PostFormValue("hostname")
	if !slices.Contains(z.Hostnames, host) {
		http.Error(w, "hostname is not part of this zone", http.StatusBadRequest)
		return
	}
	err := s.store.ResetCertificateBackoff(r.Context(), host)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		s.serverError(w, r, err)
		return
	}
	s.wakeACME()
	s.log.Info("certificate retry requested", "hostname", host)
	http.Redirect(w, r, fmt.Sprintf("/zones/%d?retry#hostnames", z.ID), http.StatusSeeOther)
}
