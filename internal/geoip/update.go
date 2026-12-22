package geoip

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/oschwald/maxminddb-golang/v2"
)

// DefaultUpdateURL is MaxMind's permalink for the GeoLite2 Country database.
// The endpoint redirects to a short-lived signed URL; requests carry Basic
// auth with the account ID and license key.
const DefaultUpdateURL = "https://download.maxmind.com/geoip/databases/GeoLite2-Country/download?suffix=tar.gz"

const (
	defaultInterval = 24 * time.Hour
	retryInterval   = 5 * time.Minute
	maxDatabaseSize = 100 << 20
	databaseName    = "GeoLite2-Country.mmdb"
)

// Updater refreshes the GeoLite2 Country database. It checks the remote
// Last-Modified value first and downloads only when the database changed, so
// routine checks do not consume MaxMind's daily download quota.
type Updater struct {
	URL        string
	AccountID  string
	LicenseKey string
	Dest       string
	Client     *http.Client
	Log        *slog.Logger
	Interval   time.Duration

	validate func(string) error
}

// NewUpdater returns an updater for one database path.
func NewUpdater(accountID, licenseKey, dest string, log *slog.Logger) *Updater {
	if log == nil {
		log = slog.Default()
	}
	return &Updater{
		URL:        DefaultUpdateURL,
		AccountID:  accountID,
		LicenseKey: licenseKey,
		Dest:       dest,
		Client:     &http.Client{Timeout: 5 * time.Minute},
		Log:        log,
		Interval:   defaultInterval,
		validate:   validateDatabase,
	}
}

// Run checks for an update immediately and then once per Interval until ctx is
// cancelled. Missing credentials disable the updater without stopping the
// container; an existing database remains in use.
func (u *Updater) Run(ctx context.Context) error {
	if u.Log == nil {
		u.Log = slog.Default()
	}
	if u.AccountID == "" || u.LicenseKey == "" {
		u.Log.Warn("geoip update disabled: MAXMIND_ACCOUNT_ID and MAXMIND_LICENSE_KEY are not set")
		<-ctx.Done()
		return nil
	}
	interval := u.Interval
	if interval <= 0 {
		interval = defaultInterval
	}
	for {
		changed, err := u.UpdateOnce(ctx)
		wait := interval
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			u.Log.Error("geoip database update failed", "path", u.Dest, "error", err)
			if wait > retryInterval {
				wait = retryInterval
			}
		} else if changed {
			u.Log.Info("geoip database updated", "path", u.Dest)
		} else {
			u.Log.Debug("geoip database is up to date", "path", u.Dest)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// UpdateOnce checks the remote version and downloads, validates and atomically
// replaces the database when it changed. An existing database is left intact
// when any step of the update fails.
func (u *Updater) UpdateOnce(ctx context.Context) (bool, error) {
	if u.AccountID == "" || u.LicenseKey == "" {
		return false, errors.New("MAXMIND_ACCOUNT_ID and MAXMIND_LICENSE_KEY are required")
	}
	if u.Dest == "" {
		return false, errors.New("geoip database destination is empty")
	}
	url := u.URL
	if url == "" {
		url = DefaultUpdateURL
	}
	client := redirectClient(u.Client)
	validate := u.validate
	if validate == nil {
		validate = validateDatabase
	}

	dir := filepath.Dir(u.Dest)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, fmt.Errorf("create geoip directory: %w", err)
	}
	remote, err := u.remoteVersion(ctx, client, url)
	if err != nil {
		return false, err
	}
	versionPath := u.Dest + ".version"
	if info, err := os.Stat(u.Dest); err == nil && info.Size() > 0 {
		if local, err := os.ReadFile(versionPath); err == nil &&
			strings.TrimSpace(string(local)) == remote {
			return false, nil
		}
	}

	tmpPath, err := u.download(ctx, client, url)
	if err != nil {
		return false, err
	}
	defer func() { _ = os.Remove(tmpPath) }()
	if err := validate(tmpPath); err != nil {
		return false, fmt.Errorf("downloaded database is invalid: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		return false, fmt.Errorf("set database mode: %w", err)
	}
	if err := os.Rename(tmpPath, u.Dest); err != nil {
		return false, fmt.Errorf("replace database: %w", err)
	}
	if err := writeVersion(versionPath, remote); err != nil {
		return false, err
	}
	return true, nil
}

// redirectClient returns a client that never forwards Basic credentials to a
// different scheme, host, or port when MaxMind redirects to its signed download
// URL, and keeps a caller-supplied redirect policy.
func redirectClient(client *http.Client) *http.Client {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	clone := *client
	previous := client.CheckRedirect
	clone.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) > 0 {
			initial := via[0].URL
			if req.URL.Scheme != initial.Scheme || req.URL.Host != initial.Host {
				req.Header.Del("Authorization")
			}
		}
		if previous != nil {
			return previous(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &clone
}

func (u *Updater) remoteVersion(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(u.AccountID, u.LicenseKey)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("check geoip database version: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("check geoip database version: unexpected status %s", resp.Status)
	}
	version := resp.Header.Get("Last-Modified")
	if version == "" {
		version = resp.Header.Get("ETag")
	}
	if version == "" {
		return "", errors.New("check geoip database version: response has no Last-Modified or ETag")
	}
	return version, nil
}

func (u *Updater) download(ctx context.Context, client *http.Client, url string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	req.SetBasicAuth(u.AccountID, u.LicenseKey)
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("download geoip database: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download geoip database: unexpected status %s", resp.Status)
	}
	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		return "", fmt.Errorf("download geoip database: %w", err)
	}
	defer func() { _ = gz.Close() }()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return "", errors.New("download geoip database: archive does not contain " + databaseName)
		}
		if err != nil {
			return "", fmt.Errorf("download geoip database: %w", err)
		}
		if filepath.Base(hdr.Name) != databaseName {
			continue
		}
		if hdr.Typeflag != tar.TypeReg || hdr.Size <= 0 || hdr.Size > maxDatabaseSize {
			return "", fmt.Errorf("download geoip database: unexpected %s entry", databaseName)
		}
		tmp, err := os.CreateTemp(filepath.Dir(u.Dest), ".GeoLite2-Country-*.tmp")
		if err != nil {
			return "", fmt.Errorf("create temporary database: %w", err)
		}
		tmpPath := tmp.Name()
		if _, err := io.CopyN(tmp, tr, hdr.Size); err != nil {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("download geoip database: %w", err)
		}
		if err := tmp.Close(); err != nil {
			_ = os.Remove(tmpPath)
			return "", fmt.Errorf("write temporary database: %w", err)
		}
		return tmpPath, nil
	}
}

func writeVersion(path, version string) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".GeoLite2-Country-*.version.tmp")
	if err != nil {
		return fmt.Errorf("create geoip version file: %w", err)
	}
	tmpPath := tmp.Name()
	if _, err := tmp.WriteString(version + "\n"); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write geoip version file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("write geoip version file: %w", err)
	}
	if err := os.Chmod(tmpPath, 0o644); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("set geoip version file mode: %w", err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("replace geoip version file: %w", err)
	}
	return nil
}

func validateDatabase(path string) error {
	r, err := maxminddb.Open(path)
	if err != nil {
		return err
	}
	return r.Close()
}
