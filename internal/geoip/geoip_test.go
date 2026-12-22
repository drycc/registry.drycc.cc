package geoip

import (
	"net/netip"
	"os"
	"path/filepath"
	"testing"
)

// The hermetic suite never has a real database. These tests cover the
// degraded paths the router must survive: absent, unconfigured, and corrupt.
func TestOpenMissingDatabase(t *testing.T) {
	dir := t.TempDir()
	db, err := Open(filepath.Join(dir, "absent.mmdb"), "")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() { _ = db.Close() }()
	if _, _, ok := db.Country(netip.MustParseAddr("203.0.113.1")); ok {
		t.Error("Country reported a result without a database")
	}
	if _, ok := db.ASN(netip.MustParseAddr("203.0.113.1")); ok {
		t.Error("ASN reported a result without a database")
	}
}

func TestNilDBIsUsable(t *testing.T) {
	var db *DB
	if _, _, ok := db.Country(netip.MustParseAddr("203.0.113.1")); ok {
		t.Error("nil DB reported a country")
	}
	if _, ok := db.ASN(netip.MustParseAddr("203.0.113.1")); ok {
		t.Error("nil DB reported an ASN")
	}
	if err := db.Close(); err != nil {
		t.Errorf("nil Close: %v", err)
	}
}

func TestOpenCorruptDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "corrupt.mmdb")
	if err := os.WriteFile(path, []byte("not a database"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path, ""); err == nil {
		t.Fatal("corrupt database accepted")
	}
}
