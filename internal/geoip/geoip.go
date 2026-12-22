// Package geoip wraps the MaxMind GeoLite2 databases used by the geoip and asn
// rule matchers. A database that is not configured or not present on disk is
// not an error: the matching conditions simply never match.
package geoip

import (
	"errors"
	"fmt"
	"io/fs"
	"net/netip"

	"github.com/oschwald/maxminddb-golang/v2"
)

// DB holds the optional country and ASN databases.
type DB struct {
	country *maxminddb.Reader
	asn     *maxminddb.Reader
}

type countryRecord struct {
	Country struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"country"`
	RegisteredCountry struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"registered_country"`
	Subdivisions []struct {
		ISOCode string `maxminddb:"iso_code"`
	} `maxminddb:"subdivisions"`
}

type asnRecord struct {
	AutonomousSystemNumber uint32 `maxminddb:"autonomous_system_number"`
}

// Open maps the configured databases. An empty or missing path is skipped.
func Open(countryPath, asnPath string) (*DB, error) {
	db := &DB{}
	var err error
	if db.country, err = open(countryPath); err != nil {
		return nil, err
	}
	if db.asn, err = open(asnPath); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

func open(path string) (*maxminddb.Reader, error) {
	if path == "" {
		return nil, nil
	}
	r, err := maxminddb.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	return r, nil
}

// Country returns the ISO country code and, when the database carries one, the
// first subdivision code. The country database is consulted at most once.
func (d *DB) Country(ip netip.Addr) (country, region string, ok bool) {
	if d == nil || d.country == nil || !ip.IsValid() {
		return "", "", false
	}
	var rec countryRecord
	if err := d.country.Lookup(ip).Decode(&rec); err != nil {
		return "", "", false
	}
	country = rec.Country.ISOCode
	if country == "" {
		country = rec.RegisteredCountry.ISOCode
	}
	if len(rec.Subdivisions) > 0 {
		region = rec.Subdivisions[0].ISOCode
	}
	return country, region, country != ""
}

// ASN returns the autonomous system number, or false when the address is not in
// the database or no ASN database is configured.
func (d *DB) ASN(ip netip.Addr) (uint32, bool) {
	if d == nil || d.asn == nil || !ip.IsValid() {
		return 0, false
	}
	var rec asnRecord
	if err := d.asn.Lookup(ip).Decode(&rec); err != nil {
		return 0, false
	}
	return rec.AutonomousSystemNumber, rec.AutonomousSystemNumber != 0
}

// Close releases the mapped databases.
func (d *DB) Close() error {
	if d == nil {
		return nil
	}
	var errs []error
	if d.country != nil {
		errs = append(errs, d.country.Close())
	}
	if d.asn != nil {
		errs = append(errs, d.asn.Close())
	}
	return errors.Join(errs...)
}
