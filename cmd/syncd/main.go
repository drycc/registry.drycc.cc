// Command syncd copies blobs and manifests from the origin to every mirror.
package main

import (
	"context"
	"flag"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"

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
			Registry:                cfg.Origin.Registry,
			TokenURL:                cfg.Origin.TokenURL,
			AllowedRepositoryPrefix: cfg.Origin.AllowedRepositoryPrefix,
		}
	}
	// The sync worker follows the origin's redirect to the signed URL, so it
	// uses a client that does not stop at the redirect.
	followClient := &http.Client{Transport: origin.DefaultTransport()}
	worker := &sync.Worker{
		Queue:             queue,
		Targets:           targets,
		Origin:            origin.New(originConfig, followClient),
		Credential:        credentialFromEnv(),
		Log:               logger,
		DryRun:            dryRun,
		UploadConcurrency: cfg.Limits.UploadConcurrency,
		OriginQPS:         cfg.Limits.OriginQPS,
	}
	reconciler := &sync.Reconciler{
		Worker:     worker,
		Prefix:     cfg.Origin.AllowedRepositoryPrefix,
		RecentTags: cfg.Reconcile.RecentTags,
		Interval:   cfg.Reconcile.Interval,
		Log:        logger,
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go worker.Run(ctx)
	go reconciler.Run(ctx)

	logger.Info("sync worker started",
		"path", path, "targets", len(targets), "queue", cfg.Queue.Path,
		"concurrency", cfg.Limits.UploadConcurrency, "origin_qps", cfg.Limits.OriginQPS,
		"dry_run", dryRun)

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
