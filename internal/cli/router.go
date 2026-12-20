package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"os/signal"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/doctor"
	"github.com/alexg0/satmux-flight/internal/duration"
	"github.com/alexg0/satmux-flight/internal/engine"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/keys"
	rt "github.com/alexg0/satmux-flight/internal/router"
)

// RouterCmd manages router mode on a GL.iNet router from this computer, over ssh.
type RouterCmd struct {
	Install   RouterInstallCmd   `cmd:"" help:"Copy satmux-flight, sing-box and the kept node's bundle to the router and add its services, off at boot."`
	Up        RouterUpCmd        `cmd:"" help:"Send the router's LAN through the kept node: client, test fetch, then firewall rules and DNS."`
	Off       RouterOffCmd       `cmd:"" help:"Remove the rules first, then stop the services; the router is stock again."`
	Status    RouterStatusCmd    `cmd:"" help:"Show the carriers, the node and the rules on the router."`
	Doctor    RouterDoctorCmd    `cmd:"" help:"Check a configured router, with a fix for each problem."`
	Uninstall RouterUninstallCmd `cmd:"" help:"Turn router mode off and remove everything install added."`
}

// RouterTarget is the router every router command talks to.
type RouterTarget struct {
	Host string `help:"The router as ssh reaches it (default router.host, root@192.168.8.1)." name:"host"`
}

func (a *App) routerRemote(t RouterTarget, cfg *config.Config, out io.Writer) rt.SSH {
	host := t.Host
	if host == "" {
		host = cfg.Get("router.host")
	}
	r := rt.SSH{Host: host, Bin: os.Getenv("SATMUX_FLIGHT_SSH")}
	if out != nil {
		r.Out = out
	}
	return r
}

func ctxWithSignals() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// RouterInstallCmd copies router mode to the router.
type RouterInstallCmd struct {
	RouterTarget
	Binary    string   `help:"A linux satmux-flight for the router's processor, instead of the release with this version." type:"existingfile"`
	Bundle    string   `help:"A bundle written by node export, instead of the one for this computer's kept node." type:"existingfile"`
	SingboxPK string   `help:"A sing-box .ipk you already downloaded; its SHA-256 is checked all the same." name:"sing-box-ipk" type:"existingfile"`
	Direct    []string `help:"A domain suffix that goes direct, such as an airline's sign-in page; repeat for several. Added to router.direct_domains."`
	Firewall  string   `help:"auto, iptables or nft." default:"auto" enum:"auto,iptables,nft"`
}

// Run installs, stopping before any copy when the router or a download cannot be trusted.
func (c *RouterInstallCmd) Run(a *App) error {
	cfg, err := a.load(nil)
	if err != nil {
		return err
	}
	ctx, cancel := ctxWithSignals()
	defer cancel()
	r := a.routerRemote(c.RouterTarget, cfg, nil)
	info, err := rt.Probe(ctx, r)
	if err != nil {
		return err
	}
	a.say(cfg, "router: %s, %s, %s, %d MB free", info.Release, info.Machine, map[bool]string{true: "fw4 (nftables)", false: "fw3 (iptables)"}[info.FW4], info.FreeKB>>10)

	var p rt.Payload
	if c.Binary != "" {
		if p.Satmux, err = os.ReadFile(c.Binary); err != nil {
			return err
		}
		if len(p.Satmux) < 4 || string(p.Satmux[:4]) != "\x7fELF" {
			return usageErr("%s is not a linux program (it does not start with ELF); build one with GOOS=linux", c.Binary)
		}
	} else {
		arch, err := rt.GoArch(info.Machine)
		if err != nil {
			return usageErr("%v", err)
		}
		a.say(cfg, "downloading satmux-flight %s for linux %s", a.Version, arch)
		if p.Satmux, err = rt.FetchSatmux(ctx, a.Version, arch); err != nil {
			return usageErr("%v", err)
		}
	}

	var ipk []byte
	if c.SingboxPK != "" {
		if ipk, err = os.ReadFile(c.SingboxPK); err != nil {
			return err
		}
	} else {
		a.say(cfg, "downloading sing-box %s for %s", rt.SingboxVersion, info.Arch)
	}
	if ipk, err = rt.FetchSingbox(ctx, info.Arch, ipk); err != nil {
		return usageErr("%v", err)
	}
	if p.Singbox, err = rt.SingboxPayload(ipk); err != nil {
		return err
	}

	if p.Bundle, err = a.routerBundle(cfg, c.Bundle); err != nil {
		return err
	}

	p.Settings = rt.DefaultSettings()
	p.Settings.LAN = cfg.Get("router.lan")
	p.Settings.Carriers = cfg.Int("carriers")
	p.Settings.Firewall = c.Firewall
	for _, d := range append(splitList(cfg.Get("router.direct_domains")), c.Direct...) {
		p.Settings.Direct = append(p.Settings.Direct, strings.ToLower(d))
	}
	if err := rt.Install(ctx, r, info, p, func(f string, v ...any) { a.say(cfg, f, v...) }); err != nil {
		return err
	}
	a.say(cfg, "installed on %s. Router mode is off and will stay off after a restart; `satmux-flight router up` turns it on.", r.Host)
	return nil
}

func splitList(s string) []string {
	var out []string
	for _, f := range strings.Split(s, ",") {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// routerBundle is the kept node's bundle as the router will store it: the file the caller gave, checked, or the
// one made from this computer's own record of the kept node, as node export would write it.
func (a *App) routerBundle(cfg *config.Config, path string) ([]byte, error) {
	if path != "" {
		b, err := fly.ReadBundle(path)
		if err != nil {
			return nil, usageErr("%v", err)
		}
		if err := checkBundle(b, path); err != nil {
			return nil, err
		}
		return b.Marshal()
	}
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return nil, err
	}
	unlock, err := lockState(cfg)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b, err := a.keptBundle(cfg, f)
	if err != nil {
		return nil, err
	}
	if b.Expires <= 0 {
		return nil, usageErr("the kept node has no confirmed expiry, so its bundle would be refused; run `satmux-flight node keep` first")
	}
	if err := checkBundle(b, "the kept node's bundle"); err != nil {
		return nil, err
	}
	return b.Marshal()
}

// checkBundle refuses a bundle the router could not use, before install writes anything to it.
func checkBundle(b fly.Bundle, label string) error {
	if exp := time.Unix(b.Expires, 0); !time.Now().Before(exp) {
		return usageErr("the node in %s expired at %s and no longer serves; extend it with `node extend` and export a new bundle", label, exp.Format(time.RFC3339))
	}
	key := &keys.Key{Cert: b.Cert, Token: b.Token}
	if pin, perr := key.Pin(); perr != nil || pin != b.Pin {
		return usageErr("the pin in %s does not match its certificate", label)
	}
	if a, err := netip.ParseAddr(b.Address); err != nil || !a.Is4() {
		return usageErr("the address in %s is %q; router mode needs an IPv4 address for the node", label, b.Address)
	}
	return nil
}

// RouterUpCmd turns router mode on.
type RouterUpCmd struct {
	RouterTarget
	Duration string `arg:"" optional:"" help:"Auto-off after this long, e.g. 90m or 5h (default: the duration setting)."`
}

// Run starts router mode on the router and waits for it.
func (c *RouterUpCmd) Run(a *App) error {
	cfg, err := a.load(nil)
	if err != nil {
		return err
	}
	text := c.Duration
	if text == "" {
		text = cfg.Get("duration")
	}
	d, err := duration.Parse(text, false)
	if err != nil {
		return usageErr("%v", err)
	}
	ctx, cancel := ctxWithSignals()
	defer cancel()
	r := a.routerRemote(c.RouterTarget, cfg, a.Err)
	if _, err := r.Run(ctx, nil, fmt.Sprintf("%s _router up --for %s", rt.SatmuxBin, quoteArg(d.String()))); err != nil {
		return &exitError{backend.ExitBackend, fmt.Errorf("router up failed; the router was left as it was: %w", err)}
	}
	a.eventLog(cfg, "router up for "+d.String())
	a.printf("router mode is on for %s. Run `satmux-flight router off` to stop it earlier.", d)
	return nil
}

func quoteArg(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// RouterOffCmd turns router mode off.
type RouterOffCmd struct{ RouterTarget }

// Run removes the rules, then stops the services.
func (c *RouterOffCmd) Run(a *App) error {
	cfg, err := a.load(nil)
	if err != nil {
		return err
	}
	ctx, cancel := ctxWithSignals()
	defer cancel()
	r := a.routerRemote(c.RouterTarget, cfg, a.Err)
	if _, err := r.Run(ctx, nil, rt.SatmuxBin+" _router off"); err != nil {
		return &exitError{backend.ExitBackend, fmt.Errorf("router off failed: %w", err)}
	}
	a.eventLog(cfg, "router off")
	a.printf("router mode is off.")
	return nil
}

// RouterStatusCmd shows the router.
type RouterStatusCmd struct {
	RouterTarget
	JSON bool `help:"Print JSON on stdout."`
}

// Run asks the router for its status.
func (c *RouterStatusCmd) Run(a *App) error {
	cfg, err := a.load(nil)
	if err != nil {
		return err
	}
	ctx, cancel := ctxWithSignals()
	defer cancel()
	r := a.routerRemote(c.RouterTarget, cfg, nil)
	out, err := r.Run(ctx, nil, "if [ -x "+rt.SatmuxBin+" ]; then "+rt.SatmuxBin+" _router status; else echo '{\"installed\":false}'; fi")
	if err != nil {
		return &exitError{backend.ExitBackend, err}
	}
	var st rt.Status
	if err := json.Unmarshal([]byte(out), &st); err != nil {
		return fmt.Errorf("the router's status is not readable: %w", err)
	}
	if c.JSON {
		_, err := fmt.Fprint(a.Out, out)
		return err
	}
	fmt.Fprint(a.Out, renderRouterStatus(st, time.Now()))
	return nil
}

func renderRouterStatus(st rt.Status, now time.Time) string {
	var b strings.Builder
	yes := func(v bool, y, n string) string {
		if v {
			return y
		}
		return n
	}
	if !st.Installed {
		fmt.Fprintf(&b, "router mode: not installed\n")
		if st.Error != "" {
			fmt.Fprintf(&b, "  %s\n", st.Error)
		}
		return b.String()
	}
	fmt.Fprintf(&b, "router mode: %s\n", yes(st.Up, "ON", "off"))
	fmt.Fprintf(&b, "client:      %s", yes(st.Client, fmt.Sprintf("running, %d of %d carriers up", st.Carriers, st.Wanted), "stopped"))
	if st.Relay != "" {
		fmt.Fprintf(&b, " (relay %s)", st.Relay)
	}
	fmt.Fprintln(&b)
	fmt.Fprintf(&b, "sing-box:    %s\n", yes(st.Singbox, "running", "stopped"))
	fmt.Fprintf(&b, "rules:       %s", yes(st.Rules, "present", "none"))
	if st.Firewall != "" {
		fmt.Fprintf(&b, " (%s)", st.Firewall)
	}
	fmt.Fprintf(&b, "; DNS %s\n", yes(st.DNS, "points at sing-box", "is the router's own"))
	if st.Node != "" {
		fmt.Fprintf(&b, "node:        %s, bundle valid until %s\n", st.Node, time.Unix(st.Expires, 0).Format("2006-01-02 15:04"))
	}
	if st.Up && st.Deadline > 0 {
		left := time.Unix(st.Deadline, 0).Sub(now).Round(time.Minute)
		fmt.Fprintf(&b, "auto-off:    in %s (%s)\n", left, time.Unix(st.Deadline, 0).Format("15:04"))
	}
	fmt.Fprintf(&b, "version:     %s\n", st.Version)
	if (st.Rules || st.DNS) && !st.Up {
		fmt.Fprintln(&b, "warning: rules or DNS are changed but a service is not running; run `satmux-flight router off`")
	}
	if st.Error != "" {
		fmt.Fprintf(&b, "problem: %s\n", st.Error)
	}
	return b.String()
}

// RouterDoctorCmd checks the router.
type RouterDoctorCmd struct {
	RouterTarget
	JSON bool `help:"Print JSON on stdout, for agents."`
}

// Run reaches the router, then lets it check itself. It exits 1 when a check failed.
func (c *RouterDoctorCmd) Run(a *App) error {
	cfg, err := a.load(nil)
	if err != nil {
		return err
	}
	ctx, cancel := ctxWithSignals()
	defer cancel()
	r := a.routerRemote(c.RouterTarget, cfg, nil)
	rep := doctor.Report{Version: a.Version}
	add := func(l doctor.Level, name, detail, fix string) {
		rep.Results = append(rep.Results, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix})
	}
	info, perr := rt.Probe(ctx, r)
	switch {
	case perr != nil:
		add(doctor.Fail, "router", perr.Error(), "check that `ssh "+r.Host+"` works without a password prompt, and that the Mac is on the router's Wi-Fi")
	default:
		add(doctor.OK, "router", fmt.Sprintf("%s, %s, %s", info.Release, info.Machine, info.Arch), "")
		if _, _, err := rt.SingboxPackage(info.Arch); err != nil {
			add(doctor.Fail, "sing-box package", err.Error(), "")
		}
		if _, err := rt.GoArch(info.Machine); err != nil {
			add(doctor.Warn, "satmux-flight build", err.Error(), "")
		}
		if info.Installed == "" {
			add(doctor.Fail, "router mode", "not installed on the router", "satmux-flight router install")
		} else {
			if strings.TrimPrefix(info.Installed, "v") != strings.TrimPrefix(a.Version, "v") {
				add(doctor.Warn, "version", "the router has "+info.Installed+" and this computer "+a.Version, "satmux-flight router install")
			}
			out, derr := r.Run(ctx, nil, rt.SatmuxBin+" _router doctor")
			var rs []doctor.Result
			if derr != nil {
				add(doctor.Fail, "router doctor", derr.Error(), "satmux-flight router install")
			} else if jerr := json.Unmarshal([]byte(out), &rs); jerr != nil {
				add(doctor.Fail, "router doctor", "unreadable answer: "+jerr.Error(), "satmux-flight router install")
			} else {
				rep.Results = append(rep.Results, rs...)
			}
		}
	}
	if c.JSON {
		if err := rep.JSON(a.Out); err != nil {
			return err
		}
	} else {
		rep.Text(a.Out)
	}
	if f, _ := rep.Counts(); f > 0 {
		return &exitError{1, errors.New("")}
	}
	return nil
}

// RouterUninstallCmd removes router mode.
type RouterUninstallCmd struct{ RouterTarget }

// Run turns router mode off and deletes what install added.
func (c *RouterUninstallCmd) Run(a *App) error {
	cfg, err := a.load(nil)
	if err != nil {
		return err
	}
	ctx, cancel := ctxWithSignals()
	defer cancel()
	r := a.routerRemote(c.RouterTarget, cfg, nil)
	if err := rt.Uninstall(ctx, r, func(f string, v ...any) { a.say(cfg, f, v...) }); err != nil {
		return &exitError{backend.ExitBackend, err}
	}
	a.say(cfg, "router mode is removed from %s.", r.Host)
	return nil
}

// RouterDeviceCmd is what the Mac runs on the router, over ssh. It is not meant to be typed.
type RouterDeviceCmd struct {
	Up     deviceUpCmd     `cmd:""`
	Off    deviceOffCmd    `cmd:""`
	Status deviceStatusCmd `cmd:""`
	Doctor deviceDoctorCmd `cmd:""`
	Timer  deviceTimerCmd  `cmd:""`
}

func (a *App) device() *rt.Device {
	return rt.NewDevice(func(f string, v ...any) { fmt.Fprintf(a.Err, f+"\n", v...) })
}

type deviceUpCmd struct {
	For string `default:"5h"`
}

func (c *deviceUpCmd) Run(a *App) error {
	d, err := duration.Parse(c.For, false)
	if err != nil {
		return usageErr("%v", err)
	}
	ctx, cancel := ctxWithSignals()
	defer cancel()
	return a.device().Up(ctx, d)
}

type deviceOffCmd struct {
	FromTimer bool `name:"from-timer"`
}

func (c *deviceOffCmd) Run(a *App) error {
	ctx, cancel := ctxWithSignals()
	defer cancel()
	if err := a.device().Off(ctx, c.FromTimer); err != nil {
		return err
	}
	return nil
}

type deviceStatusCmd struct{}

func (deviceStatusCmd) Run(a *App) error {
	ctx, cancel := ctxWithSignals()
	defer cancel()
	return json.NewEncoder(a.Out).Encode(a.device().Status(ctx, a.Version))
}

type deviceDoctorCmd struct{}

func (deviceDoctorCmd) Run(a *App) error {
	ctx, cancel := ctxWithSignals()
	defer cancel()
	return json.NewEncoder(a.Out).Encode(a.device().Doctor(ctx, a.Version))
}

type deviceTimerCmd struct{}

func (deviceTimerCmd) Run(a *App) error {
	ctx, cancel := ctxWithSignals()
	defer cancel()
	return a.device().Timer(ctx)
}

// RunCmd is the client in the foreground, for a router or any Linux box that has the kept node's bundle. It is
// what the router's client service runs.
type RunCmd struct {
	Bundle   string `help:"The kept node's bundle, as written by node export." required:"" type:"existingfile"`
	Carriers int    `default:"4" help:"Parallel connections to the relay."`
	SOCKS    string `default:"127.0.0.1:1080" name:"socks" help:"SOCKS5 listen address."`
	HTTP     string `default:"127.0.0.1:8118" name:"http" help:"HTTP proxy and status listen address."`
}

// Run connects to the node in the bundle and serves until stopped. It records nothing on disk.
func (c *RunCmd) Run(a *App) error {
	b, err := fly.ReadBundle(c.Bundle)
	if err != nil {
		return usageErr("%v", err)
	}
	if c.Carriers < 1 || c.Carriers > 64 {
		return usageErr("--carriers is %d; use a number from 1 to 64", c.Carriers)
	}
	if exp := time.Unix(b.Expires, 0); !time.Now().Before(exp) {
		return usageErr("the node in %s expired at %s and no longer serves; extend it with `node extend` and export a new bundle", c.Bundle, exp.Format(time.RFC3339))
	}
	key := &keys.Key{Cert: b.Cert, Token: b.Token}
	if pin, perr := key.Pin(); perr != nil || pin != b.Pin {
		return usageErr("the bundle's pin does not match its certificate")
	}
	ep, err := key.Endpoint(relayAddr(b.Address, b.Port))
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	log := logger()
	log.Info("satmux-flight client", "node", b.App, "carriers", c.Carriers, "os", runtime.GOOS)
	return engine.RunClient(ctx, engine.ClientOptions{Endpoint: ep, Carriers: c.Carriers, HTTP: c.HTTP, SOCKS: c.SOCKS, Log: log})
}
