// Package web is the control plane's admin UI and JSON API.
//
// Pages are server-rendered HTML. A small script re-fetches a few status
// fragments every few seconds, but every page works without JavaScript.
package web

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/hex"
	"errors"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"minicdn/internal/store"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Config holds the settings the UI and API need.
type Config struct {
	AdminPassword string
	APIToken      string // empty disables the API
	AnycastIP     string // shown in DNS instructions, may be empty
	ACMEEnabled   bool
}

// Server serves the UI, the API and the health check.
type Server struct {
	store    *store.Store
	cfg      Config
	log      *slog.Logger
	sessions *sessions
	limiter  *loginLimiter
	pages    map[string]*template.Template
	purges   *purgeTracker
	wakeACME func() // asks the certificate worker to run now; may be nil
	mux      *http.ServeMux
}

// New returns a server. It reads (or creates, on first start) the session
// signing secret in the database.
func New(ctx context.Context, st *store.Store, cfg Config, log *slog.Logger, wakeACME func()) (*Server, error) {
	random := make([]byte, 32)
	rand.Read(random)
	secret, err := st.GetOrCreateMeta(ctx, "session_secret", hex.EncodeToString(random))
	if err != nil {
		return nil, err
	}
	pages, err := parseTemplates()
	if err != nil {
		return nil, err
	}
	if wakeACME == nil {
		wakeACME = func() {}
	}
	s := &Server{
		store:    st,
		cfg:      cfg,
		log:      log,
		sessions: newSessions(secret, cfg.AdminPassword),
		limiter:  newLoginLimiter(),
		pages:    pages,
		purges:   newPurgeTracker(),
		wakeACME: wakeACME,
		mux:      http.NewServeMux(),
	}
	s.routes()
	return s, nil
}

func (s *Server) routes() {
	static, _ := fs.Sub(staticFS, "static")
	s.mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	s.mux.HandleFunc("GET /healthz", s.handleHealthz)

	s.mux.HandleFunc("GET /login", s.handleLoginForm)
	s.mux.HandleFunc("POST /login", s.handleLogin)
	s.mux.HandleFunc("POST /logout", s.handleLogout)

	page := func(pattern string, h http.HandlerFunc) { s.mux.HandleFunc(pattern, s.requireSession(h)) }
	page("GET /{$}", s.handleOverview)
	page("GET /zones", s.handleZones)
	page("GET /zones/new", s.handleNewZone)
	page("POST /zones", s.handleCreateZone)
	page("GET /zones/{id}", s.handleZone)
	page("GET /zones/{id}/edit", s.handleEditZone)
	page("POST /zones/{id}", s.handleUpdateZone)
	page("POST /zones/{id}/enabled", s.handleSetEnabled)
	page("GET /zones/{id}/delete", s.handleDeleteForm)
	page("POST /zones/{id}/delete", s.handleDeleteZone)
	page("POST /zones/{id}/purge", s.handlePurge)
	page("POST /zones/{id}/tls/retry", s.handleRetryTLS)
	page("GET /nodes", s.handleNodes)

	// HTML fragments for the live-update script.
	page("GET /live/nodes", s.handleLiveNodes)
	page("GET /live/health", s.handleLiveHealth)
	page("GET /live/zones/{id}/hostnames", s.handleLiveHostnames)
	page("GET /live/zones/{id}/propagation", s.handleLivePropagation)
	page("GET /live/zones/{id}/purges", s.handleLivePurges)

	api := func(pattern string, h http.HandlerFunc) { s.mux.HandleFunc(pattern, s.requireToken(h)) }
	api("GET /api/v1/zones", s.apiListZones)
	api("POST /api/v1/zones", s.apiCreateZone)
	api("GET /api/v1/zones/{id}", s.apiGetZone)
	api("PUT /api/v1/zones/{id}", s.apiUpdateZone)
	api("DELETE /api/v1/zones/{id}", s.apiDeleteZone)
	api("POST /api/v1/zones/{id}/purge", s.apiPurge)
	api("GET /api/v1/zones/{id}/purges", s.apiListPurges)
	api("GET /api/v1/zones/{id}/stats", s.apiStats)
	api("GET /api/v1/nodes", s.apiNodes)
	api("GET /api/v1/regions", s.apiRegions)
	api("GET /api/v1/status", s.apiStatus)
	api("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeAPIError(w, http.StatusNotFound, "not_found", "no such endpoint", nil)
	})
}

// ServeHTTP adds security headers to every response.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "same-origin")
	if isHTTPS(r) {
		h.Set("Strict-Transport-Security", "max-age=31536000")
	}
	// Nothing but static assets may be cached, by the browser or by any
	// proxy a client happens to use.
	if strings.HasPrefix(r.URL.Path, "/static/") {
		h.Set("Cache-Control", "public, max-age=300")
	} else {
		h.Set("Cache-Control", "no-store")
	}
	s.mux.ServeHTTP(w, r)
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if _, err := s.store.Versions(ctx); err != nil {
		s.log.Error("health check failed", "err", err)
		http.Error(w, "database unreachable", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok\n"))
}

// layout is the data every full page needs; page structs embed it.
type layout struct {
	Title         string
	Nav           string
	CSRF          string
	ConfigVersion int64
	Now           time.Time
}

func (s *Server) layout(r *http.Request, title, nav string) (layout, error) {
	v, err := s.store.Versions(r.Context())
	if err != nil {
		return layout{}, err
	}
	return layout{
		Title:         title,
		Nav:           nav,
		CSRF:          s.sessions.csrfToken(sessionID(r.Context())),
		ConfigVersion: v.ConfigVersion,
		Now:           time.Now(),
	}, nil
}

func parseTemplates() (map[string]*template.Template, error) {
	base, err := template.New("").Funcs(funcs).ParseFS(templateFS, "templates/layout.html", "templates/fragments.html")
	if err != nil {
		return nil, err
	}
	pageFiles, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	pages := map[string]*template.Template{"fragments.html": base}
	for _, f := range pageFiles {
		name := f[len("templates/"):]
		if name == "layout.html" || name == "fragments.html" {
			continue
		}
		t, err := template.Must(base.Clone()).ParseFS(templateFS, f)
		if err != nil {
			return nil, err
		}
		pages[name] = t
	}
	return pages, nil
}

// render executes a page into a buffer first, so a template error becomes a
// clean 500 instead of half a page.
func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, page string, data any) {
	s.renderTemplate(w, r, status, page, "page", data)
}

// renderFragment renders one named fragment (without the layout).
func (s *Server) renderFragment(w http.ResponseWriter, r *http.Request, name string, data any) {
	s.renderTemplate(w, r, http.StatusOK, "fragments.html", name, data)
}

func (s *Server) renderTemplate(w http.ResponseWriter, r *http.Request, status int, page, name string, data any) {
	var buf bytes.Buffer
	if err := s.pages[page].ExecuteTemplate(&buf, name, data); err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	buf.WriteTo(w)
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("request failed", "method", r.Method, "path", r.URL.Path, "err", err)
	http.Error(w, "Something went wrong. The error has been logged.", http.StatusInternalServerError)
}

// zoneFromPath loads the zone named by the {id} path value, writing a 404
// and returning false if there is none.
func (s *Server) zoneFromPath(w http.ResponseWriter, r *http.Request) (store.Zone, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		http.NotFound(w, r)
		return store.Zone{}, false
	}
	z, err := s.store.GetZone(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		http.NotFound(w, r)
		return store.Zone{}, false
	}
	if err != nil {
		s.serverError(w, r, err)
		return store.Zone{}, false
	}
	return z, true
}
