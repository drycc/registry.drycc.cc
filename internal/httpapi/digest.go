package httpapi

import (
	"regexp"
	"strings"
)

var digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// parseDigest validates a blob digest and returns its hex part. The digest is
// used to build an object key, so it is validated before it reaches a URL.
func parseDigest(digest string) (hexPart string, ok bool) {
	if !digestPattern.MatchString(digest) {
		return "", false
	}
	return strings.TrimPrefix(digest, "sha256:"), true
}

// isDigest reports whether a manifest reference is a digest reference.
func isDigest(ref string) bool {
	return strings.Contains(ref, ":") && digestPattern.MatchString(ref)
}
