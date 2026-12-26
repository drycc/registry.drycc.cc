package origin

import (
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/drycc/signpost/internal/config"
)

func testClient(registry, tokenURL string) *Client {
	cfg := config.Origin{Registry: registry, TokenURL: tokenURL}
	return New(func() config.Origin { return cfg }, nil)
}

func TestTokenURLRewritesServiceOnly(t *testing.T) {
	c := testClient("https://ghcr.io", "https://ghcr.io/token")
	got, err := c.TokenURL(url.Values{
		"service": {"registry.drycc.dev"},
		"scope":   {"repository:drycc/controller:pull"},
		"account": {"someone"},
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "ghcr.io" || u.Path != "/token" {
		t.Fatalf("token URL = %s, want the configured endpoint", got)
	}
	q := u.Query()
	if q.Get("service") != "ghcr.io" {
		t.Errorf("service = %q, want ghcr.io", q.Get("service"))
	}
	if q.Get("scope") != "repository:drycc/controller:pull" {
		t.Errorf("scope = %q", q.Get("scope"))
	}
	if q.Get("account") != "someone" {
		t.Errorf("account = %q", q.Get("account"))
	}
}

func TestTokenURLIgnoresRequestHostInput(t *testing.T) {
	c := testClient("https://ghcr.io", "https://ghcr.io/token")
	got, err := c.TokenURL(url.Values{
		"realm": {"https://evil.example/token"},
	})
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(got)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "ghcr.io" {
		t.Fatalf("token URL host = %q, want the configured host", u.Host)
	}
}

func TestIsTagAllowed(t *testing.T) {
	for _, tc := range []struct {
		ref  string
		want bool
	}{
		{"v1.2.3", true},
		{"latest", true},
		{"sha256-abc", true},
		{"_internal", true},
		{"../etc", false},
		{"a/b", false},
		{"", false},
		{strings.Repeat("a", 129), false},
	} {
		if got := IsTagAllowed(tc.ref); got != tc.want {
			t.Errorf("IsTagAllowed(%q) = %v, want %v", tc.ref, got, tc.want)
		}
	}
}

func TestIsRepositoryAllowed(t *testing.T) {
	for _, tc := range []struct {
		repo string
		want bool
	}{
		{"drycc/controller", true},
		{"drycc/charts/workflow", true},
		{"drycc/", false},
		{"other/controller", false},
		{"drycc", false},
		{"drycc/../other", false},
		{"drycc//other", false},
		{"drycc/other/", false},
		{"drycc/.", false},
		{"drycc/a/../b", false},
		{"drycc/a b", false},
		{"drycc/%2e%2e/other", false},
		{"drycc/%252e%252e/other", false},
		{"drycc/App", false},
		{"drycc/a_b/c-d.e", true},
		{"drycc/a__b", true},
		{"drycc-addons/addons", false},
	} {
		if got := IsRepositoryAllowed([]string{"drycc/"}, tc.repo); got != tc.want {
			t.Errorf("IsRepositoryAllowed(%q) = %v, want %v", tc.repo, got, tc.want)
		}
	}
}

func TestIsRepositoryAllowedMultiplePrefixes(t *testing.T) {
	prefixes := []string{"drycc/", "drycc-addons/"}
	for _, tc := range []struct {
		repo string
		want bool
	}{
		{"drycc/controller", true},
		{"drycc-addons/addons", true},
		{"drycc-addons/charts/workflow", true},
		{"other/controller", false},
		{"drycc-addons", false},
		{"drycc-addons/", false},
		{"drycc-addons/../other", false},
		{"", false},
	} {
		if got := IsRepositoryAllowed(prefixes, tc.repo); got != tc.want {
			t.Errorf("IsRepositoryAllowed(%q) = %v, want %v", tc.repo, got, tc.want)
		}
	}
}

func TestTransportHeaderTimeout(t *testing.T) {
	if got, want := Transport(45*time.Second).ResponseHeaderTimeout, 45*time.Second; got != want {
		t.Errorf("ResponseHeaderTimeout = %v, want %v", got, want)
	}
	if got, want := DefaultTransport().ResponseHeaderTimeout, config.DefaultOriginHeaderTimeout; got != want {
		t.Errorf("default ResponseHeaderTimeout = %v, want %v", got, want)
	}
}
