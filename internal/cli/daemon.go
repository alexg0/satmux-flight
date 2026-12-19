package cli

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alexg0/satmux-flight/internal/duration"
	"github.com/alexg0/satmux-flight/internal/engine"
	"github.com/alexg0/satmux-flight/internal/fly"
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
	cfg, err := a.load(nil)
	if err != nil {
		return err
	}
	log := logger()
	if err := os.WriteFile(stPath(cfg, "client.pid"), []byte(strconv.Itoa(os.Getpid())+"\n"), 0o600); err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer stop()

	args := append(a.globalArgs(), "_client", "--addr", d.Addr, "--carriers", strconv.Itoa(d.Carriers), "--http", d.HTTP, "--socks", d.SOCKS, "--gh-sock", d.GhSock)
	var child *exec.Cmd
	exited := make(chan error, 1)
	startChild := func() {
		child = exec.Command(a.Self, args...)
		child.Stdout, child.Stderr = os.Stderr, os.Stderr
		if err := child.Start(); err != nil {
			exited <- err
			return
		}
		c := child
		go func() { exited <- c.Wait() }()
	}
	killChild := func() {
		if child != nil && child.Process != nil {
			_ = child.Process.Signal(syscall.SIGTERM)
			time.Sleep(300 * time.Millisecond)
			_ = child.Process.Kill()
		}
	}
	startChild()
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	badSince := time.Time{}
	for {
		select {
		case <-ctx.Done():
			killChild()
			return nil
		case err := <-exited:
			log.Warn("client exited; restarting", "err", err)
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(2 * time.Second):
			}
			startChild()
			badSince = time.Now()
		case <-tick.C:
			if dl := readInt(stPath(cfg, "deadline")); dl > 0 && time.Now().Unix() >= dl {
				be, err := a.buildBackend(cfg)
				if err != nil {
					log.Error("auto-off", "err", err)
					continue
				}
				delay, _ := duration.Parse(cfg.Get("delete_after"), true)
				if err := a.doOff(ctx, cfg, be, delay, "timeout", false); err != nil {
					log.Error("auto-off failed; will retry", "err", err)
					continue
				}
				killChild()
				_ = os.Remove(stPath(cfg, "client.pid"))
				return nil
			}
			if !badSince.IsZero() {
				if st, err := fetchStatus(cfg); err == nil && st.CarriersUp >= 1 {
					badSince = time.Time{}
				} else if time.Since(badSince) > 90*time.Second {
					log.Error("client did not reconnect; turning off")
					be, _ := a.buildBackend(cfg)
					delay, _ := duration.Parse(cfg.Get("delete_after"), true)
					if be != nil {
						_ = a.doOff(ctx, cfg, be, delay, "client failed to restart", false)
					}
					killChild()
					_ = os.Remove(stPath(cfg, "client.pid"))
					return nil
				}
			}
		}
	}
}

func readInt(path string) int64 {
	n, _ := strconv.ParseInt(strings.TrimSpace(readFile(path)), 10, 64)
	return n
}

// Run runs the client until stopped.
func (c *ClientCmd) Run(a *App) error {
	cfg, err := a.load(nil)
	if err != nil {
		return err
	}
	key, _, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		return err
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
	return engine.RunRelay(ctx, r.Listen, k, r.Quality, logger())
}

// ReapCmd deletes a node whose delayed delete has come due, retrying until it is gone.
type ReapCmd struct{}

// Run loops until nothing is pending.
func (ReapCmd) Run(a *App) error {
	cfg, err := a.load(nil)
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
	defer os.Remove(stPath(cfg, "reaper.pid"))
	for {
		pending, err := f.Reap(context.Background())
		if err != nil && !errors.Is(err, context.Canceled) {
			a.say(cfg, "delete failed, retrying in a minute: %v", err)
		}
		if !pending {
			return nil
		}
		time.Sleep(15 * time.Second)
	}
}
