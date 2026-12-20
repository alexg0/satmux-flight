package cli

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/alexg0/satmux-flight/internal/doctor"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/keys"
)

func keepNode(t *testing.T) (home, app string) {
	t.Helper()
	home = setup(t)
	fakeFly(t, "ok")
	t.Setenv("SATMUX_FLY_REGION", "")
	if code, _, errOut := run("node", "keep", "--region", "lhr"); code != 0 {
		t.Fatalf("node keep: exit %d\n%s", code, errOut)
	}
	b, _ := os.ReadFile(filepath.Join(stateDir(home), "fly", "kept-app"))
	return home, strings.TrimSpace(string(b))
}

func fakeApps(t *testing.T) string {
	b, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"))
	return string(b)
}

// Intent (captain): node keep creates the kept node, says what it costs idle and how to drop it, and a second
// run adopts it.
func TestNodeKeepCreatesOnceAndSaysTheCost(t *testing.T) {
	home, app := keepNode(t)
	if !fly.KeptNameRE.MatchString(app) || !strings.HasPrefix(app, "satmux-kept-lhr-") {
		t.Fatalf("kept app %q", app)
	}
	code, _, errOut := run("node", "keep")
	if code != 0 || !strings.Contains(errOut, "already kept") || !strings.Contains(errOut, "$2.30 a month") || !strings.Contains(errOut, "node drop") {
		t.Errorf("second keep: %d\n%s", code, errOut)
	}
	if n := strings.Count(fakeApps(t), "satmux-kept"); n != 1 {
		t.Errorf("%d kept apps after two keeps", n)
	}
	if fi, err := os.Stat(filepath.Join(home, ".config", "satmux-flight", "config.toml")); err == nil {
		t.Errorf("node keep wrote the config file (%v)", fi.Name())
	}
}

// Intent (captain): fly.kept_region pins the region of a new kept node.
func TestNodeKeepHonorsKeptRegionConfig(t *testing.T) {
	setup(t)
	fakeFly(t, "ok")
	if code, _, _ := run("config", "set", "fly.kept_region", "nrt"); code != 0 {
		t.Fatal("config set fly.kept_region")
	}
	if code, _, errOut := run("node", "keep"); code != 0 {
		t.Fatalf("%s", errOut)
	}
	if !strings.Contains(fakeApps(t), "satmux-kept-nrt-") {
		t.Errorf("apps: %s", fakeApps(t))
	}
}

// Intent (captain): node export writes a 0600 bundle whatever the umask; import on a second Mac installs the
// key and shares the node; a bundle that others can read, or whose token does not match its key, is refused.
func TestNodeExportImportRoundTripAndModes(t *testing.T) {
	_, app := keepNode(t)
	old := syscall.Umask(0)
	defer syscall.Umask(old)
	bundle := filepath.Join(t.TempDir(), "bundle.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatalf("export: %s", errOut)
	}
	if fi, _ := os.Stat(bundle); fi.Mode().Perm() != 0o600 {
		t.Errorf("bundle mode %04o, want 0600", fi.Mode().Perm())
	}
	if code, _, errOut := run("node", "export", bundle); code == 0 || !strings.Contains(errOut, "--force") {
		t.Errorf("export replaced a file: %d %s", code, errOut)
	}
	b, err := fly.ReadBundle(bundle)
	if err != nil || b.App != app || b.Port != 8443 || !strings.HasPrefix(b.Address, "203.0.113.") || b.Token == "" || b.Pin == "" {
		t.Fatalf("bundle %+v %v", b, err)
	}

	home2 := setup(t) // a second Mac: new HOME, the same Fly account
	os.Chmod(bundle, 0o644)
	if code, _, errOut := run("node", "import", bundle); code == 0 || !strings.Contains(errOut, "readable by other users") {
		t.Errorf("a world-readable bundle was imported: %d %s", code, errOut)
	}
	os.Chmod(bundle, 0o600)
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatalf("import: %s", errOut)
	}
	keyPath := filepath.Join(home2, ".config", "satmux-flight", "psk")
	if fi, err := os.Stat(keyPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("installed key: %v %v", fi, err)
	}
	if k, _, err := keys.LoadOrCreate(keyPath); err != nil || k.Token != b.Token {
		t.Errorf("installed key does not carry the bundle's token: %v", err)
	}
	if got, _ := os.ReadFile(filepath.Join(stateDir(home2), "fly", "kept-app")); strings.TrimSpace(string(got)) != app {
		t.Errorf("second Mac's kept-app = %q", got)
	}

	// a third Mac that already has its own different key is not overwritten without --force
	home3 := setup(t)
	os.MkdirAll(filepath.Join(home3, ".config", "satmux-flight"), 0o700)
	own, _, _ := keys.LoadOrCreate(filepath.Join(home3, ".config", "satmux-flight", "psk"))
	if code, _, errOut := run("node", "import", bundle); code == 0 || !strings.Contains(errOut, "--force") {
		t.Errorf("a different key was replaced: %d %s", code, errOut)
	}
	if again, _, _ := keys.LoadOrCreate(filepath.Join(home3, ".config", "satmux-flight", "psk")); again.Token != own.Token {
		t.Error("the Mac's own key changed")
	}

	// a bundle whose token is not its key's
	raw, _ := os.ReadFile(bundle)
	tampered := filepath.Join(t.TempDir(), "t.json")
	os.WriteFile(tampered, []byte(strings.Replace(string(raw), b.Token, "other-token", 1)), 0o600)
	setup(t)
	if code, _, errOut := run("node", "import", tampered); code == 0 || !strings.Contains(errOut, "does not match") {
		t.Errorf("tampered bundle: %d %s", code, errOut)
	}
}

// Intent (captain): node drop asks, and only y or yes deletes; --yes is for scripts.
func TestNodeDropAsksUnlessYes(t *testing.T) {
	home, app := keepNode(t)
	stdin(t, "n\n")
	if code, _, _ := run("node", "drop"); code == 0 || !strings.Contains(fakeApps(t), app) {
		t.Fatalf("a no deleted the node (exit %d)", code)
	}
	stdin(t, "")
	if code, _, _ := run("node", "drop"); code == 0 || !strings.Contains(fakeApps(t), app) {
		t.Fatalf("no answer deleted the node (exit %d)", code)
	}
	stdin(t, "yes\n")
	if code, _, errOut := run("node", "drop"); code != 0 || strings.Contains(fakeApps(t), app) {
		t.Fatalf("yes did not delete: %d %s", code, errOut)
	}
	if _, err := os.Stat(filepath.Join(stateDir(home), "fly", "kept-app")); !os.IsNotExist(err) {
		t.Error("the kept record stayed after a drop")
	}

	_, app = keepNode(t)
	if code, _, errOut := run("node", "drop", "--yes"); code != 0 || strings.Contains(fakeApps(t), app) {
		t.Fatalf("--yes: %d %s", code, errOut)
	}
}

// Intent (captain): nodes lists the kept node apart from leftovers, and nodes --delete never takes it.
func TestNodesListsKeptNodeApartAndDeleteSkipsIt(t *testing.T) {
	_, app := keepNode(t)
	f, _ := os.OpenFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-temp-lax-abcdef\n")
	f.Close()
	code, out, _ := run("nodes")
	keptAt, leftAt := strings.Index(out, "kept node:\n"+app), strings.Index(out, "satmux-temp-lax-abcdef")
	if code != 0 || keptAt < 0 || leftAt < keptAt || !strings.Contains(out, "$2.30 a month") {
		t.Fatalf("nodes output:\n%s", out)
	}
	if strings.Contains(out[leftAt:], app) {
		t.Errorf("the kept node is listed among leftovers:\n%s", out)
	}
	if code, _, errOut := run("nodes", "--delete", "--yes"); code != 0 {
		t.Fatalf("%s", errOut)
	}
	if apps := fakeApps(t); !strings.Contains(apps, app) || strings.Contains(apps, "satmux-temp-lax-abcdef") {
		t.Errorf("--delete: apps now %q", apps)
	}
}

// Intent (captain): doctor shows the kept node, whether its port answers, and its idle cost.
func TestDoctorShowsKeptNodePortAndCost(t *testing.T) {
	home, app := keepNode(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	port := ln.Addr().(*net.TCPAddr).Port
	ep := filepath.Join(stateDir(home), "fly", "kept-endpoint")
	os.WriteFile(ep, []byte("127.0.0.1 "+strconv.Itoa(port)+"\n"), 0o600)

	cfg, _ := testApp().load(nil)
	be, _ := testApp().buildBackend(cfg)
	var got []doctor.Result
	add := func(l doctor.Level, name, detail, fix string, _ ...string) {
		got = append(got, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix})
	}
	testApp().checkKept(t.Context(), be.(*fly.Fly), add, add)
	find := func(name string) doctor.Result {
		for _, r := range got {
			if r.Name == name {
				return r
			}
		}
		t.Fatalf("no %q result in %+v", name, got)
		return doctor.Result{}
	}
	if r := find("kept node"); r.Level != doctor.OK || !strings.Contains(r.Detail, app) || !strings.Contains(r.Detail, "$2.30 a month") {
		t.Errorf("kept node: %+v", r)
	}
	if r := find("kept node port"); r.Level != doctor.OK || !strings.Contains(r.Detail, "answers") {
		t.Errorf("open port: %+v", r)
	}

	ln.Close() // the port stops answering
	got = nil
	testApp().checkKept(t.Context(), be.(*fly.Fly), add, add)
	if r := find("kept node port"); r.Level != doctor.Warn || !strings.Contains(r.Detail, "does not answer") {
		t.Errorf("closed port: %+v", r)
	}
}

// Intent (captain): up --temp is a command flag.
func TestUpHelpListsTemp(t *testing.T) {
	setup(t)
	_, out, _ := run("up", "--help")
	if !strings.Contains(out, "--temp") {
		t.Errorf("up --help:\n%s", out)
	}
}
