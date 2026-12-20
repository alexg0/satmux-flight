package doctor

import (
	"strings"
	"testing"
)

// Intent (spec): --report prints a copy with IPs and keys removed for issues.
func TestRedact(t *testing.T) {
	in := strings.Join([]string{
		"ok    node satmux-temp-lhr-3f9a1c at 203.0.113.7 port 8443",
		"ok    internet exit 198.51.100.20 via 2001:db8:1:2::9 AS206433 SITA",
		"ok    Fly login: signed in as me@example.com",
		"ok    key file /Users/alice/.config/satmux-flight/psk mode 0600",
		"warn  SATMUX_FLIGHT_KEY=eyJjZXJ0IjoiLS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tXG5NSUlCIn0=",
		"warn  proxy 127.0.0.1:8118 and 192.168.1.5 are local",
		"fail  test fetch: Get \"https://u:pw@example.org/path?sig=SECRETQUERY\": timeout from 2001:db8::7",
	}, "\n")
	out := Redact(in)
	for _, leak := range []string{"203.0.113.7", "198.51.100.20", "2001:db8", "3f9a1c", "me@example.com", "alice", "eyJjZXJ0", "SECRETQUERY", "u:pw", "2001:db8::7"} {
		if strings.Contains(out, leak) {
			t.Errorf("%q survived redaction:\n%s", leak, out)
		}
	}
	for _, keep := range []string{"AS206433 SITA", "port 8443", "127.0.0.1:8118", "mode 0600", "satmux-temp-[region]-[id]"} {
		if !strings.Contains(out, keep) {
			t.Errorf("%q should be kept:\n%s", keep, out)
		}
	}
}

// Intent (review): a shared report names no kept app either, and says which kind it was.
func TestRedactNamesKeptApps(t *testing.T) {
	out := Redact("warn  kept node elsewhere: satmux-kept-sjc-0a1b2c is in this account")
	if strings.Contains(out, "sjc") || strings.Contains(out, "0a1b2c") || !strings.Contains(out, "satmux-kept-[region]-[id]") {
		t.Errorf("kept name survived: %s", out)
	}
}

func TestCountsAndText(t *testing.T) {
	r := Report{Results: []Result{{Level: OK, Name: "a"}, {Level: Warn, Name: "b", Fix: "do x"}, {Level: Fail, Name: "c", Detail: "bad"}}}
	var sb strings.Builder
	r.Text(&sb)
	if f, w := r.Counts(); f != 1 || w != 1 {
		t.Errorf("%d %d", f, w)
	}
	if !strings.Contains(sb.String(), "-> do x") || !strings.HasSuffix(sb.String(), "1 problem, 1 warning\n") {
		t.Errorf("%q", sb.String())
	}
}

// Intent (spec): a shared report drops raw backend output, whatever it holds, and redacts the rest.
func TestShareableDropsRawOutput(t *testing.T) {
	r := Report{Version: "v", Results: []Result{
		{Level: Fail, Name: "plugin backend", Detail: "node at 198.51.100.9 token=abc and a secret nobody pattern-matches", Raw: true},
		{Level: OK, Name: "key file", Detail: "/Users/alice/.config/satmux-flight/psk mode 0600"},
	}}
	out := r.Shareable()
	if strings.Contains(out.Results[0].Detail, "198.51.100.9") || strings.Contains(out.Results[0].Detail, "nobody") {
		t.Errorf("raw output survived: %q", out.Results[0].Detail)
	}
	if strings.Contains(out.Results[1].Detail, "alice") || !strings.Contains(out.Results[1].Detail, "mode 0600") {
		t.Errorf("ordinary detail not redacted properly: %q", out.Results[1].Detail)
	}
}
