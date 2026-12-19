package duration

import (
	"testing"
	"time"
)

// Intent: the spec's duration forms (90m, 3h, 2h30m, 45s, bare minutes), as the old shell scripts read them.
func TestParse(t *testing.T) {
	ok := []struct {
		in        string
		allowZero bool
		want      time.Duration
	}{
		{"90m", false, 90 * time.Minute},
		{"3h", false, 3 * time.Hour},
		{"2h30m", false, 150 * time.Minute},
		{"45s", false, 45 * time.Second},
		{"1h2m3s", false, time.Hour + 2*time.Minute + 3*time.Second},
		{"30", false, 30 * time.Minute},
		{" 5h ", false, 5 * time.Hour},
		{"0", true, 0},
		{"0m", true, 0}, {"720h", false, 720 * time.Hour},
	}
	for _, c := range ok {
		got, err := Parse(c.in, c.allowZero)
		if err != nil || got != c.want {
			t.Errorf("Parse(%q) = %v, %v; want %v", c.in, got, err, c.want)
		}
	}
	bad := []struct {
		in        string
		allowZero bool
	}{
		{"", false}, {"0", false}, {"0h", false}, {"-5m", true}, {"1h-5m", true}, {"5x", true},
		{"m", true}, {"1.5h", true}, {"30m2h", true}, {"99999999999", true},
		{"4000000000h", true}, {"4000000000", true}, {"721h", true}, {"719h120m", true}, // past 30 days, or large enough to overflow
	}
	for _, c := range bad {
		if got, err := Parse(c.in, c.allowZero); err == nil {
			t.Errorf("Parse(%q, %v) = %v, want an error", c.in, c.allowZero, got)
		}
	}
}
