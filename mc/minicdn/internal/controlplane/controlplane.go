// Package controlplane runs the admin UI and API, migrates the database,
// issues TLS certificates and prunes old data.
//
// The UI and API are served over HTTPS on their own listener, which the
// platform exposes directly on the anycast IP with nothing in front of it.
// They do not go through nginx, so the admin stays reachable when the
// nginx configuration is broken, and ROLE=controlplane needs no nginx.
//
// Every instance of the app runs a control plane next to its edge, so all
// of this must be safe to run N times at once against one database:
// migrations re-check under the write lock, certificate orders are claimed
// in the database, and the pruning deletes are idempotent.
package controlplane

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	stdlog "log"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"minicdn/internal/acme"
	"minicdn/internal/store"
	"minicdn/internal/web"
)

// Config is the control plane's configuration, read from the environment.
type Config struct {
	ListenAddr      string
	AdminHostname   string // optional; gets a Let's Encrypt certificate
	DatabaseURL     string
	DatabaseToken   string
	AdminPassword   string
	APIToken        string
	AnycastIP       string
	ACMEEnabled     bool
	ACMEDirectory   string
	ACMEEmail       string
	ACMEInsecureTLS bool
}

// ConfigFromEnv reads the configuration. getenv is os.Getenv outside tests.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	env := func(key, fallback string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return fallback
	}
	c := Config{
		ListenAddr:    env("LISTEN_ADDR", ":8443"),
		DatabaseURL:   getenv("BUNNY_DATABASE_URL"),
		DatabaseToken: getenv("BUNNY_DATABASE_AUTH_TOKEN"),
		AdminPassword: getenv("ADMIN_PASSWORD"),
		APIToken:      getenv("API_TOKEN"),
		AnycastIP:     getenv("EDGE_ANYCAST_IP"),
		ACMEDirectory: env("ACME_DIRECTORY_URL", acme.LetsEncryptURL),
		ACMEEmail:     getenv("ACME_EMAIL"),
	}
	envBool := func(key string, fallback bool) (bool, error) {
		v := getenv(key)
		if v == "" {
			return fallback, nil
		}
		b, err := strconv.ParseBool(v)
		if err != nil {
			return false, fmt.Errorf("%s: %q is not a boolean (use true or false)", key, v)
		}
		return b, nil
	}
	var err error
	if c.ACMEEnabled, err = envBool("ACME_ENABLED", true); err != nil {
		return c, err
	}
	if c.ACMEInsecureTLS, err = envBool("ACME_INSECURE_SKIP_VERIFY", false); err != nil {
		return c, err
	}
	if h := getenv("ADMIN_HOSTNAME"); h != "" {
		if c.AdminHostname, err = store.NormalizeHostname(h); err != nil {
			return c, fmt.Errorf("ADMIN_HOSTNAME: %w", err)
		}
	}
	switch {
	case c.DatabaseURL == "":
		return c, errors.New("BUNNY_DATABASE_URL is required")
	case c.AdminPassword == "":
		return c, errors.New("ADMIN_PASSWORD is required")
	case len(c.AdminPassword) < 8:
		return c, errors.New("ADMIN_PASSWORD must be at least 8 characters")
	}
	return c, nil
}

// Run serves the UI and API over HTTPS on cfg.ListenAddr until ctx is
// cancelled. A listener that cannot bind is an error, returned at once. The
// database, on the other hand, may be unreachable for as long as it likes:
// Run keeps retrying in the background and answers 503 meanwhile (over TLS,
// with a certificate made in memory), because in a combined container it
// must never take the edge down with it.
func Run(ctx context.Context, cfg Config, log *slog.Logger) error {
	certs, err := newCertSource(cfg, log.With("component", "tls"))
	if err != nil {
		return fmt.Errorf("create a temporary TLS certificate: %w", err)
	}
	ln, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.ListenAddr, err)
	}
	var app gate
	srv := &http.Server{
		Handler: &app,
		TLSConfig: &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: certs.GetCertificate,
		},
		ErrorLog:          stdlog.New(httpErrorLog{log.With("component", "http")}, "", 0),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	errc := make(chan error, 1)
	go func() {
		log.Info("listening", "addr", cfg.ListenAddr, "tls", true)
		// The certificate comes from TLSConfig, so no files are named here.
		errc <- srv.ServeTLS(ln, "", "")
	}()

	var wg sync.WaitGroup
	var st atomic.Pointer[store.Store]
	wg.Go(func() {
		db := connect(ctx, cfg, log)
		if db == nil {
			return
		}
		st.Store(db)
		wg.Go(func() { certs.run(ctx, db, cfg.AdminHostname) })
		start(ctx, &wg, db, cfg, log, &app)
	})

	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	wg.Wait()
	if db := st.Load(); db != nil {
		db.Close()
	}
	return err
}

// connect retries until the database answers and is migrated. Migrate is
// safe to run from every instance at once.
func connect(ctx context.Context, cfg Config, log *slog.Logger) *store.Store {
	backoff := time.Second
	for {
		db, err := store.Open(ctx, cfg.DatabaseURL, cfg.DatabaseToken)
		if err == nil {
			if err = db.Migrate(ctx); err == nil {
				log.Info("database ready")
				db.SetAdminHostname(cfg.AdminHostname)
				return db
			}
			db.Close()
		}
		if ctx.Err() != nil {
			return nil
		}
		log.Warn("database unavailable, the admin UI answers 503 until it is back", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

// start launches the background workers and opens the gate to the UI.
func start(ctx context.Context, wg *sync.WaitGroup, db *store.Store, cfg Config, log *slog.Logger, app *gate) {
	var wakeACME func()
	if cfg.ACMEEnabled {
		if cfg.ACMEInsecureTLS {
			log.Warn("ACME_INSECURE_SKIP_VERIFY is on: the ACME server's TLS certificate is NOT verified. Only use this with a local test CA such as Pebble.")
		}
		worker := acme.NewWorker(db, acme.Config{
			DirectoryURL:       cfg.ACMEDirectory,
			Email:              cfg.ACMEEmail,
			InsecureSkipVerify: cfg.ACMEInsecureTLS,
			AnycastIP:          cfg.AnycastIP,
		}, log.With("component", "acme"))
		wg.Go(func() { worker.Run(ctx, time.Minute) })
		wakeACME = worker.Wake
		log.Info("certificate worker started", "directory", cfg.ACMEDirectory)
	} else {
		log.Info("certificate worker disabled (ACME_ENABLED=false)")
	}
	wg.Go(func() { housekeeping(ctx, db, log.With("component", "housekeeping")) })
	if cfg.AdminHostname != "" {
		warnIfZoneUsesAdminHostname(ctx, db, cfg.AdminHostname, log)
	}
	if cfg.APIToken == "" {
		log.Info("JSON API disabled (API_TOKEN is not set)")
	}

	// web.New reads the shared session secret, so it needs the database too.
	for {
		handler, err := web.New(ctx, db, web.Config{
			AdminPassword: cfg.AdminPassword,
			APIToken:      cfg.APIToken,
			AnycastIP:     cfg.AnycastIP,
			ACMEEnabled:   cfg.ACMEEnabled,
		}, log, wakeACME)
		if err == nil {
			app.open(handler)
			return
		}
		log.Warn("admin UI not ready", "err", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// warnIfZoneUsesAdminHostname reports a zone that claimed the admin
// hostname before ADMIN_HOSTNAME was set. Zones cannot claim it any more,
// but an existing one keeps it until it is edited.
func warnIfZoneUsesAdminHostname(ctx context.Context, db *store.Store, hostname string, log *slog.Logger) {
	zones, err := db.ListZones(ctx)
	if err != nil {
		return // not worth failing over; the next start checks again
	}
	for _, z := range zones {
		if slices.Contains(z.Hostnames, hostname) {
			log.Warn("a zone uses the admin hostname (ADMIN_HOSTNAME); remove it from that zone",
				"zone", z.Name, "hostname", hostname)
		}
	}
}

// gate answers 503 until the real handler is ready.
type gate struct {
	h atomic.Pointer[http.Handler]
}

func (g *gate) open(h http.Handler) { g.h.Store(&h) }

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h := g.h.Load(); h != nil {
		(*h).ServeHTTP(w, r)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Retry-After", "5")
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		fmt.Fprintln(w, `{"error":{"code":"database_unavailable","message":"the database is unreachable; the edges keep serving from their last configuration"}}`)
		return
	}
	http.Error(w, "Database unavailable. The admin UI is waiting for the database; "+
		"the CDN keeps serving from its last configuration meanwhile.", http.StatusServiceUnavailable)
}

// housekeeping prunes data nobody needs any more, once an hour. Every
// instance runs it; the deletes are idempotent, so running them N times
// only costs N small queries.
func housekeeping(ctx context.Context, st *store.Store, log *slog.Logger) {
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		now := time.Now()
		for _, task := range []struct {
			name   string
			prune  func(context.Context, time.Time) (int64, error)
			cutoff time.Time
		}{
			{"nodes not seen for a day", st.PruneNodes, now.Add(-24 * time.Hour)},
			{"abandoned ACME challenges", st.PruneChallenges, now.Add(-time.Hour)},
			{"traffic older than 30 days", st.PruneStats, now.Add(-30 * 24 * time.Hour)},
		} {
			n, err := task.prune(ctx, task.cutoff)
			switch {
			case err != nil && ctx.Err() == nil:
				log.Error("prune failed", "what", task.name, "err", err)
			case n > 0:
				log.Info("pruned", "what", task.name, "rows", n)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
