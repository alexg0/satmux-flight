package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/client"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/doctor"
	"github.com/alexg0/satmux-flight/internal/keys"
	"github.com/alexg0/satmux-flight/internal/route"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func setup(t *testing.T) (home string) {
	home = filepath.Join(t.TempDir(), "Users", "alice")
	os.MkdirAll(home, 0o700)
	for k, v := range map[string]string{
		"HOME": home, "XDG_CONFIG_HOME": "", "XDG_STATE_HOME": "", "GH_CONFIG_DIR": "", "SATMUX_FLIGHT_CONFIG": "", "SATMUX_FLIGHT_STATE": "",
		"SATMUX_BACKEND": "", "SATMUX_DURATION": "", "SATMUX_FLY_REGION": "", "FLY_API_TOKEN": "",
	} {
		t.Setenv(k, v)
	}
	return home
}

func run(args ...string) (int, string, string) {
	var o, e bytes.Buffer
	code := Run("test", args, &o, &e)
	return code, o.String(), e.String()
}

func fakeFly(t *testing.T, whoami string) {
	abs, _ := filepath.Abs("../fly/testdata/fakefly.sh")
	dir := t.TempDir()
	if err := os.Symlink(abs, filepath.Join(dir, "fly")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", t.TempDir())
	t.Setenv("FAKE_WHOAMI", whoami)
}

// Intent (spec): exit codes 0 ok, 2 usage, 3 needs login, 4 network unreachable.
func TestExitCodes(t *testing.T) {
	setup(t)
	if code, _, _ := run("up", "banana"); code != 2 {
		t.Errorf("bad duration: exit %d, want 2", code)
	}
	if code, _, _ := run("up", "0"); code != 2 {
		t.Errorf("zero duration: exit %d, want 2", code)
	}
	if code, _, _ := run("bogus"); code != 2 {
		t.Errorf("unknown command: exit %d, want 2", code)
	}
	if code, _, _ := run("config", "set", "carriers", "many"); code != 2 {
		t.Errorf("bad config value: exit %d, want 2", code)
	}
	if code, out, _ := run("--version"); code != 0 || strings.TrimSpace(out) != "test" {
		t.Errorf("--version: %d %q", code, out)
	}
	for mode, want := range map[string]int{"notoken": 3, "rejected": 3, "proxy": 4} {
		fakeFly(t, mode)
		code, _, errOut := run("up", "1h")
		if code != want {
			t.Errorf("fly whoami %s: exit %d, want %d\n%s", mode, code, want, errOut)
		}
		if mode == "notoken" && !strings.Contains(errOut, "auth login") {
			t.Errorf("without a terminal, the login command must be printed: %s", errOut)
		}
		if mode == "proxy" && strings.Contains(errOut, "[y/N]") {
			t.Errorf("an unreachable Fly must not prompt: %s", errOut)
		}
	}
}

// Intent (captain): up, doctor, status and the installers never write the config file; only config init/set do.
func TestOnlyConfigCommandsWriteTheFile(t *testing.T) {
	home := setup(t)
	fakeFly(t, "notoken")
	cfgFile := filepath.Join(home, ".config", "satmux-flight", "config.toml")
	run("up", "1h")
	run("doctor", "--offline")
	run("status")
	run("config", "show")
	run("config", "path")
	run("off", "0")
	if _, err := os.Stat(cfgFile); !os.IsNotExist(err) {
		t.Fatalf("a command other than config init/set wrote %s", cfgFile)
	}
	if code, _, _ := run("config", "set", "fly.region", "lhr"); code != 0 {
		t.Fatalf("config set failed")
	}
	if b, _ := os.ReadFile(cfgFile); !strings.Contains(string(b), `region = "lhr"`) {
		t.Errorf("set did not write the file: %s", b)
	}
	code, out, _ := run("config", "show")
	if code != 0 || !strings.Contains(out, "fly.region") || !strings.Contains(out, "lhr") || !strings.Contains(out, "(file)") {
		t.Errorf("config show: %d\n%s", code, out)
	}
	code, out, _ = run("--region", "sin", "config", "show")
	if !strings.Contains(out, "sin") || !strings.Contains(out, "(flag)") {
		t.Errorf("the flag must win and say so:\n%s", out)
	}
}

// Intent (spec): doctor --json for agents; --report removes IPs; a key file readable by others is a failure with a fix.
func TestDoctorJSONAndKeyMode(t *testing.T) {
	home := setup(t)
	keyFile := filepath.Join(home, ".config", "satmux-flight", "psk")
	os.MkdirAll(filepath.Dir(keyFile), 0o700)
	os.WriteFile(keyFile, []byte("x"), 0o644)
	code, out, _ := run("doctor", "--offline", "--json")
	if code != 1 || !strings.Contains(out, `"name": "key file"`) || !strings.Contains(out, `"level": "fail"`) || !strings.Contains(out, "chmod") {
		t.Errorf("exit %d\n%s", code, out)
	}
	_, rep, _ := run("doctor", "--offline", "--report")
	if strings.Contains(rep, "alice") || !strings.Contains(rep, "[user]") {
		t.Errorf("--report leaked the home folder:\n%s", rep)
	}
}

// plugin puts a satmux-flight-backend-<name> script on PATH whose body is sh; every call is logged to the
// returned file as "<verb> <args>".
func plugin(t *testing.T, name, body string) (logFile string) {
	t.Helper()
	dir := t.TempDir()
	logFile = filepath.Join(t.TempDir(), "calls.log")
	script := "#!/bin/sh\necho \"$*\" >>" + logFile + "\n" + body
	if err := os.WriteFile(filepath.Join(dir, "satmux-flight-backend-"+name), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return logFile
}

func stateDir(home string) string { return filepath.Join(home, ".local", "state", "satmux-flight") }

// Intent (spec): off undoes the session that up started. A session started on one backend is ended on that
// backend even if the config now names another, and a failed end is retried by running off again.
func TestOffUsesTheBackendThatStartedTheSession(t *testing.T) {
	home := setup(t)
	calls := plugin(t, "pinned", `if [ "$1" = down ] && [ -f "$FAIL_DOWN" ]; then echo "boom" >&2; exit 5; fi`)
	fail := filepath.Join(t.TempDir(), "fail-down")
	os.WriteFile(fail, nil, 0o600)
	t.Setenv("FAIL_DOWN", fail)
	fakeFly(t, "ok") // the config's own backend is fly; it must not be asked to end anything
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "pinned", "port": "8443"}})
	os.WriteFile(filepath.Join(st, "deadline"), []byte("9999999999\n"), 0o600)

	code, _, errOut := run("off", "0")
	if code != backendExit5 {
		t.Fatalf("a failing backend end must fail off with 5, got %d\n%s", code, errOut)
	}
	if readSession(st) == nil {
		t.Fatal("session record dropped although the node was not ended; a retry could no longer find it")
	}
	if _, err := os.Stat(filepath.Join(st, "deadline")); err != nil {
		t.Error("deadline dropped before the node was ended")
	}
	os.Remove(fail)
	if code, _, errOut := run("off", "0"); code != 0 {
		t.Fatalf("retry failed: %d\n%s", code, errOut)
	}
	if readSession(st) != nil {
		t.Error("session record kept after a successful end")
	}
	b, _ := os.ReadFile(calls)
	if got := strings.Count(string(b), "down 0s"); got != 2 {
		t.Errorf("plugin saw %d down calls, want 2 (one failed, one retried):\n%s", got, b)
	}
	if fb, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "calls.log")); strings.Contains(string(fb), "apps") {
		t.Errorf("the config's fly backend was used to end a plugin session:\n%s", fb)
	}
}

const backendExit5 = 5

// busyHTTPPort occupies a port and points http_port at it, so the client cannot start and up fails fast, after
// the backend has already answered.
func busyHTTPPort(t *testing.T) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	_, port, _ := net.SplitHostPort(l.Addr().String())
	if code, _, errOut := run("config", "set", "http_port", port); code != 0 {
		t.Fatalf("config set: %d\n%s", code, errOut)
	}
}

// Intent (captain's choice: clean up confirmed new resources, keep uncertain ones): a start that fails after
// the backend said it made the node ends that node and leaves no session record behind.
func TestFailedUpEndsTheNodeItConfirmedMaking(t *testing.T) {
	home := setup(t)
	calls := plugin(t, "flaky", `case "$1" in up) cat >/dev/null; echo "ENDPOINT 127.0.0.1 1 flaky-1 new";; esac`)
	run("config", "set", "backend", "flaky")
	busyHTTPPort(t)
	code, _, errOut := run("up", "1h")
	if code != 6 {
		t.Fatalf("exit %d, want 6\n%s", code, errOut)
	}
	b, _ := os.ReadFile(calls)
	if !strings.Contains(string(b), "down 0s") {
		t.Errorf("the failed start left the node it made running; plugin calls:\n%s", b)
	}
	if readSession(stateDir(home)) != nil {
		t.Error("session record left behind after a clean rollback")
	}
}

// Intent (captain's choice): a failed start never ends a node it did not confirm making: a node the backend
// merely found, and one whose creation is uncertain because the backend broke its contract, both stay. The
// session is marked kept, so no later teardown ends them, and off names each backend's own review path.
func TestFailedUpKeepsNodesItDidNotConfirmMaking(t *testing.T) {
	for name, body := range map[string]string{
		"found, not made": `case "$1" in up) cat >/dev/null; echo "ENDPOINT 127.0.0.1 1 flaky-1";; esac`,
		"uncertain":       `case "$1" in up) cat >/dev/null; echo "no endpoint here";; esac`,
	} {
		t.Run(name, func(t *testing.T) {
			home := setup(t)
			calls := plugin(t, "flaky", body)
			run("config", "set", "backend", "flaky")
			busyHTTPPort(t)
			if code, _, errOut := run("up", "1h"); code == 0 {
				t.Fatalf("up succeeded\n%s", errOut)
			}
			b, _ := os.ReadFile(calls)
			if strings.Contains(string(b), "down") {
				t.Errorf("a node this attempt did not confirm making was ended:\n%s", b)
			}
			if sess := readSession(stateDir(home)); sess == nil || !sess.Keep {
				t.Fatalf("the failed start must record that the node is kept for review: %+v", sess)
			}
			// Later teardown (auto-off runs the same code) restores settings but never ends a kept node.
			code, out, errOut := run("off", "0")
			if code != 0 {
				t.Fatalf("off after the failed start: %d\n%s", code, errOut)
			}
			if b, _ := os.ReadFile(calls); strings.Contains(string(b), "down") {
				t.Errorf("teardown ended a node the failed start did not confirm making:\n%s", b)
			}
			if !strings.Contains(out+errOut, "kept") || !strings.Contains(out+errOut, "off --release") {
				t.Errorf("no per-backend review path was given:\n%s%s", out, errOut)
			}
			// The hold outlives the teardown: a second off, even with --now, must not take the no-session path
			// and end the node either.
			if code, out, errOut := run("off", "--now"); code != 0 || !strings.Contains(out+errOut, "kept") {
				t.Fatalf("second off: %d\n%s%s", code, out, errOut)
			}
			if b, _ := os.ReadFile(calls); strings.Contains(string(b), "down") {
				t.Errorf("a repeated teardown ended the held node:\n%s", b)
			}
			if sess := readSession(stateDir(home)); sess == nil || !sess.Keep {
				t.Fatalf("the hold was lost after teardown: %+v", sess)
			}
			// Only an explicit release clears it, and it never ends the node.
			if code, _, errOut := run("off", "--release"); code != 0 {
				t.Fatalf("release: %d\n%s", code, errOut)
			}
			if readSession(stateDir(home)) != nil {
				t.Error("the hold is still recorded after --release")
			}
			if b, _ := os.ReadFile(calls); strings.Contains(string(b), "down") {
				t.Errorf("release ended the node:\n%s", b)
			}
		})
	}
}

// Intent (review: release is explicit and narrow): off --release clears only a hold; a recorded session that is
// not held is left exactly as it was.
func TestReleaseLeavesASessionThatIsNotHeld(t *testing.T) {
	home := setup(t)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "fly"}, ID: "n1"})
	if code, _, errOut := run("off", "--release"); code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if sess := readSession(st); sess == nil || sess.ID != "n1" {
		t.Errorf("release removed a session that was not held: %+v", sess)
	}
}

// Intent (review: release keeps recovery state): while a client record remains, or this Mac is still recorded
// as routed, release refuses and the whole record, pins included, stays for off to finish.
func TestReleaseRefusesWhileLocalCleanupIsUnfinished(t *testing.T) {
	for name, prep := range map[string]func(st string){
		"client record remains": func(st string) { os.WriteFile(filepath.Join(st, "client.child"), []byte("999999\n"), 0o600) },
		"still routed":          func(st string) {},
	} {
		t.Run(name, func(t *testing.T) {
			home := setup(t)
			st := stateDir(home)
			os.MkdirAll(st, 0o700)
			sess := &session{Pins: map[string]string{"backend": "fly", "http_port": "8118"}, Keep: true, Routed: name == "still routed", Services: []string{"Wi-Fi"}}
			writeSession(st, sess)
			prep(st)
			if code, _, _ := run("off", "--release"); code != 2 {
				t.Errorf("exit %d, want a refusal", code)
			}
			if got := readSession(st); got == nil || !got.Keep || got.Pins["http_port"] != "8118" {
				t.Errorf("the record was erased: %+v", got)
			}
		})
	}
}

// Intent (review: hold before acquisition): the hold is on disk before the backend is asked for a node, so a
// stop at any point inside the acquisition leaves it; a node the backend confirms making lifts it at once.
func TestTheHoldIsRecordedBeforeTheBackendActs(t *testing.T) {
	home := setup(t)
	seen := filepath.Join(t.TempDir(), "session-during-up")
	plugin(t, "flaky", `case "$1" in up) cat >/dev/null; cp '`+filepath.Join(stateDir(home), "session.json")+`' '`+seen+`'; echo "ENDPOINT 127.0.0.1 1 flaky-1";; esac`)
	run("config", "set", "backend", "flaky")
	busyHTTPPort(t)
	run("up", "1h")
	if b, _ := os.ReadFile(seen); !strings.Contains(string(b), `"keep": true`) {
		t.Errorf("no hold on disk while the backend ran: %q", b)
	}
}

// Intent (review: guidance must work): a held node stays recorded after off, so the refusal to start another
// backend names the release step that actually clears it.
func TestSwitchingBackendsPastAHeldNodeNamesTheRelease(t *testing.T) {
	home := setup(t)
	plugin(t, "other", "exit 0")
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "ssh", "ssh.host": "me@vps", "port": "8443"}, Keep: true})
	run("config", "set", "backend", "other")
	if code, _, errOut := run("up", "1h"); code != 2 || !strings.Contains(errOut, "off --release") {
		t.Errorf("exit %d\n%s", code, errOut)
	}
}

// Intent (spec): a different backend may not start while another session's node is still recorded.
func TestUpRefusesToOrphanARecordedSession(t *testing.T) {
	home := setup(t)
	plugin(t, "other", "exit 0")
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "ssh", "ssh.host": "me@vps", "port": "8443"}})
	run("config", "set", "backend", "other")
	if code, _, errOut := run("up", "1h"); code != 2 || !strings.Contains(errOut, "satmux-flight off") {
		t.Errorf("exit %d, want 2 telling the user to run off\n%s", code, errOut)
	}
}

// Intent (captain): only init and set create the config file, so config edit refuses when there is none, and
// an empty EDITOR does not crash.
func TestConfigEditNeverCreatesTheFile(t *testing.T) {
	home := setup(t)
	t.Setenv("EDITOR", "   ")
	if code, _, _ := run("config", "edit"); code != 2 {
		t.Errorf("config edit without a file: exit %d, want 2", code)
	}
	if _, err := os.Stat(filepath.Join(home, ".config", "satmux-flight", "config.toml")); !os.IsNotExist(err) {
		t.Error("config edit created the file")
	}
}

// Intent (spec): --report is shareable in every format: --json must not bypass it, and raw backend output is dropped.
func TestDoctorReportJSONIsRedacted(t *testing.T) {
	setup(t)
	plugin(t, "leaky", `echo "node 198.51.100.9 token=SECRETVALUE for bob@example.com" >&2; exit 5`)
	run("config", "set", "backend", "leaky")
	code, out, _ := run("doctor", "--json", "--report")
	if code != 1 {
		t.Fatalf("exit %d\n%s", code, out)
	}
	for _, bad := range []string{"198.51.100.9", "SECRETVALUE", "bob@example.com", "alice"} {
		if strings.Contains(out, bad) {
			t.Errorf("--json --report leaked %q:\n%s", bad, out)
		}
	}
}

// Intent (spec): doctor --offline makes no network request, whatever else is asked.
func TestDoctorOfflineSkipsFetch(t *testing.T) {
	setup(t)
	_, out, _ := run("doctor", "--offline", "--fetch")
	if !strings.Contains(out, "test fetch: skipped (--offline)") {
		t.Errorf("--offline --fetch must skip the fetch:\n%s", out)
	}
}

// Intent: bad numbers produce a usage error, not a crash.
func TestBadInputsAreUsageErrors(t *testing.T) {
	setup(t)
	for _, args := range [][]string{{"bench", "--runs", "0"}, {"bench", "--url", "::nope"}, {"up", "99999999999999d"}, {"config", "set", "http_port", "70000"}, {"config", "set", "duration", "9999999999h"}, {"up", "--carriers=-3"}} {
		code, _, errOut := run(args...)
		if code != 2 {
			t.Errorf("%v: exit %d, want 2\n%s", args, code, errOut)
		}
		if args[0] == "up" && strings.HasPrefix(args[1], "--carriers") && !strings.Contains(errOut, "carriers") {
			t.Errorf("an explicit bad --carriers must be named in the error, got %q", errOut)
		}
	}
}

// Intent: an IPv6 relay address is bracketed so the client can dial it.
func TestRelayAddrBracketsIPv6(t *testing.T) {
	for host, want := range map[string]string{"203.0.113.7": "203.0.113.7:8443", "relay.example.com": "relay.example.com:8443", "2001:db8::7": "[2001:db8::7]:8443"} {
		if got := relayAddr(host, 8443); got != want {
			t.Errorf("relayAddr(%q) = %q, want %q", host, got, want)
		}
	}
}

func testApp() *App {
	var c CLI
	return &App{Version: "test", Globals: &c.Globals, Out: &bytes.Buffer{}, Err: &bytes.Buffer{}}
}

// Intent (spec): shutdown restores the Mac, then stops the client, then ends the node; a renewed session is
// not shut down; and a failed restore leaves the client and the node alone.
func TestTeardownOrderRenewalAndRestoreFailure(t *testing.T) {
	home := setup(t)
	var order []string
	calls := plugin(t, "order", `exit 0`)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "order", "port": "8443"}})
	a := testApp()
	cfg, err := a.loadActive(nil)
	if err != nil {
		t.Fatal(err)
	}
	stop := func(*config.Config) error { order = append(order, "stop-client"); return nil }

	if ran, err := a.teardown(context.Background(), cfg, 0, "test", stop, func() bool { return false }); ran || err != nil || len(order) != 0 {
		t.Fatalf("a renewed session was shut down: ran=%v err=%v order=%v", ran, err, order)
	}
	if b, _ := os.ReadFile(calls); len(b) != 0 {
		t.Fatalf("backend was called for a renewed session:\n%s", b)
	}

	os.WriteFile(filepath.Join(st, "saved-settings.json"), []byte("{not json"), 0o600) // restore cannot read it
	if ran, err := a.teardown(context.Background(), cfg, 0, "test", stop, nil); !ran || err == nil || len(order) != 0 {
		t.Fatalf("restore failure: ran=%v err=%v order=%v; the client must stay up", ran, err, order)
	}
	if b, _ := os.ReadFile(calls); len(b) != 0 {
		t.Fatalf("the node was ended although the Mac's settings were not restored:\n%s", b)
	}

	os.Remove(filepath.Join(st, "saved-settings.json"))
	if ran, err := a.teardown(context.Background(), cfg, 0, "test", stop, nil); !ran || err != nil || len(order) != 1 {
		t.Fatalf("clean shutdown: ran=%v err=%v order=%v", ran, err, order)
	}
	if b, _ := os.ReadFile(calls); !strings.Contains(string(b), "down 0s") {
		t.Errorf("node not ended:\n%s", b)
	}
}

// Intent: a stale pid file whose number now belongs to another program is never trusted or signaled.
func TestForeignPidIsNotTheSupervisor(t *testing.T) {
	home := setup(t)
	sleeper := exec.Command("sleep", "30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer sleeper.Process.Kill()
	go sleeper.Wait()
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	os.WriteFile(filepath.Join(st, "client.pid"), []byte(strconv.Itoa(sleeper.Process.Pid)+"\n"), 0o600)
	cfg, err := testApp().load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if daemonPID(cfg) != 0 {
		t.Error("an unrelated process was taken for the supervisor")
	}
	if err := stopDaemon(cfg); err != nil {
		t.Fatal(err)
	}
	if !pidAlive(sleeper.Process.Pid) {
		t.Error("stopDaemon killed a process that is not the supervisor")
	}
}

// Intent (exact restore, review): recovery after a lost saved-settings file switches off a proxy on this tool's
// port only when a recorded session routed the Mac; with no session the same proxy is someone else's.
func TestRecoveryNeedsARecordedRoutedSession(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	for _, c := range []struct {
		name    string
		session *session
		want    string
	}{
		{"no session", nil, "Yes|127.0.0.1|8118"},
		{"routed session", &session{Pins: map[string]string{"backend": "manual", "manual.host": "127.0.0.1"}, Routed: true, Services: []string{"Wi-Fi"}}, "No|127.0.0.1|8118"},
		{"session that changed only git", &session{Pins: map[string]string{"backend": "manual", "manual.host": "127.0.0.1"}, Routed: true}, "Yes|127.0.0.1|8118"},
	} {
		t.Run(c.name, func(t *testing.T) {
			home := setup(t)
			ns := t.TempDir()
			bin, _ := filepath.Abs("../route/testdata/bin")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			t.Setenv("FAKE_NS", ns)
			t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
			t.Setenv("GH_CONFIG_DIR", t.TempDir())
			os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
			os.WriteFile(filepath.Join(ns, "Wi_Fi.web"), []byte("Yes|127.0.0.1|8118\n"), 0o600)
			st := stateDir(home)
			os.MkdirAll(st, 0o700)
			if c.session != nil {
				writeSession(st, c.session)
			}
			a := testApp()
			cfg, err := a.loadActive(nil)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := a.teardown(context.Background(), cfg, 0, "test", func(*config.Config) error { return nil }, nil); err != nil {
				t.Fatal(err)
			}
			got, _ := os.ReadFile(filepath.Join(ns, "Wi_Fi.web"))
			if strings.TrimSpace(string(got)) != c.want {
				t.Errorf("web proxy is %q, want %q", got, c.want)
			}
		})
	}
}

// Intent (review: shutdown order): stopping the client also ends the client process the supervisor started,
// even when the supervisor is already gone or stuck, so no client is left behind; another instance of the
// supervisor on other ports is not taken for this one.
func TestStopDaemonEndsTheClientChildAndIgnoresOtherInstances(t *testing.T) {
	home := setup(t)
	start := func(argv0 string) *exec.Cmd {
		c := exec.Command("bash", "-c", `exec -a "$0" sleep 30`, argv0)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		go c.Wait()
		t.Cleanup(func() { c.Process.Kill() })
		return c
	}
	child := start("satmux-flight _client --addr 1.2.3.4:8443 --http 127.0.0.1:8118")
	other := start("satmux-flight _daemon --addr 5.6.7.8:8443 --http 127.0.0.1:9999")
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	cfg, err := testApp().load(nil)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // let exec -a take effect before ps reads the command line
	if err := writePIDFile(filepath.Join(st, "client.child"), child.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := writePIDFile(filepath.Join(st, "client.pid"), other.Process.Pid); err != nil {
		t.Fatal(err)
	}
	if err := stopDaemon(cfg); err != nil {
		t.Fatal(err)
	}
	if pidAlive(child.Process.Pid) {
		t.Error("the client child survived stopDaemon")
	}
	if !pidAlive(other.Process.Pid) {
		t.Error("stopDaemon killed a supervisor of another instance (other ports)")
	}
}

// Intent (review: process identity): a pid record with no start time, or with another process's start time,
// never lets off signal that process; the first is reported and kept, the second is treated as already gone.
func TestStopDaemonNeverSignalsAnUnverifiedProcess(t *testing.T) {
	home := setup(t)
	c := exec.Command("bash", "-c", `exec -a "$0" sleep 30`, "satmux-flight _client --addr 1.2.3.4:8443 --http 127.0.0.1:8118")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go c.Wait()
	t.Cleanup(func() { c.Process.Kill() })
	time.Sleep(300 * time.Millisecond)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	cfg, _ := testApp().load(nil)
	path := filepath.Join(st, "client.child")
	os.WriteFile(path, []byte(strconv.Itoa(c.Process.Pid)+"\n"), 0o600)
	if err := stopDaemon(cfg); err == nil || !pidAlive(c.Process.Pid) {
		t.Fatalf("a record without a start time: err=%v alive=%v", err, pidAlive(c.Process.Pid))
	}
	if _, err := os.Stat(path); err != nil {
		t.Error("the unverified record was forgotten")
	}
	if err := stopPID(c.Process.Pid, "Mon Jan  1 00:00:00 2001", "_client"); err != nil || !pidAlive(c.Process.Pid) {
		t.Fatalf("stopPID signalled a process whose start time differs from the record: err=%v alive=%v", err, pidAlive(c.Process.Pid))
	}
	os.WriteFile(path, []byte(strconv.Itoa(c.Process.Pid)+"\tMon Jan  1 00:00:00 2001\n"), 0o600)
	if err := stopDaemon(cfg); err != nil || !pidAlive(c.Process.Pid) {
		t.Fatalf("a record of another start time: err=%v alive=%v", err, pidAlive(c.Process.Pid))
	}
}

// Intent (review: no key in logs): a plugin that prints the key while ending the node, a verb that never
// received it on stdin, still cannot put it into off's error output.
func TestPluginCleanupOutputNeverShowsTheKey(t *testing.T) {
	home := setup(t)
	plugin(t, "leaky", `if [ "$1" = down ]; then echo "cleanup read key $(cat "$HOME/.config/satmux-flight/psk")" >&2; exit 5; fi`)
	cfg, err := testApp().load(nil)
	if err != nil {
		t.Fatal(err)
	}
	k, _, err := keys.LoadOrCreate(cfg.Paths.Key)
	if err != nil {
		t.Fatal(err)
	}
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "leaky", "port": "8443"}})
	code, out, errOut := run("off", "0")
	if code != backendExit5 {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if strings.Contains(out+errOut, k.Encode()) || !strings.Contains(errOut, "[key]") {
		t.Errorf("the key reached the output (or the redaction marker is missing):\n%s", errOut)
	}
}

// Intent (approved matching-key rule): when up refuses an existing Fly node because its key differs, it must
// not then delete that node in its failure cleanup.
func TestKeyMismatchRefusalDoesNotDeleteTheNode(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	app := "satmux-temp-lhr-abc123"
	fake := os.Getenv("FAKE_DIR")
	os.WriteFile(filepath.Join(fake, "apps"), []byte(app+"\n"), 0o600)
	os.WriteFile(filepath.Join(fake, "machines-"+app), []byte("started\n"), 0o600)
	os.WriteFile(filepath.Join(fake, "ips-"+app), []byte("203.0.113.5\n"), 0o600)
	fd := filepath.Join(stateDir(home), "fly")
	os.MkdirAll(fd, 0o700)
	os.WriteFile(filepath.Join(fd, "current-app"), []byte(app+"\n"), 0o600)
	os.WriteFile(filepath.Join(fd, "owned-apps"), []byte(app+"\n"), 0o600)
	os.WriteFile(filepath.Join(fd, "key-"+app), []byte("hash-of-another-key\n"), 0o600)
	os.WriteFile(filepath.Join(fd, "id-"+app), []byte("id-"+app+"\n"), 0o600)
	code, _, errOut := run("up", "1h")
	if code != 5 || !strings.Contains(errOut, "different relay key") {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if b, _ := os.ReadFile(filepath.Join(fake, "calls.log")); strings.Contains(string(b), "apps destroy") {
		t.Errorf("the refused node was deleted by the failure cleanup:\n%s", b)
	}
}

// Intent (exact restore, review): once the Mac's settings are restored and only ending the node failed, a
// retry must not take a proxy someone else set on the same port for a leftover of this tool.
func TestRetryAfterFailedNodeEndLeavesSamePortProxyAlone(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	home := setup(t)
	ns := t.TempDir()
	bin, _ := filepath.Abs("../route/testdata/bin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_NS", ns)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	fail := filepath.Join(t.TempDir(), "fail")
	os.WriteFile(fail, nil, 0o600)
	t.Setenv("FAIL_DOWN", fail)
	plugin(t, "flaky2", `if [ "$1" = down ] && [ -f "$FAIL_DOWN" ]; then echo boom >&2; exit 5; fi`)
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
	web := filepath.Join(ns, "Wi_Fi.web")
	os.WriteFile(web, []byte("Yes|127.0.0.1|8118\n"), 0o600)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "flaky2", "port": "8443"}, Routed: true, Services: []string{"Wi-Fi"}})
	if code, _, errOut := run("off", "0"); code != backendExit5 {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if s := readSession(st); s == nil || s.Routed {
		t.Fatalf("session after restore: %+v (it must stay for the retry, no longer marked routed)", s)
	}
	os.WriteFile(web, []byte("Yes|127.0.0.1|8118\n"), 0o600) // someone else sets it meanwhile
	os.Remove(fail)
	if code, _, errOut := run("off", "0"); code != 0 {
		t.Fatalf("retry: exit %d\n%s", code, errOut)
	}
	if got, _ := os.ReadFile(web); strings.TrimSpace(string(got)) != "Yes|127.0.0.1|8118" {
		t.Errorf("the retry switched off a proxy this tool does not own: %q", got)
	}
}

// Intent (exact restore): once saved settings are restored, a failed client stop must not leave the session
// marked routed, or the retry would switch off a proxy someone set on the same port meanwhile.
func TestSavedRestoreThenFailedStopLeavesLaterProxyAlone(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	home := setup(t)
	ns := t.TempDir()
	bin, _ := filepath.Abs("../route/testdata/bin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_NS", ns)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
	web := filepath.Join(ns, "Wi_Fi.web")
	os.WriteFile(web, []byte("No|127.0.0.1|8118\n"), 0o600)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "manual", "manual.host": "127.0.0.1"}, Routed: true, Services: []string{"Wi-Fi"}})
	a := testApp()
	cfg, err := a.loadActive(nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := router(cfg, a).Enable(route.Options{System: true}, route.Target{HTTPAddr: "127.0.0.1:8118", SOCKSAddr: "127.0.0.1:1080"}); err != nil {
		t.Fatal(err)
	}
	failing := func(*config.Config) error { return errors.New("stuck") }
	if _, err := a.teardown(context.Background(), cfg, 0, "test", failing, nil); err == nil {
		t.Fatal("the failed stop was not reported")
	}
	if s := readSession(st); s == nil || s.Routed {
		t.Fatalf("session after a restored Mac and failed stop: %+v", s)
	}
	os.WriteFile(web, []byte("Yes|127.0.0.1|8118\n"), 0o600) // someone else's proxy, set after the restore
	if _, err := a.teardown(context.Background(), cfg, 0, "test", func(*config.Config) error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(web); strings.TrimSpace(string(got)) != "Yes|127.0.0.1|8118" {
		t.Errorf("the retry switched off a proxy this session did not install: %q", got)
	}
}

// Intent (approved lifecycle): a renewal with different client settings is refused before the backend is
// touched, and the working session's record and client stay as they were.
func TestRenewalWithChangedSettingsIsRefusedBeforeTheBackend(t *testing.T) {
	home := setup(t)
	calls := plugin(t, "renew", `exit 0`)
	c := exec.Command("bash", "-c", `exec -a "$0" sleep 30`, "satmux-flight _daemon --addr 1.2.3.4:8443 --http 127.0.0.1:8118")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go c.Wait()
	t.Cleanup(func() { c.Process.Kill() })
	time.Sleep(300 * time.Millisecond)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	if err := writePIDFile(filepath.Join(st, "client.pid"), c.Process.Pid); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(st, "client.endpoint"), []byte("1.2.3.4:8443|some-other-key|127.0.0.1:8118|127.0.0.1:1080|4|\n"), 0o600)
	pcfg, err := testApp().load(map[string]string{"backend": "renew"})
	if err != nil {
		t.Fatal(err)
	}
	before := &session{Pins: pinsOf(pcfg), Addr: "1.2.3.4:8443", ID: "n1"}
	writeSession(st, before)
	code, _, errOut := run("--backend", "renew", "up", "1h")
	if code != 2 || !strings.Contains(errOut, "already running with other settings") {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if b, _ := os.ReadFile(calls); strings.Contains(string(b), "up") {
		t.Errorf("the backend was asked to start before the refusal:\n%s", b)
	}
	if s := readSession(st); s == nil || s.ID != "n1" || s.Addr != "1.2.3.4:8443" {
		t.Errorf("the working session's record changed: %+v", s)
	}
	if !pidAlive(c.Process.Pid) {
		t.Error("the working client was stopped")
	}
}

// Intent (off undoes the session up started): a config file that is valid TOML but holds an unusable value
// unrelated to the session does not stop off from restoring and ending the recorded node.
func TestOffIgnoresAnUnrelatedInvalidConfigValue(t *testing.T) {
	home := setup(t)
	calls := plugin(t, "cleanup", `exit 0`)
	cf := filepath.Join(home, ".config", "satmux-flight", "config.toml")
	os.MkdirAll(filepath.Dir(cf), 0o700)
	os.WriteFile(cf, []byte("carriers = 0\n"), 0o600)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "cleanup", "port": "8443"}})
	if code, _, errOut := run("off", "0"); code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if b, _ := os.ReadFile(calls); !strings.Contains(string(b), "down") {
		t.Errorf("the recorded node was not ended:\n%s", b)
	}
}

// Intent (test before routing): where the proxy ports cannot be tied to the client (no lsof), up refuses to
// route before it acquires anything, and the backend is never called.
func TestUpRefusesToRouteWithoutLsofBeforeAcquiring(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("routing is macOS only")
	}
	setup(t)
	calls := plugin(t, "nolsof", `exit 0`)
	first := strings.SplitN(os.Getenv("PATH"), string(os.PathListSeparator), 2)[0] // the plugin's folder
	t.Setenv("PATH", first)
	code, _, errOut := run("--backend", "nolsof", "up", "1h")
	if code != 6 || !strings.Contains(errOut, "lsof") {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if b, _ := os.ReadFile(calls); len(b) != 0 {
		t.Errorf("the backend was called before the refusal:\n%s", b)
	}
}

// Intent (exact restore): with the saved settings lost, recovery clears only the services this session
// recorded changing; a service enabled afterwards that happens to hold a proxy on the same port is left alone.
func TestRecoveryClearsOnlyServicesTheSessionChanged(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	home := setup(t)
	ns := t.TempDir()
	bin, _ := filepath.Abs("../route/testdata/bin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_NS", ns)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\nEthernet\n"), 0o600)
	os.WriteFile(filepath.Join(ns, "Wi_Fi.web"), []byte("Yes|127.0.0.1|8118\n"), 0o600)
	os.WriteFile(filepath.Join(ns, "Ethernet.web"), []byte("Yes|127.0.0.1|8118\n"), 0o600)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "manual", "manual.host": "127.0.0.1"}, Routed: true, Services: []string{"Wi-Fi"}})
	a := testApp()
	cfg, err := a.loadActive(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.teardown(context.Background(), cfg, 0, "test", func(*config.Config) error { return nil }, nil); err != nil {
		t.Fatal(err)
	}
	wifi, _ := os.ReadFile(filepath.Join(ns, "Wi_Fi.web"))
	eth, _ := os.ReadFile(filepath.Join(ns, "Ethernet.web"))
	if strings.TrimSpace(string(wifi)) != "No|127.0.0.1|8118" || strings.TrimSpace(string(eth)) != "Yes|127.0.0.1|8118" {
		t.Errorf("wifi %q ethernet %q", wifi, eth)
	}
}

// Intent (off undoes the session up started): an unusable config with no recorded session must not turn the
// default backend into authority to end a Fly app; with a recorded session the pinned backend still ends.
func TestUnusableConfigWithoutSessionDoesNotEndTheDefaultBackend(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	fake := os.Getenv("FAKE_DIR")
	app := "satmux-temp-lhr-abc123"
	os.WriteFile(filepath.Join(fake, "apps"), []byte(app+"\n"), 0o600)
	fd := filepath.Join(stateDir(home), "fly")
	os.MkdirAll(fd, 0o700)
	for f, v := range map[string]string{"current-app": app, "owned-apps": app, "id-" + app: "id-" + app} {
		os.WriteFile(filepath.Join(fd, f), []byte(v+"\n"), 0o600)
	}
	cf := filepath.Join(home, ".config", "satmux-flight", "config.toml")
	os.MkdirAll(filepath.Dir(cf), 0o700)
	os.WriteFile(cf, []byte("backend = \"manual\"\ncarriers = 0\n"), 0o600)
	if code, _, errOut := run("off", "--now"); code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if b, _ := os.ReadFile(filepath.Join(fake, "calls.log")); strings.Contains(string(b), "apps destroy") {
		t.Errorf("a Fly app was deleted on the authority of a defaulted backend:\n%s", b)
	}
}

// Intent (review: hold across teardown): a failed start that only reused a verified Fly app keeps it through
// the first off and through a second one; neither deletes the app, because the hold survives local cleanup.
func TestTwoOffsAfterAFailedFlyReuseNeverDeleteTheApp(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	fake := os.Getenv("FAKE_DIR")
	app := "satmux-temp-lhr-abc123"
	os.WriteFile(filepath.Join(fake, "apps"), []byte(app+"\n"), 0o600)
	os.WriteFile(filepath.Join(fake, "machines-"+app), []byte("started\n"), 0o600)
	os.WriteFile(filepath.Join(fake, "ips-"+app), []byte("203.0.113.9\n"), 0o600)
	fd := filepath.Join(stateDir(home), "fly")
	os.MkdirAll(fd, 0o700)
	for f, v := range map[string]string{"current-app": app, "owned-apps": app, "id-" + app: "id-" + app} {
		os.WriteFile(filepath.Join(fd, f), []byte(v+"\n"), 0o600)
	}
	busyHTTPPort(t)
	code, _, errOut := run("up", "1h")
	if code == 0 {
		t.Fatalf("up succeeded\n%s", errOut)
	}
	if sess := readSession(stateDir(home)); sess == nil || !sess.Keep {
		t.Fatalf("no hold after the failed start (exit %d): %+v\n%s", code, sess, errOut)
	}
	for i := 0; i < 2; i++ {
		if c, out, e := run("off", "--now"); c != 0 {
			t.Fatalf("off %d: %d\n%s%s", i+1, c, out, e)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(fake, "calls.log")); strings.Contains(string(b), "apps destroy") {
		t.Errorf("a held Fly app was deleted:\n%s", b)
	}
}

// heldFlyApp sets up a verified, running Fly app that this tool made earlier, with the stand-in fly on PATH.
func heldFlyApp(t *testing.T) (home, fake, app string) {
	home = setup(t)
	fakeFly(t, "ok")
	fake = os.Getenv("FAKE_DIR")
	app = "satmux-temp-lhr-abc123"
	os.WriteFile(filepath.Join(fake, "apps"), []byte(app+"\n"), 0o600)
	os.WriteFile(filepath.Join(fake, "machines-"+app), []byte("started\n"), 0o600)
	os.WriteFile(filepath.Join(fake, "ips-"+app), []byte("203.0.113.9\n"), 0o600)
	fd := filepath.Join(stateDir(home), "fly")
	os.MkdirAll(fd, 0o700)
	for f, v := range map[string]string{"current-app": app, "owned-apps": app, "id-" + app: "id-" + app} {
		os.WriteFile(filepath.Join(fd, f), []byte(v+"\n"), 0o600)
	}
	return
}

func destroyed(fake string) bool {
	b, _ := os.ReadFile(filepath.Join(fake, "calls.log"))
	return strings.Contains(string(b), "apps destroy")
}

// Intent (review: unknown state is not no state): a session record that exists but cannot be read says nothing
// about what was started, so off never takes the default Fly path to end the app; the record stays for repair.
func TestOffWithAnUnreadableSessionRecordLeavesTheFlyAppAlone(t *testing.T) {
	home, fake, _ := heldFlyApp(t)
	st := stateDir(home)
	os.WriteFile(filepath.Join(st, "session.json"), []byte("{not json"), 0o600)
	code, _, errOut := run("off", "--now")
	if code == 0 || !strings.Contains(errOut, "session record") {
		t.Errorf("an unreadable record was treated as no session: exit %d\n%s", code, errOut)
	}
	if destroyed(fake) {
		t.Error("the Fly app was deleted on the authority of an unreadable record")
	}
	if b, _ := os.ReadFile(filepath.Join(st, "session.json")); string(b) != "{not json" {
		t.Errorf("the record was overwritten or removed: %q", b)
	}
	if code, _, _ := run("up", "1h"); code != 2 {
		t.Errorf("up started over an unreadable record: exit %d", code)
	}
	if code, out, errOut := run("off", "--release"); code == 0 || strings.Contains(out+errOut, "no node is being held") {
		t.Errorf("release said nothing is held although the record cannot be read: exit %d\n%s%s", code, out, errOut)
	}
}

// Intent (review: unknown ownership keeps records): with a session record that cannot be read, the pins that
// say which ports and process records belong to the session are unknown, so off with default settings leaves
// the client records in place and signals nothing.
func TestOffWithAnUnreadableSessionRecordKeepsTheClientRecords(t *testing.T) {
	home := setup(t)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	for _, f := range []string{"client.pid", "client.child"} {
		if err := writePIDFile(filepath.Join(st, f), cmd.Process.Pid); err != nil {
			t.Fatal(err)
		}
	}
	os.WriteFile(filepath.Join(st, "session.json"), []byte("{not json"), 0o600)
	if code, _, errOut := run("off"); code == 0 || !strings.Contains(errOut, "left alone") {
		t.Errorf("exit %d\n%s", code, errOut)
	} else if !strings.Contains(errOut, "keep ") || strings.Contains(errOut, "fix or remove") ||
		strings.Contains(errOut, "then delete") || strings.Contains(errOut, "and run `satmux-flight off`") || !strings.Contains(errOut, "does not identify a target") {
		t.Errorf("the guidance must keep the record, not tell people to remove it first:\n%s", errOut)
	}
	for _, f := range []string{"client.pid", "client.child", "session.json"} {
		if _, err := os.Stat(filepath.Join(st, f)); err != nil {
			t.Errorf("%s was removed: %v", f, err)
		}
	}
	if err := cmd.Process.Signal(syscall.Signal(0)); err != nil {
		t.Errorf("the process was signalled: %v", err)
	}
}

// Intent (review: a hold covers delayed deletes): a delete scheduled by an earlier off that has come due is not
// run by the reaper while a hold is on record, and is run once there is none.
func TestReaperLeavesAHeldAppWhoseScheduledDeleteCameDue(t *testing.T) {
	home, fake, app := heldFlyApp(t)
	st := stateDir(home)
	os.WriteFile(filepath.Join(st, "fly", "destroy-at"), []byte("1 "+app+"\n"), 0o600)
	writeSession(st, &session{Pins: map[string]string{"backend": "fly"}, Keep: true})
	if code, _, errOut := run("_reap"); code != 0 || destroyed(fake) {
		t.Fatalf("reaper: exit %d destroyed=%v\n%s", code, destroyed(fake), errOut)
	}
	if _, err := os.Stat(filepath.Join(st, "fly", "destroy-at")); err != nil {
		t.Error("the held app's schedule was dropped")
	}
	os.Remove(filepath.Join(st, "session.json"))
	if code, _, errOut := run("_reap"); code != 0 || !destroyed(fake) {
		t.Fatalf("without a hold the due delete must run: exit %d destroyed=%v\n%s", code, destroyed(fake), errOut)
	}
}

// Intent (review: hold racing a due delete): while up holds the state lock to record a hold, a due reaper does
// not read the hold and delete; it waits, and once the hold is on record it leaves the app alone.
func TestReaperWaitsForAHoldBeingRecordedAndThenLeavesTheApp(t *testing.T) {
	home, fake, app := heldFlyApp(t)
	st := stateDir(home)
	os.WriteFile(filepath.Join(st, "fly", "destroy-at"), []byte("1 "+app+"\n"), 0o600)
	lk, err := os.OpenFile(filepath.Join(st, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer lk.Close()
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	done := make(chan int)
	go func() { code, _, _ := run("_reap"); done <- code }()
	select {
	case <-done:
		t.Fatal("the reaper ran while up held the state lock")
	case <-time.After(700 * time.Millisecond):
	}
	if destroyed(fake) {
		t.Fatal("the app was deleted while the hold was being recorded")
	}
	writeSession(st, &session{Pins: map[string]string{"backend": "fly"}, Keep: true})
	syscall.Flock(int(lk.Fd()), syscall.LOCK_UN)
	if code := <-done; code != 0 || destroyed(fake) {
		t.Fatalf("reaper exit %d; destroyed=%v after the hold landed", code, destroyed(fake))
	}
}

// statusStandIn answers the client's status path like a client would and counts every other request, which
// is what a page fetched through the proxy looks like to it.
func statusStandIn(t *testing.T) (port string, proxied *atomic.Int64) {
	t.Helper()
	proxied = new(atomic.Int64)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == client.PathStatus {
			json.NewEncoder(w).Encode(client.Status{Relay: "203.0.113.7:8443", CarriersUp: 2, Carriers: []client.CarrierStatus{{}, {}}})
			return
		}
		proxied.Add(1)
	}))
	t.Cleanup(srv.Close)
	u, _ := url.Parse(srv.URL)
	return u.Port(), proxied
}

// Intent (review: readiness bound to the client): with no way to list listeners, a program answering the
// status path is not taken for the client: bench refuses before fetching anything through it.
func TestBenchWithAnUnverifiedAnswerFetchesNothing(t *testing.T) {
	setup(t)
	port, proxied := statusStandIn(t)
	if code, _, errOut := run("config", "set", "http_port", port); code != 0 {
		t.Fatalf("config set: %d\n%s", code, errOut)
	}
	t.Setenv("PATH", t.TempDir()) // no lsof
	code, out, errOut := run("bench", "--runs", "1", "--url", "http://example.invalid/")
	if code != 6 || !strings.Contains(errOut, "lsof") {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	if strings.Contains(out, "satmux") || proxied.Load() != 0 {
		t.Errorf("bench sent %d requests through an unverified answer and printed:\n%s", proxied.Load(), out)
	}
}

// Intent (review: readiness bound to the client): doctor with an unverified answer and a routed session says
// the client is unconfirmed - not "not running" - fetches nothing and does not offer `off --now`.
func TestDoctorWithAnUnverifiedAnswerIsNeitherDownNorReady(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	home := setup(t)
	port, proxied := statusStandIn(t)
	if code, _, errOut := run("config", "set", "http_port", port); code != 0 {
		t.Fatalf("config set: %d\n%s", code, errOut)
	}
	ns := t.TempDir()
	bin, _ := filepath.Abs("../route/testdata/bin")
	t.Setenv("PATH", bin+":/bin:/usr/bin") // stand-in networksetup; lsof lives in /usr/sbin on macOS, so it is absent
	t.Setenv("FAKE_NS", ns)
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
	os.WriteFile(filepath.Join(ns, "Wi_Fi.web"), []byte("Yes|127.0.0.1|"+port+"\n"), 0o600)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "manual", "port": "8443"}, Routed: true, Services: []string{"Wi-Fi"}})
	cfg, err := testApp().loadActive(nil)
	if err != nil {
		t.Fatal(err)
	}
	var rep doctor.Report
	add := func(l doctor.Level, name, detail, fix string, fixCmd ...string) {
		rep.Results = append(rep.Results, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix, FixCmd: fixCmd})
	}
	a := testApp()
	cs := a.checkClient(cfg, add)
	a.checkProxies(cfg, cs, add)
	checkFetch(context.Background(), cfg, cs, false, add, add)
	var sb strings.Builder
	for _, r := range rep.Results {
		fmt.Fprintf(&sb, "%s | %s | %s | %s %v\n", r.Level, r.Name, r.Detail, r.Fix, r.FixCmd)
	}
	all := sb.String()
	if cs != clientUnverified || strings.Contains(all, "not running") || strings.Contains(all, "--now") || strings.Contains(all, "came back") {
		t.Errorf("state %v; an unverified answer was read as down, ready or a reason to tear down:\n%s", cs, all)
	}
	for _, want := range []string{"could not be confirmed", "skip | test fetch | skipped:", "warn | Mac proxies | on, and something answers"} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %q:\n%s", want, all)
		}
	}
	if proxied.Load() != 0 {
		t.Errorf("doctor fetched %d pages through an unverified answer", proxied.Load())
	}
}

// Intent (review: process identity): when the system cannot inspect a live process at all, off neither
// signals it nor forgets its record; the retry works once inspection does. This differs from a missing start
// field (reported) and from a different start time (already gone), covered above.
func TestStopDaemonKeepsRecordsWhenInspectionFails(t *testing.T) {
	home := setup(t)
	c := exec.Command("bash", "-c", `exec -a "$0" sleep 30`, "satmux-flight _client --addr 1.2.3.4:8443 --http 127.0.0.1:8118")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go c.Wait()
	t.Cleanup(func() { c.Process.Kill() })
	time.Sleep(300 * time.Millisecond)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	cfg, _ := testApp().load(nil)
	start := procStart(c.Process.Pid)
	if start == "" {
		t.Fatal("could not read the start time")
	}
	path := filepath.Join(st, "client.child")
	os.WriteFile(path, []byte(strconv.Itoa(c.Process.Pid)+"\t"+start+"\n"), 0o600)
	pidFile := filepath.Join(st, "client.pid")
	os.WriteFile(pidFile, []byte(strconv.Itoa(c.Process.Pid)+"\t"+start+"\n"), 0o600)

	broken := t.TempDir()
	os.WriteFile(filepath.Join(broken, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
	t.Setenv("PATH", broken+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := stopDaemon(cfg); err == nil || !pidAlive(c.Process.Pid) {
		t.Fatalf("inspection failed: err=%v alive=%v", err, pidAlive(c.Process.Pid))
	}
	for _, f := range []string{path, pidFile} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s was forgotten although the process could not be inspected", filepath.Base(f))
		}
	}

	os.Remove(filepath.Join(broken, "ps"))
	os.Remove(pidFile)
	if err := stopDaemon(cfg); err != nil {
		t.Fatalf("retry with a working ps: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
	if pidAlive(c.Process.Pid) {
		t.Error("the retry did not stop the client")
	}
}

// stdin gives the command the typed answers as its standard input.
func stdin(t *testing.T, text string) {
	t.Helper()
	f, err := os.CreateTemp(t.TempDir(), "stdin")
	if err != nil {
		t.Fatal(err)
	}
	f.WriteString(text)
	f.Seek(0, 0)
	old := os.Stdin
	os.Stdin = f
	t.Cleanup(func() { os.Stdin = old; f.Close() })
}

// nodesRig has an expired unseen create proposal and one unrelated leftover app on the stand-in Fly.
func nodesRig(t *testing.T) (proposal, apps string) {
	home := setup(t)
	fakeFly(t, "ok")
	fd := filepath.Join(stateDir(home), "fly")
	os.MkdirAll(fd, 0o700)
	os.WriteFile(filepath.Join(fd, "create-proposal"), []byte("satmux-temp-lhr-aaaaaa "+strconv.FormatInt(time.Now().Add(-time.Hour).Unix(), 10)+"\n"), 0o600)
	apps = filepath.Join(os.Getenv("FAKE_DIR"), "apps")
	os.WriteFile(apps, []byte("satmux-temp-lax-abcdef\n"), 0o600)
	return filepath.Join(fd, "create-proposal"), apps
}

// Intent (review: ambiguous resource state): only y or yes forgets an unconfirmed create or deletes leftovers,
// each on its own question: "yep" is not consent, and a no to the first does not swallow the second answer.
func TestNodesDeleteAsksEachQuestionSeparatelyAndNeedsYesOrY(t *testing.T) {
	proposal, apps := nodesRig(t)
	stdin(t, "yep\nyep\n")
	if code, _, _ := run("nodes", "--delete"); code == 0 {
		t.Error("yep was taken for consent")
	}
	if _, err := os.Stat(proposal); err != nil {
		t.Error("the proposal was forgotten without a yes")
	}
	if b, _ := os.ReadFile(apps); !strings.Contains(string(b), "satmux-temp-lax-abcdef") {
		t.Error("a leftover was deleted without a yes")
	}
	stdin(t, "n\nyes\n") // no to forgetting, yes to deleting, typed together
	if code, out, errOut := run("nodes", "--delete"); code != 0 {
		t.Fatalf("exit %d\n%s%s", code, out, errOut)
	}
	if _, err := os.Stat(proposal); err != nil {
		t.Error("a no still forgot the proposal")
	}
	if b, _ := os.ReadFile(apps); strings.Contains(string(b), "satmux-temp-lax-abcdef") {
		t.Error("the second answer was lost: the confirmed leftover was not deleted")
	}
}

// Intent (review: process identity): a local record that exists but cannot be interpreted keeps both records
// and fails the stop, where a missing record is nothing to stop; a start-less record of a live process whose
// command line cannot be read is unknown too.
func TestStopDaemonKeepsUnreadableRecordsAndUnknownProcesses(t *testing.T) {
	home := setup(t)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	cfg, _ := testApp().load(nil)
	if err := stopDaemon(cfg); err != nil {
		t.Fatalf("no records: %v", err)
	}
	bad := filepath.Join(st, "client.pid")
	os.WriteFile(bad, []byte("garbage\n"), 0o600)
	child := filepath.Join(st, "client.child")
	os.WriteFile(child, []byte("1\tMon Jan  1 00:00:00 2001\n"), 0o600)
	if err := stopDaemon(cfg); err == nil {
		t.Error("a malformed record was treated as nothing to stop")
	}
	for _, f := range []string{bad, child} {
		if _, err := os.Stat(f); err != nil {
			t.Errorf("%s was removed", filepath.Base(f))
		}
	}
	os.Chmod(bad, 0) // exists but unreadable
	if err := stopDaemon(cfg); err == nil {
		t.Error("an unreadable record was treated as nothing to stop")
	}
	if _, err := os.Stat(bad); err != nil {
		t.Error("the unreadable record was removed")
	}
	os.Remove(bad)

	c := exec.Command("sleep", "30")
	c.Start()
	go c.Wait()
	t.Cleanup(func() { c.Process.Kill() })
	os.WriteFile(child, []byte(strconv.Itoa(c.Process.Pid)+"\n"), 0o600) // no start time
	broken := t.TempDir()
	os.WriteFile(filepath.Join(broken, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
	t.Setenv("PATH", broken+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := stopDaemon(cfg); err == nil || !pidAlive(c.Process.Pid) {
		t.Fatalf("an uninspectable process without a start time: err=%v alive=%v", err, pidAlive(c.Process.Pid))
	}
	if _, err := os.Stat(child); err != nil {
		t.Error("its record was removed")
	}
}

// Intent (review: readiness bound to the client): the supervisor's restart decision never counts an
// unverified answer as a recovery and never gives up because of one; a verified reconnect recovers and a
// real timeout gives up.
func TestRestartOutcomeKeepsUnverifiedApart(t *testing.T) {
	up := client.Status{CarriersUp: 2}
	for _, c := range []struct {
		name     string
		st       client.Status
		verified bool
		err      error
		failing  time.Duration
		want     restart
	}{
		{"unverified answer, long failing", up, false, nil, 10 * time.Minute, restartUnverified},
		{"verified reconnect", up, true, nil, 10 * time.Second, restartRecovered},
		{"verified but no carriers, within the window", client.Status{}, true, nil, 30 * time.Second, restartPending},
		{"verified but no carriers, past the window", client.Status{}, true, nil, 91 * time.Second, restartGaveUp},
		{"no answer, past the window", client.Status{}, false, errors.New("refused"), 2 * time.Minute, restartGaveUp},
	} {
		if got := restartOutcome(c.st, c.verified, c.err, c.failing); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

// Intent (review: readiness bound to the client): status labels an unverified answer in its main line, not UP.
func TestStatusLabelsAnUnverifiedAnswer(t *testing.T) {
	setup(t)
	port, _ := statusStandIn(t)
	if code, _, errOut := run("config", "set", "http_port", port); code != 0 {
		t.Fatalf("config set: %d\n%s", code, errOut)
	}
	t.Setenv("PATH", t.TempDir()) // no lsof
	_, out, _ := run("--backend", "manual", "status")
	line := strings.SplitN(out, "\n", 2)[0]
	if !strings.HasPrefix(line, "client:   UNVERIFIED") || strings.Contains(line, "UP") {
		t.Errorf("main line: %q", line)
	}
}

// Intent (review: recover only what the session wrote): doctor offers `off --now` only for a matching proxy
// on a service the session recorded; a match on another service is reported and left alone.
func TestDoctorOffersCleanupOnlyForRecordedServices(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	home := setup(t)
	ns := t.TempDir()
	bin, _ := filepath.Abs("../route/testdata/bin")
	t.Setenv("PATH", bin+":/bin:/usr/bin")
	t.Setenv("FAKE_NS", ns)
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\nEthernet\n"), 0o600)
	os.WriteFile(filepath.Join(ns, "Ethernet.web"), []byte("Yes|127.0.0.1|8118\n"), 0o600)
	os.WriteFile(filepath.Join(ns, "Wi_Fi.web"), []byte("No||0\n"), 0o600)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "manual", "port": "8443"}, Routed: true, Services: []string{"Wi-Fi"}})
	cfg, err := testApp().loadActive(nil)
	if err != nil {
		t.Fatal(err)
	}
	var rep doctor.Report
	add := func(l doctor.Level, name, detail, fix string, fixCmd ...string) {
		rep.Results = append(rep.Results, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix, FixCmd: fixCmd})
	}
	testApp().checkProxies(cfg, clientDown, add)
	if len(rep.Results) != 1 || rep.Results[0].Level != doctor.Warn || len(rep.Results[0].FixCmd) != 0 {
		t.Fatalf("a proxy on an unrecorded service was offered for cleanup: %+v", rep.Results)
	}
	os.WriteFile(filepath.Join(ns, "Wi_Fi.web"), []byte("Yes|127.0.0.1|8118\n"), 0o600)
	rep = doctor.Report{}
	testApp().checkProxies(cfg, clientDown, add)
	if len(rep.Results) != 1 || rep.Results[0].Level != doctor.Fail || len(rep.Results[0].FixCmd) == 0 {
		t.Fatalf("a matching proxy on a recorded service was not offered: %+v", rep.Results)
	}
}

// Intent (review: process identity): a start-less record of a live process is classified from one reading of
// its command line: when the first reading shows this tool's marker, a later failing read cannot turn it into
// "not ours" and let off forget the record.
func TestStartlessRecordIsClassifiedFromOneReading(t *testing.T) {
	home := setup(t)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	cfg, _ := testApp().load(nil)
	c := exec.Command("bash", "-c", `exec -a "$0" sleep 30`, "satmux-flight _client --addr 1.2.3.4:8443 --http 127.0.0.1:8118")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go c.Wait()
	t.Cleanup(func() { c.Process.Kill() })
	time.Sleep(300 * time.Millisecond)
	child := filepath.Join(st, "client.child")
	os.WriteFile(child, []byte(strconv.Itoa(c.Process.Pid)+"\n"), 0o600)
	realPS, _ := exec.LookPath("ps")
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	script := "#!/bin/sh\ncase \"$*\" in *command=*) echo x >>'" + count + "'; [ \"$(wc -l <'" + count + "')\" -gt 1 ] && exit 1;; esac\nexec " + realPS + " \"$@\"\n"
	os.WriteFile(filepath.Join(dir, "ps"), []byte(script), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := stopDaemon(cfg); err == nil || !pidAlive(c.Process.Pid) {
		t.Fatalf("err=%v alive=%v", err, pidAlive(c.Process.Pid))
	}
	if _, err := os.Stat(child); err != nil {
		t.Error("the record was forgotten after a failed second reading")
	}
}

// Intent (review: exact restoration): when the saved settings are gone, off says it switched settings off and
// restored none; it claims a restoration only when saved settings were put back.
func TestOffDoesNotClaimARestorationItDidNotDo(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	home := setup(t)
	ns := t.TempDir()
	bin, _ := filepath.Abs("../route/testdata/bin")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_NS", ns)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
	os.WriteFile(filepath.Join(ns, "Wi_Fi.web"), []byte("Yes|127.0.0.1|8118\n"), 0o600)
	plugin(t, "ok1", `exit 0`)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "ok1", "port": "8443"}, Routed: true, Services: []string{"Wi-Fi"}})
	code, out, errOut := run("off", "0")
	all := out + errOut
	if code != 0 || strings.Contains(all, "settings restored") || !strings.Contains(all, "none were restored") {
		t.Errorf("exit %d\n%s", code, all)
	}
}

// Intent (review: retryable recovery): if recovery cannot read a recorded service, off fails and keeps the
// routed session record, so the next off tries again and then clears the stale proxy.
func TestOffKeepsRecoveryRecordWhenAServiceCannotBeRead(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	home := setup(t)
	ns := t.TempDir()
	real, _ := filepath.Abs("../route/testdata/bin/networksetup")
	dir := t.TempDir()
	flag := filepath.Join(dir, "fail")
	os.WriteFile(flag, nil, 0o600)
	os.WriteFile(filepath.Join(dir, "networksetup"), []byte("#!/bin/sh\ncase \"$1\" in -get*) [ -f '"+flag+"' ] && exit 1;; esac\nexec '"+real+"' \"$@\"\n"), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_NS", ns)
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(t.TempDir(), "gitconfig"))
	t.Setenv("GH_CONFIG_DIR", t.TempDir())
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
	web := filepath.Join(ns, "Wi_Fi.web")
	os.WriteFile(web, []byte("Yes|127.0.0.1|8118\n"), 0o600)
	plugin(t, "ok2", `exit 0`)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "ok2", "port": "8443"}, Routed: true, Services: []string{"Wi-Fi"}})
	if code, _, _ := run("off", "0"); code == 0 {
		t.Fatal("off claimed success though a service could not be read")
	}
	if s := readSession(st); s == nil || !s.Routed || len(s.Services) == 0 {
		t.Fatalf("the recovery record was dropped: %+v", s)
	}
	os.Remove(flag)
	if code, _, errOut := run("off", "0"); code != 0 {
		t.Fatalf("retry: %d\n%s", code, errOut)
	}
	if got, _ := os.ReadFile(web); !strings.HasPrefix(string(got), "No") {
		t.Errorf("the stale proxy was not switched off on retry: %q", got)
	}
}

// Intent (review: diagnostics must tell unknown from off): when one proxy setting of a service cannot be read,
// doctor and status say so instead of reporting all proxies off or omitting the warning, and still list the
// matches they could read.
func TestDiagnosticsReportUnreadableProxySettings(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	setup(t)
	ns := t.TempDir()
	real, _ := filepath.Abs("../route/testdata/bin/networksetup")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "networksetup"), []byte("#!/bin/sh\ncase \"$1\" in -getsocksfirewallproxy) exit 1;; esac\nexec '"+real+"' \"$@\"\n"), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_NS", ns)
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\nEthernet\n"), 0o600)
	os.WriteFile(filepath.Join(ns, "Wi_Fi.web"), []byte("Yes|127.0.0.1|8118\n"), 0o600)

	_, out, errOut := run("doctor", "--offline")
	all := out + errOut
	if strings.Contains(all, "off on all services") || !strings.Contains(all, "could not read every service") {
		t.Errorf("doctor reported unreadable settings as off:\n%s", all)
	}
	_, out, errOut = run("status")
	if all = out + errOut; !strings.Contains(all, "could not read every service") {
		t.Errorf("status omitted the warning:\n%s", all)
	}
	_, out, _ = run("status", "--json")
	if !strings.Contains(out, "local_proxy_error") {
		t.Errorf("status --json omitted the read error:\n%s", out)
	}
}

// Intent (review: Linux status): where there are no system proxy settings, a missing networksetup is not a
// failure, so neither status format reports one.
func TestStatusOnAPlatformWithoutMacProxiesReportsNoProxyFailure(t *testing.T) {
	setup(t)
	macProxySettings = false
	t.Cleanup(func() { macProxySettings = runtime.GOOS == "darwin" })
	t.Setenv("PATH", t.TempDir()) // no networksetup here, as on Linux
	for _, args := range [][]string{{"status"}, {"status", "--json"}} {
		_, out, errOut := run(args...)
		if all := out + errOut; strings.Contains(all, "could not read every service") || strings.Contains(all, "local_proxy_error") {
			t.Errorf("%v reported a proxy failure on a platform without system proxies:\n%s", args, all)
		}
	}
}

// Intent (review: process identity): a ps that succeeds but prints nothing tells nothing about a live process,
// so both stop paths (record with and without a start time) keep the record and signal nothing.
func TestEmptyCommandLineReadIsUnknownForBothStopPaths(t *testing.T) {
	home := setup(t)
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	cfg, _ := testApp().load(nil)
	c := exec.Command("bash", "-c", `exec -a "$0" sleep 30`, "satmux-flight _client --addr 1.2.3.4:8443 --http 127.0.0.1:8118")
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	go c.Wait()
	t.Cleanup(func() { c.Process.Kill() })
	time.Sleep(300 * time.Millisecond)
	start := procStart(c.Process.Pid)
	realPS, _ := exec.LookPath("ps")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "ps"), []byte("#!/bin/sh\ncase \"$*\" in *command=*) exit 0;; esac\nexec '"+realPS+"' \"$@\"\n"), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	child := filepath.Join(st, "client.child")
	for name, rec := range map[string]string{"no start time": strconv.Itoa(c.Process.Pid) + "\n", "with start time": strconv.Itoa(c.Process.Pid) + "\t" + start + "\n"} {
		os.WriteFile(child, []byte(rec), 0o600)
		if err := stopDaemon(cfg); err == nil || !pidAlive(c.Process.Pid) {
			t.Errorf("%s: err=%v alive=%v", name, err, pidAlive(c.Process.Pid))
		}
		if _, err := os.Stat(child); err != nil {
			t.Errorf("%s: the record was forgotten", name)
		}
	}
}

// Intent (review: guidance must name what exists): only Fly nodes are listed by `nodes`, a manual relay is not
// managed, and an ssh relay is stopped on its host, so each kept-node message points at its own path.
func TestReviewHintNamesEachBackendsOwnPath(t *testing.T) {
	setup(t)
	for backendName, want := range map[string]string{
		"fly":    "nodes --delete",
		"manual": "never started or stopped",
		"ssh":    "keeps running on me@vps",
		"other":  "backend's own tools",
	} {
		if backendName == "ssh" {
			run("config", "set", "ssh.host", "me@vps")
		}
		run("config", "set", "backend", backendName)
		cfg, err := testApp().load(nil)
		if err != nil {
			t.Fatal(backendName, err)
		}
		if got := testApp().reviewHint(cfg); !strings.Contains(got, want) || !strings.Contains(got, "off --release") || strings.Contains(got, "`satmux-flight off` ends") {
			t.Errorf("%s: %q lacks %q", backendName, got, want)
		}
	}
	// The verified current Fly app is never offered by nodes --delete, so its hint names the real way to end it.
	home := os.Getenv("HOME")
	run("config", "set", "backend", "fly")
	os.MkdirAll(filepath.Join(stateDir(home), "fly"), 0o700)
	os.WriteFile(filepath.Join(stateDir(home), "fly", "current-app"), []byte("satmux-abc\n"), 0o600)
	cfg, err := testApp().load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := testApp().reviewHint(cfg); strings.Contains(got, "fly apps destroy") || !strings.Contains(got, "will not name it") {
		t.Errorf("a name Fly cannot confirm was offered for deleting: %q", got)
	}
}

// Intent (review: guidance names only a verified app): a current app whose id Fly no longer shows is listed but
// unverified, and is not named for deleting.
func TestReviewHintDoesNotNameAnUnverifiedFlyApp(t *testing.T) {
	heldFlyApp(t)
	t.Setenv("FAKE_NO_ID", "1")
	cfg, err := testApp().load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := testApp().reviewHint(cfg); strings.Contains(got, "fly apps destroy") || !strings.Contains(got, "will not name it") {
		t.Errorf("an unverified app was named: %q", got)
	}
}

// Intent (review: guidance names only a verified app): a current app that Fly confirms is named for
// `fly apps destroy`, never for `nodes --delete`.
func TestReviewHintNamesAVerifiedCurrentFlyApp(t *testing.T) {
	_, _, app := heldFlyApp(t)
	cfg, err := testApp().load(nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := testApp().reviewHint(cfg); !strings.Contains(got, "fly apps destroy "+app) || strings.Contains(got, "nodes --delete` ends") {
		t.Errorf("verified current app hint: %q", got)
	}
}

// Intent (review: final session write): when the record of a successful start cannot be written, the start is
// undone by the real failed-start rollback with the write fault still in place: the Mac's proxy settings are
// back as they were, the client processes are gone, the deadline is removed, a node this attempt made is ended
// and one it only found stays, and nothing is announced as on. A renewal that changes nothing keeps its routing
// and client; one that newly routes puts the settings and the earlier deadline bytes back and keeps the client.
func TestRecordStartUndoesWithTheWriteStillFailing(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("system proxies are macOS only")
	}
	const oldDeadline = "9999999999\n"
	const original = "No|10.9.9.9|3128\n"
	type fx struct {
		cfg         *config.Config
		undo        *startUndo
		calls, st   string
		ns          string
		app         *App
		sess        *session
		daemon      *exec.Cmd
		child       *exec.Cmd
		announced   bool
		prevBytes   []byte
		hadDeadline bool
	}
	proc := func(t *testing.T, argv0 string) *exec.Cmd {
		c := exec.Command("bash", "-c", `exec -a "$0" sleep 60`, argv0)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		go c.Wait()
		t.Cleanup(func() { c.Process.Kill() })
		return c
	}
	setupFx := func(t *testing.T, held, renewal bool) *fx {
		home := setup(t)
		calls := plugin(t, "flaky", `case "$1" in up) cat >/dev/null; echo "ENDPOINT 127.0.0.1 1 flaky-1 new";; esac`)
		bin, _ := filepath.Abs("../route/testdata/bin")
		t.Setenv("PATH", bin+":"+os.Getenv("PATH")) // stand-in networksetup
		ns := t.TempDir()
		t.Setenv("FAKE_NS", ns)
		os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
		os.WriteFile(filepath.Join(ns, "Wi_Fi.web"), []byte(original), 0o600)
		t.Setenv("SATMUX_BACKEND", "flaky")
		a := &App{Globals: &Globals{}, Err: new(bytes.Buffer), Out: new(bytes.Buffer)}
		cfg, err := a.loadForCleanup(nil)
		if err != nil {
			t.Fatal(err)
		}
		be, err := a.buildBackend(cfg)
		if err != nil {
			t.Fatal(err)
		}
		st := stateDir(home)
		os.MkdirAll(st, 0o700)
		pins := pinsOf(cfg)
		sess := &session{Pins: pins, Addr: "127.0.0.1:1", ID: "flaky-1", Keep: held}
		if err := writeSession(st, sess); err != nil {
			t.Fatal(err)
		}
		daemon := proc(t, "satmux-flight _daemon --addr 1.2.3.4:8443 --http "+httpAddr(cfg))
		child := proc(t, "satmux-flight _client --addr 1.2.3.4:8443 --http "+httpAddr(cfg))
		time.Sleep(300 * time.Millisecond)
		if err := writePIDFile(filepath.Join(st, "client.pid"), daemon.Process.Pid); err != nil {
			t.Fatal(err)
		}
		if err := writePIDFile(filepath.Join(st, "client.child"), child.Process.Pid); err != nil {
			t.Fatal(err)
		}
		// The routing this start installed, and the deadline it armed over the earlier one.
		t.Cleanup(func() { router(cfg, a).Restore() })
		tg := route.Target{HTTPAddr: httpAddr(cfg), SOCKSAddr: socksAddr(cfg), GhSocket: filepath.Join(st, "gh.sock"), RelayHost: "203.0.113.9"}
		if err := router(cfg, a).Enable(route.Options{System: true}, tg); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(filepath.Join(st, "deadline"), []byte("1\n"), 0o600)
		f := &fx{cfg: cfg, st: st, ns: ns, calls: calls, app: a, daemon: daemon, child: child, hadDeadline: renewal, prevBytes: []byte(oldDeadline),
			sess: &session{Pins: pins, Addr: "127.0.0.1:1", ID: "flaky-1", Routed: true, Services: []string{"Wi-Fi"}}}
		f.undo = &startUndo{a: a, cfg: cfg, be: be, pins: pins, acquired: !held, working: renewal}
		os.MkdirAll(sessionPath(st)+".tmp", 0o700) // the record can no longer be written
		return f
	}
	record := func(f *fx, working, newRouting bool) error {
		return f.app.recordStart(f.cfg, working, newRouting, f.sess, func() { f.announced = true },
			func() error { return putDeadlineBack(f.cfg, f.prevBytes, f.hadDeadline) }, f.undo.rollback)
	}
	downs := func(f *fx) int { b, _ := os.ReadFile(f.calls); return strings.Count(string(b), "down") }
	web := func(f *fx) string { b, _ := os.ReadFile(filepath.Join(f.ns, "Wi_Fi.web")); return string(b) }
	deadline := func(f *fx) string { b, _ := os.ReadFile(filepath.Join(f.st, "deadline")); return string(b) }
	routedOn := func(f *fx) bool { return strings.HasPrefix(web(f), "Yes|127.0.0.1|") }
	t.Run("new node made by this attempt", func(t *testing.T) {
		f := setupFx(t, false, false)
		if !routedOn(f) {
			t.Fatalf("the fixture did not route: %q", web(f))
		}
		if err := record(f, false, true); err == nil || f.announced {
			t.Fatalf("err=%v announced=%v", err, f.announced)
		}
		if web(f) != original {
			t.Errorf("the Mac's proxy settings were not put back: %q", web(f))
		}
		if pidAlive(f.daemon.Process.Pid) || pidAlive(f.child.Process.Pid) {
			t.Error("the client was left running")
		}
		if downs(f) != 1 {
			t.Errorf("the confirmed-new node was not ended: %d down calls", downs(f))
		}
		for _, n := range []string{"deadline", "session.json"} {
			if _, err := os.Stat(filepath.Join(f.st, n)); err == nil {
				t.Errorf("%s was left behind", n)
			}
		}
	})
	t.Run("node only found", func(t *testing.T) {
		f := setupFx(t, true, false)
		if err := record(f, false, true); err == nil || f.announced {
			t.Fatalf("err=%v announced=%v", err, f.announced)
		}
		if web(f) != original || pidAlive(f.child.Process.Pid) {
			t.Errorf("settings %q, client alive %v", web(f), pidAlive(f.child.Process.Pid))
		}
		if downs(f) != 0 {
			t.Error("a node this attempt did not confirm making was ended")
		}
		if s := readSession(f.st); s == nil || !s.Keep {
			t.Errorf("the hold is gone: %+v", s)
		}
		if _, err := os.Stat(filepath.Join(f.st, "deadline")); err == nil {
			t.Error("the deadline was left armed")
		}
	})
	t.Run("renewal that changes nothing", func(t *testing.T) {
		f := setupFx(t, false, true)
		if err := record(f, true, false); err != nil || !f.announced || downs(f) != 0 {
			t.Errorf("err=%v announced=%v downs=%d", err, f.announced, downs(f))
		}
		if !routedOn(f) || !pidAlive(f.child.Process.Pid) || deadline(f) != "1\n" {
			t.Errorf("routing %q, client alive %v, deadline %q: nothing should have been undone", web(f), pidAlive(f.child.Process.Pid), deadline(f))
		}
	})
	t.Run("renewal that newly routes", func(t *testing.T) {
		f := setupFx(t, false, true)
		err := record(f, true, true)
		if err == nil || f.announced || downs(f) != 0 || !strings.Contains(err.Error(), "routing was undone") {
			t.Fatalf("err=%v announced=%v downs=%d", err, f.announced, downs(f))
		}
		if web(f) != original {
			t.Errorf("the routing this renewal installed is still on: %q", web(f))
		}
		if deadline(f) != oldDeadline {
			t.Errorf("the earlier deadline is not back: %q", deadline(f))
		}
		if !pidAlive(f.daemon.Process.Pid) || !pidAlive(f.child.Process.Pid) {
			t.Error("the working client was stopped")
		}
	})
	t.Run("renewal whose deadline cannot be put back says so", func(t *testing.T) {
		f := setupFx(t, false, true)
		f.hadDeadline = false // the earlier state was no file, so putting it back means removing it
		os.Remove(filepath.Join(f.st, "deadline"))
		os.MkdirAll(filepath.Join(f.st, "deadline", "inner"), 0o755)
		err := record(f, true, true)
		var be *backend.Error
		if !errors.As(err, &be) || strings.Contains(be.Hint, "saved settings are kept") || !strings.Contains(be.Hint, "were restored") {
			t.Errorf("the hint must say the settings were restored, not that they are kept: %v", err)
		}
		if err == nil || f.announced || strings.Contains(err.Error(), "deadline is back") || !strings.Contains(err.Error(), "could not be put back") {
			t.Fatalf("the error claimed more than happened: %v", err)
		}
		if web(f) != original || !pidAlive(f.child.Process.Pid) {
			t.Errorf("settings %q, client alive %v", web(f), pidAlive(f.child.Process.Pid))
		}
	})
	t.Run("write succeeds", func(t *testing.T) {
		f := setupFx(t, false, false)
		os.RemoveAll(sessionPath(f.st) + ".tmp")
		var got *session
		err := f.app.recordStart(f.cfg, false, true, f.sess, func() { got = readSession(f.st) }, func() error { return nil }, f.undo.rollback)
		if err != nil || got == nil || !got.Routed || got.ID != "flaky-1" || got.Keep {
			t.Errorf("err=%v the record at announcement was %+v", err, got)
		}
		if !routedOn(f) || !pidAlive(f.child.Process.Pid) {
			t.Error("a start that recorded fine was undone")
		}
	})
}

// Intent (review: unreadable deadline and unreadable session): an auto-off deadline that cannot be read stops
// `up` before anything is acquired and is left as it was; and status over a session record that cannot be read
// shows the client and node as unknown, in text and JSON, and addresses no backend.
func TestUpRefusesAnUnreadableDeadlineAndStatusShowsUnknownOwnership(t *testing.T) {
	home := setup(t)
	calls := plugin(t, "flaky", `case "$1" in up) cat >/dev/null; echo "ENDPOINT 127.0.0.1 1 flaky-1 new";; esac`)
	t.Setenv("SATMUX_BACKEND", "flaky")
	st := stateDir(home)
	os.MkdirAll(filepath.Join(st, "deadline", "inner"), 0o755) // exists but cannot be read as a file
	if code, _, errOut := run("up", "--no-route"); code == 0 || !strings.Contains(errOut, "auto-off deadline") {
		t.Errorf("exit %d\n%s", code, errOut)
	}
	if b, _ := os.ReadFile(calls); strings.Contains(string(b), "up") {
		t.Errorf("a node was asked for over an unreadable deadline: %s", b)
	}
	if fi, err := os.Stat(filepath.Join(st, "deadline")); err != nil || !fi.IsDir() {
		t.Errorf("the deadline was removed or replaced: %v", err)
	}
	os.RemoveAll(filepath.Join(st, "deadline"))

	os.WriteFile(sessionPath(st), []byte("{not json"), 0o600)
	os.Remove(calls)
	// Something answers on the configured port, but with no pins it is not known to be ours: it must not even be
	// asked.
	var hits atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		json.NewEncoder(w).Encode(client.Status{Relay: "203.0.113.7:8443", CarriersUp: 2, Carriers: []client.CarrierStatus{{}, {}}})
	}))
	t.Cleanup(srv.Close)
	su, _ := url.Parse(srv.URL)
	port := su.Port()
	if c, _, errOut := run("config", "set", "http_port", port); c != 0 {
		t.Fatalf("config set: %d\n%s", c, errOut)
	}
	code, out, errOut := run("status")
	if code != 0 || !strings.Contains(out, "client:   UNKNOWN") || !strings.Contains(out, "node:     UNKNOWN") || strings.Contains(out, "DOWN") || strings.Contains(out, "UP") || strings.Contains(out, "UNVERIFIED") || strings.Contains(out, "carriers") {
		t.Errorf("text status: exit %d\n%s\n%s", code, out, errOut)
	}
	code, out, _ = run("status", "--json")
	var j map[string]any
	if err := json.Unmarshal([]byte(out), &j); err != nil || j["session_unknown"] == nil || j["backend"] != "unknown" || j["client"] != nil || j["node"] != nil {
		t.Errorf("json status: exit %d %v\n%s", code, err, out)
	}
	if b, _ := os.ReadFile(calls); len(b) != 0 {
		t.Errorf("status addressed a backend without pins: %s", b)
	}
	if hits.Load() != 0 {
		t.Errorf("status asked the listener %d times without pins", hits.Load())
	}
}

// Intent (SAF-19): doctor warns when ~/.config/gh/config.yml is a symbolic link (both for a user-owned
// editable target and for an uneditable target that `up` will skip), redacts user paths under --report,
// stays silent when route.gh is false, and fails on an unusable non-symlink config.
func TestDoctorWarnsAboutSymlinkedGhConfig(t *testing.T) {
	putGh := func(t *testing.T) {
		t.Helper()
		bin, err := filepath.Abs("../route/testdata/bin")
		if err != nil {
			t.Fatal(err)
		}
		ns := t.TempDir()
		os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
		t.Setenv("FAKE_NS", ns)
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}

	t.Run("user-owned writable symlink warns and explains target edit", func(t *testing.T) {
		home := setup(t)
		putGh(t)
		fakeFly(t, "ok")
		ghDir := filepath.Join(home, ".config", "gh")
		dotDir := filepath.Join(home, "dotfiles")
		os.MkdirAll(ghDir, 0o700)
		os.MkdirAll(dotDir, 0o700)
		target := filepath.Join(dotDir, "gh.yml")
		os.WriteFile(target, []byte("editor: vim\n"), 0o600)
		os.Symlink(target, filepath.Join(ghDir, "config.yml"))

		code, out, errOut := run("doctor", "--offline")
		if code != 0 {
			t.Fatalf("doctor exited %d (warnings must exit 0):\n%s\n%s", code, out, errOut)
		}
		if !strings.Contains(out, "warn  gh config:") || !strings.Contains(out, "symbolic link") || !strings.Contains(out, "edit the target") {
			t.Errorf("doctor did not warn about editable symlink:\n%s", out)
		}
		_, rep, _ := run("doctor", "--offline", "--report")
		if strings.Contains(rep, "alice") || !strings.Contains(rep, "[user]") {
			t.Errorf("doctor --report leaked username:\n%s", rep)
		}
		if c, _, e := run("config", "set", "route.gh", "false"); c != 0 {
			t.Fatalf("config set: %d\n%s", c, e)
		}
		_, silenced, _ := run("doctor", "--offline")
		if strings.Contains(silenced, "gh config") {
			t.Errorf("doctor still warned with route.gh = false:\n%s", silenced)
		}
	})

	t.Run("read-only symlink warns that up will skip gh routing", func(t *testing.T) {
		home := setup(t)
		putGh(t)
		fakeFly(t, "ok")
		ghDir := filepath.Join(home, ".config", "gh")
		store := filepath.Join(home, "nix-store")
		os.MkdirAll(ghDir, 0o700)
		os.MkdirAll(store, 0o700)
		target := filepath.Join(store, "config.yml")
		os.WriteFile(target, []byte("editor: vim\n"), 0o444)
		os.Chmod(target, 0o444)
		t.Cleanup(func() { os.Chmod(target, 0o600) })
		os.Symlink(target, filepath.Join(ghDir, "config.yml"))

		code, out, errOut := run("doctor", "--offline")
		if code != 0 {
			t.Fatalf("doctor exited %d:\n%s\n%s", code, out, errOut)
		}
		if !strings.Contains(out, "warn  gh config:") || !strings.Contains(out, "skip gh routing") {
			t.Errorf("doctor did not warn about skipped symlink:\n%s", out)
		}
	})

	t.Run("ambiguous gh config fails doctor", func(t *testing.T) {
		home := setup(t)
		putGh(t)
		fakeFly(t, "ok")
		ghDir := filepath.Join(home, ".config", "gh")
		os.MkdirAll(ghDir, 0o700)
		os.WriteFile(filepath.Join(ghDir, "config.yml"), []byte("http_unix_socket: /a\nhttp_unix_socket: /b\n"), 0o600)

		code, out, _ := run("doctor", "--offline")
		if code != 1 || !strings.Contains(out, "fail  gh config:") {
			t.Errorf("doctor exit %d:\n%s", code, out)
		}
	})
}

// Intent (SAF-19): up checks ~/.config/gh/config.yml before acquiring a node, so an unusable config never
// deploys and tears down a node, an uneditable symlink warns and skips gh routing without failing, and an
// editable symlink notes that its target will be updated and restored; --no-route skips the check.
func TestUpChecksGhConfigBeforeAcquiringNode(t *testing.T) {
	setupUp := func(t *testing.T) (home, calls string) {
		t.Helper()
		home = setup(t)
		macProxySettings = true
		t.Cleanup(func() { macProxySettings = runtime.GOOS == "darwin" })
		bin, err := filepath.Abs("../route/testdata/bin")
		if err != nil {
			t.Fatal(err)
		}
		// Provide stand-in gh and lsof so this runs identically on Linux CI and macOS.
		tools := t.TempDir()
		os.WriteFile(filepath.Join(tools, "lsof"), []byte("#!/bin/sh\nexit 0\n"), 0o755)
		t.Setenv("PATH", tools+string(os.PathListSeparator)+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		calls = plugin(t, "preflight", `case "$1" in up) cat >/dev/null; echo "ENDPOINT 127.0.0.1 1 pf-1 new";; esac`)
		if code, _, e := run("config", "set", "backend", "preflight"); code != 0 {
			t.Fatalf("config set: %d\n%s", code, e)
		}
		return home, calls
	}

	t.Run("unusable gh config fails before creating a node", func(t *testing.T) {
		home, calls := setupUp(t)
		ghDir := filepath.Join(home, ".config", "gh")
		os.MkdirAll(ghDir, 0o700)
		os.WriteFile(filepath.Join(ghDir, "config.yml"), []byte("http_unix_socket: /a\nhttp_unix_socket: /b\n"), 0o600)
		busyHTTPPort(t)

		code, _, errOut := run("up", "1h")
		if code != 5 || !strings.Contains(errOut, "http_unix_socket") {
			t.Fatalf("exit %d\n%s", code, errOut)
		}
		if b, _ := os.ReadFile(calls); strings.Contains(string(b), "up") || strings.Contains(string(b), "down") {
			t.Errorf("backend was called to create/destroy a node despite bad gh config:\n%s", b)
		}
	})

	t.Run("read-only symlink warns and skips gh routing before creating a node", func(t *testing.T) {
		home, calls := setupUp(t)
		ghDir := filepath.Join(home, ".config", "gh")
		store := filepath.Join(home, "nix-store")
		os.MkdirAll(ghDir, 0o700)
		os.MkdirAll(store, 0o700)
		target := filepath.Join(store, "config.yml")
		os.WriteFile(target, []byte("editor: vim\n"), 0o444)
		os.Chmod(target, 0o444)
		t.Cleanup(func() { os.Chmod(target, 0o600) })
		os.Symlink(target, filepath.Join(ghDir, "config.yml"))
		busyHTTPPort(t)

		code, _, errOut := run("up", "1h")
		// Stops at busyHTTPPort (exit 6), proving it passed the gh preflight without failing on the symlink.
		if code != 6 {
			t.Fatalf("exit %d, want 6 (busy port after passing preflight)\n%s", code, errOut)
		}
		warnIdx := strings.Index(errOut, "warning: skipping gh routing")
		nodeIdx := strings.Index(errOut, "getting a relay node")
		if warnIdx < 0 || nodeIdx < 0 || warnIdx > nodeIdx {
			t.Errorf("expected skip warning before acquiring node:\n%s", errOut)
		}
		if b, _ := os.ReadFile(calls); !strings.Contains(string(b), "up") {
			t.Errorf("expected backend up to run after skipping gh routing:\n%s", b)
		}
	})

	t.Run("editable symlink logs target update note before creating a node", func(t *testing.T) {
		home, _ := setupUp(t)
		ghDir := filepath.Join(home, ".config", "gh")
		dot := filepath.Join(home, "dotfiles")
		os.MkdirAll(ghDir, 0o700)
		os.MkdirAll(dot, 0o700)
		target := filepath.Join(dot, "gh.yml")
		os.WriteFile(target, []byte("editor: vim\n"), 0o600)
		os.Symlink(target, filepath.Join(ghDir, "config.yml"))
		busyHTTPPort(t)

		code, _, errOut := run("up", "1h")
		if code != 6 {
			t.Fatalf("exit %d, want 6\n%s", code, errOut)
		}
		noteIdx := strings.Index(errOut, "updating the target and restoring it on off")
		nodeIdx := strings.Index(errOut, "getting a relay node")
		if noteIdx < 0 || nodeIdx < 0 || noteIdx > nodeIdx {
			t.Errorf("expected symlink target note before acquiring node:\n%s", errOut)
		}
	})

	t.Run("no-route skips gh config check completely", func(t *testing.T) {
		home, _ := setupUp(t)
		ghDir := filepath.Join(home, ".config", "gh")
		os.MkdirAll(ghDir, 0o700)
		os.WriteFile(filepath.Join(ghDir, "config.yml"), []byte("http_unix_socket: /a\nhttp_unix_socket: /b\n"), 0o600)
		busyHTTPPort(t)

		code, _, errOut := run("up", "--no-route", "1h")
		if code != 6 || strings.Contains(errOut, "http_unix_socket") {
			t.Fatalf("--no-route should not fail on gh config: exit %d\n%s", code, errOut)
		}
	})
}
