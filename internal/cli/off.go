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
	Delay string `arg:"" optional:"" help:"Delete the node after this long (default from config delete_after: 30m); 0 deletes now."`
	Now   bool   `help:"Delete the node immediately."`
}

// Run restores settings first, then stops the client, then schedules the node's delete.
func (o *OffCmd) Run(a *App) error {
	extra := map[string]string{}
	if o.Delay != "" {
		extra["delete_after"] = o.Delay
	}
	cfg, err := a.load(extra)
	if err != nil {
		return err
	}
	delay, err := duration.Parse(cfg.Get("delete_after"), true)
	if err != nil {
		return usageErr("delete_after: %v", err)
	}
	if o.Now {
		delay = 0
	}
	be, err := a.buildBackend(cfg)
	if err != nil {
		return err
	}
	return a.doOff(context.Background(), cfg, be, delay, "manual", true)
}

// doOff is shared by `off` and the auto-off deadline. The order matters: the Mac's settings come back
// before the client stops, so the Mac is never left pointing at a dead proxy.
func (a *App) doOff(ctx context.Context, cfg *config.Config, be backend.Backend, delay time.Duration, reason string, stopSelf bool) error {
	unlock, err := lockState(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	r := router(cfg, a)
	if err := r.Restore(); err != nil {
		return backend.Errf(backend.ExitBackend, "the client was left running so the Mac keeps working; fix the error and run off again",
			"could not restore this Mac's settings: %v", err)
	}
	if stopSelf {
		stopDaemon(cfg)
	}
	if runtime.GOOS == "darwin" && (!stopSelf || daemonPID(cfg) == 0) {
		if l, _ := route.LocalProxies(); len(l) > 0 {
			if n, err := route.ClearStale(); err == nil && n > 0 {
				a.say(cfg, "switched off %d stale proxy settings that pointed at this Mac", n)
			}
		}
	}
	_ = os.Remove(stPath(cfg, "deadline"))
	_ = os.Remove(stPath(cfg, "client.endpoint"))
	a.say(cfg, "satmux OFF (%s): this Mac's settings restored, client stopped", reason)
	msg, err := be.Down(ctx, delay)
	if err != nil {
		return fmt.Errorf("could not schedule the node's delete: %w", err)
	}
	a.say(cfg, "%s", msg)
	return nil
}
