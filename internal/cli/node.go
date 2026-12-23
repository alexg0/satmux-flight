package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"github.com/alexg0/satmux-flight/internal/duration"
	"io"
	"os"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/keys"
)

// NodeCmd manages the kept node: one long-lived Fly app that `up` reuses and that off, the delayed delete and
// the overdue-node reaper never delete; it ends at its expiry, a day after its deadline by the leftover collector, or by `node drop`.
type NodeCmd struct {
	Keep   NodeKeepCmd   `cmd:"" help:"Create the kept Fly node, or adopt the one this Mac already has. Costs about $2.30 a month idle."`
	Drop   NodeDropCmd   `cmd:"" help:"Delete the kept node, or one made on another computer. Asks first."`
	Extend NodeExtendCmd `cmd:"" help:"Start a fresh period for the kept node, so it is deleted later; only on the computer that made it."`
	Update NodeUpdateCmd `cmd:"" help:"Put this version's relay on the kept node and bring its sing-box machine to the pinned image; the app, address, keys and expiry stay. Only on the computer that made it."`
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
	return readYes(bufio.NewReader(in))
}

// readYes accepts only y or yes. Several questions share one reader, so an answer typed ahead is not lost.
func readYes(in *bufio.Reader) bool {
	ans, _ := in.ReadString('\n')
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
	if err := applyKeptFlags(a, f, n.For, true); err != nil {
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
	_, _, err = a.keepNode(ctx, cfg, f)
	return err
}

// applyKeptFlags sets the region and period node keep uses. apply is false when the flags are only checked,
// so a command that finds a recorded node does not start a fresh period.
func applyKeptFlags(a *App, f *fly.Fly, forFlag string, apply bool) error {
	var d time.Duration
	if forFlag != "" {
		var err error
		if d, err = duration.Parse(forFlag, false); err != nil {
			return usageErr("--for: %v", err)
		}
	}
	if !apply {
		return nil
	}
	if a.Globals.Region != "" {
		f.KeptRegion = a.Globals.Region
	}
	if forFlag != "" {
		f.KeptFor = d
	}
	return nil
}

// keepNode creates or adopts the kept node and says its cost and expiry, as node keep does.
func (a *App) keepNode(ctx context.Context, cfg *config.Config, f *fly.Fly) (fly.KeptInfo, bool, error) {
	key, made, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		return fly.KeptInfo{}, false, fmt.Errorf("key file %s: %w", cfg.Paths.Key, err)
	}
	if made {
		a.say(cfg, "made a new relay key at %s (mode 0600)", cfg.Paths.Key)
	}
	k, created, err := f.Keep(ctx, key.Encode())
	if err != nil {
		return k, created, err
	}
	verb := "already kept"
	if created {
		verb = "created"
	}
	a.say(cfg, "kept node %s %s at %s: %s. Its relay stops serving by itself at %s unless you run `satmux-flight node extend`; the app and its address then stay, and bill, until this computer deletes them (it must be on and running satmux-flight then), any computer running `satmux-flight nodes` deletes them a day later, or you run `satmux-flight node drop`.",
		k.App, verb, relayAddr(k.Host, k.Port), fly.KeptIdleCost, expiryText(k.Expires))
	return k, created, nil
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

// Run moves the expiry to now plus the period, on the node itself (which stops serving at its own deadline) and
// in this computer's record (which the process that deletes the node reads).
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
	at, err := f.ExtendKept(ctx, d)
	if err != nil {
		return err
	}
	a.say(cfg, "the kept node now expires at %s; export a fresh bundle for the router or a second Mac", expiryText(at))
	return nil
}

// NodeUpdateCmd redeploys the kept node with this version's images.
type NodeUpdateCmd struct{}

// Run updates the relay and the sing-box machine in place. The node's secrets and lifecycle record are not
// touched, so its address, keys and expiry are what they were.
func (n *NodeUpdateCmd) Run(a *App) error {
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
	r, err := f.UpdateKept(ctx)
	if err != nil {
		return err
	}
	switch {
	case r.RelayDeployed:
		a.say(cfg, "updated the relay of %s from %s to %s; its address, keys and expiry are unchanged", r.App, orNone(r.RelayBefore), r.RelayAfter)
	default:
		a.say(cfg, "the relay of %s is already on this version (%s); left alone", r.App, r.RelayAfter)
	}
	switch {
	case r.PhoneUpdated:
		a.say(cfg, "updated the sing-box machine from %s to %s", orNone(r.PhoneBefore), r.PhoneAfter)
	case r.PhoneAfter != "":
		a.say(cfg, "the sing-box machine is already on the pinned image; left alone")
	}
	return nil
}

// NodeDropCmd deletes the kept node.
type NodeDropCmd struct {
	App    string `arg:"" optional:"" help:"A kept node made on another computer, by the name that nodes shows; without it, the kept node recorded here, or else each one made elsewhere."`
	Yes    bool   `short:"y" help:"Do not ask. A node made on another computer must then be named."`
	Forget bool   `help:"Only forget this computer's record, deleting nothing: for a node already gone, or one only another login can see."`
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
	if n.Forget && (app == "" || n.App != "" && n.App != app) {
		return usageErr("no record of that kept node is on this computer, so there is nothing to forget (`satmux-flight nodes` lists what is on Fly)")
	}
	if app == "" || n.App != "" && n.App != app {
		return n.dropElsewhere(a, cfg, f)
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

// dropElsewhere deletes kept nodes this computer has no record of, each after its own question. Deleting one
// without a question needs its name, so a scripted `node drop --yes` on a computer with no kept node never ends
// a node that another computer, a router or a phone relies on.
func (n *NodeDropCmd) dropElsewhere(a *App, cfg *config.Config, f *fly.Fly) error {
	if n.Yes && n.App == "" {
		return usageErr("no kept node is recorded on this computer; one made on another computer is deleted without a question only by name: `satmux-flight node drop <name> --yes` (`satmux-flight nodes` lists them)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := f.Check(ctx); err != nil {
		return err
	}
	others, err := f.KeptElsewhere(ctx)
	if err != nil {
		return err
	}
	var targets [][2]string
	for _, o := range others {
		if n.App == "" || o[0] == n.App {
			targets = append(targets, o)
		}
	}
	if len(targets) == 0 {
		if n.App != "" {
			return usageErr("%s is not a kept node in this Fly account that this computer has no record of (`satmux-flight nodes` lists what is on Fly)", n.App)
		}
		return usageErr("no kept node is recorded on this computer, and this Fly account has no other (`satmux-flight nodes` lists what is on Fly)")
	}
	in := bufio.NewReader(a.In)
	deleted := 0
	for _, t := range targets {
		if t[1] == "" {
			a.printf("%s is listed without a Fly id, so it cannot be confirmed and is not deleted", t[0])
			continue
		}
		if !n.Yes {
			fmt.Fprintf(a.Err, "Delete the kept node %s? It was made on another computer; every computer, router and phone using it stops working. [y/N] ", t[0])
			if !readYes(in) {
				continue
			}
		}
		unlock, err := lockState(cfg)
		if err != nil {
			return err
		}
		msg, err := f.DropElsewhere(ctx, t[0], t[1])
		unlock()
		if err != nil {
			return err
		}
		a.say(cfg, "%s", msg)
		deleted++
	}
	if deleted == 0 {
		return &exitError{backend.ExitUsage, errors.New("nothing deleted")}
	}
	return nil
}

// NodeExportCmd writes the bundle.
type NodeExportCmd struct {
	Path  string `arg:"" optional:"" help:"Where to write it (default ./satmux-kept.json)."`
	Force bool   `help:"Replace an existing file."`
}

// keptBundle is the bundle for the kept node this Mac knows, built from local records only. The caller holds the
// state lock, so name, address and Fly id are read together and the bundle never mixes two nodes' records.
func (a *App) keptBundle(cfg *config.Config, f *fly.Fly) (fly.Bundle, error) {
	snap, id, err := f.KeptSnapshot()
	if err != nil {
		return fly.Bundle{}, usageErr("%v", err)
	}
	k := &snap
	own, _, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		return fly.Bundle{}, fmt.Errorf("key file %s: %w", cfg.Paths.Key, err)
	}
	key := own
	if kc := f.KeptClientKey(); kc != "" {
		if key, err = keys.Decode(kc); err != nil {
			return fly.Bundle{}, fmt.Errorf("the kept node's client key is damaged: %w", err)
		}
	}
	if !f.KeyMatches(k.App, key.Encode()) {
		return fly.Bundle{}, usageErr("this Mac's relay key is not the one %s was set up with, so its bundle would not connect", k.App)
	}
	pin, err := key.Pin()
	if err != nil {
		return fly.Bundle{}, err
	}
	var expires int64
	if !k.Expires.IsZero() {
		expires = k.Expires.Unix()
	}
	return fly.Bundle{Version: 2, App: k.App, ID: id, Address: k.Host, Port: k.Port, Token: key.Token, Pin: pin, Cert: key.Cert, Expires: expires}, nil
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
	b, err := a.keptBundle(cfg, f)
	if err != nil {
		return err
	}
	path := n.Path
	if path == "" {
		path = "satmux-kept.json"
	}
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
	Path string `arg:"" help:"A bundle written by node export."`
}

// Run records the kept node and keeps the bundle's client key beside it. This Mac's own relay key is never
// replaced, so a throwaway node still starts with a full key.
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
	// A running client rereads the kept node's key whenever its supervisor restarts it, so a different one is
	// not put under it. A key file that cannot be read is never taken for an absent one.
	own, rerr := os.ReadFile(cfg.Paths.Key)
	if rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
		return fmt.Errorf("cannot read this Mac's relay key %s, so nothing was imported: %w", cfg.Paths.Key, rerr)
	}
	// The credential an active kept session connects with is the client key kept for the node, or this Mac's
	// own key when none is kept. A different one is not put under a running client; a throwaway session
	// elsewhere is not affected.
	current := strings.TrimSpace(string(own))
	if held := f.KeptClientKey(); held != "" {
		current = held
	}
	if cur, derr := keys.Decode(current); derr != nil || cur.Identity() != key.Identity() {
		sess, serr := readSessionStrict(cfg.Paths.State)
		if serr != nil {
			return usageErr("the session record cannot be read, so it is not known whether a client is running; nothing was imported: %v", serr)
		}
		if keptFlySession(sess) && daemonPIDAt(cfg, "127.0.0.1:"+sess.Pins["http_port"]) != 0 {
			return usageErr("a client is running with the kept node's current key; run `satmux-flight off` before importing a different one")
		}
	}
	addr, err := f.ImportKept(ctx, b, strings.TrimSpace(string(own)))
	if err != nil {
		return err
	}
	a.say(cfg, "imported the kept node %s at %s (expires %s); `satmux-flight up` now uses it.", b.App, relayAddr(addr, b.Port), expiryText(time.Unix(b.Expires, 0)))
	return nil
}
