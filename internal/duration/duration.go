// Package duration parses the lengths of time the command accepts: 90m, 3h, 2h30m, 45s, or bare minutes.
package duration

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// maxLength bounds every duration, so hostile or mistyped input cannot overflow the arithmetic or arm a deadline
// years away. A flight, and the wait before a node is deleted, are both far shorter.
const maxLength = 30 * 24 * time.Hour

var compound = regexp.MustCompile(`^(?:(\d+)h)?(?:(\d+)m)?(?:(\d+)s)?$`)

// Parse reads s. A bare integer is minutes, as the shell scripts it replaces read it.
// A zero length is an error unless allowZero is set (a delete delay of 0 means "now").
func Parse(s string, allowZero bool) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, fmt.Errorf("empty duration: use e.g. 90m, 3h or 2h30m")
	}
	var d time.Duration
	if n, err := strconv.ParseUint(s, 10, 32); err == nil && n <= uint64(maxLength/time.Minute) {
		d = time.Duration(n) * time.Minute
	} else if err == nil {
		return 0, fmt.Errorf("duration %q is longer than 30 days", s)
	} else {
		m := compound.FindStringSubmatch(s)
		if m == nil {
			return 0, fmt.Errorf("bad duration %q: use e.g. 90m, 3h or 2h30m", s)
		}
		var total time.Duration
		for i, unit := range []time.Duration{time.Hour, time.Minute, time.Second} {
			if m[i+1] == "" {
				continue
			}
			n, err := strconv.ParseUint(m[i+1], 10, 32)
			if err != nil || n > uint64(maxLength/unit) {
				return 0, fmt.Errorf("bad duration %q: number too large", s)
			}
			total += time.Duration(n) * unit
		}
		d = total
	}
	if d > maxLength {
		return 0, fmt.Errorf("duration %q is longer than 30 days", s)
	}
	if d == 0 && !allowZero {
		return 0, fmt.Errorf("duration %q must be longer than zero", s)
	}
	return d, nil
}
