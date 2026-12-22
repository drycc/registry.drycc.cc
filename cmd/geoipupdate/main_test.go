package main

import (
	"testing"
	"time"
)

func TestParseIntervalEmptyUsesDefault(t *testing.T) {
	got, err := parseInterval("")
	if err != nil {
		t.Fatal(err)
	}
	if got != 0 {
		t.Fatalf("interval = %v, want zero so NewUpdater default applies", got)
	}
}

func TestParseIntervalValid(t *testing.T) {
	got, err := parseInterval("12h")
	if err != nil {
		t.Fatal(err)
	}
	if got != 12*time.Hour {
		t.Fatalf("interval = %v, want 12h", got)
	}
}

func TestParseIntervalRejectsInvalid(t *testing.T) {
	for _, value := range []string{"soon", "0s", "-1h"} {
		if _, err := parseInterval(value); err == nil {
			t.Errorf("parseInterval(%q) succeeded", value)
		}
	}
}

func TestDestinationFromEnv(t *testing.T) {
	t.Setenv("GEOIP_COUNTRY_DB", "")
	if got := destinationFromEnv(); got != defaultCountryDB {
		t.Fatalf("default destination = %q, want %q", got, defaultCountryDB)
	}
	t.Setenv("GEOIP_COUNTRY_DB", "/tmp/custom.mmdb")
	if got := destinationFromEnv(); got != "/tmp/custom.mmdb" {
		t.Fatalf("destination = %q, want override", got)
	}
}
