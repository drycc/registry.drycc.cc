// Command signpostd is the public HTTP entry: token passthrough, push proxy,
// manifest serving and blob redirects.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/drycc/signpost/internal/config"
	"github.com/drycc/signpost/internal/httpapi"
	"github.com/drycc/signpost/internal/mirror"
	"github.com/drycc/signpost/internal/obs"
	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/selection"
	"github.com/drycc/signpost/internal/sync"
)

// version is set at build time by the release target.
var version = "dev"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		_, _ = os.Stdout.WriteString("signpostd " + version + "\n")
		return
	}
	logger := obs.NewLogger(os.Stderr, levelFromEnv())
	if err := run(logger); err != nil {
		logger.Error("exiting", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	path := os.Getenv("ROUTING_CONFIG")
	if path == "" {
		path = "configs/routing.yaml"
	}
	mgr, err := config.NewManager(path, logger)
	if err != nil {
		return err
	}
	cur := mgr.Current()
	logger.Info("configuration loaded",
		"path", path, "rules", len(cur.Rules), "groups", len(cur.Groups), "mirrors", len(cur.Mirrors))

	metrics := obs.NewMetrics()
	metrics.Predeclare(mirrorNames(cur))
	health := selection.NewHealth(cur.Health.Failures, cur.Health.Recover)
	opts := []httpapi.Option{
		httpapi.WithHealth(health),
		httpapi.WithMetrics(metrics),
	}
	if queuePath := os.Getenv("SYNC_QUEUE_PATH"); queuePath != "" {
		queue, err := sync.OpenQueue(queuePath)
		if err != nil {
			return fmt.Errorf("sync queue: %w", err)
		}
		defer func() { _ = queue.Close() }()
		targets := splitList(os.Getenv("SYNC_TARGETS"))
		opts = append(opts,
			httpapi.WithEnqueuer(queueEnqueuer{queue: queue}),
			httpapi.WithTargets(func() []string { return targets }),
		)
		logger.Info("sync queue attached", "path", queuePath, "targets", targets)
	}
	handler := httpapi.New(mgr.Current, logger, opts...)

	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = "127.0.0.1:8080"
	}
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go handler.Sessions().Run(ctx)
	// geoipupdate replaces the database atomically; watch it so the new file is
	// loaded without a signal or a process restart.
	go mgr.WatchGeoIP(ctx, 30*time.Second)

	checker := &mirror.HealthChecker{
		Targets: func() map[string]mirror.Mirror {
			r := mgr.Current()
			out := make(map[string]mirror.Mirror, len(r.Mirrors))
			for name, m := range r.Mirrors {
				out[name] = mirror.New(name, m.BlobBase, m.Weight)
			}
			return out
		},
		Health:   health,
		Client:   &http.Client{Transport: origin.DefaultTransport(), Timeout: cur.Health.Timeout},
		Interval: cur.Health.Interval,
		Timeout:  cur.Health.Timeout,
		Log:      logger,
	}
	go checker.Run(ctx)

	serveErr := make(chan error, 1)
	go func() { serveErr <- srv.ListenAndServe() }()
	logger.Info("listening", "addr", addr)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	for {
		select {
		case err := <-serveErr:
			if err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		case s := <-sig:
			if s == syscall.SIGHUP {
				_ = mgr.Reload()
				continue
			}
			logger.Info("shutting down", "signal", s.String())
			shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancelShutdown()
			return srv.Shutdown(shutdownCtx)
		}
	}
}

// mirrorNames lists the mirrors in a stable order.
func mirrorNames(cfg *config.Routing) []string {
	names := make([]string, 0, len(cfg.Mirrors))
	for name := range cfg.Mirrors {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// splitList parses a comma-separated environment value.
func splitList(value string) []string {
	items := strings.Split(value, ",")
	out := make([]string, 0, len(items))
	for _, item := range items {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}

// queueEnqueuer writes mirroring work into the sync queue. It carries no
// credential: the queue is a local SQLite file.
type queueEnqueuer struct {
	queue *sync.Queue
}

func (e queueEnqueuer) Enqueue(ctx context.Context, req httpapi.EnqueueRequest) error {
	return e.queue.EnqueueJob(ctx, sync.Job{
		Kind: req.Kind, Digest: req.Digest, Repo: req.Repo, Target: req.Target, Tag: req.Tag,
	}, req.Priority)
}

func levelFromEnv() slog.Level {
	level, err := obs.ParseLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return slog.LevelInfo
	}
	return level
}
