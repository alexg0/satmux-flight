// Package netinfo finds where this machine's traffic leaves the internet, to pick the nearest relay region.
// The lookup asks one public service which address, network and city it sees; doctor says so, and the
// README lists it under privacy.
package netinfo

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

// DefaultURL answers with the caller's address, network and rough location.
const DefaultURL = "https://ipinfo.io/json"

// Info is the internet exit.
type Info struct {
	IP, City, Country, Org string
	Lat, Lon               float64
	HasLoc                 bool
}

// Lookup asks the service. SATMUX_FLIGHT_IPINFO_URL overrides it (tests, self-hosted).
func Lookup(ctx context.Context) (Info, error) {
	url := DefaultURL
	if u := os.Getenv("SATMUX_FLIGHT_IPINFO_URL"); u != "" {
		url = u
	}
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return Info{}, fmt.Errorf("lookup URL %q: %w", url, err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return Info{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return Info{}, fmt.Errorf("lookup answered %s", resp.Status)
	}
	var raw struct{ IP, City, Country, Org, Loc string }
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return Info{}, err
	}
	in := Info{IP: raw.IP, City: raw.City, Country: raw.Country, Org: raw.Org}
	if a, b, ok := strings.Cut(raw.Loc, ","); ok {
		la, e1 := strconv.ParseFloat(a, 64)
		lo, e2 := strconv.ParseFloat(b, 64)
		if e1 == nil && e2 == nil {
			in.Lat, in.Lon, in.HasLoc = la, lo, true
		}
	}
	return in, nil
}

// Region is a Fly region with its position.
type Region struct {
	Code     string
	Lat, Lon float64
}

// Provisionable are the regions Fly accepts new machines in, as of v0.1 (lax is deprecated).
var Provisionable = []Region{
	{"iad", 38.95, -77.45}, {"sjc", 37.36, -121.93}, {"lhr", 51.47, -0.45},
	{"fra", 50.03, 8.56}, {"sin", 1.36, 103.99}, {"nrt", 35.77, 140.39},
}

// Nearest returns the region closest to lat/lon by great-circle distance.
func Nearest(regions []Region, lat, lon float64) Region {
	best, bd := regions[0], math.MaxFloat64
	for _, r := range regions {
		if d := distKm(lat, lon, r.Lat, r.Lon); d < bd {
			best, bd = r, d
		}
	}
	return best
}

func distKm(la1, lo1, la2, lo2 float64) float64 {
	const rad = math.Pi / 180
	dla, dlo := (la2-la1)*rad, (lo2-lo1)*rad
	a := math.Sin(dla/2)*math.Sin(dla/2) + math.Cos(la1*rad)*math.Cos(la2*rad)*math.Sin(dlo/2)*math.Sin(dlo/2)
	return 6371 * 2 * math.Asin(math.Sqrt(a))
}
