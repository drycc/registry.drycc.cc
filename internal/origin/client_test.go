package origin

import (
	"net/url"
	"testing"

	"github.com/drycc/distribution/internal/config"
)

func testClient(registry, tokenURL string) *Client {
	cfg := config.Origin{Registry: registry, TokenURL: tokenURL}
	return New(func() config.Origin { return cfg }, nil)
}

func TestTokenURLRewritesServiceOnly(t *testing.T) {
	c := testClient("https://ghcr.io", "https://ghcr.io/token")
	got, err := c.TokenURL(url.Values{
		"service": {"registry.drycc.cc"},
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
	} {
		if got := IsRepositoryAllowed("drycc/", tc.repo); got != tc.want {
			t.Errorf("IsRepositoryAllowed(%q) = %v, want %v", tc.repo, got, tc.want)
		}
	}
}
