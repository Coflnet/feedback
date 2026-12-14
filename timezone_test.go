package main

import (
	"testing"
	"time"
)

func TestZoneForCheckout(t *testing.T) {
	tests := []struct{ country, region, want string }{
		{"AT", "", "Europe/Vienna"},            // single-zone country
		{"at", "", "Europe/Vienna"},            // case-insensitive
		{"US", "NY", "America/New_York"},       // US state
		{"US", "US-CA", "America/Los_Angeles"}, // tolerates the ISO prefix
		{"US", "", "UTC"},                      // US without state
		{"US", "ZZ", "UTC"},                    // unknown state
		{"DE", "BY", "Europe/Berlin"},          // most populous zone, region ignored
		{"CA", "ON", "UTC"},                    // spread over several offsets
		{"", "", "UTC"},                        // Lemon Squeezy: no country
		{"XX", "", "UTC"},                      // unknown country
	}
	for _, test := range tests {
		if got := zoneForCheckout(test.country, test.region).name; got != test.want {
			t.Errorf("%s/%s: got %s, want %s", test.country, test.region, got, test.want)
		}
	}
}

func TestFormatZoned(t *testing.T) {
	at := time.Date(2027, 1, 9, 17, 30, 0, 0, time.UTC)
	newYork := zoneForCheckout("US", "NY")
	vienna := zoneForCheckout("AT", "")
	tests := []struct {
		zone     customerZone
		language string
		at       time.Time
		want     string
	}{
		{newYork, "en", at, "9 January 2027, 12:30 (America/New_York) (17:30 UTC)"},
		{vienna, "de", at, "09.01.2027, 18:30 Uhr (Europe/Vienna) (17:30 UTC)"},
		{utcZone, "en", at, "9 January 2027, 17:30 (UTC)"},
		{utcZone, "de", at, "09.01.2027, 17:30 Uhr (UTC)"},
		// The UTC date differs: it is repeated.
		{newYork, "en", time.Date(2027, 1, 10, 2, 0, 0, 0, time.UTC), "9 January 2027, 21:00 (America/New_York) (10 January 2027, 02:00 UTC)"},
		// Summer time.
		{vienna, "de", time.Date(2027, 7, 1, 22, 30, 0, 0, time.UTC), "02.07.2027, 00:30 Uhr (Europe/Vienna) (01.07.2027, 22:30 UTC)"},
	}
	for _, test := range tests {
		if got := formatZoned(test.at, test.zone, test.language); got != test.want {
			t.Errorf("got %q, want %q", got, test.want)
		}
	}
}

// TestEveryMappedZoneLoads checks the generated and curated tables against
// the zone database embedded with time/tzdata.
func TestEveryMappedZoneLoads(t *testing.T) {
	for _, table := range []map[string]string{singleZoneCountries, mostPopulousZones, usStateZones} {
		for key, zone := range table {
			if _, err := time.LoadLocation(zone); err != nil {
				t.Errorf("%s: %s does not load: %v", key, zone, err)
			}
		}
	}
	if len(singleZoneCountries) < 200 || singleZoneCountries["AT"] != "Europe/Vienna" {
		t.Fatalf("generated table looks wrong: %d entries", len(singleZoneCountries))
	}
	for country := range mostPopulousZones {
		if _, single := singleZoneCountries[country]; single {
			t.Errorf("%s is a single-zone country and needs no curated zone", country)
		}
	}
}
