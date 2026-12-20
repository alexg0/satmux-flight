// Package doctor holds what a doctor run reports: one line per check, with the fix for anything wrong.
package doctor

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"strings"
)

// Level of one result.
type Level string

const (
	OK   Level = "ok"
	Warn Level = "warn"
	Fail Level = "fail"
	Skip Level = "skip"
)

// Result is one check.
type Result struct {
	Level  Level  `json:"level"`
	Name   string `json:"name"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
	// FixCmd is a command line `doctor --fix` may run after asking. Empty means the fix is manual.
	FixCmd []string `json:"fix_command,omitempty"`
	// Raw marks a Detail copied from a backend, plugin or flyctl, which can hold names, addresses or key material
	// no pattern recognizes. A shareable report replaces it with a fixed sentence.
	Raw bool `json:"-"`
}

// Report is a whole run.
type Report struct {
	Version string   `json:"version"`
	Results []Result `json:"results"`
}

// Counts returns how many results are failures and warnings.
func (r Report) Counts() (fails, warns int) {
	for _, x := range r.Results {
		switch x.Level {
		case Fail:
			fails++
		case Warn:
			warns++
		}
	}
	return
}

// Text writes the report as lines: level, name, detail, and the fix on the next line.
func (r Report) Text(w io.Writer) {
	for _, x := range r.Results {
		fmt.Fprintf(w, "%-5s %s", x.Level, x.Name)
		if x.Detail != "" {
			fmt.Fprintf(w, ": %s", x.Detail)
		}
		fmt.Fprintln(w)
		if x.Fix != "" {
			fmt.Fprintf(w, "      -> %s\n", x.Fix)
		}
	}
	f, wn := r.Counts()
	fmt.Fprintf(w, "%s, %s\n", plural(f, "problem"), plural(wn, "warning"))
}

func plural(n int, w string) string {
	if n == 1 {
		return "1 " + w
	}
	return fmt.Sprintf("%d %ss", n, w)
}

// JSON writes the report for agents.
func (r Report) JSON(w io.Writer) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(r)
}

var (
	ipv4    = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}\b`)
	ipv6    = regexp.MustCompile(`(?i)\b(?:[0-9a-f]{1,4}:){2,7}[0-9a-f]{1,4}\b|[0-9a-f:]*::[0-9a-f:]*`)
	urlQ    = regexp.MustCompile(`(https?://)(?:[^/\s@]*@)?([^\s?#]*)(?:[?#]\S*)?`)
	appName = regexp.MustCompile(`satmux-(temp|kept)-[a-z]{3}-[0-9a-f]{6}`)
	secret  = regexp.MustCompile(`(?i)(token|key|secret|SATMUX_FLIGHT_KEY)(=|:\s*)\S+`)
	longB64 = regexp.MustCompile(`[A-Za-z0-9+_-]{40,}={0,2}`)
	email   = regexp.MustCompile(`[\w.+-]+@[\w-]+\.[\w.-]+`)
	homeDir = regexp.MustCompile(`/(Users|home)/[^/\s]+`)
)

// Redact removes what should not go into a public issue: addresses, app names, keys, long tokens, emails
// and the user's home folder name. Loopback and private addresses stay: they say something and name no one.
func Redact(s string) string {
	s = homeDir.ReplaceAllString(s, "/$1/[user]")
	s = urlQ.ReplaceAllString(s, "${1}${2}")
	s = ipv4.ReplaceAllStringFunc(s, func(m string) string {
		if strings.HasPrefix(m, "127.") || strings.HasPrefix(m, "10.") || strings.HasPrefix(m, "192.168.") || m == "0.0.0.0" {
			return m
		}
		return "[ip]"
	})
	s = ipv6.ReplaceAllString(s, "[ip]")
	s = appName.ReplaceAllString(s, "satmux-${1}-[region]-[id]")
	s = secret.ReplaceAllString(s, "${1}${2}[redacted]")
	s = longB64.ReplaceAllString(s, "[redacted]")
	return email.ReplaceAllString(s, "[email]")
}

// Shareable is the copy --report prints, in either format: raw tool output is dropped, and every remaining
// word goes through Redact.
func (r Report) Shareable() Report {
	out := Report{Version: r.Version}
	for _, x := range r.Results {
		if x.Raw && x.Detail != "" {
			x.Detail = "(output of the backend or tool left out of a shared report)"
		}
		x.Name, x.Detail, x.Fix = Redact(x.Name), Redact(x.Detail), Redact(x.Fix)
		x.FixCmd = nil
		out.Results = append(out.Results, x)
	}
	return out
}
