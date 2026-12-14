#!/usr/bin/env bash
# Regenerates timezones_gen.go (ISO 3166 country -> IANA zone for every
# country with exactly one zone) from the zone.tab of a pinned tzdata release.
#
# To update: set TZDATA_VERSION and TZDATA_SHA512 to a newer release from
# https://data.iana.org/time-zones/releases/ and run this script. Curated
# zones (US states, multi-zone countries) live in timezone.go; the
# TestEveryMappedZoneLoads test checks that Go's embedded tzdata knows them.
set -euo pipefail

TZDATA_VERSION=2026f
TZDATA_SHA512=26189803c8b3e903dcc467404e2feefb7d190cb1870249a23577ce31e9dcbf187e4704e0b45c8d1366d1c501bb5b53a2e80f8e2828b2163be15e532f6acab52d

cd "$(dirname "$0")/../.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

archive="$work/tzdata${TZDATA_VERSION}.tar.gz"
curl -fsSL -o "$archive" "https://data.iana.org/time-zones/releases/tzdata${TZDATA_VERSION}.tar.gz"
echo "${TZDATA_SHA512}  ${archive}" | sha512sum -c --quiet -
tar -xzf "$archive" -C "$work" zone.tab

go run ./tools/tzgen -version "$TZDATA_VERSION" "$work/zone.tab" > timezones_gen.go
gofmt -l timezones_gen.go | (! grep .)
