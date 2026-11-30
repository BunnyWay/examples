// Command minicdn is the whole CDN in one binary. Every instance of the app
// runs the same image: nginx with the edge agent that keeps it configured
// (the data plane), and the admin UI, API and certificate issuer (the
// control plane). The control plane serves HTTPS on its own port
// (LISTEN_ADDR, :8443), not through nginx, so it stays reachable when the
// nginx configuration is broken. ROLE selects which halves run:
//
//	ROLE=all           both (the default, and what gets deployed)
//	ROLE=edge          only nginx and the agent
//	ROLE=controlplane  only the UI, API and certificate worker, e.g. on a
//	                   laptop without nginx
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"minicdn/internal/controlplane"
	"minicdn/internal/edge"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("minicdn stopped", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	role := os.Getenv("ROLE")
	if role == "" {
		role = "all"
	}
	if role != "all" && role != "edge" && role != "controlplane" {
		return fmt.Errorf("ROLE must be all, edge or controlplane, not %q", role)
	}

	// Read every configuration before starting anything, so a mistake
	// fails the process at once instead of half-way through.
	var roles []func(context.Context) error
	if role != "controlplane" {
		cfg, err := edge.ConfigFromEnv(os.Getenv)
		if err != nil {
			return err
		}
		l := log.With("role", "edge", "node", cfg.NodeID, "region", cfg.Region)
		roles = append(roles, func(ctx context.Context) error { return edge.Run(ctx, cfg, l) })
	}
	if role != "edge" {
		cfg, err := controlplane.ConfigFromEnv(os.Getenv)
		if err != nil {
			return err
		}
		l := log.With("role", "controlplane")
		roles = append(roles, func(ctx context.Context) error { return controlplane.Run(ctx, cfg, l) })
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The roles stop together: a role that fails (nginx died, the admin
	// port cannot be bound) stops the others, and the process exits non-zero
	// so the platform restarts the container.
	errc := make(chan error, len(roles))
	for _, r := range roles {
		go func() {
			err := r(ctx)
			if err != nil {
				cancel()
			}
			errc <- err
		}()
	}
	var first error
	for range roles {
		if err := <-errc; err != nil && first == nil {
			first = err
		}
	}
	return first
}
