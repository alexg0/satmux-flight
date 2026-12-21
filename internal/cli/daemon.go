package cli

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alexg0/satmux-flight/internal/client"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/duration"
	"github.com/alexg0/satmux-flight/internal/engine"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/hiddify"
	"github.com/alexg0/satmux-flight/internal/keys"
)

// clientFlags are shared by the supervisor and the client process it starts.
type clientFlags struct {
	Addr     string `required:"" help:"Relay host:port."`
	Carriers int    `default:"4"`
	HTTP     string `default:"127.0.0.1:8118" name:"http"`
	SOCKS    string `default:"127.0.0.1:1080" name:"socks"`
	GhSock   string `name:"gh-sock"`
}

// DaemonCmd supervises the client: it restarts it if it dies and runs the auto-off deadline.
type DaemonCmd struct{ clientFlags }

// ClientCmd is the client process itself.
type ClientCmd struct{ clientFlags }

func logger() *slog.Logger { return slog.New(slog.NewTextHandler(os.Stderr, nil)) }

// Run supervises until told to stop or the deadline passes.
func (d *DaemonCmd) Run(a *App) error {
	cfg, err := a.loadActive(nil)
	if err != nil {
		return err
	}
	log := logger()
	if err := writePIDFile(stPath(cfg, "client.pid"), os.Getpid()); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	args := append(a.globalArgs(), "_client", "--addr", d.Addr, "--carriers", strconv.Itoa(d.Carriers), "--http", d.HTTP, "--socks", d.SOCKS, "--gh-sock", d.GhSock)
	var child *exec.Cmd
	exited := make(chan error, 1)
	// Hiddify's app is run by the person, so there is no client of ours to supervise: only the deadline.
	// Hiddify's core replaces the satmux client; gh reaches it through the same socket, served here.
	var coreBin string
	if coreMode(cfg) {
		in, err := locateHiddify(cfg)
		if err != nil {
			return err
		}
		coreBin = in.Core
		if d.GhSock != "" {
			stopGh, err := engine.ServeGh(d.GhSock, d.HTTP, log)
			if err != nil {
				return err
			}
			defer stopGh()
		}
	}
	startChild := func() {
		if appMode(cfg) {
			return
		}
		if coreBin != "" {
			dir := hiddifyDir(cfg)
			child = exec.Command(coreBin, hiddify.CoreArgs(filepath.Join(dir, "profile.json"), filepath.Join(dir, "settings.json"), cfg.Int("http_port"))...)
			child.Dir = dir
			child.Stdout, child.Stderr = os.Stderr, os.Stderr
			// What the core writes beside its settings, its built configuration with the key, must stay private.
			old := syscall.Umask(0o077)
			err := child.Start()
			syscall.Umask(old)
			if err != nil {
				exited <- err
				return
			}
		} else {
			child = exec.Command(a.Self, args...)
			child.Stdout, child.Stderr = os.Stderr, os.Stderr
			if err := child.Start(); err != nil {
				exited <- err
				return
			}
		}
		c := child
		go func() { exited <- c.Wait() }()
		// Without the child's pid file `off` could not find a client left behind, so a failure ends the child.
		if err := writePIDFile(stPath(cfg, "client.child"), child.Process.Pid); err != nil {
			log.Error("cannot record the client's pid; stopping it", "err", err)
			_ = child.Process.Kill()
		}
	}
	// killChild ends the client and confirms it is gone; a client that survives is an error, so the shutdown
	// that called it keeps its retry state and never ends the node while a client still runs.
	killChild := func() error {
		if child == nil || child.Process == nil {
			return nil
		}
		pid := child.Process.Pid
		_ = child.Process.Signal(syscall.SIGTERM)
		for i := 0; i < 25 && pidAlive(pid); i++ {
			time.Sleep(200 * time.Millisecond)
		}
		if pidAlive(pid) {
			_ = child.Process.Kill()
			time.Sleep(500 * time.Millisecond)
		}
		if pidAlive(pid) {
			return fmt.Errorf("client process %d did not stop", pid)
		}
		return nil
	}
	// shutdown runs the shared teardown. A failure keeps the reason, so every tick retries the same
	// restore, stop, end-node sequence until it completes; the client is not restarted meanwhile.
	shutdownReason := ""
	shutdown := func(guard func() bool) (done bool) {
		scfg, err := a.loadForCleanup(nil)
		if err != nil {
			log.Error("shutdown: cannot read the config; will retry", "err", err)
			return false
		}
		delay, _ := duration.Parse(scfg.Get("delete_after"), true)
		// With the Hiddify app, ending the node while it is connected would cut the laptop off.
		if proceed, err := a.awaitDisconnect(ctx, scfg, guard); err != nil {
			log.Error("shutdown waits for Hiddify to disconnect", "err", err)
			return false
		} else if !proceed {
			shutdownReason = ""
			return false
		}
		ran, err := a.teardown(ctx, scfg, delay, shutdownReason, func(*config.Config) error { return killChild() }, guard)
		if err != nil {
			log.Error("shutdown failed; will retry", "err", err)
			return false
		}
		if !ran {
			shutdownReason = ""
			return false
		}
		_ = os.Remove(stPath(cfg, "client.pid"))
		_ = os.Remove(stPath(cfg, "client.child"))
		return true
	}
	startChild()
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	badSince := time.Time{}
	for {
		select {
		case <-ctx.Done():
			_ = killChild()
			return nil
		case err := <-exited:
			if shutdownReason != "" {
				continue
			}
			log.Warn("client exited; restarting", "err", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
			}
			startChild()
			badSince = time.Now()
		case <-tick.C:
			expired := func() bool { dl := readInt(stPath(cfg, "deadline")); return dl > 0 && time.Now().Unix() >= dl }
			if shutdownReason == "" && expired() {
				shutdownReason = "timeout"
			}
			if shutdownReason == "" && !badSince.IsZero() {
				st, verified, err := ownedStatus(cfg)
				switch restartOutcome(st, verified, err, time.Since(badSince)) {
				case restartUnverified:
					log.Warn(unverifiedNote + "; not counting it as a restart")
				case restartRecovered:
					badSince = time.Time{}
				case restartGaveUp:
					log.Error("client did not reconnect; turning off")
					shutdownReason = "client failed to restart"
				}
			}
			if shutdownReason == "" {
				continue
			}
			// The deadline is re-read under the lock: an `up` that renewed the session while this waited wins.
			// It also checks this supervisor still owns the session: a retry must not dismantle one that a
			// later `up` replaced.
			guard := func() bool {
				return readPID(stPath(cfg, "client.pid")) == os.Getpid() && (shutdownReason != "timeout" || expired())
			}
			if shutdown(guard) {
				return nil
			}
		}
	}
}

type restart int

const (
	restartPending restart = iota
	restartUnverified
	restartRecovered
	restartGaveUp
)

// restartOutcome judges a restarted client from one status reading and how long it has been failing. An
// answer nobody can attribute (no lsof) is neither a recovery nor a failure: counting it would take another
// program's answer for the client's, and giving up on it would tear down a session that may be fine.
func restartOutcome(st client.Status, verified bool, err error, failingFor time.Duration) restart {
	switch {
	case err == nil && !verified:
		return restartUnverified
	case err == nil && st.CarriersUp >= 1:
		return restartRecovered
	case failingFor > 90*time.Second:
		return restartGaveUp
	}
	return restartPending
}

func readInt(path string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(readFile(path)), 10, 64)
	return n
}

// Run runs the client until stopped.
func (c *ClientCmd) Run(a *App) error {
	cfg, err := a.loadActive(nil)
	if err != nil {
		return err
	}
	key, _, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		return err
	}
	// On a computer that imported the kept node, a client for that node uses the imported client key.
	if sess, serr := readSessionStrict(cfg.Paths.State); serr == nil && keptFlySession(sess) {
		if b, rerr := os.ReadFile(fly.KeptClientKeyFile(cfg.Paths.State)); rerr == nil {
			if kk, derr := keys.Decode(strings.TrimSpace(string(b))); derr == nil {
				key = kk
			}
		}
	}
	ep, err := key.Endpoint(c.Addr)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()
	return engine.RunClient(ctx, engine.ClientOptions{Endpoint: ep, Carriers: c.Carriers, HTTP: c.HTTP, SOCKS: c.SOCKS, GhSocket: c.GhSock, Log: logger()})
}

// RelayCmd runs the relay. On Fly the key arrives in SATMUX_FLIGHT_KEY.
type RelayCmd struct {
	Listen  string `default:":8443" help:"Address to listen on."`
	KeyFile string `name:"key-file" help:"Read the key from this file instead of SATMUX_FLIGHT_KEY."`
	Quality int    `default:"-1" help:"Force a brotli quality (0-11); -1 measures this CPU."`
}

// Run serves until stopped.
func (r *RelayCmd) Run(a *App) error {
	k := os.Getenv(engine.KeyEnv)
	if r.KeyFile != "" {
		b, err := os.ReadFile(r.KeyFile)
		if err != nil {
			return err
		}
		k = string(b)
	}
	if strings.TrimSpace(k) == "" {
		return usageErr("no relay key: set %s or pass --key-file", engine.KeyEnv)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if v := strings.TrimSpace(os.Getenv(engine.ExpiresEnv)); v != "" {
		at, perr := strconv.ParseInt(v, 10, 64)
		if perr != nil {
			return usageErr("%s is not a time: %v", engine.ExpiresEnv, perr)
		}
		deadline := time.Unix(at, 0)
		if !time.Now().Before(deadline) {
			logger().Info("this node expired; not serving", "expired", deadline.UTC().Format(time.RFC3339))
			return nil
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	return engine.RunRelay(ctx, r.Listen, k, r.Quality, logger())
}

// reapLocked runs one reaper pass under the state lock, the lock up holds while it records a hold and then
// reaches Fly. The hold is read and the delete issued without a hold being written in between: a hold written
// first is seen, and one written after waits for the delete to finish and then finds the app gone.
func reapLocked(cfg *config.Config, f *fly.Fly) (bool, error) {
	unlock, err := lockState(cfg)
	if err != nil {
		return true, err
	}
	defer unlock()
	pending, err := f.Reap(context.Background())
	if !pending {
		// The reaper retires itself under the lock a start takes before it checks for a running reaper, so a
		// start that sees this process alive can never be left with no one to delete its node.
		_ = os.Remove(stPath(cfg, "reaper.pid"))
	}
	return pending, err
}

// ReapCmd deletes a node whose delayed delete has come due, retrying until it is gone.
type ReapCmd struct{}

// Run loops until nothing is pending.
func (ReapCmd) Run(a *App) error {
	// The reaper only ever finishes a Fly delete, so it is pinned to fly whatever the config says now.
	// A scheduled delete belongs to the Fly state that recorded it, so no session pin or config can retarget it.
	a.pinned = nil
	cfg, err := a.loadBare(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	be, err := a.buildBackend(cfg)
	if err != nil {
		return err
	}
	f, ok := be.(*fly.Fly)
	if !ok {
		return nil
	}
	for {
		pending, err := reapLocked(cfg, f)
		if err != nil && !errors.Is(err, context.Canceled) {
			a.say(cfg, "delete failed, retrying in a minute: %v", err)
		}
		if !pending {
			return nil
		}
		time.Sleep(15 * time.Second)
	}
}
