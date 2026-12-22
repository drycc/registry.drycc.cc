package origin

import (
	"fmt"
	"strings"
	"testing"
)

const (
	cfgDigest   = "sha256:" + "1111111111111111111111111111111111111111111111111111111111111111"
	layerDigest = "sha256:" + "2222222222222222222222222222222222222222222222222222222222222222"
)

func TestParseImageManifest(t *testing.T) {
	body := fmt.Sprintf(`{
	  "schemaVersion": 2,
	  "mediaType": %q,
	  "config": {"mediaType": "application/vnd.oci.image.config.v1+json", "digest": %q, "size": 10},
	  "layers": [{"mediaType": "application/vnd.oci.image.layer.v1.tar+gzip", "digest": %q, "size": 20}]
	}`, MediaTypeOCIManifest, cfgDigest, layerDigest)
	m, err := ParseManifest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if m.IsIndex() {
		t.Error("image manifest reported as an index")
	}
	blobs := m.Blobs()
	if len(blobs) != 2 || blobs[0].Digest != cfgDigest || blobs[1].Digest != layerDigest {
		t.Fatalf("blobs = %+v", blobs)
	}
	if blobs[1].Size != 20 {
		t.Errorf("layer size = %d", blobs[1].Size)
	}
}

func TestParseIndex(t *testing.T) {
	body := fmt.Sprintf(`{
	  "schemaVersion": 2,
	  "mediaType": %q,
	  "manifests": [
	    {"mediaType": %q, "digest": %q, "size": 5},
	    {"mediaType": %q, "digest": %q, "size": 6}
	  ]
	}`, MediaTypeOCIIndex, MediaTypeOCIManifest, cfgDigest, MediaTypeOCIManifest, layerDigest)
	m, err := ParseManifest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if !m.IsIndex() {
		t.Fatal("index not recognised")
	}
	if len(m.Children()) != 2 {
		t.Errorf("children = %+v", m.Children())
	}
	if len(m.Blobs()) != 0 {
		t.Errorf("index reported blobs: %+v", m.Blobs())
	}
}

func TestParseManifestRejectsInvalidDigest(t *testing.T) {
	for _, bad := range []string{
		"sha256:xyz",
		"sha512:" + strings.Repeat("a", 64),
		"sha256:" + strings.Repeat("A", 64),
	} {
		body := fmt.Sprintf(`{"schemaVersion":2,"mediaType":%q,"config":{"digest":%q,"size":1}}`,
			MediaTypeOCIManifest, bad)
		if _, err := ParseManifest([]byte(body)); err == nil {
			t.Errorf("digest %q accepted", bad)
		}
	}
}

func TestParseManifestRejectsVersion1(t *testing.T) {
	if _, err := ParseManifest([]byte(`{"schemaVersion":1}`)); err == nil {
		t.Fatal("schema version 1 accepted")
	}
}
