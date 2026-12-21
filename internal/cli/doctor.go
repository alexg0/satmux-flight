package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/doctor"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/hiddify"
	"github.com/alexg0/satmux-flight/internal/netinfo"
	"github.com/alexg0/satmux-flight/internal/phone"
	"github.com/alexg0/satmux-flight/internal/route"
)

// DoctorCmd checks everything a flight depends on.
type DoctorCmd struct {
	JSON    bool `help:"Print JSON on stdout, for agents."`
	Report  bool `help:"Print a copy with IP addresses, app names, emails and keys removed, for an issue."`
	Offline bool `help:"Skip every check that needs the network."`
	Fix     bool `help:"Offer each safe fix and ask before running it."`
	Fetch   bool `help:"Also fetch a page through the running client."`
}

// Run exits 0 when nothing failed, 1 when a check failed.
func (d *DoctorCmd) Run(a *App) error {
	cfg, cfgErr := a.loadActive(nil)
	if cfg == nil {
		return cfgErr
	}
	rep := doctor.Report{Version: a.Version}
	add := func(l doctor.Level, name, detail, fix string, fixCmd ...string) {
		rep.Results = append(rep.Results, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix, FixCmd: fixCmd})
	}
	addRaw := func(l doctor.Level, name, detail, fix string, fixCmd ...string) {
		rep.Results = append(rep.Results, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix, FixCmd: fixCmd, Raw: true})
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()

	a.checkTools(cfg, add)
	a.checkConfig(cfg, cfgErr, add, addRaw)
	a.checkKeyFile(cfg, add)
	a.checkGhConfig(cfg, add, addRaw)

	be, berr := a.buildBackend(cfg)
	var login error
	if berr != nil {
		addRaw(doctor.Fail, "backend", berr.Error(), "satmux-flight config set backend fly")
	} else if d.Offline {
		add(doctor.Skip, "backend login/reachability", "skipped (--offline)", "")
	} else {
		login = be.Check(ctx)
		name := fmt.Sprintf("%s backend", be.Name())
		switch {
		case login == nil:
			add(doctor.OK, name, "ready", "")
		case backend.CodeOf(login) == backend.ExitLogin:
			fix := "log in as the backend's own instructions say; satmux-flight never logs in for you"
			var be2 *backend.Error
			if errors.As(login, &be2) && be2.Hint != "" {
				fix = be2.Hint
			}
			if li, ok := be.(interface{ LoginArgs() []string }); ok {
				fix = "run `" + strings.Join(li.LoginArgs(), " ") + "` yourself; satmux-flight never logs in for you"
			}
			addRaw(doctor.Fail, name, firstLine(login.Error()), fix)
		case backend.CodeOf(login) == backend.ExitNetwork:
			addRaw(doctor.Fail, name, firstLine(login.Error()), "check the Wi-Fi sign-in page below, and for a stale proxy with the proxies check")
		default:
			addRaw(doctor.Fail, name, login.Error(), "")
		}
	}

	var exit netinfo.Info
	if d.Offline {
		add(doctor.Skip, "Wi-Fi sign-in page and internet exit", "skipped (--offline)", "")
	} else {
		checkCaptive(add)
		if info, err := netinfo.Lookup(ctx); err != nil {
			addRaw(doctor.Warn, "internet exit", "lookup failed: "+err.Error(), "needed only for fly.region = auto; pin a region with `satmux-flight config set fly.region lhr`")
		} else {
			exit = info
			det := fmt.Sprintf("%s, %s, %s", info.Org, info.City, info.Country)
			if f, ok := be.(*fly.Fly); ok && info.HasLoc && cfg.Get("fly.region") == "auto" && login == nil {
				// The same candidates `up` picks from, so doctor never names a region up would not use.
				if cands := f.Candidates(ctx); len(cands) > 0 {
					det += " -> Fly region " + netinfo.Nearest(cands, info.Lat, info.Lon).Code
				} else {
					add(doctor.Fail, "Fly regions", "Fly's region list has none of the regions this tool provisions", "satmux-flight config set fly.region <code>")
				}
			}
			add(doctor.OK, "internet exit", det, "")
		}
	}
	_ = exit

	a.checkHiddify(cfg, d.Offline, add, addRaw)
	cs := a.checkClient(cfg, add)
	// The collector has its own time, so a long pass cannot use up the time the node checks need, and it runs
	// only on a config that loaded: a fallback to defaults could delete nodes sooner than the person set.
	if f, ok := be.(*fly.Fly); ok && berr == nil && cfgErr == nil && !d.Offline && login == nil {
		doctorCollect(f, addRaw)
	}
	a.checkNode(cfg, be, berr, login, d.Offline, d.Fetch, add, addRaw)
	a.checkProxies(cfg, cs, add)
	checkTailscale(add)
	if d.Fetch {
		checkFetch(ctx, cfg, cs, d.Offline, keptSessionUnusable(cfg, be), add, addRaw)
	}

	if d.Fix && d.Offline {
		fmt.Fprintln(a.Err, "--offline: no fixes were run, because a fix such as `off` may contact the backend; run them without --offline")
	} else if d.Fix {
		a.offerFixes(rep)
	}
	if d.Report {
		rep = rep.Shareable()
	}
	switch {
	case d.JSON:
		if err := rep.JSON(a.Out); err != nil {
			return err
		}
	default:
		rep.Text(a.Out)
		if f, w := rep.Counts(); f+w > 0 {
			fmt.Fprintln(a.Out, "--json for agents, --report to share, --fix to repair")
		}
	}
	if f, _ := rep.Counts(); f > 0 {
		return &exitError{1, nil}
	}
	return nil
}

func firstLine(s string) string { l, _, _ := strings.Cut(s, "\n"); return l }

func (a *App) checkTools(cfg *config.Config, add func(doctor.Level, string, string, string, ...string)) {
	add(doctor.OK, "satmux-flight", a.Version, "")
	if cfg.Get("backend") == "fly" {
		if p, err := exec.LookPath("fly"); err == nil {
			out, _ := exec.Command(p, "version").Output()
			v := firstLine(strings.TrimSpace(string(out)))
			if f := strings.Fields(v); len(f) >= 2 {
				v = f[0] + " " + f[1]
			}
			add(doctor.OK, "flyctl", v, "")
		} else if p, err := exec.LookPath("flyctl"); err == nil {
			add(doctor.OK, "flyctl", p, "")
		} else {
			add(doctor.Fail, "flyctl", "not installed", "brew install flyctl")
		}
	}
	for _, t := range []string{"git", "gh"} {
		if _, err := exec.LookPath(t); err != nil {
			add(doctor.Warn, t, "not installed: traffic from "+t+" will not be routed", "")
		}
	}
	if runtime.GOOS == "darwin" {
		if _, err := exec.LookPath("networksetup"); err != nil {
			add(doctor.Fail, "networksetup", "not found: cannot change the Mac's proxies", "")
		}
	}
}

type adder = func(doctor.Level, string, string, string, ...string)

func (a *App) checkConfig(cfg *config.Config, cfgErr error, add, addRaw adder) {
	switch {
	case cfgErr != nil:
		addRaw(doctor.Fail, "config", cfgErr.Error(), "fix the file, or move it aside to use the defaults: "+cfg.Paths.Config)
	case cfg.Source("backend") == config.SourceDefault && !fileExists(cfg.Paths.Config):
		add(doctor.OK, "config", "no config file: built-in defaults ("+cfg.Paths.Config+" is written only by `config init` or `config set`)", "")
	default:
		det := cfg.Paths.Config
		if len(cfg.Unknown) > 0 {
			add(doctor.Warn, "config", det+": unknown keys ignored: "+strings.Join(cfg.Unknown, ", "), "satmux-flight config show lists the valid keys")
			return
		}
		add(doctor.OK, "config", det, "")
	}
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func (a *App) checkKeyFile(cfg *config.Config, add adder) {
	fi, err := os.Stat(cfg.Paths.Key)
	if err != nil {
		add(doctor.OK, "key file", "not made yet; the first `up` creates it with mode 0600", "")
		return
	}
	if fi.Mode().Perm()&0o077 != 0 {
		add(doctor.Fail, "key file", fmt.Sprintf("%s has mode %04o; anyone on this Mac can read the relay key", cfg.Paths.Key, fi.Mode().Perm()),
			"chmod 600 "+cfg.Paths.Key, "chmod", "600", cfg.Paths.Key)
		return
	}
	add(doctor.OK, "key file", fmt.Sprintf("%s mode %04o", cfg.Paths.Key, fi.Mode().Perm()), "")
}

func (a *App) checkGhConfig(cfg *config.Config, add, addRaw adder) {
	if !cfg.Bool("route.gh") {
		return
	}
	chk := route.CheckGh()
	switch chk.Kind {
	case route.GhNotInstalled, route.GhOK:
		return
	case route.GhSymlinkCopy:
		add(doctor.Warn, "gh config",
			fmt.Sprintf("%s is a symbolic link to %s; `up` will temporarily replace the link with a copy (leaving the target untouched) and restore the link on `off`", chk.Path, chk.TargetPath),
			"run `satmux-flight config set route.gh false` if you do not want satmux-flight to replace the link")
	case route.GhSymlinkSkipped:
		detail := fmt.Sprintf("%s is a symbolic link (%s); `up` will skip gh routing", chk.Path, chk.Reason)
		if chk.TargetPath != "" {
			detail = fmt.Sprintf("%s is a symbolic link to %s (%s); `up` will skip gh routing", chk.Path, chk.TargetPath, chk.Reason)
		}
		add(doctor.Warn, "gh config", detail,
			"run `satmux-flight config set route.gh false` to silence this, or replace the link with a regular file to route gh")
	case route.GhError:
		fix := "run `satmux-flight config set route.gh false`"
		if chk.Path != "" {
			fix += ", or fix " + chk.Path
		}
		if chk.Raw {
			addRaw(doctor.Fail, "gh config", chk.Err.Error(), fix)
		} else {
			add(doctor.Fail, "gh config", chk.Err.Error(), fix)
		}
	}
}

// checkCaptive asks Apple's captive-portal test page directly (no proxy). Cabin Wi-Fi answers with its own
// sign-in page until you pass it.
func checkCaptive(add adder) {
	hc := &http.Client{Timeout: 8 * time.Second, Transport: &http.Transport{Proxy: nil}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	target := "http://captive.apple.com/hotspot-detect.html"
	if u := os.Getenv("SATMUX_FLIGHT_CAPTIVE_URL"); u != "" {
		target = u
	}
	resp, err := hc.Get(target)
	if err != nil {
		add(doctor.Warn, "Wi-Fi sign-in page", "no direct internet: "+shortErr(err), "connect to the Wi-Fi; if a proxy is stuck on, run `satmux-flight off`")
		return
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == 200 && strings.Contains(string(b), "Success") {
		add(doctor.OK, "Wi-Fi sign-in page", "passed (direct internet works)", "")
		return
	}
	add(doctor.Warn, "Wi-Fi sign-in page", "not passed: the network answered with its own page", "open http://captive.apple.com in a browser and sign in to the Wi-Fi")
}

func shortErr(err error) string {
	var ue *url.Error
	if e, ok := err.(*url.Error); ok {
		ue = e
		return ue.Err.Error()
	}
	return err.Error()
}

// keptSessionUnusable says why nothing may dial the active session's address: "expired" when the session runs
// on the recorded kept node past its expiry, "unknown" when its expiry cannot be known (its lifecycle record is
// missing, unreadable or for another app, or the session's kept node is not recorded here), and "" otherwise. A
// connection would wake a machine that is no longer used.
func keptSessionUnusable(cfg *config.Config, be backend.Backend) string {
	f, ok := be.(*fly.Fly)
	if !ok {
		return ""
	}
	sess := readSession(cfg.Paths.State)
	if !keptFlySession(sess) {
		return ""
	}
	k := f.Kept()
	switch {
	case k == nil || sess.ID != k.App || k.ExpiryUnknown() != nil:
		return "unknown"
	case k.Expired(time.Now()):
		return "expired"
	}
	return ""
}

// checkFetch fetches a page through the relay only where the client is confirmed as this session's.
func checkFetch(ctx context.Context, cfg *config.Config, cs clientState, offline bool, keptWhy string, add, addRaw adder) {
	switch {
	case offline:
		add(doctor.Skip, "test fetch", "skipped (--offline)", "")
	case keptWhy == "expired":
		add(doctor.Skip, "test fetch", "skipped: the kept node this session uses has expired, and a request would wake its machine", "")
	case keptWhy == "unknown":
		add(doctor.Skip, "test fetch", "skipped: when the kept node this session uses expires is unknown (its lifecycle record is missing or cannot be trusted), and a request could wake a machine that is no longer used", "satmux-flight nodes")
	case cs == clientUnverified:
		add(doctor.Skip, "test fetch", "skipped: "+unverifiedNote, "install lsof")
	case cs != clientUp:
		add(doctor.Fail, "test fetch", "the client is not running", "satmux-flight up")
	default:
		if err := testFetch(ctx, cfg); err != nil {
			addRaw(doctor.Fail, "test fetch", err.Error(), "run `satmux-flight status`; the relay may be down")
		} else {
			add(doctor.OK, "test fetch", "a page came back through the relay", "")
		}
	}
}

// clientState keeps an answer nobody can attribute (lsof missing) apart from both a client that is down and
// one confirmed as this session's.
type clientState int

const (
	clientDown clientState = iota
	clientUnverified
	clientUp
)

// checkClient reports whether the local client answers, and returns that.
func (a *App) checkClient(cfg *config.Config, add adder) clientState {
	if appMode(cfg) {
		// The Hiddify app is the client and is not this tool's process, so nothing local answers.
		if readSession(cfg.Paths.State) == nil {
			add(doctor.OK, "client", "Hiddify app mode: no session (start one with `satmux-flight up`)", "")
			return clientDown
		}
		add(doctor.OK, "client", "Hiddify app mode: connect and disconnect in the Hiddify app", "")
		return clientUp
	}
	st, err := fetchStatus(cfg)
	expected := daemonPID(cfg) != 0 || router(cfg, a).Active() || fileExists(stPath(cfg, "deadline"))
	if err != nil {
		if expected {
			add(doctor.Fail, "client", "expected to be running but does not answer on "+httpAddr(cfg), "satmux-flight up   (or satmux-flight off to stop cleanly)")
		} else {
			add(doctor.OK, "client", "not running (start it with `satmux-flight up`)", "")
		}
		return clientDown
	}
	if owns, known := clientOwnsListeners(cfg); known && !owns {
		add(doctor.Fail, "client", "something answers on "+httpAddr(cfg)+" but this tool's client does not hold the proxy ports", "satmux-flight off, then stop whatever uses the ports")
		return clientDown
	} else if !known {
		add(doctor.Warn, "client", fmt.Sprintf("%d/%d carriers reported on %s, but %s", st.CarriersUp, len(st.Carriers), httpAddr(cfg), unverifiedNote), "install lsof")
		return clientUnverified // nothing is fetched through a program that may not be this session's client
	}
	lvl := doctor.OK
	fix := ""
	if st.CarriersUp < len(st.Carriers) {
		lvl, fix = doctor.Warn, "carriers reconnect by themselves; if this stays, run `satmux-flight up` again"
	}
	add(lvl, "client", fmt.Sprintf("%d/%d carriers up to %s", st.CarriersUp, len(st.Carriers), st.Relay), fix)
	return clientUp
}

// doctorCollect runs the leftover collector and reports what it deleted, what it left alone and when it last ran.
func doctorCollect(f *fly.Fly, addRaw adder) {
	rep, err := collectLeftovers(f, 0)
	if err != nil {
		addRaw(doctor.Warn, "leftover collector", "could not run, so no leftover node was deleted: "+err.Error(), "")
		return
	}
	detail := f.SweepSummary()
	if len(rep.Deleted) > 0 {
		detail = "deleted " + strings.Join(rep.Deleted, ", ") + " just now; " + detail
	}
	if len(rep.Left) > 0 {
		detail += "; left alone: " + strings.Join(rep.Left, "; ")
	}
	addRaw(doctor.OK, "leftover collector", detail, "")
}

func (a *App) checkNode(cfg *config.Config, be backend.Backend, berr, login error, offline, probe bool, add, addRaw adder) {
	if berr != nil || offline || login != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	// A Fly list is read once and shared; the temporary node's status, the leftovers and the kept node each
	// report on their own, so one failing read hides none of the others.
	f, isFly := be.(*fly.Fly)
	var rows [][2]string
	var rowsErr error
	read := false
	rowsOf := func(ctx context.Context) ([][2]string, error) {
		if !read {
			rows, rowsErr = f.Apps(ctx)
			read = true
		}
		return rows, rowsErr
	}
	var st string
	var err error
	if isFly {
		st, err = f.StatusFrom(ctx, rowsOf)
	} else {
		st, err = be.Status(ctx)
	}
	if err != nil {
		addRaw(doctor.Warn, "node", err.Error(), "")
		if !isFly {
			return
		}
	} else {
		addRaw(doctor.OK, "node", strings.ReplaceAll(st, "\n", "; "), "")
	}
	// Dialing the relay port wakes a stopped Fly machine, so it runs only when asked for (--fetch) and only
	// for the session whose client is running against that very address; a failed attempt leaves an address
	// behind that nothing uses.
	if sess := readSession(cfg.Paths.State); probe && keptSessionUnusable(cfg, be) == "" && sess != nil && sess.Addr != "" && daemonPID(cfg) != 0 &&
		strings.HasPrefix(strings.TrimSpace(readFile(stPath(cfg, "client.endpoint"))), sess.Addr+"|") {
		c, err := net.DialTimeout("tcp", sess.Addr, 6*time.Second)
		if err != nil {
			add(doctor.Warn, "relay port", sess.Addr+" does not answer (a stopped Fly machine wakes on the first connection)", "satmux-flight up")
		} else {
			c.Close()
			add(doctor.OK, "relay port", sess.Addr+" open", "")
		}
	}
	if isFly {
		r, rerr := rowsOf(ctx)
		if rerr != nil {
			if err == nil { // the status line did not show the failure
				addRaw(doctor.Warn, "nodes", "could not list the satmux apps on Fly: "+rerr.Error(), "")
			}
			return
		}
		// The kept node's reads get their own time, so a slow temporary node cannot use up the time they need.
		var keptCancel context.CancelFunc
		ctx, keptCancel = context.WithTimeout(context.Background(), 70*time.Second)
		defer keptCancel()
		nodes, kept := f.OverviewFrom(r)
		left := 0
		for _, n := range nodes {
			if n.Leftover {
				left++
			}
		}
		if left > 0 {
			add(doctor.Warn, "leftover nodes", fmt.Sprintf("%d old satmux node(s) on Fly; a forgotten node costs up to about $4 a month", left), "satmux-flight nodes --delete")
		}
		a.checkKept(ctx, f, kept, add, addRaw)
	}
}

func (a *App) checkProxies(cfg *config.Config, cs clientState, add adder) {
	if runtime.GOOS != "darwin" {
		return
	}
	local, err := route.LocalProxies(proxyPorts(cfg))
	if err != nil {
		// Unknown is not off: a service that could not be read may still have a proxy on it.
		add(doctor.Warn, "Mac proxies", "could not read every service's settings, so proxies may be on that are not listed: "+err.Error(), "run `satmux-flight doctor` again")
		if len(local) == 0 {
			return
		}
	}
	eligible, eligErr := route.LocalProxiesFor(proxyPorts(cfg), append([]string{}, recordedServices(cfg)...))
	switch {
	case len(local) == 0:
		add(doctor.OK, "Mac proxies", "off on all services", "")
	case cs == clientUp:
		add(doctor.OK, "Mac proxies", "on, pointing at the running client", "")
	case cs == clientUnverified:
		add(doctor.Warn, "Mac proxies", "on, and something answers on the client port that could not be confirmed as this tool's client, so no teardown is suggested ("+strings.Join(local, "; ")+")", "install lsof")
	case eligErr != nil && len(eligible) == 0:
		// A failed read is not a confirmed "leave it alone": say it could not be checked.
		add(doctor.Warn, "Mac proxies", "a proxy on this tool's client port is set, and whether it can be cleaned up could not be checked: "+eligErr.Error(), "run `satmux-flight off` again")
	case len(eligible) > 0:
		add(doctor.Fail, "Mac proxies", "a proxy points at this tool's client port but no client answers: all traffic is blocked ("+strings.Join(eligible, "; ")+")",
			"satmux-flight off", a.Self, "off", "--now")
	default:
		add(doctor.Warn, "Mac proxies", "a proxy on this tool's client port is set, but no session of this tool recorded setting it, so nothing will be changed ("+strings.Join(local, "; ")+")", "")
	}
}

func checkTailscale(add adder) {
	bin, err := exec.LookPath("tailscale")
	if err != nil {
		if p := "/Applications/Tailscale.app/Contents/MacOS/Tailscale"; fileExists(p) {
			bin = p
		} else {
			return
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, bin, "status", "--json").Output()
	if err != nil {
		return
	}
	var st struct{ BackendState string }
	if json.Unmarshal(out, &st) == nil && st.BackendState == "Running" {
		add(doctor.Warn, "Tailscale", "on: UDP VPNs slow the relay; pause it in flight", "tailscale down")
	}
}

// offerFixes runs each safe fix after the user says yes.
func (a *App) offerFixes(rep doctor.Report) {
	in := bufio.NewReader(a.In)
	for _, r := range rep.Results {
		if len(r.FixCmd) == 0 || r.Level == doctor.OK {
			continue
		}
		fmt.Fprintf(a.Err, "%s: run `%s`? [y/N] ", r.Name, strings.Join(r.FixCmd, " "))
		ans, _ := in.ReadString('\n')
		if s := strings.ToLower(strings.TrimSpace(ans)); s != "y" && s != "yes" {
			continue
		}
		cmd := exec.Command(r.FixCmd[0], r.FixCmd[1:]...)
		cmd.Stdout, cmd.Stderr = a.Err, a.Err
		if err := cmd.Run(); err != nil {
			fmt.Fprintf(a.Err, "fix failed: %v\n", err)
		}
	}
}

// checkKept reports the kept node, whether its port answers, and what it costs idle. Dialing the port wakes a
// stopped machine for a few seconds, which is the point: it shows the node answers a first connection.
// probeKept dials the kept node's relay port; tests point it at a stand-in listener, since the real port is fixed.
var probeKept = fly.ProbeKept

func (a *App) checkKept(ctx context.Context, f *fly.Fly, st fly.KeptState, add, addRaw adder) {
	for _, o := range st.Others {
		add(doctor.Warn, "kept node elsewhere", o+" is in this Fly account but was not made by this computer; the computer that made it deletes it at its expiry, any computer a day after its deadline, and `satmux-flight node drop` here deletes it now", "satmux-flight node import <bundle>")
	}
	k := st.Recorded
	if k == nil {
		return
	}
	switch {
	case st.Unverified:
		addRaw(doctor.Warn, "kept node", k.App+" is listed on Fly but its id cannot be verified", "satmux-flight nodes")
		return
	case st.Replaced:
		addRaw(doctor.Warn, "kept node", k.App+" is recorded here, but the app with that name in this account is a different one", "satmux-flight node drop --forget")
		return
	case !st.OnFly:
		addRaw(doctor.Warn, "kept node", k.App+" is recorded here but not in this login's list; a different login can hide an app that still bills", "satmux-flight node drop --forget")
		return
	}
	if uerr := k.ExpiryUnknown(); uerr != nil {
		fix := "satmux-flight node drop --forget"
		if k.Damaged == nil {
			fix = "satmux-flight node keep"
		}
		addRaw(doctor.Warn, "kept node", fmt.Sprintf("%s has an expiry that cannot be trusted, so it is not used or probed: %v", k.App, uerr), fix)
		return
	}
	if k.Expired(time.Now()) {
		// An expired node is not used, and asking its port would wake a machine that is about to be deleted.
		fix := "satmux-flight node import <fresh bundle>"
		if k.Maker {
			fix = "satmux-flight node extend"
		}
		addRaw(doctor.Warn, "kept node", fmt.Sprintf("%s EXPIRED at %s and is no longer used; its machine is %s; %s", k.App, expiryText(k.Expires), f.KeptMachine(ctx, k.App), fly.KeptIdleCost), fix)
		return
	}
	state, img := f.KeptMachineAndImage(ctx, k.App)
	addRaw(doctor.OK, "kept node", fmt.Sprintf("%s %s port %d, machine %s; %s; expires %s", k.App, k.Host, k.Port, state, fly.KeptIdleCost, expiryText(k.Expires)), "")
	if img != "" {
		if note := f.RelayVersionNote(img); note != "" {
			fix := "satmux-flight node update, on the computer that made the node"
			if k.Maker {
				fix = "satmux-flight node update"
			}
			addRaw(doctor.Warn, "kept node relay", fmt.Sprintf("%s runs %s; %s", k.App, img, note), fix)
		} else {
			addRaw(doctor.OK, "kept node relay", img, "")
		}
	}
	pctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	if err := probeKept(pctx, *k, 25*time.Second); err != nil {
		if ctx.Err() != nil { // the time ran out before the node was asked: that is not a closed port
			addRaw(doctor.Warn, "kept node port", "not tested: the time for this check ran out before the port was tried", "satmux-flight doctor")
			return
		}
		addRaw(doctor.Warn, "kept node port", fmt.Sprintf("%s does not answer (%v)", relayAddr(k.Host, k.Port), err), "satmux-flight up")
	} else {
		addRaw(doctor.OK, "kept node port", relayAddr(k.Host, k.Port)+" answers", "")
	}
	if f.PhoneRecorded() != "" {
		pk := *k
		pk.Port = phone.Port
		if err := probeKept(pctx, pk, 25*time.Second); err != nil {
			addRaw(doctor.Warn, "phone server port", fmt.Sprintf("%s does not answer (%v)", relayAddr(pk.Host, pk.Port), err), "satmux-flight phone status")
		} else {
			addRaw(doctor.OK, "phone server port", relayAddr(pk.Host, pk.Port)+" answers", "")
		}
	}
}

// checkHiddify reports the client setting, the Hiddify that is installed and, for a session, the node's port
// 8444, which is what Hiddify connects to. Dialing it wakes a stopped machine, so it runs only with a session
// and not with --offline.
func (a *App) checkHiddify(cfg *config.Config, offline bool, add, addRaw adder) {
	if !hiddifyClient(cfg) {
		add(doctor.OK, "client setting", "satmux (set client = hiddify, or use --client hiddify, to use Hiddify)", "")
		return
	}
	if err := refuseHiddifyBackend(cfg); err != nil {
		addRaw(doctor.Fail, "client setting", err.Error(), "satmux-flight config set backend fly")
		return
	}
	add(doctor.OK, "client setting", clientLabel(cfg), "")
	in, err := hiddify.Locate(hiddifyEnv(), cfg.Get("hiddify.mode"), cfg.Get("hiddify.path"))
	if err != nil {
		addRaw(doctor.Fail, "Hiddify", err.Error(), "install Hiddify (https://github.com/hiddify/hiddify-app/releases), or `satmux-flight config set client satmux`")
		return
	}
	addRaw(doctor.OK, "Hiddify", fmt.Sprintf("version %s (app %s, core %s)", in.Version, orNone(in.App), orNone(in.Core)), "")
	if coreMode(cfg) {
		if daemonPID(cfg) == 0 {
			if err := corePortsFree(); err != nil {
				addRaw(doctor.Warn, "Hiddify core ports", err.Error(), "")
			}
		}
	}
	sess := readSession(cfg.Paths.State)
	if appMode(cfg) && sess != nil {
		// The node outlives its auto-off while Hiddify is connected, because ending it would cut this computer off.
		if dl := readInt(stPath(cfg, "deadline")); dl > 0 && time.Now().Unix() >= dl {
			addRaw(doctor.Warn, "node kept for Hiddify", "the auto-off time has passed but the node is kept while Hiddify is connected to it (about 14 cents a day for the machine and address)", "press Disconnect in the Hiddify app")
		}
	}
	if offline || sess == nil || sess.Addr == "" {
		return
	}
	host, _, err := net.SplitHostPort(sess.Addr)
	if err != nil {
		return
	}
	srv := relayAddr(host, phone.Port)
	c, derr := net.DialTimeout("tcp", srv, serverDialTimeout)
	if derr != nil {
		addRaw(doctor.Warn, "sing-box port", fmt.Sprintf("%s does not answer (%v); a stopped Fly machine wakes on the first connection", srv, derr), "satmux-flight up")
		return
	}
	c.Close()
	addRaw(doctor.OK, "sing-box port", srv+" answers", "")
}

func orNone(s string) string {
	if s == "" {
		return "not found"
	}
	return s
}
