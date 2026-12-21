package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/phone"
)

// PhoneCmd serves an iPhone from the kept node through Hiddify: a second machine in the kept app runs sing-box
// with a Shadowsocks 2022 inbound.
type PhoneCmd struct {
	Enable  PhoneEnableCmd  `cmd:"" help:"Add the phone server (sing-box, port 8444) to the kept node. Adds no address; the stopped machine costs cents a month."`
	Profile PhoneProfileCmd `cmd:"" help:"Write the Hiddify profile (JSON) for the phone server; --qr shows it as a QR code to scan."`
	Status  PhoneStatusCmd  `cmd:"" help:"Show the phone machine and its connections."`
	Disable PhoneDisableCmd `cmd:"" help:"Remove the phone machine and its staged configuration; the kept node stays."`
}

// PhoneEnableCmd adds the phone machine.
type PhoneEnableCmd struct{}

// Run makes the phone key if this Mac has none, then asks Fly for the machine. The key file is written first,
// so a run cut off after the machine exists never leaves a server whose key is lost.
func (c *PhoneEnableCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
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
	defer unlock()
	key, madeKey, err := phone.LoadOrCreate(phone.KeyFile(cfg.Paths.Key))
	if err != nil {
		return err
	}
	if madeKey {
		a.say(cfg, "made the phone key %s (mode 0600)", phone.KeyFile(cfg.Paths.Key))
	}
	info, created, err := f.PhoneEnable(ctx, key)
	if err != nil {
		return err
	}
	if !created {
		a.say(cfg, "the phone server is already on %s (machine %s, %s); nothing changed", info.App, info.ID, info.State)
	} else {
		a.say(cfg, "added the phone server to %s on %s: machine %s, shared-cpu-1x 256 MB, stops when idle and starts on a connection", info.App, relayAddr(info.Host, info.Port), info.ID)
	}
	a.say(cfg, "next: `satmux-flight phone profile --qr`, and scan it in Hiddify on the phone")
	return nil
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
		return usageErr("there is no kept node on this computer (`satmux-flight node keep`)")
	}
	key, err := phone.Load(phone.KeyFile(cfg.Paths.Key))
	if errors.Is(err, os.ErrNotExist) {
		return usageErr("there is no phone key yet; run `satmux-flight phone enable` first")
	} else if err != nil {
		return err
	}
	profile, err := phone.Profile(k.Host, key)
	if err != nil {
		return err
	}
	path := c.Path
	if path == "" && !c.QR {
		path = "satmux-phone.json"
	}
	if path != "" {
		if err := fly.WriteBundleBytes(path, profile, c.Force); err != nil {
			if errors.Is(err, os.ErrExist) {
				return usageErr("%s exists; choose another path or add --force", path)
			}
			return err
		}
		a.say(cfg, "wrote %s (mode 0600). It holds the phone key: import it in Hiddify, then delete it.", path)
	}
	if c.QR {
		compact, err := phone.CompactProfile(profile)
		if err != nil {
			return err
		}
		if err := phone.WriteQR(a.Out, compact); err != nil {
			return fmt.Errorf("the profile is too large for a QR code: %w; write it to a file instead", err)
		}
		a.say(cfg, "scan this in Hiddify (Add profile, scan QR). It holds the phone key: do not photograph or share it.")
	}
	a.say(cfg, "in Hiddify, turn on fake DNS; the profile already refuses UDP 443 so browsers use TCP")
	return nil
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
