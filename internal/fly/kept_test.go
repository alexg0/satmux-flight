package fly

import (
	"context"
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
	if _, _, err := r3.f.Keep(context.Background(), keptKey(t)); err == nil || !strings.Contains(err.Error(), "did not make") {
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

func TestDropKeptForgetsAnAppAlreadyGoneFromFly(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	os.WriteFile(filepath.Join(r.fake, "apps"), nil, 0o600)
	msg, err := r.drop()
	if err != nil || !strings.Contains(msg, "already gone") || r.f.Kept() != nil || r.count("apps destroy") != 0 {
		t.Errorf("%q %v kept=%v (app %s)", msg, err, r.f.Kept(), k.App)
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
	b := Bundle{Version: 2, App: "satmux-kept-lhr-0a1b2c", ID: "i", Address: "203.0.113.7", Port: 8443, Token: "tok", Pin: "pin", Cert: "cert"}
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
	b := Bundle{Version: 2, App: "satmux-kept-lhr-0a1b2c", ID: "i", Address: "203.0.113.7", Port: 8443, Token: "tok", Pin: "pin", Cert: "cert"}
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

func noInstall() (func() error, error) { return func() error { return nil }, nil }

// Intent (captain): a second Mac shares the node. After import, up reuses it with the same key and creates
// nothing; a node that is not in the account is refused.
func TestImportKeptLetsASecondMacReuseTheNode(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	b := newRig(t)
	sharedAccount(t, a, b)
	bundle := bundleFor(t, k, id, k.Host)
	if err := b.f.ImportKept(context.Background(), bundle, noInstall); err != nil {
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
	if err := c.f.ImportKept(context.Background(), bundle, noInstall); err == nil || c.f.Kept() != nil {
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
	installed := false
	err := b.f.ImportKept(context.Background(), bundle, func() (func() error, error) { installed = true; return nil, nil })
	if err == nil || !strings.Contains(err.Error(), "id differs") || installed || b.f.Kept() != nil || b.f.readFile("id-"+k.App) != "" {
		t.Errorf("err=%v installed=%v kept=%v", err, installed, b.f.Kept())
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

// Intent (review): import keeps the Mac's own key unless the whole import succeeds, says if it cannot put it
// back, and leaves the Mac's earlier key, pointer and ownership record as they were.
func TestImportKeptRestoresTheKeyWhenRecordingFails(t *testing.T) {
	a := newRig(t)
	k := a.keep()
	_, id := a.f.KeptID()
	bundle := bundleFor(t, k, id, k.Host)
	b := newRig(t)
	sharedAccount(t, a, b)
	lockedPointer(t, b, k.App)
	b.f.writeFile("owned-apps", "satmux-temp-lax-abcdef")
	b.f.writeFile("id-"+k.App, "older-id")
	restored := false
	err := b.f.ImportKept(context.Background(), bundle, func() (func() error, error) {
		return func() error { restored = true; return nil }, nil
	})
	if err == nil || !restored {
		t.Fatalf("err=%v restored=%v", err, restored)
	}
	if got := b.f.readFile("owned-apps"); got != "satmux-temp-lax-abcdef" {
		t.Errorf("the ownership record changed: %q", got)
	}
	if got := b.f.readFile("kept-app"); got != k.App {
		t.Errorf("the pointer changed: %q", got)
	}
	if got := b.f.readFile("id-" + k.App); got != "older-id" {
		t.Errorf("the id changed: %q", got)
	}
	b2 := newRig(t)
	sharedAccount(t, a, b2)
	lockedPointer(t, b2, k.App)
	err = b2.f.ImportKept(context.Background(), bundle, func() (func() error, error) {
		return func() error { return os.ErrPermission }, nil
	})
	if err == nil || !strings.Contains(err.Error(), "could not be put back") {
		t.Errorf("a failed restore must be reported: %v", err)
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
	installed := false
	err := b.f.ImportKept(context.Background(), bundle, func() (func() error, error) { installed = true; return noInstall() })
	if err == nil || installed {
		t.Errorf("err=%v installed=%v", err, installed)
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
	if err := b.f.ImportKept(context.Background(), bundle, noInstall); err != nil {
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
	if m := r.f.KeptMachine(context.Background(), k.App); m != "stopped" {
		t.Errorf("machine %q", m)
	}
	t.Setenv("FAKE_FAIL", "machine list") // a failed machine query must not hide anything else
	if m := r.f.KeptMachine(context.Background(), k.App); m != "unknown" {
		t.Errorf("machine %q", m)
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
	if err := b.f.ImportKept(context.Background(), bundle, noInstall); err == nil {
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
	r.f.writeFile(keptProposal, k.App+" "+itoa(r.now.Unix()))
	before := r.count("apps create")
	got, _, err := r.f.Keep(context.Background(), keptKey(t))
	if err != nil || got.App != k.App || r.count("apps create") != before {
		t.Fatalf("keep: %+v %v (creates %d -> %d)", got, err, before, r.count("apps create"))
	}
	if !r.f.owned(k.App) || r.f.readFile(keptProposal) != "" || r.f.readFile("kept-app") != k.App {
		t.Errorf("proposal=%q kept-app=%q", r.f.readFile(keptProposal), r.f.readFile("kept-app"))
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
	return Bundle{Version: 2, App: k.App, ID: id, Address: address, Port: k.Port, Token: kk.Token, Pin: pin, Cert: kk.Cert}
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
	at, err := r.f.ExtendKept(24 * time.Hour)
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
	if err := other.f.ImportKept(ctx, b, noInstall); err != nil {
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
	if _, err := r.f.ExtendKept(time.Hour); err != nil {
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
	if err := b2.f.ImportKept(context.Background(), bundleFor(t, k, "id-"+k.App, k.Host), noInstall); err != nil {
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

// Intent (captain): a record is kept until removal is verified. With no recorded login to compare, an empty
// list proves nothing; forgetting names the app and Fly id the person was shown, and refuses any other.
func TestRetainedRecordNeedsARecordedLoginAndForgetNamesWhatWasShown(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	os.Remove(filepath.Join(r.f.dir(), "kept-account"))
	os.WriteFile(filepath.Join(r.fake, "apps"), nil, 0o600)
	if _, err := r.drop(); err == nil || r.f.Kept() == nil {
		t.Errorf("a record with no recorded login was dropped as gone: %v", err)
	}
	if err := r.f.ForgetKept(k.App, "some-other-id"); err == nil || r.f.Kept() == nil {
		t.Errorf("forget accepted an id that was not shown: %v", err)
	}
	if err := r.f.ForgetKept("satmux-kept-sjc-aaaaaa", "id-"+k.App); err == nil || r.f.Kept() == nil {
		t.Errorf("forget accepted an app that was not shown: %v", err)
	}
}

// Intent (captain): a kept app whose owned-apps entry is missing was not made by this computer, so keep
// refuses it rather than adopting it.
func TestKeepDoesNotAdoptAKeptAppThisComputerDoesNotListAsOwned(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	os.Remove(filepath.Join(r.f.dir(), "kept-app"))
	os.Remove(filepath.Join(r.f.dir(), "owned-apps"))
	if _, created, err := r.f.Keep(context.Background(), keptKey(t)); err == nil || created {
		t.Errorf("adopted %s without an owned record: created=%v err=%v", k.App, created, err)
	}
}
