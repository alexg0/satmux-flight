package router

import (
	"context"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func parse(t *testing.T, o Options) map[string]any {
	t.Helper()
	b, err := o.SingboxConfig()
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("config is not JSON: %v", err)
	}
	return m
}

// Intent: "sing-box runs a redirect inbound with sniffing, fake-IP DNS for the LAN and a SOCKS outbound to the
// client; private ranges and airline sign-in names go direct".
func TestSingboxConfigShape(t *testing.T) {
	m := parse(t, testOptions())
	in := m["inbounds"].([]any)
	redirect := in[0].(map[string]any)
	if redirect["type"] != "redirect" || redirect["listen_port"].(float64) != 7892 {
		t.Errorf("redirect inbound: %v", redirect)
	}
	out := m["outbounds"].([]any)[0].(map[string]any)
	if out["type"] != "socks" || out["server"] != "127.0.0.1" || out["server_port"].(float64) != 1080 {
		t.Errorf("socks outbound: %v", out)
	}
	route := m["route"].(map[string]any)
	if route["final"] != "satmux" {
		t.Errorf("route final = %v", route["final"])
	}
	rules := route["rules"].([]any)
	if r := rules[1].(map[string]any); r["action"] != "sniff" {
		t.Errorf("second route rule must sniff, is %v", r)
	}
	if r := rules[2].(map[string]any); r["ip_is_private"] != true || r["outbound"] != "direct" {
		t.Errorf("private ranges must go direct: %v", r)
	}
	dr := rules[3].(map[string]any)
	if !strings.Contains(string(mustJSON(dr["domain_suffix"])), "wifi.example-air.com") || !strings.Contains(string(mustJSON(dr["domain_suffix"])), "gogoinflight.com") {
		t.Errorf("direct names lack the given and default ones: %v", dr)
	}
	dns := m["dns"].(map[string]any)
	if dns["final"] != "upstream" || dns["strategy"] != "ipv4_only" {
		t.Errorf("dns: %v", dns)
	}
	var fakeRule map[string]any
	for _, r := range dns["rules"].([]any) {
		if r.(map[string]any)["server"] == "fakeip" {
			fakeRule = r.(map[string]any)
		}
	}
	// A device that keeps a fake IP after `off` cannot reach the site until it expires.
	if fakeRule == nil || fakeRule["rewrite_ttl"] != float64(FakeIPTTL) {
		t.Errorf("the fake-IP rule does not shorten the answer's lifetime: %v", fakeRule)
	}
	// The fake-IP range is outside the ranges the firewall exempts, or its connections would never arrive.
	fake := netip.MustParsePrefix(FakeIPRange)
	for _, r := range PrivateRanges {
		if netip.MustParsePrefix(r).Overlaps(fake) {
			t.Errorf("%s overlaps the fake-IP range", r)
		}
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestSingboxConfigNeedsUpstream(t *testing.T) {
	o := testOptions()
	o.Upstream = ""
	if _, err := o.SingboxConfig(); err == nil {
		t.Error("a config with no upstream DNS was produced; direct names could not be resolved")
	}
}

// Intent: the generated config is accepted by the real sing-box 1.14.10, and its DNS answers fake IPs for
// ordinary names and the real upstream's answer for none of them. Needs SATMUX_TEST_SINGBOX, the path of a
// sing-box 1.14.10 binary for this machine; CI has none, so it skips there.
func TestSingboxAcceptsConfigAndAnswersFakeIPs(t *testing.T) {
	bin := os.Getenv("SATMUX_TEST_SINGBOX")
	if bin == "" {
		t.Skip("SATMUX_TEST_SINGBOX is not set")
	}
	o := testOptions()
	ln, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	dnsPort := ln.LocalAddr().(*net.UDPAddr).Port
	ln.Close()
	o.DNSPort, o.RedirectPort = dnsPort, dnsPort+1
	b, err := o.SingboxConfig()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "sing-box.json")
	if err := os.WriteFile(path, b, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(bin, "check", "-c", path).CombinedOutput(); err != nil {
		t.Fatalf("sing-box check: %v\n%s", err, out)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "run", "-c", path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { cancel(); _ = cmd.Wait() }()
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "udp", net.JoinHostPort("127.0.0.1", itoa(dnsPort)))
	}}
	var addrs []string
	var lerr error
	for i := 0; i < 40; i++ {
		qctx, qc := context.WithTimeout(ctx, 2*time.Second)
		addrs, lerr = r.LookupHost(qctx, "pypi.org")
		qc()
		if lerr == nil {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	if lerr != nil {
		t.Fatalf("lookup through sing-box's DNS: %v", lerr)
	}
	fake := netip.MustParsePrefix(FakeIPRange)
	for _, a := range addrs {
		if ip := netip.MustParseAddr(a); !fake.Contains(ip) {
			t.Errorf("pypi.org answered %s, outside %s", a, FakeIPRange)
		}
	}
}

func itoa(n int) string { return strconv.Itoa(n) }
