// Command syncd copies blobs and manifests from the origin to every mirror.
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"syscall"
	"time"

	"github.com/drycc/signpost/internal/config"
	"github.com/drycc/signpost/internal/obs"
	"github.com/drycc/signpost/internal/origin"
	"github.com/drycc/signpost/internal/sync"
)

// version is set at build time by the release target.
var version = "dev"

func main() {
	dryRun := flag.Bool("dry-run", false, "print target, key and size without writing")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()

	if *showVersion {
		_, _ = os.Stdout.WriteString("syncd " + version + "\n")
		return
	}
	logger := obs.NewLogger(os.Stderr, levelFromEnv())
	if err := run(logger, *dryRun); err != nil {
		logger.Error("exiting", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger, dryRun bool) error {
	path := os.Getenv("SYNC_CONFIG")
	if path == "" {
		path = "configs/sync.yaml"
	}
	cfg, err := config.LoadSync(path)
	if err != nil {
		return err
	}
	queue, err := sync.OpenQueue(cfg.Queue.Path)
	if err != nil {
		return err
	}
	defer func() { _ = queue.Close() }()
	// This process owns the queue: jobs left running by a previous worker are
	// claimable again.
	if err := queue.RequeueRunning(context.Background()); err != nil {
		return err
	}

	targets := make(map[string]*sync.S3Writer, len(cfg.Targets))
	for name, target := range cfg.Targets {
		writer, err := sync.NewTarget(context.Background(), name, target)
		if err != nil {
			return err
		}
		targets[name] = writer
	}

	originConfig := func() config.Origin {
		return config.Origin{
			Registry:                  cfg.Origin.Registry,
			TokenURL:                  cfg.Origin.TokenURL,
			AllowedRepositoryPrefixes: cfg.Origin.AllowedRepositoryPrefixes,
			HeaderTimeout:             cfg.Origin.HeaderTimeout,
		}
	}
	// The sync worker follows the origin's redirect to the signed URL, so it
	// uses a client that does not stop at the redirect.
	followClient := &http.Client{Transport: origin.Transport(cfg.Origin.HeaderTimeout)}
	metrics := obs.NewMetrics()
	metrics.Predeclare(sortedTargetNames(cfg.Targets))
	worker := &sync.Worker{
		Queue:             queue,
		Targets:           targets,
		Origin:            origin.New(originConfig, followClient),
		Credential:        credentialFromEnv(),
		Metrics:           metrics,
		Log:               logger,
		DryRun:            dryRun,
		UploadConcurrency: cfg.Limits.UploadConcurrency,
		OriginQPS:         cfg.Limits.OriginQPS,
	}
	reconciler := &sync.Reconciler{
		Worker:     worker,
		Prefixes:   cfg.Origin.AllowedRepositoryPrefixes,
		RecentTags: cfg.Reconcile.RecentTags,
		Interval:   cfg.Reconcile.Interval,
		Log:        logger,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go worker.Run(ctx)
	go reconciler.Run(ctx)

	// syncd has no public listener. An operator who wants the sync series
	// exposed sets METRICS_ADDR to a loopback address.
	if metricsAddr := os.Getenv("METRICS_ADDR"); metricsAddr != "" {
		metricsServer := &http.Server{
			Addr:              metricsAddr,
			Handler:           metrics.Handler(),
			ReadHeaderTimeout: 5 * time.Second,
		}
		go func() {
			if err := metricsServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				logger.Warn("metrics listener stopped", "error", err)
			}
		}()
		defer func() { _ = metricsServer.Close() }()
	}

	logger.Info("sync worker started",
		"path", path, "targets", len(targets), "queue", cfg.Queue.Path,
		"concurrency", cfg.Limits.UploadConcurrency, "origin_qps", cfg.Limits.OriginQPS,
		"header_timeout", cfg.Origin.HeaderTimeout, "dry_run", dryRun)

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	for s := range sig {
		if s == syscall.SIGHUP {
			logger.Warn("syncd does not reload its configuration; restart to apply changes")
			continue
		}
		logger.Info("shutting down", "signal", s.String())
		cancel()
		return nil
	}
	return nil
}

func sortedTargetNames(targets map[string]config.Target) []string {
	names := make([]string, 0, len(targets))
	for name := range targets {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// credentialFromEnv is the origin read credential. It is unset for anonymous
// pulls of public content.
func credentialFromEnv() *origin.Credential {
	username := os.Getenv("ORIGIN_USERNAME")
	password := os.Getenv("ORIGIN_PAT")
	if username == "" || password == "" {
		return nil
	}
	return &origin.Credential{Username: username, Password: password}
}

func levelFromEnv() slog.Level {
	level, err := obs.ParseLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return slog.LevelInfo
	}
	return level
}
