package router

import (
	"encoding/json"
	"fmt"
	"net/netip"
)

// Paths on the router. State lives under /tmp, which a restart empties; nothing under /etc is ever read as proof
// that router mode is on.
const (
	ConfDir      = "/etc/satmux-flight"
	BundlePath   = ConfDir + "/node.json"
	SettingsPath = ConfDir + "/router.json"
	LicensePath  = ConfDir + "/sing-box-LICENSE"
	SatmuxBin    = "/usr/bin/satmux-flight"
	SingboxBin   = "/usr/bin/sing-box"
	StateDir     = "/tmp/satmux-flight"
	StatePath    = StateDir + "/state.json"
	DeadlinePath = StateDir + "/deadline"
	SingboxConf  = StateDir + "/sing-box.json"
	DnsmasqName  = "satmux-flight.conf"
)

// Services are the procd services router mode adds, in start order. None is ever enabled at boot.
var Services = []string{"satmux-flight-client", "satmux-flight-singbox", "satmux-flight-timer"}

// InitPath is the init script of a service.
func InitPath(service string) string { return "/etc/init.d/" + service }

// Settings are what `router install` writes to the router for later `up` runs to read.
type Settings struct {
	Version      int      `json:"version"`
	LAN          string   `json:"lan"`
	RedirectPort int      `json:"redirect_port"`
	DNSPort      int      `json:"dns_port"`
	Socks        string   `json:"socks"`
	HTTP         string   `json:"http"`
	Carriers     int      `json:"carriers"`
	Direct       []string `json:"direct,omitempty"`
	Firewall     string   `json:"firewall"` // auto, iptables or nft
	Upstream     string   `json:"upstream,omitempty"`
}

// DefaultSettings are the GL.iNet defaults: the LAN bridge is br-lan and the client listens on its usual ports.
// The DNS port is not 5353: GL.iNet firmware runs avahi and umdns on it, and sing-box then cannot bind.
func DefaultSettings() Settings {
	return Settings{Version: 1, LAN: "br-lan", RedirectPort: 7892, DNSPort: 15353, Socks: "127.0.0.1:1080",
		HTTP: "127.0.0.1:8118", Carriers: 4, Firewall: "auto"}
}

// Validate checks the values a later `up` will rely on.
func (s Settings) Validate() error {
	if s.Version != 1 {
		return fmt.Errorf("settings version %d is not one this program reads", s.Version)
	}
	switch s.Firewall {
	case "auto", "iptables", "nft":
	default:
		return fmt.Errorf("firewall %q is not auto, iptables or nft", s.Firewall)
	}
	if s.Carriers < 1 || s.Carriers > 64 {
		return fmt.Errorf("carriers %d is outside 1 to 64", s.Carriers)
	}
	if _, err := netip.ParseAddrPort(s.HTTP); err != nil {
		return fmt.Errorf("HTTP address %q is not host:port", s.HTTP)
	}
	// A placeholder relay address lets the same validation cover everything else.
	return s.Options("192.0.2.1", s.Upstream).Validate()
}

// Options joins the settings with what is only known at `up`: the node's address and the upstream DNS.
func (s Settings) Options(relayIP, upstream string) Options {
	if s.Upstream != "" {
		upstream = s.Upstream
	}
	return Options{LAN: s.LAN, RedirectPort: s.RedirectPort, DNSPort: s.DNSPort, RelayIP: relayIP,
		Socks: s.Socks, Upstream: upstream, Direct: s.Direct}
}

// JSON is the file's text.
func (s Settings) JSON() []byte {
	b, _ := json.MarshalIndent(s, "", "  ")
	return append(b, '\n')
}

// ParseSettings reads the file and validates it.
func ParseSettings(b []byte) (Settings, error) {
	s := DefaultSettings()
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("router settings are not valid JSON: %w", err)
	}
	return s, s.Validate()
}
