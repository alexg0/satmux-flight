package fly

import (
	"context"
	"errors"
	"fmt"
	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/keys"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func (r *rig) drop() (string, error) {
	r.t.Helper()
	app, id := r.f.KeptID()
	return r.f.DropKept(context.Background(), app, id)
}

func (r *rig) keep() KeptInfo {
	r.t.Helper()
	k, _, err := r.f.Keep(context.Background(), keptKey(r.t))
	if err != nil {
		r.t.Fatal(err)
	}
	return k
}

// Intent (captain): the kept node is named satmux-kept-<region>-<6 hex>, and its name never matches the
// temp-node rule that every automatic delete works from.
func TestKeptNameAndTempNameNeverOverlap(t *testing.T) {
	for name, want := range map[string][2]bool{ // {matches KeptNameRE, matches NameRE}
		"satmux-kept-lhr-0a1b2c":  {true, false},
		"satmux-temp-lhr-0a1b2c":  {false, true},
		"satmux-kept-lhr-0a1b2":   {false, false},
		"satmux-kept-lhr-0A1B2C":  {false, false},
		"satmux-kept-lh-0a1b2c":   {false, false},
		"satmux-kept-lhr-0a1b2cd": {false, false},
		"xsatmux-kept-lhr-0a1b2c": {false, false},
		"satmux-keptx-lhr-0a1b2c": {false, false},
	} {
		if got := KeptNameRE.MatchString(name); got != want[0] {
			t.Errorf("KeptNameRE(%q) = %v, want %v", name, got, want[0])
		}
		if got := NameRE.MatchString(name); got != want[1] {
			t.Errorf("NameRE(%q) = %v, want %v", name, got, want[1])
		}
	}
}

// Intent (captain): one app, SAF-2's relay on the configured port, one shared-cpu-1x 256 MB machine that stops
// and starts by itself, one dedicated IPv4; region auto at creation, fly.kept_region pins it; a second keep
// adopts instead of creating.
func TestKeepCreatesOneAppAndAdoptsItNextTime(t *testing.T) {
	r := newRig(t)
	r.f.MemoryMB = 1024 // the temp-node setting must not leak into the kept node
	k, created, err := r.f.Keep(context.Background(), keptKey(t))
	if err != nil || !created {
		t.Fatalf("keep: %v created=%v", err, created)
	}
	if !KeptNameRE.MatchString(k.App) || !strings.HasPrefix(k.App, "satmux-kept-lhr-") || k.Port != 8443 || !strings.HasPrefix(k.Host, "203.0.113.") {
		t.Errorf("kept node %+v: want satmux-kept-lhr-<6 hex> (Paris exit -> lhr) on 8443", k)
	}
	toml, _ := os.ReadFile(filepath.Join(r.f.dir(), "fly.toml"))
	for _, want := range []string{`size = "shared-cpu-1x"`, `memory = "256mb"`, `auto_stop_machines = "stop"`, "auto_start_machines = true", "internal_port = 8443", `app = "` + k.App + `"`} {
		if !strings.Contains(string(toml), want) {
			t.Errorf("fly.toml lacks %s:\n%s", want, toml)
		}
	}
	if r.count("ips allocate-v4 --yes") != 1 || r.count("deploy") != 1 || !strings.Contains(strings.Join(r.calls(), "\n"), "--ha=false") {
		t.Errorf("want one IPv4 and one single-machine deploy, calls:\n%s", strings.Join(r.calls(), "\n"))
	}
	if got := r.f.Kept(); got == nil || *got != k {
		t.Errorf("Kept() = %+v, want %+v", got, k)
	}

	k2, created2, err := r.f.Keep(context.Background(), keptKey(t))
	if err != nil || created2 || k2 != k {
		t.Fatalf("second keep: %+v created=%v err=%v", k2, created2, err)
	}
	if r.count("apps create") != 1 || r.count("deploy") != 1 || len(r.apps()) != 1 {
		t.Errorf("second keep made or deployed again; apps=%v", r.apps())
	}
}

func TestKeepRegionAutoOrPinned(t *testing.T) {
	r := newRig(t)
	r.f.KeptRegion = "nrt"
	if k := r.keep(); !strings.HasPrefix(k.App, "satmux-kept-nrt-") {
		t.Errorf("fly.kept_region = nrt gave %s", k.App)
	}
	r2 := newRig(t)
	r2.f.KeptRegion = "Tokyo"
	if _, _, err := r2.f.Keep(context.Background(), keptKey(t)); err == nil || r2.count("apps create") != 0 {
		t.Errorf("a bad region code must be refused before any app is made: %v", err)
	}
}

// Intent (captain): never a second kept app; one this tool made but lost track of is adopted, one it did not
// make is refused and never touched.
func TestKeepAdoptsOwnedAndRefusesForeign(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	if err := os.Remove(filepath.Join(r.f.dir(), "kept-app")); err != nil {
		t.Fatal(err)
	}
	k2, created, err := r.f.Keep(context.Background(), keptKey(t))
	if err != nil || created || k2.App != k.App || r.count("apps create") != 1 {
		t.Fatalf("lost pointer: %+v created=%v err=%v creates=%d", k2, created, err, r.count("apps create"))
	}

	r3 := newRig(t)
	os.WriteFile(filepath.Join(r3.fake, "apps"), []byte("satmux-kept-sjc-aaaaaa\n"), 0o600)
	if _, _, err := r3.f.Keep(context.Background(), keptKey(t)); err == nil || !strings.Contains(err.Error(), "no record of making") {
		t.Errorf("a foreign kept app must be refused: %v", err)
	}
	if r3.count("apps create") != 0 || r3.count("apps destroy") != 0 || len(r3.apps()) != 1 {
		t.Errorf("a foreign kept app was touched; apps=%v calls:\n%s", r3.apps(), strings.Join(r3.calls(), "\n"))
	}
}

// Intent (captain): off, the delayed delete, the overdue-node reaper and nodes --delete never delete a kept
// node. The reaper case has an overdue destroy-at naming the kept app, the worst a damaged state file can say.
func TestOffDelayedDeleteReaperAndLeftoversSkipKeptNode(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	ctx := context.Background()
	stillThere := func(step string) {
		t.Helper()
		if r.count("apps destroy") != 0 {
			t.Fatalf("%s destroyed an app:\n%s", step, strings.Join(r.calls(), "\n"))
		}
		if got := r.apps(); len(got) != 1 || got[0] != k.App {
			t.Fatalf("%s: apps = %v", step, got)
		}
		if r.f.Kept() == nil {
			t.Fatalf("%s forgot the kept node", step)
		}
	}

	if msg, err := r.f.Down(ctx, 0); err != nil || !strings.Contains(msg, k.App) || !strings.Contains(msg, "node drop") {
		t.Errorf("off now: %q %v", msg, err)
	}
	stillThere("Down(0)")
	if _, err := r.f.Down(ctx, 30*time.Minute); err != nil {
		t.Fatal(err)
	}
	stillThere("Down(delay)")
	if err := r.f.Destroy(ctx); err != nil {
		t.Fatal(err)
	}
	stillThere("Destroy")

	due := time.Now().Add(-time.Hour).Unix()
	r.f.writeFile("destroy-at", strings.Join([]string{itoa(due), k.App}, " "))
	r.now = time.Now()
	if _, err := r.f.Reap(ctx); err != nil { // pending: the node's own expiry is still ahead
		t.Errorf("reap: %v", err)
	}
	stillThere("Reap")
	if _, err := os.Stat(filepath.Join(r.f.dir(), "destroy-at")); !os.IsNotExist(err) {
		t.Error("the stale destroy-at naming a kept node was left to retry every minute")
	}

	nodes, err := r.f.Nodes(ctx)
	if err != nil || len(nodes) != 0 {
		t.Fatalf("a kept node is not a temp node or a leftover: %+v %v", nodes, err)
	}
	if gone, err := r.f.DeleteLeftovers(ctx, []Node{{App: k.App, ID: "id-" + k.App, Leftover: true}}); err != nil || len(gone) != 0 {
		t.Errorf("DeleteLeftovers took the kept node: %v %v", gone, err)
	}
	stillThere("DeleteLeftovers")
	if err := r.f.destroyApp(ctx, k.App, "id-"+k.App, true); err == nil {
		t.Error("destroyApp, even explicit, must refuse a kept name")
	}
	stillThere("destroyApp")
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// Intent (captain): node drop deletes the kept node, and only the app with the id recorded for it.
func TestDropKeptDeletesOnlyTheRecordedApp(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	t.Setenv("FAKE_ID_SUFFIX", "-replaced") // the name now belongs to a different app
	if _, err := r.drop(); err == nil || r.count("apps destroy") != 0 {
		t.Fatalf("a replaced app was deleted: %v", err)
	}
	t.Setenv("FAKE_ID_SUFFIX", "")
	msg, err := r.drop()
	if err != nil || !strings.Contains(msg, "deleted "+k.App) {
		t.Fatalf("drop: %q %v", msg, err)
	}
	if len(r.apps()) != 0 || r.f.Kept() != nil || r.f.owned(k.App) {
		t.Errorf("apps=%v kept=%v owned=%v", r.apps(), r.f.Kept(), r.f.owned(k.App))
	}
	if _, err := r.drop(); err == nil {
		t.Error("dropping with nothing recorded must say so")
	}
}

// Intent (captain): a list that does not show the app is not proof it is gone, even for the same login name
// (a narrower token sees fewer apps), so drop keeps the record; only an explicit forget clears it, and it
// deletes nothing.
func TestDropKeptRetainsARecordTheListDoesNotShowAndForgetClearsIt(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	os.WriteFile(filepath.Join(r.fake, "apps"), nil, 0o600)
	if msg, err := r.drop(); err == nil || !strings.Contains(err.Error(), "not in the list Fly returned") || r.f.Kept() == nil || r.count("apps destroy") != 0 {
		t.Errorf("%q %v kept=%v (app %s)", msg, err, r.f.Kept(), k.App)
	}
	app, id := r.f.KeptID()
	if err := r.f.ForgetKept(app, id); err != nil || r.f.Kept() != nil || r.count("apps destroy") != 0 {
		t.Errorf("forget: %v kept=%v", err, r.f.Kept())
	}
}

// Intent (captain): up reuses the kept node when its key matches and starts nothing new; a different key makes
// a temp node and leaves the kept one alone; up --temp always makes the throwaway node.
func TestUpReusesKeptNodeOnlyWhenKeyMatches(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	before := len(r.calls())
	ep, err := r.f.Up(context.Background(), keptKey(t))
	if err != nil || ep.ID != k.App || ep.Host != k.Host || ep.Port != k.Port || ep.Created {
		t.Fatalf("up with the kept node's key: %+v %v", ep, err)
	}
	for _, c := range r.calls()[before:] {
		if strings.HasPrefix(c, "apps create") || strings.HasPrefix(c, "deploy") || strings.HasPrefix(c, "ips allocate") || strings.HasPrefix(c, "secrets") {
			t.Errorf("reusing the kept node ran %q", c)
		}
	}

	r.f.Temp = true
	tmp, err := r.f.Up(context.Background(), keptKey(t))
	if err != nil || !NameRE.MatchString(tmp.ID) || !tmp.Created {
		t.Fatalf("up --temp: %+v %v", tmp, err)
	}
	r.f.Temp = false

	r2 := newRig(t)
	k2 := r2.keep()
	other, err := r2.f.Up(context.Background(), keptKey(t)+"-other")
	if err != nil || !NameRE.MatchString(other.ID) || other.ID == k2.App {
		t.Fatalf("up with another key: %+v %v", other, err)
	}
	if r2.count("apps destroy") != 0 || len(r2.apps()) != 2 {
		t.Errorf("the kept node must be left as it was; apps=%v", r2.apps())
	}
}

// Intent (captain): with no kept node nothing changes: up makes the temp node exactly as before.
func TestUpWithNoKeptNodeStillMakesATempNode(t *testing.T) {
	r := newRig(t)
	ep, err := r.f.Up(context.Background(), keptKey(t))
	if err != nil || !NameRE.MatchString(ep.ID) || r.f.Kept() != nil {
		t.Fatalf("%+v %v", ep, err)
	}
}

// Intent (captain): when the kept node is gone from Fly, up does not fail the flight; it makes a temp node.
func TestUpFallsBackToTempWhenKeptNodeIsGone(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	os.WriteFile(filepath.Join(r.fake, "apps"), nil, 0o600)
	ep, err := r.f.Up(context.Background(), keptKey(t))
	if err != nil || !NameRE.MatchString(ep.ID) {
		t.Fatalf("%+v %v", ep, err)
	}
	if r.f.Kept() == nil || r.f.Kept().App != k.App {
		t.Error("the record of the kept node must stay until node drop forgets it")
	}
}

// Intent (captain): node export writes a bundle with mode 0600 whatever the umask, and import reads only one
// that other users cannot read.
func TestBundleIsWrittenWithMode0600(t *testing.T) {
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	b := Bundle{Version: 2, App: "satmux-kept-lhr-0a1b2c", ID: "i", Address: "203.0.113.7", Port: 8443, Token: "tok", Pin: "pin", Cert: "cert", Expires: 1893456000}
	path := filepath.Join(t.TempDir(), "bundle.json")
	if err := WriteBundle(path, b, false); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode = %04o, want 0600", fi.Mode().Perm())
	}
	if err := WriteBundle(path, b, false); err == nil {
		t.Error("an existing bundle was replaced without force")
	}
	os.Chmod(path, 0o644)
	if _, err := ReadBundle(path); err == nil || !strings.Contains(err.Error(), "readable by other users") {
		t.Errorf("a 0644 bundle was read: %v", err)
	}
	if err := WriteBundle(path, b, true); err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("force kept the old mode: %04o", fi.Mode().Perm())
	}
	got, err := ReadBundle(path)
	if err != nil || got != b {
		t.Errorf("round trip: %+v %v", got, err)
	}
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".kept-bundle-*")); len(left) != 0 {
		t.Errorf("staging files left behind: %v", left)
	}
}

// Intent (review): a forced export never truncates the old file in place. A handle opened on the old file
// keeps seeing the old bytes, so the new credentials are never readable through it.
func TestForcedBundleReplacesTheFileAtomically(t *testing.T) {
	b := Bundle{Version: 2, App: "satmux-kept-lhr-0a1b2c", ID: "i", Address: "203.0.113.7", Port: 8443, Token: "tok", Pin: "pin", Cert: "cert", Expires: 1893456000}
	path := filepath.Join(t.TempDir(), "bundle.json")
	os.WriteFile(path, []byte("old\n"), 0o644)
	old, _ := os.Open(path)
	defer old.Close()
	if err := WriteBundle(path, b, true); err != nil {
		t.Fatal(err)
	}
	if got, _ := io.ReadAll(old); string(got) != "old\n" {
		t.Errorf("the old file was modified in place: %q", got)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %04o", fi.Mode().Perm())
	}
	if _, err := ReadBundle(t.TempDir()); err == nil {
		t.Error("a directory was read as a bundle")
	}
}

func TestReadBundleRefusesIncompleteOrMisnamedBundles(t *testing.T) {
	dir := t.TempDir()
	for name, content := range map[string]string{
		"empty.json":   `{}`,
		"temp.json":    `{"version":1,"id":"i","app":"satmux-temp-lhr-0a1b2c","address":"1.2.3.4","port":8443,"token":"t","pin":"p","key":"k"}`,
		"garbage.json": `not json`,
		"noid.json":    `{"version":1,"app":"satmux-kept-lhr-0a1b2c","address":"1.2.3.4","port":8443,"token":"t","pin":"p","key":"k"}`,
		"port.json":    `{"version":1,"id":"i","app":"satmux-kept-lhr-0a1b2c","address":"1.2.3.4","port":9000,"token":"t","pin":"p","key":"k"}`,
	} {
		p := filepath.Join(dir, name)
		os.WriteFile(p, []byte(content), 0o600)
		if _, err := ReadBundle(p); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// sharedAccount points b at a's stand-in Fly account, as a second Mac signed in to the same account would be.
func sharedAccount(t *testing.T, a, b *rig) {
	t.Helper()
	t.Setenv("FAKE_DIR", a.fake)
	b.fake = a.fake
}

// importWith imports bundle on f as a computer whose own relay key is ownKey ("" for none).
func importWith(f *Fly, bundle Bundle, ownKey string) error {
	_, err := f.ImportKept(context.Background(), bundle, ownKey)
	return err
}

// Intent (captain): a second Mac shares the node. After import, up reuses it with the same key and creates
// nothing; a node that is not in the account is refused.
func TestImportKeptLetsASecondMacReuseTheNode(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	b := newRig(t)
	sharedAccount(t, a, b)
	bundle := bundleFor(t, k, id, k.Host)
	if err := importWith(b.f, bundle, ""); err != nil {
		t.Fatal(err)
	}
	before := len(b.calls())
	ep, err := b.f.Up(context.Background(), keptKey(t))
	if err != nil || ep.ID != k.App || ep.Created {
		t.Fatalf("second Mac up: %+v %v", ep, err)
	}
	for _, c := range b.calls()[before:] {
		if strings.HasPrefix(c, "apps create") || strings.HasPrefix(c, "deploy") {
			t.Errorf("second Mac ran %q", c)
		}
	}

	c := newRig(t)
	os.WriteFile(filepath.Join(c.fake, "apps"), nil, 0o600)
	if err := importWith(c.f, bundle, ""); err == nil || c.f.Kept() != nil {
		t.Errorf("a node outside this account was imported: %v", err)
	}
}

// Intent (review): a stale bundle must not make a replacement app deletable. The id in the bundle must be the
// id Fly shows now; on a mismatch nothing is installed or recorded.
func TestImportKeptRefusesAReplacementApp(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	bundle := bundleFor(t, k, id, k.Host)
	t.Setenv("FAKE_ID_SUFFIX", "-replaced")
	b := newRig(t)
	sharedAccount(t, a, b)
	err := importWith(b.f, bundle, "")
	if err == nil || !strings.Contains(err.Error(), "id differs") || b.f.Kept() != nil || b.f.readFile("id-"+k.App) != "" || b.f.KeptClientKey() != "" {
		t.Errorf("err=%v kept=%v", err, b.f.Kept())
	}
}

// lockedPointer makes the last record an import writes, the kept-app pointer, unwritable, so the import fails
// after it has already overwritten the earlier ones.
func lockedPointer(t *testing.T, r *rig, app string) {
	t.Helper()
	os.MkdirAll(r.f.dir(), 0o700)
	r.f.writeFile("kept-app", app)
	if err := os.Chmod(filepath.Join(r.f.dir(), "kept-app"), 0o400); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(filepath.Join(r.f.dir(), "kept-app"), 0o600) })
	if err := os.WriteFile(filepath.Join(r.f.dir(), "kept-app"), nil, 0o600); err == nil {
		t.Skip("the file mode does not stop writes here (running as a user that ignores it)")
	}
}

// Intent (review): a failed import leaves the computer's earlier pointer, ownership record, Fly id and client
// key as they were.
func TestFailedImportKeepsEveryEarlierRecord(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	bundle := bundleFor(t, k, id, k.Host)
	b := newRig(t)
	sharedAccount(t, a, b)
	lockedPointer(t, b, k.App)
	b.f.writeFile("owned-apps", "satmux-temp-lax-abcdef")
	b.f.writeFile("id-"+k.App, id)
	b.f.writeFile("kept-key", "earlier-client-key")
	if err := importWith(b.f, bundle, ""); err == nil {
		t.Fatal("the import succeeded although its last record could not be written")
	}
	for name, want := range map[string]string{"owned-apps": "satmux-temp-lax-abcdef", "kept-app": k.App, "id-" + k.App: id, "kept-key": "earlier-client-key"} {
		if got := b.f.readFile(name); got != want {
			t.Errorf("%s = %q, want %q", name, got, want)
		}
	}
}

// Intent (captain): importing never replaces this computer's own relay key. The client part goes beside the
// records, and a computer whose own key already is the node's keeps no copy.
func TestImportKeepsTheClientKeyBesideTheOwnKey(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	bundle := bundleFor(t, k, id, k.Host)
	b := newRig(t)
	sharedAccount(t, a, b)
	if err := importWith(b.f, bundle, ""); err != nil {
		t.Fatal(err)
	}
	got, err := keys.Decode(b.f.KeptClientKey())
	full, _ := keys.Decode(keptKey(t))
	if err != nil || got.HasPrivate() || got.Identity() != full.Identity() {
		t.Errorf("kept client key %+v err=%v", got, err)
	}
	c := newRig(t)
	sharedAccount(t, a, c)
	if err := importWith(c.f, bundle, keptKey(t)); err != nil || c.f.KeptClientKey() != "" {
		t.Errorf("a computer with the node's own key kept a copy: %v %q", err, c.f.KeptClientKey())
	}
}

// Intent (review): a record that cannot be read stops the import before the key is touched, and is never taken
// for an absent one.
func TestImportKeptStopsOnAnUnreadableRecord(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	bundle := bundleFor(t, k, id, k.Host)
	b := newRig(t)
	sharedAccount(t, a, b)
	os.MkdirAll(b.f.dir(), 0o700)
	os.Mkdir(filepath.Join(b.f.dir(), "owned-apps"), 0o700)
	if err := importWith(b.f, bundle, ""); err == nil || b.f.KeptClientKey() != "" {
		t.Errorf("an unreadable record did not stop the import: %v", err)
	}
}

// Intent (review): import records the address Fly shows, not the bundle's, which may predate a refresh.
func TestImportKeptRecordsTheAddressFlyShows(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	bundle := bundleFor(t, k, id, "198.51.100.9")
	b := newRig(t)
	sharedAccount(t, a, b)
	if err := importWith(b.f, bundle, ""); err != nil {
		t.Fatal(err)
	}
	if got := b.f.Kept(); got == nil || got.Host != k.Host {
		t.Errorf("recorded %+v, want host %s", got, k.Host)
	}
}

// Intent (review): the kept node's port is fixed at 8443 whatever the temp-node port setting says.
func TestKeptNodeAlwaysUsesPort8443(t *testing.T) {
	r := newRig(t)
	r.f.Port = 9000
	k := r.keep()
	toml, _ := os.ReadFile(filepath.Join(r.f.dir(), "fly.toml"))
	if k.Port != 8443 || !strings.Contains(string(toml), "internal_port = 8443") {
		t.Errorf("kept %+v\n%s", k, toml)
	}
	ep, err := r.f.Up(context.Background(), keptKey(t))
	if err != nil || ep.Port != 8443 || ep.ID != k.App {
		t.Errorf("reuse: %+v %v", ep, err)
	}
	r.f.Temp = true
	tmp, err := r.f.Up(context.Background(), keptKey(t))
	if err != nil || tmp.Port != 9000 {
		t.Errorf("temp node must keep the configured port: %+v %v", tmp, err)
	}
}

// Intent (review): reuse only reads. A kept node that lost its address or machine is reported, never repaired
// by allocating or deploying during up.
func TestUpReuseNeverAllocatesOrDeploys(t *testing.T) {
	for name, remove := range map[string]string{"address": "ips-", "machine": "machines-"} {
		r := newRig(t)
		k := r.keep()
		os.Remove(filepath.Join(r.fake, remove+k.App))
		before := len(r.calls())
		_, err := r.f.Up(context.Background(), keptKey(t))
		if err == nil || !strings.Contains(err.Error(), "node keep") {
			t.Errorf("%s gone: %v", name, err)
		}
		for _, c := range r.calls()[before:] {
			if strings.HasPrefix(c, "ips allocate") || strings.HasPrefix(c, "deploy") || strings.HasPrefix(c, "apps create") {
				t.Errorf("%s gone: reuse ran %q", name, c)
			}
		}
	}
}

// Intent (review): an interrupted kept create holds only the kept node. The temp lifecycle (up --temp, off,
// nodes cleanup) goes on, and keep refuses to make a second kept app.
func TestKeptProposalDoesNotHoldTempNodes(t *testing.T) {
	r := newRig(t)
	r.f.writeFile(keptProposal, "satmux-kept-lhr-aaaaaa "+itoa(r.now.Unix()))
	if _, _, err := r.f.Keep(context.Background(), keptKey(t)); err == nil || r.count("apps create") != 0 {
		t.Fatalf("keep must wait on its own proposal: %v", err)
	}
	r.f.Temp = true
	ep, err := r.f.Up(context.Background(), keptKey(t))
	if err != nil || !NameRE.MatchString(ep.ID) {
		t.Fatalf("a kept proposal blocked up --temp: %+v %v", ep, err)
	}
	if _, err := r.f.Down(context.Background(), 0); err != nil {
		t.Errorf("a kept proposal blocked off: %v", err)
	}
}

// Intent (review): and the other way round, a temp proposal does not hold the kept node's recovery file.
func TestInterruptedKeptCreateWritesTheKeptProposal(t *testing.T) {
	r := newRig(t)
	t.Setenv("FAKE_CREATE_AMBIG", "1")
	if _, _, err := r.f.Keep(context.Background(), keptKey(t)); err == nil {
		t.Fatal("expected the ambiguous create to fail")
	}
	if r.f.readFile(keptProposal) == "" || r.f.readFile("create-proposal") != "" {
		t.Errorf("proposals: kept=%q temp=%q", r.f.readFile(keptProposal), r.f.readFile("create-proposal"))
	}
}

func TestKeptStateListsRecordedAndForeignNodesApart(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	f, _ := os.OpenFile(filepath.Join(r.fake, "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-kept-sjc-aaaaaa\n")
	f.Close()
	nodes, st, err := r.f.Overview(context.Background())
	if err != nil || len(nodes) != 0 || st.Recorded == nil || st.Recorded.App != k.App || !st.OnFly || len(st.Others) != 1 || st.Others[0] != "satmux-kept-sjc-aaaaaa" {
		t.Errorf("%+v %+v %v", nodes, st, err)
	}
	if m, _ := r.f.KeptMachineAndImage(context.Background(), k.App); m != "stopped" {
		t.Errorf("machine %q", m)
	}
	t.Setenv("FAKE_FAIL", "machine list") // a failed machine query must not hide anything else
	if m, _ := r.f.KeptMachineAndImage(context.Background(), k.App); m != "unknown" {
		t.Errorf("machine %q", m)
	}
}

// Intent (README: Fly apps are deleted only while they still have the id shown): a kept node made on another
// computer is deleted only while Fly lists it with the id the person was shown, and never this computer's own.
func TestDropElsewhereDeletesOnlyTheAppItWasShown(t *testing.T) {
	r := newRig(t)
	own := r.keep()
	f, _ := os.OpenFile(filepath.Join(r.fake, "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-kept-sjc-aaaaaa\n")
	f.Close()
	ctx := context.Background()
	others, err := r.f.KeptElsewhere(ctx)
	if err != nil || len(others) != 1 || others[0] != [2]string{"satmux-kept-sjc-aaaaaa", "id-satmux-kept-sjc-aaaaaa"} {
		t.Fatalf("KeptElsewhere = %v, %v", others, err)
	}
	if _, err := r.f.DropElsewhere(ctx, own.App, "id-"+own.App); err == nil || r.count("apps destroy") != 0 {
		t.Fatalf("deleted this computer's own kept node through the elsewhere path: %v", err)
	}
	t.Setenv("FAKE_ID_SUFFIX", "-replaced") // another app took the name after the person was shown it
	if _, err := r.f.DropElsewhere(ctx, others[0][0], others[0][1]); err == nil || r.count("apps destroy") != 0 {
		t.Fatalf("deleted an app with another id: %v", err)
	}
	t.Setenv("FAKE_ID_SUFFIX", "")
	if msg, err := r.f.DropElsewhere(ctx, others[0][0], others[0][1]); err != nil || r.count("apps destroy satmux-kept-sjc-aaaaaa") != 1 || !strings.Contains(msg, "deleted satmux-kept-sjc-aaaaaa") {
		t.Fatalf("drop: %q %v\n%s", msg, err, strings.Join(r.calls(), "\n"))
	}
	if r.f.Kept() == nil || r.f.Kept().App != own.App {
		t.Error("deleting the node made elsewhere touched this computer's own record")
	}
}

// Intent (review): drop deletes only the app and id the person confirmed; if the record changed meanwhile,
// nothing is deleted.
func TestDropKeptRefusesAnUnconfirmedTarget(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	if _, err := r.f.DropKept(context.Background(), "satmux-kept-sjc-aaaaaa", "id-satmux-kept-sjc-aaaaaa"); err == nil {
		t.Error("another name was dropped")
	}
	if _, err := r.f.DropKept(context.Background(), k.App, "id-other"); err == nil {
		t.Error("another id was dropped")
	}
	if r.count("apps destroy") != 0 || len(r.apps()) != 1 {
		t.Errorf("an unconfirmed target was deleted; apps=%v", r.apps())
	}
}

// Intent (review): a failed import puts back every record it overwrote, so a Mac that already had a record of
// the node keeps it rather than ending up with a half-written mix.
func TestFailedImportRestoresEveryOverwrittenRecord(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	bundle := bundleFor(t, k, id, k.Host)
	b := newRig(t)
	sharedAccount(t, a, b)
	lockedPointer(t, b, k.App)
	b.f.writeFile("id-"+k.App, "older-id")
	b.f.writeFile("key-"+k.App, "older-key-hash")
	b.f.writeFile("kept-endpoint", "198.51.100.7 8443")
	if err := importWith(b.f, bundle, ""); err == nil {
		t.Fatal("the import was expected to fail")
	}
	for n, want := range map[string]string{"id-" + k.App: "older-id", "key-" + k.App: "older-key-hash", "kept-endpoint": "198.51.100.7 8443"} {
		if got := b.f.readFile(n); got != want {
			t.Errorf("%s = %q, want %q", n, got, want)
		}
	}
}

// Intent (review): a kept create whose app Fly now shows with the id this tool recorded is settled by the
// next keep: no second create, and the proposal that held it is gone.
func TestKeepSettlesAProposalForAnAppItVerifiedAsItsOwn(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	os.Remove(filepath.Join(r.f.dir(), "kept-app"))
	os.Remove(filepath.Join(r.f.dir(), "owned-apps")) // the create failed between recording the id and ownership
	os.Remove(filepath.Join(r.f.dir(), lifecycleFile))
	r.f.writeFile(keptProposal, k.App+" "+itoa(r.now.Unix()))
	before := r.count("apps create")
	got, _, err := r.f.Keep(context.Background(), keptKey(t))
	if err != nil || got.App != k.App || r.count("apps create") != before {
		t.Fatalf("keep: %+v %v (creates %d -> %d)", got, err, before, r.count("apps create"))
	}
	if !r.f.owned(k.App) || r.f.readFile(keptProposal) != "" || r.f.readFile("kept-app") != k.App {
		t.Errorf("proposal=%q kept-app=%q", r.f.readFile(keptProposal), r.f.readFile("kept-app"))
	}
	if !got.Maker {
		t.Error("the computer that made the app was not given its expiry authority when the create was settled")
	}
}

// Intent (review): an unconfirmed kept create is forgotten only through the person's confirmation, after the
// settle window, like a throwaway one.
func TestForgetUnconfirmedClearsAKeptProposalOnlyWhenExpired(t *testing.T) {
	r := newRig(t)
	const ghost = "satmux-kept-lhr-aaaaaa"
	r.f.writeFile(keptProposal, ghost+" "+itoa(r.now.Unix()))
	if name, err := r.f.ExpiredProposal(context.Background()); err != nil || name != "" {
		t.Fatalf("a fresh proposal is expired: %q %v", name, err)
	}
	r.now = r.now.Add(settleWindow + time.Minute)
	name, err := r.f.ExpiredProposal(context.Background())
	if err != nil || name != ghost {
		t.Fatalf("expired = %q %v", name, err)
	}
	if err := r.f.ForgetUnconfirmed(context.Background(), name); err != nil || r.f.readFile(keptProposal) != "" {
		t.Errorf("forget: %v, proposal=%q", err, r.f.readFile(keptProposal))
	}
}

// Intent (review): the export reads name, address and id together and refuses a record missing either.
func TestKeptSnapshotRefusesAnIncompleteRecord(t *testing.T) {
	r := newRig(t)
	if _, _, err := r.f.KeptSnapshot(); err == nil {
		t.Error("a snapshot of no kept node")
	}
	k := r.keep()
	got, id, err := r.f.KeptSnapshot()
	if err != nil || got.App != k.App || got.Host != k.Host || id != "id-"+k.App {
		t.Fatalf("snapshot %+v %q %v", got, id, err)
	}
	os.Remove(filepath.Join(r.f.dir(), "id-"+k.App))
	if _, _, err := r.f.KeptSnapshot(); err == nil {
		t.Error("a snapshot without a Fly id")
	}
}

// Intent (review): when Fly shows a different address than the cached one, up uses Fly's and updates the cache
// that export reads.
func TestUpRefreshesTheCachedKeptAddress(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	r.f.writeFile("kept-endpoint", "198.51.100.7 8443")
	ep, err := r.f.Up(context.Background(), keptKey(t))
	if err != nil || ep.Host != k.Host {
		t.Fatalf("up: %+v %v", ep, err)
	}
	if got := r.f.Kept(); got == nil || got.Host != k.Host {
		t.Errorf("cached address %+v, want %s", got, k.Host)
	}
}

// Intent (review): a renewal pinned to one kept node fails, changing nothing, when that node is gone, rather
// than moving to a throwaway node.
func TestRenewKeptFailsWhenTheNodeIsGone(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	os.WriteFile(filepath.Join(r.fake, "apps"), nil, 0o600)
	r.f.RenewKept = k.App
	before := r.count("apps create")
	if _, err := r.f.Up(context.Background(), keptKey(t)); err == nil || r.count("apps create") != before {
		t.Errorf("renewal moved on: err=%v", err)
	}
}

// Intent (review): when Fly shows a new address that this computer cannot record, reuse fails instead of
// succeeding while export would still publish the old one.
func TestUpFailsWhenTheNewKeptAddressCannotBeRecorded(t *testing.T) {
	r := newRig(t)
	r.keep()
	r.f.writeFile("kept-endpoint", "198.51.100.7 8443")
	p := filepath.Join(r.f.dir(), "kept-endpoint")
	os.Chmod(p, 0o400)
	t.Cleanup(func() { os.Chmod(p, 0o600) })
	if os.WriteFile(p, nil, 0o600) == nil {
		t.Skip("the file mode does not stop writes here")
	}
	if _, err := r.f.Up(context.Background(), keptKey(t)); err == nil {
		t.Error("up succeeded without recording the address it used")
	}
}

// bundleFor is the client bundle of the node k, as export writes it for the key the rig's computers share.
func bundleFor(t *testing.T, k KeptInfo, id, address string) Bundle {
	kk, _ := keys.Decode(keptKey(t))
	pin, _ := kk.Pin()
	return Bundle{Version: 2, App: k.App, ID: id, Address: address, Port: k.Port, Token: kk.Token, Pin: pin, Cert: kk.Cert, Expires: k.Expires.Unix()}
}

var (
	realKeyOnce sync.Once
	realKey     string
)

// keptKey is a real relay key (certificate, private key and token), since a kept node's record and a client
// bundle are about the key's identity.
func keptKey(t *testing.T) string {
	t.Helper()
	realKeyOnce.Do(func() {
		k, err := keys.Generate()
		if err != nil {
			t.Fatal(err)
		}
		realKey = k.Encode()
	})
	return realKey
}

// Intent (captain): the kept node does not run for ever: it gets an expiry when made, and extending it moves the
// expiry to a fresh period from now.
func TestKeepSetsAnExpiryAndExtendMovesIt(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	if want := r.now.Add(DefaultKeptTTL); !k.Expires.Equal(time.Unix(want.Unix(), 0)) || !k.Maker {
		t.Errorf("expires %v maker %v, want %v", k.Expires, k.Maker, want)
	}
	r.now = r.now.Add(48 * time.Hour)
	at, err := r.f.ExtendKept(context.Background(), 24*time.Hour)
	if want := time.Unix(r.now.Add(24*time.Hour).Unix(), 0); err != nil || !at.Equal(want) || !r.f.Kept().Expires.Equal(want) {
		t.Errorf("extend: %v %v, want %v", at, err, want)
	}
	if got := r.f.Kept().Expires; got.Before(r.now) {
		t.Errorf("expiry %v is already past", got)
	}
}

// Intent (captain): at its expiry the computer that made the kept node deletes it; before then, and on any
// other computer, nothing is deleted.
func TestReapDeletesTheKeptNodeOnlyAtItsExpiryOnTheMaker(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	ctx := context.Background()
	if pending, err := r.f.Reap(ctx); !pending || err != nil || r.count("apps destroy") != 0 {
		t.Fatalf("before expiry: pending=%v err=%v destroys=%d", pending, err, r.count("apps destroy"))
	}
	r.now = r.now.Add(DefaultKeptTTL + time.Minute)
	other := newRig(t)
	sharedAccount(t, r, other)
	b := bundleFor(t, k, "id-"+k.App, k.Host)
	b.Expires = r.f.Kept().Expires.Unix()
	if err := importWith(other.f, b, ""); err != nil {
		t.Fatal(err)
	}
	other.now = r.now
	if pending, err := other.f.Reap(ctx); pending || err != nil || other.count("apps destroy") != 0 {
		t.Errorf("an importer deleted the node: pending=%v err=%v", pending, err)
	}
	if pending, err := r.f.Reap(ctx); pending || err != nil || r.count("apps destroy") != 1 || r.f.Kept() != nil {
		t.Errorf("the maker at expiry: pending=%v err=%v destroys=%d kept=%v", pending, err, r.count("apps destroy"), r.f.Kept())
	}
}

// Intent (captain): an expired kept node is not used, so up does not quietly run through a node that is due to be
// deleted, and extending it makes it usable again.
func TestUpRefusesAnExpiredKeptNodeUntilExtended(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	r.now = r.now.Add(DefaultKeptTTL + time.Hour)
	before := len(r.calls())
	if _, err := r.f.Up(context.Background(), keptKey(t)); err == nil || !strings.Contains(err.Error(), "expired") {
		t.Fatalf("up through an expired node: %v", err)
	}
	for _, c := range r.calls()[before:] {
		if strings.HasPrefix(c, "apps create") || strings.HasPrefix(c, "deploy") {
			t.Errorf("expired reuse ran %q", c)
		}
	}
	if _, err := r.f.ExtendKept(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if ep, err := r.f.Up(context.Background(), keptKey(t)); err != nil || ep.ID != k.App {
		t.Errorf("after extending: %+v %v", ep, err)
	}
}

// Intent (captain): a list that does not show the kept app does not authorise forgetting it. Keep and drop keep the
// record, and make no second app, unless the same login that made the node sees no such app or the person says
// to forget it.
func TestAMissingKeptAppIsRetainedUnlessTheMakersLoginSeesItGone(t *testing.T) {
	for name, damage := range map[string]func(r *rig){
		"another login sees no app": func(r *rig) {
			os.WriteFile(filepath.Join(r.fake, "apps"), nil, 0o600)
			t.Setenv("FAKE_ACCOUNT", "someone-else@example.com")
		},
		"a different app has the name": func(r *rig) { t.Setenv("FAKE_ID_SUFFIX", "-replaced") },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			k := r.keep()
			damage(r)
			creates := r.count("apps create")
			if _, _, err := r.f.Keep(context.Background(), keptKey(t)); err == nil || r.count("apps create") != creates || r.f.Kept() == nil {
				t.Errorf("keep: err=%v kept=%v creates %d -> %d", err, r.f.Kept(), creates, r.count("apps create"))
			}
			if _, err := r.drop(); err == nil || r.f.Kept() == nil || r.count("apps destroy") != 0 {
				t.Errorf("drop: err=%v kept=%v destroys=%d", err, r.f.Kept(), r.count("apps destroy"))
			}
			app, id := r.f.KeptID()
			if err := r.f.ForgetKept(app, id); err != nil || r.f.Kept() != nil || r.count("apps destroy") != 0 {
				t.Errorf("forget: %v kept=%v destroys=%d (node %s)", err, r.f.Kept(), r.count("apps destroy"), k.App)
			}
		})
	}
}

// Intent (captain): the router and a second computer get only what a client checks. The bundle on disk has the
// certificate, token and pin and never the private key; a computer that imports it can use the node but cannot
// set it up.
func TestBundleHasNoPrivateKeyAndAClientOnlyKeyCannotSetUpTheNode(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	path := filepath.Join(t.TempDir(), "b.json")
	if err := WriteBundle(path, bundleFor(t, k, "id-"+k.App, k.Host), false); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	full, _ := keys.Decode(keptKey(t))
	if strings.Contains(string(raw), "PRIVATE KEY") || strings.Contains(string(raw), strings.TrimSpace(full.Key)) {
		t.Errorf("the bundle holds the private key:\n%s", raw)
	}
	b2 := newRig(t)
	sharedAccount(t, a, b2)
	clientKey := full.ClientOnly().Encode()
	if err := importWith(b2.f, bundleFor(t, k, "id-"+k.App, k.Host), ""); err != nil {
		t.Fatal(err)
	}
	if ep, err := b2.f.Up(context.Background(), clientKey); err != nil || ep.ID != k.App {
		t.Fatalf("a client-only computer could not use the node: %+v %v", ep, err)
	}
	creates, deploys := b2.count("apps create"), b2.count("deploy")
	if _, _, err := b2.f.Keep(context.Background(), clientKey); err == nil || b2.count("deploy") != deploys || b2.count("apps create") != creates {
		t.Errorf("a client-only key set up the node: %v", err)
	}
}

// Intent (captain): forgetting names the app and Fly id the person was shown, and refuses any other.
func TestForgetNamesWhatWasShown(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	if err := r.f.ForgetKept(k.App, "some-other-id"); err == nil || r.f.Kept() == nil {
		t.Errorf("forget accepted an id that was not shown: %v", err)
	}
	if err := r.f.ForgetKept("satmux-kept-sjc-aaaaaa", "id-"+k.App); err == nil || r.f.Kept() == nil {
		t.Errorf("forget accepted an app that was not shown: %v", err)
	}
}

// Intent (review): a forget that cannot remove every local record says so and can be run again, and a delete
// that succeeded on Fly is never asked for twice because the local cleanup failed.
func TestIncompleteLocalCleanupIsReportedAndRetryable(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	app, id := r.f.KeptID()
	// a directory where a record file should be makes its removal fail
	marker := filepath.Join(r.f.dir(), lifecycleFile)
	os.Remove(marker)
	os.MkdirAll(filepath.Join(marker, "x"), 0o700)
	err := r.f.ForgetKept(app, id)
	if err == nil || !strings.Contains(err.Error(), "could not clear") || r.f.Kept() == nil {
		t.Fatalf("forget reported success over a record it could not remove: %v kept=%v", err, r.f.Kept())
	}
	os.RemoveAll(marker)
	if err := r.f.ForgetKept(app, id); err != nil || r.f.Kept() != nil {
		t.Fatalf("retry: %v kept=%v", err, r.f.Kept())
	}

	r2 := newRig(t)
	k2 := r2.keep()
	m2 := filepath.Join(r2.f.dir(), lifecycleFile)
	os.Remove(m2)
	os.MkdirAll(filepath.Join(m2, "x"), 0o700)
	msg, err := r2.drop()
	if err == nil || !strings.Contains(err.Error(), "deleted "+k2.App) || r2.count("apps destroy") != 1 || msg != "" {
		t.Fatalf("drop over a stuck record: %q %v destroys=%d", msg, err, r2.count("apps destroy"))
	}
	_ = k
}

// Intent (reviewer finding): forget never removes the pointer while the Fly id is still recorded, so the same
// command can finish.
func TestForgetKeepsThePointerWhileTheIdCannotBeRemoved(t *testing.T) {
	r := newRig(t)
	r.keep()
	app, id := r.f.KeptID()
	idf := filepath.Join(r.f.dir(), "id-"+app)
	os.Remove(idf)
	os.MkdirAll(filepath.Join(idf, "x"), 0o700)
	if err := r.f.forgetKept(app); err == nil {
		t.Fatal("forget reported success over an id it could not remove")
	}
	_ = id
	if a := r.f.readFile("kept-app"); a != app {
		t.Errorf("the pointer was removed (%q) while the id record stayed", a)
	}
}

// Intent (reviewer finding): an interrupted create stays open until the maker's deletion is armed for the id,
// so a retry grants that authority instead of provisioning an app nothing will delete.
func TestInterruptedCreateKeepsItsProposalUntilTheMakerIsArmed(t *testing.T) {
	r := newRig(t)
	// The state folder becomes read-only as soon as the create's id is recorded, which is just before the maker
	// record is written (the first clock read after the create).
	r.f.Now = func() time.Time {
		if m, _ := filepath.Glob(filepath.Join(r.f.dir(), "id-satmux-kept-*")); len(m) > 0 {
			os.Chmod(r.f.dir(), 0o500)
		}
		return r.now
	}
	t.Cleanup(func() { os.Chmod(r.f.dir(), 0o700) })
	if _, _, err := r.f.Keep(context.Background(), keptKey(t)); err == nil {
		t.Fatal("keep succeeded though the maker record could not be written")
	}
	os.Chmod(r.f.dir(), 0o700)
	r.f.Now = func() time.Time { return r.now }
	if p, _ := r.f.stamped(keptProposal); p == "" {
		t.Fatal("the proposal was cleared before the maker record was written")
	}
	k, _, err := r.f.Keep(context.Background(), keptKey(t))
	if err != nil || !k.Maker || k.Expires.IsZero() {
		t.Fatalf("retry: %+v %v", k, err)
	}
	if n := r.count("apps create"); n != 1 {
		t.Errorf("created %d apps", n)
	}
}

// Intent (captain): a kept app whose owned-apps entry is missing was not made by this computer, so keep
// refuses it rather than adopting it.
func TestKeepDoesNotAdoptAKeptAppThisComputerDoesNotListAsOwned(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	os.Remove(filepath.Join(r.f.dir(), "kept-app"))
	os.Remove(filepath.Join(r.f.dir(), "owned-apps"))
	os.Remove(filepath.Join(r.f.dir(), lifecycleFile)) // an app this computer made always has its record; a foreign one has none
	os.Remove(filepath.Join(r.f.dir(), "id-"+k.App))
	if _, created, err := r.f.Keep(context.Background(), keptKey(t)); err == nil || created {
		t.Errorf("adopted %s without an owned record: created=%v err=%v", k.App, created, err)
	}
}

// Intent (captain): the expiry belongs to the computer that made the node. Importing an older bundle there
// never moves it, and a bundle for another app under the recorded name is refused until the record is forgotten.
func TestImportNeverMovesTheMakersExpiryOrRebindsItsRecord(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	_, id := r.f.KeptID()
	old := bundleFor(t, k, id, k.Host)
	old.Expires = r.f.Kept().Expires.Unix()
	if _, err := r.f.ExtendKept(context.Background(), 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	extended := r.f.Kept().Expires
	if err := importWith(r.f, old, keptKey(t)); err != nil {
		t.Fatal(err)
	}
	if got := r.f.Kept(); !got.Maker || !got.Expires.Equal(extended) {
		t.Errorf("import moved the maker's expiry: %+v want %v", got, extended)
	}
	other := bundleFor(t, k, "a-different-id", k.Host)
	if err := importWith(r.f, other, keptKey(t)); err == nil || !strings.Contains(err.Error(), "different app") {
		t.Errorf("a bundle for another app under the recorded name was accepted: %v", err)
	}
	if !r.f.Kept().Maker {
		t.Error("the maker lost its authority")
	}
}

// Intent (captain): the maker authority is bound to the Fly id: a different app that takes the name is not ours
// to delete at expiry.
func TestMakerAuthorityIsBoundToTheFlyId(t *testing.T) {
	r := newRig(t)
	r.keep()
	r.now = r.now.Add(DefaultKeptTTL + time.Minute)
	t.Setenv("FAKE_ID_SUFFIX", "-replaced")
	if pending, err := r.f.Reap(context.Background()); r.count("apps destroy") != 0 {
		t.Errorf("reap deleted an app it did not make: pending=%v err=%v", pending, err)
	}
	os.WriteFile(filepath.Join(r.f.dir(), "id-"+r.f.Kept().App), []byte("another\n"), 0o600)
	if r.f.Kept().Maker {
		t.Error("a changed Fly id left the maker authority in place")
	}
}

// Intent (captain): a keep that fails after the create still has its expiry armed on the retry, which reports
// the node as the one it made.
func TestRetryAfterAnInterruptedKeepKeepsTheExpiryArmed(t *testing.T) {
	r := newRig(t)
	t.Setenv("FAKE_FAIL", "secrets import")
	if _, created, err := r.f.Keep(context.Background(), keptKey(t)); err == nil || !created {
		t.Fatalf("expected a failed provision after the create: created=%v err=%v", created, err)
	}
	if k := r.f.Kept(); k == nil || !k.Maker || k.DeleteAt.IsZero() {
		t.Fatalf("after the failed keep: %+v", k)
	}
	if r.spawn == 0 {
		t.Error("the deletion was not scheduled before the billed provisioning that failed")
	}
	t.Setenv("FAKE_FAIL", "")
	k, created, err := r.f.Keep(context.Background(), keptKey(t))
	if err != nil || created || !k.Maker || k.Expires.IsZero() {
		t.Errorf("retry: %+v created=%v err=%v", k, created, err)
	}
	r.now = r.now.Add(DefaultKeptTTL + time.Minute)
	if pending, err := r.f.Reap(context.Background()); err != nil || pending || r.count("apps destroy") != 1 {
		t.Errorf("the retried node was not deleted at expiry: pending=%v err=%v destroys=%d", pending, err, r.count("apps destroy"))
	}
}

// Intent (reviewer finding): the deletion is scheduled at the durable maker transition, before anything that
// bills starts, so an address that was allocated and a deploy that then failed still have the cleanup running
// without anyone invoking the reaper.
func TestCleanupIsScheduledBeforeBilledProvisioningAndSurvivesItsFailure(t *testing.T) {
	r := newRig(t)
	t.Setenv("FAKE_FAIL", "machine list")
	if _, _, err := r.f.Keep(context.Background(), keptKey(t)); err == nil {
		t.Fatal("keep succeeded though the machine could not be checked")
	}
	if r.count("ips allocate-v4") != 1 {
		t.Fatalf("the failure did not come after the address was allocated:\n%s", strings.Join(r.calls(), "\n"))
	}
	if r.spawn == 0 {
		t.Error("the process that deletes the node at its deadline was not started before the address was allocated")
	}
	if k := r.f.Kept(); k == nil || !k.Maker || k.DeleteAt.IsZero() {
		t.Errorf("no deletion deadline is recorded for the billed node: %+v", k)
	}
}

// Intent (captain): when the app cannot be seen at its expiry, the deletion stays owed and is tried again,
// and it happens once the app is visible again.
func TestReaperKeepsAnExpiredNodeOwedWhileItCannotBeSeen(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	r.now = r.now.Add(DefaultKeptTTL + time.Minute)
	apps := filepath.Join(r.fake, "apps")
	saved, _ := os.ReadFile(apps)
	os.WriteFile(apps, nil, 0o600)
	if pending, err := r.f.Reap(context.Background()); !pending || err != nil || r.count("apps destroy") != 0 || r.f.Kept() == nil {
		t.Fatalf("hidden app: pending=%v err=%v kept=%v", pending, err, r.f.Kept())
	}
	os.WriteFile(apps, saved, 0o600)
	if pending, err := r.f.Reap(context.Background()); pending || err != nil || r.count("apps destroy") != 1 || r.f.Kept() != nil {
		t.Errorf("visible again (%s): pending=%v err=%v destroys=%d", k.App, pending, err, r.count("apps destroy"))
	}
	r2 := newRig(t)
	r2.keep()
	r2.now = r2.now.Add(DefaultKeptTTL + keptRetryFor + time.Hour)
	os.WriteFile(filepath.Join(r2.fake, "apps"), nil, 0o600)
	if pending, _ := r2.f.Reap(context.Background()); pending || r2.f.Kept() == nil {
		t.Errorf("the retry never ends or the record was dropped: pending=%v kept=%v", pending, r2.f.Kept())
	}
}

// Intent (captain): a key without its private part can connect but never starts a relay, so neither a
// throwaway node nor a new kept node is made with it, and nothing is created or paid for before the refusal.
func TestAClientOnlyKeyMakesNoNodeOfEitherKind(t *testing.T) {
	full, _ := keys.Decode(keptKey(t))
	clientOnly := full.ClientOnly().Encode()
	for name, run := range map[string]func(r *rig) error{
		"keep": func(r *rig) error { _, _, err := r.f.Keep(context.Background(), clientOnly); return err },
		"temp": func(r *rig) error { r.f.Temp = true; _, err := r.f.Up(context.Background(), clientOnly); return err },
	} {
		r := newRig(t)
		if err := run(r); err == nil {
			t.Errorf("%s: accepted a key with no private part", name)
		}
		if n := r.count("apps create") + r.count("deploy") + r.count("ips allocate-v4"); n != 0 {
			t.Errorf("%s: ran %d paid calls before refusing:\n%s", name, n, strings.Join(r.calls(), "\n"))
		}
	}
}

func (r *rig) secrets(app string) string {
	b, _ := os.ReadFile(filepath.Join(r.fake, "secrets-"+app))
	return string(b)
}

// Intent (captain): the node expires itself. The relay is told its deadline when the node is set up, and
// extending moves that deadline on the node before this computer's record changes; if Fly cannot be told,
// nothing changes.
func TestTheNodeIsToldItsDeadlineAndExtendMovesIt(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	want := fmt.Sprintf("SATMUX_FLIGHT_EXPIRES=%d", k.Expires.Unix())
	if got := r.secrets(k.App); !strings.Contains(got, want) || !strings.Contains(got, "SATMUX_FLIGHT_KEY=") {
		t.Fatalf("the node was not given its deadline:\n%s", got)
	}
	r.now = r.now.Add(time.Hour)
	at, err := r.f.ExtendKept(context.Background(), 48*time.Hour)
	if err != nil || !strings.Contains(r.secrets(k.App), fmt.Sprintf("SATMUX_FLIGHT_EXPIRES=%d", at.Unix())) {
		t.Fatalf("extend: %v\n%s", err, r.secrets(k.App))
	}
	before := r.f.Kept().Expires
	t.Setenv("FAKE_FAIL", "secrets import")
	if _, err := r.f.ExtendKept(context.Background(), 96*time.Hour); err == nil || r.f.Kept().Expires.Before(before) {
		t.Errorf("an extension Fly was not told of moved the deletion earlier: %v %v", err, r.f.Kept().Expires)
	}
	t.Setenv("FAKE_FAIL", "")
	if _, err := r.f.ExtendKept(context.Background(), 96*time.Hour); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(r.fake, "apps"), nil, 0o600)
	before = r.f.Kept().Expires
	if _, err := r.f.ExtendKept(context.Background(), 200*time.Hour); err == nil || !r.f.Kept().Expires.Equal(before) {
		t.Errorf("an extension of an app that cannot be seen changed the record: %v", err)
	}
}

// Intent (reviewer finding, captain's approved expiry): this computer never deletes before a deadline the node
// may still hold, however many updates fail, and the deadline shown as serving is only a confirmed one. A refused
// shorter deadline, an extension Fly accepted that this computer could not record, and a later failed update
// each leave the latest possible deadline as the earliest deletion.
func TestAnUnsettledDeadlineNeverLetsTheReaperDeleteEarly(t *testing.T) {
	ctx := context.Background()
	r := newRig(t)
	k := r.keep()
	old := k.Expires
	// A shorter deadline that Fly refuses: the node still holds the old one.
	r.f.KeptFor = time.Hour
	t.Setenv("FAKE_FAIL", "secrets import")
	if _, _, err := r.f.Keep(ctx, keptKey(t)); err == nil {
		t.Fatal("keep reported success though the node was not told")
	}
	t.Setenv("FAKE_FAIL", "")
	if got := r.f.Kept(); !got.Expires.Equal(old) || !got.DeleteAt.Equal(old) {
		t.Errorf("a refused shorter deadline: serving %v, deletion %v, want both %v", got.Expires, got.DeleteAt, old)
	}
	// The retry tells the node and settles the shorter deadline.
	k2, _, err := r.f.Keep(ctx, keptKey(t))
	if err != nil || !k2.Expires.Before(old) || !k2.DeleteAt.Equal(k2.Expires) || !strings.Contains(r.secrets(k.App), fmt.Sprintf("SATMUX_FLIGHT_EXPIRES=%d", k2.Expires.Unix())) {
		t.Fatalf("retry: %+v %v\n%s", k2, err, r.secrets(k.App))
	}
	r.f.KeptFor = 0
	// An extension that Fly accepts but this computer cannot record (the state directory turns read-only
	// right after the node is told).
	r.now = r.now.Add(time.Minute)
	friday := r.now.Add(300 * time.Hour)
	t.Setenv("FAKE_LOCK_DIR", r.f.dir())
	if _, err := r.f.ExtendKept(ctx, 300*time.Hour); err == nil {
		t.Fatal("extend reported success though it could not record the push")
	}
	t.Setenv("FAKE_LOCK_DIR", "")
	os.Chmod(r.f.dir(), 0o700)
	if got := r.f.Kept(); !got.DeleteAt.Equal(friday) || got.Expires.Equal(friday) {
		t.Errorf("after an unrecorded extension: serving %v, deletion %v; want deletion at %v and serving still the old deadline", got.Expires, got.DeleteAt, friday)
	}
	// A second, shorter update that Fly then refuses must not erase that protection.
	t.Setenv("FAKE_FAIL", "secrets import")
	if _, err := r.f.ExtendKept(ctx, 24*time.Hour); err == nil {
		t.Fatal("extend reported success though Fly refused it")
	}
	t.Setenv("FAKE_FAIL", "")
	if got := r.f.Kept().DeleteAt; !got.Equal(friday) {
		t.Errorf("a second failed update moved the earliest deletion to %v, want %v", got, friday)
	}
	r.now = friday.Add(-time.Hour)
	if pending, err := r.f.Reap(ctx); err != nil || !pending || r.count("apps destroy") != 0 {
		t.Errorf("the reaper deleted before a deadline the node may hold: pending=%v err=%v destroys=%d", pending, err, r.count("apps destroy"))
	}
	// A retry that succeeds makes the told deadline the only one.
	if _, err := r.f.ExtendKept(ctx, 300*time.Hour); err != nil {
		t.Fatal(err)
	}
	if got := r.f.Kept(); !got.Expires.Equal(got.DeleteAt) {
		t.Errorf("after a confirmed extension serving %v and deletion %v differ", got.Expires, got.DeleteAt)
	}
}

// Intent (captain): a computer that imported the node connects with the client key kept beside its own different
// full key, and a throwaway node still uses the full key.
func TestImporterReusesTheNodeWithItsClientKeyWhileItsOwnKeyDiffers(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	b := newRig(t)
	sharedAccount(t, a, b)
	own, _ := keys.Generate()
	if err := importWith(b.f, bundleFor(t, k, id, k.Host), own.Encode()); err != nil {
		t.Fatal(err)
	}
	ep, err := b.f.Up(context.Background(), own.Encode())
	if err != nil || ep.ID != k.App || ep.Created {
		t.Fatalf("up with the importer's own key: %+v %v", ep, err)
	}
}

// Intent (captain): the node's deadline is pushed whenever it differs from the one the node holds, not only
// when the key changes.
func TestKeepPushesAChangedDeadlineToTheNode(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	r.f.KeptFor = 500 * time.Hour
	k2, _, err := r.f.Keep(context.Background(), keptKey(t))
	want := fmt.Sprintf("SATMUX_FLIGHT_EXPIRES=%d", k2.Expires.Unix())
	if err != nil || k2.Expires.Equal(k.Expires) || !strings.Contains(r.secrets(k.App), want) {
		t.Errorf("deadline %v -> %v err=%v\n%s", k.Expires, k2.Expires, err, r.secrets(k.App))
	}
}

// Intent (reviewer finding): the process that deletes the node at its deadline must be running before anything
// that bills starts; when it cannot be started, the keep stops with no address allocated, and a retry finishes.
func TestKeepStopsBeforeBillingWhenTheDeletionCannotBeScheduled(t *testing.T) {
	r := newRig(t)
	r.f.Spawn = func() error { return errors.New("no process could be started") }
	_, _, err := r.f.Keep(context.Background(), keptKey(t))
	if err == nil || !strings.Contains(err.Error(), "nothing was allocated or deployed") {
		t.Fatalf("keep went on without a deletion scheduled: %v", err)
	}
	if n := r.count("ips allocate-v4") + r.count("secrets import") + r.count("machine run") + r.count("deploy"); n != 0 {
		t.Errorf("billed provisioning started with no deletion scheduled:\n%s", strings.Join(r.calls(), "\n"))
	}
	r.f.Spawn = func() error { r.spawn++; return nil }
	k, created, err := r.f.Keep(context.Background(), keptKey(t))
	if err != nil || created || !k.Maker || r.spawn == 0 || r.count("ips allocate-v4") != 1 {
		t.Errorf("retry: %+v created=%v err=%v spawn=%d", k, created, err, r.spawn)
	}
}

// Intent (reviewer finding): losing only the pointer must not let a same-app import replace the maker's
// surviving record with the bundle's older, non-maker one.
func TestImportAfterLosingOnlyThePointerKeepsTheMakersRecord(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	_, id := r.f.KeptID()
	old := bundleFor(t, k, id, k.Host)
	old.Expires = r.f.Kept().Expires.Unix()
	if _, err := r.f.ExtendKept(context.Background(), 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	extended := r.f.Kept().Expires
	if err := os.Remove(filepath.Join(r.f.dir(), "kept-app")); err != nil {
		t.Fatal(err)
	}
	if err := importWith(r.f, old, keptKey(t)); err != nil {
		t.Fatal(err)
	}
	if got := r.f.Kept(); got == nil || !got.Maker || !got.Expires.Equal(extended) {
		t.Errorf("the import replaced the maker's record: %+v want expiry %v", got, extended)
	}
	r.now = extended.Add(time.Minute)
	if _, err := r.f.Reap(context.Background()); err != nil || r.count("apps destroy") != 1 {
		t.Errorf("the maker no longer deletes at the extended expiry: err=%v destroys=%d", err, r.count("apps destroy"))
	}
}

// Intent (reviewer finding): a record held for a different app than the bundle's is never overwritten by an
// import while the pointer is missing.
func TestImportRefusesAConflictingRecordWhenThePointerIsMissing(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	_, id := r.f.KeptID()
	b := bundleFor(t, k, id, k.Host)
	if err := os.Remove(filepath.Join(r.f.dir(), "kept-app")); err != nil {
		t.Fatal(err)
	}
	before := r.f.readFile(lifecycleFile)
	if err := os.WriteFile(filepath.Join(r.f.dir(), "id-"+k.App), []byte("another\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := importWith(r.f, b, keptKey(t)); err == nil || !strings.Contains(err.Error(), "different app") {
		t.Errorf("an import replaced a record held for another Fly id: %v", err)
	}
	if r.f.readFile(lifecycleFile) != before {
		t.Error("the lifecycle record changed")
	}
	// The same refusal when only the lifecycle record, not the id file, names another app.
	if err := os.Remove(filepath.Join(r.f.dir(), "id-"+k.App)); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(r.f.dir(), lifecycleFile), []byte(`{"app":"`+k.App+`","id":"another","maker":true,"cleanup":1}`), 0o600)
	before = r.f.readFile(lifecycleFile)
	if err := importWith(r.f, b, keptKey(t)); err == nil || !strings.Contains(err.Error(), "lifecycle record") {
		t.Errorf("an import replaced a lifecycle record held for another Fly id: %v", err)
	}
	if r.f.readFile(lifecycleFile) != before {
		t.Error("the lifecycle record changed")
	}
}

// Intent (reviewer finding): a lifecycle record that exists but cannot be read is never taken for no record:
// nothing replaces it, nothing is deleted or extended on its word, and the deletion stays owed.
func TestAnUnreadableLifecycleIsNeverTreatedAsAbsent(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	path := filepath.Join(r.f.dir(), lifecycleFile)
	good := r.f.readFile(lifecycleFile)
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := r.f.Kept(); got == nil || got.Damaged == nil || got.Maker {
		t.Fatalf("a damaged record was not reported: %+v", got)
	}
	r.now = r.now.Add(10 * DefaultKeptTTL)
	if pending, err := r.f.Reap(context.Background()); !pending || err == nil || r.count("apps destroy") != 0 {
		t.Errorf("reap with an unreadable record: pending=%v err=%v destroys=%d", pending, err, r.count("apps destroy"))
	}
	if _, _, err := r.f.Keep(context.Background(), keptKey(t)); err == nil {
		t.Error("keep went on over an unreadable record")
	}
	if _, err := r.f.ExtendKept(context.Background(), time.Hour); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("extend over an unreadable record: %v", err)
	}
	if err := r.f.commitDeadline(k.App); err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("a deadline was reported recorded though the record cannot be read: %v", err)
	}
	if err := r.f.armExpiry(k.App); err == nil {
		t.Error("a new maker record replaced an unreadable one")
	}
	if got := r.f.readFile(lifecycleFile); got != "{not json" {
		t.Errorf("the unreadable record was replaced: %q", got)
	}
	if err := os.WriteFile(path, []byte(good), 0o600); err != nil {
		t.Fatal(err)
	}
	if pending, err := r.f.Reap(context.Background()); err != nil || pending || r.count("apps destroy") != 1 {
		t.Errorf("once readable the deletion was not done: pending=%v err=%v destroys=%d", pending, err, r.count("apps destroy"))
	}
}

// Intent (reviewer finding): losing only the pointer must not let keep make a second app or overwrite the first
// app's maker record, whether Fly's list shows the original app or hides it.
func TestKeepAfterLosingOnlyThePointerNeverMakesASecondApp(t *testing.T) {
	for name, hide := range map[string]bool{"app visible": false, "app hidden from this login": true} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			k := r.keep()
			before := r.f.readFile(lifecycleFile)
			if err := os.Remove(filepath.Join(r.f.dir(), "kept-app")); err != nil {
				t.Fatal(err)
			}
			if hide {
				os.WriteFile(filepath.Join(r.fake, "apps"), nil, 0o600)
			}
			spawned := r.spawn
			got, created, err := r.f.Keep(context.Background(), keptKey(t))
			if r.count("apps create") != 1 {
				t.Fatalf("a second app was made:\n%s", strings.Join(r.calls(), "\n"))
			}
			if r.f.readFile(lifecycleFile) != before {
				t.Error("the first app's lifecycle record was overwritten")
			}
			if r.f.Kept() == nil || r.f.Kept().App != k.App || !r.f.Kept().Maker {
				t.Errorf("the pointer was not restored to the maker's node: %+v", r.f.Kept())
			}
			if r.spawn == spawned {
				t.Error("the deletion owed was not scheduled again")
			}
			if hide && err == nil || !hide && (err != nil || created || got.App != k.App) {
				t.Errorf("keep: %+v created=%v err=%v", got, created, err)
			}
			r.now = r.now.Add(DefaultKeptTTL + time.Minute)
			pending, rerr := r.f.Reap(context.Background())
			if hide && (!pending || rerr != nil || r.count("apps destroy") != 0) || !hide && (pending || r.count("apps destroy") != 1) {
				t.Errorf("reap: pending=%v err=%v destroys=%d", pending, rerr, r.count("apps destroy"))
			}
		})
	}
}

// Intent (captain: only the maker changes the deadline): a computer that imported the node and also holds the
// same full relay key cannot move the node's deadline or provision it.
func TestAnImporterWithTheSameFullKeyCannotKeepOrMoveTheDeadline(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	b := newRig(t)
	sharedAccount(t, a, b)
	if err := importWith(b.f, bundleFor(t, k, id, k.Host), keptKey(t)); err != nil {
		t.Fatal(err)
	}
	before, calls := b.f.readFile(lifecycleFile), len(b.calls())
	b.f.KeptFor = 24 * time.Hour
	if _, _, err := b.f.Keep(context.Background(), keptKey(t)); err == nil || !strings.Contains(err.Error(), "not made by this computer") {
		t.Errorf("an importer changed the node: %v", err)
	}
	if b.f.readFile(lifecycleFile) != before {
		t.Error("the importer's record changed")
	}
	for _, c := range b.calls()[calls:] {
		if strings.HasPrefix(c, "secrets import") || strings.HasPrefix(c, "deploy") || strings.HasPrefix(c, "ips allocate") {
			t.Errorf("the importer ran %q", c)
		}
	}
}

// Intent (reviewer finding): a lifecycle record that names another app or Fly id, like an unreadable one, makes
// the expiry unknown: the node is not used or exported on it, and an explicit forget stays available.
func TestAConflictingLifecycleMakesTheExpiryUnknown(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	os.WriteFile(filepath.Join(r.f.dir(), lifecycleFile), []byte(`{"app":"`+k.App+`","id":"another","serving":1,"cleanup":1}`), 0o600)
	if got := r.f.Kept(); got == nil || got.Damaged == nil || !got.Expires.IsZero() {
		t.Fatalf("a conflicting record was not reported as unknown: %+v", got)
	}
	if _, err := r.f.Up(context.Background(), keptKey(t)); err == nil || !strings.Contains(err.Error(), "cannot be trusted") {
		t.Errorf("up used a node whose expiry is unknown: %v", err)
	}
	if _, _, err := r.f.KeptSnapshot(); err == nil || !strings.Contains(err.Error(), "nothing is exported") {
		t.Errorf("a bundle could be exported: %v", err)
	}
	app, id := r.f.KeptID()
	if err := r.f.ForgetKept(app, id); err != nil || r.f.Kept() != nil {
		t.Errorf("forget: %v", err)
	}
}

// Intent (reviewer finding): an unreadable lifecycle record that survives the loss of the pointer stops keep
// before it makes or changes anything.
func TestKeepRefusesAnUnreadableLifecycleWhenThePointerIsMissing(t *testing.T) {
	r := newRig(t)
	r.keep()
	os.Remove(filepath.Join(r.f.dir(), "kept-app"))
	os.WriteFile(filepath.Join(r.f.dir(), lifecycleFile), []byte("{not json"), 0o600)
	if _, _, err := r.f.Keep(context.Background(), keptKey(t)); err == nil || !strings.Contains(err.Error(), "no node was made or changed") {
		t.Errorf("keep over an unreadable record with no pointer: %v", err)
	}
	if r.f.readFile("kept-app") != "" || r.count("apps create") != 1 {
		t.Errorf("keep changed something:\n%s", strings.Join(r.calls(), "\n"))
	}
}

// Intent (reviewer finding): the deleting process works from the surviving lifecycle record, so it does its
// pass, and keeps the deletion owed when the app cannot be seen, without anyone rerunning `node keep` first.
func TestReaperActsOnASurvivingRecordBeforeAnyKeepRetry(t *testing.T) {
	for name, hide := range map[string]bool{"app visible": false, "app hidden from this login": true} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t)
			r.keep()
			if err := os.Remove(filepath.Join(r.f.dir(), "kept-app")); err != nil {
				t.Fatal(err)
			}
			if hide {
				os.WriteFile(filepath.Join(r.fake, "apps"), nil, 0o600)
			}
			r.now = r.now.Add(DefaultKeptTTL + time.Minute)
			pending, err := r.f.Reap(context.Background())
			if hide && (!pending || r.count("apps destroy") != 0) || !hide && (pending || err != nil || r.count("apps destroy") != 1) {
				t.Errorf("reap: pending=%v err=%v destroys=%d", pending, err, r.count("apps destroy"))
			}
		})
	}
}

// Intent (reviewer finding): a record that names an app the kept rules do not allow is never made over.
func TestKeepRefusesALifecycleRecordForAnInvalidAppName(t *testing.T) {
	r := newRig(t)
	os.MkdirAll(r.f.dir(), 0o700)
	os.WriteFile(filepath.Join(r.f.dir(), lifecycleFile), []byte(`{"app":"not-a-kept-name","id":"x","maker":true,"cleanup":1}`), 0o600)
	if _, _, err := r.f.Keep(context.Background(), keptKey(t)); err == nil || r.count("apps create") != 0 {
		t.Errorf("keep went on over a record for an invalid name: %v creates=%d", err, r.count("apps create"))
	}
}

// Intent (captain: only the maker changes the deadline): an imported app that is in the ownership journal with
// its pointer and lifecycle lost is not adopted as one this computer made.
func TestJournalOnlyAppIsNeverAdoptedAsOneThisComputerMade(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	b := newRig(t)
	sharedAccount(t, a, b)
	if err := importWith(b.f, bundleFor(t, k, id, k.Host), keptKey(t)); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(b.f.dir(), "kept-app"))
	os.Remove(filepath.Join(b.f.dir(), lifecycleFile))
	calls := len(b.calls())
	b.f.KeptFor = 24 * time.Hour
	if _, _, err := b.f.Keep(context.Background(), keptKey(t)); err == nil {
		t.Error("an imported app was adopted and set up")
	}
	if b.f.readFile(lifecycleFile) != "" {
		t.Error("a non-maker lifecycle record was created")
	}
	if p := b.f.readFile("kept-app"); p != "" {
		t.Errorf("the pointer was recreated for an app this computer did not make: %q", p)
	}
	for _, c := range b.calls()[calls:] {
		if strings.HasPrefix(c, "secrets import") || strings.HasPrefix(c, "deploy") || strings.HasPrefix(c, "ips allocate") || strings.HasPrefix(c, "apps create") {
			t.Errorf("the importer ran %q", c)
		}
	}
}

// Intent (reviewer finding): a recorded kept node with no lifecycle record at all has an unknown expiry, not
// none: it is not reused or exported, and no deletion is owed on it.
func TestAMissingLifecycleFileMakesTheExpiryUnknown(t *testing.T) {
	r := newRig(t)
	r.keep()
	os.Remove(filepath.Join(r.f.dir(), lifecycleFile))
	if got := r.f.Kept(); got == nil || got.Damaged == nil || !got.Expires.IsZero() {
		t.Fatalf("a missing record was not reported as unknown: %+v", got)
	}
	if _, err := r.f.Up(context.Background(), keptKey(t)); err == nil || !strings.Contains(err.Error(), "cannot be trusted") {
		t.Errorf("up used a node whose expiry is unknown: %v", err)
	}
	if _, _, err := r.f.KeptSnapshot(); err == nil {
		t.Error("a bundle without a deadline could be exported")
	}
	r.now = r.now.Add(10 * DefaultKeptTTL)
	if pending, err := r.f.Reap(context.Background()); pending || err != nil || r.count("apps destroy") != 0 {
		t.Errorf("reap: pending=%v err=%v destroys=%d", pending, err, r.count("apps destroy"))
	}
}

// Intent (reviewer finding): when the first provisioning succeeds but its deadline cannot be saved, the node has
// no confirmed expiry. It is not reused, exported or probed as if it had none, the cleanup bound stays armed,
// and a retry of `node keep` finishes the update without making another app.
func TestAFirstDeadlineThatWasNeverConfirmedIsUnknownUntilKeepFinishesIt(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	l, ok, err := r.f.lifecycleOf(k.App)
	if err != nil || !ok {
		t.Fatalf("record: %v %v", ok, err)
	}
	at := l.Serving
	// What a failed commit leaves behind: deadline told to the node, never confirmed locally.
	l.Serving, l.Cleanup, l.Target = 0, at, at
	if err := r.f.saveLifecycle(l); err != nil {
		t.Fatal(err)
	}
	got := r.f.Kept()
	if got == nil || !got.Unconfirmed || got.ExpiryUnknown() == nil || got.Damaged != nil || got.DeleteAt.IsZero() {
		t.Fatalf("an unconfirmed first deadline was not reported as unknown with cleanup armed: %+v", got)
	}
	if _, err := r.f.Up(context.Background(), keptKey(t)); err == nil || !strings.Contains(err.Error(), "no confirmed expiry") {
		t.Errorf("up reused a node with no confirmed expiry: %v", err)
	}
	if _, _, err := r.f.KeptSnapshot(); err == nil || !strings.Contains(err.Error(), "no confirmed expiry") {
		t.Errorf("a bundle without an expiry could be exported: %v", err)
	}
	r.now = time.Unix(at, 0).Add(-time.Minute)
	if pending, err := r.f.Reap(context.Background()); !pending || err != nil || r.count("apps destroy") != 0 {
		t.Errorf("reap before the cleanup bound: pending=%v err=%v destroys=%d", pending, err, r.count("apps destroy"))
	}
	r.now = time.Unix(at, 0).Add(-2 * time.Minute)
	done, _, err := r.f.Keep(context.Background(), keptKey(t))
	if err != nil || done.Expires.IsZero() || done.ExpiryUnknown() != nil {
		t.Fatalf("keep did not finish the update: %+v %v", done, err)
	}
	if n := r.count("apps create"); n != 1 {
		t.Errorf("created %d apps", n)
	}
	if _, err := r.f.Up(context.Background(), keptKey(t)); err != nil {
		t.Errorf("up after the update was finished: %v", err)
	}
}

// Intent (reviewer finding): with the pointer gone and a record naming a name no kept node can have, the hint
// never offers `node drop --forget`, which cannot find a target without the pointer.
func TestRepairHintWithoutAPointerDoesNotOfferForget(t *testing.T) {
	r := newRig(t)
	os.MkdirAll(r.f.dir(), 0o700)
	os.WriteFile(filepath.Join(r.f.dir(), lifecycleFile), []byte(`{"app":"not-a-kept-name","id":"x","maker":true,"cleanup":1}`), 0o600)
	_, _, err := r.f.Keep(context.Background(), keptKey(t))
	var e *backend.Error
	if !errors.As(err, &e) {
		t.Fatalf("keep: %v", err)
	}
	if strings.Contains(e.Hint, "--forget") || !strings.Contains(e.Hint, lifecycleFile) {
		t.Errorf("hint: %q", e.Hint)
	}
}

// Intent (reviewer finding): a bundle with no expiry never replaces a working import; every export carries a
// confirmed deadline, so it is asked to be exported again.
func TestImportRefusesABundleWithNoExpiryAndKeepsTheWorkingImport(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	b := newRig(t)
	sharedAccount(t, a, b)
	if err := importWith(b.f, bundleFor(t, k, id, k.Host), keptKey(t)); err != nil {
		t.Fatal(err)
	}
	before := b.f.readFile(lifecycleFile)
	bad := bundleFor(t, k, id, k.Host)
	bad.Expires = 0
	if err := importWith(b.f, bad, keptKey(t)); err == nil || !strings.Contains(err.Error(), "no expiry") {
		t.Fatalf("a bundle with no expiry was imported: %v", err)
	}
	if got := b.f.readFile(lifecycleFile); got != before {
		t.Errorf("the lifecycle record changed: %q -> %q", before, got)
	}
	if _, err := b.f.Up(context.Background(), keptKey(t)); err != nil {
		t.Errorf("the working import stopped working: %v", err)
	}
}

// Intent (reviewer finding): with the pointer gone and a saved id that differs from the bundle's, the advice
// never sends the person to a lifecycle file the refusal did not read, and never offers a forget that needs the
// pointer.
func TestImportIdConflictWithoutAPointerGivesAdviceThatCanClearIt(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	b := newRig(t)
	sharedAccount(t, a, b)
	if err := importWith(b.f, bundleFor(t, k, id, k.Host), keptKey(t)); err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(b.f.dir(), "kept-app"))
	other := bundleFor(t, k, id+"-other", k.Host)
	_, err := b.f.ImportKept(context.Background(), other, keptKey(t))
	var e *backend.Error
	if !errors.As(err, &e) {
		t.Fatalf("import: %v", err)
	}
	if strings.Contains(e.Hint, "--forget") || strings.Contains(e.Hint, lifecycleFile) || !strings.Contains(e.Hint, "recorded here") {
		t.Errorf("hint: %q", e.Hint)
	}
}
