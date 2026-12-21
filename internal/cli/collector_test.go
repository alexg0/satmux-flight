package cli

import (
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// collectorRig lists a leftover node stopped 30 hours ago and one stopped 2 hours ago, as another computer's
// throwaway nodes, on the flyctl stand-in. It returns the stand-in's apps file.
func collectorRig(t *testing.T) string {
	home := setup(t)
	_ = home
	fakeFly(t, "ok")
	d := os.Getenv("FAKE_DIR")
	os.WriteFile(filepath.Join(d, "apps"), []byte("satmux-temp-lax-aaaaaa\nsatmux-temp-lax-bbbbbb\n"), 0o600)
	for app, ago := range map[string]time.Duration{"satmux-temp-lax-aaaaaa": 30 * time.Hour, "satmux-temp-lax-bbbbbb": 2 * time.Hour} {
		os.WriteFile(filepath.Join(d, "machines-"+app), []byte("stopped"), 0o600)
		os.WriteFile(filepath.Join(d, "events-"+app), []byte(strconv.FormatInt(time.Now().Add(-ago).UnixMilli(), 10)), 0o600)
	}
	return filepath.Join(d, "apps")
}

// Intent (task goal): nodes deletes the leftovers stopped longer than fly.leftover_after without anyone running
// `nodes --delete`, and says what it deleted and when it last ran.
func TestNodesRunsTheLeftoverCollectorAndSaysSo(t *testing.T) {
	apps := collectorRig(t)
	code, out, errOut := run("nodes")
	if code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	if b, _ := os.ReadFile(apps); strings.TrimSpace(string(b)) != "satmux-temp-lax-bbbbbb" {
		t.Errorf("apps left on Fly: %q, want only the one stopped 2h ago", b)
	}
	if !strings.Contains(errOut, "last deleted satmux-temp-lax-aaaaaa") || !strings.Contains(errOut, "the leftover collector last ran") {
		t.Errorf("nodes must say what it deleted and when it ran:\n%s", errOut)
	}
}

// Intent (task goal): fly.leftover_after is the setting that decides how long a node must have been stopped.
func TestLeftoverAfterSettingDecidesWhatNodesDeletes(t *testing.T) {
	apps := collectorRig(t)
	if code, _, e := run("config", "set", "fly.leftover_after", "48h"); code != 0 {
		t.Fatal(e)
	}
	run("nodes")
	if b, _ := os.ReadFile(apps); !strings.Contains(string(b), "aaaaaa") {
		t.Errorf("a node stopped 30h was deleted under a 48h setting: %q", b)
	}
	if code, _, _ := run("config", "set", "fly.leftover_after", "10m"); code != 2 {
		t.Errorf("a setting under an hour must be refused (exit %d)", code)
	}
}

// Intent (task goal): doctor runs the collector and reports what it deleted.
func TestDoctorRunsTheLeftoverCollector(t *testing.T) {
	apps := collectorRig(t)
	_, out, _ := run("doctor", "--json")
	if b, _ := os.ReadFile(apps); strings.Contains(string(b), "aaaaaa") {
		t.Errorf("doctor left the old node: %q", b)
	}
	if !strings.Contains(out, "leftover collector") || !strings.Contains(out, "satmux-temp-lax-aaaaaa") {
		t.Errorf("doctor does not report the deletion:\n%s", out)
	}
}

// Intent (task goal): up and off run the collector too, but only once an hour, because a person waits on them.
func TestUpAndOffRunTheCollectorOnceAnHour(t *testing.T) {
	apps := collectorRig(t)
	busy, err := net.Listen("tcp", "127.0.0.1:0") // up gets as far as making its node, then cannot start the client
	if err != nil {
		t.Fatal(err)
	}
	defer busy.Close()
	_, port, _ := net.SplitHostPort(busy.Addr().String())
	run("config", "set", "http_port", port)
	run("up", "--temp", "--no-route")
	if b, _ := os.ReadFile(apps); strings.Contains(string(b), "aaaaaa") || !strings.Contains(string(b), "bbbbbb") {
		t.Fatalf("up must delete the node stopped 30h and keep the one stopped 2h: %q", b)
	}
	d := os.Getenv("FAKE_DIR")
	f, _ := os.OpenFile(filepath.Join(d, "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-temp-lax-cccccc\n")
	f.Close()
	os.WriteFile(filepath.Join(d, "machines-satmux-temp-lax-cccccc"), []byte("stopped"), 0o600)
	os.WriteFile(filepath.Join(d, "events-satmux-temp-lax-cccccc"), []byte(strconv.FormatInt(time.Now().Add(-40*time.Hour).UnixMilli(), 10)), 0o600)
	run("off", "0")
	if b, _ := os.ReadFile(apps); !strings.Contains(string(b), "cccccc") {
		t.Errorf("off ran the collector again within the hour: %q", b)
	}
	// once the hour has passed, off runs it
	os.Remove(filepath.Join(stateDir(os.Getenv("HOME")), "fly", "sweep-last"))
	run("off", "0")
	if b, _ := os.ReadFile(apps); strings.Contains(string(b), "cccccc") {
		t.Errorf("off did not run the collector when it was due: %q", b)
	}
	f, _ = os.OpenFile(filepath.Join(d, "apps"), os.O_APPEND|os.O_WRONLY, 0o600)
	f.WriteString("satmux-temp-lax-cccccc\n")
	f.Close()
	os.WriteFile(filepath.Join(d, "machines-satmux-temp-lax-cccccc"), []byte("stopped"), 0o600)
	os.WriteFile(filepath.Join(d, "events-satmux-temp-lax-cccccc"), []byte(strconv.FormatInt(time.Now().Add(-40*time.Hour).UnixMilli(), 10)), 0o600)
	// nodes always runs it
	run("nodes")
	if b, _ := os.ReadFile(apps); strings.Contains(string(b), "cccccc") {
		t.Errorf("nodes did not run the collector: %q", b)
	}
}

// Intent (reviewer finding): a config that failed to load falls back to defaults, so neither off nor doctor may
// run the collector on it; the person's own fly.leftover_after could be longer than the default.
func TestCollectorDoesNotRunOnAConfigThatFailedToLoad(t *testing.T) {
	apps := collectorRig(t)
	path := os.Getenv("HOME") + "/.config/satmux-flight/config.toml"
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte("[fly]\nleftover_after = \"5m\"\n"), 0o600)
	run("off", "0")
	run("doctor", "--json")
	if b, _ := os.ReadFile(apps); !strings.Contains(string(b), "aaaaaa") {
		t.Errorf("the collector ran on a config that failed to load: %q", b)
	}
}
