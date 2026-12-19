// Package fly runs the relay as one small Fly Machine through the flyctl command.
//
// It never logs in on its own and never creates a second app while one exists. Only apps named
// satmux-temp-<region>-<6 hex> that this tool created (recorded in the state folder) are deleted
// automatically; `nodes --delete` is the one place the user can ask for others by name.
package fly

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/netinfo"
)

// NameRE is the name of every node this tool makes.
var NameRE = regexp.MustCompile(`^satmux-temp-[a-z]{3}-[0-9a-f]{6}$`)

//go:embed fly.toml.tmpl
var tomlTmpl string

//go:embed Dockerfile.tmpl
var dockerfile string

// Fly is the Fly Machines backend.
type Fly struct {
	Bin      string // flyctl; empty means look for fly, then flyctl, on PATH
	Org      string
	Region   string // "auto" or a code
	Image    string // "" means the release image for Version; "build" builds one from LinuxBinary
	Version  string
	MemoryMB int
	Port     int
	StateDir string // the backend keeps its files under StateDir/fly
	// LinuxBinary is copied into the image when Image is "build".
	LinuxBinary string
	// Spawn starts the delayed-delete process; it must outlive this process.
	Spawn func() error
	// Exit looks up the internet exit for region auto.
	Exit func(ctx context.Context) (netinfo.Info, error)
	Now  func() time.Time
	Log  func(format string, a ...any)
}

func (f *Fly) Name() string { return "fly" }

func (f *Fly) now() time.Time {
	if f.Now != nil {
		return f.Now()
	}
	return time.Now()
}

func (f *Fly) logf(format string, a ...any) {
	if f.Log != nil {
		f.Log(format, a...)
	}
}

func (f *Fly) dir() string { return filepath.Join(f.StateDir, "fly") }

func (f *Fly) bin() (string, error) {
	if f.Bin != "" {
		return f.Bin, nil
	}
	for _, n := range []string{"fly", "flyctl"} {
		if p, err := exec.LookPath(n); err == nil {
			return p, nil
		}
	}
	return "", backend.Errf(backend.ExitBackend, "brew install flyctl   (or https://fly.io/docs/flyctl/install/)", "flyctl is not installed")
}

type result struct {
	out, errOut string
	err         error
}

func (r result) text() string { return strings.TrimSpace(r.out + "\n" + r.errOut) }

// run runs flyctl. stdin may be nil. FLY_NO_UPDATE_CHECK keeps cabin Wi-Fi from stalling a version check.
func (f *Fly) run(ctx context.Context, timeout time.Duration, stdin string, args ...string) result {
	return f.runDir(ctx, timeout, f.dir(), stdin, args...)
}

func (f *Fly) runDir(ctx context.Context, timeout time.Duration, dir, stdin string, args ...string) result {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return result{err: err}
	}
	bin, err := f.bin()
	if err != nil {
		return result{err: err}
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), "FLY_NO_UPDATE_CHECK=1", "NO_COLOR=1")
	cmd.Dir = dir
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err = cmd.Run()
	if ctx.Err() != nil {
		err = fmt.Errorf("%w (after %s)", ctx.Err(), timeout)
	}
	return result{o.String(), e.String(), err}
}

const (
	quick = 2 * time.Minute
	slow  = 12 * time.Minute
)

// fail turns a flyctl failure into an *Error carrying flyctl's own text and, where we know one, a hint.
func (f *Fly) fail(what string, r result) *backend.Error {
	var be *backend.Error
	if errors.As(r.err, &be) {
		return be
	}
	t := r.text()
	hint := ""
	lt := strings.ToLower(t)
	switch {
	case strings.Contains(lt, "payment") || strings.Contains(lt, "credit card") || strings.Contains(lt, "billing"):
		hint = "Fly needs a payment method on the account: https://fly.io/dashboard/personal/billing"
	case ClassifyLogin(t, r.err) == Unreachable:
		return backend.Errf(backend.ExitNetwork, "run `satmux-flight doctor`: a stale proxy or the Wi-Fi sign-in page blocks Fly", "%s: Fly is unreachable: %s", what, lastLine(t))
	case ClassifyLogin(t, r.err) == NoToken || ClassifyLogin(t, r.err) == Rejected:
		return backend.Errf(backend.ExitLogin, "fly auth login", "%s: Fly login needed: %s", what, lastLine(t))
	}
	return backend.Errf(backend.ExitBackend, hint, "%s failed: %s", what, tail(t, 6))
}

func lastLine(s string) string { return tail(s, 1) }

func tail(s string, n int) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

// LoginArgs is the command a person types to log in; satmux-flight offers it but never runs it unasked.
func (f *Fly) LoginArgs() []string {
	b, err := f.bin()
	if err != nil {
		b = "fly"
	}
	return []string{b, "auth", "login"}
}

// Check runs `fly auth whoami` with a 20 s limit.
func (f *Fly) Check(ctx context.Context) error {
	r := f.run(ctx, 20*time.Second, "", "auth", "whoami")
	var be *backend.Error
	if errors.As(r.err, &be) {
		return be
	}
	switch ClassifyLogin(r.text(), r.err) {
	case SignedIn:
		return nil
	case NoToken:
		return backend.Errf(backend.ExitLogin, "run `fly auth login` (or set FLY_API_TOKEN)", "Fly: not logged in (no access token)")
	case Rejected:
		return backend.Errf(backend.ExitLogin, "run `fly auth login` again (or refresh FLY_API_TOKEN)", "Fly: the login was rejected or has expired")
	case Unreachable:
		return backend.Errf(backend.ExitNetwork, "a stale satmux proxy or the Wi-Fi sign-in page can block Fly: run `satmux-flight doctor`", "Fly is unreachable: %s", lastLine(r.text()))
	}
	return backend.Errf(backend.ExitBackend, "", "fly auth whoami failed: %s", tail(r.text(), 4))
}

// ---- state files

func (f *Fly) readFile(name string) string {
	b, _ := os.ReadFile(filepath.Join(f.dir(), name))
	return strings.TrimSpace(string(b))
}

func (f *Fly) writeFile(name, data string) error {
	if err := os.MkdirAll(f.dir(), 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(f.dir(), name), []byte(data+"\n"), 0o600)
}

func (f *Fly) owned(app string) bool {
	for _, l := range strings.Split(f.readFile("owned-apps"), "\n") {
		if strings.TrimSpace(l) == app {
			return true
		}
	}
	return false
}

// disown removes app from the journal once it is deleted, so a name never stays "ours" after the resource it
// named is gone.
func (f *Fly) disown(app string) {
	var keep []string
	for _, l := range strings.Split(f.readFile("owned-apps"), "\n") {
		if l = strings.TrimSpace(l); l != "" && l != app {
			keep = append(keep, l)
		}
	}
	data := strings.Join(keep, "\n")
	if data != "" {
		data += "\n"
	}
	_ = os.WriteFile(filepath.Join(f.dir(), "owned-apps"), []byte(data), 0o600)
}

func (f *Fly) addOwned(app string) error {
	if f.owned(app) {
		return nil
	}
	fh, err := os.OpenFile(filepath.Join(f.dir(), "owned-apps"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer fh.Close()
	_, err = fmt.Fprintln(fh, app)
	return err
}

// Current is the app recorded as this machine's node, or "".
func (f *Fly) Current() string { return f.readFile("current-app") }

func keyHash(key string) string {
	h := sha256.Sum256([]byte(key))
	return hex.EncodeToString(h[:8])
}

// lock serializes up, down and the reaper across processes. The kernel drops it when the holder dies.
func (f *Fly) lock() (func(), error) {
	if err := os.MkdirAll(f.dir(), 0o700); err != nil {
		return nil, err
	}
	fh, err := os.OpenFile(filepath.Join(f.dir(), "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(fh.Fd()), syscall.LOCK_EX); err != nil {
		fh.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(fh.Fd()), syscall.LOCK_UN); fh.Close() }, nil
}

// pending returns the scheduled delete: when and which app.
func (f *Fly) pending() (time.Time, string, bool) {
	fs := strings.Fields(f.readFile("destroy-at"))
	if len(fs) != 2 {
		return time.Time{}, "", false
	}
	n, err := strconv.ParseInt(fs[0], 10, 64)
	if err != nil {
		return time.Time{}, "", false
	}
	return time.Unix(n, 0), fs[1], true
}

// ---- queries (JSON keys vary in case between flyctl versions)

func lower(m map[string]any) map[string]any {
	o := make(map[string]any, len(m))
	for k, v := range m {
		o[strings.ToLower(k)] = v
	}
	return o
}

func (f *Fly) jsonList(ctx context.Context, what string, args ...string) ([]map[string]any, error) {
	r := f.run(ctx, quick, "", args...)
	if r.err != nil {
		return nil, f.fail(what, r)
	}
	var raw []map[string]any
	if err := json.Unmarshal([]byte(r.out), &raw); err != nil {
		if strings.TrimSpace(r.out) == "null" {
			return nil, nil
		}
		// Blank output is not "no entries": flyctl prints [] or null for those, so blank means it failed quietly.
		return nil, backend.Errf(backend.ExitBackend, "", "%s: could not read flyctl's JSON: %v", what, err)
	}
	for i := range raw {
		raw[i] = lower(raw[i])
	}
	return raw, nil
}

func str(m map[string]any, k string) string { s, _ := m[k].(string); return s }

// apps lists every app name in the account. An error means "unknown", never "none": callers must not create on error.
func (f *Fly) apps(ctx context.Context) ([]string, error) {
	l, err := f.jsonList(ctx, "fly apps list", "apps", "list", "--json")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, a := range l {
		if n := str(a, "name"); n != "" {
			names = append(names, n)
		}
	}
	return names, nil
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// ipv4 returns the app's IPv4 address, or "" when it has none. An error means the list is unknown, and the
// caller must not allocate: a second allocation would bill for a second address.
func (f *Fly) ipv4(ctx context.Context, app string) (string, error) {
	l, err := f.jsonList(ctx, "fly ips list", "ips", "list", "-a", app, "--json")
	if err != nil {
		return "", err
	}
	for _, ip := range l {
		if str(ip, "type") == "v4" && str(ip, "address") != "" {
			return str(ip, "address"), nil
		}
	}
	return "", nil
}

func (f *Fly) machineStates(ctx context.Context, app string) ([]string, error) {
	l, err := f.jsonList(ctx, "fly machine list", "machine", "list", "-a", app, "--json")
	if err != nil {
		return nil, err
	}
	var st []string
	for _, m := range l {
		st = append(st, str(m, "state"))
	}
	return st, nil
}

func healthy(states []string) bool {
	for _, s := range states {
		switch s {
		case "started", "stopped", "suspended", "starting":
			return true
		}
	}
	return false
}

// ---- region

// Candidates are the regions region auto may pick: the ones this tool provisions that Fly's own listing
// still offers. flyctl omits retired regions from the listing, so absence counts as unavailable. When the
// listing cannot be read, all of the provisionable regions stay candidates.
func (f *Fly) Candidates(ctx context.Context) []netinfo.Region {
	l, err := f.jsonList(ctx, "fly platform regions", "platform", "regions", "--json")
	if err != nil || len(l) == 0 {
		return netinfo.Provisionable
	}
	live := map[string]bool{}
	for _, r := range l {
		if d, _ := r["deprecated"].(bool); !d {
			live[str(r, "code")] = true
		}
	}
	var keep []netinfo.Region
	for _, r := range netinfo.Provisionable {
		if live[r.Code] {
			keep = append(keep, r)
		}
	}
	if len(keep) == 0 {
		return netinfo.Provisionable
	}
	return keep
}

func (f *Fly) resolveRegion(ctx context.Context) (string, error) {
	if r := strings.ToLower(f.Region); r != "" && r != "auto" {
		if !regexp.MustCompile(`^[a-z]{3}$`).MatchString(r) {
			return "", backend.Errf(backend.ExitUsage, "satmux-flight config set fly.region lhr", "fly.region %q is not a three-letter Fly region code", f.Region)
		}
		return r, nil
	}
	regions := f.Candidates(ctx)
	lookup := f.Exit
	if lookup == nil {
		lookup = netinfo.Lookup
	}
	info, err := lookup(ctx)
	if err != nil || !info.HasLoc {
		f.logf("could not find the internet exit (%v); using %s", err, regions[0].Code)
		return regions[0].Code, nil
	}
	r := netinfo.Nearest(regions, info.Lat, info.Lon)
	f.logf("internet exit %s (%s, %s) -> region %s", info.Org, info.City, info.Country, r.Code)
	return r.Code, nil
}

// ---- deploy

func (f *Fly) image() string {
	if f.Image != "" {
		return f.Image
	}
	if f.Version == "" || f.Version == "dev" {
		return "ghcr.io/alexg0/satmux-flight:latest"
	}
	return "ghcr.io/alexg0/satmux-flight:v" + strings.TrimPrefix(f.Version, "v")
}

func (f *Fly) deploy(ctx context.Context, app, region string) error {
	if err := os.MkdirAll(f.dir(), 0o700); err != nil {
		return err
	}
	build := f.Image == "build"
	r := strings.NewReplacer("@APP@", app, "@REGION@", region, "@PORT@", strconv.Itoa(f.Port), "@MEM@", strconv.Itoa(f.MemoryMB))
	toml := r.Replace(tomlTmpl)
	args := []string{"deploy", "-a", app, "--config", "fly.toml", "--ha=false", "--yes", "--regions", region}
	if build {
		if f.LinuxBinary == "" {
			return backend.Errf(backend.ExitUsage, "set SATMUX_FLIGHT_LINUX_BINARY to a linux build of satmux-flight", "fly.image = \"build\" needs a Linux binary to put in the image")
		}
		bdir := filepath.Join(f.dir(), "build")
		if err := os.MkdirAll(bdir, 0o700); err != nil {
			return err
		}
		bin, err := os.ReadFile(f.LinuxBinary)
		if err != nil {
			return backend.Errf(backend.ExitUsage, "", "cannot read the Linux binary: %v", err)
		}
		if err := os.WriteFile(filepath.Join(bdir, "satmux-flight"), bin, 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(bdir, "Dockerfile"), []byte(strings.ReplaceAll(dockerfile, "@PORT@", strconv.Itoa(f.Port))), 0o600); err != nil {
			return err
		}
		toml += "\n[build]\n  dockerfile = \"Dockerfile\"\n"
		if err := os.WriteFile(filepath.Join(bdir, "fly.toml"), []byte(toml), 0o600); err != nil {
			return err
		}
		res := f.runDir(ctx, slow, bdir, "", args...)
		if res.err != nil {
			return f.fail("fly deploy", res)
		}
		return nil
	}
	if err := os.WriteFile(filepath.Join(f.dir(), "fly.toml"), []byte(toml), 0o600); err != nil {
		return err
	}
	res := f.run(ctx, slow, "", append(args, "--image", f.image())...)
	if res.err != nil {
		return f.fail("fly deploy", res)
	}
	return nil
}

// ---- verbs

// Up finds or creates the node. See the package comment for the invariants.
func (f *Fly) Up(ctx context.Context, key string) (backend.Endpoint, error) {
	unlock, err := f.lock()
	if err != nil {
		return backend.Endpoint{}, err
	}
	defer unlock()

	existing, err := f.apps(ctx)
	if err != nil {
		return backend.Endpoint{}, err // cannot see Fly: never guess "none" and create a duplicate
	}
	app := f.Current()
	if app != "" && !contains(existing, app) {
		f.logf("%s no longer exists on Fly", app)
		_ = os.Remove(filepath.Join(f.dir(), "current-app"))
		f.disown(app)
		app = ""
	}
	if app == "" { // adopt a node of ours that the state lost track of, rather than make a second
		for _, n := range existing {
			if NameRE.MatchString(n) && f.owned(n) {
				app = n
				_ = f.writeFile("current-app", app)
				break
			}
		}
	}
	if at, pendApp, ok := f.pending(); ok {
		if !at.After(f.now()) && pendApp == app {
			f.logf("%s was due for deletion at %s; deleting it and starting fresh", app, at.Format("15:04"))
			if err := f.destroyApp(ctx, app, false); err != nil {
				return backend.Endpoint{}, err
			}
			app = ""
		} else {
			f.logf("pending delete cancelled")
		}
		_ = os.Remove(filepath.Join(f.dir(), "destroy-at"))
	}

	region := ""
	if app == "" {
		if region, err = f.resolveRegion(ctx); err != nil {
			return backend.Endpoint{}, err
		}
		var b [3]byte
		if _, err := rand.Read(b[:]); err != nil {
			return backend.Endpoint{}, err
		}
		app = fmt.Sprintf("satmux-temp-%s-%s", region, hex.EncodeToString(b[:]))
		f.logf("creating %s", app)
		// Recorded before the create: if flyctl dies or times out after Fly made the app, the name is
		// still ours and still the current node, so `off` deletes it. If Fly never made it, the next up
		// sees it missing and forgets the record.
		if err := f.addOwned(app); err != nil {
			return backend.Endpoint{}, err
		}
		if err := f.writeFile("current-app", app); err != nil {
			return backend.Endpoint{}, err
		}
		if r := f.run(ctx, quick, "", "apps", "create", app, "--org", f.Org); r.err != nil {
			return backend.Endpoint{}, f.fail("fly apps create", r)
		}
	} else {
		f.logf("reusing %s", app)
		region = regionOf(app)
	}

	needDeploy := false
	if f.readFile("key-"+app) != keyHash(key) {
		// SATMUX_FLIGHT_KEY on stdin only; the value never reaches an argument list or a log.
		if r := f.run(ctx, quick, "SATMUX_FLIGHT_KEY="+key+"\n", "secrets", "import", "--stage", "-a", app); r.err != nil {
			return backend.Endpoint{}, f.fail("fly secrets import", redact(r, key))
		}
		needDeploy = true
	}
	ip, err := f.ipv4(ctx, app)
	if err != nil {
		return backend.Endpoint{}, err
	}
	if ip == "" {
		if r := f.run(ctx, quick, "", "ips", "allocate-v4", "--yes", "-a", app); r.err != nil {
			return backend.Endpoint{}, f.fail("fly ips allocate-v4", r)
		}
	}
	states, err := f.machineStates(ctx, app)
	if err != nil {
		return backend.Endpoint{}, err
	}
	if !healthy(states) {
		f.logf("%s has no runnable machine; deploying", app)
		needDeploy = true
	}
	if needDeploy {
		if err := f.deploy(ctx, app, region); err != nil {
			return backend.Endpoint{}, err
		}
		if err := f.writeFile("key-"+app, keyHash(key)); err != nil {
			return backend.Endpoint{}, err
		}
	}
	ip, err = f.ipv4(ctx, app)
	if err != nil {
		return backend.Endpoint{}, err
	}
	if ip == "" {
		return backend.Endpoint{}, backend.Errf(backend.ExitBackend, "run `satmux-flight nodes` to see it", "no IPv4 address on %s", app)
	}
	return backend.Endpoint{Host: ip, Port: f.Port, ID: app}, nil
}

func regionOf(app string) string {
	if p := strings.Split(app, "-"); len(p) == 4 {
		return p[2]
	}
	return "sjc"
}

func redact(r result, secret string) result {
	if secret == "" {
		return r
	}
	r.out = strings.ReplaceAll(r.out, secret, "[key]")
	r.errOut = strings.ReplaceAll(r.errOut, secret, "[key]")
	return r
}

// destroyApp deletes app. Without explicit it refuses anything this tool did not create.
func (f *Fly) destroyApp(ctx context.Context, app string, explicit bool) error {
	if !NameRE.MatchString(app) || (!explicit && !f.owned(app)) {
		return backend.Errf(backend.ExitBackend, "", "refusing to delete %s: satmux-flight did not create it", app)
	}
	names, err := f.apps(ctx)
	if err != nil {
		return err
	}
	if contains(names, app) {
		if r := f.run(ctx, quick, "", "apps", "destroy", app, "--yes"); r.err != nil {
			return f.fail("fly apps destroy", r)
		}
	}
	if f.Current() == app {
		_ = os.Remove(filepath.Join(f.dir(), "current-app"))
	}
	_ = os.Remove(filepath.Join(f.dir(), "key-"+app))
	f.disown(app)
	f.logf("deleted %s", app)
	return nil
}

func (f *Fly) Status(ctx context.Context) (string, error) {
	app := f.Current()
	var sb strings.Builder
	if app == "" {
		sb.WriteString("node: none")
	} else {
		names, err := f.apps(ctx)
		if err != nil {
			return "", err
		}
		if !contains(names, app) {
			fmt.Fprintf(&sb, "node: %s recorded but missing on Fly", app)
		} else {
			st, _ := f.machineStates(ctx, app)
			if len(st) == 0 {
				st = []string{"no machine"}
			}
			ip, _ := f.ipv4(ctx, app)
			fmt.Fprintf(&sb, "node: %s ipv4 %s port %d, machine %s", app, ip, f.Port, strings.Join(st, ","))
		}
	}
	if at, a, ok := f.pending(); ok {
		state := "scheduled"
		if !at.After(f.now()) {
			state = "overdue"
		}
		fmt.Fprintf(&sb, "\ndelete: %s %s for %s", a, state, at.Format("2006-01-02 15:04"))
	}
	return sb.String(), nil
}

// Down schedules the delete (or deletes now when delay is 0).
func (f *Fly) Down(ctx context.Context, delay time.Duration) (string, error) {
	unlock, err := f.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	app := f.Current()
	if app == "" {
		return "no satmux-flight node to delete", nil
	}
	if delay <= 0 {
		if err := f.destroyApp(ctx, app, false); err != nil {
			return "", err
		}
		_ = os.Remove(filepath.Join(f.dir(), "destroy-at"))
		return "deleted " + app, nil
	}
	at := f.now().Add(delay)
	if err := f.writeFile("destroy-at", fmt.Sprintf("%d %s", at.Unix(), app)); err != nil {
		return "", err
	}
	if f.Spawn != nil {
		if err := f.Spawn(); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%s will be deleted at %s; `satmux-flight up` before then cancels it", app, at.Format("15:04")), nil
}

func (f *Fly) Destroy(ctx context.Context) error {
	unlock, err := f.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if app := f.Current(); app != "" {
		_ = os.Remove(filepath.Join(f.dir(), "destroy-at"))
		return f.destroyApp(ctx, app, false)
	}
	return nil
}

// Reap does one pass of the delayed delete. It reports whether a delete is still pending. A failed delete
// is retried a minute later, so a Fly API hiccup does not leave the node running.
func (f *Fly) Reap(ctx context.Context) (pending bool, err error) {
	unlock, err := f.lock()
	if err != nil {
		return true, err
	}
	defer unlock()
	at, app, ok := f.pending()
	if !ok {
		return false, nil
	}
	if at.After(f.now()) {
		return true, nil
	}
	if err := f.destroyApp(ctx, app, false); err != nil {
		_ = f.writeFile("destroy-at", fmt.Sprintf("%d %s", f.now().Add(time.Minute).Unix(), app))
		return true, err
	}
	_ = os.Remove(filepath.Join(f.dir(), "destroy-at"))
	return false, nil
}

// Node is one satmux node on the account.
type Node struct {
	App      string
	Current  bool
	Owned    bool
	Leftover bool // not the current node
}

// Nodes lists every app whose name looks like ours. Apps made by the old shell scripts are leftovers too.
func (f *Fly) Nodes(ctx context.Context) ([]Node, error) {
	names, err := f.apps(ctx)
	if err != nil {
		return nil, err
	}
	cur := f.Current()
	var out []Node
	for _, n := range names {
		if NameRE.MatchString(n) {
			out = append(out, Node{App: n, Current: n == cur, Owned: f.owned(n), Leftover: n != cur})
		}
	}
	return out, nil
}

// DeleteLeftovers deletes the named nodes, and only those. The caller lists leftovers, the user confirms that
// exact list, and this call re-reads Fly and skips any name that is no longer a leftover (it became the current
// node, or is already gone), so a node created between the listing and the confirmation is never deleted.
func (f *Fly) DeleteLeftovers(ctx context.Context, confirmed []string) ([]string, error) {
	unlock, err := f.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	nodes, err := f.Nodes(ctx)
	if err != nil {
		return nil, err
	}
	var gone []string
	for _, n := range nodes {
		if !n.Leftover || !contains(confirmed, n.App) {
			continue
		}
		if err := f.destroyApp(ctx, n.App, true); err != nil {
			return gone, err
		}
		gone = append(gone, n.App)
	}
	return gone, nil
}
