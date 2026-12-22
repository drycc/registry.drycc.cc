package origin

import (
	"encoding/json"
	"fmt"
)

// Media types of manifests and indexes.
const (
	MediaTypeOCIManifest    = "application/vnd.oci.image.manifest.v1+json"
	MediaTypeOCIIndex       = "application/vnd.oci.image.index.v1+json"
	MediaTypeDockerManifest = "application/vnd.docker.distribution.manifest.v2+json"
	MediaTypeDockerList     = "application/vnd.docker.distribution.manifest.list.v2+json"
)

// Descriptor is one content-addressed reference inside a manifest.
type Descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
}

// Manifest is the parsed form of an image manifest or an index.
type Manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType"`
	Config        *Descriptor  `json:"config"`
	Layers        []Descriptor `json:"layers"`
	Manifests     []Descriptor `json:"manifests"`
}

// ParseManifest parses raw manifest bytes and validates every digest it names.
func ParseManifest(body []byte) (*Manifest, error) {
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, fmt.Errorf("parse manifest: %w", err)
	}
	if m.SchemaVersion != 2 {
		return nil, fmt.Errorf("unsupported manifest schema version %d", m.SchemaVersion)
	}
	for _, d := range m.Blobs() {
		if err := validateDigest(d.Digest); err != nil {
			return nil, err
		}
	}
	for _, d := range m.Manifests {
		if err := validateDigest(d.Digest); err != nil {
			return nil, err
		}
	}
	return &m, nil
}

// IsIndex reports whether the manifest is an index of other manifests.
func (m *Manifest) IsIndex() bool {
	switch m.MediaType {
	case MediaTypeOCIIndex, MediaTypeDockerList:
		return true
	case MediaTypeOCIManifest, MediaTypeDockerManifest:
		return false
	}
	return len(m.Manifests) > 0
}

// Blobs returns the config and layer descriptors of an image manifest.
func (m *Manifest) Blobs() []Descriptor {
	var out []Descriptor
	if m.Config != nil {
		out = append(out, *m.Config)
	}
	out = append(out, m.Layers...)
	return out
}

// Children returns the child manifests of an index.
func (m *Manifest) Children() []Descriptor {
	return m.Manifests
}

func validateDigest(digest string) error {
	const prefix = "sha256:"
	if len(digest) != len(prefix)+64 || digest[:len(prefix)] != prefix {
		return fmt.Errorf("invalid digest %q in manifest", digest)
	}
	for _, c := range digest[len(prefix):] {
		isDigit := c >= '0' && c <= '9'
		isLowerHex := c >= 'a' && c <= 'f'
		if !isDigit && !isLowerHex {
			return fmt.Errorf("invalid digest %q in manifest", digest)
		}
	}
	return nil
}
