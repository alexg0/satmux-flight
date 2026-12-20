package fly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
)

// KeptNameRE is the name of the one long-lived node `node keep` makes. It never matches NameRE, so every
// delete path that works from NameRE (off, the delayed delete, the reaper, `nodes --delete`) skips it.
var KeptNameRE = regexp.MustCompile(`^satmux-kept-[a-z]{3}-[0-9a-f]{6}$`)

// KeptIdleCost is what a kept node costs while its machine is stopped: a dedicated IPv4 address (about $2)
// plus the stopped machine's root filesystem.
const KeptIdleCost = "about $2.30 a month idle: $2 for the IPv4 address plus stopped storage"

// keptMemoryMB is fixed: the kept node is one shared-cpu-1x machine with 256 MB whatever fly.memory_mb says.
const keptMemoryMB = 256

func (f *Fly) memoryFor(app string) int {
	if KeptNameRE.MatchString(app) {
		return keptMemoryMB
	}
	return f.MemoryMB
}

// KeptInfo is the kept node this computer has recorded.
type KeptInfo struct {
	App  string
	Host string // IPv4 address; empty until the node has been provisioned
	Port int
}

// Kept returns the recorded kept node, or nil. The name is checked on every read, so a damaged or edited
// record never names an app the kept rules do not allow.
func (f *Fly) Kept() *KeptInfo {
	app := f.readFile("kept-app")
	if !KeptNameRE.MatchString(app) {
		return nil
	}
	k := &KeptInfo{App: app}
	if fs := strings.Fields(f.readFile("kept-endpoint")); len(fs) == 2 {
		if p, err := strconv.Atoi(fs[1]); err == nil {
			k.Host, k.Port = fs[0], p
		}
	}
	if k.Port == 0 {
		k.Port = f.Port
	}
	return k
}

func (f *Fly) writeKeptEndpoint(host string, port int) error {
	return f.writeFile("kept-endpoint", fmt.Sprintf("%s %d", host, port))
}

// forgetKept removes every local record of the kept app. It touches nothing on Fly.
func (f *Fly) forgetKept(app string) {
	for _, n := range []string{"kept-app", "kept-endpoint", "key-" + app, "id-" + app, f.allocFile(app)} {
		_ = os.Remove(filepath.Join(f.dir(), n))
	}
	if _, pend, ok := f.pending(); ok && pend == app {
		_ = os.Remove(filepath.Join(f.dir(), "destroy-at"))
	}
	f.disown(app)
}

// upKept reuses the recorded kept node for Up. ok is false when Up should go on to make a temporary node:
// no kept node is recorded, it is gone from Fly, or it was set up with another relay key. Whatever it
// finds, it creates nothing and deletes nothing.
func (f *Fly) upKept(ctx context.Context, rows [][2]string, key string) (ep backend.Endpoint, ok bool, err error) {
	k := f.Kept()
	if k == nil {
		return ep, false, nil
	}
	if f.idUnreadable(rows, k.App) {
		return ep, false, backend.Errf(backend.ExitBackend, "run `satmux-flight up` again in a moment",
			"the kept node %s is listed on Fly but its id is missing here or on Fly, so it cannot be checked; nothing was changed", k.App)
	}
	if !f.sameApp(rows, k.App) {
		f.logf("the kept node %s is gone from Fly or is a different app now; making a temporary node (`satmux-flight node drop` forgets it)", k.App)
		return ep, false, nil
	}
	if have := f.readFile("key-" + k.App); have != keyHash(key) {
		f.logf("the kept node %s uses a different relay key than this Mac's; making a temporary node (`satmux-flight node import` shares the kept node's key)", k.App)
		return ep, false, nil
	}
	if k.Port != f.Port {
		e := backend.Errf(backend.ExitUsage, "set port back to "+strconv.Itoa(k.Port)+", or use `satmux-flight up --temp`",
			"the kept node %s listens on port %d, not %d", k.App, k.Port, f.Port)
		e.Untouched = true
		return ep, false, e
	}
	f.logf("reusing the kept node %s", k.App)
	ip, err := f.provision(ctx, k.App, regionOf(k.App), key)
	if err != nil {
		return ep, false, err
	}
	if ip != k.Host {
		_ = f.writeKeptEndpoint(ip, k.Port)
	}
	return backend.Endpoint{Host: ip, Port: k.Port, ID: k.App}, true, nil
}

// Keep creates the kept node, or finishes and returns the one this computer already has. It never makes a
// second: a kept app of the account that this computer did not make is refused, because a second dedicated
// address would be billed, and `node import` is how another computer shares the first.
func (f *Fly) Keep(ctx context.Context, key string) (k KeptInfo, created bool, err error) {
	unlock, err := f.lock()
	if err != nil {
		return k, false, err
	}
	defer unlock()
	rows, err := f.appRows(ctx)
	if err != nil {
		return k, false, err // cannot see Fly: never guess "none" and create a duplicate
	}
	if open, appeared := f.reconcile(rows); open != "" {
		return k, false, unverified(open, appeared)
	}
	var existing []string
	for _, r := range rows {
		existing = append(existing, r[0])
	}
	app := ""
	if rec := f.Kept(); rec != nil {
		switch {
		case f.idUnreadable(rows, rec.App):
			return k, false, backend.Errf(backend.ExitBackend, "run `satmux-flight node keep` again in a moment",
				"the kept node %s is listed on Fly but its id is missing here or on Fly, so it cannot be checked; nothing was changed", rec.App)
		case f.sameApp(rows, rec.App):
			app = rec.App
		default:
			f.logf("the recorded kept node %s is gone from Fly or is a different app now; forgetting it", rec.App)
			f.forgetKept(rec.App)
		}
	}
	if app == "" { // adopt one this tool made whose pointer was lost, rather than make a second
		for _, n := range existing {
			if KeptNameRE.MatchString(n) && f.owned(n) && f.sameApp(rows, n) {
				app = n
				if err := f.writeFile("kept-app", app); err != nil {
					return k, false, err
				}
				break
			}
		}
	}
	if app == "" {
		for _, n := range existing {
			if KeptNameRE.MatchString(n) {
				return k, false, backend.Errf(backend.ExitBackend, "on the computer that made it run `satmux-flight node export`, then `satmux-flight node import` here; or delete it with `fly apps destroy "+n+"`",
					"the account already has a kept node, %s, that this computer did not make; a second one would cost another $2 a month for its address", n)
			}
		}
		region, err := f.resolveRegionOf(ctx, f.KeptRegion, "fly.kept_region")
		if err != nil {
			return k, false, err
		}
		if app, err = f.createApp(ctx, existing, "satmux-kept", region, "kept-app"); err != nil {
			return k, false, err
		}
		created = true
	} else {
		f.logf("using the kept node %s", app)
	}
	if have := f.readFile("key-" + app); have != "" && have != keyHash(key) {
		e := backend.Errf(backend.ExitBackend, "use the key file this node was made with (`satmux-flight node import`), or delete the node with `satmux-flight node drop`",
			"the kept node %s was set up with a different relay key; it was left unchanged", app)
		e.Untouched = true
		return k, false, e
	}
	ip, err := f.provision(ctx, app, regionOf(app), key)
	if err != nil {
		return k, created, err
	}
	if err := f.writeKeptEndpoint(ip, f.Port); err != nil {
		return k, created, err
	}
	return KeptInfo{App: app, Host: ip, Port: f.Port}, created, nil
}

// DropKept deletes the recorded kept node, only if Fly still shows the app with the id recorded when it was
// made or imported. A node that is already gone from Fly is just forgotten.
func (f *Fly) DropKept(ctx context.Context) (string, error) {
	unlock, err := f.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	k := f.Kept()
	if k == nil {
		return "", backend.Errf(backend.ExitUsage, "", "no kept node is recorded on this computer")
	}
	rows, err := f.appRows(ctx)
	if err != nil {
		return "", err
	}
	listed := false
	for _, r := range rows {
		listed = listed || r[0] == k.App
	}
	if listed {
		if f.idUnreadable(rows, k.App) || !f.sameApp(rows, k.App) {
			return "", backend.Errf(backend.ExitBackend, "run `satmux-flight nodes` to see it; end it yourself with `fly apps destroy "+k.App+"` if it is yours",
				"refusing to delete %s: it is not the app this tool knows under that name", k.App)
		}
		if r := f.run(ctx, quick, "", "apps", "destroy", k.App, "--yes"); r.err != nil {
			return "", f.fail("fly apps destroy", r)
		}
	}
	f.forgetKept(k.App)
	if listed {
		return "deleted " + k.App, nil
	}
	return k.App + " was already gone from Fly; forgot it", nil
}

// ImportKept records an existing kept app as this computer's, from a bundle made on another one. The app must
// be in this Fly account. key must be the bundle's relay key, already installed as this Mac's key file.
func (f *Fly) ImportKept(ctx context.Context, b Bundle, key string) error {
	unlock, err := f.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if rec := f.Kept(); rec != nil && rec.App != b.App {
		return backend.Errf(backend.ExitUsage, "run `satmux-flight node drop` first",
			"this computer already has the kept node %s", rec.App)
	}
	rows, err := f.appRows(ctx)
	if err != nil {
		return err
	}
	id := ""
	for _, r := range rows {
		if r[0] == b.App {
			id = r[1]
		}
	}
	if id == "" {
		return backend.Errf(backend.ExitBackend, "log in to the Fly account that owns it",
			"%s is not in this Fly account, or Fly gave no id for it", b.App)
	}
	if err := f.recordID(b.App, id); err != nil {
		return err
	}
	if err := f.addOwned(b.App); err != nil {
		return err
	}
	if err := f.writeFile("key-"+b.App, keyHash(key)); err != nil {
		return err
	}
	if err := f.writeKeptEndpoint(b.Address, b.Port); err != nil {
		return err
	}
	return f.writeFile("kept-app", b.App)
}

// KeptState is what `nodes` and `doctor` show about the kept node.
type KeptState struct {
	Recorded   *KeptInfo
	OnFly      bool     // listed with the recorded id
	Unverified bool     // listed, but an id is missing here or on Fly
	Machine    string   // machine states, when OnFly
	Others     []string // kept-named apps in the account that this computer did not make
}

// KeptState reads the kept node's state from Fly.
func (f *Fly) KeptState(ctx context.Context) (KeptState, error) {
	var st KeptState
	rows, err := f.appRows(ctx)
	if err != nil {
		return st, err
	}
	st.Recorded = f.Kept()
	for _, r := range rows {
		n := r[0]
		if !KeptNameRE.MatchString(n) {
			continue
		}
		if st.Recorded != nil && n == st.Recorded.App {
			continue
		}
		st.Others = append(st.Others, n)
	}
	if st.Recorded == nil {
		return st, nil
	}
	app := st.Recorded.App
	st.Unverified = f.idUnreadable(rows, app)
	st.OnFly = !st.Unverified && f.sameApp(rows, app)
	if st.OnFly {
		states, err := f.machineStates(ctx, app)
		if err != nil {
			return st, err
		}
		st.Machine = strings.Join(states, ",")
		if st.Machine == "" {
			st.Machine = "none"
		}
	}
	return st, nil
}

// ProbeKept opens a raw TCP connection to the kept node's relay port. Fly starts a stopped machine on it, so
// this costs a few seconds of machine time.
func ProbeKept(ctx context.Context, k KeptInfo, timeout time.Duration) error {
	if k.Host == "" {
		return errors.New("no address recorded")
	}
	d := net.Dialer{Timeout: timeout}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(k.Host, strconv.Itoa(k.Port)))
	if err != nil {
		return err
	}
	return c.Close()
}

// Bundle is what the router or a second Mac needs to reach the kept node. Key is the whole relay key (the
// certificate, its private key and the token) in the form of the key file, so a second Mac that imports it
// holds the key the node was set up with; Pin and Token are the parts a client alone checks.
type Bundle struct {
	Version int    `json:"version"`
	App     string `json:"app"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	Token   string `json:"token"`
	Pin     string `json:"pin"`
	Key     string `json:"key"`
}

// WriteBundle writes b to path with mode 0600, never replacing an existing file unless force is set. The mode
// is set on the open descriptor, so a loose umask never widens it and the secrets are never briefly readable.
func WriteBundle(path string, b Bundle, force bool) error {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return err
	}
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if force {
		flags = os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	}
	fh, err := os.OpenFile(path, flags, 0o600)
	if err != nil {
		return err
	}
	if err := fh.Chmod(0o600); err != nil {
		fh.Close()
		return err
	}
	if _, err := fh.Write(append(data, '\n')); err != nil {
		fh.Close()
		return err
	}
	return fh.Close()
}

// ReadBundle reads a bundle. A file that other users can read is refused: it holds the relay token.
func ReadBundle(path string) (Bundle, error) {
	var b Bundle
	fi, err := os.Stat(path)
	if err != nil {
		return b, err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return b, fmt.Errorf("%s is readable by other users (mode %04o); run chmod 600 on it first, and treat its secrets as exposed if it was ever shared that way", path, fi.Mode().Perm())
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, fmt.Errorf("%s is not a kept-node bundle: %w", path, err)
	}
	if b.Version != 1 || !KeptNameRE.MatchString(b.App) || b.Address == "" || b.Port < 1 || b.Port > 65535 || b.Key == "" || b.Token == "" || b.Pin == "" {
		return b, fmt.Errorf("%s is not a complete kept-node bundle", path)
	}
	return b, nil
}

// KeyMatches reports whether key is the relay key the kept node was set up with.
func (f *Fly) KeyMatches(app, key string) bool {
	return f.readFile("key-"+app) == keyHash(key)
}
