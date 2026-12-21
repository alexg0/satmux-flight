package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/client"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/duration"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/hiddify"
	"github.com/alexg0/satmux-flight/internal/keys"
	"github.com/alexg0/satmux-flight/internal/phone"
	"github.com/alexg0/satmux-flight/internal/route"
)

// UpCmd gets a relay, starts the client and routes the Mac.
type UpCmd struct {
	Duration string `arg:"" optional:"" help:"Turn everything off after this long, e.g. 90m, 5h, 2h30m (default from config: 5h)."`
	Env      bool   `help:"Start the client and print shell export lines; change no system settings. Default on Linux."`
	NoRoute  bool   `name:"no-route" help:"Start the client but leave this Mac's proxy, git and gh settings alone."`
	Carriers *int   `help:"Parallel connections to the relay."`
	Temp     bool   `help:"Make a throwaway node even when a kept node exists (see node keep)."`
}

// Run is the whole `up` sequence: login, node, client, test fetch, then routing.
func (u *UpCmd) Run(a *App) error {
	extra := map[string]string{}
	if u.Duration != "" {
		extra["duration"] = u.Duration
	}
	if u.Carriers != nil { // a given value is validated like config and env, never silently dropped
		extra["carriers"] = strconv.Itoa(*u.Carriers)
	}
	cfg, err := a.load(extra)
	if err != nil {
		return err
	}
	if err := refuseHiddifyBackend(cfg); err != nil {
		return err
	}
	dur, err := duration.Parse(cfg.Get("duration"), false)
	if err != nil {
		return usageErr("duration: %v", err)
	}
	be, err := a.buildBackend(cfg)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// The state lock comes first so a concurrent `node import` or `node keep` cannot swap the key between this
	// read and the node it is checked against.
	unlock, err := lockState(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	key, created, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		return fmt.Errorf("key file %s: %w", cfg.Paths.Key, err)
	}
	if created {
		a.say(cfg, "made a new relay key at %s (mode 0600)", cfg.Paths.Key)
	}
	if p, ok := be.(*backend.Plugin); ok {
		p.Secret = key.Encode() // the key may be new, so the sanitizer built from the key file could be empty
	}

	// The Hiddify app is a VPN the person switches on: nothing of this computer's settings is changed for it.
	routing := !u.Env && !u.NoRoute && macProxySettings && !appMode(cfg)
	var hid hiddify.Install
	if hiddifyClient(cfg) {
		// Found before anything is acquired, so a missing Hiddify never costs a node.
		if hid, err = locateHiddify(cfg); err != nil {
			return err
		}
	}
	pins := pinsOf(cfg)
	old, oldErr := readSessionStrict(cfg.Paths.State)
	if oldErr != nil {
		return usageErr("%v; %s", oldErr, unreadableHint(cfg))
	}
	// An existing auto-off deadline that cannot be read is an unknown value: it is neither replaced nor removed,
	// and nothing is acquired over it.
	prevDeadline, noDeadline := os.ReadFile(stPath(cfg, "deadline"))
	if noDeadline != nil && !errors.Is(noDeadline, os.ErrNotExist) {
		return usageErr("cannot read the auto-off deadline %s (%v); it was left alone and nothing was started. Repair or move that file, then run `satmux-flight up` again", stPath(cfg, "deadline"), noDeadline)
	}
	if old != nil && old.Keep && !sameTarget(old.Pins, pins) {
		return usageErr("a node on the %q backend is held for review and stays held after `satmux-flight off`; deal with it as that message says, then run `satmux-flight off --release` before starting one on %q", old.Pins["backend"], pins["backend"])
	}
	if old != nil && !sameTarget(old.Pins, pins) {
		return usageErr("a session on the %q backend is still recorded; run `satmux-flight off` before starting one on %q", old.Pins["backend"], pins["backend"])
	}
	// A client that is already running belongs to a working session: a failed attempt now must not tear it down.
	// It is looked for on the ports the old session used, not the ones requested now, and a changed port is
	// refused before anything is acquired or recorded.
	working := false
	if old != nil {
		working = daemonPIDAt(cfg, "127.0.0.1:"+old.Pins["http_port"]) != 0
		if working && (old.Pins["http_port"] != pins["http_port"] || old.Pins["socks_port"] != pins["socks_port"]) {
			return usageErr("a client is already running on ports %s and %s; run `satmux-flight off`, then `up` again to change them", old.Pins["http_port"], old.Pins["socks_port"])
		}
	}

	// gh's socket is served only when routing will point gh at it. Check gh's config before acquiring a node
	// so a symlinked or unusable config never deploys a node only to tear it down.
	routeGh := false
	ghSock := ""
	var ghNote string
	if routing && cfg.Bool("route.gh") {
		if working && old.Routed {
			r := router(cfg, a)
			if r.Active() {
				if r.SavedGh() {
					routeGh = true
					ghSock = ghSockPath()
				}
			} else if _, err := exec.LookPath("gh"); err == nil {
				routeGh = true
				ghSock = ghSockPath()
			}
		} else {
			chk := route.CheckGh()
			switch chk.Kind {
			case route.GhNotInstalled:
			case route.GhOK:
				routeGh = true
				ghSock = ghSockPath()
			case route.GhSymlinkCopy:
				routeGh = true
				ghSock = ghSockPath()
				ghNote = fmt.Sprintf("note: %s is a symbolic link to %s; replacing the link with a temporary copy and restoring it on off", chk.Path, chk.TargetPath)
			case route.GhSymlinkSkipped:
				ghNote = fmt.Sprintf("warning: skipping gh routing: %s is a symbolic link (%s); set route.gh = false to silence this", chk.Path, chk.Reason)
			case route.GhError:
				return backend.Errf(backend.ExitBackend, "use --no-route or run `satmux-flight config set route.gh false`", "%v", chk.Err)
			}
		}
	}
	// A computer that imported the kept node connects to it with the client part of that node's key and keeps
	// its own key for throwaway nodes; the client is started with whichever key the node it uses calls for.
	connectKey := key
	var keptClient *keys.Key
	if f, ok := be.(*fly.Fly); ok {
		if kc := f.KeptClientKey(); kc != "" {
			keptClient, _ = keys.Decode(kc)
		}
	}
	if keptClient != nil && working && keptFlySession(old) {
		connectKey = keptClient
	}
	identFor := func(addr string) string {
		parts := []string{addr, connectKey.Fingerprint(), httpAddr(cfg), socksAddr(cfg), cfg.Get("carriers"), ghSock}
		if hiddifyClient(cfg) {
			parts = append(parts, clientLabel(cfg))
		}
		return strings.Join(parts, "|")
	}
	const changedClient = "a client is already running with other settings (relay, key, ports or carriers); run `satmux-flight off`, then `up` again"
	// A working client is compared before the backend is touched: an SSH backend would otherwise replace the
	// live relay before the refusal.
	if working && strings.TrimSpace(readFile(stPath(cfg, "client.endpoint"))) != identFor(old.Addr) {
		return usageErr(changedClient)
	}
	// Which kind of node this start uses is settled before the backend is touched, so a refused switch never
	// creates or reaches a node.
	useTemp, err := upMode(u.Temp, working, old)
	if err != nil {
		return err
	}
	// Routing needs the client's ports proven to be its own, so a missing `lsof` is found before anything is acquired.
	if routing || working && old.Routed {
		if _, err := exec.LookPath("lsof"); err != nil {
			return backend.Errf(backend.ExitClient, "install lsof, or use --env or --no-route", "cannot confirm which program holds the proxy ports without lsof, so this Mac will not be routed")
		}
	}
	if coreMode(cfg) && !working {
		if err := corePortsFree(); err != nil {
			return err
		}
	}
	if err := a.ensureLogin(ctx, cfg, be); err != nil {
		return err
	}
	// The session is written before the node is acquired, so whatever the attempt acquires, `off` finds it.
	// A working session's record stays exactly as it was until the renewal has succeeded. A new one starts held
	// (Keep): until this attempt confirms making its node, or the start succeeds, no teardown may end a node,
	// so a failure at any later point, or a stop right here, leaves the hold in place. If it cannot be written,
	// nothing is acquired.
	if !working {
		if err := writeSession(cfg.Paths.State, &session{Pins: pins, Keep: true}); err != nil {
			return fmt.Errorf("cannot record the session, so nothing was started: %w", err)
		}
	}
	undo := &startUndo{a: a, cfg: cfg, be: be, pins: pins, working: working}
	rollback := undo.rollback
	if f, ok := be.(*fly.Fly); ok {
		// After a hold, an overdue scheduled delete is not run: the app is reused or left for review.
		f.KeepOverdue = old != nil && old.Keep
		f.Temp = useTemp
		// Every node gets the sing-box machine, whichever client is used, so either client works with any node.
		// The key is made here, under the state lock, and a start for Hiddify fails without the machine.
		pk, madePK, perr := phone.LoadOrCreate(phone.KeyFile(cfg.Paths.Key))
		if perr != nil {
			return fmt.Errorf("sing-box key: %w", perr)
		}
		if madePK {
			a.say(cfg, "made the sing-box key %s (mode 0600)", phone.KeyFile(cfg.Paths.Key))
		}
		f.PhoneKey, f.PhoneRequired = pk, hiddifyClient(cfg)
		if working && keptFlySession(old) {
			f.RenewKept = old.ID // a renewal never moves a running client to another node
		}
	}
	if ghNote != "" {
		a.say(cfg, "%s", ghNote)
	}
	a.say(cfg, "getting a relay node (%s)...", be.Name())
	ep, err := be.Up(ctx, key.Encode())
	if err != nil {
		// Even a usage or login error can follow an acquisition (a node created, then a later step refused),
		// so every failure takes the same undo; it leaves the session for `off` when the node cannot be ended.
		return rollback(err)
	}
	undo.acquired = ep.Created
	a.quietCollect(cfg, be) // after Up, so the node just made is the current one and is never a leftover
	if keptClient != nil && fly.KeptNameRE.MatchString(ep.ID) {
		connectKey = keptClient
	}
	addr := relayAddr(ep.Host, ep.Port)
	a.say(cfg, "node %s at %s", ep.ID, addr)
	_ = os.WriteFile(stPath(cfg, "endpoint"), []byte(fmt.Sprintf("%s %d %s\n", ep.Host, ep.Port, ep.ID)), 0o600)
	if !working {
		// Held until the start succeeds, unless this attempt confirmed making the node.
		if err := writeSession(cfg.Paths.State, &session{Pins: pins, Addr: addr, ID: ep.ID, Keep: !ep.Created}); err != nil {
			return rollback(fmt.Errorf("cannot record the session: %w", err))
		}
	}

	ident := identFor(addr)
	if daemonPID(cfg) != 0 && strings.TrimSpace(readFile(stPath(cfg, "client.endpoint"))) != ident {
		// Replacing a working, possibly routed, client could leave the Mac pointing at nothing if the new one
		// fails, so a changed setting needs an explicit `off` first.
		return rollback(usageErr(changedClient))
	}
	var profile []byte
	if hiddifyClient(cfg) {
		pk, perr := phone.Load(phone.KeyFile(cfg.Paths.Key))
		if perr != nil {
			return rollback(fmt.Errorf("sing-box key: %w", perr))
		}
		if profile, err = writeHiddifyFiles(cfg, ep.Host, pk); err != nil {
			return rollback(backend.Errf(backend.ExitClient, "", "could not write Hiddify's profile: %v", err))
		}
	}
	if daemonPID(cfg) == 0 {
		for _, p := range []string{httpAddr(cfg), socksAddr(cfg)} {
			if appMode(cfg) {
				break // nothing of ours listens in app mode
			}
			if l, err := net.Listen("tcp", p); err != nil {
				return rollback(backend.Errf(backend.ExitClient, "stop whatever uses it or change http_port/socks_port",
					"%s is already in use by another program, so the client could not start: %v", p, err))
			} else {
				l.Close()
			}
		}
		pid, err := a.spawn(cfg, "client.log", "_daemon", "--addr", addr,
			"--carriers", cfg.Get("carriers"), "--http", httpAddr(cfg), "--socks", socksAddr(cfg), "--gh-sock", ghSock)
		if err != nil {
			return rollback(backend.Errf(backend.ExitClient, "", "could not start the client: %v", err))
		}
		// Recorded here as well as by the daemon: waitReady must not see "no process" in the instant before
		// the daemon writes its own pid file.
		_ = writePIDFile(stPath(cfg, "client.pid"), pid)
		_ = os.WriteFile(stPath(cfg, "client.endpoint"), []byte(ident+"\n"), 0o600)
	}
	switch {
	case appMode(cfg):
		f, _ := be.(*fly.Fly)
		if err := a.connectApp(ctx, cfg, hid, f, ep.ID, profile); err != nil {
			return rollback(backend.Errf(backend.ExitClient, "nothing of this computer's settings was changed; press Connect in the Hiddify app and run `satmux-flight up` again, or use `--client satmux`",
				"Hiddify did not connect through the node: %v", err))
		}
	case coreMode(cfg):
		a.printf("waiting for Hiddify's core...")
		if err := waitCore(ctx, cfg, routing || working && old.Routed); err != nil {
			return rollback(backend.Errf(backend.ExitClient, "see "+stPath(cfg, "client.log")+" or run `satmux-flight doctor`; the Mac's settings were left unchanged",
				"Hiddify's core did not start: %v", err))
		}
		if err := testFetch(ctx, cfg); err != nil {
			return rollback(backend.Errf(backend.ExitClient, "the Mac's settings were left unchanged; run `satmux-flight doctor`",
				"test fetch through Hiddify's core failed: %v", err))
		}
	default:
		a.printf("waiting for carriers...")
		if err := waitReady(ctx, cfg, addr, cfg.Int("carriers"), routing || working && old.Routed); err != nil {
			return rollback(backend.Errf(backend.ExitClient, "see "+stPath(cfg, "client.log")+" or run `satmux-flight doctor`; the Mac's settings were left unchanged",
				"the client did not connect to %s: %v", addr, err))
		}
		if err := testFetch(ctx, cfg); err != nil {
			return rollback(backend.Errf(backend.ExitClient, "the Mac's settings were left unchanged; run `satmux-flight doctor`",
				"test fetch through the relay failed: %v", err))
		}
	}

	deadline := time.Now().Add(dur)
	if err := os.WriteFile(stPath(cfg, "deadline"), []byte(strconv.FormatInt(deadline.Unix(), 10)+"\n"), 0o600); err != nil {
		return rollback(err)
	}
	st, _ := fetchStatus(cfg)
	routedNow := false
	var services []string
	// What the session reports as done is said only after its record is written, so a failed write is never
	// preceded by a claim that the Mac is routed.
	announce := func() {}
	switch {
	case appMode(cfg):
		announce = func() {
			a.say(cfg, "Hiddify is connected through the node: every app on this computer goes through it, and none of this computer's settings was changed. Press Disconnect in Hiddify to stop; `satmux-flight off` asks for that")
		}
	case working && old.Routed:
		// The existing routing points at this same client and relay (the settings were compared before the
		// renewal), so it stays exactly as it is.
		announce = func() {
			a.say(cfg, "renewed; this Mac keeps going through the relay (%s)", carrierText(cfg, st))
		}
		routedNow, services = true, old.Services
	case u.Env || !macProxySettings:
		announce = func() {
			a.say(cfg, "client up (%s). Export lines on stdout; satmux-flight off stops it.", carrierText(cfg, st))
			printEnv(a, cfg)
		}
	case u.NoRoute:
		announce = func() {
			a.say(cfg, "client up (%s); this Mac's settings were left unchanged", carrierText(cfg, st))
		}
	default:
		opts := route.Options{
			System: cfg.Bool("route.system"), Git: cfg.Bool("route.git"), Gh: routeGh, Launchd: cfg.Bool("route.launchd"),
		}
		t := route.Target{HTTPAddr: httpAddr(cfg), SOCKSAddr: socksAddr(cfg), GhSocket: ghSock, RelayHost: ep.Host}
		if err := router(cfg, a).Enable(opts, t); err != nil {
			a.say(cfg, "routing failed; restoring: %v", err)
			// A renewal that fails keeps the deadline it had; a new session has none to keep.
			var derr error
			if working {
				derr = putDeadlineBack(cfg, prevDeadline, noDeadline == nil)
			}
			if rerr := router(cfg, a).Restore(); rerr != nil || derr != nil {
				// Settings are only partly back and the saved originals are kept: leave the client and node so
				// the Mac keeps working and `off` can finish the restore. A node this attempt did not confirm
				// making stays held, as the session already records.
				return backend.Errf(backend.ExitBackend, undoHint(rerr), "could not change this Mac's settings: %v%s", err, undoOutcome(rerr, derr))
			}
			return rollback(backend.Errf(backend.ExitBackend, "run `satmux-flight doctor`", "could not change this Mac's settings: %v", err))
		}
		routedNow = true
		if opts.System {
			services = router(cfg, a).SavedServices()
		}
		announce = func() {
			a.say(cfg, "satmux ON: this Mac now goes through the relay (%s)", carrierText(cfg, st))
		}
	}
	// Routed is recorded only now that the settings are really changed, so recovery never takes a proxy that
	// this session did not install.
	revertDeadline := func() error { return putDeadlineBack(cfg, prevDeadline, noDeadline == nil) }
	newRouting := routedNow && !(working && old.Routed)
	if err := a.recordStart(cfg, working, newRouting, &session{Pins: pins, Addr: addr, ID: ep.ID, Routed: routedNow, Services: services}, announce, revertDeadline, rollback); err != nil {
		return err
	}
	a.say(cfg, "auto-off at %s (%s from now); stop early: satmux-flight off", deadline.Format("2006-01-02 15:04 MST"), dur.Round(time.Second))
	return nil
}

// carrierText says how the client is doing in the words of whichever client it is.
func carrierText(cfg *config.Config, st client.Status) string {
	if coreMode(cfg) {
		return "Hiddify's core on " + httpAddr(cfg)
	}
	return fmt.Sprintf("%d/%d carriers", st.CarriersUp, len(st.Carriers))
}

// upMode says whether this start uses a throwaway node. A renewal stays on the node the running client uses,
// kept or temporary; asking for the other kind while the client runs is refused until `off`.
func upMode(temp, working bool, old *session) (bool, error) {
	if !working {
		return temp, nil
	}
	kept := keptFlySession(old)
	if temp && kept {
		return false, usageErr("the client is running against the kept node %s; run `satmux-flight off`, then `up --temp`", old.ID)
	}
	return temp || !kept, nil
}

// startUndo undoes one attempt of `up` after a failure. It never touches a session that was already working, and
// it ends a node only when this very attempt confirmed making it: one it merely found, or one whose creation is
// uncertain, stays for the person to review and end with the backend's own tools.
type startUndo struct {
	a        *App
	cfg      *config.Config
	be       backend.Backend
	pins     map[string]string
	working  bool
	acquired bool
}

func (u *startUndo) rollback(cause error) error {
	a, cfg := u.a, u.cfg
	var berr *backend.Error
	if errors.As(cause, &berr) && berr.Acquired {
		u.acquired = true
	}
	if u.working || (berr != nil && berr.Untouched) { // an existing node left as it was is not ours to undo
		return cause
	}
	if cur, err := readSessionStrict(cfg.Paths.State); u.acquired && !(err == nil && cur != nil && !cur.Keep) {
		// A node this attempt made is ours to end, so teardown may end it if this rollback cannot. A record that
		// already says so is not rewritten: the cleanup must not depend on a write that may be what failed.
		if err := writeSession(cfg.Paths.State, &session{Pins: u.pins}); err != nil {
			a.say(cfg, "could not record that this attempt made its node (%v); it is kept for review. %s", err, a.reviewHint(cfg))
			return cause
		}
	}
	bg, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if c := backend.CodeOf(cause); c != backend.ExitUsage && c != backend.ExitLogin {
		a.say(cfg, "start failed; undoing it")
	}
	if err := router(cfg, a).Restore(); err != nil {
		a.say(cfg, "could not restore this Mac's settings (%v); run `satmux-flight off`", err)
		return cause
	}
	if err := stopDaemon(cfg); err != nil {
		a.say(cfg, "could not stop the client (%v); run `satmux-flight off`", err)
		return cause
	}
	if hiddifyClient(cfg) {
		removeHiddifyFiles(cfg)
	}
	if !u.acquired {
		for _, n := range []string{"deadline", "client.endpoint"} {
			_ = os.Remove(stPath(cfg, n))
		}
		a.say(cfg, "this attempt did not confirm making a new node, so any existing one was left running. %s", a.reviewHint(cfg))
		return cause
	}
	if _, err := u.be.Down(bg, 0); err != nil {
		a.say(cfg, "could not end the node (%v); run `satmux-flight off` to finish", err)
		return cause
	}
	for _, n := range []string{"deadline", "client.endpoint", "endpoint", "session.json"} {
		_ = os.Remove(stPath(cfg, n))
	}
	return cause
}

// recordStart writes the session of a start that succeeded, which lifts the hold, and only then announces it.
// A renewal already has a working record, which stands if it cannot be refreshed. A new session whose record
// cannot be written is undone like any failed start, so nothing stays routed or armed under a record that does
// not say so: the settings go back first, then the node is ended only if this attempt confirmed making it and
// kept for review otherwise.
func (a *App) recordStart(cfg *config.Config, working, newRouting bool, s *session, announce func(), revertDeadline func() error, rollback func(error) error) error {
	if err := writeSession(cfg.Paths.State, s); err != nil {
		if working && !newRouting {
			a.say(cfg, "the session record could not be refreshed (%v); the earlier record stands", err)
		} else if working {
			// The earlier record says this client was not routed, so a routing change that cannot be recorded is
			// undone, and the deadline goes back with it; the client itself keeps running.
			derr := revertDeadline()
			rerr := router(cfg, a).Restore()
			if rerr != nil || derr != nil {
				return backend.Errf(backend.ExitBackend, undoHint(rerr),
					"this renewal started routing but its session record could not be written (%v)%s", err, undoOutcome(rerr, derr))
			}
			return backend.Errf(backend.ExitBackend, "run `satmux-flight doctor`",
				"this renewal started routing but its session record could not be written (%v); routing was undone, the earlier deadline is back and the client keeps running", err)
		} else {
			cause := backend.Errf(backend.ExitBackend, "run `satmux-flight off` if anything above says it could not undo the start",
				"the relay is up but its session could not be recorded (%v), so the start is being undone", err)
			// One sequence undoes it: restore, stop the client, then end the node if this attempt made it.
			return rollback(cause)
		}
	}
	announce()
	return nil
}

// putDeadlineBack returns the auto-off deadline file to what it was before a renewal: its old bytes, or no file.
func putDeadlineBack(cfg *config.Config, prev []byte, had bool) error {
	if had {
		return os.WriteFile(stPath(cfg, "deadline"), prev, 0o600)
	}
	if err := os.Remove(stPath(cfg, "deadline")); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// undoHint says what to do after a failed renewal's undo: the saved settings are kept only when restoring them
// failed.
func undoHint(restoreErr error) string {
	if restoreErr != nil {
		return "run `satmux-flight off`; the client keeps running and the saved settings are kept for it"
	}
	return "the Mac's settings were restored and the client keeps running; repair the deadline file named above, or run `satmux-flight off`"
}

// undoOutcome says, for each part of a failed renewal's undo, whether it did not happen, so an error never
// claims a restore that failed.
func undoOutcome(restoreErr, deadlineErr error) string {
	var parts []string
	if restoreErr != nil {
		parts = append(parts, fmt.Sprintf("the Mac's settings could not be restored and are kept for `satmux-flight off` (%v)", restoreErr))
	}
	if deadlineErr != nil {
		parts = append(parts, fmt.Sprintf("the earlier auto-off deadline could not be put back (%v)", deadlineErr))
	}
	if len(parts) == 0 {
		return ""
	}
	return "; " + strings.Join(parts, "; ")
}

// relayAddr joins host and port so an IPv6 host gets its brackets and the client can dial it.
func relayAddr(host string, port int) string { return net.JoinHostPort(host, strconv.Itoa(port)) }

func readFile(p string) string { b, _ := os.ReadFile(p); return string(b) }

func printEnv(a *App, cfg *config.Config) {
	p := "http://" + httpAddr(cfg)
	noProxy := "localhost,127.0.0.1,::1,.local,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,100.64.0.0/10,.ts.net"
	for _, k := range []string{"HTTPS_PROXY", "HTTP_PROXY", "https_proxy", "http_proxy"} {
		fmt.Fprintf(a.Out, "export %s=%s\n", k, p)
	}
	fmt.Fprintf(a.Out, "export NO_PROXY=%s\nexport no_proxy=%s\n", noProxy, noProxy)
}

// ensureLogin checks the backend and, in a terminal, offers the login command. It never logs in unasked.
func (a *App) ensureLogin(ctx context.Context, cfg *config.Config, be backend.Backend) error {
	err := be.Check(ctx)
	if err == nil {
		return nil
	}
	if backend.CodeOf(err) != backend.ExitLogin {
		return err
	}
	li, ok := be.(interface{ LoginArgs() []string })
	if !ok || !isTTY(a.In) {
		fmt.Fprintf(a.Err, "%v\n", err)
		if ok {
			fmt.Fprintf(a.Err, "Log in, then run satmux-flight up again:  %s\n", strings.Join(li.LoginArgs(), " "))
		}
		return &exitError{backend.ExitLogin, errors.New("login needed")}
	}
	fmt.Fprintf(a.Err, "%v\nRun `%s` now? [y/N] ", err, strings.Join(li.LoginArgs(), " "))
	if !readYes(bufio.NewReader(a.In)) {
		return &exitError{backend.ExitLogin, errors.New("login needed")}
	}
	args := li.LoginArgs()
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = a.In, a.Err, a.Err
	if err := cmd.Run(); err != nil {
		return &exitError{backend.ExitLogin, fmt.Errorf("login did not finish: %w", err)}
	}
	return be.Check(ctx)
}

// waitReady waits until all carriers are up, or at least one after 45 s; it gives up after 90 s. The answering
// client must be the supervisor this `up` started and must report this relay, not whatever else holds the port.
//
// needOwned is set when the Mac is about to be routed through the client: then the listeners must be shown to
// belong to the client's own process, and a system that cannot list them is an error, not a pass.
func waitReady(ctx context.Context, cfg *config.Config, addr string, want int, needOwned bool) error {
	t0 := time.Now()
	for {
		if daemonPID(cfg) == 0 && time.Since(t0) > 3*time.Second { // ps may not yet show the new command line
			return errors.New("the client process exited")
		}
		owns, known := clientOwnsListeners(cfg)
		if st, err := fetchStatus(cfg); err == nil && st.Relay == addr && (owns || !known && !needOwned && procOwned(stPath(cfg, "client.child"), "_client", "--http "+httpAddr(cfg)) != 0) {
			if st.CarriersUp >= want || (st.CarriersUp >= 1 && time.Since(t0) >= 45*time.Second) {
				return nil
			}
		}
		if _, known := clientOwnsListeners(cfg); needOwned && !known && time.Since(t0) >= 5*time.Second {
			return errors.New("cannot confirm which program holds the proxy ports (lsof is missing); run with --env or --no-route")
		}
		if time.Since(t0) >= 90*time.Second {
			return errors.New("no carrier connected within 90 s")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// testFetch fetches a page through the client three times (a fresh node's address can take a few seconds to
// route) before the Mac is pointed at it.
func testFetch(ctx context.Context, cfg *config.Config) error {
	if appMode(cfg) {
		return fetchPage(ctx, nil) // the Hiddify app's VPN carries this program's own traffic, so no proxy is used
	}
	px, _ := url.Parse("http://" + httpAddr(cfg))
	return fetchPage(ctx, px)
}

// fetchPage gets the test page up to three times, through proxy or, when it is nil, directly.
func fetchPage(ctx context.Context, proxy *url.URL) error {
	target := os.Getenv("SATMUX_FLIGHT_TEST_URL")
	if target == "" {
		target = "https://example.com/"
	}
	hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(proxy)}}
	var last error
	for i := 0; i < 3; i++ {
		req, rerr := http.NewRequestWithContext(ctx, "GET", target, nil)
		if rerr != nil {
			return fmt.Errorf("test URL %q: %w", target, rerr)
		}
		resp, err := hc.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode < 400 {
				return nil
			}
			err = fmt.Errorf("status %s", resp.Status)
		}
		last = err
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(3 * time.Second):
		}
	}
	return last
}

// reviewHint says how to look at and end a node that a failed start left running, which differs by backend,
// and how to clear the hold once it has been dealt with. Only Fly nodes are listed by `nodes`, and that list
// never offers the verified current app for deletion.
func (a *App) reviewHint(cfg *config.Config) string {
	const release = " Then run `satmux-flight off --release` to clear this hold."
	switch b := cfg.Get("backend"); b {
	case "fly":
		// Only an app whose identity Fly confirms is named for deleting; a name alone never is.
		if be, err := a.buildBackend(cfg); err == nil {
			if f, ok := be.(*fly.Fly); ok && f.Current() != "" {
				ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				if nodes, err := f.Nodes(ctx); err == nil {
					for _, n := range nodes {
						if n.Current && !n.Unverified {
							return "The node is the Fly app " + n.App + ", which `nodes --delete` never offers. End it yourself with `fly apps destroy " + n.App + "`, or keep using it by running `satmux-flight up` again." + release
						}
					}
				}
				return "A Fly app is recorded here but its identity could not be confirmed, so this tool will not name it for deleting. Check `satmux-flight nodes` and your Fly account, and end what is yours with Fly's own tools." + release
			}
		}
		return "Review it with `satmux-flight nodes`; `nodes --delete` ends the leftovers you confirm, and releases an uncertain create when you confirm that too." + release
	case "ssh":
		return "The relay keeps running on " + cfg.Get("ssh.host") + " (directory " + cfg.Get("ssh.dir") + "); stop it there." + release
	case "manual":
		return "A manual relay is never started or stopped by satmux-flight; stop it where you run it." + release
	default:
		return "Review and end it with the " + b + " backend's own tools; satmux-flight will not end it for you." + release
	}
}
