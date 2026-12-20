package router

import (
	"encoding/json"
	"errors"
	"strings"
)

// SingboxVersion is the only sing-box this code is written and tested against.
const SingboxVersion = "1.14.10"

// FakeIPRange is the address range fake-IP DNS hands out. It must not overlap PrivateRanges.
const FakeIPRange = "198.18.0.0/15"

// FakeIPTTL is how many seconds a device may keep a fake IP. sing-box's own answer is 600, and after `off` a
// device holding one cannot reach the site until it expires, so the lifetime is kept short.
const FakeIPTTL = 5

// DefaultDirect are name suffixes that bypass the relay: the router's own LAN names, and the sign-in pages of
// common airline Wi-Fi providers, which only answer from the plane's own network. The list is a starting point;
// `router install --direct` adds to it.
var DefaultDirect = []string{
	"lan", "local", "localdomain", "home.arpa", "in-addr.arpa",
	"gogoinflight.com", "gogoair.com", "unitedwifi.com", "deltawifi.com", "wifionboard.com", "inflightinternet.com",
	"viasat.com", "exede.net", "panasonic.aero", "thales-wifi.com", "iasbycollins.com", "aainflight.com", "alaskawifi.com",
}

// SingboxConfig is sing-box's whole configuration for router mode.
//
// A redirect inbound receives the LAN's TCP; the first route rule sniffs it, so a connection to an IP address
// still carries the name from its TLS hello or HTTP Host. Names the LAN looks up get fake IPs, so the real
// address is resolved on the far side of the relay, not here. Private space and the direct names are the only
// traffic that does not enter the SOCKS outbound, which is satmux-flight's client on this router.
func (o Options) SingboxConfig() ([]byte, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	if o.Upstream == "" {
		return nil, errors.New("no upstream DNS server: names that go direct (airline sign-in pages) could not be resolved")
	}
	direct := dedupe(append(append([]string{}, DefaultDirect...), o.Direct...))
	host, port := splitHostPort(o.Socks)
	dnsServers := []any{
		map[string]any{"type": "fakeip", "tag": "fakeip", "inet4_range": FakeIPRange},
		map[string]any{"type": "udp", "tag": "upstream", "server": o.Upstream, "server_port": 53},
	}
	dnsRules := []any{
		map[string]any{"domain_suffix": direct, "action": "route", "server": "upstream"},
		// sing-box refuses a fake-IP server as the default, so the rule that gives out fake IPs comes after the
		// direct names and the default (the real upstream) answers only what is neither A nor AAAA.
		map[string]any{"query_type": []string{"A", "AAAA"}, "action": "route", "server": "fakeip", "rewrite_ttl": FakeIPTTL},
	}
	route := map[string]any{
		"rules": []any{
			map[string]any{"inbound": []string{"dns-in"}, "action": "hijack-dns"},
			map[string]any{"inbound": []string{"redirect-in"}, "action": "sniff"},
			map[string]any{"ip_is_private": true, "action": "route", "outbound": "direct"},
			map[string]any{"domain_suffix": direct, "action": "route", "outbound": "direct"},
		},
		"final": "satmux",
	}
	route["default_domain_resolver"] = "upstream"
	cfg := map[string]any{
		"log": map[string]any{"level": "warn", "timestamp": true},
		"dns": map[string]any{
			"servers": dnsServers,
			"rules":   dnsRules,
			"final":   "upstream",
			// A v6 answer would let a client bypass the IPv4-only redirect, so names resolve to IPv4 only.
			"strategy": "ipv4_only",
		},
		"inbounds": []any{
			map[string]any{"type": "redirect", "tag": "redirect-in", "listen": "0.0.0.0", "listen_port": o.RedirectPort},
			map[string]any{"type": "direct", "tag": "dns-in", "listen": "127.0.0.1", "listen_port": o.DNSPort},
		},
		"outbounds": []any{
			map[string]any{"type": "socks", "tag": "satmux", "server": host, "server_port": port, "version": "5"},
			map[string]any{"type": "direct", "tag": "direct"},
		},
		"route": route,
	}
	return json.MarshalIndent(cfg, "", "  ")
}

func splitHostPort(s string) (string, int) {
	i := strings.LastIndex(s, ":")
	var p int
	for _, c := range s[i+1:] {
		p = p*10 + int(c-'0')
	}
	return s[:i], p
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
