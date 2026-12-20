package cli

import (
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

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
	if err != nil || b.App != app || b.ID == "" || b.Port != 8443 || !strings.HasPrefix(b.Address, "203.0.113.") || b.Token == "" || b.Pin == "" {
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
	// The kept port is fixed, so the stand-in relay must hold 127.0.0.1:8443.
	ln, err := net.Listen("tcp", "127.0.0.1:8443")
	if err != nil {
		t.Skipf("127.0.0.1:8443 is in use: %v", err)
	}
	defer ln.Close()
	ep := filepath.Join(stateDir(home), "fly", "kept-endpoint")
	os.WriteFile(ep, []byte("127.0.0.1 8443\n"), 0o600)

	cfg, _ := testApp().load(nil)
	be, _ := testApp().buildBackend(cfg)
	f := be.(*fly.Fly)
	var got []doctor.Result
	add := func(l doctor.Level, name, detail, fix string, _ ...string) {
		got = append(got, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix})
	}
	find := func(name string) doctor.Result {
		for _, r := range got {
			if r.Name == name {
				return r
			}
		}
		t.Fatalf("no %q result in %+v", name, got)
		return doctor.Result{}
	}
	check := func() {
		got = nil
		_, st, err := f.Overview(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		testApp().checkKept(t.Context(), f, st, add, add)
	}
	check()
	if r := find("kept node"); r.Level != doctor.OK || !strings.Contains(r.Detail, app) || !strings.Contains(r.Detail, "$2.30 a month") {
		t.Errorf("kept node: %+v", r)
	}
	if r := find("kept node port"); r.Level != doctor.OK || !strings.Contains(r.Detail, "answers") {
		t.Errorf("open port: %+v", r)
	}
	ln.Close() // the port stops answering
	check()
	if r := find("kept node port"); r.Level != doctor.Warn || !strings.Contains(r.Detail, "does not answer") {
		t.Errorf("closed port: %+v", r)
	}
}

// Intent (review): the doctor command itself shows the kept node and its port, and its shareable report leaves
// no kept app name behind, for this computer's kept node or one made elsewhere.
func TestDoctorCommandShowsKeptNodeAndRedactsItsNames(t *testing.T) {
	home, app := keepNode(t)
	ln, err := net.Listen("tcp", "127.0.0.1:8443")
	if err != nil {
		t.Skipf("127.0.0.1:8443 is in use: %v", err)
	}
	defer ln.Close()
	os.WriteFile(filepath.Join(stateDir(home), "fly", "kept-endpoint"), []byte("127.0.0.1 8443\n"), 0o600)
	f, _ := os.OpenFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-kept-sjc-aaaaaa\n")
	f.Close()
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("Success"))
	}))
	defer web.Close()
	t.Setenv("SATMUX_FLIGHT_CAPTIVE_URL", web.URL)
	t.Setenv("SATMUX_FLIGHT_IPINFO_URL", web.URL)
	_, out, _ := run("doctor")
	for _, want := range []string{"kept node", app, "answers", "$2.30 a month", "satmux-kept-sjc-aaaaaa"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor lacks %q:\n%s", want, out)
		}
	}
	_, shared, _ := run("doctor", "--report")
	for _, bad := range []string{app, "satmux-kept-sjc-aaaaaa", "127.0.0.1 "} {
		if strings.Contains(shared, bad) {
			t.Errorf("--report leaked %q:\n%s", bad, shared)
		}
	}
	if !strings.Contains(shared, "kept node elsewhere") {
		t.Errorf("--report lost the diagnostic:\n%s", shared)
	}
}

// Intent (captain): a second Mac that imports the CLI-exported bundle reuses the node through the same backend
// selection `up` uses, with no create, deploy or address request.
func TestSecondMacReusesTheNodeAfterCLIImport(t *testing.T) {
	_, app := keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatal(errOut)
	}
	home2 := setup(t)
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatal(errOut)
	}
	calls := filepath.Join(os.Getenv("FAKE_DIR"), "calls.log")
	before, _ := os.ReadFile(calls)
	cfg, err := testApp().load(nil)
	if err != nil {
		t.Fatal(err)
	}
	be, _ := testApp().buildBackend(cfg)
	key, _, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		t.Fatal(err)
	}
	temp, _ := upMode(false, false, nil)
	be.(*fly.Fly).Temp = temp
	ep, err := be.Up(t.Context(), key.Encode())
	if err != nil || ep.ID != app || ep.Created || ep.Port != 8443 {
		t.Fatalf("second Mac up: %+v %v (home %s)", ep, err, home2)
	}
	after, _ := os.ReadFile(calls)
	for _, c := range strings.Split(string(after[len(before):]), "\n") {
		for _, bad := range []string{"apps create", "deploy", "ips allocate", "secrets import"} {
			if strings.HasPrefix(c, bad) {
				t.Errorf("second Mac ran %q", c)
			}
		}
	}
}

// Intent (captain): up --temp makes a throwaway node, and a client that is already running against a kept node
// refuses to switch to the other kind before any backend work.
func TestUpTempMakesAThrowawayNodeAndKeptSessionRefusesIt(t *testing.T) {
	_, app := keepNode(t)
	cfg, _ := testApp().load(nil)
	be, _ := testApp().buildBackend(cfg)
	key, _, _ := keys.LoadOrCreate(cfg.Paths.Key)
	temp, err := upMode(true, false, nil)
	if err != nil || !temp {
		t.Fatalf("upMode(--temp) = %v %v", temp, err)
	}
	be.(*fly.Fly).Temp = temp
	ep, err := be.Up(t.Context(), key.Encode())
	if err != nil || !fly.NameRE.MatchString(ep.ID) || ep.ID == app {
		t.Fatalf("up --temp: %+v %v", ep, err)
	}
	for name, c := range map[string]struct {
		temp, working bool
		old           *session
		want          bool
		refused       bool
	}{
		"fresh start":                 {false, false, nil, false, false},
		"renew kept":                  {false, true, &session{ID: app}, false, false},
		"renew temp stays temp":       {false, true, &session{ID: "satmux-temp-lhr-0a1b2c"}, true, false},
		"--temp renews a temp node":   {true, true, &session{ID: "satmux-temp-lhr-0a1b2c"}, true, false},
		"--temp while kept is in use": {true, true, &session{ID: app}, false, true},
	} {
		got, err := upMode(c.temp, c.working, c.old)
		if (err != nil) != c.refused || (err == nil && got != c.want) {
			t.Errorf("%s: upMode = %v, %v", name, got, err)
		}
	}
}

// runningKeptClient fakes a client that is running against the kept node, as `up` left it.
func runningKeptClient(t *testing.T, home, app string) (endpointFile string) {
	t.Helper()
	cfg, _ := testApp().load(nil)
	st := stateDir(home)
	addr := strings.TrimSpace(strings.Join(strings.Fields(readTestFile(t, filepath.Join(st, "fly", "kept-endpoint"))), ":"))
	if err := writeSession(st, &session{Pins: pinsOf(cfg), Addr: addr, ID: app}); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("bash", "-c", `exec -a "$0" sleep 60`, "satmux-flight _daemon --addr "+addr+" --http "+httpAddr(cfg))
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go c.Wait()
	t.Cleanup(func() { c.Process.Kill() })
	time.Sleep(300 * time.Millisecond)
	if err := writePIDFile(filepath.Join(st, "client.pid"), c.Process.Pid); err != nil {
		t.Fatal(err)
	}
	key, _, _ := keys.LoadOrCreate(cfg.Paths.Key)
	ident := strings.Join([]string{addr, key.Fingerprint(), httpAddr(cfg), socksAddr(cfg), cfg.Get("carriers"), ""}, "|")
	endpointFile = filepath.Join(st, "client.endpoint")
	os.WriteFile(endpointFile, []byte(ident+"\n"), 0o600)
	return endpointFile
}

func readTestFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Intent (review): renewing a running kept client never makes or reaches another node. When the kept node it
// uses is gone or replaced, `up` stops before any create or deploy and leaves the client's record as it was.
func TestUpRenewalOfAKeptClientNeverMovesToAnotherNode(t *testing.T) {
	for name, damage := range map[string]func(t *testing.T, app string){
		"deleted on Fly": func(t *testing.T, app string) {
			os.WriteFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), nil, 0o600)
		},
		"replaced by another app of the same name": func(t *testing.T, app string) { t.Setenv("FAKE_ID_SUFFIX", "-replaced") },
	} {
		t.Run(name, func(t *testing.T) {
			home, app := keepNode(t)
			endpoint := runningKeptClient(t, home, app)
			before := readTestFile(t, endpoint)
			os.Remove(filepath.Join(os.Getenv("FAKE_DIR"), "calls.log")) // only what `up` does counts
			damage(t, app)
			code, _, errOut := run("up", "--no-route")
			if code == 0 {
				t.Fatalf("up succeeded against a missing kept node:\n%s", errOut)
			}
			calls := readTestFile(t, filepath.Join(os.Getenv("FAKE_DIR"), "calls.log"))
			if strings.Contains(calls, "apps create") || strings.Contains(calls, "deploy") {
				t.Errorf("up made or deployed a node:\n%s", calls)
			}
			if got := readTestFile(t, endpoint); got != before {
				t.Errorf("the running client's record changed: %q -> %q", before, got)
			}
			if s := readSession(stateDir(home)); s == nil || s.ID != app {
				t.Errorf("the session record changed: %+v", s)
			}
		})
	}
}

// Intent (review): ending a session that used the kept node leaves an unrelated throwaway node's scheduled
// delete exactly as it was, and the kept node stays.
func TestOffOfAKeptSessionLeavesTheThrowawayNodeAlone(t *testing.T) {
	home, app := keepNode(t)
	cfg, _ := testApp().load(nil)
	st := stateDir(home)
	if err := writeSession(st, &session{Pins: pinsOf(cfg), Addr: "203.0.113.5:8443", ID: app}); err != nil {
		t.Fatal(err)
	}
	const temp = "satmux-temp-lax-abcdef"
	fa, _ := os.OpenFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	fa.WriteString(temp + "\n")
	fa.Close()
	os.WriteFile(filepath.Join(st, "fly", "current-app"), []byte(temp), 0o600)
	os.WriteFile(filepath.Join(st, "fly", "destroy-at"), []byte("4102444800 "+temp), 0o600)
	code, _, errOut := run("off", "0")
	if code != 0 || !strings.Contains(errOut, "kept node "+app+" stays") {
		t.Fatalf("off: %d\n%s", code, errOut)
	}
	if apps := fakeApps(t); !strings.Contains(apps, temp) || !strings.Contains(apps, app) {
		t.Errorf("off deleted a node:\n%s", apps)
	}
	if got := readTestFile(t, filepath.Join(st, "fly", "destroy-at")); got != "4102444800 "+temp {
		t.Errorf("the throwaway node's scheduled delete changed: %q", got)
	}
}

// Intent (captain): the --region flag beats fly.kept_region for a new kept node.
func TestNodeKeepRegionFlagBeatsConfig(t *testing.T) {
	setup(t)
	fakeFly(t, "ok")
	run("config", "set", "fly.kept_region", "nrt")
	if code, _, errOut := run("node", "keep", "--region", "lhr"); code != 0 {
		t.Fatal(errOut)
	}
	if !strings.Contains(fakeApps(t), "satmux-kept-lhr-") {
		t.Errorf("apps: %s", fakeApps(t))
	}
}

// Intent (review): export publishes the recorded node's own address and Fly id, and refuses a record without
// them instead of writing a bundle that import would reject.
func TestNodeExportRefusesAnIncompleteRecord(t *testing.T) {
	home, _ := keepNode(t)
	os.Remove(filepath.Join(stateDir(home), "fly", "kept-endpoint"))
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code == 0 || !strings.Contains(errOut, "incomplete") {
		t.Errorf("export of an incomplete record: %d %s", code, errOut)
	}
	if _, err := os.Stat(bundle); err == nil {
		t.Error("a bundle was written")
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

// Intent (review): with no kept node, nodes prints exactly the temp-only listing it always did, and a failing
// machine query on a kept node never withholds the temp listing.
func TestNodesWithoutKeptNodeKeepsTheOriginalListing(t *testing.T) {
	setup(t)
	fakeFly(t, "ok")
	os.WriteFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), []byte("satmux-temp-lax-abcdef\n"), 0o600)
	_, out, errOut := run("nodes")
	want := "satmux-temp-lax-abcdef  leftover (not made by this tool: an older script or another computer)\n"
	if out != want {
		t.Errorf("listing changed:\n%q\nwant\n%q", out, want)
	}
	if !strings.Contains(errOut, "1 leftover node(s)") {
		t.Errorf("cost hint lost: %s", errOut)
	}

	keepNode(t)
	f, _ := os.OpenFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-temp-lax-abcdef\n")
	f.Close()
	t.Setenv("FAKE_FAIL", "machine list")
	code, out, _ := run("nodes")
	if code != 0 || !strings.Contains(out, "satmux-temp-lax-abcdef") || !strings.Contains(out, "machine unknown") {
		t.Errorf("a failed machine query hid the listing: %d\n%s", code, out)
	}
}

// Intent (review): node drop does not guess when the session record is unreadable, and deletes nothing.
func TestNodeDropFailsClosedOnAnUnreadableSession(t *testing.T) {
	home, app := keepNode(t)
	os.WriteFile(filepath.Join(stateDir(home), "session.json"), []byte("{broken"), 0o600)
	if code, _, _ := run("node", "drop", "--yes"); code == 0 || !strings.Contains(fakeApps(t), app) {
		t.Errorf("drop went ahead past an unreadable session (exit %d)", code)
	}
}

// Intent (review): a failed import keeps the Mac's own key, and an unreadable key file is not taken for none.
func TestNodeImportKeepsTheOwnKeyWhenItFails(t *testing.T) {
	_, app := keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	run("node", "export", bundle)
	f, _ := os.OpenFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), os.O_TRUNC|os.O_WRONLY, 0o600)
	f.WriteString(strings.Replace(app, "kept", "kept", 1) + "\n") // same name, but Fly now gives it another id
	f.Close()
	t.Setenv("FAKE_ID_SUFFIX", "-replaced")

	home := setup(t)
	cfgDir := filepath.Join(home, ".config", "satmux-flight")
	os.MkdirAll(cfgDir, 0o700)
	own, _, _ := keys.LoadOrCreate(filepath.Join(cfgDir, "psk"))
	if code, _, errOut := run("node", "import", "--force", bundle); code == 0 || !strings.Contains(errOut, "id differs") {
		t.Errorf("a replaced app was imported: %d %s", code, errOut)
	}
	if again, _, err := keys.LoadOrCreate(filepath.Join(cfgDir, "psk")); err != nil || again.Token != own.Token {
		t.Errorf("the Mac's key changed on a failed import: %v", err)
	}

	t.Setenv("FAKE_ID_SUFFIX", "")
	os.Chmod(filepath.Join(cfgDir, "psk"), 0) // unreadable, not absent
	if code, _, errOut := run("node", "import", "--force", bundle); code == 0 || !strings.Contains(errOut, "cannot read") {
		t.Errorf("an unreadable key was treated as absent: %d %s", code, errOut)
	}
	os.Chmod(filepath.Join(cfgDir, "psk"), 0o600)
}

// Intent (review): one failing read does not hide the rest of the node report; the temporary-node status and
// leftovers still show when the kept node's machine cannot be read.
func TestDoctorShowsLeftoversAlongsideAKeptNodeWhoseMachineFails(t *testing.T) {
	keepNode(t)
	f, _ := os.OpenFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-temp-lax-abcdef\n")
	f.Close()
	t.Setenv("FAKE_FAIL", "machine list")
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("Success")) }))
	defer web.Close()
	t.Setenv("SATMUX_FLIGHT_CAPTIVE_URL", web.URL)
	t.Setenv("SATMUX_FLIGHT_IPINFO_URL", web.URL)
	_, out, _ := run("doctor")
	for _, want := range []string{"leftover nodes", "1 old satmux node", "kept node"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor lacks %q:\n%s", want, out)
		}
	}
}
