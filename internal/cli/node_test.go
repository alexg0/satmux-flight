package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	keptKeyPath := fly.KeptClientKeyFile(stateDir(home2))
	if fi, err := os.Stat(keptKeyPath); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("installed client key: %v %v", fi, err)
	}
	if k, err := keys.Decode(keptFile(home2, "kept-key")); err != nil || k.Token != b.Token || k.HasPrivate() {
		t.Errorf("the kept client key must carry the bundle's token and no private key: %v", err)
	}
	if _, err := os.Stat(filepath.Join(home2, ".config", "satmux-flight", "psk")); err == nil {
		t.Error("import touched the Mac's own relay key file")
	}
	if got, _ := os.ReadFile(filepath.Join(stateDir(home2), "fly", "kept-app")); strings.TrimSpace(string(got)) != app {
		t.Errorf("second Mac's kept-app = %q", got)
	}

	// a third Mac that already has its own different key keeps it: the node's client key goes beside it
	home3 := setup(t)
	os.MkdirAll(filepath.Join(home3, ".config", "satmux-flight"), 0o700)
	own, _, _ := keys.LoadOrCreate(filepath.Join(home3, ".config", "satmux-flight", "psk"))
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Errorf("import on a Mac with its own key: %d %s", code, errOut)
	}
	if again, _, _ := keys.LoadOrCreate(filepath.Join(home3, ".config", "satmux-flight", "psk")); again.Token != own.Token || !again.HasPrivate() {
		t.Error("the Mac's own key changed")
	}

	// a bundle whose pin is not its certificate's
	raw, _ := os.ReadFile(bundle)
	if strings.Contains(string(raw), "PRIVATE KEY") {
		t.Error("the exported bundle holds a private key")
	}
	tampered := filepath.Join(t.TempDir(), "t.json")
	os.WriteFile(tampered, []byte(strings.Replace(string(raw), b.Pin, "other-pin", 1)), 0o600)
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
	_, app := keepNode(t)
	ln := standInRelay(t)
	defer ln.Close()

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
	_, app := keepNode(t)
	ln := standInRelay(t)
	defer ln.Close()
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
	for _, bad := range []string{app, "satmux-kept-sjc-aaaaaa", "203.0.113."} {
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

// Intent (captain): `up --temp` makes a throwaway node even though a kept one exists, and leaves the kept one alone.
func TestUpTempCommandMakesAThrowawayNodeNotTheKeptOne(t *testing.T) {
	_, app := keepNode(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0") // makes `up` stop right after it has a node
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	_, port, _ := net.SplitHostPort(busy.Addr().String())
	run("config", "set", "http_port", port)
	os.Remove(filepath.Join(os.Getenv("FAKE_DIR"), "calls.log"))
	run("up", "--temp", "--no-route")
	calls := readTestFile(t, filepath.Join(os.Getenv("FAKE_DIR"), "calls.log"))
	if !strings.Contains(calls, "apps create satmux-temp-") {
		t.Errorf("up --temp made no throwaway node:\n%s", calls)
	}
	if strings.Contains(calls, "apps destroy "+app) || !strings.Contains(fakeApps(t), app) {
		t.Errorf("the kept node was touched:\n%s", calls)
	}
}

// Intent (captain, reviewer finding): on a Mac that imported the node and has a different own key, the real
// `up` compares a running kept client against the client key it was started with, so renewing it is not
// mistaken for a changed key.
func TestUpRenewsAKeptClientStartedWithTheImportedClientKey(t *testing.T) {
	_, app := keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatal(errOut)
	}
	b, _ := fly.ReadBundle(bundle)
	home2 := setup(t)
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatal(errOut)
	}
	client, err := keys.Decode(keptFile(home2, "kept-key"))
	if err != nil {
		t.Fatal(err)
	}
	own, _, _ := keys.LoadOrCreate(filepath.Join(home2, ".config", "satmux-flight", "psk"))
	if own.Fingerprint() == client.Fingerprint() || b.App != app {
		t.Fatal("the importing Mac must have a different own key")
	}
	runningKeptClientWith(t, home2, app, client)
	t.Setenv("FAKE_APPS_FAIL", "1") // ends the renewal as soon as it has passed the comparison under test
	_, _, errOut := run("up", "--no-route")
	if strings.Contains(errOut, "other settings") {
		t.Errorf("the kept client was taken for a changed one:\n%s", errOut)
	}
}

// Intent (captain, reviewer finding): the first `up` on a Mac that imported the node records the client key's
// fingerprint, which is the one renewal later compares against.
func TestFirstUpOnAnImportingMacRecordsTheClientKeyIdentity(t *testing.T) {
	_, app := keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatal(errOut)
	}
	home2 := setup(t)
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatal(errOut)
	}
	client, err := keys.Decode(keptFile(home2, "kept-key"))
	if err != nil {
		t.Fatal(err)
	}
	own, _, _ := keys.LoadOrCreate(filepath.Join(home2, ".config", "satmux-flight", "psk"))
	if own.Fingerprint() == client.Fingerprint() {
		t.Fatal("the importing Mac must have a different own key")
	}
	endpoint := filepath.Join(stateDir(home2), "client.endpoint")
	t.Cleanup(func() { // a start that failed may leave its client holding the ports the next run needs
		endRecorded(filepath.Join(stateDir(home2), "client.pid"), "_daemon")
		endRecorded(filepath.Join(stateDir(home2), "client.child"), "_client")
		time.Sleep(500 * time.Millisecond)
	})
	seen := make(chan string, 1)
	stop := make(chan struct{})
	defer close(stop)
	go func() { // the record exists only while the start is in progress
		for {
			select {
			case <-stop:
				return
			case <-time.After(20 * time.Millisecond):
				if b, err := os.ReadFile(endpoint); err == nil && len(b) > 0 {
					select {
					case seen <- strings.TrimSpace(string(b)):
					default:
					}
					// Ending the client lets the start fail in seconds instead of waiting for carriers.
					time.Sleep(200 * time.Millisecond)
					endRecorded(filepath.Join(stateDir(home2), "client.pid"), "_daemon")
					return
				}
			}
		}
	}()
	run("up", "--no-route")
	run("off")
	select {
	case got := <-seen:
		fields := strings.Split(got, "|")
		if len(fields) < 2 || fields[1] != client.Fingerprint() {
			t.Errorf("client.endpoint %q does not carry the client key's fingerprint %q (own key %q, app %s)", got, client.Fingerprint(), own.Fingerprint(), app)
		}
	default:
		t.Fatal("the first start never recorded the client's identity")
	}
}

// Intent (captain): a client running against the kept node refuses `up --temp` before any Fly call.
func TestUpTempCommandRefusedWhileTheKeptNodeIsInUse(t *testing.T) {
	home, app := keepNode(t)
	endpoint := runningKeptClient(t, home, app)
	before := readTestFile(t, endpoint)
	os.Remove(filepath.Join(os.Getenv("FAKE_DIR"), "calls.log"))
	code, _, errOut := run("up", "--temp", "--no-route")
	if code == 0 || !strings.Contains(errOut, "up --temp") {
		t.Fatalf("up --temp while kept is in use: %d\n%s", code, errOut)
	}
	if b, err := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "calls.log")); err == nil && strings.Contains(string(b), "apps ") {
		t.Errorf("Fly was reached before the refusal:\n%s", b)
	}
	if got := readTestFile(t, endpoint); got != before {
		t.Errorf("the client's record changed")
	}
}

// Intent (review): only a Fly session can be on the kept node. An ssh host or plugin node id that happens to look
// like a kept name is an ordinary session: renewal keeps its kind and `off` still ends it through its backend.
func TestKeptModeAppliesOnlyToFlySessions(t *testing.T) {
	flySess := &session{Pins: map[string]string{"backend": "fly"}, ID: "satmux-kept-lhr-0a1b2c"}
	sshSess := &session{Pins: map[string]string{"backend": "ssh"}, ID: "satmux-kept-lhr-0a1b2c"}
	if got, err := upMode(false, true, flySess); err != nil || got {
		t.Errorf("renewing the kept node: %v %v", got, err)
	}
	if _, err := upMode(true, true, flySess); err == nil {
		t.Error("--temp over a kept session was allowed")
	}
	if got, err := upMode(true, true, sshSess); err != nil || !got {
		t.Errorf("an ssh session named like a kept node was treated as kept: %v %v", got, err)
	}
	if keptFlySession(sshSess) || !keptFlySession(flySess) {
		t.Error("keptFlySession scope")
	}
}

// Intent (review): a failed start on the kept node leaves a hold; that hold says nothing about an unrelated
// throwaway node, whose overdue delete the reaper still runs.
func TestReaperRunsADueTempDeleteDespiteAKeptStartHold(t *testing.T) {
	home, fake, app := heldFlyApp(t)
	st := stateDir(home)
	os.WriteFile(filepath.Join(st, "fly", "destroy-at"), []byte("1 "+app+"\n"), 0o600)
	writeSession(st, &session{Pins: map[string]string{"backend": "fly"}, ID: "satmux-kept-lhr-0a1b2c", Keep: true})
	if code, _, errOut := run("_reap"); code != 0 || !destroyed(fake) {
		t.Fatalf("reaper: exit %d destroyed=%v\n%s", code, destroyed(fake), errOut)
	}
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *syncBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

// Intent (review): node drop deletes only the name and id the person was shown. If the record changes while it
// waits for the answer, nothing is deleted.
func TestNodeDropDeletesNothingWhenTheConfirmedTargetChanges(t *testing.T) {
	home, app := keepNode(t)
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = r
	defer func() { os.Stdin = old; r.Close() }()
	var out, errBuf syncBuffer
	done := make(chan int, 1)
	go func() { done <- Run("test", []string{"node", "drop"}, &out, &errBuf) }()
	for i := 0; !strings.Contains(errBuf.String(), "Delete the kept node") && i < 200; i++ {
		time.Sleep(25 * time.Millisecond)
	}
	if !strings.Contains(errBuf.String(), "Delete the kept node") {
		t.Fatal("drop never asked")
	}
	os.WriteFile(filepath.Join(stateDir(home), "fly", "id-"+app), []byte("another-id\n"), 0o600)
	w.WriteString("y\n")
	w.Close()
	if code := <-done; code == 0 || !strings.Contains(fakeApps(t), app) {
		t.Errorf("exit %d; apps:\n%s", code, fakeApps(t))
	}
}

// runningKeptClient fakes a client that is running against the kept node, as `up` left it.
func runningKeptClient(t *testing.T, home, app string) (endpointFile string) {
	t.Helper()
	cfg, _ := testApp().load(nil)
	key, _, _ := keys.LoadOrCreate(cfg.Paths.Key)
	return runningKeptClientWith(t, home, app, key)
}

// runningKeptClientWith is runningKeptClient for a client started with the given connecting key.
func runningKeptClientWith(t *testing.T, home, app string, key *keys.Key) (endpointFile string) {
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

	home, _ := keepNode(t)
	const temp = "satmux-temp-lax-abcdef"
	f, _ := os.OpenFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-temp-lax-abc123\n" + temp + "\n")
	f.Close()
	// temp is this computer's current throwaway node, and its machine read fails
	fd := filepath.Join(stateDir(home), "fly")
	for n, v := range map[string]string{"current-app": temp, "id-" + temp: "id-" + temp} {
		os.WriteFile(filepath.Join(fd, n), []byte(v+"\n"), 0o600)
	}
	og, _ := os.OpenFile(filepath.Join(fd, "owned-apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	og.WriteString(temp + "\n")
	og.Close()
	ln := standInRelay(t)
	defer ln.Close()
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
	if code, _, errOut := run("node", "import", bundle); code == 0 || !strings.Contains(errOut, "id differs") {
		t.Errorf("a replaced app was imported: %d %s", code, errOut)
	}
	if again, _, err := keys.LoadOrCreate(filepath.Join(cfgDir, "psk")); err != nil || again.Token != own.Token {
		t.Errorf("the Mac's key changed on a failed import: %v", err)
	}

	t.Setenv("FAKE_ID_SUFFIX", "")
	os.Chmod(filepath.Join(cfgDir, "psk"), 0) // unreadable, not absent
	if code, _, errOut := run("node", "import", bundle); code == 0 || !strings.Contains(errOut, "cannot read") {
		t.Errorf("an unreadable key was treated as absent: %d %s", code, errOut)
	}
	os.Chmod(filepath.Join(cfgDir, "psk"), 0o600)
}

// Intent (review): one failing read does not hide the rest of the node report; the temporary-node status and
// leftovers still show when the kept node's machine cannot be read.
func TestDoctorShowsLeftoversAlongsideAKeptNodeWhoseMachineFails(t *testing.T) {
	home, _ := keepNode(t)
	const temp = "satmux-temp-lax-abcdef"
	f, _ := os.OpenFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-temp-lax-abc123\n" + temp + "\n")
	f.Close()
	// temp is this computer's current throwaway node, and its machine read fails
	fd := filepath.Join(stateDir(home), "fly")
	for n, v := range map[string]string{"current-app": temp, "id-" + temp: "id-" + temp} {
		os.WriteFile(filepath.Join(fd, n), []byte(v+"\n"), 0o600)
	}
	og, _ := os.OpenFile(filepath.Join(fd, "owned-apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	og.WriteString(temp + "\n")
	og.Close()
	ln := standInRelay(t)
	defer ln.Close()
	t.Setenv("FAKE_FAIL", "machine list")
	web := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("Success")) }))
	defer web.Close()
	t.Setenv("SATMUX_FLIGHT_CAPTIVE_URL", web.URL)
	t.Setenv("SATMUX_FLIGHT_IPINFO_URL", web.URL)
	_, out, _ := run("doctor")
	for _, want := range []string{"leftover nodes", "1 old satmux node", "kept node port", "answers"} {
		if !strings.Contains(out, want) {
			t.Errorf("doctor lacks %q:\n%s", want, out)
		}
	}
}

// standInRelay listens on a free local port and points the doctor's port probe at it, because the kept node's
// real port is fixed and may belong to another program. The probe itself still dials a TCP address.
func standInRelay(t *testing.T) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	old := probeKept
	probeKept = func(ctx context.Context, k fly.KeptInfo, d time.Duration) error {
		host, port, _ := net.SplitHostPort(ln.Addr().String())
		k.Host = host
		k.Port, _ = strconv.Atoi(port)
		return fly.ProbeKept(ctx, k, d)
	}
	t.Cleanup(func() { probeKept = old })
	return ln
}

// Intent (review): importing a different key for the kept node never swaps it under a running client, whose
// restarts would then read a key the node it was started for does not accept; after `off` the import succeeds.
func TestImportOfADifferentKeyRefusesWhileAClientRuns(t *testing.T) {
	_, app := keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatal(errOut)
	}
	b, _ := fly.ReadBundle(bundle)
	home := setup(t)
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatal(errOut)
	}
	cfg, _ := testApp().load(nil)
	other, _ := keys.Generate()
	pin, _ := other.Pin()
	b.Cert, b.Token, b.Pin = other.Cert, other.Token, pin
	rotated := filepath.Join(t.TempDir(), "rotated.json")
	if err := fly.WriteBundle(rotated, b, false); err != nil {
		t.Fatal(err)
	}
	st := stateDir(home)
	if err := writeSession(st, &session{Pins: pinsOf(cfg), Addr: "203.0.113.5:8443", ID: app}); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("bash", "-c", `exec -a "$0" sleep 60`, "satmux-flight _daemon --addr 203.0.113.5:8443 --http "+httpAddr(cfg))
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go c.Wait()
	t.Cleanup(func() { c.Process.Kill() })
	time.Sleep(300 * time.Millisecond)
	if err := writePIDFile(filepath.Join(st, "client.pid"), c.Process.Pid); err != nil {
		t.Fatal(err)
	}
	before := keptFile(home, "kept-key")
	if code, _, errOut := run("node", "import", rotated); code == 0 || !strings.Contains(errOut, "off") {
		t.Fatalf("a running client's key was replaced: %d %s", code, errOut)
	}
	if keptFile(home, "kept-key") != before {
		t.Error("the key changed under a running client")
	}
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Errorf("importing the same key while the client runs: %d %s", code, errOut)
	}
	c.Process.Kill()
	time.Sleep(300 * time.Millisecond)
	if code, _, errOut := run("node", "import", rotated); code != 0 {
		t.Errorf("import after the client stopped: %d %s", code, errOut)
	}
}

// Intent (reviewer finding): the maker, whose client runs on its own full key, is refused a bundle of a
// different identity while that client runs, though no client key was ever kept beside it.
func TestMakerWithARunningClientRefusesADifferentIdentity(t *testing.T) {
	home, app := keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatal(errOut)
	}
	b, _ := fly.ReadBundle(bundle)
	other, _ := keys.Generate()
	pin, _ := other.Pin()
	b.Cert, b.Token, b.Pin = other.Cert, other.Token, pin
	rotated := filepath.Join(t.TempDir(), "rotated.json")
	if err := fly.WriteBundle(rotated, b, false); err != nil {
		t.Fatal(err)
	}
	cfg, _ := testApp().load(nil)
	st := stateDir(home)
	if err := writeSession(st, &session{Pins: pinsOf(cfg), Addr: "203.0.113.5:8443", ID: app}); err != nil {
		t.Fatal(err)
	}
	c := exec.Command("bash", "-c", `exec -a "$0" sleep 60`, "satmux-flight _daemon --addr 203.0.113.5:8443 --http "+httpAddr(cfg))
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go c.Wait()
	t.Cleanup(func() { c.Process.Kill() })
	time.Sleep(300 * time.Millisecond)
	if err := writePIDFile(filepath.Join(st, "client.pid"), c.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if code, _, errOut := run("node", "import", rotated); code == 0 || !strings.Contains(errOut, "off") {
		t.Fatalf("the maker's running client was given a different identity: %d %s", code, errOut)
	}
	if keptFile(home, "kept-key") != "" {
		t.Error("a client key was written under the running client")
	}
}

// keptDeadlines reads the kept node's lifecycle record the way the program writes it.
func keptDeadlines(t *testing.T, home string) (rec struct {
	App     string `json:"app"`
	ID      string `json:"id"`
	Maker   bool   `json:"maker"`
	Serving int64  `json:"serving"`
	Cleanup int64  `json:"cleanup"`
	Target  int64  `json:"target"`
}) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(stateDir(home), "fly", "kept-lifecycle"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &rec); err != nil {
		t.Fatal(err)
	}
	return rec
}

// expireKept makes the recorded kept node long past its deadline.
func expireKept(t *testing.T, home string) {
	t.Helper()
	rec := keptDeadlines(t, home)
	rec.Serving, rec.Cleanup, rec.Target = 1, 1, 0
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(stateDir(home), "fly", "kept-lifecycle"), b, 0o600); err != nil {
		t.Fatal(err)
	}
}

func keptFile(home, name string) string {
	b, _ := os.ReadFile(filepath.Join(stateDir(home), "fly", name))
	return strings.TrimSpace(string(b))
}

// Intent (captain): the kept node exits at an expiration time unless extended. node keep --for sets the period,
// node extend moves it, and the time shows in nodes.
func TestNodeKeepForAndExtendMoveTheExpiry(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	code, _, errOut := run("node", "keep", "--region", "lhr", "--for", "72h")
	if code != 0 || !strings.Contains(errOut, "unless you run `satmux-flight node extend`") {
		t.Fatalf("keep --for: %d %s", code, errOut)
	}
	first := keptDeadlines(t, home).Serving
	if d := time.Until(time.Unix(first, 0)); d < 71*time.Hour || d > 73*time.Hour {
		t.Errorf("expiry %v from now, want about 72h", d)
	}
	if code, _, errOut := run("node", "extend", "--for", "240h"); code != 0 || !strings.Contains(errOut, "now expires at") {
		t.Fatalf("extend: %d %s", code, errOut)
	}
	second := keptDeadlines(t, home).Serving
	if d := time.Until(time.Unix(second, 0)); d < 239*time.Hour || d > 241*time.Hour {
		t.Errorf("extended expiry %v from now, want about 240h", d)
	}
	if _, out, _ := run("nodes"); !strings.Contains(out, "expires "+time.Unix(second, 0).Format("2006-01-02 15:04")) {
		t.Errorf("nodes does not show the new expiry:\n%s", out)
	}
	if code, _, _ := run("node", "extend", "--for", "9999h"); code == 0 {
		t.Error("an extension past the longest period was accepted")
	}
}

// Intent (captain): only the computer that made the node deletes it at expiry, so only it extends.
func TestNodeExtendIsRefusedOnAComputerThatImportedTheNode(t *testing.T) {
	keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatal(errOut)
	}
	home2 := setup(t)
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatal(errOut)
	}
	before := keptDeadlines(t, home2).Serving
	if code, _, errOut := run("node", "extend"); code == 0 || !strings.Contains(errOut, "another computer") {
		t.Errorf("extend on an importer: %d %s", code, errOut)
	}
	if keptDeadlines(t, home2).Serving != before {
		t.Error("the importer's expiry changed")
	}
}

// Intent (captain): a bundle shares only what a client needs. A second Mac that imports it reuses the node but
// cannot set it up, its own full key stays for throwaway nodes, and the maker importing its own bundle keeps
// its key and stores no copy.
func TestImportedClientKeyReusesButCannotKeepAndOwnBundleStoresNoCopy(t *testing.T) {
	home1, _ := keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatal(errOut)
	}
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatalf("import of its own bundle: %s", errOut)
	}
	if keptFile(home1, "kept-key") != "" {
		t.Error("the maker stored a client copy of its own key")
	}

	home2 := setup(t)
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatal(errOut)
	}
	if code, _, errOut := run("node", "keep"); code == 0 || !strings.Contains(errOut, "not made by this computer") {
		t.Errorf("node keep on a Mac that only has the client key: %d %s", code, errOut)
	}
	if strings.Contains(fakeApps(t), "satmux-kept-lhr-") && strings.Count(fakeApps(t), "satmux-kept") != 1 {
		t.Error("a second kept app was made")
	}
	// The Mac's own key is still a full key, so a throwaway node can still be set up with it.
	own, _, err := keys.LoadOrCreate(filepath.Join(home2, ".config", "satmux-flight", "psk"))
	if err != nil || !own.HasPrivate() {
		t.Errorf("the importing Mac's own key is not a full key: %v", err)
	}
}

// Intent (captain): a recorded node missing from this login is kept on record until removal is verified;
// node drop --forget forgets it after asking and deletes nothing.
func TestNodeDropForgetClearsTheRecordWithoutDeleting(t *testing.T) {
	home, app := keepNode(t)
	stdin(t, "n\n")
	if code, _, _ := run("node", "drop", "--forget"); code == 0 || keptFile(home, "kept-app") != app {
		t.Fatalf("a no forgot the record (exit %d)", code)
	}
	stdin(t, "y\n")
	code, _, errOut := run("node", "drop", "--forget")
	if code != 0 || !strings.Contains(errOut, "nothing was deleted") {
		t.Fatalf("forget: %d %s", code, errOut)
	}
	if keptFile(home, "kept-app") != "" || keptFile(home, "kept-lifecycle") != "" {
		t.Error("the record stayed")
	}
	if !strings.Contains(fakeApps(t), app) {
		t.Error("--forget deleted the app")
	}
}

// Intent (captain): a kept node made on another computer can be deleted from this one. nodes says how,
// node drop names it and deletes it only on a yes, and a bare --yes never deletes it.
func TestNodeDropOnAComputerWithNoRecordDeletesTheNodeMadeElsewhere(t *testing.T) {
	_, app := keepNode(t)
	setup(t) // a second computer on the same Fly account, with no record of the node
	if code, out, _ := run("nodes"); code != 0 || !strings.Contains(out, app) || !strings.Contains(out, "`satmux-flight node drop` deletes it now") {
		t.Fatalf("nodes on the second computer: %d\n%s", code, out)
	}
	stdin(t, "n\n")
	if code, _, errOut := run("node", "drop"); code == 0 || !strings.Contains(errOut, "Delete the kept node "+app+"?") || !strings.Contains(fakeApps(t), app) {
		t.Fatalf("a no: exit %d, apps %q\n%s", code, fakeApps(t), errOut)
	}
	if code, _, errOut := run("node", "drop", "--yes"); code == 0 || !strings.Contains(fakeApps(t), app) {
		t.Fatalf("an unnamed --yes deleted a node made elsewhere: exit %d\n%s", code, errOut)
	}
	stdin(t, "y\n")
	code, _, errOut := run("node", "drop")
	if code != 0 || strings.Contains(fakeApps(t), app) || !strings.Contains(errOut, "`satmux-flight node drop --forget`") {
		t.Fatalf("a yes: exit %d, apps %q\n%s", code, fakeApps(t), errOut)
	}

	_, app = keepNode(t)
	setup(t)
	if code, _, errOut := run("node", "drop", app, "--yes"); code != 0 || strings.Contains(fakeApps(t), app) {
		t.Fatalf("a named --yes: exit %d, apps %q\n%s", code, fakeApps(t), errOut)
	}
}

// Intent (captain): nodes --delete printed "deleted <app>" twice for one deletion.
func TestNodesDeleteReportsEachDeletionOnce(t *testing.T) {
	setup(t)
	fakeFly(t, "ok")
	os.WriteFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), []byte("satmux-temp-lax-abcdef\n"), 0o600)
	code, _, errOut := run("nodes", "--delete", "--yes")
	if n := strings.Count(errOut, "deleted satmux-temp-lax-abcdef"); code != 0 || n != 1 || fakeApps(t) != "" {
		t.Fatalf("exit %d, %d deletion lines, apps %q\n%s", code, n, fakeApps(t), errOut)
	}
}

// Intent (captain): the kept node is deleted at its expiry on the computer that made it.
func TestKeptNodeOfALoginThatCannotSeeItIsRetainedByDrop(t *testing.T) {
	home, app := keepNode(t)
	os.WriteFile(filepath.Join(os.Getenv("FAKE_DIR"), "apps"), nil, 0o600)
	t.Setenv("FAKE_ACCOUNT", "someone-else@example.com")
	if code, _, _ := run("node", "drop", "--yes"); code == 0 {
		t.Error("drop succeeded for an app another login cannot see")
	}
	if keptFile(home, "kept-app") != app {
		t.Error("the record was dropped although removal was not verified")
	}
}

// Intent (review): an expired kept node is not asked on its port, which would wake a machine that is due to be
// deleted, and the advice fits the computer: extend on the maker, a fresh bundle on an importer.
func TestDoctorDoesNotProbeAnExpiredKeptNode(t *testing.T) {
	home, app := keepNode(t)
	probes := 0
	old := probeKept
	probeKept = func(ctx context.Context, k fly.KeptInfo, d time.Duration) error { probes++; return nil }
	defer func() { probeKept = old }()
	expireKept(t, home)
	cfg, _ := testApp().load(nil)
	be, _ := testApp().buildBackend(cfg)
	f := be.(*fly.Fly)
	var got []doctor.Result
	add := func(l doctor.Level, name, detail, fix string, _ ...string) {
		got = append(got, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix})
	}
	_, st, err := f.Overview(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	testApp().checkKept(t.Context(), f, st, add, add)
	if probes != 0 {
		t.Errorf("doctor asked an expired node's port %d times", probes)
	}
	if len(got) != 1 || got[0].Level != doctor.Warn || !strings.Contains(got[0].Detail, app) || !strings.Contains(got[0].Detail, "EXPIRED") || got[0].Fix != "satmux-flight node extend" {
		t.Errorf("results: %+v", got)
	}
}

// Intent (reviewer finding, captain's expiry): `doctor --fetch` never connects to the relay of an expired
// kept session, by its port check or by its fetch, because that would wake a machine no longer used.
func TestDoctorFetchLeavesAnExpiredKeptSessionAlone(t *testing.T) {
	doctorFetchLeavesKeptSessionAlone(t, "expired", expireKept, "EXPIRED")
}

// Intent (reviewer finding): the same holds while the node's expiry is unknown, whether its lifecycle record is
// missing or the session's kept node is not recorded on this computer at all.
func TestDoctorFetchLeavesAKeptSessionOfUnknownExpiryAlone(t *testing.T) {
	t.Run("lifecycle record missing", func(t *testing.T) {
		doctorFetchLeavesKeptSessionAlone(t, "unknown", func(t *testing.T, home string) {
			if err := os.Remove(filepath.Join(stateDir(home), "fly", "kept-lifecycle")); err != nil {
				t.Fatal(err)
			}
		}, "cannot be trusted")
	})
	t.Run("first deadline never confirmed", func(t *testing.T) {
		doctorFetchLeavesKeptSessionAlone(t, "unknown", func(t *testing.T, home string) {
			rec := keptDeadlines(t, home)
			rec.Cleanup, rec.Target, rec.Serving = rec.Serving, rec.Serving, 0
			b, _ := json.Marshal(rec)
			if err := os.WriteFile(filepath.Join(stateDir(home), "fly", "kept-lifecycle"), b, 0o600); err != nil {
				t.Fatal(err)
			}
		}, "never confirmed")
	})
	t.Run("kept node not recorded here", func(t *testing.T) {
		doctorFetchLeavesKeptSessionAlone(t, "unknown", func(t *testing.T, home string) {
			if err := os.Remove(filepath.Join(stateDir(home), "fly", "kept-app")); err != nil {
				t.Fatal(err)
			}
		}, "is unknown")
	})
}

func doctorFetchLeavesKeptSessionAlone(t *testing.T, name string, damage func(*testing.T, string), want string) {
	home, app := keepNode(t)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var dials atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			dials.Add(1)
			c.Close()
		}
	}()
	damage(t, home)
	cfg, _ := testApp().load(nil)
	st := stateDir(home)
	addr := ln.Addr().String()
	if err := writeSession(st, &session{Pins: pinsOf(cfg), Addr: addr, ID: app}); err != nil {
		t.Fatal(err)
	}
	// A supervisor and a verified client child: the child answers the status and proxy requests on the
	// session's ports and logs every request that is not the status read, so a fetch through it shows.
	proxied := filepath.Join(t.TempDir(), "proxied.log")
	script := `
import http.server, socket, sys, threading
class H(http.server.BaseHTTPRequestHandler):
    def do_GET(self):
        # A fetch through the client arrives as a proxy request; a bare "/" is another program on this machine
        # probing the default port, which says nothing about this test.
        if self.path != "/" and not self.path.endswith("/status"):
            open(sys.argv[5], "a").write(self.path + "\n")
        self.send_response(200); self.end_headers(); self.wfile.write(b"{}")
    def do_CONNECT(self):
        # An https fetch through the proxy arrives as CONNECT.
        open(sys.argv[5], "a").write("CONNECT " + self.path + "\n")
        self.send_response(200); self.end_headers()
    def log_message(self, *a): pass
host, port = sys.argv[3].rsplit(":", 1)
shost, sport = sys.argv[4].rsplit(":", 1)
s = socket.socket(); s.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1); s.bind((shost, int(sport))); s.listen(4)
http.server.ThreadingHTTPServer((host, int(port)), H).serve_forever()`
	sup := exec.Command("bash", "-c", `exec -a "$0" sleep 60`, "satmux-flight _daemon --addr "+addr+" --http "+httpAddr(cfg))
	// The words the session looks for are ordinary arguments, because the interpreter may rewrite argv[0].
	child := exec.Command("python3", "-c", script, "_client", "--http "+httpAddr(cfg), httpAddr(cfg), socksAddr(cfg), proxied)
	for _, c := range []*exec.Cmd{sup, child} {
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		exited := make(chan struct{})
		go func() { c.Wait(); close(exited) }()
		t.Cleanup(func() { c.Process.Kill(); <-exited }) // the next run needs the ports free
	}
	time.Sleep(700 * time.Millisecond)
	if err := writePIDFile(filepath.Join(st, "client.pid"), sup.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := writePIDFile(filepath.Join(st, "client.child"), child.Process.Pid); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(st, "client.endpoint"), []byte(addr+"|x\n"), 0o600)
	if _, ok, err := ownedStatus(cfg); err != nil || !ok {
		t.Fatalf("the stand-in client is not seen as this session's verified client: verified=%v err=%v", ok, err)
	}
	_, out, errOut := run("doctor", "--fetch")
	if n := dials.Load(); n != 0 {
		t.Errorf("doctor --fetch connected to a kept node whose use is blocked (%s) %d times\n%s%s", name, n, out, errOut)
	}
	if b, _ := os.ReadFile(proxied); len(b) != 0 {
		t.Errorf("doctor --fetch fetched through the client of an expired kept session: %s", b)
	}
	if !strings.Contains(out+errOut, want) {
		t.Errorf("doctor did not say why the node is not used (%q):\n%s%s", want, out, errOut)
	}
}

// Intent (captain): the node expires itself. A relay whose deadline has passed does not serve and exits
// cleanly, and one with a deadline ahead serves until it and then exits cleanly.
func TestRelayStopsServingAtItsDeadline(t *testing.T) {
	setup(t)
	k, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SATMUX_FLIGHT_KEY", k.Encode())
	t.Setenv("SATMUX_FLIGHT_EXPIRES", strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10))
	start := time.Now()
	if code, _, errOut := run("relay", "--listen", "127.0.0.1:0"); code != 0 || time.Since(start) > 5*time.Second {
		t.Errorf("an expired relay: exit %d after %v\n%s", code, time.Since(start), errOut)
	}
	// A relay with a deadline ahead listens until it and not after: the port is dialed before and after.
	probe, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := probe.Addr().String()
	probe.Close()
	deadline := time.Now().Add(8 * time.Second)
	t.Setenv("SATMUX_FLIGHT_EXPIRES", strconv.FormatInt(deadline.Unix()+1, 10))
	type result struct {
		code int
		err  string
	}
	done := make(chan result, 1)
	go func() {
		code, _, errOut := run("relay", "--listen", addr)
		done <- result{code, errOut}
	}()
	served := false
	for end := time.Now().Add(6 * time.Second); time.Now().Before(end) && !served; time.Sleep(50 * time.Millisecond) {
		if c, err := net.DialTimeout("tcp", addr, 200*time.Millisecond); err == nil {
			c.Close()
			served = true
		}
	}
	if !served {
		t.Error("the relay did not listen before its deadline")
	}
	select {
	case r := <-done:
		if r.code != 0 || time.Now().Before(deadline) {
			t.Errorf("relay ended with %d at %v, deadline %v\n%s", r.code, time.Now(), deadline, r.err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("the relay kept serving past its deadline")
	}
	if c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err == nil {
		c.Close()
		t.Error("the port still answers after the deadline")
	}
	t.Setenv("SATMUX_FLIGHT_EXPIRES", "soon")
	if code, _, _ := run("relay", "--listen", "127.0.0.1:0"); code == 0 {
		t.Error("a deadline that is not a time was accepted")
	}
}

// endRecorded kills the process a pid file names, only while it is the live process that file recorded (same
// start time) and its command line holds every marker, so a stale or reused pid is never signaled.
func endRecorded(path string, markers ...string) {
	if pid := procOwned(path, markers...); pid != 0 {
		syscall.Kill(pid, syscall.SIGKILL)
	}
}

// Intent (reviewer finding): `node keep` that cannot start the process that deletes the node at its expiry
// stops before the paid address is requested.
func TestNodeKeepStopsWhenTheExpiryWatcherCannotStart(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	t.Setenv("SATMUX_FLY_REGION", "")
	saved := executable
	executable = func() (string, error) { return filepath.Join(t.TempDir(), "missing", "satmux-flight"), nil }
	defer func() { executable = saved }()
	code, _, errOut := run("node", "keep", "--region", "lhr")
	if code == 0 || !strings.Contains(errOut, "nothing was allocated or deployed") {
		t.Fatalf("keep went on: exit %d\n%s", code, errOut)
	}
	calls, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "calls.log"))
	if strings.Contains(string(calls), "ips allocate-v4") {
		t.Errorf("an address was requested with no deletion scheduled:\n%s", calls)
	}
	_ = home
}

// Intent (reviewer finding): the reaper retires itself under the lock a start takes before it looks for a
// running reaper, so a start that finds it alive is never left with no process to delete its node.
func TestReaperRetiresItsPidRecordInsideTheLockedPass(t *testing.T) {
	home, _ := keepNode(t)
	a := &App{Globals: &Globals{}, Out: io.Discard, Err: io.Discard}
	cfg, err := a.loadBare(map[string]string{"backend": "fly"})
	if err != nil {
		t.Fatal(err)
	}
	be, err := a.buildBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	f := be.(*fly.Fly)
	pidFile := filepath.Join(stateDir(home), "reaper.pid")
	os.WriteFile(pidFile, []byte("999999\tx\n"), 0o600)
	if pending, err := reapLocked(cfg, f); err != nil || !pending {
		t.Fatalf("the node is not due: pending=%v err=%v", pending, err)
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Fatalf("a reaper with work pending dropped its pid record: %v", err)
	}
	if code, _, errOut := run("node", "drop", "--yes"); code != 0 {
		t.Fatal(errOut)
	}
	if pending, err := reapLocked(cfg, f); err != nil || pending {
		t.Fatalf("nothing is owed: pending=%v err=%v", pending, err)
	}
	if _, err := os.Stat(pidFile); !os.IsNotExist(err) {
		t.Errorf("the reaper left its pid record after deciding to stop: %v", err)
	}
}

// Intent (reviewer finding): a lifecycle record that names another Fly id makes the kept node's expiry
// unknown. nodes and doctor say so, and neither the commands that use the node nor export treat it as having
// no expiry; `up --temp` and the explicit forget stay available.
func TestAKeptNodeWithAnUntrustedLifecycleIsNotUsedOrExported(t *testing.T) {
	home, app := keepNode(t)
	rec := keptDeadlines(t, home)
	rec.ID = "another"
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(stateDir(home), "fly", "kept-lifecycle"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := run("nodes"); code != 0 || !strings.Contains(out+errOut, "its lifecycle record cannot be trusted") {
		t.Errorf("nodes: %d\n%s%s", code, out, errOut)
	}
	cfg, _ := testApp().load(nil)
	be, err := testApp().buildBackend(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeSession(stateDir(home), &session{Pins: pinsOf(cfg), Addr: "127.0.0.1:9", ID: app}); err != nil {
		t.Fatal(err)
	}
	if keptSessionUnusable(cfg, be) != "unknown" {
		t.Error("doctor --fetch would dial or fetch through a kept session whose expiry is unknown")
	}
	os.Remove(filepath.Join(stateDir(home), "session.json"))
	if _, out, errOut := run("doctor"); !strings.Contains(out+errOut, "cannot be trusted") {
		t.Errorf("doctor did not warn:\n%s%s", out, errOut)
	}
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code == 0 || !strings.Contains(errOut, "nothing is exported") {
		t.Errorf("export: %d %s", code, errOut)
	}
	if _, err := os.Stat(bundle); err == nil {
		t.Error("a bundle was written")
	}
	if code, _, errOut := run("up", "--no-route"); code == 0 || !strings.Contains(errOut, "cannot be trusted") {
		t.Errorf("up used the node: %d %s", code, errOut)
	}
	if code, _, errOut := run("node", "drop", "--forget", "--yes"); code != 0 {
		t.Errorf("forget: %d %s (node %s)", code, errOut, app)
	}
}

// Intent (reviewer finding): a kept node whose first deadline was never confirmed is reported as having an unknown
// expiry by nodes and doctor, and is not exported; `node keep` is the way to finish it.
func TestAKeptNodeWhoseFirstDeadlineWasNeverConfirmedIsReportedAndNotExported(t *testing.T) {
	home, _ := keepNode(t)
	rec := keptDeadlines(t, home)
	rec.Cleanup, rec.Target, rec.Serving = rec.Serving, rec.Serving, 0
	b, _ := json.Marshal(rec)
	if err := os.WriteFile(filepath.Join(stateDir(home), "fly", "kept-lifecycle"), b, 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, errOut := run("nodes"); code != 0 || !strings.Contains(out+errOut, "expiry unknown") || !strings.Contains(out+errOut, "never confirmed") {
		t.Errorf("nodes: %d\n%s%s", code, out, errOut)
	}
	if _, out, errOut := run("doctor"); !strings.Contains(out+errOut, "not used or probed") || strings.Contains(out+errOut, "kept node port") {
		t.Errorf("doctor did not warn, or probed the node anyway:\n%s%s", out, errOut)
	}
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code == 0 || !strings.Contains(errOut, "no confirmed expiry") {
		t.Errorf("export: %d %s", code, errOut)
	}
	if code, _, errOut := run("up", "--no-route"); code == 0 || !strings.Contains(errOut, "no confirmed expiry") {
		t.Errorf("up used the node: %d %s", code, errOut)
	}
}

func runAs(version string, args ...string) (int, string, string) {
	var o, e bytes.Buffer
	code := Run(version, args, &o, &e)
	return code, o.String(), e.String()
}

// Intent (task goal): node update, after the login check, puts this version's relay on the kept node, leaves
// the address and expiry as they were, and a second run says the node is already on this version.
func TestNodeUpdateDeploysThisVersionAndSaysWhenCurrent(t *testing.T) {
	home, app := keepNode(t)
	before := keptDeadlines(t, home)
	code, _, errOut := runAs("0.1.1", "node", "update")
	if code != 0 || !strings.Contains(errOut, "updated the relay of "+app) || !strings.Contains(errOut, "satmux-flight:v0.1.1") {
		t.Fatalf("update: %d\n%s", code, errOut)
	}
	if got := keptDeadlines(t, home); got != before {
		t.Errorf("deadlines changed: %+v -> %+v", before, got)
	}
	code, _, errOut = runAs("0.1.1", "node", "update")
	if code != 0 || !strings.Contains(errOut, "already on this version") {
		t.Errorf("second update: %d\n%s", code, errOut)
	}
	if n := strings.Count(readTestFile(t, filepath.Join(os.Getenv("FAKE_DIR"), "calls.log")), "--image ghcr.io/alexg0/satmux-flight:v0.1.1"); n != 1 {
		t.Errorf("%d deploys of v0.1.1", n)
	}
}

// Intent (task goal): update needs the Fly login and refuses on the computer that did not make the node.
func TestNodeUpdateNeedsLoginAndTheMaker(t *testing.T) {
	keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatal(errOut)
	}
	t.Setenv("FAKE_WHOAMI", "notoken")
	if code, _, _ := runAs("0.1.1", "node", "update"); code != 3 {
		t.Errorf("without a login: exit %d, want 3", code)
	}
	t.Setenv("FAKE_WHOAMI", "ok")
	setup(t)
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatal(errOut)
	}
	if code, _, errOut := runAs("0.1.1", "node", "update"); code == 0 || !strings.Contains(errOut, "another computer") {
		t.Errorf("importer: %d %s", code, errOut)
	}
}

// Intent (task goal): nodes and doctor show the relay image and say when it is older than this satmux-flight,
// pointing at node update.
func TestNodesAndDoctorFlagAnOlderRelay(t *testing.T) {
	keepNode(t) // deployed by version "test": image :vtest
	code, out, _ := runAs("0.1.1", "nodes")
	if code != 0 || !strings.Contains(out, "relay image ghcr.io/alexg0/satmux-flight:vtest") || !strings.Contains(out, "node update") {
		t.Fatalf("nodes:\n%s", out)
	}
	if code, _, errOut := runAs("0.1.1", "node", "update"); code != 0 {
		t.Fatal(errOut)
	}
	code, out, _ = runAs("0.1.1", "nodes")
	if code != 0 || !strings.Contains(out, "relay image ghcr.io/alexg0/satmux-flight:v0.1.1\n") || strings.Contains(out, "node update") {
		t.Errorf("after update:\n%s", out)
	}
	ln := standInRelay(t)
	defer ln.Close()
	cfg, _ := testApp().load(nil)
	be, _ := testApp().buildBackend(cfg)
	f := be.(*fly.Fly)
	f.Version = "0.1.1"
	f.Image = ""
	var got []doctor.Result
	add := func(l doctor.Level, name, detail, fix string, _ ...string) {
		got = append(got, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix})
	}
	_, st, err := f.Overview(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	testApp().checkKept(t.Context(), f, st, add, add)
	for _, r := range got {
		if r.Name == "kept node relay" && r.Level == doctor.OK && strings.Contains(r.Detail, "v0.1.1") {
			return
		}
	}
	t.Errorf("doctor after update: %+v", got)
}

// Intent (task goal): doctor warns, pointing at node update, while the relay is older than this satmux-flight.
func TestDoctorWarnsOfAnOlderRelay(t *testing.T) {
	keepNode(t)
	ln := standInRelay(t)
	defer ln.Close()
	cfg, _ := testApp().load(nil)
	be, _ := testApp().buildBackend(cfg)
	f := be.(*fly.Fly)
	f.Version = "0.1.1"
	var got []doctor.Result
	add := func(l doctor.Level, name, detail, fix string, _ ...string) {
		got = append(got, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix})
	}
	_, st, _ := f.Overview(t.Context())
	testApp().checkKept(t.Context(), f, st, add, add)
	for _, r := range got {
		if r.Name == "kept node relay" && r.Level == doctor.Warn && r.Fix == "satmux-flight node update" {
			return
		}
	}
	t.Errorf("no relay warning: %+v", got)
}

// Intent (review): on a computer that only imported the node, doctor's older-relay warning does not offer a
// command that would fail there; and nodes and doctor read the machine list once between them for the node.
func TestDoctorOlderRelayHintOnAnImporterAndOneMachineListPerView(t *testing.T) {
	keepNode(t)
	bundle := filepath.Join(t.TempDir(), "b.json")
	if code, _, errOut := run("node", "export", bundle); code != 0 {
		t.Fatal(errOut)
	}
	setup(t)
	if code, _, errOut := run("node", "import", bundle); code != 0 {
		t.Fatal(errOut)
	}
	ln := standInRelay(t)
	defer ln.Close()
	cfg, _ := testApp().load(nil)
	be, _ := testApp().buildBackend(cfg)
	f := be.(*fly.Fly)
	f.Version = "0.1.1"
	var got []doctor.Result
	add := func(l doctor.Level, name, detail, fix string, _ ...string) {
		got = append(got, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix})
	}
	_, st, _ := f.Overview(t.Context())
	calls := func() int {
		return strings.Count(readTestFile(t, filepath.Join(os.Getenv("FAKE_DIR"), "calls.log")), "machine list")
	}
	n := calls()
	testApp().checkKept(t.Context(), f, st, add, add)
	if d := calls() - n; d != 1 {
		t.Errorf("doctor listed machines %d times", d)
	}
	for _, r := range got {
		if r.Name == "kept node relay" {
			if r.Level != doctor.Warn || !strings.Contains(r.Fix, "on the computer that made the node") {
				t.Errorf("importer's hint: %+v", r)
			}
			return
		}
	}
	t.Errorf("no relay row: %+v", got)
}
