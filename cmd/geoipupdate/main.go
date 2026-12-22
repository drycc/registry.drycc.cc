// Command geoipupdate refreshes the MaxMind GeoLite2 Country database used by
// signpostd's geoip routing rules.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/drycc/signpost/internal/geoip"
	"github.com/drycc/signpost/internal/obs"
)

// version is set at build time by the release target.
var version = "dev"

const defaultCountryDB = "/var/lib/GeoIP/GeoLite2-Country.mmdb"

func main() {
	if len(os.Args) > 1 && (os.Args[1] == "--version" || os.Args[1] == "-version") {
		_, _ = os.Stdout.WriteString("geoipupdate " + version + "\n")
		return
	}
	logger := obs.NewLogger(os.Stderr, levelFromEnv())
	if err := run(logger); err != nil {
		logger.Error("exiting", "error", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	interval, err := parseInterval(os.Getenv("GEOIP_REFRESH_INTERVAL"))
	if err != nil {
		return err
	}
	updater := geoip.NewUpdater(
		os.Getenv("MAXMIND_ACCOUNT_ID"),
		os.Getenv("MAXMIND_LICENSE_KEY"),
		destinationFromEnv(),
		logger,
	)
	updater.Interval = interval
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	return updater.Run(ctx)
}

func destinationFromEnv() string {
	if dest := os.Getenv("GEOIP_COUNTRY_DB"); dest != "" {
		return dest
	}
	return defaultCountryDB
}

func parseInterval(value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	interval, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("GEOIP_REFRESH_INTERVAL: %w", err)
	}
	if interval <= 0 {
		return 0, errors.New("GEOIP_REFRESH_INTERVAL: must be positive")
	}
	return interval, nil
}

func levelFromEnv() slog.Level {
	level, err := obs.ParseLevel(os.Getenv("LOG_LEVEL"))
	if err != nil {
		return slog.LevelInfo
	}
	return level
}
