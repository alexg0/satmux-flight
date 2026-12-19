package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/duration"
	"github.com/alexg0/satmux-flight/internal/keys"
	"github.com/alexg0/satmux-flight/internal/route"
)

// UpCmd gets a relay, starts the client and routes the Mac.
type UpCmd struct {
	Duration string `arg:"" optional:"" help:"Turn everything off after this long, e.g. 90m, 5h, 2h30m (default from config: 5h)."`
	Env      bool   `help:"Start the client and print shell export lines; change no system settings. Default on Linux."`
	NoRoute  bool   `name:"no-route" help:"Start the client but leave this Mac's proxy, git and gh settings alone."`
	Carriers int    `help:"Parallel connections to the relay." default:"0"`
}

// Run is the whole `up` sequence: login, node, client, test fetch, then routing.
func (u *UpCmd) Run(a *App) error {
	extra := map[string]string{}
	if u.Duration != "" {
		extra["duration"] = u.Duration
	}
	if u.Carriers > 0 {
		extra["carriers"] = strconv.Itoa(u.Carriers)
	}
	cfg, err := a.load(extra)
	if err != nil {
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

	key, created, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		return fmt.Errorf("key file %s: %w", cfg.Paths.Key, err)
	}
	if created {
		a.say(cfg, "made a new relay key at %s (mode 0600)", cfg.Paths.Key)
	}
	unlock, err := lockState(cfg)
	if err != nil {
		return err
	}
	defer unlock()

	if err := a.ensureLogin(ctx, cfg, be); err != nil {
		return err
	}
	a.say(cfg, "getting a relay node (%s)...", be.Name())
	ep, err := be.Up(ctx, key.Encode())
	if err != nil {
		return err
	}
	addr := fmt.Sprintf("%s:%d", ep.Host, ep.Port)
	a.say(cfg, "node %s at %s", ep.ID, addr)
	_ = os.WriteFile(stPath(cfg, "endpoint"), []byte(fmt.Sprintf("%s %d %s\n", ep.Host, ep.Port, ep.ID)), 0o600)

	wantAddr := addr
	if running := daemonPID(cfg) != 0; running && strings.TrimSpace(readFile(stPath(cfg, "client.endpoint"))) != wantAddr {
		a.say(cfg, "relay address changed; restarting the client")
		stopDaemon(cfg)
	}
	if daemonPID(cfg) == 0 {
		pid, err := a.spawn(cfg, "client.log", "_daemon", "--addr", addr,
			"--carriers", cfg.Get("carriers"), "--http", httpAddr(cfg), "--socks", socksAddr(cfg), "--gh-sock", ghSock(cfg))
		if err != nil {
			return backend.Errf(backend.ExitClient, "", "could not start the client: %v", err)
		}
		// Recorded here as well as by the daemon: waitReady must not see "no process" in the instant before
		// the daemon writes its own pid file.
		_ = os.WriteFile(stPath(cfg, "client.pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600)
		_ = os.WriteFile(stPath(cfg, "client.endpoint"), []byte(addr+"\n"), 0o600)
	}
	a.printf("waiting for carriers...")
	if err := waitReady(ctx, cfg, cfg.Int("carriers")); err != nil {
		stopDaemonIfUnrouted(cfg, a)
		return backend.Errf(backend.ExitClient, "see "+stPath(cfg, "client.log")+" or run `satmux-flight doctor`; the Mac's settings were left unchanged",
			"the client did not connect to %s: %v", addr, err)
	}
	if err := testFetch(ctx, cfg); err != nil {
		stopDaemonIfUnrouted(cfg, a)
		return backend.Errf(backend.ExitClient, "the Mac's settings were left unchanged; run `satmux-flight doctor`",
			"test fetch through the relay failed: %v", err)
	}

	deadline := time.Now().Add(dur)
	if err := os.WriteFile(stPath(cfg, "deadline"), []byte(strconv.FormatInt(deadline.Unix(), 10)+"\n"), 0o600); err != nil {
		return err
	}
	st, _ := fetchStatus(cfg)
	if u.Env || runtime.GOOS != "darwin" {
		a.say(cfg, "client up (%d/%d carriers). Export lines on stdout; satmux-flight off stops it.", st.CarriersUp, len(st.Carriers))
		printEnv(a, cfg)
	} else if u.NoRoute {
		a.say(cfg, "client up (%d/%d carriers); this Mac's settings were left unchanged", st.CarriersUp, len(st.Carriers))
	} else {
		opts := route.Options{
			System: cfg.Bool("route.system"), Git: cfg.Bool("route.git"), Gh: cfg.Bool("route.gh"), Launchd: cfg.Bool("route.launchd"),
		}
		t := route.Target{HTTPAddr: httpAddr(cfg), SOCKSAddr: socksAddr(cfg), GhSocket: ghSock(cfg), RelayHost: ep.Host}
		if err := router(cfg, a).Enable(opts, t); err != nil {
			a.say(cfg, "routing failed; restoring: %v", err)
			_ = router(cfg, a).Restore()
			return backend.Errf(backend.ExitBackend, "run `satmux-flight doctor`", "could not change this Mac's settings: %v", err)
		}
		a.say(cfg, "satmux ON: this Mac now goes through the relay (%d/%d carriers)", st.CarriersUp, len(st.Carriers))
	}
	a.say(cfg, "auto-off at %s (%s from now); stop early: satmux-flight off", deadline.Format("2006-01-02 15:04 MST"), dur.Round(time.Second))
	return nil
}

func readFile(p string) string { b, _ := os.ReadFile(p); return string(b) }

// stopDaemonIfUnrouted stops the client after a failed start, unless the Mac is already routed through it.
func stopDaemonIfUnrouted(cfg *config.Config, a *App) {
	if !router(cfg, a).Active() {
		stopDaemon(cfg)
	}
}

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
	ans, _ := bufio.NewReader(a.In).ReadString('\n')
	if s := strings.ToLower(strings.TrimSpace(ans)); s != "y" && s != "yes" {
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

// waitReady waits until all carriers are up, or at least one after 45 s; it gives up after 90 s.
func waitReady(ctx context.Context, cfg *config.Config, want int) error {
	t0 := time.Now()
	for {
		if daemonPID(cfg) == 0 {
			return errors.New("the client process exited")
		}
		if st, err := fetchStatus(cfg); err == nil {
			if st.CarriersUp >= want || (st.CarriersUp >= 1 && time.Since(t0) >= 45*time.Second) {
				return nil
			}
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
	target := os.Getenv("SATMUX_FLIGHT_TEST_URL")
	if target == "" {
		target = "https://example.com/"
	}
	px, _ := url.Parse("http://" + httpAddr(cfg))
	hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(px)}}
	var last error
	for i := 0; i < 3; i++ {
		req, _ := http.NewRequestWithContext(ctx, "GET", target, nil)
		resp, err := hc.Do(req)
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode < 500 {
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
