package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/alexg0/satmux-flight/internal/keys"
)

// daemonRig runs the built program against a real relay on this computer through the manual backend, so the
// supervisor, the client it runs and the session record are the real ones.
type daemonRig struct {
	t     *testing.T
	bin   string
	env   []string
	state string
	http  int
	socks int
	url   string
}

func newDaemonRig(t *testing.T) *daemonRig {
	t.Helper()
	work := t.TempDir()
	home := filepath.Join(work, "home")
	os.MkdirAll(filepath.Join(home, ".config", "satmux-flight"), 0o700)
	r := &daemonRig{t: t, bin: filepath.Join(work, "satmux-flight"), state: filepath.Join(home, ".local", "state", "satmux-flight"), http: freePort(t), socks: freePort(t)}
	if out, err := exec.Command("go", "build", "-o", r.bin, "../../cmd/satmux-flight").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	key, _, err := keys.LoadOrCreate(filepath.Join(home, ".config", "satmux-flight", "psk"))
	if err != nil {
		t.Fatal(err)
	}
	keyFile := filepath.Join(work, "relay-key")
	os.WriteFile(keyFile, []byte(key.Encode()), 0o600)
	relayPort := freePort(t)
	relay := exec.Command(r.bin, "relay", "--listen", fmt.Sprintf("127.0.0.1:%d", relayPort), "--key-file", keyFile)
	if err := relay.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { relay.Process.Kill(); relay.Wait() })
	for i := 0; i < 50; i++ {
		if c, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", relayPort)); err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	page := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "page through the relay") }))
	t.Cleanup(page.Close)
	r.url = page.URL
	r.env = append(os.Environ(),
		"HOME="+home, "XDG_CONFIG_HOME=", "XDG_STATE_HOME=", "SATMUX_FLIGHT_CONFIG=", "SATMUX_FLIGHT_STATE=",
		"SATMUX_BACKEND=manual", "SATMUX_MANUAL_HOST=127.0.0.1", fmt.Sprintf("SATMUX_MANUAL_PORT=%d", relayPort),
		fmt.Sprintf("SATMUX_HTTP_PORT=%d", r.http), fmt.Sprintf("SATMUX_SOCKS_PORT=%d", r.socks),
		"SATMUX_FLIGHT_TEST_URL="+page.URL)
	t.Cleanup(func() { r.run("off") })
	return r
}

func (r *daemonRig) run(args ...string) (string, int) {
	var o bytes.Buffer
	c := exec.Command(r.bin, args...)
	c.Env, c.Stdout, c.Stderr = r.env, &o, &o
	err := c.Run()
	if ee, ok := err.(*exec.ExitError); ok {
		return o.String(), ee.ExitCode()
	} else if err != nil {
		r.t.Fatal(err)
	}
	return o.String(), 0
}

func (r *daemonRig) session() *session {
	b, err := os.ReadFile(filepath.Join(r.state, "session.json"))
	if err != nil {
		return nil
	}
	var s session
	if json.Unmarshal(b, &s) != nil {
		return nil
	}
	return &s
}

func (r *daemonRig) fetch() error {
	px, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", r.http))
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(px), DisableKeepAlives: true}}
	resp, err := hc.Get(r.url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if b, _ := io.ReadAll(resp.Body); string(b) != "page through the relay" {
		return fmt.Errorf("unexpected page %q", b)
	}
	return nil
}

func (r *daemonRig) portsClosed() bool {
	for _, p := range []int{r.http, r.socks} {
		if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", p), 500*time.Millisecond); err == nil {
			c.Close()
			return false
		}
	}
	return true
}

// Intent (SAF-36 option 4): the client runs inside the supervisor, one process holding the proxy ports and the
// record of itself in session.json, and `off` ends it, frees the ports and removes the record.
func TestE2EDaemonRunsTheClientItself(t *testing.T) {
	r := newDaemonRig(t)
	if out, code := r.run("up", "--no-route", "30m"); code != 0 {
		t.Fatalf("up: exit %d\n%s", code, out)
	}
	s := r.session()
	if s == nil || s.Daemon == nil || s.Deadline <= time.Now().Unix() || !strings.HasPrefix(s.Client, s.Addr+"|") {
		t.Fatalf("the session record lacks the supervisor, its client or the deadline: %+v", s)
	}
	cmd, err := cmdOf(s.Daemon.PID)
	if err != nil || !strings.Contains(cmd, "_daemon") {
		t.Fatalf("the recorded process %d is not the supervisor: %q %v", s.Daemon.PID, cmd, err)
	}
	if kids, _ := exec.Command("pgrep", "-P", fmt.Sprint(s.Daemon.PID)).Output(); strings.TrimSpace(string(kids)) != "" {
		t.Errorf("the supervisor started another process for the client: %s", kids)
	}
	if err := r.fetch(); err != nil {
		t.Errorf("a fetch through the supervisor's client failed: %v", err)
	}
	for _, name := range []string{"client.pid", "client.child", "client.endpoint", "deadline", "endpoint"} {
		if _, err := os.Stat(filepath.Join(r.state, name)); err == nil {
			t.Errorf("%s exists although the session record holds it", name)
		}
	}
	if out, code := r.run("off"); code != 0 {
		t.Fatalf("off: exit %d\n%s", code, out)
	}
	if pidAlive(s.Daemon.PID) || !r.portsClosed() || r.session() != nil {
		t.Errorf("off left the supervisor running (%v), the ports open (%v) or the record (%v)", pidAlive(s.Daemon.PID), !r.portsClosed(), r.session() != nil)
	}
}

// Intent (SAF-36 option 4): the supervisor turns everything off when the deadline in the session record passes.
func TestE2EDaemonTurnsOffAtTheRecordedDeadline(t *testing.T) {
	r := newDaemonRig(t)
	if out, code := r.run("up", "--no-route", "30m"); code != 0 {
		t.Fatalf("up: exit %d\n%s", code, out)
	}
	s := r.session()
	if s == nil || s.Daemon == nil {
		t.Fatalf("no supervisor recorded: %+v", s)
	}
	s.Deadline = time.Now().Unix() - 1
	if err := writeSession(r.state, s); err != nil {
		t.Fatal(err)
	}
	// The supervisor reads the deadline on its 15 s tick.
	deadline := time.Now().Add(45 * time.Second)
	for time.Now().Before(deadline) && (pidAlive(s.Daemon.PID) || r.session() != nil) {
		time.Sleep(500 * time.Millisecond)
	}
	if pidAlive(s.Daemon.PID) || r.session() != nil || !r.portsClosed() {
		t.Errorf("the supervisor did not turn off at the deadline: alive=%v record=%v portsClosed=%v", pidAlive(s.Daemon.PID), r.session() != nil, r.portsClosed())
	}
}

// Intent (captain's choice, the shell hook: shells, including each command Infinitary runs as zsh -c, follow up
// and off): after the one line `shell-hook` prints goes into ~/.zshenv, a new zsh started while the Mac is routed
// has the proxy variables, a page fetched through them comes through the relay, and the same command after off
// has the shell's own value back. The system proxies go to a stand-in, so the computer's own settings are never
// changed.
func TestE2EUpRoutesNewShellsThroughTheClient(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("up routes this computer only on macOS; elsewhere it prints export lines")
	}
	zsh, err := exec.LookPath("zsh")
	if err != nil {
		t.Skip("zsh is not installed")
	}
	r := newDaemonRig(t)
	stubs, _ := filepath.Abs("../route/testdata/bin")
	ns := t.TempDir()
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
	home := filepath.Dir(filepath.Dir(filepath.Dir(r.state)))
	const corp = "http://corp.example:3128"
	r.env = append(r.env, "PATH="+stubs+string(os.PathListSeparator)+os.Getenv("PATH"), "FAKE_NS="+ns, "FAKE_LD="+t.TempDir(),
		"ZDOTDIR="+home, "SHELL="+zsh, "HTTPS_PROXY="+corp, "SATMUX_FLIGHT_HOOK=", "SATMUX_FLIGHT_PROXY=")

	hook := exec.Command(r.bin, "shell-hook")
	hook.Env = r.env
	line, err := hook.Output()
	if err != nil {
		t.Fatalf("shell-hook: %v", err)
	}
	os.WriteFile(filepath.Join(home, ".zshenv"), line, 0o600)
	shell := func() string {
		c := exec.Command(zsh, "-c", `print -r -- "$HTTPS_PROXY|${ALL_PROXY-unset}"`)
		c.Env = r.env
		out, err := c.Output()
		if err != nil {
			t.Fatalf("zsh: %v", err)
		}
		return strings.TrimSpace(string(out))
	}
	if got := shell(); got != corp+"|unset" {
		t.Fatalf("before up: %q", got)
	}
	out, code := r.run("up", "30m")
	if code != 0 {
		t.Fatalf("up: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "this shell does not load satmux-flight's hook") {
		t.Errorf("up did not say that the shell it ran in goes direct:\n%s", out)
	}
	got := shell()
	if want := fmt.Sprintf("http://127.0.0.1:%d|socks5h://127.0.0.1:%d", r.http, r.socks); got != want {
		t.Fatalf("a new zsh while routed: %q, want %q", got, want)
	}
	httpProxy, _, _ := strings.Cut(got, "|")
	px, _ := url.Parse(httpProxy)
	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(px), DisableKeepAlives: true}}
	if resp, err := hc.Get(r.url); err != nil {
		t.Errorf("a fetch through the shell's proxy: %v", err)
	} else {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if string(b) != "page through the relay" {
			t.Errorf("the shell's proxy answered %q", b)
		}
	}
	if out, code := r.run("off"); code != 0 {
		t.Fatalf("off: exit %d\n%s", code, out)
	}
	if got := shell(); got != corp+"|unset" {
		t.Errorf("a new zsh after off: %q, want the shell's own value back", got)
	}
}
