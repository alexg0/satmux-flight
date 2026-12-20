package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/alexg0/satmux-flight/internal/duration"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/keys"
)

// NodeCmd manages the kept node: one long-lived Fly app that `up` reuses and that off, the delayed delete and
// the overdue-node reaper never delete; it ends at its expiry or by `node drop`.
type NodeCmd struct {
	Keep   NodeKeepCmd   `cmd:"" help:"Create the kept Fly node, or adopt the one this Mac already has. Costs about $2.30 a month idle."`
	Drop   NodeDropCmd   `cmd:"" help:"Delete the kept node. Asks first."`
	Extend NodeExtendCmd `cmd:"" help:"Start a fresh period for the kept node, so it is deleted later; only on the computer that made it."`
	Export NodeExportCmd `cmd:"" help:"Write a 0600 client bundle (address, port, token, pin, certificate and expiry; no private key) for the router or a second Mac."`
	Import NodeImportCmd `cmd:"" help:"Share a kept node made elsewhere, from a bundle written by node export."`
}

// flyFor builds the Fly backend for a node command, which always means Fly whatever backend is configured.
func (a *App) flyFor(extra map[string]string) (*config.Config, *fly.Fly, error) {
	cfg, err := a.load(extra)
	if err != nil {
		return nil, nil, err
	}
	be, err := a.buildBackend(cfg)
	if err != nil {
		return nil, nil, err
	}
	f, ok := be.(*fly.Fly)
	if !ok {
		return nil, nil, usageErr("the kept node is a Fly feature")
	}
	return cfg, f, nil
}

func askYes(in io.Reader, w io.Writer, prompt string) bool {
	fmt.Fprint(w, prompt)
	ans, _ := bufio.NewReader(in).ReadString('\n')
	s := strings.ToLower(strings.TrimSpace(ans))
	return s == "y" || s == "yes"
}

// NodeKeepCmd creates or adopts the kept node.
type NodeKeepCmd struct {
	For string `help:"Start a fresh period of this length (e.g. 72h; default fly.kept_for) after which the node is deleted unless extended."`
}

// Run creates the node. The region comes from --region, then fly.kept_region, then auto.
func (n *NodeKeepCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	if a.Globals.Region != "" {
		f.KeptRegion = a.Globals.Region
	}
	if n.For != "" {
		d, err := duration.Parse(n.For, false)
		if err != nil {
			return usageErr("--for: %v", err)
		}
		f.KeptFor = d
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
	key, made, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		return fmt.Errorf("key file %s: %w", cfg.Paths.Key, err)
	}
	if made {
		a.say(cfg, "made a new relay key at %s (mode 0600)", cfg.Paths.Key)
	}
	k, created, err := f.Keep(ctx, key.Encode())
	if err != nil {
		return err
	}
	verb := "already kept"
	if created {
		verb = "created"
	}
	a.say(cfg, "kept node %s %s at %s: %s. It is deleted at %s unless you run `satmux-flight node extend`; `satmux-flight node drop` deletes it now.",
		k.App, verb, relayAddr(k.Host, k.Port), fly.KeptIdleCost, expiryText(k.Expires))
	return nil
}

func expiryText(t time.Time) string {
	if t.IsZero() {
		return "no time set"
	}
	return t.Format("2006-01-02 15:04 MST")
}

// NodeExtendCmd gives the kept node a fresh period.
type NodeExtendCmd struct {
	For string `help:"Length of the new period, e.g. 72h (default fly.kept_for; at most 720h)."`
}

// Run moves the expiry to now plus the period. It needs no Fly login: it only changes this computer's record,
// which the process that deletes the node at expiry reads.
func (n *NodeExtendCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	var d time.Duration
	if n.For != "" {
		if d, err = duration.Parse(n.For, false); err != nil {
			return usageErr("--for: %v", err)
		}
	}
	unlock, err := lockState(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	at, err := f.ExtendKept(d)
	if err != nil {
		return err
	}
	a.say(cfg, "the kept node now expires at %s; export a fresh bundle for the router or a second Mac", expiryText(at))
	return nil
}

// NodeDropCmd deletes the kept node.
type NodeDropCmd struct {
	Yes    bool `short:"y" help:"Do not ask."`
	Forget bool `help:"Only forget this computer's record, deleting nothing: for a node already gone, or one only another login can see."`
}

// Run deletes the node after asking. The name and Fly id shown to the person are the ones deleted: after the
// answer, under the state lock that `up` also holds, the client is looked for on the ports its own session
// pinned, and DropKept refuses if the recorded node is no longer that app.
func (n *NodeDropCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	app, id := f.KeptID()
	if app == "" {
		return usageErr("no kept node is recorded on this computer (`satmux-flight nodes` lists what is on Fly)")
	}
	prompt := fmt.Sprintf("Delete the kept node %s? It will have to be made again with `node keep`. [y/N] ", app)
	if n.Forget {
		prompt = fmt.Sprintf("Forget the record of %s on this computer? The app is NOT deleted; if it still exists it keeps costing about $2.30 a month until you delete it. [y/N] ", app)
	}
	if !n.Yes && !askYes(a.In, a.Err, prompt) {
		return &exitError{backend.ExitUsage, errors.New("nothing deleted")}
	}
	unlock, err := lockState(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	sess, serr := readSessionStrict(cfg.Paths.State)
	if serr != nil {
		return backend.Errf(backend.ExitBackend, unreadableHint(cfg), "%v; whether a client uses the kept node is unknown, so nothing was deleted", serr)
	}
	if sess != nil && sess.ID == app && daemonPIDAt(cfg, "127.0.0.1:"+sess.Pins["http_port"]) != 0 {
		return usageErr("the client is running against %s; run `satmux-flight off` first", app)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if n.Forget {
		if err := f.ForgetKept(app, id); err != nil {
			return err
		}
		a.say(cfg, "forgot the record of %s; nothing was deleted", app)
		return nil
	}
	if err := f.Check(ctx); err != nil {
		return err
	}
	msg, err := f.DropKept(ctx, app, id)
	if err != nil {
		return err
	}
	a.say(cfg, "%s", msg)
	return nil
}

// NodeExportCmd writes the bundle.
type NodeExportCmd struct {
	Path  string `arg:"" optional:"" help:"Where to write it (default ./satmux-kept.json)."`
	Force bool   `help:"Replace an existing file."`
}

// Run writes the bundle with mode 0600. It reads only local records, so it works without a Fly login.
func (n *NodeExportCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	unlock, err := lockState(cfg)
	if err != nil {
		return err
	}
	defer unlock()
	// Name, address and Fly id are read together, so the bundle never mixes two nodes' records.
	snap, id, err := f.KeptSnapshot()
	if err != nil {
		return usageErr("%v", err)
	}
	k := &snap
	key, _, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		return fmt.Errorf("key file %s: %w", cfg.Paths.Key, err)
	}
	if !f.KeyMatches(k.App, key.Encode()) {
		return usageErr("this Mac's relay key is not the one %s was set up with, so its bundle would not connect", k.App)
	}
	pin, err := key.Pin()
	if err != nil {
		return err
	}
	var expires int64
	if !k.Expires.IsZero() {
		expires = k.Expires.Unix()
	}
	path := n.Path
	if path == "" {
		path = "satmux-kept.json"
	}
	b := fly.Bundle{Version: 2, App: k.App, ID: id, Address: k.Host, Port: k.Port, Token: key.Token, Pin: pin, Cert: key.Cert, Expires: expires}
	if err := fly.WriteBundle(path, b, n.Force); err != nil {
		if errors.Is(err, os.ErrExist) {
			return usageErr("%s exists; choose another path or add --force", path)
		}
		return err
	}
	a.say(cfg, "wrote %s (mode 0600). It holds the relay token, certificate and address but no private key: copy it only over a channel you trust, and delete it after use.", path)
	return nil
}

// NodeImportCmd shares a kept node.
type NodeImportCmd struct {
	Path  string `arg:"" help:"A bundle written by node export."`
	Force bool   `help:"Replace this Mac's relay key when it differs; a node made with the old key becomes a leftover."`
}

// Run installs the bundle's key as this Mac's key and records the kept node.
func (n *NodeImportCmd) Run(a *App) error {
	cfg, f, err := a.flyFor(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	b, err := fly.ReadBundle(n.Path)
	if err != nil {
		return usageErr("%v", err)
	}
	key := &keys.Key{Cert: b.Cert, Token: b.Token}
	if pin, perr := key.Pin(); perr != nil || pin != b.Pin {
		return usageErr("the bundle's pin does not match its certificate; it was not imported")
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
	// install runs under the kept node's lock once Fly has confirmed the app and its id. A key file that cannot
	// be read is never taken for an absent one.
	install := func() (func() error, error) {
		old, rerr := os.ReadFile(cfg.Paths.Key)
		if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
			return nil, fmt.Errorf("cannot read this Mac's relay key %s, so it was not replaced: %w", cfg.Paths.Key, rerr)
		}
		had := rerr == nil
		if had {
			if cur, derr := keys.Decode(strings.TrimSpace(string(old))); derr == nil && cur.Identity() == key.Identity() {
				// The same relay identity, possibly the whole key: it already connects, and a client-only
				// copy must never replace it.
				return func() error { return nil }, nil
			}
			if !n.Force {
				return nil, usageErr("this Mac already has a different relay key at %s; add --force to replace it (a node made with it becomes a leftover)", cfg.Paths.Key)
			}
			// A running client rereads the key file whenever its supervisor restarts it, so changing the key
			// under it would stop it connecting to the address it was started for.
			sess, serr := readSessionStrict(cfg.Paths.State)
			if serr != nil {
				return nil, usageErr("the session record cannot be read, so it is not known whether a client is running; the key was not replaced: %v", serr)
			}
			if sess != nil && daemonPIDAt(cfg, "127.0.0.1:"+sess.Pins["http_port"]) != 0 {
				return nil, usageErr("a client is running with this Mac's current relay key; run `satmux-flight off` before replacing the key")
			}
		}
		if err := os.MkdirAll(filepath.Dir(cfg.Paths.Key), 0o700); err != nil {
			return nil, err
		}
		if err := writeFileAtomic(cfg.Paths.Key, []byte(key.Encode()+"\n")); err != nil {
			return nil, fmt.Errorf("could not install the key: %w", err)
		}
		return func() error {
			if had {
				return writeFileAtomic(cfg.Paths.Key, old)
			}
			return os.Remove(cfg.Paths.Key)
		}, nil
	}
	if err := f.ImportKept(ctx, b, install); err != nil {
		return err
	}
	a.say(cfg, "imported the kept node %s at %s; `satmux-flight up` now uses it.", b.App, relayAddr(b.Address, b.Port))
	return nil
}

// writeFileAtomic replaces path with data (mode 0600) in one rename, so the key file is never half-written.
func writeFileAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".key-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
