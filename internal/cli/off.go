package cli

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/duration"
	"github.com/alexg0/satmux-flight/internal/route"
)

// OffCmd undoes `up`.
type OffCmd struct {
	Delay string `arg:"" optional:"" help:"Delete a throwaway node after this long (default from config delete_after: 30m); 0 deletes now. A kept node stays until its expiry."`
	Now   bool   `help:"Delete a throwaway node immediately."`
	// Release clears the hold a failed start leaves on a node it did not confirm making, once you have dealt with it.
	Release bool `help:"Clear the hold on a node a failed start kept for review, without ending it."`
}

// Run restores settings first, then stops the client, then schedules the node's delete.
func (o *OffCmd) Run(a *App) error {
	extra := map[string]string{}
	if o.Delay != "" {
		extra["delete_after"] = o.Delay
	}
	cfg, err := a.loadForCleanup(extra)
	if err != nil {
		return err
	}
	if o.Release {
		return a.release(cfg)
	}
	delay, err := duration.Parse(cfg.Get("delete_after"), true)
	if err != nil {
		return usageErr("delete_after: %v", err)
	}
	if o.Now {
		delay = 0
	}
	// With the Hiddify app, the node is not ended while Hiddify is still connected to it.
	if proceed, err := a.awaitDisconnect(context.Background(), cfg, nil); err != nil || !proceed {
		return err
	}
	if _, err = a.teardown(context.Background(), cfg, delay, "manual", stopDaemon, nil); err != nil {
		return err
	}
	if cfg.Get("backend") == "fly" && !a.degraded { // a config that failed to load falls back to defaults
		if be, berr := a.buildBackend(cfg); berr == nil {
			a.quietCollect(cfg, be)
		}
	}
	return nil
}

// teardown is the one shutdown sequence, shared by `off` and the supervisor's auto-off. It holds the state
// lock throughout and every step is safe to repeat, so a failure part-way is finished by running it again:
//
//  1. restore this Mac's settings, so it is never left pointing at a client that is about to stop;
//  2. stop the client;
//  3. end the node. This step uses the backend recorded in the session, and a backend that cannot be built
//     or reached never blocks steps 1 and 2.
//
// Session files are removed only after step 3 succeeds. guard, when set, is checked after the lock is held:
// it returns false if the shutdown is no longer wanted (an `up` renewed the session while this waited).
// ran reports whether a shutdown happened.
func (a *App) teardown(ctx context.Context, cfg *config.Config, delay time.Duration, reason string, stopClient func(*config.Config) error, guard func() bool) (ran bool, err error) {
	unlock, err := lockState(cfg)
	if err != nil {
		return false, err
	}
	defer unlock()
	if guard != nil && !guard() {
		return false, nil
	}
	// The recorded session is read under the lock, and the backend is rebuilt from it: a session that an
	// `up` replaced while this waited is the one that gets ended.
	sess, sessErr := readSessionStrict(cfg.Paths.State)
	degraded := false
	if fresh, err := a.loadForCleanup(nil); err == nil {
		cfg, degraded = fresh, a.degraded
	}
	r := router(cfg, a)
	hadSaved := r.Active()
	// Completion is recorded before the saved settings are removed, not after: a failed restore keeps the
	// saved settings, so a retry still has them, and no failure between the two steps can leave a routed
	// marker without them. Without saved settings the same record is made after the stale-proxy recovery.
	routed := sess != nil && sess.Routed
	wasRouted := routed // markRestored clears routed; the final message needs what the session was
	var services []string
	if routed {
		services = sess.Services
	}
	markRestored := func() error {
		if !routed {
			return nil
		}
		routed = false
		sess.Routed, sess.Services = false, nil
		if err := writeSession(cfg.Paths.State, sess); err != nil {
			return fmt.Errorf("could not record that the Mac's settings were restored: %w", err)
		}
		return nil
	}
	if hadSaved {
		if err := markRestored(); err != nil {
			return true, err
		}
	}
	if err := r.Restore(); err != nil {
		return true, backend.Errf(backend.ExitBackend, "the client was left running so the Mac keeps working; fix the error and run off again",
			"could not restore this Mac's settings: %v", err)
	}
	if sessErr != nil {
		// The ports and process records this session pinned are unknown, so settings that fall back to the
		// defaults could not tell this session's client from another; its records are kept as they are.
		restored := "this Mac's settings were not changed"
		if hadSaved {
			restored = "this Mac's settings were restored"
		}
		return true, backend.Errf(backend.ExitBackend, unreadableHint(cfg),
			"%s; %s. The client, its process records and the node were left alone", sessErr, restored)
	}
	if err := stopClient(cfg); err != nil {
		return true, backend.Errf(backend.ExitBackend, "run `satmux-flight off` again", "could not stop the client: %v", err)
	}
	if hiddifyClient(cfg) {
		removeHiddifyFiles(cfg) // the profile and the core's built configuration hold the key
	}
	// Recovery from a lost saved-settings file needs a recorded session that routed the Mac, so a proxy on
	// the same port that this tool never set is left alone. It also needs no client answering, and switches
	// off only the recorded services' settings that match what up installed, kind by kind.
	if runtime.GOOS == "darwin" && !hadSaved && routed && len(services) > 0 && daemonPID(cfg) == 0 {
		if _, err := fetchStatus(cfg); err != nil {
			n, cerr := route.ClearStale(proxyPorts(cfg), services)
			if cerr != nil {
				return true, backend.Errf(backend.ExitBackend, "run `satmux-flight off` again",
					"could not switch off the stale proxy settings: %v", cerr)
			}
			if n > 0 {
				// The originals were not saved, so nothing was restored: the settings are only switched off.
				a.say(cfg, "switched off %d proxy settings that pointed at this tool's client; the earlier values were not saved, so they were not restored", n)
			}
		}
	}
	if err := markRestored(); err != nil {
		return true, err
	}
	// "Restored" is claimed only when saved settings were put back; without them recovery only switched off.
	var done string // what has really happened so far; later errors report it, not an assurance
	switch {
	case hadSaved:
		done = "this Mac's settings were restored and the client stopped"
		a.say(cfg, "satmux OFF (%s): this Mac's settings restored, client stopped", reason)
	case wasRouted:
		done = "the client stopped; no saved settings were found, so none were restored"
		a.say(cfg, "satmux OFF (%s): client stopped; no saved settings were found, so none were restored", reason)
	default:
		done = "the client stopped; this tool had changed none of this Mac's settings"
		a.say(cfg, "satmux OFF (%s): client stopped; this tool had changed none of this Mac's settings", reason)
	}
	// A Fly session ends through the delayed-delete state even when nothing was recorded; any other backend
	// with no session has nothing of ours to end.
	if sess != nil && sess.Keep {
		// A failed start that did not confirm making this node left it for review; no teardown ends it.
		a.say(cfg, "the node was kept: this tool did not confirm making it. %s", a.reviewHint(cfg))
	} else if keptFlySession(sess) {
		// Ending a kept session leaves the node; running Down here would postpone or run an unrelated
		// temporary node's scheduled delete.
		a.say(cfg, "the kept node %s stays; `satmux-flight node drop` deletes it", sess.ID)
	} else if sess != nil || (!degraded && cfg.Get("backend") == "fly") {
		be, err := a.buildBackend(cfg)
		if err != nil {
			return true, fmt.Errorf("could not end the node (%s): %w", done, err)
		}
		msg, err := be.Down(ctx, delay)
		if err != nil {
			return true, fmt.Errorf("could not end the node (%s; run `satmux-flight off` again): %w", done, err)
		}
		a.say(cfg, "%s", msg)
	}
	if sess != nil && sess.Keep {
		// The hold outlives the teardown, so a second `off` cannot end the node either.
		sess.Daemon, sess.Client, sess.Deadline = nil, "", 0
		if err := writeSession(cfg.Paths.State, sess); err != nil {
			return true, fmt.Errorf("could not clear the stopped client from the held session: %w", err)
		}
		return true, nil
	}
	_ = os.Remove(sessionPath(cfg.Paths.State))
	return true, nil
}

// release clears the hold on a kept node. It never ends the node, and refuses while a client is still running.
func (a *App) release(cfg *config.Config) error {
	unlock, err := lockState(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	sess, serr := readSessionStrict(cfg.Paths.State)
	switch {
	case serr != nil:
		return backend.Errf(backend.ExitBackend, unreadableHint(cfg),
			"%v; nothing was released, so whether a node is held is unknown", serr)
	case sess == nil || !sess.Keep:
		a.say(cfg, "no node is being held")
		return nil
	case daemonPID(cfg) != 0 || sess.Daemon != nil || fileExists(stPath(cfg, "client.child")):
		return usageErr("a client is still running or its record remains; run `satmux-flight off` first")
	case sess.Routed || router(cfg, a).Active():
		return usageErr("this Mac's settings are still routed or saved; run `satmux-flight off` first, which restores them")
	}
	if err := os.Remove(sessionPath(cfg.Paths.State)); err != nil {
		return fmt.Errorf("could not clear the hold: %w", err)
	}
	a.say(cfg, "hold cleared; satmux-flight no longer treats that node as held")
	return nil
}

func proxyPorts(cfg *config.Config) []int {
	if coreMode(cfg) {
		return []int{cfg.Int("http_port")}
	}
	return []int{cfg.Int("http_port"), cfg.Int("socks_port")}
}

// unreadableHint says how to recover from a session record that cannot be read. The record holds the hold and
// the pins that tell this session's client and node from any other, so deleting it would let a retry fall back
// to defaults and act on whatever they match.
func unreadableHint(cfg *config.Config) string {
	return "keep " + sessionPath(cfg.Paths.State) + " as it is and repair it from a copy if you have one: while it is in place `satmux-flight off` cannot tell which client and node are this session's, so it ends none of them. `satmux-flight status` shows only that the record is unreadable and does not identify a target. If there is no copy, identify the client and the node yourself, stop them with their own tools, and move the file aside before starting again; once it is gone, `off` falls back to the defaults and may act on a different resource"
}
