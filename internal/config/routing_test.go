package config

import (
	"context"
	"io"
	"log/slog"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const minimalRouting = `
info_url: https://example.org/info
privacy_url: https://example.org/privacy
origin:
  registry: https://ghcr.io
  token_url: https://ghcr.io/token
  allowed_repository_prefixes: ["drycc/"]
mirrors:
  a:
    blob_base: https://a.example/sha256/
    weight: 50
  b:
    blob_base: https://b.example/sha256/
    weight: 50
groups:
  domestic:
    strategy: sticky-round-robin
    members: [a, b]
  overseas:
    strategy: primary-fallback
    members: [a, b]
rules:
  - match: {ip_cidr: ["10.0.0.0/8"]}
    target: origin
  - match: MATCH
    target: overseas
`

func TestExampleConfigsLoad(t *testing.T) {
	r, err := LoadRouting("../../configs/routing.example.yaml")
	if err != nil {
		t.Fatalf("routing.example.yaml: %v", err)
	}
	defer func() { _ = r.Close() }()
	if len(r.Rules) != 3 || len(r.Groups) != 2 || len(r.Mirrors) != 4 {
		t.Errorf("unexpected example shape: rules=%d groups=%d mirrors=%d", len(r.Rules), len(r.Groups), len(r.Mirrors))
	}
	if _, err := LoadSync("../../configs/sync.example.yaml"); err != nil {
		t.Fatalf("sync.example.yaml: %v", err)
	}
}

func TestUnknownFieldRejected(t *testing.T) {
	_, err := ParseRouting([]byte(minimalRouting + "\nbogus_key: 1\n"))
	if err == nil || !strings.Contains(err.Error(), "bogus_key") {
		t.Fatalf("error = %v, want unknown field bogus_key", err)
	}
}

func TestUnknownMatchKeyRejected(t *testing.T) {
	bad := strings.Replace(minimalRouting, `{ip_cidr: ["10.0.0.0/8"]}`, `{ip_cidrs: ["10.0.0.0/8"]}`, 1)
	_, err := ParseRouting([]byte(bad))
	if err == nil || !strings.Contains(err.Error(), "ip_cidrs") {
		t.Fatalf("error = %v, want unknown match key ip_cidrs", err)
	}
}

func TestMissingTrailingMatchNamesIndex(t *testing.T) {
	bad := strings.Replace(minimalRouting, "  - match: MATCH\n    target: overseas\n", "  - match: {geoip: CN}\n    target: overseas\n", 1)
	_, err := ParseRouting([]byte(bad))
	if err == nil || !strings.Contains(err.Error(), "rules[1]") {
		t.Fatalf("error = %v, want it to name rules[1]", err)
	}
}

func TestEarlyMatchRejected(t *testing.T) {
	bad := strings.Replace(minimalRouting, `{ip_cidr: ["10.0.0.0/8"]}`, "MATCH", 1)
	_, err := ParseRouting([]byte(bad))
	if err == nil || !strings.Contains(err.Error(), "rules[0]") {
		t.Fatalf("error = %v, want it to name rules[0]", err)
	}
}

func TestBlobBaseMustEndWithSlash(t *testing.T) {
	bad := strings.Replace(minimalRouting, "https://a.example/sha256/", "https://a.example/sha256", 1)
	_, err := ParseRouting([]byte(bad))
	if err == nil || !strings.Contains(err.Error(), "blob_base") {
		t.Fatalf("error = %v, want blob_base rejection", err)
	}
}

func TestUnknownRuleTargetRejected(t *testing.T) {
	bad := strings.Replace(minimalRouting, "    target: overseas\n", "    target: nowhere\n", 1)
	_, err := ParseRouting([]byte(bad))
	if err == nil || !strings.Contains(err.Error(), "nowhere") {
		t.Fatalf("error = %v, want unknown group rejection", err)
	}
}

func TestEmptyRepositoryPrefixesRejected(t *testing.T) {
	bad := strings.Replace(minimalRouting, `allowed_repository_prefixes: ["drycc/"]`, `allowed_repository_prefixes: []`, 1)
	_, err := ParseRouting([]byte(bad))
	if err == nil || !strings.Contains(err.Error(), "allowed_repository_prefixes") {
		t.Fatalf("error = %v, want empty prefix rejection", err)
	}
}

func TestRepositoryPrefixMustEndWithSlash(t *testing.T) {
	bad := strings.Replace(minimalRouting, `allowed_repository_prefixes: ["drycc/"]`, `allowed_repository_prefixes: ["drycc"]`, 1)
	_, err := ParseRouting([]byte(bad))
	if err == nil || !strings.Contains(err.Error(), "allowed_repository_prefixes") {
		t.Fatalf("error = %v, want trailing slash rejection", err)
	}
}

func TestMatchCompiled(t *testing.T) {
	r, err := ParseRouting([]byte(minimalRouting))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	for _, tc := range []struct {
		ip, repo, group string
	}{
		{"10.0.0.5", "drycc/controller", "origin"},
		{"203.0.113.1", "drycc/controller", "overseas"},
	} {
		group, ruleID := r.Match(context.Background(), netip.MustParseAddr(tc.ip), tc.repo)
		if group != tc.group {
			t.Errorf("%s: group = %q (rule %s), want %q", tc.ip, group, ruleID, tc.group)
		}
	}
}

func TestMembersOrder(t *testing.T) {
	r, err := ParseRouting([]byte(minimalRouting))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()

	primary := r.Members("overseas", "203.0.113.1")
	if len(primary) != 2 || primary[0].Name != "a" || primary[1].Name != "b" {
		t.Fatalf("primary-fallback order = %v", primary)
	}
	sticky := r.Members("domestic", "203.0.113.1")
	if len(sticky) != 2 {
		t.Fatalf("sticky order = %v", sticky)
	}
	again := r.Members("domestic", "203.0.113.1")
	if sticky[0] != again[0] {
		t.Fatalf("sticky order is not stable: %v vs %v", sticky, again)
	}
	if got := r.Members("missing", "203.0.113.1"); got != nil {
		t.Errorf("unknown group returned %v", got)
	}
}

func TestAllowedRepositoryMultiplePrefixes(t *testing.T) {
	withAddons := strings.Replace(minimalRouting,
		`allowed_repository_prefixes: ["drycc/"]`,
		"allowed_repository_prefixes: [\"drycc/\", \"drycc-addons/\"]", 1)
	r, err := ParseRouting([]byte(withAddons))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if !r.AllowedRepository("drycc/controller") || !r.AllowedRepository("drycc-addons/addons") {
		t.Error("both configured prefixes should be allowed")
	}
	if r.AllowedRepository("other/controller") {
		t.Error("other/controller should be refused")
	}
}

func TestAllowedRepository(t *testing.T) {
	r, err := ParseRouting([]byte(minimalRouting))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if !r.AllowedRepository("drycc/controller") {
		t.Error("drycc/controller should be allowed")
	}
	if r.AllowedRepository("drycc-addons/addons") {
		t.Error("drycc-addons/addons should be refused by a single-prefix configuration")
	}
	if r.AllowedRepository("other/controller") {
		t.Error("other/controller should be refused")
	}
}

func TestSyncPrefixValidation(t *testing.T) {
	data, err := os.ReadFile("../../configs/sync.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"registry", "/registry/"} {
		broken := strings.Replace(string(data), "    prefix: registry/\n", "    prefix: "+bad+"\n", 1)
		if broken == string(data) {
			t.Fatal("fixture replacement did not apply")
		}
		if _, err := ParseSync([]byte(broken)); err == nil || !strings.Contains(err.Error(), "prefix") {
			t.Errorf("prefix %q: error = %v, want prefix rejection", bad, err)
		}
	}
}

func TestSyncUnknownFieldRejected(t *testing.T) {
	data, err := os.ReadFile("../../configs/sync.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseSync([]byte(string(data) + "\nextra: true\n")); err == nil || !strings.Contains(err.Error(), "extra") {
		t.Fatalf("error = %v, want unknown field rejection", err)
	}
}

func TestManagerReloadKeepsPreviousOnFailure(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routing.yaml")
	if err := os.WriteFile(path, []byte(minimalRouting), 0o600); err != nil {
		t.Fatal(err)
	}
	var logged strings.Builder
	log := slog.New(slog.NewJSONHandler(&logged, nil))
	m, err := NewManager(path, log)
	if err != nil {
		t.Fatal(err)
	}
	first := m.Current()

	if err := os.WriteFile(path, []byte("not: valid: routing"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(); err == nil {
		t.Fatal("reload of invalid configuration succeeded")
	}
	if m.Current() != first {
		t.Fatal("failed reload replaced the previous configuration")
	}
	if !strings.Contains(logged.String(), `"level":"ERROR"`) {
		t.Fatalf("failed reload was not logged at error: %s", logged.String())
	}

	if err := os.WriteFile(path, []byte(strings.Replace(minimalRouting, "weight: 50", "weight: 60", 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := m.Reload(); err != nil {
		t.Fatalf("valid reload: %v", err)
	}
	if m.Current() == first {
		t.Fatal("valid reload did not replace the configuration")
	}
	if got := m.Current().Mirrors["a"].Weight; got != 60 {
		t.Errorf("reloaded weight = %v, want 60", got)
	}
}

func TestManagerRequiresValidInitialConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routing.yaml")
	if err := os.WriteFile(path, []byte("bogus: true"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewManager(path, slog.New(slog.NewJSONHandler(io.Discard, nil))); err == nil {
		t.Fatal("manager accepted an invalid configuration")
	}
}

func TestGeoIPEnvOverrides(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routing.yaml")
	if err := os.WriteFile(path, []byte(minimalRouting+`
geoip:
  country_db: /from/file/Country.mmdb
  asn_db: /from/file/ASN.mmdb
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("GEOIP_COUNTRY_DB", "/from/env/Country.mmdb")
	t.Setenv("GEOIP_ASN_DB", "/from/env/ASN.mmdb")
	r, err := LoadRouting(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	if r.GeoIP.CountryDB != "/from/env/Country.mmdb" || r.GeoIP.ASNPath != "/from/env/ASN.mmdb" {
		t.Fatalf("geoip paths = %+v, want the environment overrides", r.GeoIP)
	}
}

func TestOriginHeaderTimeout(t *testing.T) {
	r, err := ParseRouting([]byte(minimalRouting))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.Origin.HeaderTimeout, DefaultOriginHeaderTimeout; got != want {
		t.Errorf("default header timeout = %v, want %v", got, want)
	}

	withTimeout := strings.Replace(minimalRouting,
		`allowed_repository_prefixes: ["drycc/"]`,
		"allowed_repository_prefixes: [\"drycc/\"]\n  header_timeout: 45s", 1)
	r, err = ParseRouting([]byte(withTimeout))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := r.Origin.HeaderTimeout, 45*time.Second; got != want {
		t.Errorf("configured header timeout = %v, want %v", got, want)
	}

	bad := strings.Replace(minimalRouting,
		`allowed_repository_prefixes: ["drycc/"]`,
		"allowed_repository_prefixes: [\"drycc/\"]\n  header_timeout: -1s", 1)
	if _, err := ParseRouting([]byte(bad)); err == nil || !strings.Contains(err.Error(), "header_timeout") {
		t.Fatalf("error = %v, want header_timeout rejection", err)
	}
}
