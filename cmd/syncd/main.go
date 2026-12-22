// Command syncd copies blobs from the origin to every mirror.
package main

import (
	"log/slog"
	"os"

	"github.com/drycc/distribution/internal/config"
	"github.com/drycc/distribution/internal/obs"
)

func main() {
	logger := obs.NewLogger(os.Stderr, levelFromEnv())
	path := os.Getenv("SYNC_CONFIG")
	if path == "" {
		path = "configs/sync.yaml"
	}
	sync, err := config.LoadSync(path)
	if err != nil {
		logger.Error("configuration load failed", "path", path, "error", err)
		os.Exit(1)
	}
	// The worker, queue and S3 writer arrive in P4 of the implementation plan.
	logger.Error("syncd worker is not implemented yet", "path", path, "targets", len(sync.Targets))
	os.Exit(1)
}

func levelFromEnv() slog.Level {
	level, err := obs.ParseLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return slog.LevelInfo
	}
	return level
}
