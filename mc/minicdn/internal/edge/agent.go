// Package edge is the agent that runs next to nginx on every edge node. It
// renders nginx's configuration from the database, applies purges, ships
// traffic counters and reports the node's health. nginx keeps serving from
// the last good configuration on the local volume whenever the database or
// the control plane is unavailable.
package edge

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"minicdn/internal/nginxconf"
	"minicdn/internal/store"
)

const (
	httpAddr  = ":9180"          // health checks and ACME challenges
	agentAddr = "127.0.0.1:9180" // the same listener, as nginx reaches it
	logAddr   = "127.0.0.1:5514" // syslog (UDP) for nginx access logs
	trustedCA = "/etc/ssl/certs/ca-certificates.crt"

	heartbeatInterval = 10 * time.Second
	statsInterval     = 15 * time.Second
	cacheSizeInterval = 60 * time.Second
	// A version that failed nginx -t is retried this often even if it does
	// not change, in case the failure was transient (e.g. a full disk).
	brokenRetryInterval = 5 * time.Minute
	dbTimeout           = 10 * time.Second
)

// Agent is one edge node's agent.
type Agent struct {
	cfg          Config
	log          *slog.Logger
	rel          releases
	purgeState   purgeState
	stats        *stats
	startedAt    time.Time
	nginxVersion string
	resolvers    []string
	trustedCA    string

	nginx     *nginx
	db        atomic.Pointer[store.Store] // nil until the database answered
	purgeWake chan struct{}
	// heartbeatWake triggers an extra heartbeat right after a config or a
	// purge batch is applied, so the control plane sees it within a second
	// instead of at the next tick.
	heartbeatWake chan struct{}
	cacheSize     atomic.Int64

	mu         sync.Mutex
	applied    releaseMeta // the release nginx is serving
	hasRelease bool
	// stale is set while nginx serves a release from the volume that was
	// rendered by an earlier run, possibly with other settings (node id,
	// region, resolvers, cache size). The first sync re-renders it.
	stale         bool
	horizon       int64 // see purgeView.horizon
	maxPurgeID    int64 // newest purge ID seen in the database
	lastPurgeID   int64 // newest purge applied on this node
	purgeKnown    bool  // false on a brand-new node until the first poll
	configErr     string
	failedVersion int64
	failedAt      time.Time
}

// Run starts nginx and the agent's loops and blocks until ctx is cancelled
// (graceful shutdown, returns nil) or nginx dies (returns an error, so the
// platform restarts the container).
func Run(ctx context.Context, cfg Config, log *slog.Logger) error {
	a := &Agent{
		cfg:           cfg,
		log:           log,
		rel:           releases{dir: cfg.ConfDir},
		purgeState:    purgeState{path: filepath.Join(cfg.ConfDir, "last-purge-id")},
		stats:         newStats(),
		startedAt:     time.Now(),
		nginxVersion:  nginxVersion(),
		resolvers:     systemResolvers(log),
		purgeWake:     make(chan struct{}, 1),
		heartbeatWake: make(chan struct{}, 1),
	}
	if _, err := os.Stat(trustedCA); err == nil {
		a.trustedCA = trustedCA
	} else {
		log.Warn("no CA bundle found, HTTPS origins will not be verified", "path", trustedCA)
	}

	if err := a.prepareDirs(); err != nil {
		return err
	}
	if err := a.loadState(); err != nil {
		return err
	}
	// Start serving before talking to the database at all: the last release
	// on the volume (or a minimal default) is enough to serve traffic.
	if err := a.bootRelease(ctx); err != nil {
		return err
	}
	n, err := startNginx(a.rel.mainConf())
	if err != nil {
		return err
	}
	a.nginx = n
	log.Info("nginx started", "version", a.nginxVersion, "config_version", a.applied.ConfigVersion)

	logConn, err := net.ListenPacket("udp", logAddr)
	if err != nil {
		n.stop(5 * time.Second)
		return fmt.Errorf("listen for access logs: %w", err)
	}
	defer logConn.Close()
	go a.stats.listen(logConn)

	srv := &http.Server{Addr: httpAddr, Handler: a.handler(), ReadHeaderTimeout: 5 * time.Second}
	ln, err := net.Listen("tcp", httpAddr)
	if err != nil {
		n.stop(5 * time.Second)
		return fmt.Errorf("listen on %s: %w", httpAddr, err)
	}
	go func() { _ = srv.Serve(ln) }()

	bg, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Go(func() { a.cacheSizeLoop(bg) })
	wg.Go(func() { a.connectAndRun(bg) })

	select {
	case <-ctx.Done():
		log.Info("shutting down")
		// Waiting for the loops first means no heartbeat can run after
		// leave has deleted the node's row and quietly re-create it.
		cancel()
		wg.Wait()
		n.stop(20 * time.Second)
		_ = srv.Shutdown(context.Background())
		a.leave()
		if db := a.db.Load(); db != nil {
			db.Close()
		}
		return nil
	case <-n.done:
		// A crash, not a goodbye: the node's row stays and goes stale, then
		// offline, so the failure is visible in the control plane.
		cancel()
		wg.Wait()
		return fmt.Errorf("nginx exited unexpectedly: %v", n.err)
	}
}

func (a *Agent) prepareDirs() error {
	for _, dir := range []string{filepath.Join(a.cfg.ConfDir, "releases"), a.cfg.CacheDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
	}
	// Volumes start out root-owned; nginx workers write the cache.
	if u, err := user.Lookup("nginx"); err == nil {
		uid, _ := strconv.Atoi(u.Uid)
		gid, _ := strconv.Atoi(u.Gid)
		if err := os.Chown(a.cfg.CacheDir, uid, gid); err != nil {
			return fmt.Errorf("chown cache dir: %w", err)
		}
	}
	return nil
}

func (a *Agent) loadState() error {
	id, ok, err := a.purgeState.load()
	if err != nil {
		return fmt.Errorf("read purge state: %w", err)
	}
	a.lastPurgeID, a.purgeKnown = id, ok
	return nil
}

// bootRelease makes sure there is a valid current release before nginx
// starts: the one left on the volume by the previous run, or else a
// default configuration with no zones.
func (a *Agent) bootRelease(ctx context.Context) error {
	meta, ok, err := a.rel.current()
	if err == nil && ok {
		err = testNginxConfig(ctx, a.rel.mainConf())
		if err == nil {
			a.log.Info("using the release on the config volume", "config_version", meta.ConfigVersion)
			a.setApplied(meta)
			a.stale = true
			return nil
		}
	}
	if err != nil {
		a.log.Warn("the release on the config volume is unusable, starting with an empty config", "err", err)
	}
	return a.apply(ctx, store.Snapshot{})
}

// apply renders snap into a new release, validates it with nginx -t,
// switches the current symlink and reloads nginx. On any error the
// previous release stays current and nginx keeps serving it.
func (a *Agent) apply(ctx context.Context, snap store.Snapshot) error {
	dir := a.rel.newDir(snap.ConfigVersion)
	files, err := nginxconf.Render(snap, a.settings(dir))
	if err != nil {
		return fmt.Errorf("render: %w", err)
	}
	meta := metaFromSnapshot(snap)
	if err := a.rel.write(dir, files, meta); err != nil {
		_ = os.RemoveAll(dir)
		return fmt.Errorf("write release: %w", err)
	}
	if err := testNginxConfig(ctx, filepath.Join(dir, nginxconf.MainFile)); err != nil {
		_ = os.RemoveAll(dir)
		return err
	}
	if err := a.rel.activate(dir); err != nil {
		return fmt.Errorf("activate release: %w", err)
	}
	if a.nginx != nil {
		if err := a.nginx.reload(ctx); err != nil {
			return fmt.Errorf("reload nginx: %w", err)
		}
	}
	a.setApplied(meta)
	if err := a.rel.prune(); err != nil {
		a.log.Warn("prune old releases", "err", err)
	}
	return nil
}

func (a *Agent) settings(dir string) nginxconf.Settings {
	return nginxconf.Settings{
		Dir:          dir,
		CacheDir:     a.cfg.CacheDir,
		CacheMaxSize: a.cfg.CacheMaxSize,
		Region:       a.cfg.Region,
		NodeID:       a.cfg.NodeID,
		Workers:      runtime.GOMAXPROCS(0), // respects the container's CPU limit
		Resolvers:    a.resolvers,
		AgentAddr:    agentAddr,
		LogAddr:      logAddr,
		TrustedCA:    a.trustedCA,
	}
}

func (a *Agent) setApplied(meta releaseMeta) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.applied = meta
	a.hasRelease = true
}

// connectAndRun waits for the database, then runs the loops that need it.
func (a *Agent) connectAndRun(ctx context.Context) {
	db := a.connect(ctx)
	if db == nil {
		return
	}
	// Closed by Run after the final stats flush.
	a.db.Store(db)

	var wg sync.WaitGroup
	wg.Go(func() { a.pollLoop(ctx, db) })
	wg.Go(func() { a.purgeLoop(ctx, db) })
	wg.Go(func() { a.heartbeatLoop(ctx, db) })
	wg.Go(func() {
		every(ctx, statsInterval, func() {
			if err := a.flushStats(ctx, db); err != nil {
				a.log.Warn("stats flush failed, will retry", "err", err)
			}
		})
	})
	wg.Wait()
}

// connect retries until the database answers and has the schema this
// binary expects. The edge never migrates; the control plane does.
func (a *Agent) connect(ctx context.Context) *store.Store {
	backoff := time.Second
	for {
		db, err := store.Open(ctx, a.cfg.DatabaseURL, a.cfg.DatabaseToken)
		if err == nil {
			// The schema comes from whichever control plane migrates first:
			// the one in this process (ROLE=all) or one elsewhere.
			if err = db.WaitForSchema(ctx, time.Second); err == nil {
				a.log.Info("connected to the database")
				return db
			}
			db.Close()
		}
		if ctx.Err() != nil {
			return nil
		}
		a.log.Warn("database unavailable, serving the last config", "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

func (a *Agent) pollLoop(ctx context.Context, db *store.Store) {
	every(ctx, a.cfg.PollInterval, func() { a.poll(ctx, db) })
}

// poll is one round of the main loop: one cheap query tells whether the
// configuration or the purge log changed.
func (a *Agent) poll(ctx context.Context, db *store.Store) {
	qctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	v, err := db.Versions(qctx)
	if err != nil {
		a.log.Warn("poll failed, serving the last config", "err", err)
		return
	}
	a.syncConfig(ctx, db, v)

	a.mu.Lock()
	a.maxPurgeID = v.MaxPurgeID
	a.mu.Unlock()
	wake(a.purgeWake)
}

func (a *Agent) syncConfig(ctx context.Context, db *store.Store, v store.Versions) {
	a.mu.Lock()
	applied := a.applied.ConfigVersion
	upToDate := v.ConfigVersion == applied && !a.stale
	skip := v.ConfigVersion == a.failedVersion && time.Since(a.failedAt) < brokenRetryInterval
	if v.ConfigVersion == applied {
		// Nothing changed since the applied snapshot was read, so every
		// purge up to here is reflected in it.
		a.horizon = v.MaxPurgeID
	}
	a.mu.Unlock()
	if upToDate || skip {
		return
	}

	start := time.Now()
	qctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	snap, err := db.Snapshot(qctx)
	if err != nil {
		a.log.Warn("read snapshot", "err", err)
		return
	}
	if err := a.apply(ctx, snap); err != nil {
		a.log.Error("config rejected, still serving the previous one",
			"config_version", snap.ConfigVersion, "serving", applied, "err", err)
		a.mu.Lock()
		a.configErr = fmt.Sprintf("config version %d: %v", snap.ConfigVersion, err)
		a.failedVersion, a.failedAt = v.ConfigVersion, time.Now()
		a.mu.Unlock()
		wake(a.heartbeatWake)
		return
	}
	a.log.Info("config applied", "config_version", snap.ConfigVersion, "zones", len(snap.Zones),
		"certificates", len(snap.Certificates), "took", time.Since(start).Round(time.Millisecond).String())
	a.mu.Lock()
	// The snapshot's data was read after v, so it contains every purge-all
	// (cache version bump) up to v.MaxPurgeID.
	a.horizon = v.MaxPurgeID
	a.stale = false
	a.configErr = ""
	a.failedVersion = 0
	a.mu.Unlock()
	wake(a.heartbeatWake)
}

// purgeLoop applies the purge log. It runs apart from the poll loop because
// a prefix purge walks the whole cache, which can take a while on a slow
// volume, and must not delay configuration changes.
func (a *Agent) purgeLoop(ctx context.Context, db *store.Store) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.purgeWake:
		}
		if err := a.applyPurges(ctx, db); err != nil && ctx.Err() == nil {
			a.log.Warn("apply purges", "err", err)
		}
	}
}

func (a *Agent) applyPurges(ctx context.Context, db *store.Store) error {
	a.mu.Lock()
	target, last, known := a.maxPurgeID, a.lastPurgeID, a.purgeKnown
	a.mu.Unlock()

	if !known {
		// A new node has an empty cache: nothing older needs purging.
		a.log.Info("new node, starting after the newest purge", "last_purge_id", target)
		return a.recordPurge(target)
	}
	for last < target {
		qctx, cancel := context.WithTimeout(ctx, dbTimeout)
		batch, err := db.PurgesAfter(qctx, last, purgeBatch)
		cancel()
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			return nil
		}

		a.mu.Lock()
		view := purgeView{zones: a.applied.Zones, horizon: a.horizon}
		a.mu.Unlock()
		plan := planPurges(batch, view, a.cfg.CacheDir)

		deleted := 0
		for _, f := range plan.files {
			if err := removeCacheFile(f); err != nil {
				a.log.Warn("delete cache file", "err", err)
			} else {
				deleted++
			}
		}
		if len(plan.prefixes) > 0 {
			n, err := purgePrefixes(ctx, a.cfg.CacheDir, plan.prefixes)
			if err != nil {
				return fmt.Errorf("walk cache: %w", err)
			}
			deleted += n
		}
		if plan.lastID > last {
			if err := a.recordPurge(plan.lastID); err != nil {
				return err
			}
			wake(a.heartbeatWake)
			a.log.Info("purges applied", "last_purge_id", plan.lastID, "files_deleted", deleted)
			last = plan.lastID
		}
		if plan.blocked {
			// A purge-all whose cache version bump is not live yet; the
			// next poll after the config is applied picks it up again.
			return nil
		}
	}
	return nil
}

func (a *Agent) recordPurge(id int64) error {
	if err := a.purgeState.save(id); err != nil {
		return fmt.Errorf("save purge state: %w", err)
	}
	a.mu.Lock()
	a.lastPurgeID, a.purgeKnown = id, true
	a.mu.Unlock()
	return nil
}

// heartbeatLoop sends a heartbeat every heartbeatInterval and whenever
// heartbeatWake fires. Wakes arriving during a slow write coalesce into one.
func (a *Agent) heartbeatLoop(ctx context.Context, db *store.Store) {
	t := time.NewTicker(heartbeatInterval)
	defer t.Stop()
	for {
		a.heartbeat(ctx, db)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-a.heartbeatWake:
		}
	}
}

func (a *Agent) heartbeat(ctx context.Context, db *store.Store) {
	a.mu.Lock()
	n := store.Node{
		ID:            a.cfg.NodeID,
		Region:        a.cfg.Region,
		StartedAt:     a.startedAt,
		ConfigVersion: a.applied.ConfigVersion,
		LastPurgeID:   a.lastPurgeID,
		Status:        "ok",
		Error:         a.configErr,
		CacheBytes:    a.cacheSize.Load(),
		NginxVersion:  a.nginxVersion,

		AppID:           a.cfg.Platform.AppID,
		PodID:           a.cfg.Platform.PodID,
		Zone:            a.cfg.Platform.Zone,
		PodIP:           a.cfg.Platform.PodIP,
		HostIP:          a.cfg.Platform.HostIP,
		PublicEndpoints: a.cfg.Platform.PublicEndpoints,
	}
	a.mu.Unlock()
	if n.Error != "" {
		n.Status = "degraded"
	}
	qctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	if err := db.Heartbeat(qctx, n); err != nil {
		a.log.Warn("heartbeat failed", "err", err)
	}
}

func (a *Agent) flushStats(ctx context.Context, db *store.Store) error {
	qctx, cancel := context.WithTimeout(ctx, dbTimeout)
	defer cancel()
	return a.stats.flush(qctx, db, a.cfg.NodeID)
}

// leave runs on a graceful shutdown, after every loop has stopped: it
// sends the last traffic counters and removes the node from the nodes
// table, so a replaced instance (new pod, new node id) does not linger as
// stale and still count towards propagation. Both steps are best effort
// with short timeouts; a database that is down must not hold up shutdown.
func (a *Agent) leave() {
	db := a.db.Load()
	if db == nil {
		return
	}
	flushCtx, cancelFlush := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelFlush()
	if err := a.flushStats(flushCtx, db); err != nil {
		a.log.Warn("final stats flush failed", "err", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := db.DeleteNode(ctx, a.cfg.NodeID); err != nil {
		a.log.Warn("could not deregister the node; it will show as offline", "err", err)
		return
	}
	a.log.Info("node deregistered")
}

// cacheSizeLoop measures the cache volume now and then for the heartbeat.
func (a *Agent) cacheSizeLoop(ctx context.Context) {
	every(ctx, cacheSizeInterval, func() {
		var total int64
		_ = filepath.WalkDir(a.cfg.CacheDir, func(_ string, d fs.DirEntry, err error) error {
			if err != nil || ctx.Err() != nil {
				return nil
			}
			if d.Type().IsRegular() {
				if info, err := d.Info(); err == nil {
					total += info.Size()
				}
			}
			return nil
		})
		a.cacheSize.Store(total)
	})
}

func (a *Agent) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		a.mu.Lock()
		ok, version := a.hasRelease, a.applied.ConfigVersion
		a.mu.Unlock()
		if !ok || !a.nginx.running() {
			http.Error(w, "nginx is not serving", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprintf(w, "ok config_version=%d\n", version)
	})
	// nginx forwards /.well-known/acme-challenge/ on port 80 here.
	mux.HandleFunc("GET /.well-known/acme-challenge/{token}", func(w http.ResponseWriter, r *http.Request) {
		db := a.db.Load()
		if db == nil {
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
		defer cancel()
		c, err := db.GetChallenge(ctx, r.PathValue("token"))
		if errors.Is(err, store.ErrNotFound) {
			http.NotFound(w, r)
			return
		}
		if err != nil {
			a.log.Warn("acme challenge lookup", "err", err)
			http.Error(w, "database unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Cache-Control", "no-store")
		fmt.Fprint(w, c.KeyAuth)
	})
	return mux
}

// wake signals ch without blocking. ch has a buffer of one, so a burst of
// wakes while the receiver is busy collapses into a single pending one.
func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// every runs fn now and then at each interval until ctx is done.
func every(ctx context.Context, interval time.Duration, fn func()) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		fn()
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
