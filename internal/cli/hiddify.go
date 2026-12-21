package cli

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/hiddify"
	"github.com/alexg0/satmux-flight/internal/phone"
)

// hiddifyEnv is the computer Hiddify is looked for on; a test replaces it.
var hiddifyEnv = func() hiddify.Env { return hiddify.OS(runtime.GOOS) }

// hiddifyClient is true when Hiddify, not the satmux client, carries this computer's traffic.
func hiddifyClient(cfg *config.Config) bool { return cfg.Get("client") == "hiddify" }

// appMode is client = hiddify with the Hiddify app: nothing of this tool listens locally, and the person
// connects and disconnects in Hiddify.
func appMode(cfg *config.Config) bool {
	return hiddifyClient(cfg) && cfg.Get("hiddify.mode") == hiddify.ModeApp
}

// coreMode is client = hiddify with Hiddify's own core, which this tool starts and stops where it would run the
// satmux client.
func coreMode(cfg *config.Config) bool {
	return hiddifyClient(cfg) && cfg.Get("hiddify.mode") == hiddify.ModeCore
}

// clientLabel names the client for status and doctor.
func clientLabel(cfg *config.Config) string {
	if !hiddifyClient(cfg) {
		return "satmux"
	}
	return "hiddify (" + cfg.Get("hiddify.mode") + " mode)"
}

func hiddifyDir(cfg *config.Config) string { return stPath(cfg, "hiddify") }

// childMarkers are what a client process's command line must hold, whichever client it is.
func childMarkers(cfg *config.Config) []string {
	if coreMode(cfg) {
		return hiddify.CoreMarkers(cfg.Int("http_port"))
	}
	return []string{"_client", "--http " + httpAddr(cfg)}
}

// refuseHiddifyBackend says why a backend other than fly cannot serve Hiddify: only fly nodes run the sing-box
// machine that Hiddify connects to.
func refuseHiddifyBackend(cfg *config.Config) error {
	if hiddifyClient(cfg) && cfg.Get("backend") != "fly" {
		return usageErr("client = hiddify needs the fly backend: the %q backend runs no sing-box server for Hiddify to connect to. Use `--client satmux`, or `--backend fly`", cfg.Get("backend"))
	}
	return nil
}

// locateHiddify finds the Hiddify the mode needs.
func locateHiddify(cfg *config.Config) (hiddify.Install, error) {
	in, err := hiddify.Locate(hiddifyEnv(), cfg.Get("hiddify.mode"), cfg.Get("hiddify.path"))
	if err != nil {
		return in, backend.Errf(backend.ExitUsage, "Hiddify is GPL-3.0 and is never bundled; install it, or use `--client satmux`", "%v", err)
	}
	return in, nil
}

// writeHiddifyFiles makes the profile Hiddify connects with, and for core mode the settings its core reads,
// in a folder only this user can enter. The profile holds the key, so every file is 0600.
func writeHiddifyFiles(cfg *config.Config, host, key string) (profile []byte, err error) {
	profile, err = phone.Profile(host, key)
	if err != nil {
		return nil, err
	}
	dir := hiddifyDir(cfg)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, err
	}
	if err := writeSecret(filepath.Join(dir, "profile.json"), profile); err != nil {
		return nil, err
	}
	if coreMode(cfg) {
		secret, err := hiddify.NewSecret()
		if err != nil {
			return nil, err
		}
		settings, err := hiddify.Settings(cfg.Int("http_port"), secret)
		if err != nil {
			return nil, err
		}
		if err := writeSecret(filepath.Join(dir, "settings.json"), settings); err != nil {
			return nil, err
		}
	}
	return profile, nil
}

// writeSecret writes a file readable by this user alone, replacing any earlier one.
func writeSecret(path string, b []byte) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// removeHiddifyFiles deletes the profile, settings and everything the core wrote beside them: the core keeps
// its built configuration, key included, in its working folder.
func removeHiddifyFiles(cfg *config.Config) { _ = os.RemoveAll(hiddifyDir(cfg)) }

// corePortsFree refuses a start that Hiddify's core could not make: its control ports are fixed, and the Hiddify
// app, or another core, may hold them.
func corePortsFree() error {
	for _, p := range hiddify.CorePorts {
		l, err := net.Listen("tcp", "127.0.0.1:"+strconv.Itoa(p))
		if err != nil {
			return backend.Errf(backend.ExitClient, "quit the Hiddify app (and any other Hiddify core), or use `--client satmux`",
				"Hiddify's core needs port %d, which another program holds, so it could not start: %v", p, err)
		}
		l.Close()
	}
	return nil
}

// waitCore waits for Hiddify's core to hold the local proxy port as this session's own process.
func waitCore(ctx context.Context, cfg *config.Config, needOwned bool) error {
	t0 := time.Now()
	for {
		if daemonPID(cfg) == 0 && time.Since(t0) > 3*time.Second {
			return errors.New("the client process exited")
		}
		owns, known := clientOwnsListeners(cfg)
		if _, err := fetchStatus(cfg); err == nil && (owns || !known && !needOwned) {
			return nil
		}
		if _, known := clientOwnsListeners(cfg); needOwned && !known && time.Since(t0) >= 5*time.Second {
			return errors.New("cannot confirm which program holds the proxy ports (lsof is missing); run with --env or --no-route")
		}
		if time.Since(t0) >= 60*time.Second {
			return errors.New("Hiddify's core did not open the proxy port within 60 s")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(time.Second):
		}
	}
}

// phoneProbe is how the connections to a node's sing-box machine are counted; a test replaces it.
var phoneProbe = func(ctx context.Context, f *fly.Fly, app string) (int, error) { return f.PhoneConnectionsOn(ctx, app) }

// How long `up` waits for the person to press Connect, and how often the node is asked; tests shorten them.
var (
	appConnectWait = 10 * time.Minute
	appPollEvery   = 5 * time.Second
)

// connectApp imports the profile into the Hiddify app and waits until the person has connected: a connection
// reaches port 8444 of the node and a page comes back. It changes none of this computer's settings.
func (a *App) connectApp(ctx context.Context, cfg *config.Config, in hiddify.Install, f *fly.Fly, app string, profile []byte) error {
	offer, err := hiddify.ServeOnce(profile)
	if err != nil {
		return err
	}
	defer offer.Close()
	link := hiddify.ImportLink(offer.URL)
	a.say(cfg, "importing the profile %q into the Hiddify app (once, from this computer only)...", hiddify.ProfileName)
	if err := hiddify.Open(hiddifyEnv(), in, link); err != nil {
		return backend.Errf(backend.ExitClient, "open the Hiddify app yourself, then run `satmux-flight up` again", "%v", err)
	}
	a.say(cfg, "in the Hiddify app, select the %q profile and press Connect (allow its VPN if macOS asks)", hiddify.ProfileName)
	t0 := time.Now()
	warned := false
	for {
		select {
		case <-offer.Fetched:
			offer.Fetched = nil
		default:
		}
		n, perr := phoneProbe(ctx, f, app)
		if perr == nil && n > 0 {
			break
		}
		if offer.Fetched != nil && !warned && time.Since(t0) > 45*time.Second {
			warned = true
			a.say(cfg, "Hiddify has not fetched the profile yet; open the Hiddify app and allow the import")
		}
		if time.Since(t0) >= appConnectWait {
			return errors.New("no connection reached the node's port 8444 within 10 minutes; Hiddify was not connected")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(appPollEvery):
		}
	}
	return testFetch(ctx, cfg)
}

// awaitDisconnect holds `off` and the auto-off until nothing is connected to the node's sing-box machine:
// ending the node under a connected Hiddify VPN would cut this computer off. It asks the person to press
// Disconnect, repeats the ask, and returns when the connections have ended, the context ends, or guard says the
// shutdown is no longer wanted (an `up` renewed the session).
func (a *App) awaitDisconnect(ctx context.Context, cfg *config.Config, guard func() bool) (proceed bool, err error) {
	if !appMode(cfg) {
		return true, nil
	}
	sess, serr := readSessionStrict(cfg.Paths.State)
	if serr != nil || sess == nil || sess.Keep || keptFlySession(sess) || sess.ID == "" {
		return true, nil // no throwaway node of ours is about to be ended
	}
	be, err := a.buildBackend(cfg)
	if err != nil {
		return true, nil
	}
	f, ok := be.(*fly.Fly)
	if !ok {
		return true, nil
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	asked := time.Time{}
	for {
		if guard != nil && !guard() {
			return false, nil
		}
		n, perr := phoneProbe(ctx, f, sess.ID)
		switch {
		case perr == nil && n == 0:
			return true, nil
		case perr != nil && ctx.Err() == nil:
			a.say(cfg, "cannot tell whether Hiddify is still connected to the node (%v); the node is not ended until that is known", perr)
		case perr == nil && time.Since(asked) >= time.Minute:
			a.say(cfg, "press Disconnect in the Hiddify app: %d connection(s) still reach the node, and ending it now would cut this computer off", n)
			asked = time.Now()
		}
		select {
		case <-ctx.Done():
			return false, fmt.Errorf("stopped while Hiddify was still connected; the node was not ended")
		case <-time.After(appPollEvery):
		}
	}
}

// directFetch fetches a page without a proxy, as an app on this computer would while Hiddify's VPN is on.
func directFetch(ctx context.Context) error {
	target := os.Getenv("SATMUX_FLIGHT_TEST_URL")
	if target == "" {
		target = "https://example.com/"
	}
	hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: nil}}
	var last error
	for i := 0; i < 3; i++ {
		req, err := http.NewRequestWithContext(ctx, "GET", target, nil)
		if err != nil {
			return err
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
