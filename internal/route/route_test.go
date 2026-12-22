package route

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

type env struct {
	t     *testing.T
	ns    string
	saved string
	state string
}

// newEnv puts the stand-in networksetup and launchctl first on PATH. The real ones are never run.
func newEnv(t *testing.T) *env {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("system proxy control (sysproxy) is macOS only")
	}
	bin, _ := filepath.Abs("testdata/bin")
	e := &env{t: t, ns: t.TempDir(), state: filepath.Join(t.TempDir(), "state")}
	e.saved = filepath.Join(e.state, "saved.json")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_NS", e.ns)
	t.Setenv("FAKE_LD", t.TempDir())
	return e
}

func (e *env) router() *Router {
	return &Router{SavedPath: e.saved, ShellPath: filepath.Join(e.state, "shell-proxy"), HookPath: filepath.Join(e.state, "shell-hook.sh")}
}

func (e *env) services(names ...string) {
	os.WriteFile(filepath.Join(e.ns, "services"), []byte(strings.Join(names, "\n")+"\n"), 0o600)
}

func (e *env) ns1(args ...string) string {
	out, err := exec.Command("networksetup", args...).CombinedOutput()
	if err != nil {
		e.t.Fatalf("networksetup %v: %s", args, out)
	}
	return string(out)
}

// snapshot reads every observable setting the router can change.
func (e *env) snapshot() map[string]string {
	m := map[string]string{}
	svcs, _ := Services()
	svcs = append(svcs, "Tailscale")
	for _, s := range svcs {
		for _, k := range []string{"-getwebproxy", "-getsecurewebproxy", "-getsocksfirewallproxy", "-getproxybypassdomains"} {
			m[s+k] = e.ns1(k, s)
		}
	}
	b, _ := os.ReadFile(filepath.Join(e.state, "shell-proxy"))
	m["shell"] = string(b)
	return m
}

var target = Target{HTTPAddr: "127.0.0.1:8118", SOCKSAddr: "127.0.0.1:1080", RelayHost: "203.0.113.9"}
var all = Options{System: true, Shell: true}

// Intent (spec): proxies on every enabled service except Tailscale and the shell file, saved and restored exactly,
// including a service that already had a proxy, a disabled one with a server kept, and bypass domains.
func TestEnableThenRestoreRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi", "USB 10/100/1000 LAN", "*Thunderbolt Bridge", "Tailscale")
	e.ns1("-setwebproxy", "Wi-Fi", "corp-proxy.example", "3128")
	e.ns1("-setwebproxystate", "Wi-Fi", "on")
	e.ns1("-setsocksfirewallproxy", "USB 10/100/1000 LAN", "10.1.1.1", "9050") // server kept, state off
	e.ns1("-setproxybypassdomains", "Wi-Fi", "*.corp.example", "10.9.0.0/16")
	e.ns1("-setwebproxy", "Tailscale", "100.100.100.100", "1") // must never be touched
	before := e.snapshot()
	r := e.router()

	if err := r.Enable(all, target); err != nil {
		t.Fatal(err)
	}
	mid := e.snapshot()
	for _, svc := range []string{"Wi-Fi", "USB 10/100/1000 LAN"} {
		for _, k := range []string{"-getwebproxy", "-getsecurewebproxy"} {
			if !strings.Contains(mid[svc+k], "Enabled: Yes") || !strings.Contains(mid[svc+k], "Server: 127.0.0.1") || !strings.Contains(mid[svc+k], "Port: 8118") {
				t.Errorf("%s %s not pointed at the client: %s", svc, k, mid[svc+k])
			}
		}
		if !strings.Contains(mid[svc+"-getsocksfirewallproxy"], "Port: 1080") {
			t.Errorf("%s socks: %s", svc, mid[svc+"-getsocksfirewallproxy"])
		}
		if !strings.Contains(mid[svc+"-getproxybypassdomains"], "203.0.113.9") {
			t.Errorf("%s bypass lacks the relay IP: %s", svc, mid[svc+"-getproxybypassdomains"])
		}
	}
	if mid["Tailscale-getwebproxy"] != before["Tailscale-getwebproxy"] {
		t.Error("Tailscale's settings were touched")
	}
	if mid["shell"] != "http://127.0.0.1:8118 socks5h://127.0.0.1:1080 203.0.113.9,"+EnvNoProxy+"\n" {
		t.Errorf("shell file: %q", mid["shell"])
	}
	if fi, err := os.Stat(e.saved); err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("saved file: %v %v", fi, err)
	}

	// A second up (the client restarted, or the user ran up again) must keep the true originals.
	if err := r.Enable(all, target); err != nil {
		t.Fatal(err)
	}
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	after := e.snapshot()
	if !reflect.DeepEqual(before, after) {
		for k := range before {
			if before[k] != after[k] {
				t.Errorf("%s changed:\n before %q\n after  %q", k, before[k], after[k])
			}
		}
	}
	if r.Active() {
		t.Error("saved file left behind after a clean restore")
	}
	if err := r.Restore(); err != nil {
		t.Errorf("restore with nothing saved must be a no-op: %v", err)
	}
}

// Intent: routing only what is asked; with route.shell off no shell file is written, and with only shells
// routed no network service is touched.
func TestOptionsAreHonored(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	r := e.router()
	if err := r.Enable(Options{System: true}, target); err != nil {
		t.Fatal(err)
	}
	if r.ShellRouted() {
		t.Error("the shell file was written though route.shell is off")
	}
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if err := r.Enable(Options{Shell: true}, target); err != nil {
		t.Fatal(err)
	}
	if got := e.ns1("-getwebproxy", "Wi-Fi"); !strings.Contains(got, "Enabled: No") {
		t.Errorf("a service was changed though route.system is off: %s", got)
	}
	if !r.ShellRouted() {
		t.Error("the shell file is missing though route.shell is on")
	}
	r.Restore()
}

var ports = []int{8118, 1080}

func TestLocalProxiesFlagsStaleProxy(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi", "Tailscale")
	if l, _ := LocalProxies(ports); len(l) != 0 {
		t.Errorf("clean Mac reported %v", l)
	}
	e.ns1("-setwebproxy", "Wi-Fi", "127.0.0.1", "8118")
	e.ns1("-setwebproxystate", "Wi-Fi", "on")
	l, _ := LocalProxies(ports)
	if len(l) != 1 || !strings.Contains(l[0], "Wi-Fi http 127.0.0.1:8118") {
		t.Errorf("stale proxy not flagged: %v", l)
	}
}

// Intent (SCR-595): a stale proxy pointing at a dead client blocks all traffic; off must clear it even
// when the saved settings are gone, and must not touch a proxy that points elsewhere.
func TestClearStaleOnlyLocalProxies(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi", "Ethernet")
	e.ns1("-setwebproxy", "Wi-Fi", "127.0.0.1", "8118")
	e.ns1("-setsecurewebproxy", "Ethernet", "corp-proxy.example", "3128")
	n, err := ClearStale(ports, nil)
	if err != nil || n != 1 {
		t.Fatalf("cleared %d, %v", n, err)
	}
	if got := e.ns1("-getwebproxy", "Wi-Fi"); !strings.Contains(got, "Enabled: No") {
		t.Errorf("local proxy still on: %s", got)
	}
	if got := e.ns1("-getsecurewebproxy", "Ethernet"); !strings.Contains(got, "Enabled: Yes") {
		t.Errorf("a proxy pointing elsewhere was switched off: %s", got)
	}
}

// Intent: off must restore the originals exactly, so a loopback proxy that belongs to something else
// (here a debugging proxy on 9000) is never switched off.
func TestClearStaleLeavesOtherLoopbackProxies(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.ns1("-setwebproxy", "Wi-Fi", "127.0.0.1", "9000")
	n, err := ClearStale(ports, nil)
	if err != nil || n != 0 {
		t.Fatalf("cleared %d, %v", n, err)
	}
	if got := e.ns1("-getwebproxy", "Wi-Fi"); !strings.Contains(got, "Enabled: Yes") {
		t.Errorf("an unrelated loopback proxy was switched off: %s", got)
	}
	if l, _ := LocalProxies(ports); len(l) != 0 {
		t.Errorf("unrelated proxy reported as ours: %v", l)
	}
}

// Intent: a proxy with a password cannot be restored exactly, so routing refuses before changing anything.
func TestEnableRefusesAuthenticatedProxy(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	if err := os.WriteFile(filepath.Join(e.ns, "Wi_Fi.auth"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r := &Router{SavedPath: e.saved}
	err := r.Enable(Options{System: true}, target)
	if err == nil || !strings.Contains(err.Error(), "password") {
		t.Fatalf("want a refusal naming the password, got %v", err)
	}
	if r.Active() {
		t.Errorf("saved settings were written for a refused change")
	}
	if got := e.ns1("-getwebproxy", "Wi-Fi"); !strings.Contains(got, "Enabled: No") {
		t.Errorf("proxy changed despite refusal: %s", got)
	}
}

// Intent (review: recover only what the session wrote): within a recorded service, only the settings Enable
// installs are switched off: an HTTP proxy moved to the SOCKS port, a SOCKS proxy on the HTTP port and a
// "localhost" proxy on the right port are someone else's and stay on.
func TestClearStaleMatchesEachKindExactly(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.ns1("-setwebproxy", "Wi-Fi", "127.0.0.1", "1080")
	e.ns1("-setsocksfirewallproxy", "Wi-Fi", "127.0.0.1", "8118")
	e.ns1("-setsecurewebproxy", "Wi-Fi", "localhost", "8118")
	n, err := ClearStale(ports, []string{"Wi-Fi"})
	if err != nil || n != 0 {
		t.Fatalf("cleared %d, %v", n, err)
	}
	for _, g := range []string{"-getwebproxy", "-getsocksfirewallproxy", "-getsecurewebproxy"} {
		if got := e.ns1(g, "Wi-Fi"); !strings.Contains(got, "Enabled: Yes") {
			t.Errorf("%s was switched off though this tool never installed it: %s", g, got)
		}
	}
	e.ns1("-setsocksfirewallproxy", "Wi-Fi", "127.0.0.1", "1080")
	if n, err := ClearStale(ports, []string{"Wi-Fi"}); err != nil || n != 1 {
		t.Fatalf("the exact SOCKS setting was not cleared: %d %v", n, err)
	}
}

// Intent (review: recover only what the session wrote): a replacement that added a password at the same host
// and port is not what Enable installed and cannot be restored, so recovery leaves it on and diagnostics do
// not count it as cleanable.
func TestClearStaleLeavesAReplacementWithAPassword(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.ns1("-setwebproxy", "Wi-Fi", "127.0.0.1", "8118")
	if err := os.WriteFile(filepath.Join(e.ns, "Wi_Fi.auth"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := ClearStale(ports, []string{"Wi-Fi"})
	if err != nil || n != 0 {
		t.Fatalf("cleared %d, %v", n, err)
	}
	if got := e.ns1("-getwebproxy", "Wi-Fi"); !strings.Contains(got, "Enabled: Yes") {
		t.Errorf("a proxy with a password was switched off: %s", got)
	}
	if l, _ := LocalProxiesFor(ports, []string{"Wi-Fi"}); len(l) != 0 {
		t.Errorf("diagnostics offered cleanup of a replacement: %v", l)
	}
	if l, _ := LocalProxies(ports); len(l) != 1 {
		t.Errorf("the potential match is no longer reported: %v", l)
	}
}

// Intent (review: retryable recovery): when the password flag of a recorded service cannot be read, recovery
// reports that service as an error and changes nothing, so the caller keeps its record; a retry that can read
// it switches the stale setting off. Diagnostics report the unreadable service instead of "leave it alone".
func TestClearStaleReportsAnUnreadablePasswordFlagAndRetries(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.ns1("-setwebproxy", "Wi-Fi", "127.0.0.1", "8118")
	real, err := exec.LookPath("networksetup")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	flag := filepath.Join(dir, "fail")
	os.WriteFile(flag, nil, 0o600)
	os.WriteFile(filepath.Join(dir, "networksetup"), []byte("#!/bin/sh\ncase \"$1\" in -get*) [ -f '"+flag+"' ] && exit 1;; esac\nexec '"+real+"' \"$@\"\n"), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	n, err := ClearStale(ports, []string{"Wi-Fi"})
	if err == nil || n != 0 {
		t.Fatalf("an unreadable service was reported as done: %d %v", n, err)
	}
	if _, derr := LocalProxiesFor(ports, []string{"Wi-Fi"}); derr == nil {
		t.Error("diagnostics treated an unreadable service as confirmed")
	}
	os.Remove(flag)
	if got := e.ns1("-getwebproxy", "Wi-Fi"); !strings.Contains(got, "Enabled: Yes") {
		t.Fatalf("the failed attempt changed the setting: %s", got)
	}
	if n, err := ClearStale(ports, []string{"Wi-Fi"}); err != nil || n != 1 {
		t.Fatalf("retry: %d %v", n, err)
	}
}

// ldFile is where the launchctl stand-in keeps one variable.
func ldFile(name string) string {
	return filepath.Join(os.Getenv("FAKE_LD"), fmt.Sprintf("%x", name))
}

// Intent (captain's choice: exact restoration): launchd variables that were unset stay unset, ones set to the
// empty string stay empty, and ones with a value get it back.
func TestLaunchdPresenceIsRestored(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	os.WriteFile(ldFile("HTTP_PROXY"), nil, 0o600)
	os.WriteFile(ldFile("https_proxy"), []byte("http://old.example:3128"), 0o600)
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Launchd: true}, target); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(ldFile("ALL_PROXY")); string(b) != "socks5h://127.0.0.1:1080" {
		t.Fatalf("not routed: %q", b)
	}
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(ldFile("HTTP_PROXY")); err != nil || len(b) != 0 {
		t.Errorf("explicitly empty variable: %q %v", b, err)
	}
	if b, _ := os.ReadFile(ldFile("https_proxy")); string(b) != "http://old.example:3128" {
		t.Errorf("valued variable: %q", b)
	}
	for _, k := range []string{"ALL_PROXY", "HTTPS_PROXY", "http_proxy", "all_proxy"} {
		if _, err := os.Stat(ldFile(k)); !os.IsNotExist(err) {
			t.Errorf("%s was unset before and should be unset again: %v", k, err)
		}
	}
}
