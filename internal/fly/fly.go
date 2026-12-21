// Package fly runs the relay as one small Fly Machine through the flyctl command.
//
// It never logs in on its own and never creates a second app while one exists. Only apps named
// satmux-temp-<region>-<6 hex> that this tool created (recorded in the state folder) are deleted
// by off and the delayed delete, and Sweep deletes others only by the stopped-for rule; `nodes --delete` is the one place the user can ask for others by name. The one kept node,
// satmux-kept-<region>-<6 hex>, is deleted only at its expiry (by the computer that made it), a day after its
// deadline by any computer's Sweep, or by DropKept, never by `nodes --delete`. Sweep also deletes a throwaway
// node of any computer once every machine in it has been stopped for fly.leftover_after.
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
	"github.com/alexg0/satmux-flight/internal/keys"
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
	Bin    string // flyctl; empty means look for fly, then flyctl, on PATH
	Org    string
	Region string // "auto" or a code
	// KeptRegion is the region of a new kept node: "auto" or a code (fly.kept_region).
	KeptRegion string
	// Temp makes Up ignore a kept node and make a throwaway one (up --temp).
	Temp bool
	// KeptTTL is how long a new kept node lives before it is deleted unless extended; zero means DefaultKeptTTL.
	KeptTTL time.Duration
	// KeptFor, when set, starts a fresh period of this length for the kept node `Keep` makes or finds.
	KeptFor time.Duration
	// RenewKept names the kept app a running client already uses. Up then renews exactly that app and fails
	// rather than make or reach any other node.
	RenewKept string
	Image     string // "" means the release image for Version; "build" builds one from LinuxBinary
	Version   string
	MemoryMB  int
	Port      int
	StateDir  string // the backend keeps its files under StateDir/fly
	// LinuxBinary is copied into the image when Image is "build".
	LinuxBinary string
	// PhoneKey, when set, makes every node (throwaway or kept) get the sing-box machine that Hiddify uses, with
	// this Shadowsocks 2022 key. PhoneRequired makes a failure to add it fail the start.
	PhoneKey      string
	PhoneRequired bool
	// LeftoverAfter is how long every machine of a throwaway node must have been stopped before any computer
	// deletes it (fly.leftover_after); zero means DefaultLeftoverAfter.
	LeftoverAfter time.Duration
	// Held reports that the caller holds the node for review, so a delayed delete must leave it alone.
	Held func() bool
	// KeepOverdue makes Up reuse an app whose scheduled delete has come due instead of deleting it first, for a
	// start that follows a hold.
	KeepOverdue bool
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
func (f *Fly) disown(app string) { _ = f.disownErr(app) }

func (f *Fly) disownErr(app string) error {
	if !f.owned(app) {
		return nil
	}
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
	return os.WriteFile(filepath.Join(f.dir(), "owned-apps"), []byte(data), 0o600)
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

// settleWindow is how long an unconfirmed create or address allocation is held open: a Fly list that does not
// show it yet is not proof it never happened.
const settleWindow = 10 * time.Minute

// stamped reads a "<name> <unix time>" file.
func (f *Fly) stamped(file string) (name string, at time.Time) {
	fs := strings.Fields(f.readFile(file))
	if len(fs) != 2 {
		return "", time.Time{}
	}
	n, err := strconv.ParseInt(fs[1], 10, 64)
	if err != nil {
		return "", time.Time{}
	}
	return fs[0], time.Unix(n, 0)
}

func (f *Fly) stamp(file, name string) error {
	return f.writeFile(file, fmt.Sprintf("%s %d", name, f.now().Unix()))
}

// reconcile settles an interrupted create against Fly's app list. A proposed name that shows up proves an app
// of that name exists, not that this tool made it, so it is never adopted: the proposal stays open and is
// reported as unverified until the person deletes that app (`nodes --delete`), and no second app is made
// meanwhile. One that does not show yet also stays open; only the person's confirmation (ForgetUnconfirmed)
// ends it, so an automatic retry can never repeat a create that may have happened.
func (f *Fly) reconcile(rows [][2]string) (open string, appeared bool) {
	return f.reconcileFile(rows, "create-proposal")
}

func (f *Fly) reconcileFile(rows [][2]string, file string) (open string, appeared bool) {
	p, _ := f.stamped(file)
	if p == "" {
		return "", false
	}
	for _, r := range rows {
		if r[0] == p {
			return p, true
		}
	}
	return p, false
}

// ExpiredProposal names an unconfirmed create (of a temp node, or of the kept node) that Fly's list still does
// not show after settleWindow, or "".
func (f *Fly) ExpiredProposal(ctx context.Context) (string, error) {
	_, name, err := f.expired(ctx)
	return name, err
}

func (f *Fly) expired(ctx context.Context) (file, name string, err error) {
	var rows [][2]string
	read := false
	for _, file := range []string{"create-proposal", keptProposal} {
		p, at := f.stamped(file)
		if p == "" || f.now().Sub(at) < settleWindow {
			continue
		}
		if !read {
			if rows, err = f.appRows(ctx); err != nil {
				return "", "", err
			}
			read = true
		}
		listed := false
		for _, r := range rows {
			listed = listed || r[0] == p
		}
		if !listed { // a listed one is a leftover: deleting it settles the proposal
			return file, p, nil
		}
	}
	return "", "", nil
}

// ForgetUnconfirmed drops the proposal ExpiredProposal named, once the person has confirmed it. No automatic
// step, rollback or timed delete ever forgets one. A failed write is an error, so the hold is never half-lifted.
func (f *Fly) ForgetUnconfirmed(ctx context.Context, name string) error {
	unlock, err := f.lock()
	if err != nil {
		return err
	}
	defer unlock()
	file, cur, err := f.expired(ctx)
	if err != nil || cur == "" || cur != name {
		if err == nil {
			err = fmt.Errorf("the unconfirmed create of %s is no longer expired and unseen", name)
		}
		return err
	}
	if err := os.Remove(filepath.Join(f.dir(), file)); err != nil {
		return fmt.Errorf("could not forget the unconfirmed create of %s: %w", name, err)
	}
	return nil
}

// unverified is the error for an open proposal.
func unverified(open string, appeared bool) error {
	if appeared {
		return backend.Errf(backend.ExitBackend, "if that app is yours, delete it with `satmux-flight nodes --delete`, then run `up` again",
			"an app named %s exists, but this tool cannot prove it made it, so it is neither used nor deleted", open)
	}
	return backend.Errf(backend.ExitBackend, "wait a few minutes and run `satmux-flight up` again; if it never appears, run `satmux-flight nodes --delete` after ten minutes",
		"an earlier create of %s was not confirmed; no second app is made until it is", open)
}

// sameApp is true when app is in the list and still has the id recorded when this tool made it. Without a
// recorded id nothing proves it is ours, so it is never the same app.
func (f *Fly) sameApp(rows [][2]string, app string) bool {
	rec := f.readFile("id-" + app)
	if rec == "" {
		return false
	}
	for _, r := range rows {
		if r[0] == app {
			return rec == r[1]
		}
	}
	return false
}

// allocFile holds a pending IPv4 request for one app. It records that app's id, so it is read only for that
// app and never touched by another app's reads, requests or deletion.
func (f *Fly) allocFile(app string) string { return "alloc-pending-" + app }

// idUnreadable is true when app is listed but either its id on Fly or the id this tool recorded is empty:
// the app is visible yet cannot be compared, which is neither a deletion nor a replacement.
func (f *Fly) idUnreadable(rows [][2]string, app string) bool {
	for _, r := range rows {
		if r[0] == app {
			return r[1] == "" || f.readFile("id-"+app) == ""
		}
	}
	return false
}

// recordID keeps Fly's id for an app of ours; later deletes act only on the app that still has this id.
func (f *Fly) recordID(app, id string) error {
	if id == "" {
		return fmt.Errorf("Fly gave no id for %s, so it cannot be told apart from another app of that name", app)
	}
	return f.writeFile("id-"+app, id)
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
	rows, err := f.appRows(ctx)
	var names []string
	for _, r := range rows {
		names = append(names, r[0])
	}
	return names, err
}

// appRows lists each app as {name, id}. The id tells a replacement made under a reused name from the app a
// person was shown.
func (f *Fly) appRows(ctx context.Context) ([][2]string, error) {
	l, err := f.jsonList(ctx, "fly apps list", "apps", "list", "--json")
	if err != nil {
		return nil, err
	}
	var rows [][2]string
	for _, a := range l {
		n := str(a, "name")
		if n == "" {
			return nil, backend.Errf(backend.ExitBackend, "", "fly apps list: an entry has no name, so the list cannot be trusted")
		}
		rows = append(rows, [2]string{n, str(a, "id")})
	}
	return rows, nil
}

func confirmedNode(confirmed []Node, n Node) bool {
	for _, c := range confirmed {
		if c.App == n.App && c.ID == n.ID {
			return true
		}
	}
	return false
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
	found := ""
	for _, ip := range l {
		if str(ip, "type") == "" || str(ip, "address") == "" {
			return "", backend.Errf(backend.ExitBackend, "", "fly ips list: an entry has no type or address, so the list cannot be trusted")
		}
		if str(ip, "type") == "v4" && found == "" {
			found = str(ip, "address")
		}
	}
	return found, nil
}

func (f *Fly) machineStates(ctx context.Context, app string) ([]string, error) {
	l, err := f.jsonList(ctx, "fly machine list", "machine", "list", "-a", app, "--json")
	if err != nil {
		return nil, err
	}
	var st []string
	for _, m := range l {
		if str(m, "name") == PhoneMachineName {
			continue // the phone server is not the relay: it must not make a relay-less app look healthy
		}
		if str(m, "state") == "" {
			return nil, backend.Errf(backend.ExitBackend, "", "fly machine list: a machine has no state, so the list cannot be trusted")
		}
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
// still offers. flyctl omits retired regions from the listing, so absence counts as unavailable, and a
// successful listing is final: none left means none. Only an unreadable listing falls back to all of them.
func (f *Fly) Candidates(ctx context.Context) []netinfo.Region {
	l, err := f.jsonList(ctx, "fly platform regions", "platform", "regions", "--json")
	if err != nil {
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
	return keep
}

func (f *Fly) resolveRegion(ctx context.Context) (string, error) {
	return f.resolveRegionOf(ctx, f.Region, "fly.region")
}

// resolveRegionOf turns a setting (auto or a code, named key in messages) into a region code.
func (f *Fly) resolveRegionOf(ctx context.Context, value, key string) (string, error) {
	if r := strings.ToLower(value); r != "" && r != "auto" {
		if !regexp.MustCompile(`^[a-z]{3}$`).MatchString(r) {
			return "", backend.Errf(backend.ExitUsage, "satmux-flight config set "+key+" lhr", "%s %q is not a three-letter Fly region code", key, value)
		}
		return r, nil
	}
	regions := f.Candidates(ctx)
	if len(regions) == 0 {
		return "", backend.Errf(backend.ExitBackend, "pick a region Fly offers with `satmux-flight config set "+key+" <code>`",
			"Fly's region list has none of the regions this tool provisions")
	}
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
	r := strings.NewReplacer("@APP@", app, "@REGION@", region, "@PORT@", strconv.Itoa(f.portFor(app)), "@MEM@", strconv.Itoa(f.memoryFor(app)))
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
		if err := os.WriteFile(filepath.Join(bdir, "Dockerfile"), []byte(strings.ReplaceAll(dockerfile, "@PORT@", strconv.Itoa(f.portFor(app)))), 0o600); err != nil {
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
	created := false
	ep, err := f.up(ctx, key, &created)
	if err != nil && created {
		return ep, backend.MarkAcquired(err)
	}
	ep.Created = created
	return ep, err
}

// up does the work of Up. It sets created once this call has confirmed a new app that is recorded as ours, so
// the caller can undo exactly that and nothing it merely found.
func (f *Fly) up(ctx context.Context, key string, created *bool) (backend.Endpoint, error) {
	unlock, err := f.lock()
	if err != nil {
		return backend.Endpoint{}, err
	}
	defer unlock()

	rows, err := f.appRows(ctx)
	if err != nil {
		return backend.Endpoint{}, err // cannot see Fly: never guess "none" and create a duplicate
	}
	if !f.Temp {
		ep, ok, err := f.upKept(ctx, rows, key)
		if f.RenewKept != "" && err == nil && (!ok || ep.ID != f.RenewKept) {
			e := backend.Errf(backend.ExitBackend, "run `satmux-flight off`, then `satmux-flight up`",
				"the running client uses the kept node %s, which can no longer be reused (it is gone, replaced or keyed differently); nothing was changed", f.RenewKept)
			e.Untouched = true
			return backend.Endpoint{}, e
		}
		if ok || err != nil {
			return ep, err
		}
	}
	if kk, derr := keys.Decode(key); derr == nil && !kk.HasPrivate() {
		// A throwaway node's relay needs the private key; refuse before anything is created or paid for.
		e := backend.Errf(backend.ExitUsage, "delete the relay key file to make a new one, or restore the key it was made with",
			"this computer's relay key has no private part, so a relay cannot start with it; nothing was changed")
		e.Untouched = true
		return backend.Endpoint{}, e
	}
	if open, appeared := f.reconcile(rows); open != "" {
		return backend.Endpoint{}, unverified(open, appeared)
	}
	var existing []string
	for _, r := range rows {
		existing = append(existing, r[0])
	}
	app := f.Current()
	if app != "" && f.idUnreadable(rows, app) {
		// The name is listed but Fly gave no id for it: that is neither a replacement nor a deletion, so the
		// record is kept and no second app is made until a good read can tell.
		return backend.Endpoint{}, backend.Errf(backend.ExitBackend, "run `satmux-flight up` again in a moment",
			"%s is listed on Fly but its id is missing here or on Fly, so it cannot be checked against the app this tool made; nothing was changed", app)
	}
	if app != "" && !f.sameApp(rows, app) {
		f.logf("%s no longer exists on Fly, or is a different app now", app)
		_ = os.Remove(filepath.Join(f.dir(), "current-app"))
		f.disown(app)
		app = ""
	}
	if app == "" { // adopt a node of ours that the state lost track of, rather than make a second
		for _, n := range existing {
			if NameRE.MatchString(n) && f.owned(n) && f.idUnreadable(rows, n) {
				// Listed under a name this tool made, but an id is missing: neither ours nor foreign, so no
				// second app until a good read can tell.
				return backend.Endpoint{}, backend.Errf(backend.ExitBackend, "run `satmux-flight up` again in a moment",
					"%s is listed on Fly but its id is missing here or on Fly, so it cannot be checked against the app this tool made; nothing was changed", n)
			}
			if NameRE.MatchString(n) && f.owned(n) && f.sameApp(rows, n) {
				app = n
				_ = f.writeFile("current-app", app)
				break
			}
		}
	}
	if at, pendApp, ok := f.pending(); ok {
		if !at.After(f.now()) && pendApp == app && !f.KeepOverdue {
			f.logf("%s was due for deletion at %s; deleting it and starting fresh", app, at.Format("15:04"))
			if err := f.destroyApp(ctx, app, "", false); err != nil {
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
		var cerr error
		if app, cerr = f.createApp(ctx, existing, "satmux-temp", region, "current-app"); cerr != nil {
			return backend.Endpoint{}, cerr
		}
		*created = true
	} else {
		f.logf("reusing %s", app)
		region = regionOf(app)
	}

	ip, err := f.provision(ctx, app, region, key)
	if err != nil {
		return backend.Endpoint{}, err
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

// destroyApp deletes app. Without explicit it refuses anything this tool did not create. Either way it acts
// only on the app that has the identity on record: the id kept when this tool created it, or, for
// an explicit delete, the id the person was shown (which must exist). A different app under the same name is
// left untouched.
func (f *Fly) destroyApp(ctx context.Context, app, shownID string, explicit bool) error {
	// A kept node never matches NameRE, so off, the delayed delete, the reaper and `nodes --delete` cannot end it;
	// only DropKept does.
	if !NameRE.MatchString(app) || (!explicit && !f.owned(app)) {
		return backend.Errf(backend.ExitBackend, "", "refusing to delete %s: satmux-flight did not create it", app)
	}
	rows, err := f.appRows(ctx)
	if err != nil {
		return err
	}
	for _, r := range rows {
		if r[0] != app {
			continue
		}
		want := f.readFile("id-" + app)
		if !explicit && want == "" {
			return backend.Errf(backend.ExitBackend, "run `satmux-flight nodes` to see it", "refusing to delete %s: no id was recorded when it was created, so it cannot be told apart from another app of that name", app)
		}
		if explicit {
			want = shownID
			if want == "" {
				return backend.Errf(backend.ExitBackend, "", "refusing to delete %s: Fly gave no id to confirm it is the app you were shown", app)
			}
		}
		if want != "" && r[1] != want {
			return backend.Errf(backend.ExitBackend, "run `satmux-flight nodes` to see it", "refusing to delete %s: it is not the app this tool knows under that name", app)
		}
		if r := f.run(ctx, quick, "", "apps", "destroy", app, "--yes"); r.err != nil {
			return f.fail("fly apps destroy", r)
		}
	}
	if f.Current() == app {
		_ = os.Remove(filepath.Join(f.dir(), "current-app"))
	}
	_ = os.Remove(filepath.Join(f.dir(), "key-"+app))
	_ = os.Remove(filepath.Join(f.dir(), "id-"+app))
	_ = os.Remove(filepath.Join(f.dir(), f.allocFile(app)))
	f.disown(app)
	f.logf("deleted %s", app)
	return nil
}

func (f *Fly) Status(ctx context.Context) (string, error) {
	return f.StatusFrom(ctx, f.appRows)
}

// StatusFrom is Status reading the app list through rowsOf, so a caller that already has the list does not read
// it again. rowsOf is called only when the status needs it.
func (f *Fly) StatusFrom(ctx context.Context, rowsOf func(context.Context) ([][2]string, error)) (string, error) {
	app := f.Current()
	var sb strings.Builder
	if app == "" {
		sb.WriteString("node: none")
		// With no current-app pointer, a listed app from the ownership journal whose id cannot be compared
		// still blocks a new one (see Up): say so rather than "none".
		if f.readFile("owned-apps") != "" {
			rows, err := rowsOf(ctx)
			if err != nil {
				return "", err
			}
			for _, r := range rows {
				if NameRE.MatchString(r[0]) && f.owned(r[0]) && f.idUnreadable(rows, r[0]) {
					fmt.Fprintf(&sb, " recorded, but %s is listed on Fly and could not be verified (an id is missing here or on Fly); it blocks a new node until it can be", r[0])
				}
			}
		}
	} else {
		rows, err := rowsOf(ctx)
		if err != nil {
			return "", err
		}
		if f.idUnreadable(rows, app) {
			fmt.Fprintf(&sb, "node: %s is listed on Fly but could not be verified as the app this tool made (an id is missing here or on Fly)", app)
		} else if !f.sameApp(rows, app) {
			fmt.Fprintf(&sb, "node: %s recorded but missing on Fly, or no longer the app this tool made", app)
		} else {
			st, err := f.machineStates(ctx, app)
			if err != nil {
				return "", err
			}
			if len(st) == 0 {
				st = []string{"no machine"}
			}
			ip, err := f.ipv4(ctx, app)
			if err != nil {
				return "", err
			}
			fmt.Fprintf(&sb, "node: %s ipv4 %s port %d, machine %s", app, ip, f.Port, strings.Join(st, ","))
		}
	}
	if k := f.Kept(); k != nil {
		fmt.Fprintf(&sb, "\nkept: %s %s port %d, expires %s", k.App, k.Host, k.Port, expiryOf(k))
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
	if f.readFile("create-proposal") != "" {
		rows, err := f.appRows(ctx)
		if err != nil {
			return "", err
		}
		// An unconfirmed create is a cleanup still owed: it is reported as an error so the caller keeps its
		// retry state, and is forgotten only once the settle window has passed.
		if open, appeared := f.reconcile(rows); open != "" {
			return "", unverified(open, appeared)
		}
	}
	app := f.Current()
	if app == "" {
		if k := f.Kept(); k != nil {
			return "no temporary node to delete; the kept node " + k.App + " stays (" + KeptIdleCost + "); `satmux-flight node drop` deletes it", nil
		}
		return "no satmux-flight node to delete", nil
	}
	if delay <= 0 {
		if err := f.destroyApp(ctx, app, "", false); err != nil {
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
	return fmt.Sprintf("%s will be deleted at %s; `satmux-flight up` (with no kept node, or `up --temp`) before then cancels it", app, at.Format("15:04")), nil
}

func (f *Fly) Destroy(ctx context.Context) error {
	unlock, err := f.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if app := f.Current(); app != "" {
		_ = os.Remove(filepath.Join(f.dir(), "destroy-at"))
		return f.destroyApp(ctx, app, "", false)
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
	kp, kerr := f.reapKept(ctx)
	tp, terr := f.reapTemp(ctx)
	if terr == nil {
		terr = kerr
	}
	return kp || tp, terr
}

// reapKept deletes the kept node at its expiry, on the computer that made it. It reports whether the expiry is
// still ahead. An app that cannot be confirmed as the one this tool made is left alone and its record kept.
func (f *Fly) reapKept(ctx context.Context) (pending bool, err error) {
	if _, err := f.restorePointer(); err != nil {
		return true, fmt.Errorf("the kept node's lifecycle record cannot be used, so its deletion is still owed: %w", err)
	}
	k := f.Kept()
	if k == nil {
		return false, nil
	}
	if errors.Is(k.Damaged, errNoLifecycle) {
		return false, nil // nothing records a deadline or a maker for it: there is no deletion this computer owes
	}
	if k.Damaged != nil {
		// Who may delete the node and when are unknown, so the deletion stays owed and is reported on every
		// pass until the record is repaired or forgotten (`node drop --forget`).
		return true, fmt.Errorf("the kept node %s has a lifecycle record this computer cannot read, so its deletion is still owed: %w", k.App, k.Damaged)
	}
	if !k.Maker || k.DeleteAt.IsZero() {
		return false, nil
	}
	if f.now().Before(k.DeleteAt) {
		return true, nil
	}
	rows, err := f.appRows(ctx)
	if err != nil {
		return true, err
	}
	if f.idUnreadable(rows, k.App) || !f.sameApp(rows, k.App) {
		// A list that does not show the app is not proof it is gone: this login or token may be unable to see
		// it, and a hidden app still bills. The deletion stays owed and is tried again for a day after the
		// expiry; after that the record stays for `node drop --forget` and the person is told.
		if f.now().Before(k.DeleteAt.Add(keptRetryFor)) {
			return true, nil
		}
		f.logf("the kept node %s expired but Fly did not show the app this tool made for a day; it was not deleted and its record was kept (`satmux-flight node drop` or `node drop --forget`)", k.App)
		return false, nil
	}
	if r := f.run(ctx, quick, "", "apps", "destroy", k.App, "--yes"); r.err != nil {
		return true, f.fail("fly apps destroy", r)
	}
	if err := f.forgetKept(k.App); err != nil {
		f.logf("the kept node %s was deleted at its expiry, but this computer could not clear its record: %v (`satmux-flight node drop --forget` clears it)", k.App, err)
		return false, nil
	}
	f.logf("the kept node %s reached its expiry and was deleted", k.App)
	return false, nil
}

// keptRetryFor is how long past its expiry the reaper keeps looking for a kept app it cannot see.
const keptRetryFor = 24 * time.Hour

func (f *Fly) reapTemp(ctx context.Context) (pending bool, err error) {
	at, app, ok := f.pending()
	if !ok {
		return false, nil
	}
	if KeptNameRE.MatchString(app) {
		// A kept node is never on a delete schedule; a record that says so is stale and is dropped, not run.
		f.logf("%s is a kept node; the scheduled delete was discarded", app)
		_ = os.Remove(filepath.Join(f.dir(), "destroy-at"))
		return false, nil
	}
	if at.After(f.now()) {
		return true, nil
	}
	if f.Held != nil && f.Held() {
		// The schedule stays on file; the hold, not the clock, decides until it is released or an up succeeds.
		f.logf("%s is held for review, so its scheduled delete was not run", app)
		return false, nil
	}
	if err := f.destroyApp(ctx, app, "", false); err != nil {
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
	// Unverified: listed, and recorded as ours or current, but an id is missing here or on Fly.
	Unverified bool
	ID         string // Fly's id for the app, empty when flyctl gave none
}

// Nodes lists every app whose name looks like ours. Apps made by the old shell scripts are leftovers too.
func (f *Fly) Nodes(ctx context.Context) ([]Node, error) {
	rows, err := f.appRows(ctx)
	if err != nil {
		return nil, err
	}
	return f.nodesFrom(rows), nil
}

// Overview lists the temp nodes and the kept node from one read of Fly's app list, so a failing second read can
// never hide the temp nodes.
func (f *Fly) Overview(ctx context.Context) ([]Node, KeptState, error) {
	rows, err := f.appRows(ctx)
	if err != nil {
		return nil, KeptState{}, err
	}
	n, k := f.OverviewFrom(rows)
	return n, k, nil
}

// Apps reads Fly's app list as {name, id} rows.
func (f *Fly) Apps(ctx context.Context) ([][2]string, error) { return f.appRows(ctx) }

// OverviewFrom is Overview for a list already read.
func (f *Fly) OverviewFrom(rows [][2]string) ([]Node, KeptState) {
	return f.nodesFrom(rows), f.keptStateFrom(rows)
}

func (f *Fly) nodesFrom(rows [][2]string) []Node {
	cur := f.Current()
	var out []Node
	for _, r := range rows {
		if n := r[0]; NameRE.MatchString(n) {
			out = append(out, Node{App: n, ID: r[1], Unverified: (f.owned(n) || n == cur) && f.idUnreadable(rows, n), Current: n == cur && f.sameApp(rows, n), Owned: f.owned(n) && f.sameApp(rows, n), Leftover: !(n == cur && f.sameApp(rows, n))})
		}
	}
	return out
}

// DeleteLeftovers deletes the nodes the user confirmed, and only those. The caller lists leftovers, the user
// confirms that exact list, and this call re-reads Fly and skips any node that is no longer the same leftover
// (it became the current node, is gone, or its name now belongs to a different app), so nothing created
// between the listing and the confirmation is deleted.
func (f *Fly) DeleteLeftovers(ctx context.Context, confirmed []Node) ([]string, error) {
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
		if !n.Leftover || !confirmedNode(confirmed, n) {
			continue
		}
		if err := f.destroyApp(ctx, n.App, n.ID, true); err != nil {
			return gone, err
		}
		if p, _ := f.stamped("create-proposal"); p == n.App {
			_ = os.Remove(filepath.Join(f.dir(), "create-proposal")) // the app it proposed is gone
		}
		gone = append(gone, n.App)
	}
	return gone, nil
}

// createApp proposes a name "<prefix>-<region>-<6 hex>", creates it and, once Fly's list shows it with an id,
// records it as ours and points the pointer file at it. See reconcile for why a name is only a proposal until
// then.
func (f *Fly) createApp(ctx context.Context, existing []string, prefix, region, pointer string) (string, error) {
	app := ""
	for app == "" || contains(existing, app) { // never propose the name of an app that already exists
		var b [3]byte
		if _, err := rand.Read(b[:]); err != nil {
			return "", err
		}
		app = fmt.Sprintf("%s-%s-%s", prefix, region, hex.EncodeToString(b[:]))
	}
	f.logf("creating %s", app)
	// The name is only a proposal until the create is confirmed: if flyctl dies after Fly made the app, the
	// next up or off finds the proposal open and refuses to create another (see reconcile). A proposal
	// never makes any app ours.
	proposal := "create-proposal"
	if prefix == "satmux-kept" {
		proposal = keptProposal // an interrupted kept create must never hold the temp lifecycle
	}
	if err := f.stamp(proposal, app); err != nil {
		return "", err
	}
	if r := f.run(ctx, quick, "", "apps", "create", app, "--org", f.Org); r.err != nil {
		return "", f.fail("fly apps create", r)
	}
	// The app is ours only once Fly's list shows it with an id; until then the proposal stays open and the
	// next up or off settles it (see reconcile).
	now, err := f.appRows(ctx)
	if err != nil {
		return "", err
	}
	id := ""
	for _, r := range now {
		if r[0] == app {
			id = r[1]
		}
	}
	if id == "" {
		return "", backend.Errf(backend.ExitBackend, "wait a few minutes and run `satmux-flight up` again",
			"%s was created but Fly's list does not show it yet; it is kept pending", app)
	}
	if err := f.recordID(app, id); err != nil {
		return "", err
	}
	if err := f.addOwned(app); err != nil {
		return "", err
	}
	if err := f.writeFile(pointer, app); err != nil {
		return "", err
	}
	if prefix != "satmux-kept" {
		// A kept proposal stays open until Keep has armed the maker's deletion for this id: a stop between the
		// two would otherwise leave a matching app that no retry could ever grant that authority.
		_ = os.Remove(filepath.Join(f.dir(), proposal))
	}
	return app, nil
}

// provision makes sure app has the relay key, one dedicated IPv4 and a runnable machine, deploying when any of
// that was missing, and returns the IPv4. Temporary and kept nodes share it.
func (f *Fly) provision(ctx context.Context, app, region, key string) (string, error) {
	needDeploy := false
	if have := f.readFile("key-" + app); have != "" && have != f.keyID(app, key) {
		// Staging the new key and redeploying would replace the key of a node an earlier session may still use.
		e := backend.Errf(backend.ExitBackend,
			"restore the earlier key file; or end that app yourself with `fly apps destroy "+app+"`, then run `satmux-flight off --release` and `up` again",
			"%s was set up with a different relay key; it was left unchanged", app)
		e.Untouched = true
		return "", e
	}
	expiry, unsettled, err := f.expiryState(app)
	if err != nil {
		return "", err
	}
	if f.readFile("key-"+app) != f.keyID(app, key) || expiry != "" && unsettled {
		// SATMUX_FLIGHT_KEY on stdin only; the value never reaches an argument list or a log.
		if r := f.run(ctx, quick, "SATMUX_FLIGHT_KEY="+key+"\n"+expiry+"\n", "secrets", "import", "--stage", "-a", app); r.err != nil {
			return "", f.fail("fly secrets import", redact(r, key))
		}
		needDeploy = true
	}
	ip, err := f.ipv4(ctx, app)
	if err != nil {
		return "", err
	}
	if ip != "" {
		_ = os.Remove(filepath.Join(f.dir(), f.allocFile(app)))
	} else {
		// An allocation that failed ambiguously may still have been billed: until the list shows it, or the
		// node is ended, no second address is requested.
		if p, _ := f.stamped(f.allocFile(app)); p != "" && p == f.readFile("id-"+app) {
			return "", backend.Errf(backend.ExitBackend, "wait a few minutes and run `satmux-flight up` again; if the address never appears, check it with `fly ips list -a "+app+"`, and end the app yourself with `fly apps destroy "+app+"` and run `satmux-flight off --release`",
				"an earlier address request for %s is not confirmed yet; no second address is requested until it is", app)
		}
		if err := f.stamp(f.allocFile(app), f.readFile("id-"+app)); err != nil {
			return "", err
		}
		if r := f.run(ctx, quick, "", "ips", "allocate-v4", "--yes", "-a", app); r.err != nil {
			return "", f.fail("fly ips allocate-v4", r)
		}
	}
	states, err := f.machineStates(ctx, app)
	if err != nil {
		return "", err
	}
	if !healthy(states) {
		f.logf("%s has no runnable machine; deploying", app)
		needDeploy = true
	}
	if needDeploy {
		if err := f.deploy(ctx, app, region); err != nil {
			return "", err
		}
		if err := f.writeFile("key-"+app, f.keyID(app, key)); err != nil {
			return "", err
		}
	}
	ip, err = f.ipv4(ctx, app)
	if err != nil {
		return "", err
	}
	if ip == "" {
		return "", backend.Errf(backend.ExitBackend, "run `satmux-flight nodes` to see it", "no IPv4 address on %s", app)
	}
	if err := f.ensurePhone(ctx, app, ip); err != nil {
		return "", err
	}
	return ip, nil
}
