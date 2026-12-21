package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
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
