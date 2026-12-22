package config

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const syncWithAuth = `
queue:
  path: /var/lib/signpost-sync/queue.db
origin:
  registry: http://127.0.0.1:5000
  token_url: http://127.0.0.1:5000/token
  allowed_repository_prefixes: ["drycc/"]
targets:
  t1:
    endpoint: http://127.0.0.1:9002
    region: us-east-1
    bucket: b
    prefix: ""
    path_style: true
    auth:
      access_key: %s
      secret_key: %s
`

func TestSyncSecretLiteral(t *testing.T) {
	cfg, err := ParseSync([]byte(fmt.Sprintf(syncWithAuth, "literal-key", "literal-secret")))
	if err != nil {
		t.Fatal(err)
	}
	auth := cfg.Targets["t1"].Auth
	key, err := auth.AccessKey.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	secret, err := auth.SecretKey.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if key != "literal-key" || secret != "literal-secret" {
		t.Fatalf("resolved = %q %q", key, secret)
	}
}

func TestSyncSecretEnvironmentReference(t *testing.T) {
	t.Setenv("SIGNPOST_TEST_KEY", "env-key")
	t.Setenv("SIGNPOST_TEST_SECRET", "env-secret")
	cfg, err := ParseSync([]byte(fmt.Sprintf(syncWithAuth,
		"${SIGNPOST_TEST_KEY}", "${SIGNPOST_TEST_SECRET}")))
	if err != nil {
		t.Fatal(err)
	}
	auth := cfg.Targets["t1"].Auth
	key, err := auth.AccessKey.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	secret, err := auth.SecretKey.Resolve()
	if err != nil {
		t.Fatal(err)
	}
	if key != "env-key" || secret != "env-secret" {
		t.Fatalf("resolved = %q %q", key, secret)
	}
}

// Parsing and validation must not require the referenced variables, so
// signpostd and signctl validate can load the file without credentials.
func TestSyncSecretUnsetResolvesAtUse(t *testing.T) {
	t.Setenv("SIGNPOST_UNSET_KEY", "")
	cfg, err := ParseSync([]byte(fmt.Sprintf(syncWithAuth,
		"${SIGNPOST_UNSET_KEY}", "literal-secret")))
	if err != nil {
		t.Fatalf("parse failed without the variable: %v", err)
	}
	_, err = cfg.Targets["t1"].Auth.AccessKey.Resolve()
	if err == nil || !strings.Contains(err.Error(), "SIGNPOST_UNSET_KEY") {
		t.Fatalf("resolve error = %v, want the variable name", err)
	}
}

func TestSyncSecretRejectsMalformedReference(t *testing.T) {
	for _, value := range []string{"${SIGNPOST_KEY:-default}", "${}", "${1BAD}", "${OPEN", "prefix-${SIGNPOST_KEY}"} {
		if _, err := ParseSync([]byte(fmt.Sprintf(syncWithAuth, value, "secret"))); err == nil ||
			!strings.Contains(err.Error(), "credential must be a literal or a whole-value ${NAME} reference") {
			t.Errorf("value %q: error = %v, want a credential syntax error", value, err)
		}
	}
}

func TestSyncAuthRequiresBothValues(t *testing.T) {
	data := `
queue:
  path: /var/lib/signpost-sync/queue.db
origin:
  registry: http://127.0.0.1:5000
  token_url: http://127.0.0.1:5000/token
  allowed_repository_prefixes: ["drycc/"]
targets:
  t1:
    endpoint: http://127.0.0.1:9002
    region: us-east-1
    bucket: b
    auth:
      access_key: key
`
	if _, err := ParseSync([]byte(data)); err == nil || !strings.Contains(err.Error(), "secret_key") {
		t.Fatalf("error = %v, want missing secret_key", err)
	}
}

func TestSyncOriginHeaderTimeout(t *testing.T) {
	cfg, err := ParseSync([]byte(fmt.Sprintf(syncWithAuth, "key", "secret")))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Origin.HeaderTimeout, DefaultOriginHeaderTimeout; got != want {
		t.Errorf("default header timeout = %v, want %v", got, want)
	}

	custom := strings.Replace(fmt.Sprintf(syncWithAuth, "key", "secret"),
		`allowed_repository_prefixes: ["drycc/"]`,
		"allowed_repository_prefixes: [\"drycc/\"]\n  header_timeout: 30s", 1)
	cfg, err = ParseSync([]byte(custom))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.Origin.HeaderTimeout, 30*time.Second; got != want {
		t.Errorf("configured header timeout = %v, want %v", got, want)
	}
}
