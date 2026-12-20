package route

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"time"
)

type env struct {
	t          *testing.T
	ns, gh     string
	gitConf    string
	saved      string
	replacedID string
}

// newEnv puts stand-in networksetup and gh first on PATH, and points git at a scratch global config.
// The real networksetup is never run.
func newEnv(t *testing.T) *env {
	t.Helper()
	if runtime.GOOS != "darwin" {
		t.Skip("system proxy control (sysproxy) is macOS only")
	}
	bin, _ := filepath.Abs("testdata/bin")
	ghDir := t.TempDir()
	e := &env{t: t, ns: t.TempDir(), gh: filepath.Join(ghDir, "config.yml"), gitConf: filepath.Join(t.TempDir(), "gitconfig")}
	e.saved = filepath.Join(t.TempDir(), "state", "saved.json")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_NS", e.ns)
	t.Setenv("GH_CONFIG_DIR", ghDir)
	t.Setenv("FAKE_LD", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", e.gitConf)
	return e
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
	b, _ := os.ReadFile(e.gh)
	m["gh"] = string(b)
	out, _ := exec.Command("git", "config", "--global", "--get", "http.proxy").Output()
	m["git"] = string(out)
	return m
}

var target = Target{HTTPAddr: "127.0.0.1:8118", SOCKSAddr: "127.0.0.1:1080", GhSocket: "/tmp/gh.sock", RelayHost: "203.0.113.9"}
var all = Options{System: true, Git: true, Gh: true}

// Intent (spec): proxies on every enabled service except Tailscale, git and gh, saved and restored exactly,
// including a service that already had a proxy, a disabled one with a server kept, and bypass domains.
func TestEnableThenRestoreRoundTrip(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi", "USB 10/100/1000 LAN", "*Thunderbolt Bridge", "Tailscale")
	e.ns1("-setwebproxy", "Wi-Fi", "corp-proxy.example", "3128")
	e.ns1("-setwebproxystate", "Wi-Fi", "on")
	e.ns1("-setsocksfirewallproxy", "USB 10/100/1000 LAN", "10.1.1.1", "9050") // server kept, state off
	e.ns1("-setproxybypassdomains", "Wi-Fi", "*.corp.example", "10.9.0.0/16")
	e.ns1("-setwebproxy", "Tailscale", "100.100.100.100", "1") // must never be touched
	os.WriteFile(e.gh, []byte("version: 1\nhttp_unix_socket: /old/gh.sock\neditor: vim\n"), 0o600)
	exec.Command("git", "config", "--global", "http.proxy", "http://old.example:8080").Run()
	before := e.snapshot()
	r := &Router{SavedPath: e.saved}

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
	if !strings.Contains(mid["gh"], "http_unix_socket: /tmp/gh.sock\n") || mid["git"] != "http://127.0.0.1:8118\n" {
		t.Errorf("gh=%q git=%q", mid["gh"], mid["git"])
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

// Intent: git and gh that had no prior value go back to unset/empty, not to a leftover satmux value.
func TestRestoreUnsetValues(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(all, target); err != nil {
		t.Fatal(err)
	}
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if out, _ := exec.Command("git", "config", "--global", "--get", "http.proxy").Output(); len(out) != 0 {
		t.Errorf("git http.proxy still set: %q", out)
	}
	if _, err := os.Stat(e.gh); !os.IsNotExist(err) {
		t.Errorf("the config file gh created was left behind: %v", err)
	}
}

// Intent: routing the Mac only when asked; route.git=false must leave git alone.
func TestOptionsAreHonored(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{System: true}, target); err != nil {
		t.Fatal(err)
	}
	if out, _ := exec.Command("git", "config", "--global", "--get", "http.proxy").Output(); len(out) != 0 {
		t.Errorf("git changed though route.git is off: %q", out)
	}
	if b, _ := os.ReadFile(e.gh); len(b) != 0 {
		t.Errorf("gh changed though route.gh is off")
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

// Intent: when git's current proxy cannot be read, routing must not assume "unset" (restore would then
// delete the user's value); it refuses and saves nothing.
func TestEnableRefusesWhenGitSettingUnreadable(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	bad := filepath.Join(t.TempDir(), "gitconfig")
	os.WriteFile(bad, []byte("[http\n"), 0o600) // malformed: git exits 128, not 1
	t.Setenv("GIT_CONFIG_GLOBAL", bad)
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{System: true, Git: true}, target); err == nil || !strings.Contains(err.Error(), "http.proxy") {
		t.Fatalf("want a refusal about http.proxy, got %v", err)
	}
	if r.Active() {
		t.Errorf("saved settings written for a refused change")
	}
}

// Intent (exact restore): a git http.proxy with surrounding spaces comes back byte for byte, and one that is
// set twice (which a single write could not put back) refuses the change before anything is saved.
func TestGitProxyRestoredByteForByteAndDuplicatesRefused(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	os.WriteFile(e.gitConf, []byte("[http]\n\tproxy = \"  http://corp:3128  \"\n"), 0o600)
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Git: true}, target); err != nil {
		t.Fatal(err)
	}
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	out, _ := exec.Command("git", "config", "--global", "--get", "--null", "http.proxy").Output()
	if string(out) != "  http://corp:3128  \x00" {
		t.Errorf("restored %q", out)
	}
	os.WriteFile(e.gitConf, []byte("[http]\n\tproxy = http://a:1\n\tproxy = http://b:2\n"), 0o600)
	if err := r.Enable(Options{Git: true}, target); err == nil || r.Active() {
		t.Errorf("a doubly set http.proxy was accepted: %v", err)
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

func (e *env) gh1(content string) {
	e.t.Helper()
	if err := os.WriteFile(e.gh, []byte(content), 0o640); err != nil {
		e.t.Fatal(err)
	}
}

// ldFile is where the launchctl stand-in keeps one variable.
func ldFile(name string) string {
	return filepath.Join(os.Getenv("FAKE_LD"), fmt.Sprintf("%x", name))
}

func (e *env) ghBytes() string { b, _ := os.ReadFile(e.gh); return string(b) }

// Intent (captain's choice: exact restoration): a gh config file that had no http_unix_socket key goes back
// byte for byte, so the key is absent again rather than empty; one that had the key empty keeps it empty; a
// real value comes back unchanged. The stand-in writes a bare key for an empty value, as gh does.
func TestGhConfigRestoredExactlyWhetherKeyAbsentEmptyOrSet(t *testing.T) {
	for name, orig := range map[string]string{
		"key absent":         "version: 1\neditor: vim\n",
		"key present, empty": "version: 1\nhttp_unix_socket:\neditor: vim\n",
		"key set":            "version: 1\nhttp_unix_socket: /old/gh.sock\neditor: vim\n",
	} {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			e.services("Wi-Fi")
			e.gh1(orig)
			r := &Router{SavedPath: e.saved}
			if err := r.Enable(Options{Gh: true}, target); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(e.ghBytes(), "http_unix_socket: /tmp/gh.sock") {
				t.Fatalf("not routed: %q", e.ghBytes())
			}
			if err := r.Restore(); err != nil {
				t.Fatal(err)
			}
			if got := e.ghBytes(); got != orig {
				t.Errorf("gh config differs after restore:\n before %q\n after  %q", orig, got)
			}
			if fi, _ := os.Stat(e.gh); fi == nil || fi.Mode().Perm() != 0o640 {
				t.Errorf("mode not kept: %v", fi)
			}
		})
	}
}

// Intent (captain's choice: refuse what cannot be undone): a gh config whose key is written twice cannot be
// restored with one write, so up refuses before changing anything.
func TestEnableRefusesAnAmbiguousGhConfig(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	orig := "http_unix_socket: /a.sock\nhttp_unix_socket: /a.sock\n"
	e.gh1(orig)
	r := &Router{SavedPath: e.saved}
	err := r.Enable(all, target)
	if err == nil || !strings.Contains(err.Error(), "nothing was changed") {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if e.ghBytes() != orig || r.Active() {
		t.Errorf("a refused enable changed something: %q active=%v", e.ghBytes(), r.Active())
	}
	if got := e.ns1("-getwebproxy", "Wi-Fi"); strings.Contains(got, "127.0.0.1") {
		t.Errorf("system proxy changed: %s", got)
	}
}

// Intent (captain's choice: exact restoration, and never discard someone's edit): when the user edits gh's
// config during the session, restore puts back only the one key and keeps the edit.
func TestGhRestoreKeepsAnEditMadeDuringTheSession(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.gh1("editor: vim\nhttp_unix_socket: /old/gh.sock\n")
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(e.gh, append([]byte(e.ghBytes()), []byte("pager: less\n")...), 0o640)
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if got, want := e.ghBytes(), "editor: vim\nhttp_unix_socket: /old/gh.sock\npager: less\n"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
}

// Intent (captain's choice: exact restoration): a restore that fails on another setting and is retried does
// not write the gh key a second time, so a config file gh created stays removed.
func TestGhRestoreRetryDoesNotRecreateTheKey(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{System: true, Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	real, err := exec.LookPath("networksetup")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	flag := filepath.Join(dir, "fail")
	os.WriteFile(flag, nil, 0o600)
	os.WriteFile(filepath.Join(dir, "networksetup"), []byte("#!/bin/sh\ncase \"$1\" in -set*) [ -f '"+flag+"' ] && exit 1;; esac\nexec '"+real+"' \"$@\"\n"), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	if err := r.Restore(); err == nil {
		t.Fatal("restore should fail while networksetup writes fail")
	}
	if _, err := os.Stat(e.gh); !os.IsNotExist(err) {
		t.Fatalf("gh's file should be gone after the first pass: %v", err)
	}
	os.Remove(flag)
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.gh); !os.IsNotExist(err) {
		t.Errorf("the retry recreated gh's config file: %v", err)
	}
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

// Intent (captain's choice: refuse what cannot be undone): when gh reports a value its config file does not
// hold (so the file is not the source of the setting), up refuses before changing anything.
func TestEnableRefusesWhenGhAndItsFileDisagree(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.gh1("editor: vim\n")
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\necho /from-elsewhere.sock\n"), 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	r := &Router{SavedPath: e.saved}
	err := r.Enable(all, target)
	if err == nil || !strings.Contains(err.Error(), "disagree") {
		t.Fatalf("expected a refusal, got %v", err)
	}
	if e.ghBytes() != "editor: vim\n" || r.Active() {
		t.Errorf("a refused enable changed something: %q active=%v", e.ghBytes(), r.Active())
	}
}

// Intent (review: exact restoration after edits): an originally absent key is absent again after the user
// edits gh's config during the session and even after GH_CONFIG_DIR points elsewhere; the saved file is the one
// restored, the other directory is untouched, and the edit stays.
func TestGhAbsentKeyStaysAbsentAfterAnEditAndAChangedConfigDir(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.gh1("editor: vim\n")
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(e.gh, append([]byte(e.ghBytes()), []byte("pager: less\n")...), 0o640)
	other := t.TempDir()
	t.Setenv("GH_CONFIG_DIR", other)
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if got, want := e.ghBytes(), "editor: vim\npager: less\n"; got != want {
		t.Errorf("got %q want %q", got, want)
	}
	if fi, _ := os.Stat(e.gh); fi == nil || fi.Mode().Perm() != 0o640 {
		t.Errorf("mode not kept: %v", fi)
	}
	if ents, _ := os.ReadDir(other); len(ents) != 0 {
		t.Errorf("restore wrote into the environment's config directory: %v", ents)
	}
}

// Intent (review: interrupted write): if the saved checksum of the written file is lost, restore still removes just
// that key from the saved file; and a stop before the write itself leaves nothing to create.
func TestGhRestoreAfterAnInterruptedOrFailedWrite(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.gh1("editor: vim\n")
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	saved, err := r.load()
	if err != nil {
		t.Fatal(err)
	}
	saved.GhFile.PostSum = "" // the record of the written file was never made
	if err := r.store(saved); err != nil {
		t.Fatal(err)
	}
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if got := e.ghBytes(); got != "editor: vim\n" {
		t.Errorf("interrupted write not undone: %q", got)
	}

	// No config file at all, and the process stopped after the record was made but before the write.
	os.Remove(e.gh)
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	os.Remove(e.gh)
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.gh); !os.IsNotExist(err) {
		t.Errorf("restore created a config file after a write that never happened: %v", err)
	}
}

// Intent (review: first use creates the file): with no gh config at all, routing makes the file and its
// directory, records the checksum of what it wrote before writing, and restore removes both again, so nothing
// of the first write is left behind.
func TestGhFirstWriteCreatingTheFileAndDirectoryIsUndone(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	root := t.TempDir()
	t.Setenv("GH_CONFIG_DIR", filepath.Join(root, "new", "gh"))
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	saved, err := r.load()
	if err != nil || saved.GhFile.PostSum == "" || len(saved.GhFile.MadeDirs) != 2 || saved.GhFile.MadeDirs[0].Path != filepath.Join(root, "new") {
		t.Fatalf("record %+v %v", saved.GhFile, err)
	}
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(root); len(ents) != 0 {
		t.Errorf("the first write left %v behind", ents)
	}
}

// Intent (review: stable file): a relative GH_CONFIG_DIR is bound to the absolute file when routing starts, so
// an off run from another directory restores that file and writes nothing in its own directory.
func TestGhRestoreFromAnotherWorkingDirectory(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	a, b := t.TempDir(), t.TempDir()
	t.Chdir(a)
	os.Mkdir("cfg", 0o700)
	os.WriteFile("cfg/config.yml", []byte("editor: vim\n"), 0o600)
	t.Setenv("GH_CONFIG_DIR", "cfg")
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	t.Chdir(b)
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(filepath.Join(a, "cfg", "config.yml")); string(got) != "editor: vim\n" {
		t.Errorf("original file not restored: %q", got)
	}
	if ents, _ := os.ReadDir(b); len(ents) != 0 {
		t.Errorf("restore wrote into the other directory: %v", ents)
	}
}

// realGh makes the real gh the one the code runs, for checks that depend on how gh itself reads YAML; the
// stand-in reads only a plain key line. The test is skipped where gh is not installed.
func realGh(t *testing.T) {
	t.Helper()
	var real string
	for _, d := range filepath.SplitList(os.Getenv("PATH")) {
		if strings.HasSuffix(d, filepath.Join("testdata", "bin")) {
			continue
		}
		if p := filepath.Join(d, "gh"); d != "" {
			if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
				real = p
				break
			}
		}
	}
	if real == "" {
		t.Skip("gh is not installed")
	}
	dir := t.TempDir()
	if err := os.Symlink(real, filepath.Join(dir, "gh")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

type stopped struct{}

// stopAt makes the first gh write stop, as a crash would, at the named point.
func stopAt(t *testing.T, stage string) {
	t.Helper()
	ghInterrupt = func(s string) {
		if s == stage {
			panic(stopped{})
		}
	}
	t.Cleanup(func() { ghInterrupt = func(string) {} })
}

func enableUntilStopped(r *Router) (crashed bool) {
	defer func() {
		if v := recover(); v != nil {
			if _, ok := v.(stopped); !ok {
				panic(v)
			}
			crashed = true
		}
	}()
	_ = r.Enable(Options{Gh: true}, target)
	return false
}

// Intent (review: first write interrupted): with no gh config and no directory, a process that stops after the
// directory is made but before the rename, or after the rename, leaves nothing behind once restore runs: no
// file, no directory and no temporary copy.
func TestGhFirstWriteStoppedAtEachPointLeavesNothingAfterRestore(t *testing.T) {
	for _, stage := range []string{"before-rename", "after-rename"} {
		t.Run(stage, func(t *testing.T) {
			e := newEnv(t)
			e.services("Wi-Fi")
			root := t.TempDir()
			t.Setenv("GH_CONFIG_DIR", filepath.Join(root, "new", "gh"))
			stopAt(t, stage)
			r := &Router{SavedPath: e.saved}
			if !enableUntilStopped(r) {
				t.Fatal("the write did not reach the stopping point")
			}
			if err := r.Restore(); err != nil {
				t.Fatal(err)
			}
			if ents, _ := os.ReadDir(root); len(ents) != 0 {
				t.Errorf("stopped %s: left %v behind", stage, ents)
			}
		})
	}
}

// Intent (review: verified target): a config path replaced by a symbolic link after routing started, or a
// directory that now resolves elsewhere, is neither written through nor removed; restore refuses and keeps its
// record, and an ordinary unrelated edit to the saved file is still restored.
func TestGhRestoreRefusesAReplacedTargetAndKeepsItsRecord(t *testing.T) {
	setup := func(t *testing.T) (*env, *Router, string) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		return e, r, filepath.Dir(e.gh)
	}
	t.Run("leaf becomes a symlink", func(t *testing.T) {
		e, r, _ := setup(t)
		other := filepath.Join(t.TempDir(), "other.yml")
		os.WriteFile(other, []byte("precious: yes\n"), 0o600)
		os.Remove(e.gh)
		os.Symlink(other, e.gh)
		if err := r.Restore(); err == nil {
			t.Fatal("restore went through a symlink")
		}
		if b, _ := os.ReadFile(other); string(b) != "precious: yes\n" {
			t.Errorf("the link target was written: %q", b)
		}
		if !r.Active() {
			t.Error("the saved record was dropped")
		}
	})
	t.Run("directory retargeted", func(t *testing.T) {
		e, r, dir := setup(t)
		elsewhere := t.TempDir()
		os.WriteFile(filepath.Join(elsewhere, "config.yml"), []byte("other: config\n"), 0o600)
		moved := dir + ".moved"
		os.Rename(dir, moved)
		os.Symlink(elsewhere, dir)
		if err := r.Restore(); err == nil {
			t.Fatal("restore went through a retargeted directory")
		}
		if b, _ := os.ReadFile(filepath.Join(elsewhere, "config.yml")); string(b) != "other: config\n" {
			t.Errorf("the retargeted directory was written: %q", b)
		}
		os.Remove(dir)
		os.Rename(moved, dir)
		if err := r.Restore(); err != nil {
			t.Fatalf("once the path is the saved one again, restore works: %v", err)
		}
		if e.ghBytes() != "editor: vim\n" {
			t.Errorf("got %q", e.ghBytes())
		}
	})
	t.Run("directory replaced by another ordinary directory", func(t *testing.T) {
		e, r, dir := setup(t)
		moved := dir + ".moved"
		if err := os.Rename(dir, moved); err != nil {
			t.Fatal(err)
		}
		os.Mkdir(dir, 0o755)
		os.WriteFile(filepath.Join(dir, "config.yml"), []byte("other: config\n"), 0o600)
		if err := r.Restore(); err == nil {
			t.Fatal("restore went into a different directory at the same name")
		}
		if b, _ := os.ReadFile(filepath.Join(dir, "config.yml")); string(b) != "other: config\n" {
			t.Errorf("the replacement directory's config was changed: %q", b)
		}
		if ents, _ := os.ReadDir(dir); len(ents) != 1 {
			t.Errorf("something was left in the replacement directory: %v", ents)
		}
		os.RemoveAll(dir)
		os.Rename(moved, dir)
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\n" {
			t.Fatalf("with the saved directory back restore works: %v %q", err, e.ghBytes())
		}
	})
	t.Run("unrelated edit is still fine", func(t *testing.T) {
		e, r, _ := setup(t)
		os.WriteFile(e.gh, append([]byte(e.ghBytes()), []byte("pager: less\n")...), 0o640)
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\npager: less\n" {
			t.Errorf("%v %q", err, e.ghBytes())
		}
	})
}

// Intent (review: scratch ownership): a file that happens to sit beside the config under the name an earlier
// version used is never written over or removed, and a scratch file that cannot be removed fails the restore and
// keeps its record instead of reporting an exact restore.
func TestGhScratchFileIsOnlyTheSessionsOwn(t *testing.T) {
	t.Run("unrelated sibling survives enable and restore", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		sibling := e.gh + ".satmux-flight-new"
		os.WriteFile(sibling, []byte("mine\n"), 0o600)
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		if err := r.Restore(); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(sibling); string(b) != "mine\n" {
			t.Errorf("the unrelated file changed: %q", b)
		}
	})
	t.Run("a stopped first write with an unrelated sibling leaves the sibling", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		root := t.TempDir()
		dir := filepath.Join(root, "gh")
		t.Setenv("GH_CONFIG_DIR", dir)
		os.MkdirAll(dir, 0o755)
		sibling := filepath.Join(dir, "config.yml.satmux-flight-new")
		os.WriteFile(sibling, []byte("mine\n"), 0o600)
		stopAt(t, "before-rename")
		r := &Router{SavedPath: e.saved}
		if !enableUntilStopped(r) {
			t.Fatal("the write did not reach the stopping point")
		}
		if err := r.Restore(); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(sibling); string(b) != "mine\n" {
			t.Errorf("the unrelated file changed: %q", b)
		}
		if _, err := os.Stat(filepath.Join(dir, "config.yml")); err == nil {
			t.Error("a config file was left behind")
		}
	})
	t.Run("a scratch file that cannot be removed keeps the record", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		stopAt(t, "before-rename")
		r := &Router{SavedPath: e.saved}
		if !enableUntilStopped(r) {
			t.Fatal("the write did not reach the stopping point")
		}
		saved, err := r.load()
		if err != nil {
			t.Fatal(err)
		}
		scratch := saved.GhFile.Scratch
		os.Remove(scratch)
		os.MkdirAll(filepath.Join(scratch, "inner"), 0o755) // os.Remove cannot remove a non-empty directory
		if err := r.Restore(); err == nil {
			t.Fatal("restore reported success with the scratch file still there")
		}
		if !r.Active() {
			t.Error("the record was dropped")
		}
		os.RemoveAll(scratch)
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\n" {
			t.Errorf("after the obstacle is gone: %v %q", err, e.ghBytes())
		}
	})
}

// Intent (review: directory identity): a directory routing made for a first-use config, replaced afterwards by
// another ordinary directory at the same name, is not written into or removed; restore refuses and keeps its
// record, and removes what routing made once the original is back.
func TestGhRestoreRefusesAReplacementOfTheDirectoryRoutingMade(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	root := t.TempDir()
	dir := filepath.Join(root, "new", "gh")
	t.Setenv("GH_CONFIG_DIR", dir)
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	moved := filepath.Join(root, "moved")
	if err := os.Rename(dir, moved); err != nil {
		t.Fatal(err)
	}
	os.Mkdir(dir, 0o755)
	os.WriteFile(filepath.Join(dir, "config.yml"), []byte("other: config\n"), 0o600)
	if err := r.Restore(); err == nil {
		t.Fatal("restore went into a different directory at the same name")
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "config.yml")); string(b) != "other: config\n" {
		t.Errorf("the replacement directory's config was changed: %q", b)
	}
	os.RemoveAll(dir)
	os.Rename(moved, dir)
	if err := r.Restore(); err != nil {
		t.Fatal(err)
	}
	if ents, _ := os.ReadDir(root); len(ents) != 0 {
		t.Errorf("restore left %v behind", ents)
	}
}

// Intent (review: retry after a partly failed restore): a first-use config directory that an earlier restore
// already took away does not make the retry fail its identity check, so a failure of another setting can be
// retried to completion; a different directory put there instead is still refused.
func TestGhRestoreRetryAfterTheDirectoryWasAlreadyRemoved(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	root := t.TempDir()
	dir := filepath.Join(root, "new", "gh")
	t.Setenv("GH_CONFIG_DIR", dir)
	os.WriteFile(e.gitConf, []byte("[http]\n\tproxy = http://original.example:3128\n"), 0o600)
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Git: true, Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	os.Remove(e.gitConf)
	os.Mkdir(e.gitConf, 0o700) // git can no longer write its config, so the git step of the restore fails
	if err := r.Restore(); err == nil {
		t.Fatal("the failing git step was not reported")
	}
	if _, err := os.Stat(dir); err == nil {
		t.Fatal("test setup: the gh step should already have taken the directory away")
	}
	if !r.Active() {
		t.Fatal("the record was dropped although a step failed")
	}
	os.Remove(e.gitConf)
	if err := r.Restore(); err != nil {
		t.Fatalf("the retry could not finish: %v", err)
	}
	if ents, _ := os.ReadDir(root); len(ents) != 0 {
		t.Errorf("left behind: %v", ents)
	}
}

// Intent (review: scratch ownership): a name that is already taken when a write reserves its temporary file is
// left alone and replaced in the record before anything is written, so recovery never removes it; and a file
// at the recorded name whose contents are not the write's own is neither removed nor taken for ours.
func TestGhScratchNameTakenOrReplacedIsNeverRemoved(t *testing.T) {
	t.Run("occupied reservation", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		taken := e.gh + ".taken"
		os.WriteFile(taken, []byte("not ours\n"), 0o600)
		names := []string{taken, e.gh + ".fresh"}
		scratchName = func(string) string { n := names[0]; names = append(names[1:], e.gh+".more"); return n }
		t.Cleanup(func() { scratchName = defaultScratchName })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\n" {
			t.Fatalf("%v %q", err, e.ghBytes())
		}
		if b, _ := os.ReadFile(taken); string(b) != "not ours\n" {
			t.Errorf("the occupied file changed or was removed: %q", b)
		}
	})
	t.Run("occupied reservation after a stop", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		taken := e.gh + ".taken"
		os.WriteFile(taken, []byte("not ours\n"), 0o600)
		n := 0
		scratchName = func(string) string {
			n++
			if n == 1 {
				return taken
			}
			return e.gh + ".fresh"
		}
		t.Cleanup(func() { scratchName = defaultScratchName })
		stopAt(t, "before-rename")
		r := &Router{SavedPath: e.saved}
		if !enableUntilStopped(r) {
			t.Fatal("the write did not reach the stopping point")
		}
		if err := r.Restore(); err != nil {
			t.Fatal(err)
		}
		if b, _ := os.ReadFile(taken); string(b) != "not ours\n" {
			t.Errorf("the occupied file changed or was removed: %q", b)
		}
		if _, err := os.Stat(e.gh + ".fresh"); err == nil {
			t.Error("the session's own temporary file was left behind")
		}
	})
	t.Run("recorded name now holds something else", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		stopAt(t, "before-rename")
		r := &Router{SavedPath: e.saved}
		if !enableUntilStopped(r) {
			t.Fatal("the write did not reach the stopping point")
		}
		saved, _ := r.load()
		os.Remove(saved.GhFile.Scratch) // another file, not the one the write created
		os.WriteFile(saved.GhFile.Scratch, []byte("someone else's, and longer than the write's own contents so that it is no partial write of ours\n"+strings.Repeat("x", 200)), 0o600)
		if err := r.Restore(); err == nil {
			t.Fatal("restore removed or accepted a file that is not the write's own")
		}
		if b, _ := os.ReadFile(saved.GhFile.Scratch); !strings.HasPrefix(string(b), "someone else's") {
			t.Errorf("the file changed: %q", b)
		}
		if !r.Active() {
			t.Error("the record was dropped")
		}
	})
}

// Intent (review: scratch identity): recovery removes only the file the write created. A replacement with
// byte-identical contents, a symbolic link at the name, and a write that fails while someone has put another
// file at its name are all left alone; a write that fails with its own file in place removes that file.
func TestGhScratchIdentityIsCheckedByInodeNotContents(t *testing.T) {
	recorded := func(t *testing.T) (*env, *Router, *ghFile) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		stopAt(t, "before-rename")
		r := &Router{SavedPath: e.saved}
		if !enableUntilStopped(r) {
			t.Fatal("the write did not reach the stopping point")
		}
		saved, err := r.load()
		if err != nil {
			t.Fatal(err)
		}
		if saved.GhFile.ScratchID == "" {
			t.Fatal("the created file's identity was not recorded")
		}
		return e, r, saved.GhFile
	}
	t.Run("identical replacement", func(t *testing.T) {
		_, r, f := recorded(t)
		same, _ := os.ReadFile(f.Scratch)
		os.Remove(f.Scratch)
		os.WriteFile(f.Scratch, same, 0o600) // same bytes, new inode
		if err := r.Restore(); err == nil {
			t.Fatal("restore removed a replacement that only looks like the session's file")
		}
		if b, err := os.ReadFile(f.Scratch); err != nil || string(b) != string(same) {
			t.Errorf("the replacement changed or went missing: %v", err)
		}
		if !r.Active() {
			t.Error("the record was dropped")
		}
	})
	t.Run("symbolic link at the name", func(t *testing.T) {
		e, r, f := recorded(t)
		same, _ := os.ReadFile(f.Scratch)
		os.Remove(f.Scratch)
		target := filepath.Join(t.TempDir(), "elsewhere")
		os.WriteFile(target, same, 0o600)
		if err := os.Symlink(target, f.Scratch); err != nil {
			t.Fatal(err)
		}
		if err := r.Restore(); err == nil {
			t.Fatal("restore followed or removed a link")
		}
		if fi, err := os.Lstat(f.Scratch); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the link was changed: %v", err)
		}
		if b, _ := os.ReadFile(target); string(b) != string(same) {
			t.Error("the link's target changed")
		}
		_ = e
	})
	t.Run("failed write removes its own file", func(t *testing.T) {
		dir := t.TempDir()
		f := &ghFile{Path: filepath.Join(dir, "config.yml")}
		os.MkdirAll(filepath.Join(f.Path, "inner"), 0o755) // a rename over a non-empty directory fails
		err := replaceFile(f, []byte("a: b\n"), 0o600, func() error { return nil }, destState{missing: true})
		if err == nil {
			t.Fatal("the rename should have failed")
		}
		if _, serr := os.Lstat(f.Scratch); serr == nil {
			t.Error("the write's own temporary file was left behind")
		}
	})
	t.Run("failed write leaves a replacement alone", func(t *testing.T) {
		dir := t.TempDir()
		f := &ghFile{Path: filepath.Join(dir, "config.yml")}
		os.MkdirAll(filepath.Join(f.Path, "inner"), 0o755)
		ghInterrupt = func(stage string) {
			if stage == "before-rename" {
				// Made while the original still exists: after os.Remove, Linux filesystems hand the freed inode number
				// to the next new file, which would make "another file" indistinguishable by identity.
				other := f.Scratch + ".other"
				os.WriteFile(other, []byte("a: b\n"), 0o600) // identical bytes, another file
				os.Rename(other, f.Scratch)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		err := replaceFile(f, []byte("a: b\n"), 0o600, func() error { return nil }, destState{missing: true})
		if err == nil {
			t.Fatal("the rename should have failed")
		}
		if b, serr := os.ReadFile(f.Scratch); serr != nil || string(b) != "a: b\n" {
			t.Errorf("the replacement was removed or changed: %v", serr)
		}
	})
}

// Intent (review: publication and partial staging): a stop before the staging file is complete leaves the
// session's own empty or half-written file, which restore removes while the config is exactly as before; and a
// staging name replaced by another file with identical contents is never published as the config.
func TestGhStagingStoppedEarlyIsRecoverableAndReplacementIsNeverPublished(t *testing.T) {
	for _, stage := range []string{"before-write", "mid-write"} {
		t.Run("stop at "+stage, func(t *testing.T) {
			e := newEnv(t)
			e.services("Wi-Fi")
			e.gh1("editor: vim\n")
			stopAt(t, stage)
			r := &Router{SavedPath: e.saved}
			if !enableUntilStopped(r) {
				t.Fatal("the write did not reach the stopping point")
			}
			saved, _ := r.load()
			if fi, err := os.Stat(saved.GhFile.Scratch); err != nil || int(fi.Size()) >= saved.GhFile.ScratchLen {
				t.Fatalf("the fixture left no incomplete staging file: %v", err)
			}
			if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\n" {
				t.Fatalf("restore: %v, config %q", err, e.ghBytes())
			}
			if _, err := os.Lstat(saved.GhFile.Scratch); err == nil {
				t.Error("the incomplete staging file was left behind")
			}
		})
	}
	t.Run("replacement at the staging name", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		var staged string
		ghInterrupt = func(stage string) {
			if stage != "before-rename" {
				return
			}
			saved, _ := (&Router{SavedPath: e.saved}).load()
			staged = saved.GhFile.Scratch
			same, _ := os.ReadFile(staged)
			os.Remove(staged)
			os.WriteFile(staged, same, 0o600) // identical bytes, another file
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("a replaced staging file was published")
		}
		if e.ghBytes() != "editor: vim\n" {
			t.Errorf("the config changed: %q", e.ghBytes())
		}
		if b, err := os.ReadFile(staged); err != nil || !strings.Contains(string(b), "http_unix_socket") {
			t.Errorf("the replacement was removed or changed: %v", err)
		}
	})
}

// Intent (review: concurrent config edit, creation-to-record window): a config edited by another program
// between the read and the replacement is never overwritten, on enable or on restore, and a retry then keeps
// that edit; a stop between creating the staging file and recording its identity is refused with a message that
// says so, never guessed at, and restore finishes once the file is removed by hand.
func TestGhConcurrentEditIsKeptAndTheUnrecordedWindowIsRefusedPlainly(t *testing.T) {
	edit := func(path string) {
		b, _ := os.ReadFile(path)
		os.WriteFile(path, append(b, []byte("pager: less\n")...), 0o600)
	}
	t.Run("edit during enable", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		ghInterrupt = func(stage string) {
			if stage == "before-rename" {
				edit(e.gh)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable replaced a config that was edited meanwhile")
		}
		if got := e.ghBytes(); got != "editor: vim\npager: less\n" {
			t.Errorf("the concurrent edit was lost or the config was changed: %q", got)
		}
	})
	t.Run("a refused enable is followed by a rollback that leaves the other program's socket setting alone", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		ghInterrupt = func(stage string) {
			if stage == "before-rename" {
				b, _ := os.ReadFile(e.gh)
				os.WriteFile(e.gh, append(b, []byte("http_unix_socket: /elsewhere.sock\n")...), 0o600)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable replaced a config that was edited meanwhile")
		}
		ghInterrupt = func(string) {}
		if err := r.Restore(); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if got := e.ghBytes(); got != "editor: vim\nhttp_unix_socket: /elsewhere.sock\n" {
			t.Errorf("the rollback rewrote the setting the refused enable never changed: %q", got)
		}
	})
	t.Run("a refused enable whose record cannot be updated is still rolled back without touching the setting", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		dir := filepath.Dir(e.saved)
		ghInterrupt = func(stage string) {
			if stage == "before-rename" {
				b, _ := os.ReadFile(e.gh)
				os.WriteFile(e.gh, append(b, []byte("http_unix_socket: /elsewhere.sock\n")...), 0o600)
				os.Chmod(dir, 0o500) // the record can be read but not rewritten
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {}; os.Chmod(dir, 0o700) })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable replaced a config that was edited meanwhile")
		}
		ghInterrupt = func(string) {}
		os.Chmod(dir, 0o700)
		if err := r.Restore(); err != nil {
			t.Fatalf("rollback: %v", err)
		}
		if got := e.ghBytes(); got != "editor: vim\nhttp_unix_socket: /elsewhere.sock\n" {
			t.Errorf("the rollback rewrote a setting routing never wrote: %q", got)
		}
	})
	t.Run("an edit between saving the original and the first write is refused, not lost on undo", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		ghInterrupt = func(stage string) {
			if stage == "before-read" {
				edit(e.gh)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable wrote over a file that no longer matched the saved original")
		}
		ghInterrupt = func(string) {}
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\npager: less\n" {
			t.Errorf("restore: %v %q", err, e.ghBytes())
		}
	})
	t.Run("a file swapped for another with the same bytes or a changed mode before the first write is refused", func(t *testing.T) {
		for name, swap := range map[string]func(string){
			"another inode": func(p string) { os.Remove(p); os.WriteFile(p, []byte("editor: vim\n"), 0o600) },
			"another mode":  func(p string) { os.Chmod(p, 0o644) },
		} {
			e := newEnv(t)
			e.services("Wi-Fi")
			e.gh1("editor: vim\n")
			ghInterrupt = func(stage string) {
				if stage == "before-read" {
					swap(e.gh)
				}
			}
			r := &Router{SavedPath: e.saved}
			if err := r.Enable(Options{Gh: true}, target); err == nil {
				t.Errorf("%s: enable wrote over a file that is not the one that was saved", name)
			}
			ghInterrupt = func(string) {}
			if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\n" {
				t.Errorf("%s: restore: %v %q", name, err, e.ghBytes())
			}
		}
	})
	t.Run("a refusal before any write was decided, with the record unwritable, leaves gh's file alone on rollback", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		dir := filepath.Dir(e.saved)
		ghInterrupt = func(stage string) {
			if stage == "before-read" {
				b, _ := os.ReadFile(e.gh)
				os.WriteFile(e.gh, append(b, []byte("http_unix_socket:\n")...), 0o600) // an empty value
				os.Chmod(dir, 0o500)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {}; os.Chmod(dir, 0o700) })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable wrote over an edited file")
		}
		ghInterrupt = func(string) {}
		os.Chmod(dir, 0o700)
		if saved, lerr := r.load(); lerr != nil || saved.GhFile == nil || saved.GhFile.OurLine != "" {
			t.Errorf("the record that nothing was decided on did not survive the failed update: %+v %v", saved, lerr)
		}
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\nhttp_unix_socket:\n" {
			t.Errorf("rollback: %v %q", err, e.ghBytes())
		}
	})
	t.Run("staged contents or mode that changed before publication are not published", func(t *testing.T) {
		for name, tamper := range map[string]func(string){
			"contents": func(p string) { os.WriteFile(p, []byte("evil: yes\n"), 0o600) },
			"mode":     func(p string) { os.Chmod(p, 0o666) },
		} {
			e := newEnv(t)
			e.services("Wi-Fi")
			e.gh1("editor: vim\n")
			ghInterrupt = func(stage string) {
				if stage == "before-rename" {
					saved, _ := (&Router{SavedPath: e.saved}).load()
					tamper(saved.GhFile.Scratch)
				}
			}
			r := &Router{SavedPath: e.saved}
			if err := r.Enable(Options{Gh: true}, target); err == nil {
				t.Errorf("%s: a staged file that was changed was published", name)
			}
			ghInterrupt = func(string) {}
			if e.ghBytes() != "editor: vim\n" {
				t.Errorf("%s: gh's config was replaced: %q", name, e.ghBytes())
			}
		}
	})
	t.Run("a permission change after the write was decided is not overwritten", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		ghInterrupt = func(stage string) {
			if stage == "before-rename" {
				os.Chmod(e.gh, 0o400)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable replaced a file whose permissions changed meanwhile")
		}
		ghInterrupt = func(string) {}
		if fi, _ := os.Stat(e.gh); fi.Mode().Perm() != 0o400 || e.ghBytes() != "editor: vim\n" {
			t.Errorf("the file was replaced or its permission reverted: %v %q", fi.Mode().Perm(), e.ghBytes())
		}
	})
	t.Run("a socket value that is a block scalar or continued on later lines is refused", func(t *testing.T) {
		for name, text := range map[string]string{
			"block scalar": "editor: vim\nhttp_unix_socket: |\n  /x.sock\n",
			"folded":       "editor: vim\nhttp_unix_socket: >-\n  /x.sock\n",
			"bare marker":  "editor: vim\nhttp_unix_socket: |\n",
			"continued":    "editor: vim\nhttp_unix_socket:\n  /x.sock\n",
		} {
			e := newEnv(t)
			e.services("Wi-Fi")
			e.gh1(text)
			r := &Router{SavedPath: e.saved}
			if err := r.Enable(Options{Gh: true}, target); err == nil {
				t.Errorf("%s: routing went on over a value it cannot read", name)
			}
			if e.ghBytes() != text {
				t.Errorf("%s: the file changed: %q", name, e.ghBytes())
			}
		}
	})
	t.Run("a block-scalar socket put in after routing keeps the record", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(e.gh, []byte("editor: vim\nhttp_unix_socket: |\n  "+target.GhSocket+"\n"), 0o600)
		realGh(t)
		if err := r.Restore(); err == nil || !r.Active() {
			t.Errorf("restore reported success while the socket may still be set: %v", err)
		}
	})
	t.Run("a permission change made during the session is kept on restore", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		os.Chmod(e.gh, 0o400)
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\n" {
			t.Fatalf("restore: %v %q", err, e.ghBytes())
		}
		if fi, _ := os.Stat(e.gh); fi.Mode().Perm() != 0o400 {
			t.Errorf("the permission change was reverted: %v", fi.Mode().Perm())
		}
	})
	t.Run("a failure partway through making the directories leaves a directory that appeared meanwhile and what holds it", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		root := t.TempDir()
		top := filepath.Join(root, "a")
		t.Setenv("GH_CONFIG_DIR", filepath.Join(top, "b", "c"))
		ghInterrupt = func(stage string) {
			if stage == "after-mkdir" {
				os.Mkdir(filepath.Join(top, "b"), 0o755) // appears before routing makes it
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable went on over a directory it did not make")
		}
		ghInterrupt = func(string) {}
		if _, err := os.Lstat(filepath.Join(top, "b")); err != nil {
			t.Error("a directory that appeared meanwhile was removed")
		}
		if _, err := os.Lstat(top); err != nil {
			t.Error("the directory holding it was removed")
		}
	})
	t.Run("a socket key written in another YAML form is refused, not mistaken", func(t *testing.T) {
		for name, text := range map[string]string{
			"quoted key":     "editor: vim\n\"http_unix_socket\": /x.sock\n",
			"flow style":     "editor: vim\nsettings: {http_unix_socket: /x.sock}\n",
			"inline comment": "editor: vim\nhttp_unix_socket: /x.sock # mine\nhttp_unix_socket: /y.sock\n",
		} {
			e := newEnv(t)
			e.services("Wi-Fi")
			e.gh1(text)
			r := &Router{SavedPath: e.saved}
			if err := r.Enable(Options{Gh: true}, target); err == nil {
				t.Errorf("%s: routing went on over a file it cannot edit exactly", name)
			}
			if e.ghBytes() != text {
				t.Errorf("%s: the file changed: %q", name, e.ghBytes())
			}
		}
	})
	t.Run("a socket key that picked up a comment after routing is still routing's and is put back", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(e.gh, []byte("editor: vim\nhttp_unix_socket: "+target.GhSocket+" # kept\n"), 0o600)
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\n" {
			t.Errorf("restore: %v %q", err, e.ghBytes())
		}
	})
	t.Run("a socket key rewritten into a form restore cannot read keeps the record", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(e.gh, []byte("editor: vim\n\"http_unix_socket\": "+target.GhSocket+"\n"), 0o600)
		realGh(t)
		if err := r.Restore(); err == nil || !r.Active() {
			t.Errorf("restore reported success or dropped the record while the socket is still set: %v", err)
		}
	})
	t.Run("a file removed by someone else is not recreated on restore", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		os.Remove(e.gh)
		if err := r.Restore(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(e.gh); err == nil {
			t.Error("restore recreated a file someone else removed")
		}
	})
	t.Run("a reformatted socket line is still routing's and is put back", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(e.gh, []byte("editor: vim\nhttp_unix_socket:   \""+target.GhSocket+"\"\npager: less\n"), 0o600)
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\npager: less\n" {
			t.Errorf("restore: %v %q", err, e.ghBytes())
		}
	})
	t.Run("a directory that appears before routing makes it is not ours and is never removed", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		base := filepath.Join(filepath.Dir(e.gh), "a")
		t.Setenv("GH_CONFIG_DIR", filepath.Join(base, "b"))
		ghInterrupt = func(stage string) {
			if stage == "before-mkdir" {
				os.Mkdir(base, 0o755)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable went on over a directory it did not make")
		}
		ghInterrupt = func(string) {}
		if err := r.Restore(); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(base); err != nil || !fi.IsDir() {
			t.Errorf("the directory that appeared was removed: %v", err)
		}
	})
	t.Run("a replacement holding the same bytes is not overwritten", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		ghInterrupt = func(stage string) {
			if stage == "before-rename" {
				os.Remove(e.gh)
				os.WriteFile(e.gh, []byte("editor: vim\n"), 0o600)
				fi, _ := os.Lstat(e.gh)
				e.replacedID = fileID(fi)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable replaced a file that was swapped for another holding the same bytes")
		}
		if fi, err := os.Lstat(e.gh); err != nil || fileID(fi) != e.replacedID || e.ghBytes() != "editor: vim\n" {
			t.Errorf("the replacement was overwritten: %v", err)
		}
	})
	t.Run("a link that appears where no file was expected is neither followed nor replaced", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		victim := filepath.Join(t.TempDir(), "victim.yml")
		os.WriteFile(victim, []byte("keep: me\n"), 0o600)
		ghInterrupt = func(stage string) {
			if stage == "before-rename" {
				os.Symlink(victim, e.gh)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Fatal("enable replaced a link that appeared at the config path")
		}
		if fi, err := os.Lstat(e.gh); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("the link was replaced: %v", err)
		}
		if b, _ := os.ReadFile(victim); string(b) != "keep: me\n" {
			t.Errorf("the link's target changed: %q", b)
		}
	})
	t.Run("edit during restore", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		ghInterrupt = func(stage string) {
			if stage == "before-rename" {
				edit(e.gh)
			}
		}
		if err := r.Restore(); err == nil {
			t.Fatal("restore replaced a config that was edited meanwhile")
		}
		if !strings.Contains(e.ghBytes(), "pager: less") || !r.Active() {
			t.Errorf("edit lost or record dropped: %q active=%v", e.ghBytes(), r.Active())
		}
		ghInterrupt = func(string) {}
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\npager: less\n" {
			t.Errorf("retry: %v %q", err, e.ghBytes())
		}
	})
	t.Run("stop before the identity is recorded", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		stopAt(t, "after-create")
		r := &Router{SavedPath: e.saved}
		if !enableUntilStopped(r) {
			t.Fatal("the write did not reach the stopping point")
		}
		saved, _ := r.load()
		err := r.Restore()
		if err == nil || !strings.Contains(err.Error(), "before it could be recorded") {
			t.Fatalf("restore: %v", err)
		}
		if _, serr := os.Lstat(saved.GhFile.Scratch); serr != nil {
			t.Error("the unrecorded file was removed")
		}
		os.Remove(saved.GhFile.Scratch)
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\n" {
			t.Errorf("after removing it by hand: %v %q", err, e.ghBytes())
		}
	})
}

// Intent (review: concurrent config edit): a config file that appears or changes after restore decided to take
// away routing's own file is not removed.
func TestGhRemovalRechecksTheFileItIsAboutToDelete(t *testing.T) {
	dir := t.TempDir()
	f := &ghFile{Path: filepath.Join(dir, "config.yml")}
	os.WriteFile(f.Path, []byte("created by someone else\n"), 0o600)
	if err := removeGhFile(f, destState{missing: true}); err == nil {
		t.Error("a file that was not there when the removal was decided was removed")
	}
	if b, err := os.ReadFile(f.Path); err != nil || string(b) != "created by someone else\n" {
		t.Errorf("the file changed: %v", err)
	}
	if err := removeGhFile(f, func() destState { _, d, _ := readDest(f.Path); return d }()); err != nil {
		t.Errorf("the file that was decided on was not removed: %v", err)
	}
}

// Intent (review: concurrent config edit): removal skips a destination known to be absent and refuses a link
// that appeared there.
func TestGhRemovalNeverUnlinksADestinationKnownAbsent(t *testing.T) {
	dir := t.TempDir()
	f := &ghFile{Path: filepath.Join(dir, "config.yml")}
	os.Symlink(filepath.Join(dir, "nowhere"), f.Path)
	if err := removeGhFile(f, destState{missing: true}); err == nil {
		t.Error("a dangling link that appeared where no file was expected was treated as absent")
	}
	if _, err := os.Lstat(f.Path); err != nil {
		t.Errorf("the link was removed: %v", err)
	}
}

// Intent (review: unknown entries stay untouched): only directories recorded as made, still the same directory
// and empty, are removed; a file or another directory at a recorded path stays, and so does everything above it.
func TestGhMadeDirsAreRemovedOnlyWhileTheyAreVerified(t *testing.T) {
	base := t.TempDir()
	top, leaf := filepath.Join(base, "cfg"), filepath.Join(base, "cfg", "gh")
	make2 := func() *ghFile {
		os.Mkdir(top, 0o755)
		os.Mkdir(leaf, 0o755)
		a, _ := dirID(top)
		b, _ := dirID(leaf)
		return &ghFile{Path: filepath.Join(leaf, "config.yml"), MadeDirs: []madeDir{{top, a}, {leaf, b}}}
	}
	f := make2()
	removeNewDirs(f)
	if _, err := os.Lstat(top); err == nil {
		t.Error("directories this attempt made were left behind")
	}
	f = make2()
	// Built beside the original so it cannot reuse the original's inode number, as a remove-then-mkdir may on Linux.
	other := filepath.Join(top, "gh.other")
	os.Mkdir(other, 0o755)
	os.Remove(leaf)
	os.Rename(other, leaf) // a different directory now sits at the recorded path
	removeNewDirs(f)
	if _, err := os.Lstat(leaf); err != nil {
		t.Errorf("a directory with another identity was removed: %v", err)
	}
	if _, err := os.Lstat(top); err != nil {
		t.Errorf("its parent was removed on the leaf's say-so: %v", err)
	}
	os.RemoveAll(top)
	os.Mkdir(top, 0o755)
	os.WriteFile(leaf, []byte("a file"), 0o600)
	f = &ghFile{Path: filepath.Join(leaf, "config.yml"), MadeDirs: []madeDir{{leaf, "x"}}}
	removeNewDirs(f)
	if _, err := os.Lstat(leaf); err != nil {
		t.Errorf("a file at a recorded path was removed: %v", err)
	}
	// An entry already gone is skipped, so a retry still removes the verified parent above it.
	os.RemoveAll(top)
	f = make2()
	os.Remove(leaf)
	if err := removeNewDirs(f); err != nil {
		t.Errorf("an entry that was already removed was reported: %v", err)
	}
	if _, err := os.Lstat(top); err == nil {
		t.Error("the verified parent was left behind because its child was already gone")
	}
	// A removal that fails for a real reason is returned, so the record is kept for a retry.
	f = make2()
	os.Chmod(top, 0o500)
	err := removeNewDirs(f)
	os.Chmod(top, 0o755)
	if err == nil {
		t.Error("a failed removal was reported as done")
	}
	os.RemoveAll(top)
	os.Mkdir(top, 0o755)
	removeNewDirs(&ghFile{Path: filepath.Join(top, "gh", "config.yml")}) // nothing recorded: nothing removed
	if _, err := os.Lstat(top); err != nil {
		t.Errorf("an unrecorded directory was removed: %v", err)
	}
}

// Intent (review: bytes and identity from the same file): a file swapped for another between opening and
// confirming it is an error, never a reading that mixes the two.
func TestReadDestRefusesAFileSwappedWhileItIsRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	os.WriteFile(path, []byte("a: b\n"), 0o600)
	ghInterrupt = func(stage string) {
		if stage == "read-open" {
			os.Remove(path)
			os.WriteFile(path, []byte("a: b\n"), 0o600)
		}
	}
	t.Cleanup(func() { ghInterrupt = func(string) {} })
	if _, _, err := readDest(path); err == nil {
		t.Error("a reading of one file with the identity of another was accepted")
	}
}

// Intent (review: permission change during the read): a mode that changes while the file is being read is an
// error, so the reading never pairs old permissions with the contents.
func TestReadDestRefusesAPermissionChangedWhileItIsRead(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yml")
	os.WriteFile(path, []byte("a: b\n"), 0o600)
	ghInterrupt = func(stage string) {
		if stage == "read-open" {
			os.Chmod(path, 0o400)
		}
	}
	t.Cleanup(func() { ghInterrupt = func(string) {} })
	if _, _, err := readDest(path); err == nil {
		t.Error("a reading with the permissions from before a change was accepted")
	}
}

// Intent (review: staged file changed in place; first write cannot replace): a staged file changed in place
// after it was verified is reported once published, a destination that appears after the last check is not
// replaced by a first write, and a stop between the link and the removal of the staging name is recovered.
func TestGhPublicationBoundaries(t *testing.T) {
	t.Run("a staged file changed in place after verification is reported", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		ghInterrupt = func(stage string) {
			if stage == "before-publish" {
				saved, _ := (&Router{SavedPath: e.saved}).load()
				f, err := os.OpenFile(saved.GhFile.Scratch, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Fatal(err)
				}
				f.WriteString("evil: yes\n")
				f.Close()
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Error("a staged file changed in place was taken for what was written")
		}
	})
	t.Run("a destination that appears after the last check is not replaced by a first write", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		root := t.TempDir()
		t.Setenv("GH_CONFIG_DIR", filepath.Join(root, "gh"))
		path := filepath.Join(root, "gh", "config.yml")
		ghInterrupt = func(stage string) {
			if stage == "before-publish" {
				os.WriteFile(path, []byte("editor: emacs\n"), 0o600)
			}
		}
		t.Cleanup(func() { ghInterrupt = func(string) {} })
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil {
			t.Error("a first write replaced a file that appeared meanwhile")
		}
		if b, _ := os.ReadFile(path); string(b) != "editor: emacs\n" {
			t.Errorf("the file that appeared was changed: %q", b)
		}
	})
	t.Run("a stop between the link and the removal of the staging name is recovered", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		root := t.TempDir()
		t.Setenv("GH_CONFIG_DIR", filepath.Join(root, "new", "gh"))
		stopAt(t, "after-link")
		r := &Router{SavedPath: e.saved}
		if !enableUntilStopped(r) {
			t.Fatal("the write did not reach the stopping point")
		}
		saved, _ := r.load()
		if _, err := os.Lstat(saved.GhFile.Scratch); err != nil {
			t.Fatalf("the fixture did not leave both names: %v", err)
		}
		if _, err := os.Lstat(saved.GhFile.Path); err != nil {
			t.Fatalf("the fixture did not leave the published name: %v", err)
		}
		ghInterrupt = func(string) {}
		if err := r.Restore(); err != nil {
			t.Fatal(err)
		}
		if ents, _ := os.ReadDir(root); len(ents) != 0 {
			t.Errorf("left %v behind", ents)
		}
	})
}

// Intent (review: effective value of a double-quoted socket): an escape inside a quoted value can spell the
// socket another way, so it is refused rather than compared by its literal spelling.
func TestGhQuotedEscapeValueIsRefused(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.gh1("editor: vim\n")
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(e.gh, []byte("editor: vim\nhttp_unix_socket: \""+strings.Replace(target.GhSocket, "/", "\\x2F", 1)+"\"\n"), 0o600)
	realGh(t)
	if err := r.Restore(); err == nil || !r.Active() {
		t.Errorf("restore reported success while the escaped value may still be the socket: %v", err)
	}
}

// Intent (review: directory cleanup inspection): an entry that cannot be inspected is an error with the record
// kept, not a verified absence.
func TestRemoveNewDirsReportsAnUninspectableEntry(t *testing.T) {
	base := t.TempDir()
	top := filepath.Join(base, "cfg")
	os.Mkdir(top, 0o755)
	id, _ := dirID(top)
	inner := filepath.Join(top, "gh")
	os.Mkdir(inner, 0o755)
	iid, _ := dirID(inner)
	f := &ghFile{MadeDirs: []madeDir{{top, id}, {inner, iid}}}
	os.Chmod(top, 0) // inner cannot be looked up
	err := removeNewDirs(f)
	os.Chmod(top, 0o755)
	if err == nil {
		t.Error("an entry that could not be inspected was taken for absent")
	}
	if _, serr := os.Lstat(inner); serr != nil {
		t.Errorf("the entry was removed: %v", serr)
	}
}

// Intent (review: a checksum is not ownership): a file with the bytes routing wrote but another identity was
// put there by someone else, so restore neither deletes it (first use) nor replaces it wholesale (existing).
func TestGhRestoreNeedsTheRecordedIdentityForWholeFileActions(t *testing.T) {
	// swapIn puts a copy with the same bytes in place under a different identity: the copy is made while the
	// original still exists, so it cannot be given the original's inode.
	swapIn := func(path string, mode os.FileMode) {
		b, _ := os.ReadFile(path)
		before, _ := os.Stat(path)
		tmp := path + ".copy"
		os.WriteFile(tmp, b, mode)
		os.Chmod(tmp, mode)
		os.Rename(tmp, path)
		after, _ := os.Stat(path)
		if fileID(before) == fileID(after) {
			t.Fatal("the copy has the original's identity")
		}
	}
	t.Run("first use: a same-bytes copy is not deleted", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		root := t.TempDir()
		t.Setenv("GH_CONFIG_DIR", filepath.Join(root, "gh"))
		path := filepath.Join(root, "gh", "config.yml")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		swapIn(path, 0o600)
		if err := r.Restore(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("a file that routing did not publish was deleted: %v", err)
		}
	})
	t.Run("existing file: a same-bytes copy gets only its socket line put back", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		var logs []string
		r := &Router{SavedPath: e.saved, Log: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		swapIn(e.gh, 0o640)
		logs = nil
		if err := r.Restore(); err != nil || e.ghBytes() != "editor: vim\n" {
			t.Fatalf("restore: %v %q", err, e.ghBytes())
		}
		if fi, _ := os.Stat(e.gh); fi.Mode().Perm() != 0o640 {
			t.Errorf("the copy's permissions were not kept: %v", fi.Mode().Perm())
		}
		if !strings.Contains(strings.Join(logs, "\n"), "only its http_unix_socket line was put back") {
			t.Errorf("the whole file was put back over a copy routing did not publish: %q", logs)
		}
	})
}

// Intent (review: effective value, not spelling): what gh itself reads decides whether an edited file still
// selects routing's socket. An escaped key, which no text scan sees, is refused at enable and keeps the record
// at restore; a harmless escape elsewhere in the file blocks neither; a key gh cannot parse keeps the record.
func TestGhEffectiveValueDecidesWhetherTheSocketIsStillSelected(t *testing.T) {
	realGh(t)
	escaped := func(sock string) string { return "editor: vim\n\"http_unix_\\x73ocket\": " + sock + "\n" }
	t.Run("enable refuses an escaped key", func(t *testing.T) {
		e := newEnv(t)
		realGh(t)
		e.services("Wi-Fi")
		e.gh1(escaped("/x.sock"))
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err == nil || e.ghBytes() != escaped("/x.sock") {
			t.Errorf("routing went on over an escaped key: %v %q", err, e.ghBytes())
		}
	})
	t.Run("restore keeps the record while an escaped key selects the socket", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		realGh(t)
		os.WriteFile(e.gh, []byte(escaped(target.GhSocket)), 0o600)
		if err := r.Restore(); err == nil || !r.Active() {
			t.Errorf("restore reported success while an escaped key selects the socket: %v", err)
		}
	})
	t.Run("restore keeps the record when gh cannot read the file", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		realGh(t)
		os.WriteFile(e.gh, []byte("editor: vim\n\"http_unix_\\\n  socket\": "+target.GhSocket+"\n"), 0o600)
		if err := r.Restore(); err == nil || !r.Active() {
			t.Errorf("restore reported success over a file gh cannot read: %v", err)
		}
	})
	t.Run("a harmless escape elsewhere blocks neither enable nor restore", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		text := "editor: vim\n# a \"\\x41\" in a comment\nprompt: \"a\\u0042\"\n"
		e.gh1(text)
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatalf("enable refused a harmless escape: %v", err)
		}
		if err := r.Restore(); err != nil || e.ghBytes() != text {
			t.Errorf("restore: %v %q", err, e.ghBytes())
		}
	})
	t.Run("a plain socket line beside a quoted duplicate is not edited line by line", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		realGh(t)
		both := "editor: vim\nhttp_unix_socket: " + target.GhSocket + "\n\"http_unix_socket\": /other.sock\n"
		os.WriteFile(e.gh, []byte(both), 0o600)
		r.Restore()
		if e.ghBytes() != both {
			t.Errorf("a duplicate key was edited as if it were unambiguous: %q", e.ghBytes())
		}
	})
	t.Run("a setting that no longer selects the socket is left alone", func(t *testing.T) {
		e := newEnv(t)
		e.services("Wi-Fi")
		e.gh1("editor: vim\n")
		r := &Router{SavedPath: e.saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		realGh(t)
		other := "editor: vim\n\"http_unix_socket\": /other.sock\n"
		os.WriteFile(e.gh, []byte(other), 0o600)
		if err := r.Restore(); err != nil || e.ghBytes() != other {
			t.Errorf("restore: %v %q", err, e.ghBytes())
		}
	})
}

// Intent (review: staging name checked before it is unlinked after a first-use link): a different entry that
// took the staging name between the link and its removal is left alone.
func TestGhFirstUseLeavesAReplacedStagingNameAlone(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	root := t.TempDir()
	t.Setenv("GH_CONFIG_DIR", filepath.Join(root, "gh"))
	var staged string
	ghInterrupt = func(stage string) {
		if stage == "after-link" {
			saved, _ := (&Router{SavedPath: e.saved}).load()
			staged = saved.GhFile.Scratch
			os.Remove(staged)
			os.WriteFile(staged, []byte("someone else's\n"), 0o600)
		}
	}
	t.Cleanup(func() { ghInterrupt = func(string) {} })
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Gh: true}, target); err == nil {
		t.Error("enable reported success over a replaced staging name")
	}
	if b, _ := os.ReadFile(staged); string(b) != "someone else's\n" {
		t.Errorf("the entry that took the staging name was removed or changed: %q", b)
	}
}

// Intent (review: a plain socket line beside an escaped spelling of the key): the one-key restore is made only
// when gh reads the original setting from the edited text; otherwise nothing is written and the record is kept.
func TestGhRestoreChecksWhatGhWouldReadBeforeTheOneKeyEdit(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.gh1("editor: vim\n")
	r := &Router{SavedPath: e.saved}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	both := "editor: vim\nhttp_unix_socket: " + target.GhSocket + "\n\"http_unix_\\x73ocket\": " + target.GhSocket + "\n"
	realGh(t)
	os.WriteFile(e.gh, []byte(both), 0o600)
	if err := r.Restore(); err == nil || !r.Active() || e.ghBytes() != both {
		t.Errorf("restore edited a file whose effective setting it could not put back: %v active=%v %q", err, r.Active(), e.ghBytes())
	}
}

// Intent (review: no untracked copy of the person's gh config): the text gh is asked about is never written
// to disk; while gh reads it the scratch directory holds only a named pipe, and the directory is gone after.
func TestGhVerificationLeavesNoCopyOfTheConfigOnDisk(t *testing.T) {
	realGh(t)
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	var seen []os.FileMode
	ghInterrupt = func(stage string) {
		if stage != "verify-pipe" {
			return
		}
		dirs, _ := filepath.Glob(filepath.Join(tmp, "satmux-gh-*"))
		for _, d := range dirs {
			es, _ := os.ReadDir(d)
			for _, e := range es {
				fi, _ := e.Info()
				seen = append(seen, fi.Mode())
			}
		}
	}
	t.Cleanup(func() { ghInterrupt = func(string) {} })
	if err := ghReadsOriginal("editor: vim\nhttp_unix_socket: /x.sock\n", "http_unix_socket: /x.sock"); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 1 || seen[0]&os.ModeNamedPipe == 0 {
		t.Errorf("the scratch directory held %v instead of one named pipe", seen)
	}
	if left, _ := filepath.Glob(filepath.Join(tmp, "satmux-gh-*")); len(left) != 0 {
		t.Errorf("scratch directory left behind: %v", left)
	}
}

// Intent (review: success is announced only after the write): a refused one-key restore does not say the
// socket line was put back.
func TestGhRefusedOneKeyRestoreDoesNotAnnounceSuccess(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.gh1("editor: vim\n")
	var log strings.Builder
	r := &Router{SavedPath: e.saved, Log: func(f string, a ...any) { fmt.Fprintf(&log, f+"\n", a...) }}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	realGh(t)
	os.WriteFile(e.gh, []byte("editor: vim\nhttp_unix_socket: "+target.GhSocket+"\n\"http_unix_\\x73ocket\": "+target.GhSocket+"\n"), 0o600)
	if err := r.Restore(); err == nil {
		t.Fatal("restore reported success")
	}
	if strings.Contains(log.String(), "was put back") {
		t.Errorf("a refused restore announced success: %q", log.String())
	}
}

// fakeGh puts a gh with the given shell body first in PATH.
func fakeGh(t *testing.T, body string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "gh"), []byte("#!/bin/sh\n"+body+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// Intent (review: the verification is bounded and needs evidence gh read the candidate): a gh that exits
// successfully with an empty answer without opening the config is not taken for "the setting is absent", and a
// gh that never finishes is stopped at the deadline, each with an error so the restore keeps its record.
func TestGhVerificationNeedsGhToReadTheCandidateAndIsBounded(t *testing.T) {
	t.Run("an empty answer from a gh that read nothing is refused", func(t *testing.T) {
		fakeGh(t, "exit 0")
		if err := ghReadsOriginal("editor: vim\n", ""); err == nil {
			t.Error("an empty answer without reading the candidate was accepted")
		}
	})
	t.Run("a gh that reads only part of the candidate is refused", func(t *testing.T) {
		fakeGh(t, "head -c 10 \"$GH_CONFIG_DIR/config.yml\" >/dev/null; exit 0")
		if err := ghReadsOriginal("editor: vim\n", ""); err == nil {
			t.Error("a partial read was accepted")
		}
	})
	t.Run("a gh that never finishes is stopped at the deadline", func(t *testing.T) {
		fakeGh(t, "exec sleep 30")
		old := ghTimeout
		ghTimeout = 300 * time.Millisecond
		t.Cleanup(func() { ghTimeout = old })
		start := time.Now()
		if err := ghReadsOriginal("editor: vim\n", ""); err == nil || time.Since(start) > 5*time.Second {
			t.Errorf("hung gh was not bounded: %v after %v", err, time.Since(start))
		}
	})
	t.Run("a gh that reads everything and answers is accepted", func(t *testing.T) {
		fakeGh(t, "cat \"$GH_CONFIG_DIR/config.yml\" >/dev/null; exit 0")
		if err := ghReadsOriginal("editor: vim\n", ""); err != nil {
			t.Errorf("a complete read was refused: %v", err)
		}
	})
}

// goroutinesSettle reports whether the goroutine count returns to at most base within a second.
func goroutinesSettle(base int) bool {
	for i := 0; i < 200; i++ {
		if runtime.NumGoroutine() <= base {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}

// Intent (review: every gh wait is bounded and the pipe writer is joined): a gh that leaves a child holding its
// output returns an error at the deadline on both the verification and the plain lookup used by restore, and
// the writer that serves the candidate has exited whether gh hung, quit without opening the pipe, or read it.
func TestGhWaitsAreBoundedAndTheWriterIsJoined(t *testing.T) {
	old := ghTimeout
	ghTimeout = 300 * time.Millisecond
	t.Cleanup(func() { ghTimeout = old })
	t.Run("a child holding gh's output does not hold the lookup", func(t *testing.T) {
		fakeGh(t, "sleep 8 &\nexit 0")
		start := time.Now()
		if _, err := runGh(t.TempDir(), "config", "get", "http_unix_socket"); err == nil || time.Since(start) > 5*time.Second {
			t.Errorf("lookup was not bounded: %v after %v", err, time.Since(start))
		}
	})
	t.Run("a child holding gh's output does not hold the verification", func(t *testing.T) {
		fakeGh(t, "cat \"$GH_CONFIG_DIR/config.yml\" >/dev/null\nsleep 8 &\nexit 0")
		start := time.Now()
		if err := ghReadsOriginal("editor: vim\n", ""); err == nil || time.Since(start) > 5*time.Second {
			t.Errorf("verification was not bounded: %v after %v", err, time.Since(start))
		}
	})
	for name, body := range map[string]string{
		"gh hangs without opening the pipe": "exec sleep 8",
		"gh quits without opening the pipe": "exit 0",
		"gh opens the pipe and never reads": "exec 3<\"$GH_CONFIG_DIR/config.yml\"\nexec sleep 8",
		"gh reads everything":               "cat \"$GH_CONFIG_DIR/config.yml\" >/dev/null",
	} {
		t.Run("writer exits when "+name, func(t *testing.T) {
			fakeGh(t, body)
			base := runtime.NumGoroutine()
			ghReadsOriginal("editor: vim\n", "")
			if !goroutinesSettle(base) {
				t.Errorf("a writer goroutine is still running: %d, was %d", runtime.NumGoroutine(), base)
			}
		})
	}
}

// Intent (review: cancellation must be prompt, not a wait for the reader to exit): a child of gh keeps the read
// end of the pipe open and never drains it. The child proves it has opened the pipe, and the call must return
// while that child still holds it, so the return was caused by cancelling the writer.
func TestGhVerifierCancelsWriterWhileAChildHoldsThePipe(t *testing.T) {
	old := ghTimeout
	ghTimeout = 300 * time.Millisecond
	t.Cleanup(func() { ghTimeout = old })
	opened := filepath.Join(t.TempDir(), "opened")
	fakeGh(t, "(exec 3<\"$GH_CONFIG_DIR/config.yml\"; : >"+opened+"; exec sleep 8) &\nexit 0")
	base := runtime.NumGoroutine()
	start := time.Now()
	err := ghReadsOriginal("editor: vim\n", "")
	took := time.Since(start)
	if _, serr := os.Stat(opened); serr != nil {
		t.Fatalf("the child never opened the pipe, so this proves nothing: %v", serr)
	}
	if err == nil || took > 3*time.Second {
		t.Errorf("the check did not stop promptly with the reader still open: %v after %v", err, took)
	}
	if !goroutinesSettle(base) {
		t.Errorf("a writer goroutine is still running")
	}
}

// Intent (review: the restore message names what was left alone): when gh times out during a one-key restore,
// Restore returns the timeout cause with a retry message, leaves gh's file and the record in place, and does
// not tell the person to edit the file.
func TestGhRestoreTimeoutKeepsTheRecordAndSaysRetry(t *testing.T) {
	e := newEnv(t)
	e.services("Wi-Fi")
	e.gh1("editor: vim\n")
	r := &Router{SavedPath: e.saved, Log: func(string, ...any) {}}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatal(err)
	}
	edited := []byte("editor: vim\nhttp_unix_socket: " + target.GhSocket + "\npager: less\n")
	os.WriteFile(e.gh, edited, 0o600)
	old := ghTimeout
	ghTimeout = 200 * time.Millisecond
	t.Cleanup(func() { ghTimeout = old })
	fakeGh(t, "exec sleep 8")
	err := r.Restore()
	if !errors.Is(err, errGhTimeout) {
		t.Fatalf("restore did not return the timeout cause: %v", err)
	}
	if strings.Contains(err.Error(), "by hand") || !strings.Contains(err.Error(), "off` again") {
		t.Errorf("a timeout was reported as a config problem: %v", err)
	}
	if got, _ := os.ReadFile(e.gh); !bytes.Equal(got, edited) {
		t.Errorf("gh's file was changed by a restore that timed out: %q", got)
	}
	if _, serr := os.Stat(e.saved); serr != nil {
		t.Errorf("the record was dropped: %v", serr)
	}
}

// Intent (review: a timeout is retryable, not a config problem): a gh that does not answer is reported as a
// timeout, which the restore messages treat as "run off again", not as a file for the person to edit.
func TestGhTimeoutIsReportedAsRetryable(t *testing.T) {
	old := ghTimeout
	ghTimeout = 200 * time.Millisecond
	t.Cleanup(func() { ghTimeout = old })
	fakeGh(t, "exec sleep 8")
	_, err := runGh(t.TempDir(), "config", "get", "http_unix_socket")
	if !errors.Is(err, errGhTimeout) {
		t.Fatalf("a hung gh was not reported as a timeout: %v", err)
	}
	fakeGh(t, "echo boom >&2\nexit 1")
	if _, err := runGh(t.TempDir(), "config", "get", "x"); err == nil || errors.Is(err, errGhTimeout) {
		t.Fatalf("a failing gh was reported as a timeout: %v", err)
	}
}

// newGhEnv sets up a scratch GH_CONFIG_DIR and stand-in gh on PATH without needing macOS system proxies,
// so gh routing tests run on both macOS and Linux CI.
func newGhEnv(t *testing.T) (ghDir, ghPath, saved string) {
	t.Helper()
	bin, err := filepath.Abs("testdata/bin")
	if err != nil {
		t.Fatal(err)
	}
	ghDir = filepath.Join(t.TempDir(), "gh")
	if err := os.MkdirAll(ghDir, 0o700); err != nil {
		t.Fatal(err)
	}
	ghPath = filepath.Join(ghDir, "config.yml")
	saved = filepath.Join(t.TempDir(), "state", "saved.json")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_CONFIG_DIR", ghDir)
	return ghDir, ghPath, saved
}

// Intent (SAF-19, captain's reply): when ~/.config/gh/config.yml is a symbolic link (absolute, relative, or
// pointing to a read-only target such as a Nix store file), CheckGh reports GhSymlinkCopy, Enable replaces the
// link with a temporary regular-file copy without modifying the target, and Restore atomically puts the exact
// original symbolic link back (or preserves edits if the user edited the temporary copy during the session).
func TestGhSymlinkReplacedWithCopyAndOriginalLinkRestored(t *testing.T) {
	const orig = "version: 1\neditor: vim\n"
	for _, kind := range []string{"absolute", "relative", "read-only target"} {
		t.Run(kind, func(t *testing.T) {
			ghDir, ghPath, saved := newGhEnv(t)
			dotDir := filepath.Join(filepath.Dir(ghDir), "dotfiles")
			if err := os.MkdirAll(dotDir, 0o700); err != nil {
				t.Fatal(err)
			}
			targetFile := filepath.Join(dotDir, "my-gh.yml")
			mode := os.FileMode(0o640)
			if kind == "read-only target" {
				mode = 0o444
			}
			if err := os.WriteFile(targetFile, []byte(orig), mode); err != nil {
				t.Fatal(err)
			}
			os.Chmod(targetFile, mode)
			if kind == "read-only target" {
				os.Chmod(dotDir, 0o555)
				t.Cleanup(func() { os.Chmod(dotDir, 0o700); os.Chmod(targetFile, 0o600) })
			}
			beforeTarget, err := os.Stat(targetFile)
			if err != nil {
				t.Fatal(err)
			}
			linkDest := targetFile
			if kind == "relative" {
				linkDest = filepath.Join("..", "dotfiles", "my-gh.yml")
			}
			if err := os.Symlink(linkDest, ghPath); err != nil {
				t.Fatal(err)
			}
			wantRealTarget, _ := filepath.EvalSymlinks(targetFile)

			chk := CheckGh()
			if chk.Kind != GhSymlinkCopy || chk.Path != ghPath || chk.TargetPath != wantRealTarget {
				t.Fatalf("CheckGh = %+v, want GhSymlinkCopy path=%s target=%s", chk, ghPath, wantRealTarget)
			}

			r := &Router{SavedPath: saved}
			if err := r.Enable(Options{Gh: true}, target); err != nil {
				t.Fatalf("Enable: %v", err)
			}
			if !r.SavedGh() {
				t.Fatal("SavedGh() = false after enabling symlinked gh config")
			}
			midInfo, err := os.Lstat(ghPath)
			if err != nil || !midInfo.Mode().IsRegular() {
				t.Fatalf("config.yml should be a temporary regular-file copy during session: %v %v", midInfo, err)
			}
			if b, _ := os.ReadFile(ghPath); !strings.Contains(string(b), "http_unix_socket: /tmp/gh.sock") {
				t.Errorf("temporary copy was not updated: %q", b)
			}
			midTarget, err := os.Stat(targetFile)
			if err != nil || fileID(midTarget) != fileID(beforeTarget) {
				t.Fatalf("symlink target inode changed during Enable: %v", err)
			}
			if b, _ := os.ReadFile(targetFile); string(b) != orig {
				t.Errorf("symlink target was modified during Enable: %q", b)
			}

			// A second Enable (renewal) keeps the original symbolic link record.
			if err := r.Enable(Options{Gh: true}, target); err != nil {
				t.Fatalf("second Enable: %v", err)
			}
			if err := r.Restore(); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			afterLink, err := os.Lstat(ghPath)
			if err != nil || afterLink.Mode()&os.ModeSymlink == 0 {
				t.Fatalf("original symbolic link was not restored: %v %v", afterLink, err)
			}
			if gotLink, _ := os.Readlink(ghPath); gotLink != linkDest {
				t.Errorf("restored symlink target: got %q want %q", gotLink, linkDest)
			}
			afterTarget, err := os.Stat(targetFile)
			if err != nil || fileID(afterTarget) != fileID(beforeTarget) || afterTarget.Mode().Perm() != mode {
				t.Errorf("symlink target changed after Restore: %v", err)
			}
			if b, _ := os.ReadFile(targetFile); string(b) != orig {
				t.Errorf("symlink target contents changed: %q", b)
			}
		})
	}

	t.Run("user edit to copy during session is preserved without overwriting with link", func(t *testing.T) {
		ghDir, ghPath, saved := newGhEnv(t)
		dotDir := filepath.Join(filepath.Dir(ghDir), "dotfiles")
		os.MkdirAll(dotDir, 0o700)
		targetFile := filepath.Join(dotDir, "gh.yml")
		os.WriteFile(targetFile, []byte("editor: vim\n"), 0o640)
		os.Symlink(targetFile, ghPath)
		var logs []string
		r := &Router{SavedPath: saved, Log: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		cur, _ := os.ReadFile(ghPath)
		os.WriteFile(ghPath, append(cur, []byte("pager: less\n")...), 0o600)
		if err := r.Restore(); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(ghPath); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("edited copy was overwritten with symlink: %v", err)
		}
		if b, _ := os.ReadFile(ghPath); string(b) != "editor: vim\npager: less\n" {
			t.Errorf("edited copy after restore: got %q want %q", b, "editor: vim\npager: less\n")
		}
		if b, _ := os.ReadFile(targetFile); string(b) != "editor: vim\n" {
			t.Errorf("original target changed: %q", b)
		}
		if !strings.Contains(strings.Join(logs, "\n"), "was not restored over your edits") {
			t.Errorf("missing warning that link was not restored over edits: %v", logs)
		}
	})

	t.Run("interrupted Enable before rename cleans up scratch and keeps original link", func(t *testing.T) {
		ghDir, ghPath, saved := newGhEnv(t)
		dotDir := filepath.Join(filepath.Dir(ghDir), "dotfiles")
		os.MkdirAll(dotDir, 0o700)
		targetFile := filepath.Join(dotDir, "gh.yml")
		os.WriteFile(targetFile, []byte("editor: vim\n"), 0o600)
		os.Symlink(targetFile, ghPath)
		stopAt(t, "before-rename")
		r := &Router{SavedPath: saved}
		if !enableUntilStopped(r) {
			t.Fatal("write did not reach before-rename")
		}
		if err := r.Restore(); err != nil {
			t.Fatal(err)
		}
		if fi, err := os.Lstat(ghPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("original symlink lost: %v", err)
		}
		if ents, _ := os.ReadDir(ghDir); len(ents) != 1 {
			t.Errorf("scratch left behind in gh config dir: %v", ents)
		}
	})

	t.Run("interrupted Restore before rename cleans up staged symlink and retries cleanly", func(t *testing.T) {
		ghDir, ghPath, saved := newGhEnv(t)
		dotDir := filepath.Join(filepath.Dir(ghDir), "dotfiles")
		os.MkdirAll(dotDir, 0o700)
		targetFile := filepath.Join(dotDir, "gh.yml")
		os.WriteFile(targetFile, []byte("editor: vim\n"), 0o600)
		os.Symlink(targetFile, ghPath)
		r := &Router{SavedPath: saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		stopAt(t, "before-rename")
		crashed := func() (hit bool) {
			defer func() {
				if v := recover(); v != nil {
					if _, ok := v.(stopped); !ok {
						panic(v)
					}
					hit = true
				}
			}()
			_ = r.Restore()
			return false
		}()
		if !crashed {
			t.Fatal("restore did not reach before-rename")
		}
		ghInterrupt = func(string) {}
		if err := r.Restore(); err != nil {
			t.Fatalf("retry Restore: %v", err)
		}
		if fi, err := os.Lstat(ghPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink not restored after retry: %v", err)
		}
		if got, _ := os.Readlink(ghPath); got != targetFile {
			t.Errorf("restored link target %q, want %q", got, targetFile)
		}
		if ents, _ := os.ReadDir(ghDir); len(ents) != 1 {
			t.Errorf("staged symlink left behind in gh config dir: %v", ents)
		}
	})
}

// Intent (SAF-19, captain's reply): when ~/.config/gh/config.yml is a symbolic link that cannot be safely
// replaced with a copy and restored (dangling, directory target, loop, read-only config directory, non-owned
// symlink, or unreadable target), CheckGh returns GhSymlinkSkipped and Enable skips gh routing with a warning.
func TestGhSymlinkSkippedWhenLinkCannotBeReplacedSafely(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(t *testing.T, ghDir, ghPath string) (verifyUntouched func())
		wantReason string
	}{
		{
			name: "dangling symlink",
			setup: func(t *testing.T, ghDir, ghPath string) func() {
				os.Symlink(filepath.Join(filepath.Dir(ghDir), "missing.yml"), ghPath)
				return func() {
					if fi, err := os.Lstat(ghPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
						t.Errorf("dangling symlink changed: %v", err)
					}
				}
			},
			wantReason: "does not exist",
		},
		{
			name: "target is a directory",
			setup: func(t *testing.T, ghDir, ghPath string) func() {
				dir := filepath.Join(filepath.Dir(ghDir), "a-dir")
				os.MkdirAll(dir, 0o700)
				os.Symlink(dir, ghPath)
				return func() {}
			},
			wantReason: "not a regular file",
		},
		{
			name: "symlink loop",
			setup: func(t *testing.T, ghDir, ghPath string) func() {
				other := filepath.Join(ghDir, "other.yml")
				os.Symlink(other, ghPath)
				os.Symlink(ghPath, other)
				return func() {}
			},
			wantReason: "loops",
		},
		{
			name: "read-only config directory",
			setup: func(t *testing.T, ghDir, ghPath string) func() {
				dot := filepath.Join(filepath.Dir(ghDir), "dotfiles")
				os.MkdirAll(dot, 0o700)
				tf := filepath.Join(dot, "config.yml")
				os.WriteFile(tf, []byte("editor: vim\n"), 0o600)
				os.Symlink(tf, ghPath)
				os.Chmod(ghDir, 0o555)
				t.Cleanup(func() { os.Chmod(ghDir, 0o700) })
				return func() {
					if fi, err := os.Lstat(ghPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
						t.Errorf("symlink in read-only dir changed: %v", err)
					}
				}
			},
			wantReason: "not writable",
		},
		{
			name: "symlink not owned by current user",
			setup: func(t *testing.T, ghDir, ghPath string) func() {
				dot := filepath.Join(filepath.Dir(ghDir), "dotfiles")
				os.MkdirAll(dot, 0o700)
				tf := filepath.Join(dot, "config.yml")
				os.WriteFile(tf, []byte("editor: vim\n"), 0o600)
				os.Symlink(tf, ghPath)
				oldUID := currentUID
				currentUID = func() int { return os.Geteuid() + 1 }
				t.Cleanup(func() { currentUID = oldUID })
				return func() {
					if fi, err := os.Lstat(ghPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
						t.Errorf("unowned symlink changed: %v", err)
					}
				}
			},
			wantReason: "not owned by you",
		},
		{
			name: "unreadable target file",
			setup: func(t *testing.T, ghDir, ghPath string) func() {
				if os.Geteuid() == 0 {
					t.Skip("root can read mode 0000 files")
				}
				dot := filepath.Join(filepath.Dir(ghDir), "dotfiles")
				os.MkdirAll(dot, 0o700)
				tf := filepath.Join(dot, "config.yml")
				os.WriteFile(tf, []byte("editor: vim\n"), 0o000)
				os.Chmod(tf, 0o000)
				t.Cleanup(func() { os.Chmod(tf, 0o600) })
				os.Symlink(tf, ghPath)
				return func() {}
			},
			wantReason: "cannot be read",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ghDir, ghPath, saved := newGhEnv(t)
			verify := tc.setup(t, ghDir, ghPath)
			chk := CheckGh()
			if chk.Kind != GhSymlinkSkipped || !strings.Contains(chk.Reason, tc.wantReason) {
				t.Fatalf("CheckGh = %+v, want GhSymlinkSkipped containing %q", chk, tc.wantReason)
			}
			var logs []string
			r := &Router{SavedPath: saved, Log: func(f string, a ...any) { logs = append(logs, fmt.Sprintf(f, a...)) }}
			if err := r.Enable(Options{Gh: true}, target); err != nil {
				t.Fatalf("Enable failed instead of skipping gh routing: %v", err)
			}
			if r.SavedGh() {
				t.Error("SavedGh() = true though gh routing was skipped")
			}
			if !strings.Contains(strings.Join(logs, "\n"), "skipping gh routing") {
				t.Errorf("no warning logged when skipping gh routing: %v", logs)
			}
			if err := r.Restore(); err != nil {
				t.Fatalf("Restore: %v", err)
			}
			verify()
		})
	}
}

// Intent (SAF-19, captain's reply): once Enable replaced a symbolic link with a temporary copy, Restore refuses
// if a foreign symbolic link was placed there, preserves a same-bytes replacement file without overwriting it
// with a symlink, leaves a deleted file gone, and succeeds if the original symlink is already back in place.
func TestGhSymlinkRestoreRefusesForeignSymlinkOrChangedCopy(t *testing.T) {
	setupLink := func(t *testing.T) (ghPath, targetFile string, r *Router) {
		ghDir, ghPath, saved := newGhEnv(t)
		dot := filepath.Join(filepath.Dir(ghDir), "dotfiles")
		os.MkdirAll(dot, 0o700)
		targetFile = filepath.Join(dot, "gh.yml")
		os.WriteFile(targetFile, []byte("editor: vim\n"), 0o600)
		os.Symlink(targetFile, ghPath)
		r = &Router{SavedPath: saved}
		if err := r.Enable(Options{Gh: true}, target); err != nil {
			t.Fatal(err)
		}
		return ghPath, targetFile, r
	}

	t.Run("foreign symlink put at config path is refused", func(t *testing.T) {
		ghPath, _, r := setupLink(t)
		other := filepath.Join(t.TempDir(), "other.yml")
		os.WriteFile(other, []byte("precious: yes\n"), 0o600)
		os.Remove(ghPath)
		os.Symlink(other, ghPath)
		if err := r.Restore(); err == nil || !r.Active() {
			t.Fatalf("restore overwrote a foreign symlink: err=%v active=%v", err, r.Active())
		}
		if lt, _ := os.Readlink(ghPath); lt != other {
			t.Errorf("foreign symlink target changed: %q", lt)
		}
		if b, _ := os.ReadFile(other); string(b) != "precious: yes\n" {
			t.Errorf("foreign symlink target modified: %q", b)
		}
	})

	t.Run("same-bytes replacement file is not overwritten with symlink", func(t *testing.T) {
		ghPath, _, r := setupLink(t)
		b, _ := os.ReadFile(ghPath)
		tmp := ghPath + ".other"
		os.WriteFile(tmp, b, 0o600)
		os.Rename(tmp, ghPath) // new inode, identical bytes
		if err := r.Restore(); err != nil {
			t.Fatalf("restore failed: %v", err)
		}
		if fi, err := os.Lstat(ghPath); err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("replacement file was overwritten with symlink: %v", err)
		}
		if got, _ := os.ReadFile(ghPath); string(got) != "editor: vim\n" {
			t.Errorf("only http_unix_socket should be removed: got %q", got)
		}
	})

	t.Run("copy deleted during session is left gone", func(t *testing.T) {
		ghPath, _, r := setupLink(t)
		os.Remove(ghPath)
		if err := r.Restore(); err != nil {
			t.Fatalf("restore failed when copy was deleted: %v", err)
		}
		if _, err := os.Lstat(ghPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("restore recreated deleted file: %v", err)
		}
	})

	t.Run("original symlink already put back manually succeeds", func(t *testing.T) {
		ghPath, targetFile, r := setupLink(t)
		os.Remove(ghPath)
		os.Symlink(targetFile, ghPath)
		if err := r.Restore(); err != nil {
			t.Fatalf("restore failed with original symlink already back: %v", err)
		}
		if lt, _ := os.Readlink(ghPath); lt != targetFile {
			t.Errorf("symlink target changed: %q", lt)
		}
	})
}

// Intent (SAF-19, captain's reply): real gh reads the updated socket from the temporary copy even when the
// original symlink points to a read-only file, leaves the target untouched, and sees the original setting again
// once Restore puts the original symlink back.
func TestGhSymlinkWorksWithRealGh(t *testing.T) {
	ghDir, ghPath, saved := newGhEnv(t)
	realGh(t)
	store := filepath.Join(filepath.Dir(ghDir), "nix-store")
	os.MkdirAll(store, 0o700)
	targetFile := filepath.Join(store, "gh-custom.yml")
	const orig = "version: 1\neditor: vim\n"
	os.WriteFile(targetFile, []byte(orig), 0o444)
	os.Chmod(targetFile, 0o444)
	os.Chmod(store, 0o555)
	t.Cleanup(func() { os.Chmod(store, 0o700); os.Chmod(targetFile, 0o600) })
	os.Symlink(targetFile, ghPath)

	r := &Router{SavedPath: saved}
	if err := r.Enable(Options{Gh: true}, target); err != nil {
		t.Fatalf("Enable with real gh: %v", err)
	}
	if fi, err := os.Lstat(ghPath); err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("expected temporary regular-file copy during session: %v %v", fi, err)
	}
	out, err := runGh(ghDir, "config", "get", "http_unix_socket")
	if err != nil || strings.TrimSpace(out) != target.GhSocket {
		t.Fatalf("real gh read %q (%v), want %q", strings.TrimSpace(out), err, target.GhSocket)
	}
	if err := r.Restore(); err != nil {
		t.Fatalf("Restore with real gh: %v", err)
	}
	if fi, err := os.Lstat(ghPath); err != nil || fi.Mode()&os.ModeSymlink == 0 {
		t.Fatalf("original symlink not restored: %v", err)
	}
	if got, _ := os.Readlink(ghPath); got != targetFile {
		t.Errorf("restored link target %q, want %q", got, targetFile)
	}
	if b, _ := os.ReadFile(targetFile); string(b) != orig {
		t.Errorf("read-only target changed: %q", b)
	}
	if out, err := runGh(ghDir, "config", "get", "http_unix_socket"); err != nil || strings.TrimSpace(out) != "" {
		t.Errorf("real gh after restore: %q (%v)", strings.TrimSpace(out), err)
	}
}
