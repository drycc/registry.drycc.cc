package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testRouting = `
info_url: https://example.org/info
privacy_url: https://example.org/privacy
origin:
  registry: https://ghcr.io
  token_url: https://ghcr.io/token
  allowed_repository_prefixes: ["drycc/"]
mirrors:
  aliyun_cn:
    blob_base: https://ali.example/sha256/
    weight: 50
  tencent_cn:
    blob_base: https://tc.example/sha256/
    weight: 50
  aws_us:
    blob_base: https://aws.example/sha256/
    weight: 70
  tencent_sg:
    blob_base: https://sg.example/sha256/
    weight: 30
groups:
  domestic:
    strategy: sticky-round-robin
    members: [aliyun_cn, tencent_cn]
  overseas:
    strategy: sticky-round-robin
    members: [aws_us, tencent_sg]
rules:
  - match: {ip_cidr: ["10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16"]}
    target: origin
  - match: {geoip: CN}
    target: domestic
  - match: MATCH
    target: overseas
`

func runCmd(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := run(args, &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestValidateExampleRouting(t *testing.T) {
	code, out, errOut := runCmd(t, "validate", "../../configs/routing.example.yaml")
	if code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, errOut)
	}
	if !strings.Contains(out, "ok (routing") {
		t.Errorf("output = %q", out)
	}
}

func TestValidateExampleSync(t *testing.T) {
	code, out, errOut := runCmd(t, "validate", "../../configs/sync.example.yaml")
	if code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, errOut)
	}
	if !strings.Contains(out, "ok (sync") {
		t.Errorf("output = %q", out)
	}
}

func TestValidateRejectsMissingTrailingMatch(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routing.yaml")
	bad := strings.Replace(testRouting, "  - match: MATCH\n    target: overseas\n", "", 1)
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := runCmd(t, "validate", path)
	if code == 0 {
		t.Fatal("validate exited 0 for a document without MATCH")
	}
	if !strings.Contains(errOut, "rules[1]") {
		t.Errorf("stderr = %q, want it to name rules[1]", errOut)
	}
}

func TestExplainFallsThroughWithoutGeoIPDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routing.yaml")
	if err := os.WriteFile(path, []byte(testRouting), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCmd(t, "explain", "-config", path, "203.0.113.1", "drycc/controller")
	if code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, errOut)
	}
	for _, want := range []string{
		"client: 203.0.113.1",
		"country: unknown",
		"asn: unknown",
		"repository: drycc/controller",
		"rule: rules[2]",
		"group: overseas",
		"members: ",
		"selected: ",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("output missing %q:\n%s", want, out)
		}
	}
	// The selected member is the first of the ordered list.
	var members, selected string
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "members: "); ok {
			members = v
		}
		if v, ok := strings.CutPrefix(line, "selected: "); ok {
			selected = v
		}
	}
	if !strings.HasPrefix(members, selected+",") {
		t.Errorf("selected %q is not the first member in %q", selected, members)
	}
	if !strings.HasSuffix(members, ", origin") {
		t.Errorf("members %q do not end with origin", members)
	}
}

func TestExplainPrivateAddressUsesOrigin(t *testing.T) {
	path := filepath.Join(t.TempDir(), "routing.yaml")
	if err := os.WriteFile(path, []byte(testRouting), 0o600); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := runCmd(t, "explain", "-config", path, "10.0.0.5", "drycc/controller")
	if code != 0 {
		t.Fatalf("exit %d, stderr: %s", code, errOut)
	}
	if !strings.Contains(out, "group: origin") || !strings.Contains(out, "selected: origin") {
		t.Errorf("output = %s", out)
	}
}

func TestExplainRejectsBadAddress(t *testing.T) {
	code, _, errOut := runCmd(t, "explain", "not-an-ip", "drycc/controller")
	if code == 0 || !strings.Contains(errOut, "invalid client address") {
		t.Fatalf("exit %d, stderr = %q", code, errOut)
	}
}
