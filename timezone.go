package main

import (
	"strings"
	"time"
	_ "time/tzdata" // the static container image has no zone database
)

// mostPopulousZones covers countries with several zones in zone.tab where one
// zone is right for practically every customer: either all zones currently
// share the same offset and rules, or the chosen zone covers about 95 % or
// more of the population. Countries spread over several offsets (AU, BR, CA,
// CD, GL, ID, MN, MX, RU, ...) are left out and rendered in UTC.
var mostPopulousZones = map[string]string{
	"AR": "America/Argentina/Buenos_Aires", // all zones UTC-3 without DST
	"CL": "America/Santiago",               // Aysén, Magallanes and Easter Island are ~2 %
	"CN": "Asia/Shanghai",                  // the national standard time
	"CY": "Asia/Nicosia",                   // Famagusta follows the same rules
	"DE": "Europe/Berlin",                  // Büsingen follows the same rules
	"EC": "America/Guayaquil",              // Galápagos is ~0.2 %
	"ES": "Europe/Madrid",                  // Ceuta follows the same rules, the Canaries are ~4.5 %
	"KZ": "Asia/Almaty",                    // all zones UTC+5 since 2024
	"MY": "Asia/Kuala_Lumpur",              // Kuching is UTC+8 as well
	"NZ": "Pacific/Auckland",               // the Chatham Islands are ~0.01 %
	"PG": "Pacific/Port_Moresby",           // Bougainville is ~3 %
	"PT": "Europe/Lisbon",                  // Madeira follows the same rules, the Azores are ~2 %
	"UA": "Europe/Kyiv",                    // Simferopol (Crimea) is the exception
	"UZ": "Asia/Tashkent",                  // Samarkand is UTC+5 as well
}

// usStateZones maps US states (ISO 3166-2 codes without the "US-" prefix, as
// Payments stores checkoutRegion) to the zone of most of their population.
var usStateZones = map[string]string{
	"AL": "America/Chicago", "AK": "America/Anchorage", "AZ": "America/Phoenix",
	"AR": "America/Chicago", "CA": "America/Los_Angeles", "CO": "America/Denver",
	"CT": "America/New_York", "DE": "America/New_York", "DC": "America/New_York",
	"FL": "America/New_York", "GA": "America/New_York", "HI": "Pacific/Honolulu",
	"ID": "America/Boise", "IL": "America/Chicago", "IN": "America/Indiana/Indianapolis",
	"IA": "America/Chicago", "KS": "America/Chicago", "KY": "America/Kentucky/Louisville",
	"LA": "America/Chicago", "ME": "America/New_York", "MD": "America/New_York",
	"MA": "America/New_York", "MI": "America/Detroit", "MN": "America/Chicago",
	"MS": "America/Chicago", "MO": "America/Chicago", "MT": "America/Denver",
	"NE": "America/Chicago", "NV": "America/Los_Angeles", "NH": "America/New_York",
	"NJ": "America/New_York", "NM": "America/Denver", "NY": "America/New_York",
	"NC": "America/New_York", "ND": "America/Chicago", "OH": "America/New_York",
	"OK": "America/Chicago", "OR": "America/Los_Angeles", "PA": "America/New_York",
	"RI": "America/New_York", "SC": "America/New_York", "SD": "America/Chicago",
	"TN": "America/Chicago", "TX": "America/Chicago", "UT": "America/Denver",
	"VT": "America/New_York", "VA": "America/New_York", "WA": "America/Los_Angeles",
	"WV": "America/New_York", "WI": "America/Chicago", "WY": "America/Denver",
	"AS": "Pacific/Pago_Pago", "GU": "Pacific/Guam", "MP": "Pacific/Saipan",
	"PR": "America/Puerto_Rico", "VI": "America/St_Thomas",
}

// customerZone is the zone a contract's dates are shown in.
type customerZone struct {
	name     string
	location *time.Location
}

var utcZone = customerZone{name: "UTC", location: time.UTC}

// zoneForCheckout maps Payments' checkoutCountry (ISO 3166-1 alpha-2) and
// checkoutRegion to a zone, or UTC when the zone is unknown.
func zoneForCheckout(country, region string) customerZone {
	name := zoneName(strings.ToUpper(strings.TrimSpace(country)), strings.ToUpper(strings.TrimSpace(region)))
	if name == "" {
		return utcZone
	}
	location, err := time.LoadLocation(name)
	if err != nil {
		return utcZone
	}
	return customerZone{name: name, location: location}
}

func zoneName(country, region string) string {
	if country == "US" {
		return usStateZones[strings.TrimPrefix(region, "US-")]
	}
	if zone, ok := singleZoneCountries[country]; ok {
		return zone
	}
	return mostPopulousZones[country]
}

// formatZoned renders a time in the zone, naming it, and adds the UTC time
// unless the zone is UTC: "9 January 2027, 12:30 (America/New_York) (17:30 UTC)".
func formatZoned(t time.Time, zone customerZone, language string) string {
	local := t.In(zone.location)
	text := formatDateTime(local, language) + " (" + zone.name + ")"
	if zone.name == utcZone.name {
		return text
	}
	return text + " (" + formatUTCSuffix(local, t.UTC(), language) + ")"
}

func formatDateTime(t time.Time, language string) string {
	if language == "de" {
		return t.Format("02.01.2006, 15:04") + " Uhr"
	}
	return t.Format("2 January 2006, 15:04")
}

// formatUTCSuffix repeats the date only when the UTC date differs.
func formatUTCSuffix(local, utc time.Time, language string) string {
	if local.Format("2006-01-02") == utc.Format("2006-01-02") {
		return utc.Format("15:04") + " UTC"
	}
	if language == "de" {
		return utc.Format("02.01.2006, 15:04") + " UTC"
	}
	return utc.Format("2 January 2006, 15:04") + " UTC"
}
