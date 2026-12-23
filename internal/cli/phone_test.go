package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexg0/satmux-flight/internal/doctor"
	"github.com/alexg0/satmux-flight/internal/fly"
)

func phoneKeyPath(home string) string {
	return filepath.Join(home, ".config", "satmux-flight", "phone-key")
}

// Intent (task goal): phone enable makes the key on the Mac at 0600 beside the relay key; phone profile writes
// the sing-box profile at 0600 and --qr shows a code without printing the key; nothing but the profile holds it.
func TestPhoneEnableThenProfileAndQR(t *testing.T) {
	home, _ := keepNode(t)
	code, _, errOut := run("phone", "enable")
	if code != 0 {
		t.Fatalf("enable: %d\n%s", code, errOut)
	}
	fi, err := os.Stat(phoneKeyPath(home))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("phone key file: %v %v", err, fi)
	}
	raw, _ := os.ReadFile(phoneKeyPath(home))
	key := strings.TrimSpace(string(raw))
	if strings.Contains(errOut, key) {
		t.Error("enable printed the key")
	}

	path := filepath.Join(t.TempDir(), "profile.json")
	code, out, errOut := run("phone", "profile", path, "--qr")
	if code != 0 {
		t.Fatalf("profile: %d\n%s", code, errOut)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("profile mode %v", fi.Mode().Perm())
	}
	prof, _ := os.ReadFile(path)
	if !strings.Contains(string(prof), key) || !strings.Contains(string(prof), `"protocol": "smux"`) {
		t.Errorf("profile:\n%s", prof)
	}
	if strings.Contains(out+errOut, key) {
		t.Error("--qr output or messages contain the key")
	}
	if !strings.Contains(out, "▀") {
		t.Error("no QR code on stdout")
	}
	if code, _, _ := run("phone", "profile", path); code != 2 {
		t.Errorf("profile over an existing file: exit %d, want 2", code)
	}
	events, _ := os.ReadFile(filepath.Join(stateDir(home), "events.log"))
	if strings.Contains(string(events), key) {
		t.Error("the event log holds the key")
	}
}

// Intent (task goal): without a key there is no profile, and it says to run enable.
func TestPhoneProfileBeforeEnableSaysSo(t *testing.T) {
	keepNode(t)
	code, _, errOut := run("phone", "profile", "--qr")
	if code != 2 || !strings.Contains(errOut, "phone enable") {
		t.Errorf("exit %d: %s", code, errOut)
	}
}

// Intent (task goal): phone status shows the machine; phone disable removes it and the key file.
func TestPhoneStatusAndDisable(t *testing.T) {
	home, app := keepNode(t)
	if code, out, _ := run("phone", "status"); code != 0 || !strings.Contains(out, "not enabled") {
		t.Errorf("status before: %d %s", code, out)
	}
	run("phone", "enable")
	code, out, _ := run("phone", "status")
	if code != 0 || !strings.Contains(out, app) || !strings.Contains(out, ":8444") || !strings.Contains(out, "stopped") || !strings.Contains(out, "connections: 0") {
		t.Errorf("status: %d\n%s", code, out)
	}
	if code, _, errOut := run("phone", "disable"); code != 0 {
		t.Fatalf("disable: %d %s", code, errOut)
	}
	if _, err := os.Stat(phoneKeyPath(home)); err == nil {
		t.Error("the key file survived disable")
	}
	if _, out, _ := run("phone", "status"); !strings.Contains(out, "not enabled") {
		t.Errorf("status after: %s", out)
	}
}

// Intent (task goal): doctor checks port 8444 once the phone server is enabled, and not before.
func TestDoctorChecksPhonePortOnlyWhenEnabled(t *testing.T) {
	keepNode(t)
	var ports []int
	old := probeKept
	probeKept = func(ctx context.Context, k fly.KeptInfo, d time.Duration) error {
		ports = append(ports, k.Port)
		return nil
	}
	defer func() { probeKept = old }()
	check := func() []doctor.Result {
		cfg, _ := testApp().load(nil)
		be, _ := testApp().buildBackend(cfg)
		f := be.(*fly.Fly)
		var got []doctor.Result
		add := func(l doctor.Level, name, detail, fix string, _ ...string) {
			got = append(got, doctor.Result{Level: l, Name: name, Detail: detail})
		}
		_, st, err := f.Overview(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		testApp().checkKept(t.Context(), f, st, add, add)
		return got
	}
	check()
	if len(ports) != 1 || ports[0] != 8443 {
		t.Fatalf("before enable, probed ports %v", ports)
	}
	run("phone", "enable")
	ports = nil
	got := check()
	if len(ports) != 2 || ports[1] != 8444 {
		t.Fatalf("after enable, probed ports %v", ports)
	}
	last := got[len(got)-1]
	if last.Name != "phone server port" || last.Level != doctor.OK {
		t.Errorf("last result %+v", last)
	}
}

// Intent (captain's report that Hiddify showed Unknown): the file phone profile writes, which is what a paste
// imports, starts with the profile-title line and the JSON after that line is still the phone profile.
func TestPhoneProfileFileStartsWithTheTitleHiddifyReads(t *testing.T) {
	home, _ := keepNode(t)
	if code, _, errOut := run("phone", "enable"); code != 0 {
		t.Fatalf("enable: %d\n%s", code, errOut)
	}
	path := filepath.Join(t.TempDir(), "profile.json")
	code, out, errOut := run("phone", "profile", path, "--qr")
	if code != 0 {
		t.Fatalf("profile: %d\n%s", code, errOut)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	const line = "#profile-title: satmux-flight\n"
	if !strings.HasPrefix(string(raw), line) {
		t.Fatalf("file starts %q", raw[:min(60, len(raw))])
	}
	var cfg map[string]any
	if err := json.Unmarshal(raw[len(line):], &cfg); err != nil {
		t.Fatalf("JSON after the title line: %v", err)
	}
	var server string
	for _, o := range cfg["outbounds"].([]any) {
		if m := o.(map[string]any); m["type"] == "shadowsocks" {
			server, _ = m["server"].(string)
		}
	}
	if server == "" || server != flyString(home, "kept_host") {
		t.Errorf("shadowsocks server %q, want the kept node %q", server, flyString(home, "kept_host"))
	}
	key, _ := os.ReadFile(phoneKeyPath(home))
	if strings.Contains(out+errOut, strings.TrimSpace(string(key))) {
		t.Error("the QR output or the steps contain the key")
	}
	if !strings.Contains(out, "▀") {
		t.Error("no QR code on stdout")
	}
	for _, want := range []string{"Settings > DNS > Turn on fake DNS", "satellite round trip per new site name", "UDP 443"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("printed steps lack %q:\n%s", want, errOut)
		}
	}
}

// Intent (captain's ask for fewer steps): phone enable with no kept node recorded creates one, says its cost
// and expiry, adds the phone server, and without a terminal prints phone profile --qr instead of waiting.
func TestPhoneEnableIsTheOneSetupCommand(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	code, out, errOut := run("phone", "enable", "--region", "nrt", "--for", "72h")
	if code != 0 {
		t.Fatalf("enable: %d\n%s", code, errOut)
	}
	for _, want := range []string{"created", "$2.30 a month", "node drop", "phone profile --qr", "Settings > DNS > Turn on fake DNS", "satellite round trip per new site name"} {
		if !strings.Contains(errOut, want) {
			t.Errorf("missing %q:\n%s", want, errOut)
		}
	}
	if strings.Contains(out, "▀") || strings.Contains(errOut, "waiting up to 10 minutes") {
		t.Errorf("without a terminal it drew a QR or waited:\n%s\n%s", out, errOut)
	}
	app := flyString(home, "kept_app")
	if !strings.HasPrefix(app, "satmux-kept-nrt-") {
		t.Errorf("kept app %q", app)
	}
	if d := time.Until(time.Unix(keptDeadlines(t, home).Serving, 0)); d < 71*time.Hour || d > 73*time.Hour {
		t.Errorf("expiry %v from now, want about 72h", d)
	}
	if _, st, _ := run("phone", "status"); !strings.Contains(st, app) || !strings.Contains(st, ":8444") {
		t.Errorf("status after the one command:\n%s", st)
	}
	if code, _, errOut = run("phone", "enable"); code != 0 || strings.Contains(errOut, " created ") {
		t.Errorf("second enable: %d\n%s", code, errOut)
	}
	if n := strings.Count(fakeApps(t), "satmux-kept"); n != 1 {
		t.Errorf("%d kept apps", n)
	}
}

// Intent (captain's ask for fewer steps): --for and --region on phone enable do not reset a node that is
// already recorded. node extend is what moves its period.
func TestPhoneEnableDoesNotResetARecordedNode(t *testing.T) {
	home, _ := keepNode(t)
	first := keptDeadlines(t, home).Serving
	code, _, errOut := run("phone", "enable", "--for", "1h", "--region", "sin")
	if code != 0 {
		t.Fatalf("enable: %d\n%s", code, errOut)
	}
	if keptDeadlines(t, home).Serving != first {
		t.Errorf("expiry moved from %d to %d", first, keptDeadlines(t, home).Serving)
	}
	if !strings.Contains(errOut, "already recorded") {
		t.Errorf("did not say the flags were unused:\n%s", errOut)
	}
	if !strings.HasPrefix(flyString(home, "kept_app"), "satmux-kept-lhr-") {
		t.Errorf("region flag changed the recorded node %s", flyString(home, "kept_app"))
	}
}

func withPhoneTerminal(t *testing.T, probe func(context.Context, *fly.Fly, string) (int, error)) {
	t.Helper()
	oldTerm, oldPoll, oldWait, oldProbe := stdoutIsTerminal, appPollEvery, appConnectWait, phoneProbe
	stdoutIsTerminal = func(io.Writer) bool { return true }
	appPollEvery = 5 * time.Millisecond
	appConnectWait = 300 * time.Millisecond
	phoneProbe = probe
	t.Cleanup(func() {
		stdoutIsTerminal, appPollEvery, appConnectWait, phoneProbe = oldTerm, oldPoll, oldWait, oldProbe
	})
}

// Intent (captain's ask for fewer steps): in a terminal, phone enable draws the titled QR, prints the phone
// steps, and says the phone connected when the poll up uses in app mode sees a connection on port 8444.
func TestPhoneEnableInATerminalWaitsAndSaysThePhoneConnected(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	var calls atomic.Int32
	withPhoneTerminal(t, func(_ context.Context, _ *fly.Fly, app string) (int, error) {
		if !strings.HasPrefix(app, "satmux-kept-lhr-") {
			t.Errorf("polled %s", app)
		}
		if calls.Add(1) < 2 {
			return 0, nil
		}
		return 1, nil
	})
	code, out, errOut := run("phone", "enable", "--region", "lhr")
	if code != 0 {
		t.Fatalf("enable: %d\n%s", code, errOut)
	}
	if !strings.Contains(out, "▀") {
		t.Error("no QR code")
	}
	for _, want := range []string{
		"Settings > DNS > Turn on fake DNS",
		"satellite round trip per new site name",
		"A new scan adds a profile",
		"the phone connected",
		"UDP 443",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("missing %q:\n%s", want, errOut)
		}
	}
	if strings.Contains(errOut, "phone profile --qr") {
		t.Error("after drawing the QR it still pointed at phone profile --qr")
	}
	key, _ := os.ReadFile(phoneKeyPath(home))
	if strings.Contains(out+errOut, strings.TrimSpace(string(key))) {
		t.Error("the QR or the steps contain the key")
	}
	if calls.Load() < 2 {
		t.Errorf("poll ran %d times, want at least 2", calls.Load())
	}
}

// Intent (captain's ask for fewer steps): --no-qr skips the QR and the wait even in a terminal.
func TestPhoneEnableNoQRDoesNotWait(t *testing.T) {
	setup(t)
	fakeFly(t, "ok")
	withPhoneTerminal(t, func(context.Context, *fly.Fly, string) (int, error) {
		t.Error("polled despite --no-qr")
		return 0, nil
	})
	code, out, errOut := run("phone", "enable", "--no-qr", "--region", "lhr")
	if code != 0 {
		t.Fatalf("enable: %d\n%s", code, errOut)
	}
	if strings.Contains(out, "▀") || !strings.Contains(errOut, "phone profile --qr") || strings.Contains(errOut, "the phone connected") || !strings.Contains(errOut, "Settings > DNS > Turn on fake DNS") {
		t.Errorf("stdout %q\nstderr %s", out, errOut)
	}
}

// Intent (captain's ask for fewer steps): Ctrl-C ends only the wait. The kept node and the phone server stay.
func TestPhoneEnableCtrlCEndsOnlyTheWait(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	oldCtx := phoneWaitContext
	phoneWaitContext = func(parent context.Context) (context.Context, context.CancelFunc) {
		ctx, cancel := context.WithCancel(parent)
		time.AfterFunc(20*time.Millisecond, cancel)
		return ctx, cancel
	}
	t.Cleanup(func() { phoneWaitContext = oldCtx })
	withPhoneTerminal(t, func(context.Context, *fly.Fly, string) (int, error) { return 0, nil })
	appConnectWait = time.Minute
	code, _, errOut := run("phone", "enable", "--region", "lhr")
	if code != 0 {
		t.Fatalf("enable: %d\n%s", code, errOut)
	}
	if !strings.Contains(errOut, "the wait ended") || strings.Contains(errOut, "the phone connected") {
		t.Errorf("wait result:\n%s", errOut)
	}
	app := flyString(home, "kept_app")
	if app == "" {
		t.Fatal("the kept node was removed")
	}
	if _, st, _ := run("phone", "status"); !strings.Contains(st, app) || !strings.Contains(st, ":8444") {
		t.Errorf("phone server after Ctrl-C:\n%s", st)
	}
}
