// Package config loads, validates and compiles routing.yaml and sync.yaml.
// YAML is decoded with unknown-field rejection and compiled once at load time;
// the request path never parses YAML.
package config

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"net/url"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/drycc/signpost/internal/geoip"
	"github.com/drycc/signpost/internal/rules"
	"github.com/drycc/signpost/internal/select"
)

// Group strategies.
const (
	StrategyPrimaryFallback  = "primary-fallback"
	StrategyStickyRoundRobin = "sticky-round-robin"
)

// MaxSignedURLTTL is the upper bound on how long an origin signed blob URL is
// cached, independent of the configured value.
const MaxSignedURLTTL = 4 * time.Minute

// DefaultOriginHeaderTimeout bounds waiting for the origin's response headers
// when origin.header_timeout is not set. Large blob uploads can take longer
// than a few seconds for the origin to finalize, so the default leaves room
// while still failing fast on a dead origin.
const DefaultOriginHeaderTimeout = 2 * time.Minute

// Origin is the authoritative registry configuration.
type Origin struct {
	Registry                  string        `yaml:"registry"`
	TokenURL                  string        `yaml:"token_url"`
	AllowedRepositoryPrefixes []string      `yaml:"allowed_repository_prefixes"`
	SignedURLTTL              time.Duration `yaml:"signed_url_ttl"`
	HeaderTimeout             time.Duration `yaml:"header_timeout"`
}

// Mirror is one object-storage endpoint that serves blobs by digest.
type Mirror struct {
	BlobBase string  `yaml:"blob_base"`
	Weight   float64 `yaml:"weight"`
}

// Group is an ordered candidate set of mirrors.
type Group struct {
	Strategy string   `yaml:"strategy"`
	Members  []string `yaml:"members"`
}

// Match is a rule matcher. In YAML it is either the scalar MATCH or a mapping
// with one or more conditions; all conditions in a mapping must hold.
type Match struct {
	All        bool
	RepoPrefix string
	GeoIP      []string
	ASN        []uint32
	IPCIDR     []string
}

// UnmarshalYAML decodes MATCH or a strict mapping of known matchers.
func (m *Match) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		if node.Value == "MATCH" {
			*m = Match{All: true}
			return nil
		}
		return fmt.Errorf("line %d: unknown match %q; use MATCH or a mapping", node.Line, node.Value)
	}
	if node.Kind != yaml.MappingNode {
		return fmt.Errorf("line %d: match must be MATCH or a mapping", node.Line)
	}
	var out Match
	for i := 0; i+1 < len(node.Content); i += 2 {
		key, val := node.Content[i], node.Content[i+1]
		switch key.Value {
		case "repo_prefix":
			if err := val.Decode(&out.RepoPrefix); err != nil {
				return err
			}
		case "geoip":
			list, err := decodeStringList(val)
			if err != nil {
				return err
			}
			out.GeoIP = list
		case "asn":
			list, err := decodeUint32List(val)
			if err != nil {
				return err
			}
			out.ASN = list
		case "ip_cidr":
			list, err := decodeStringList(val)
			if err != nil {
				return err
			}
			out.IPCIDR = list
		default:
			return fmt.Errorf("line %d: unknown match key %q", key.Line, key.Value)
		}
	}
	if out.RepoPrefix == "" && len(out.GeoIP) == 0 && len(out.ASN) == 0 && len(out.IPCIDR) == 0 {
		return fmt.Errorf("line %d: match has no condition", node.Line)
	}
	*m = out
	return nil
}

// decodeStringList accepts a single scalar or a sequence, so both
// `geoip: CN` and `geoip: [CN, HK]` are valid.
func decodeStringList(node *yaml.Node) ([]string, error) {
	if node.Kind == yaml.ScalarNode {
		var single string
		if err := node.Decode(&single); err != nil {
			return nil, err
		}
		return []string{single}, nil
	}
	var list []string
	if err := node.Decode(&list); err != nil {
		return nil, err
	}
	return list, nil
}

// decodeUint32List accepts a single scalar or a sequence.
func decodeUint32List(node *yaml.Node) ([]uint32, error) {
	if node.Kind == yaml.ScalarNode {
		var single uint32
		if err := node.Decode(&single); err != nil {
			return nil, err
		}
		return []uint32{single}, nil
	}
	var list []uint32
	if err := node.Decode(&list); err != nil {
		return nil, err
	}
	return list, nil
}

// Rule pairs a matcher with the group it selects.
type Rule struct {
	Match  Match  `yaml:"match"`
	Target string `yaml:"target"`
}

// Health configures mirror health checks.
type Health struct {
	Interval time.Duration `yaml:"interval"`
	Timeout  time.Duration `yaml:"timeout"`
	Failures int           `yaml:"failures"`
	Recover  int           `yaml:"recover"`
}

// Probe configures the existence cache and breaker.
type Probe struct {
	TTLMissing        time.Duration `yaml:"ttl_missing"`
	MaxMissingEntries int           `yaml:"max_missing_entries"`
	BreakerThreshold  int           `yaml:"breaker_threshold"`
	BreakerCooldown   time.Duration `yaml:"breaker_cooldown"`
}

// GeoIP names the optional MaxMind database files.
type GeoIP struct {
	CountryDB string `yaml:"country_db"`
	ASNPath   string `yaml:"asn_db"`
}

// Routing is the compiled routing configuration.
type Routing struct {
	InfoURL    string            `yaml:"info_url"`
	PrivacyURL string            `yaml:"privacy_url"`
	Origin     Origin            `yaml:"origin"`
	Mirrors    map[string]Mirror `yaml:"mirrors"`
	Groups     map[string]Group  `yaml:"groups"`
	Rules      []Rule            `yaml:"rules"`
	Health     Health            `yaml:"health"`
	Probe      Probe             `yaml:"probe"`
	GeoIP      GeoIP             `yaml:"geoip"`

	geo     *geoip.DB
	decider *rules.Set
}

// LoadRouting reads, validates and compiles a routing configuration file. The
// GEOIP_COUNTRY_DB and GEOIP_ASN_DB environment variables override the database
// paths from the file.
func LoadRouting(path string) (*Routing, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	r, err := parseRouting(data, geoipOverrides())
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return r, nil
}

// geoipOverrides reads the database path overrides from the environment.
func geoipOverrides() GeoIP {
	return GeoIP{
		CountryDB: os.Getenv("GEOIP_COUNTRY_DB"),
		ASNPath:   os.Getenv("GEOIP_ASN_DB"),
	}
}

// ParseRouting validates and compiles routing configuration bytes.
func ParseRouting(data []byte) (*Routing, error) {
	return parseRouting(data, GeoIP{})
}

func parseRouting(data []byte, overrides GeoIP) (*Routing, error) {
	var r Routing
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&r); err != nil {
		return nil, err
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); err != io.EOF {
		return nil, fmt.Errorf("unexpected trailing YAML document")
	}
	r.applyDefaults()
	if overrides.CountryDB != "" {
		r.GeoIP.CountryDB = overrides.CountryDB
	}
	if overrides.ASNPath != "" {
		r.GeoIP.ASNPath = overrides.ASNPath
	}
	if err := r.Validate(); err != nil {
		return nil, err
	}
	if err := r.compile(); err != nil {
		return nil, err
	}
	return &r, nil
}

func (r *Routing) applyDefaults() {
	if r.Origin.SignedURLTTL == 0 {
		r.Origin.SignedURLTTL = MaxSignedURLTTL
	}
	if r.Origin.HeaderTimeout == 0 {
		r.Origin.HeaderTimeout = DefaultOriginHeaderTimeout
	}
	if r.Health.Interval == 0 {
		r.Health.Interval = 30 * time.Second
	}
	if r.Health.Timeout == 0 {
		r.Health.Timeout = 3 * time.Second
	}
	if r.Health.Failures == 0 {
		r.Health.Failures = 3
	}
	if r.Health.Recover == 0 {
		r.Health.Recover = 2
	}
	if r.Probe.TTLMissing == 0 {
		r.Probe.TTLMissing = 10 * time.Minute
	}
	if r.Probe.MaxMissingEntries == 0 {
		r.Probe.MaxMissingEntries = 10000
	}
	if r.Probe.BreakerThreshold == 0 {
		r.Probe.BreakerThreshold = 5
	}
	if r.Probe.BreakerCooldown == 0 {
		r.Probe.BreakerCooldown = 30 * time.Second
	}
}

// Validate reports every structural problem in the configuration.
func (r *Routing) Validate() error {
	var errs []error
	add := func(format string, args ...any) {
		errs = append(errs, fmt.Errorf(format, args...))
	}

	for _, u := range []struct{ name, value string }{
		{"info_url", r.InfoURL},
		{"privacy_url", r.PrivacyURL},
	} {
		if err := checkURL(u.value); err != nil {
			add("%s: %v", u.name, err)
		}
	}
	if err := checkURL(r.Origin.Registry); err != nil {
		add("origin.registry: %v", err)
	}
	if err := checkURL(r.Origin.TokenURL); err != nil {
		add("origin.token_url: %v", err)
	}
	if err := checkRepositoryPrefixes(r.Origin.AllowedRepositoryPrefixes); err != nil {
		add("origin.allowed_repository_prefixes: %v", err)
	}
	if r.Origin.SignedURLTTL < 0 {
		add("origin.signed_url_ttl: must not be negative")
	}
	if r.Origin.HeaderTimeout <= 0 {
		add("origin.header_timeout: must be positive")
	}

	for name, m := range r.Mirrors {
		if name == "" {
			add("mirrors: name must not be empty")
		}
		if err := checkURL(m.BlobBase); err != nil {
			add("mirrors.%s.blob_base: %v", name, err)
		} else if !strings.HasSuffix(m.BlobBase, "/") {
			add("mirrors.%s.blob_base: must end with /", name)
		}
		if m.Weight <= 0 {
			add("mirrors.%s.weight: must be positive", name)
		}
	}

	for name, g := range r.Groups {
		switch g.Strategy {
		case StrategyPrimaryFallback, StrategyStickyRoundRobin:
		default:
			add("groups.%s.strategy: unknown strategy %q", name, g.Strategy)
		}
		if len(g.Members) == 0 {
			add("groups.%s.members: must not be empty", name)
		}
		seen := map[string]bool{}
		for _, m := range g.Members {
			if _, ok := r.Mirrors[m]; !ok {
				add("groups.%s.members: unknown mirror %q", name, m)
			}
			if seen[m] {
				add("groups.%s.members: duplicate mirror %q", name, m)
			}
			seen[m] = true
		}
	}

	if len(r.Rules) == 0 {
		add("rules: must not be empty")
	}
	for i, rule := range r.Rules {
		if rule.Target == "" {
			add("rules[%d].target: must not be empty", i)
		} else if rule.Target != rules.TargetOrigin {
			if _, ok := r.Groups[rule.Target]; !ok {
				add("rules[%d].target: unknown group %q", i, rule.Target)
			}
		}
		for _, code := range rule.Match.GeoIP {
			if strings.TrimSpace(code) == "" {
				add("rules[%d].match.geoip: empty code", i)
			}
		}
		for _, asn := range rule.Match.ASN {
			if asn == 0 {
				add("rules[%d].match.asn: must be positive", i)
			}
		}
		for _, block := range rule.Match.IPCIDR {
			if _, err := netip.ParsePrefix(block); err != nil {
				add("rules[%d].match.ip_cidr: %v", i, err)
			}
		}
	}
	if len(r.Rules) > 0 {
		last := len(r.Rules) - 1
		for i, rule := range r.Rules {
			if rule.Match.All && i != last {
				add("rules[%d]: MATCH must be the last rule", i)
			}
		}
		if !r.Rules[last].Match.All {
			add("rules[%d]: last rule must be MATCH", last)
		}
	}

	if r.Health.Interval <= 0 {
		add("health.interval: must be positive")
	}
	if r.Health.Timeout <= 0 {
		add("health.timeout: must be positive")
	}
	if r.Health.Failures <= 0 {
		add("health.failures: must be positive")
	}
	if r.Health.Recover <= 0 {
		add("health.recover: must be positive")
	}
	if r.Probe.TTLMissing <= 0 {
		add("probe.ttl_missing: must be positive")
	}
	if r.Probe.MaxMissingEntries <= 0 {
		add("probe.max_missing_entries: must be positive")
	}
	if r.Probe.BreakerThreshold <= 0 {
		add("probe.breaker_threshold: must be positive")
	}
	if r.Probe.BreakerCooldown <= 0 {
		add("probe.breaker_cooldown: must be positive")
	}

	return errors.Join(errs...)
}

// compile builds the rule decision function and opens the GeoIP databases.
func (r *Routing) compile() error {
	list := make([]rules.Rule, 0, len(r.Rules))
	for i, rule := range r.Rules {
		compiled := rules.Rule{
			Index:      i,
			Target:     rule.Target,
			All:        rule.Match.All,
			RepoPrefix: rule.Match.RepoPrefix,
		}
		if len(rule.Match.GeoIP) > 0 {
			compiled.Countries = make(map[string]struct{}, len(rule.Match.GeoIP))
			for _, code := range rule.Match.GeoIP {
				compiled.Countries[strings.ToUpper(code)] = struct{}{}
			}
		}
		if len(rule.Match.ASN) > 0 {
			compiled.ASNs = make(map[uint32]struct{}, len(rule.Match.ASN))
			for _, asn := range rule.Match.ASN {
				compiled.ASNs[asn] = struct{}{}
			}
		}
		if len(rule.Match.IPCIDR) > 0 {
			trie := rules.NewTrieMap[bool]()
			for _, block := range rule.Match.IPCIDR {
				prefix, err := netip.ParsePrefix(block)
				if err != nil {
					return fmt.Errorf("rules[%d].match.ip_cidr: %w", i, err)
				}
				trie.Insert(prefix, true)
			}
			compiled.CIDRs = trie
		}
		list = append(list, compiled)
	}
	geo, err := geoip.Open(r.GeoIP.CountryDB, r.GeoIP.ASNPath)
	if err != nil {
		return err
	}
	set, err := rules.New(list, geo)
	if err != nil {
		_ = geo.Close()
		return err
	}
	r.geo = geo
	r.decider = set
	return nil
}

// Close releases the GeoIP databases.
func (r *Routing) Close() error { return r.geo.Close() }

// Match returns the group and rule identifier selected for the client address
// and repository.
func (r *Routing) Match(ctx context.Context, ip netip.Addr, repo string) (group, ruleID string) {
	return r.decider.Match(ctx, ip, repo)
}

// AllowedRepository reports whether repo is under a configured prefix.
func (r *Routing) AllowedRepository(repo string) bool {
	for _, prefix := range r.Origin.AllowedRepositoryPrefixes {
		if strings.HasPrefix(repo, prefix) {
			return true
		}
	}
	return false
}

// Members returns the group's mirrors in the order the strategy puts them for
// the given selection key (the client address). Unknown groups return nil.
func (r *Routing) Members(group, key string) []selection.Member {
	g, ok := r.Groups[group]
	if !ok {
		return nil
	}
	members := make([]selection.Member, 0, len(g.Members))
	for _, name := range g.Members {
		m, ok := r.Mirrors[name]
		if !ok {
			continue
		}
		members = append(members, selection.Member{Name: name, Weight: m.Weight})
	}
	if g.Strategy == StrategyStickyRoundRobin {
		return selection.Ordered(members, key)
	}
	return members
}

// Mirror returns a mirror by name.
func (r *Routing) Mirror(name string) (Mirror, bool) {
	m, ok := r.Mirrors[name]
	return m, ok
}

// Country returns the GeoIP country and region for an address.
func (r *Routing) Country(ip netip.Addr) (country, region string, ok bool) {
	return r.geo.Country(ip)
}

// ASN returns the GeoIP autonomous system number for an address.
func (r *Routing) ASN(ip netip.Addr) (uint32, bool) {
	return r.geo.ASN(ip)
}

func checkURL(raw string) error {
	if raw == "" {
		return fmt.Errorf("must not be empty")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return fmt.Errorf("must be an http or https URL")
	}
	if u.Host == "" {
		return fmt.Errorf("must include a host")
	}
	return nil
}

func checkRepositoryPrefixes(prefixes []string) error {
	if len(prefixes) == 0 {
		return fmt.Errorf("must not be empty")
	}
	for i, prefix := range prefixes {
		if err := checkRepositoryPrefix(prefix); err != nil {
			return fmt.Errorf("[%d]: %w", i, err)
		}
	}
	return nil
}

func checkRepositoryPrefix(prefix string) error {
	if prefix == "" {
		return fmt.Errorf("must not be empty")
	}
	if strings.HasPrefix(prefix, "/") {
		return fmt.Errorf("must not start with /")
	}
	if !strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("must end with /")
	}
	return nil
}

func checkTargetPrefix(prefix string) error {
	if prefix == "" {
		return nil
	}
	if strings.HasPrefix(prefix, "/") {
		return fmt.Errorf("must not start with /")
	}
	if !strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("must end with /")
	}
	return nil
}
