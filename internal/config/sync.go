package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// SyncOrigin is the origin as the sync worker reads it.
type SyncOrigin struct {
	Registry                string `yaml:"registry"`
	TokenURL                string `yaml:"token_url"`
	AllowedRepositoryPrefix string `yaml:"allowed_repository_prefix"`
}

// QueueConfig names the local SQLite queue file.
type QueueConfig struct {
	Path string `yaml:"path"`
}

// Limits bounds the sync worker.
type Limits struct {
	UploadConcurrency int `yaml:"upload_concurrency"`
	OriginQPS         int `yaml:"origin_qps"`
}

// Reconcile schedules the hourly scan of recent tags.
type Reconcile struct {
	Interval   time.Duration `yaml:"interval"`
	RecentTags int           `yaml:"recent_tags"`
}

// Auth names the environment variables holding a target's credentials.
type Auth struct {
	AccessKeyEnv string `yaml:"access_key_env"`
	SecretKeyEnv string `yaml:"secret_key_env"`
}

// Target is one object-storage bucket.
type Target struct {
	Endpoint  string `yaml:"endpoint"`
	Region    string `yaml:"region"`
	Bucket    string `yaml:"bucket"`
	Prefix    string `yaml:"prefix"`
	PathStyle bool   `yaml:"path_style"`
	Auth      *Auth  `yaml:"auth"`
}

// Sync is the compiled sync configuration.
type Sync struct {
	Queue     QueueConfig       `yaml:"queue"`
	Limits    Limits            `yaml:"limits"`
	Origin    SyncOrigin        `yaml:"origin"`
	Reconcile Reconcile         `yaml:"reconcile"`
	Targets   map[string]Target `yaml:"targets"`
}

// LoadSync reads, validates and compiles a sync configuration file.
func LoadSync(path string) (*Sync, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	s, err := ParseSync(data)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return s, nil
}

// ParseSync validates sync configuration bytes.
func ParseSync(data []byte) (*Sync, error) {
	var s Sync
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing YAML document")
	}
	s.applyDefaults()
	if err := s.Validate(); err != nil {
		return nil, err
	}
	return &s, nil
}

func (s *Sync) applyDefaults() {
	if s.Limits.UploadConcurrency == 0 {
		s.Limits.UploadConcurrency = 4
	}
	if s.Limits.OriginQPS == 0 {
		s.Limits.OriginQPS = 80
	}
	if s.Reconcile.Interval == 0 {
		s.Reconcile.Interval = time.Hour
	}
	if s.Reconcile.RecentTags == 0 {
		s.Reconcile.RecentTags = 50
	}
}

// Validate reports every structural problem in the configuration.
func (s *Sync) Validate() error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	if s.Queue.Path == "" {
		add("queue.path: must not be empty")
	}
	if s.Limits.UploadConcurrency <= 0 {
		add("limits.upload_concurrency: must be positive")
	}
	if s.Limits.OriginQPS <= 0 {
		add("limits.origin_qps: must be positive")
	}
	if err := checkURL(s.Origin.Registry); err != nil {
		add("origin.registry: %v", err)
	}
	if err := checkURL(s.Origin.TokenURL); err != nil {
		add("origin.token_url: %v", err)
	}
	if err := checkRepositoryPrefix(s.Origin.AllowedRepositoryPrefix); err != nil {
		add("origin.allowed_repository_prefix: %v", err)
	}
	if s.Reconcile.Interval <= 0 {
		add("reconcile.interval: must be positive")
	}
	if s.Reconcile.RecentTags <= 0 {
		add("reconcile.recent_tags: must be positive")
	}
	if len(s.Targets) == 0 {
		add("targets: must not be empty")
	}
	for name, t := range s.Targets {
		if err := checkURL(t.Endpoint); err != nil {
			add("targets.%s.endpoint: %v", name, err)
		}
		if t.Region == "" {
			add("targets.%s.region: must not be empty", name)
		}
		if t.Bucket == "" {
			add("targets.%s.bucket: must not be empty", name)
		}
		if err := checkTargetPrefix(t.Prefix); err != nil {
			add("targets.%s.prefix: %v", name, err)
		}
		if t.Auth != nil {
			if t.Auth.AccessKeyEnv == "" {
				add("targets.%s.auth.access_key_env: must not be empty", name)
			}
			if t.Auth.SecretKeyEnv == "" {
				add("targets.%s.auth.secret_key_env: must not be empty", name)
			}
		}
	}
	return errors.Join(errs...)
}
