package edge

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"minicdn/internal/nginxconf"
)

// Config is the edge agent's configuration, read from the environment.
type Config struct {
	DatabaseURL   string
	DatabaseToken string
	PollInterval  time.Duration
	ConfDir       string // persistent volume for releases and agent state
	CacheDir      string // persistent volume for the nginx cache
	CacheMaxSize  string
	NodeID        string
	Region        string
	// Platform is what Magic Containers tells the container about itself.
	// It is only reported, never interpreted.
	Platform Platform
}

// Platform is the Magic Containers app metadata (BUNNYNET_MC_* variables).
// The formats are not documented, so every value is an opaque string.
type Platform struct {
	AppID, PodID, Zone, PodIP, HostIP, PublicEndpoints string
}

// ConfigFromEnv reads the configuration. getenv is os.Getenv outside tests.
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	env := func(key, fallback string) string {
		if v := getenv(key); v != "" {
			return v
		}
		return fallback
	}
	hostname, _ := os.Hostname()

	cfg := Config{
		DatabaseURL:   getenv("BUNNY_DATABASE_URL"),
		DatabaseToken: getenv("BUNNY_DATABASE_AUTH_TOKEN"),
		ConfDir:       env("CONF_DIR", "/data/conf"),
		CacheDir:      env("CACHE_DIR", "/data/cache"),
		CacheMaxSize:  env("CACHE_MAX_SIZE", "8g"),
		// Magic Containers tells each instance who and where it is.
		NodeID: env("NODE_ID", env("BUNNYNET_MC_PODID", hostname)),
		Region: env("NODE_REGION", env("BUNNYNET_MC_REGION", "local")),
		Platform: Platform{
			AppID:           getenv("BUNNYNET_MC_APPID"),
			PodID:           getenv("BUNNYNET_MC_PODID"),
			Zone:            getenv("BUNNYNET_MC_ZONE"),
			PodIP:           getenv("BUNNYNET_MC_PODIP"),
			HostIP:          getenv("BUNNYNET_MC_HOSTIP"),
			PublicEndpoints: getenv("BUNNYNET_MC_PUBLIC_ENDPOINTS"),
		},
	}

	var errs []error
	if cfg.DatabaseURL == "" {
		errs = append(errs, errors.New("BUNNY_DATABASE_URL is required"))
	}
	interval, err := time.ParseDuration(env("POLL_INTERVAL", "5s"))
	if err != nil || interval < 500*time.Millisecond {
		errs = append(errs, errors.New("POLL_INTERVAL must be a duration of at least 500ms, e.g. 5s"))
	}
	cfg.PollInterval = interval
	if !nginxconf.ValidSize(cfg.CacheMaxSize) {
		errs = append(errs, fmt.Errorf("CACHE_MAX_SIZE %q must be a number with an optional k, m or g suffix", cfg.CacheMaxSize))
	}
	if !filepath.IsAbs(cfg.ConfDir) || !filepath.IsAbs(cfg.CacheDir) {
		errs = append(errs, errors.New("CONF_DIR and CACHE_DIR must be absolute paths"))
	}
	if cfg.NodeID == "" {
		errs = append(errs, errors.New("NODE_ID is required when the hostname is unknown"))
	}
	return cfg, errors.Join(errs...)
}
