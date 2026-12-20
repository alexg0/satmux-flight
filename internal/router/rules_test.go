package router

import (
	"strings"
	"testing"
)

func testOptions() Options {
	return Options{LAN: "br-lan", RedirectPort: 7892, DNSPort: 5353, RelayIP: "66.241.124.9", Socks: "127.0.0.1:1080",
		Upstream: "192.168.1.1", Direct: []string{"wifi.example-air.com"}}
}

func join(cs []Cmd) []string {
	var out []string
	for _, c := range cs {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

// Intent: LAN TCP is redirected except private ranges and the relay's own address, and UDP 443 is rejected
// (SAF-5 router-mode: "iptables nat REDIRECT of LAN TCP except private ranges and the relay IP", "rejects LAN UDP 443").
func TestIptablesAdd(t *testing.T) {
	want := []string{
		"-t nat -N SATMUX_FLIGHT",
		"-t nat -A SATMUX_FLIGHT -d 66.241.124.9/32 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -d 0.0.0.0/8 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -d 10.0.0.0/8 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -d 100.64.0.0/10 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -d 127.0.0.0/8 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -d 169.254.0.0/16 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -d 172.16.0.0/12 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -d 192.168.0.0/16 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -d 224.0.0.0/4 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -d 240.0.0.0/4 -j RETURN",
		"-t nat -A SATMUX_FLIGHT -p tcp -j REDIRECT --to-ports 7892",
		"-t filter -N SATMUX_FLIGHT",
		"-t filter -A SATMUX_FLIGHT -p udp --dport 443 -j REJECT --reject-with icmp-port-unreachable",
		"-t filter -I FORWARD 1 -i br-lan -j SATMUX_FLIGHT",
		"-t nat -I PREROUTING 1 -i br-lan -p tcp -j SATMUX_FLIGHT",
	}
	got := join(testOptions().IptablesAdd())
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("rules differ.\ngot:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// Intent: the fake-IP range must still be redirected, so no exempt range may cover it.
func TestFakeIPRangeIsNotExempt(t *testing.T) {
	for _, r := range testOptions().exempt() {
		if strings.HasPrefix(r, "198.18.") || r == "192.0.0.0/8" {
			t.Errorf("%s would exempt the fake-IP range", r)
		}
	}
}

// Intent: off removes exactly what up added, the jumps first so nothing reaches a chain being emptied.
func TestIptablesRemoveReversesAdd(t *testing.T) {
	var got []string
	for _, r := range testOptions().IptablesRemove() {
		got = append(got, strings.Join(r.Do, " "))
	}
	want := []string{
		"-t nat -D PREROUTING -i br-lan -p tcp -j SATMUX_FLIGHT",
		"-t filter -D FORWARD -i br-lan -j SATMUX_FLIGHT",
		"-t nat -F SATMUX_FLIGHT",
		"-t nat -X SATMUX_FLIGHT",
		"-t filter -F SATMUX_FLIGHT",
		"-t filter -X SATMUX_FLIGHT",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("removal differs.\ngot:\n%s", strings.Join(got, "\n"))
	}
	if c := join([]Cmd{testOptions().IptablesRemove()[0].Check})[0]; c != "-t nat -C PREROUTING -i br-lan -p tcp -j SATMUX_FLIGHT" {
		t.Errorf("check for the nat jump is %q", c)
	}
}

// Intent: the same rules for nftables on OpenWrt 23.05 and later, in a table of their own.
func TestNftScript(t *testing.T) {
	s := testOptions().NftScript()
	for _, want := range []string{
		"table inet satmux_flight {",
		`iifname "br-lan" ip daddr 66.241.124.9/32 return`,
		`iifname "br-lan" ip daddr { 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16, 172.16.0.0/12, 192.168.0.0/16, 224.0.0.0/4, 240.0.0.0/4 } return`,
		`iifname "br-lan" ip protocol tcp redirect to :7892`,
		`iifname "br-lan" udp dport 443 reject`,
	} {
		if !strings.Contains(s, want) {
			t.Errorf("nft script lacks %q:\n%s", want, s)
		}
	}
	if got := strings.Join(NftRemove(), " "); got != "delete table inet satmux_flight" {
		t.Errorf("removal is %q", got)
	}
}

// Failure: options that are not plain values are refused instead of reaching the nft script or the config.
func TestValidateRefuses(t *testing.T) {
	for name, mut := range map[string]func(*Options){
		"quote in interface": func(o *Options) { o.LAN = `br-lan" ; flush ruleset ; "` },
		"relay not an IP":    func(o *Options) { o.RelayIP = "relay.example.com" },
		"relay IPv6":         func(o *Options) { o.RelayIP = "2001:db8::1" },
		"newline in domain":  func(o *Options) { o.Direct = []string{"a.com\n}"} },
		"upper-case domain":  func(o *Options) { o.Direct = []string{"A.com"} },
		"same ports":         func(o *Options) { o.DNSPort = o.RedirectPort },
		"loopback upstream":  func(o *Options) { o.Upstream = "127.0.0.1" },
		"bad socks":          func(o *Options) { o.Socks = "1080" },
	} {
		o := testOptions()
		mut(&o)
		if err := o.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := testOptions().Validate(); err != nil {
		t.Errorf("good options refused: %v", err)
	}
}

func TestDnsmasqFile(t *testing.T) {
	got := testOptions().DnsmasqFile()
	if !strings.Contains(got, "\nno-resolv\n") || !strings.Contains(got, "\nserver=127.0.0.1#5353\n") {
		t.Errorf("dnsmasq file:\n%s", got)
	}
}

// Failure: a relay inside a private range (a laptop on the LAN as a test relay) must not share a set with that
// range, where nft rejects the overlap.
func TestNftScriptPrivateRelayIsASeparateRule(t *testing.T) {
	o := testOptions()
	o.RelayIP = "192.168.8.50"
	s := o.NftScript()
	if !strings.Contains(s, `ip daddr 192.168.8.50/32 return`) || strings.Contains(s, "192.168.8.50/32,") || strings.Contains(s, ", 192.168.8.50/32") {
		t.Errorf("the relay is in the set:\n%s", s)
	}
}
