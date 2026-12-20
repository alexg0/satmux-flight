package router

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/client"
	"github.com/alexg0/satmux-flight/internal/fly"
)

// Device is the router's side of router mode: the code that `satmux-flight _router ...` runs on the router. It
// reaches the system only through the fields below, so tests run it against a folder and a recording stand-in
// for iptables, nft, procd and dnsmasq.
type Device struct {
	// Root is put in front of every path; empty on a router.
	Root string
	// Exec runs a program, with stdin when it is not empty. A non-zero exit is an error.
	Exec func(ctx context.Context, stdin, name string, args ...string) ([]byte, error)
	// Have reports whether a program is installed.
	Have func(name string) bool
	Now  func() time.Time
	Log  func(format string, args ...any)
	// Poll is how often waits look again, and Patience how long each waits before giving up.
	Poll, Patience time.Duration
	// Fetch fetches a page through the client's HTTP proxy.
	Fetch func(ctx context.Context, proxy, target string) error
	// Resolve asks the DNS server at addr for the IPv4 addresses of name.
	Resolve func(ctx context.Context, addr, name string) ([]string, error)
}

// NewDevice is the Device for the machine this runs on.
func NewDevice(log func(string, ...any)) *Device {
	return &Device{
		Exec: func(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
			cmd := exec.CommandContext(ctx, name, args...)
			if stdin != "" {
				cmd.Stdin = strings.NewReader(stdin)
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				return out, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(out)))
			}
			return out, nil
		},
		Have:     func(name string) bool { _, err := exec.LookPath(name); return err == nil },
		Now:      time.Now,
		Log:      log,
		Poll:     time.Second,
		Patience: 60 * time.Second,
		Fetch:    fetchViaProxy,
		Resolve:  resolveAt,
	}
}

func (d *Device) p(path string) string { return filepath.Join(d.Root, path) }

func (d *Device) logf(f string, a ...any) {
	if d.Log != nil {
		d.Log(f, a...)
	}
}

// State is what `up` leaves in /tmp for off, status and the timer.
type State struct {
	Started  int64  `json:"started"`
	Deadline int64  `json:"deadline"`
	Firewall string `json:"firewall"`
	RelayIP  string `json:"relay_ip"`
	Upstream string `json:"upstream"`
	Dnsmasq  string `json:"dnsmasq_file"`
}

func (d *Device) readState() (*State, error) {
	b, err := os.ReadFile(d.p(StatePath))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var s State
	if err := json.Unmarshal(b, &s); err != nil {
		return nil, fmt.Errorf("%s is damaged: %w", StatePath, err)
	}
	return &s, nil
}

func (d *Device) writeFile(path string, data []byte, mode os.FileMode) error {
	full := d.p(path)
	if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
		return err
	}
	tmp := full + ".new"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if err := os.Chmod(tmp, mode); err != nil {
		return err
	}
	return os.Rename(tmp, full)
}

func (d *Device) loadSettings() (Settings, error) {
	b, err := os.ReadFile(d.p(SettingsPath))
	if err != nil {
		return Settings{}, fmt.Errorf("router mode is not installed here (%v); run `satmux-flight router install` from the Mac", err)
	}
	return ParseSettings(b)
}

func (d *Device) service(ctx context.Context, name, verb string) error {
	_, err := d.Exec(ctx, "", InitPath(name), verb)
	return err
}

func (d *Device) running(ctx context.Context, name string) bool {
	_, err := d.Exec(ctx, "", InitPath(name), "running")
	return err == nil
}

// firewall picks the rule dialect: fw4 firmware (OpenWrt 22.03 and later) has nftables and fw4, older GL.iNet
// firmware has iptables and fw3.
func (d *Device) firewall(s Settings) (string, error) {
	switch s.Firewall {
	case "iptables", "nft":
		if !d.Have(map[string]string{"iptables": "iptables", "nft": "nft"}[s.Firewall]) {
			return "", fmt.Errorf("firewall is set to %s but that program is not installed", s.Firewall)
		}
		return s.Firewall, nil
	}
	switch {
	case d.Have("fw4") && d.Have("nft"):
		return "nft", nil
	case d.Have("iptables"):
		return "iptables", nil
	case d.Have("nft"):
		return "nft", nil
	}
	return "", errors.New("neither iptables nor nft is installed, so there is no firewall to add rules to")
}

// dnsmasqDir finds the folder the running dnsmasq reads extra files from. OpenWrt's init script writes its
// generated configuration under /var/etc, and says there which folder that is.
func (d *Device) dnsmasqDir() (string, error) {
	files, _ := filepath.Glob(d.p("/var/etc/dnsmasq.conf.*"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "conf-dir="); ok {
				dir, _, _ := strings.Cut(rest, ",")
				// Only a folder that a restart empties is safe: a file in a saved folder would outlive router mode.
				dir = path.Clean(dir)
				if !strings.HasPrefix(dir, "/tmp/") && !strings.HasPrefix(dir, "/var/") {
					return "", fmt.Errorf("dnsmasq reads extra files from %q, which survives a restart, so router mode will not put its file there", dir)
				}
				return dir, nil
			}
		}
	}
	return "", errors.New("the running dnsmasq has no conf-dir, so it cannot be pointed at sing-box without changing saved settings, which router mode never does")
}

// upstreamDNS is the DNS server the router itself uses, from the files netifd writes when it gets a lease.
func (d *Device) upstreamDNS() string {
	for _, f := range []string{"/tmp/resolv.conf.d/resolv.conf.auto", "/tmp/resolv.conf.auto", "/tmp/resolv.conf"} {
		b, err := os.ReadFile(d.p(f))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			fields := strings.Fields(line)
			if len(fields) == 2 && fields[0] == "nameserver" {
				if ip, err := netip.ParseAddr(fields[1]); err == nil && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() {
					return ip.String()
				}
			}
		}
	}
	return ""
}

// Up starts router mode for the length given. The order is the point: the client and the test fetch come before
// anything reaches the firewall, so a relay that does not work never takes the LAN's connections. Whatever
// fails after the first service started ends in Off.
func (d *Device) Up(ctx context.Context, length time.Duration) (err error) {
	s, err := d.loadSettings()
	if err != nil {
		return err
	}
	b, err := fly.ReadBundle(d.p(BundlePath))
	if err != nil {
		return fmt.Errorf("node bundle: %w", err)
	}
	if exp := time.Unix(b.Expires, 0); !d.Now().Before(exp) {
		return fmt.Errorf("the kept node's bundle expired at %s; run `satmux-flight node extend` on the Mac and `router install` again", exp.Format(time.RFC3339))
	}
	fw, err := d.firewall(s)
	if err != nil {
		return err
	}
	dnsDir, err := d.dnsmasqDir()
	if err != nil {
		return err
	}
	if _, serr := os.Stat(d.p(SingboxBin)); serr != nil {
		return fmt.Errorf("sing-box is not installed (%v); run `satmux-flight router install`", serr)
	}
	upstream := s.Upstream
	if upstream == "" {
		upstream = d.upstreamDNS()
	}
	if upstream == "" {
		return errors.New("the router has no upstream DNS server yet: join the Wi-Fi (and pass its sign-in page) first")
	}
	opts := s.Options(b.Address, upstream)
	conf, err := opts.SingboxConfig()
	if err != nil {
		return err
	}
	oldConf, _ := os.ReadFile(d.p(SingboxConf))
	if err := d.writeFile(SingboxConf, conf, 0o600); err != nil {
		return err
	}
	if out, cerr := d.Exec(ctx, "", SingboxBin, "check", "-c", SingboxConf); cerr != nil {
		return fmt.Errorf("sing-box rejected its configuration: %w", cerr)
	} else if len(out) > 0 {
		d.logf("sing-box check: %s", strings.TrimSpace(string(out)))
	}

	started := false
	defer func() {
		if err != nil && started {
			d.logf("up failed; turning router mode off again")
			if oerr := d.Off(context.WithoutCancel(ctx), false); oerr != nil {
				err = fmt.Errorf("%w (and turning it off failed: %v)", err, oerr)
			}
		}
	}()

	started = true
	if err = d.ensureRunning(ctx, "satmux-flight-client"); err != nil {
		return err
	}
	d.logf("waiting for the relay's carriers")
	if err = d.waitCarriers(ctx, s); err != nil {
		return err
	}
	d.logf("fetching a test page through the relay")
	if err = d.testFetch(ctx, s); err != nil {
		return fmt.Errorf("the relay answered but a test fetch through it failed: %w", err)
	}
	// A renewal that changed the configuration (a new relay address, say) must not keep serving the old one.
	if !bytes.Equal(oldConf, conf) && d.running(ctx, "satmux-flight-singbox") {
		if err = d.service(ctx, "satmux-flight-singbox", "restart"); err != nil {
			return fmt.Errorf("restarting satmux-flight-singbox: %w", err)
		}
	} else if err = d.ensureRunning(ctx, "satmux-flight-singbox"); err != nil {
		return err
	}
	if err = d.waitFakeDNS(ctx, s); err != nil {
		return err
	}
	// Renewing an `up` that is already on: its rules go first, so none is ever added twice.
	if err = d.removeRules(ctx, s); err != nil {
		return err
	}
	if err = d.addRules(ctx, fw, opts); err != nil {
		return err
	}
	dnsFile := filepath.Join(dnsDir, DnsmasqName)
	if err = d.pointDNS(ctx, dnsFile, opts); err != nil {
		return err
	}
	now := d.Now()
	st := State{Started: now.Unix(), Deadline: now.Add(length).Unix(), Firewall: fw, RelayIP: b.Address, Upstream: upstream, Dnsmasq: dnsFile}
	if old, _ := d.readState(); old != nil {
		st.Started = old.Started
	}
	sb, _ := json.MarshalIndent(st, "", "  ")
	if err = d.writeFile(StatePath, sb, 0o600); err != nil {
		return err
	}
	if err = d.writeFile(DeadlinePath, []byte(fmt.Sprint(st.Deadline)+"\n"), 0o600); err != nil {
		return err
	}
	if err = d.ensureRunning(ctx, "satmux-flight-timer"); err != nil {
		return err
	}
	d.logf("router mode is on until %s: the LAN's TCP goes through the relay at %s", time.Unix(st.Deadline, 0).Format("15:04"), b.Address)
	return nil
}

func (d *Device) ensureRunning(ctx context.Context, svc string) error {
	if d.running(ctx, svc) {
		return nil
	}
	if err := d.service(ctx, svc, "start"); err != nil {
		return fmt.Errorf("starting %s: %w", svc, err)
	}
	return nil
}

func (d *Device) until(ctx context.Context, what string, ok func() (bool, error)) error {
	deadline := time.Now().Add(d.Patience) // real time: d.Now is only what clock-dependent decisions read
	var last error
	for {
		done, err := ok()
		if done {
			return nil
		}
		last = err
		if !time.Now().Before(deadline) {
			if last == nil {
				last = errors.New("not yet")
			}
			return fmt.Errorf("gave up waiting for %s: %w", what, last)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.Poll):
		}
	}
}

func (d *Device) clientStatus(ctx context.Context, s Settings) (client.Status, error) {
	var st client.Status
	req, err := http.NewRequestWithContext(ctx, "GET", "http://"+s.HTTP+client.PathStatus, nil)
	if err != nil {
		return st, err
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
	if err != nil {
		return st, err
	}
	defer resp.Body.Close()
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&st); err != nil {
		return st, err
	}
	return st, nil
}

func (d *Device) waitCarriers(ctx context.Context, s Settings) error {
	return d.until(ctx, "the relay's carriers", func() (bool, error) {
		st, err := d.clientStatus(ctx, s)
		if err != nil {
			return false, err
		}
		return st.CarriersUp >= 1, fmt.Errorf("%d of %d carriers up", st.CarriersUp, s.Carriers)
	})
}

func (d *Device) testFetch(ctx context.Context, s Settings) error {
	// Plain HTTP: the router may have no CA bundle, and what is tested is the relay's path, not a certificate.
	var last error
	for i := 0; i < 3; i++ {
		if last = d.Fetch(ctx, "http://"+s.HTTP, "http://example.com/"); last == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.Poll):
		}
	}
	return last
}

func (d *Device) waitFakeDNS(ctx context.Context, s Settings) error {
	addr := net.JoinHostPort("127.0.0.1", fmt.Sprint(s.DNSPort))
	fake := netip.MustParsePrefix(FakeIPRange)
	return d.until(ctx, "sing-box's DNS to hand out fake IPs", func() (bool, error) {
		ips, err := d.Resolve(ctx, addr, "example.com")
		if err != nil {
			return false, err
		}
		for _, a := range ips {
			if ip, perr := netip.ParseAddr(a); perr == nil && fake.Contains(ip) {
				return true, nil
			}
		}
		return false, fmt.Errorf("answered %v, not an address in %s", ips, FakeIPRange)
	})
}

func (d *Device) addRules(ctx context.Context, fw string, o Options) error {
	switch fw {
	case "nft":
		if _, err := d.Exec(ctx, o.NftScript(), "nft", "-f", "-"); err != nil {
			return fmt.Errorf("adding nftables rules: %w", err)
		}
	default:
		for _, c := range o.IptablesAdd() {
			if _, err := d.Exec(ctx, "", "iptables", append([]string{"-w"}, c...)...); err != nil {
				return fmt.Errorf("adding iptables rules: %w", err)
			}
		}
	}
	return nil
}

func (d *Device) pointDNS(ctx context.Context, file string, o Options) error {
	if err := d.writeFile(file, []byte(o.DnsmasqFile()), 0o644); err != nil {
		return err
	}
	if _, err := d.Exec(ctx, "", InitPath("dnsmasq"), "restart"); err != nil {
		return fmt.Errorf("restarting dnsmasq: %w", err)
	}
	return nil
}

// removeRules takes out everything router mode may have added: first the dnsmasq file (so the LAN stops being
// handed fake IPs that nothing redirects), then the firewall rules in either dialect. Each is found by its own
// name, so a rule left by an earlier run is removed whatever the state file says.
func (d *Device) removeRules(ctx context.Context, s Settings) error {
	dir, derr := d.dnsmasqDir()
	if derr != nil {
		dir = ""
	}
	if st, _ := d.readState(); st != nil && st.Dnsmasq != "" {
		dir = filepath.Dir(st.Dnsmasq)
	}
	if dir != "" {
		file := d.p(filepath.Join(dir, DnsmasqName))
		if _, err := os.Stat(file); err == nil {
			if err := os.Remove(file); err != nil {
				return fmt.Errorf("removing %s: %w", file, err)
			}
			if _, err := d.Exec(ctx, "", InitPath("dnsmasq"), "restart"); err != nil {
				return fmt.Errorf("restarting dnsmasq after removing its file: %w", err)
			}
		}
	}
	o := s.Options("192.0.2.1", "")
	if d.Have("iptables") {
		for _, r := range o.IptablesRemove() {
			if _, err := d.Exec(ctx, "", "iptables", append([]string{"-w"}, r.Check...)...); err != nil {
				continue // not there
			}
			for i := 0; i < 8; i++ { // a rule added twice is removed twice
				if _, err := d.Exec(ctx, "", "iptables", append([]string{"-w"}, r.Do...)...); err != nil {
					return fmt.Errorf("removing iptables rules: %w", err)
				}
				if !r.Repeat {
					break
				}
				if _, err := d.Exec(ctx, "", "iptables", append([]string{"-w"}, r.Check...)...); err != nil {
					break
				}
			}
		}
	}
	if d.Have("nft") {
		if _, err := d.Exec(ctx, "", "nft", "list", "table", "inet", NftTable); err == nil {
			if _, err := d.Exec(ctx, "", "nft", NftRemove()...); err != nil {
				return fmt.Errorf("removing nftables rules: %w", err)
			}
		}
	}
	return nil
}

// Off turns router mode off: the DNS file and the firewall rules go first, so the LAN is back on the router's own
// path before anything it was redirected to stops. If the rules cannot be removed the services keep running, because stopping them would
// leave a LAN whose connections go nowhere. fromTimer is set when the timer is the caller, which must not stop
// itself in the middle of this.
func (d *Device) Off(ctx context.Context, fromTimer bool) error {
	s, err := d.loadSettings()
	if err != nil {
		// A partial install may have left rules and services but no settings; removal needs only the defaults.
		s = DefaultSettings()
	}
	if err := d.removeRules(ctx, s); err != nil {
		return fmt.Errorf("%w; the services were left running so the LAN keeps working, fix the cause and run off again", err)
	}
	var errs []error
	for i := len(Services) - 1; i >= 0; i-- {
		svc := Services[i]
		if fromTimer && svc == "satmux-flight-timer" {
			continue
		}
		if _, serr := os.Stat(d.p(InitPath(svc))); serr != nil {
			continue
		}
		if d.running(ctx, svc) {
			if err := d.service(ctx, svc, "stop"); err != nil {
				errs = append(errs, fmt.Errorf("stopping %s: %w", svc, err))
			}
		}
	}
	if len(errs) == 0 {
		_ = os.RemoveAll(d.p(StateDir))
	}
	return errors.Join(errs...)
}

// Timer waits for the deadline in the state folder and then turns router mode off. The deadline is read again
// on every tick, so a later `up` that renews it is honored.
func (d *Device) Timer(ctx context.Context) error {
	for {
		b, err := os.ReadFile(d.p(DeadlinePath))
		if err != nil {
			return nil // router mode was turned off by hand
		}
		var at int64
		fmt.Sscan(strings.TrimSpace(string(b)), &at)
		if at > 0 && d.Now().Unix() >= at {
			d.logf("the time is up; turning router mode off")
			return d.Off(ctx, true)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(d.Poll):
		}
	}
}

// Status is what `router status` shows.
type Status struct {
	Version   string `json:"version"`
	Installed bool   `json:"installed"`
	Up        bool   `json:"up"`
	Client    bool   `json:"client_running"`
	Singbox   bool   `json:"singbox_running"`
	Timer     bool   `json:"timer_running"`
	Carriers  int    `json:"carriers_up"`
	Wanted    int    `json:"carriers_wanted"`
	Relay     string `json:"relay,omitempty"`
	Node      string `json:"node,omitempty"`
	Expires   int64  `json:"node_expires,omitempty"`
	Deadline  int64  `json:"deadline,omitempty"`
	Firewall  string `json:"firewall,omitempty"`
	Rules     bool   `json:"rules_present"`
	Partial   bool   `json:"rules_partial,omitempty"` // some firewall rules are present but not all
	DNS       bool   `json:"dns_pointed"`
	Error     string `json:"error,omitempty"`
}

// Status reads everything without changing anything.
func (d *Device) Status(ctx context.Context, version string) Status {
	st := Status{Version: version}
	s, err := d.loadSettings()
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Installed = true
	st.Wanted = s.Carriers
	if b, err := fly.ReadBundle(d.p(BundlePath)); err == nil {
		st.Node, st.Expires = b.App, b.Expires
	} else {
		st.Error = "node bundle: " + err.Error()
	}
	for _, svc := range Services {
		if _, serr := os.Stat(d.p(InitPath(svc))); serr != nil {
			continue
		}
		run := d.running(ctx, svc)
		switch svc {
		case "satmux-flight-client":
			st.Client = run
		case "satmux-flight-singbox":
			st.Singbox = run
		case "satmux-flight-timer":
			st.Timer = run
		}
	}
	if st.Client {
		if cs, err := d.clientStatus(ctx, s); err == nil {
			st.Carriers, st.Relay = cs.CarriersUp, cs.Relay
		}
	}
	rs, _ := d.readState()
	if rs != nil {
		st.Deadline, st.Firewall = rs.Deadline, rs.Firewall
	}
	var complete bool
	st.Rules, complete = d.rulesPresent(ctx, s)
	st.Partial = st.Rules && !complete
	if dir, err := d.dnsmasqDir(); err == nil {
		if _, err := os.Stat(d.p(filepath.Join(dir, DnsmasqName))); err == nil {
			st.DNS = true
		}
	}
	st.Up = complete && st.DNS && st.Client && st.Singbox
	return st
}

// rulesPresent reports whether any of router mode's firewall rules exist and whether all of them do. Only the
// complete set is "up": with the redirect gone and the UDP 443 reject left, dnsmasq would still hand out fake IPs.
func (d *Device) rulesPresent(ctx context.Context, s Settings) (any, complete bool) {
	o := s.Options("192.0.2.1", "")
	if d.Have("iptables") {
		rm := o.IptablesRemove()
		_, nat := d.Exec(ctx, "", "iptables", append([]string{"-w"}, rm[0].Check...)...)
		_, filter := d.Exec(ctx, "", "iptables", append([]string{"-w"}, rm[1].Check...)...)
		if nat == nil || filter == nil {
			return true, nat == nil && filter == nil
		}
	}
	if d.Have("nft") {
		if _, err := d.Exec(ctx, "", "nft", "list", "table", "inet", NftTable); err == nil {
			return true, true
		}
	}
	return false, false
}

func fetchViaProxy(ctx context.Context, proxy, target string) error {
	px, err := url.Parse(proxy)
	if err != nil {
		return err
	}
	hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(px)}}
	req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 400 {
		return fmt.Errorf("status %s", resp.Status)
	}
	return nil
}

func resolveAt(ctx context.Context, addr, name string) ([]string, error) {
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "udp", addr)
	}}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	ips, err := r.LookupIP(ctx, "ip4", name)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, ip := range ips {
		out = append(out, ip.String())
	}
	return out, nil
}
