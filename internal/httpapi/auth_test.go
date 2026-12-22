package httpapi

import "testing"

func TestScopeAllowedMultiplePrefixes(t *testing.T) {
	prefixes := []string{"drycc/", "drycc-addons/"}
	for _, tc := range []struct {
		scope string
		want  bool
	}{
		{"repository:drycc/controller:pull", true},
		{"repository:drycc-addons/addons:pull", true},
		{"repository:drycc-addons/charts/workflow:pull,push", true},
		{"repository:other/controller:pull", false},
		{"repository:drycc-addons:pull", false},
		{"repository:drycc-addons/addons:delete", false},
		{"registry:catalog:*", false},
	} {
		if got := scopeAllowed(tc.scope, prefixes); got != tc.want {
			t.Errorf("scopeAllowed(%q) = %v, want %v", tc.scope, got, tc.want)
		}
	}
}
