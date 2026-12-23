package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"time"

	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/hiddify"
	"github.com/alexg0/satmux-flight/internal/phone"
)

// PhoneCmd serves an iPhone from the kept node through Hiddify: a second machine in the kept app runs sing-box
// with a Shadowsocks 2022 inbound. phone enable is the setup; the other commands stay.
type PhoneCmd struct {
	Enable  PhoneEnableCmd  `cmd:"" help:"Set up the phone in one command: create the kept node if none is recorded, add the sing-box server, and in a terminal show the QR code and wait for the phone. --region applies only when the node is created."`
	Profile PhoneProfileCmd `cmd:"" help:"Write the Hiddify profile for the phone server, named satmux-flight; --qr shows it as a QR code to scan."`
	Status  PhoneStatusCmd  `cmd:"" help:"Show the phone machine and its connections."`
	Disable PhoneDisableCmd `cmd:"" help:"Remove the phone machine and its staged configuration; the kept node stays."`
}

// PhoneEnableCmd is the one phone setup command.
type PhoneEnableCmd struct {
	For  string `help:"When this command creates the kept node, how long it lives (for example 72h; default fly.kept_for). Not used when a kept node is already recorded."`
	NoQR bool   `name:"no-qr" help:"Do not show the QR code or wait for the phone."`
}

// stdoutIsTerminal reports whether w is a terminal, which is where the phone QR is drawn. A test replaces it.
var stdoutIsTerminal = func(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && isTTY(f)
}

// phoneWaitContext ends when the person presses Ctrl-C. The setup before the wait does not use it, so the
// signal ends only the wait and leaves the node and the phone server in place. A test replaces it.
var phoneWaitContext = func(parent context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(parent, os.Interrupt)
}

// Run creates the kept node when none is recorded, adds the phone server, and in a terminal shows the QR and
// waits for the phone. The state lock is released before the wait, so it does not block other commands.
func (c *PhoneEnableCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	recorded := f.Kept()
	needKeep := recorded == nil || recorded.Host == ""
	if err := applyKeptFlags(a, f, c.For, needKeep); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	if err := a.ensureLogin(ctx, cfg, f); err != nil {
		return err
	}
	unlock, err := lockState(cfg)
	if err != nil {
		return err
	}
	info, err := a.enablePhone(ctx, cfg, f, needKeep, c.For)
	unlock()
	if err != nil {
		return err
	}
	if !stdoutIsTerminal(a.Out) || c.NoQR {
		a.sayPhoneSteps(cfg, false)
		a.say(cfg, "next: satmux-flight phone profile --qr")
		return nil
	}
	return a.showPhoneQRAndWait(cfg, f, info)
}

// enablePhone keeps a node when needKeep is set, then adds the phone server. The caller holds the state lock.
// The key file is written before the machine, so a run cut off after the machine exists never leaves a server whose key is lost.
func (a *App) enablePhone(ctx context.Context, cfg *config.Config, f *fly.Fly, needKeep bool, forFlag string) (fly.PhoneInfo, error) {
	if needKeep {
		if _, _, err := a.keepNode(ctx, cfg, f); err != nil {
			return fly.PhoneInfo{}, err
		}
	} else if forFlag != "" || a.Globals.Region != "" {
		a.say(cfg, "the kept node is already recorded, so --for and --region were not used; `satmux-flight node extend` changes its period")
	}
	key, madeKey, err := phone.LoadOrCreate(phone.KeyFile(cfg.Paths.Key))
	if err != nil {
		return fly.PhoneInfo{}, err
	}
	if madeKey {
		a.say(cfg, "made the phone key %s (mode 0600)", phone.KeyFile(cfg.Paths.Key))
	}
	info, created, err := f.PhoneEnable(ctx, key)
	if err != nil {
		return fly.PhoneInfo{}, err
	}
	if !created {
		a.say(cfg, "the phone server is already on %s (machine %s, %s); nothing changed", info.App, info.ID, info.State)
	} else {
		a.say(cfg, "added the phone server to %s on %s: machine %s, shared-cpu-1x 256 MB, stops when idle and starts on a connection", info.App, relayAddr(info.Host, info.Port), info.ID)
	}
	return info, nil
}

// showPhoneQRAndWait draws the titled QR and the phone steps, then waits up to 10 minutes for a connection on
// port 8444, using the same poll `up` uses in app mode. Ctrl-C ends only that wait.
func (a *App) showPhoneQRAndWait(cfg *config.Config, f *fly.Fly, info fly.PhoneInfo) error {
	key, err := phone.Load(phone.KeyFile(cfg.Paths.Key))
	if err != nil {
		return err
	}
	_, qr, err := phoneScanText(info.Host, key)
	if err != nil {
		return err
	}
	if err := phone.WriteQR(a.Out, qr); err != nil {
		return fmt.Errorf("the profile is too large for a QR code: %w; run `satmux-flight phone profile` to write it to a file", err)
	}
	a.sayPhoneSteps(cfg, true)
	a.say(cfg, "waiting up to 10 minutes for a connection on port 8444; Ctrl-C ends the wait")
	waitCtx, stop := phoneWaitContext(context.Background())
	defer stop()
	connected, ended := waitForPhone(waitCtx, f, info.App)
	switch {
	case connected:
		a.say(cfg, "the phone connected")
	case ended:
		a.say(cfg, "the wait ended; the phone did not connect. The phone server stays")
	default:
		a.say(cfg, "no connection reached port 8444 within 10 minutes; the phone did not connect. The phone server stays")
	}
	return nil
}

// waitForPhone polls port 8444 the way `up` does in app mode: phoneProbe, every appPollEvery, for appConnectWait.
// ended is true when ctx ends first, which is how Ctrl-C stops only this wait.
func waitForPhone(ctx context.Context, f *fly.Fly, app string) (connected, ended bool) {
	t0 := time.Now()
	for {
		n, perr := phoneProbe(ctx, f, app)
		if perr == nil && n > 0 {
			return true, false
		}
		if time.Since(t0) >= appConnectWait {
			return false, false
		}
		select {
		case <-ctx.Done():
			return false, true
		case <-time.After(appPollEvery):
		}
	}
}

// PhoneProfileCmd writes or shows the profile.
type PhoneProfileCmd struct {
	Path  string `arg:"" optional:"" help:"Where to write the profile (default ./satmux-phone.json; with --qr and no path, nothing is written)."`
	QR    bool   `name:"qr" help:"Show the profile as a QR code in the terminal."`
	Force bool   `help:"Replace an existing file."`
}

// Run reads only local records, so it needs no Fly login. The profile holds the key, so it is written 0600, and
// the key never reaches a log or the event log: only the file name and the code are shown.
func (c *PhoneProfileCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	k := f.Kept()
	if k == nil || k.Host == "" {
		return usageErr("there is no kept node on this computer (`satmux-flight phone enable`)")
	}
	key, err := phone.Load(phone.KeyFile(cfg.Paths.Key))
	if errors.Is(err, os.ErrNotExist) {
		return usageErr("there is no phone key yet; run `satmux-flight phone enable` first")
	} else if err != nil {
		return err
	}
	file, qr, err := phoneScanText(k.Host, key)
	if err != nil {
		return err
	}
	path := c.Path
	if path == "" && !c.QR {
		path = "satmux-phone.json"
	}
	if path != "" {
		if err := fly.WriteBundleBytes(path, file, c.Force); err != nil {
			if errors.Is(err, os.ErrExist) {
				return usageErr("%s exists; choose another path or add --force", path)
			}
			return err
		}
		a.say(cfg, "wrote %s (mode 0600). It holds the phone key: import it in Hiddify, then delete it.", path)
	}
	if c.QR {
		if err := phone.WriteQR(a.Out, qr); err != nil {
			return fmt.Errorf("the profile is too large for a QR code: %w; write it to a file instead", err)
		}
		a.sayPhoneSteps(cfg, true)
		return nil
	}
	a.sayPhoneSteps(cfg, false)
	return nil
}

// phoneScanText is the text Hiddify scans or pastes, and the same text compacted for the QR code. Both start
// with the profile-title line; the laptop's app-mode import does not use this and keeps its Profile-Title header.
func phoneScanText(host, key string) (file, qr []byte, err error) {
	profile, err := phone.Profile(host, key)
	if err != nil {
		return nil, nil, err
	}
	compact, err := phone.CompactProfile(profile)
	if err != nil {
		return nil, nil, err
	}
	name := hiddify.ProfileName
	return phone.WithTitle(profile, name), phone.WithTitle(compact, name), nil
}

func (a *App) sayPhoneSteps(cfg *config.Config, scan bool) {
	if scan {
		a.say(cfg, "scan this in Hiddify (Add profile, scan QR). A new scan adds a profile, so an older one named Unknown can be deleted. It holds the phone key: do not photograph or share it.")
	}
	a.say(cfg, "in Hiddify, once: Settings > DNS > Turn on fake DNS. It saves a satellite round trip per new site name.")
	a.say(cfg, "the profile refuses UDP 443 so browsers use TCP")
}

// PhoneStatusCmd shows the machine.
type PhoneStatusCmd struct{}

// Run reads the machine, and counts connections only when it is running.
func (c *PhoneStatusCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	if err := a.ensureLogin(ctx, cfg, f); err != nil {
		return err
	}
	info, err := f.PhoneStatus(ctx)
	if err != nil {
		return err
	}
	if info.ID == "" {
		fmt.Fprintf(a.Out, "phone server: not enabled on %s (`satmux-flight phone enable`)\n", info.App)
		return nil
	}
	fmt.Fprintf(a.Out, "phone server: %s on %s, machine %s, %s\n", info.App, relayAddr(info.Host, info.Port), info.ID, info.State)
	if !info.Enabled {
		fmt.Fprintf(a.Out, "  this computer did not set it up (no record of machine %s)\n", info.ID)
	}
	if info.State != "started" {
		fmt.Fprintln(a.Out, "  connections: 0 (stopped; it starts on the first connection)")
		return nil
	}
	n, err := f.PhoneConnections(ctx, info.App, info)
	if err != nil {
		fmt.Fprintf(a.Out, "  connections: unknown (%v)\n", err)
		return nil
	}
	fmt.Fprintf(a.Out, "  connections: %d established\n", n)
	return nil
}

// PhoneDisableCmd removes the machine.
type PhoneDisableCmd struct {
	KeepKey bool `help:"Keep the phone key file, so the same key is used if you enable it again."`
}

// Run removes the machine and, unless asked to keep it, the key file: a key whose server is gone is of no use,
// and the next enable makes a new one.
func (c *PhoneDisableCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := a.ensureLogin(ctx, cfg, f); err != nil {
		return err
	}
	unlock, err := lockState(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	removed, err := f.PhoneDisable(ctx)
	if err != nil {
		return err
	}
	if !c.KeepKey {
		if rerr := os.Remove(phone.KeyFile(cfg.Paths.Key)); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return rerr
		}
	}
	if removed {
		a.say(cfg, "removed the phone machine; the kept node's relay is untouched")
	} else {
		a.say(cfg, "there was no phone machine to remove")
	}
	return nil
}
