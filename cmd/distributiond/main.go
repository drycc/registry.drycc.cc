// Command distributiond is the public HTTP entry: token passthrough, push
// proxy, manifest serving and blob redirect.
package main

import (
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/drycc/distribution/internal/config"
	"github.com/drycc/distribution/internal/obs"
)

func main() {
	logger := obs.NewLogger(os.Stderr, levelFromEnv())
	path := os.Getenv("ROUTING_CONFIG")
	if path == "" {
		path = "configs/routing.yaml"
	}
	mgr, err := config.NewManager(path, logger)
	if err != nil {
		logger.Error("configuration load failed", "path", path, "error", err)
		os.Exit(1)
	}
	cur := mgr.Current()
	logger.Info("configuration loaded",
		"path", path, "rules", len(cur.Rules), "groups", len(cur.Groups), "mirrors", len(cur.Mirrors))

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGHUP, syscall.SIGINT, syscall.SIGTERM)
	for s := range sig {
		if s == syscall.SIGHUP {
			_ = mgr.Reload()
			continue
		}
		logger.Info("shutting down", "signal", s.String())
		return
	}
}

func levelFromEnv() slog.Level {
	level, err := obs.ParseLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return slog.LevelInfo
	}
	return level
}
