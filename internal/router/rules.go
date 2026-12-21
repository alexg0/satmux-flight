// Package router is router mode: what a GL.iNet router on OpenWrt needs to send its LAN's TCP through the kept
// node. This file and singbox.go only generate text (firewall rules, the sing-box config, the dnsmasq snippet);
// device.go applies it on the router, and install.go is what the Mac copies there.
package router

import (
	"fmt"
	"net/netip"
	"regexp"
	"strings"
)

// Chain is the name of the iptables chains and the nftables table that hold every rule router mode adds. Nothing
// else is touched, so removing them returns the firewall to what it was.
const (
	Chain    = "SATMUX_FLIGHT"
	NftTable = "satmux_flight"
)

// PrivateRanges are never sent through the relay: the router's own LAN, loopback, link-local, carrier-grade NAT
// (which an airline's Wi-Fi often hands the router), multicast and reserved space. 198.18.0.0/15 is not listed:
// it is the fake-IP range, and those connections are exactly what must be redirected.
var PrivateRanges = []string{
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.168.0.0/16", "224.0.0.0/4", "240.0.0.0/4",
}

// Options are everything the generated text depends on.
type Options struct {
	LAN          string   // bridge the LAN clients sit on, br-lan on GL.iNet firmware
	RedirectPort int      // where sing-box listens for redirected TCP
	DNSPort      int      // where sing-box answers DNS on 127.0.0.1
	RelayIP      string   // the kept node's IPv4 address, exempt from redirection
	Socks        string   // the client's SOCKS5 address, 127.0.0.1:1080
	Upstream     string   // the real DNS server, for names that go direct
	Direct       []string // domain suffixes that go direct: airline sign-in pages
}

var (
	ifaceRE  = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,15}$`)
	domainRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)*$`)
)

// Validate refuses anything that could not be a plain interface name, address or domain. The values end up in
// a shell-free argument list, a JSON document and an nft script, and nft script text is not escaped, so the
// check is what keeps a stray quote or newline out of it.
func (o Options) Validate() error {
	if !ifaceRE.MatchString(o.LAN) {
		return fmt.Errorf("LAN interface %q is not an interface name", o.LAN)
	}
	for _, p := range []struct {
		name string
		n    int
	}{{"redirect port", o.RedirectPort}, {"DNS port", o.DNSPort}} {
		if p.n < 1 || p.n > 65535 {
			return fmt.Errorf("%s %d is outside 1 to 65535", p.name, p.n)
		}
	}
	if o.RedirectPort == o.DNSPort {
		return fmt.Errorf("the redirect port and the DNS port are both %d", o.RedirectPort)
	}
	ip, err := netip.ParseAddr(o.RelayIP)
	if err != nil || !ip.Is4() {
		return fmt.Errorf("relay address %q is not an IPv4 address; router mode needs the node's fixed IPv4", o.RelayIP)
	}
	if o.Upstream != "" {
		if u, err := netip.ParseAddr(o.Upstream); err != nil || u.IsLoopback() {
			return fmt.Errorf("upstream DNS %q is not a usable address", o.Upstream)
		}
	}
	if _, err := netip.ParseAddrPort(o.Socks); err != nil {
		return fmt.Errorf("SOCKS address %q is not host:port", o.Socks)
	}
	for _, d := range o.Direct {
		if !domainRE.MatchString(d) {
			return fmt.Errorf("direct domain %q is not a plain domain name in lower case", d)
		}
	}
	return nil
}

// exempt lists, in order, what the redirect leaves alone: the relay first, then private space.
func (o Options) exempt() []string {
	return append([]string{o.RelayIP + "/32"}, PrivateRanges...)
}

// Cmd is one iptables argument list, without the program name.
type Cmd []string

// Removal deletes what an Add command made. Check is run first, so a rule that is already gone is not an error.
type Removal struct {
	Check  Cmd
	Do     Cmd
	Repeat bool // run Do again while Check still succeeds: a jump added twice must be removed twice
}

// IptablesAdd is the rule set for fw3 firmware (OpenWrt before 22.03): a nat chain that returns for exempt
// destinations and redirects the rest of the LAN's TCP, and a filter chain that rejects UDP 443 so QUIC falls
// back to TCP. Both are reached by one jump each, inserted first so fw3's own rules cannot answer before them.
func (o Options) IptablesAdd() []Cmd {
	p := fmt.Sprint(o.RedirectPort)
	cmds := []Cmd{{"-t", "nat", "-N", Chain}}
	for _, r := range o.exempt() {
		cmds = append(cmds, Cmd{"-t", "nat", "-A", Chain, "-d", r, "-j", "RETURN"})
	}
	cmds = append(cmds,
		Cmd{"-t", "nat", "-A", Chain, "-p", "tcp", "-j", "REDIRECT", "--to-ports", p},
		Cmd{"-t", "filter", "-N", Chain},
		Cmd{"-t", "filter", "-A", Chain, "-p", "udp", "--dport", "443", "-j", "REJECT", "--reject-with", "icmp-port-unreachable"},
		// The jumps come last, so nothing reaches a half-built chain.
		Cmd{"-t", "filter", "-I", "FORWARD", "1", "-i", o.LAN, "-j", Chain},
		Cmd{"-t", "nat", "-I", "PREROUTING", "1", "-i", o.LAN, "-p", "tcp", "-j", Chain},
	)
	return cmds
}

// IptablesRemove undoes IptablesAdd, jumps first, then each chain is emptied and deleted.
func (o Options) IptablesRemove() []Removal {
	nat := Cmd{"-t", "nat", "PREROUTING", "-i", o.LAN, "-p", "tcp", "-j", Chain}
	fwd := Cmd{"-t", "filter", "FORWARD", "-i", o.LAN, "-j", Chain}
	jump := func(c Cmd, op string) Cmd { // insert op after the table, before the chain name
		return append(append(Cmd{}, c[:2]...), append(Cmd{op}, c[2:]...)...)
	}
	return []Removal{
		{Check: jump(nat, "-C"), Do: jump(nat, "-D"), Repeat: true},
		{Check: jump(fwd, "-C"), Do: jump(fwd, "-D"), Repeat: true},
		{Check: Cmd{"-t", "nat", "-S", Chain}, Do: Cmd{"-t", "nat", "-F", Chain}},
		{Check: Cmd{"-t", "nat", "-S", Chain}, Do: Cmd{"-t", "nat", "-X", Chain}},
		{Check: Cmd{"-t", "filter", "-S", Chain}, Do: Cmd{"-t", "filter", "-F", Chain}},
		{Check: Cmd{"-t", "filter", "-S", Chain}, Do: Cmd{"-t", "filter", "-X", Chain}},
	}
}

// NftScript is the same rule set for fw4 firmware (OpenWrt 22.03 and later), as one atomic script for
// `nft -f -`. It has a table of its own, so fw4 reloading never rewrites it and deleting the table removes it all.
func (o Options) NftScript() string {
	var b strings.Builder
	fmt.Fprintf(&b, "table inet %s {\n", NftTable)
	fmt.Fprintf(&b, "\tchain prerouting {\n\t\ttype nat hook prerouting priority dstnat; policy accept;\n")
	// The relay has a rule of its own: inside the one set it would conflict with the private range that holds it
	// (a relay on the LAN, as in a ground test), and nft rejects overlapping intervals in a set.
	fmt.Fprintf(&b, "\t\tiifname \"%s\" ip daddr %s/32 return\n", o.LAN, o.RelayIP)
	fmt.Fprintf(&b, "\t\tiifname \"%s\" ip daddr { %s } return\n", o.LAN, strings.Join(PrivateRanges, ", "))
	fmt.Fprintf(&b, "\t\tiifname \"%s\" ip protocol tcp redirect to :%d\n\t}\n", o.LAN, o.RedirectPort)
	fmt.Fprintf(&b, "\tchain forward {\n\t\ttype filter hook forward priority filter; policy accept;\n")
	fmt.Fprintf(&b, "\t\tiifname \"%s\" udp dport 443 reject\n\t}\n}\n", o.LAN)
	return b.String()
}

// NftRemove deletes the whole table.
func NftRemove() Cmd { return Cmd{"delete", "table", "inet", NftTable} }

// DnsmasqFile is the one file that points the router's DNS at sing-box. It is written under /tmp, which a
// restart empties, and dnsmasq reads it only when told to restart.
func (o Options) DnsmasqFile() string {
	return fmt.Sprintf("# Written by satmux-flight router up; removed by router off and by a restart.\nno-resolv\nserver=127.0.0.1#%d\n", o.DNSPort)
}
