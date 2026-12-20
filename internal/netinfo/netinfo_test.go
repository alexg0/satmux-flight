package netinfo

import (
	"context"
	"testing"
)

// Intent (spec): region auto picks the provisionable region nearest the current internet exit.
func TestNearest(t *testing.T) {
	cases := []struct {
		name     string
		lat, lon float64
		want     string
	}{
		{"Paris", 48.85, 2.35, "lhr"}, {"Berlin", 52.52, 13.4, "fra"},
		{"Los Angeles", 34.05, -118.24, "sjc"},
		{"New York", 40.71, -74.0, "iad"},
		{"Singapore", 1.35, 103.82, "sin"},
		{"Sydney", -33.87, 151.2, "sin"},
		{"Tokyo", 35.68, 139.69, "nrt"},
		{"Frankfurt", 50.11, 8.68, "fra"},
	}
	for _, c := range cases {
		if got := Nearest(Provisionable, c.lat, c.lon).Code; got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// Intent: a malformed lookup URL is an error, not a crash.
func TestLookupBadURLIsAnError(t *testing.T) {
	t.Setenv("SATMUX_FLIGHT_IPINFO_URL", "http://bad host/\x7f")
	if _, err := Lookup(context.Background()); err == nil {
		t.Error("a malformed URL was accepted")
	}
}
