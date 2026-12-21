package cli

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/alexg0/satmux-flight/internal/phone"
)

const macCoreRel = "Contents/Helpers/Hiddify Core.app/Contents/MacOS/Hiddify"

// These tests run the built program against the real Hiddify core and a real sing-box server on this computer,
// with the fake flyctl standing in for Fly. They run only where both are named:
//
//	SATMUX_E2E_SINGBOX=/path/to/sing-box  SATMUX_E2E_HIDDIFY_APP=/path/to/Hiddify.app  go test ./internal/cli -run E2EHiddify -v
//
// Intent (task goal): the e2e is against a local sing-box with the real Hiddify core.

type e2e struct {
	t       *testing.T
	bin     string
	env     []string
	home    string
	target  string
	httpP   int
	sbLog   string
	hiddify string
}

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func newE2E(t *testing.T) *e2e {
	singbox, app := os.Getenv("SATMUX_E2E_SINGBOX"), os.Getenv("SATMUX_E2E_HIDDIFY_APP")
	if singbox == "" || app == "" {
		t.Skip("set SATMUX_E2E_SINGBOX and SATMUX_E2E_HIDDIFY_APP to run against the real Hiddify core")
	}
	for _, p := range []int{8444, 17078, 16756} {
		l, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil {
			t.Skipf("port %d is busy here (is the Hiddify app running?): %v", p, err)
		}
		l.Close()
	}
	x := &e2e{t: t, hiddify: app, httpP: freePort(t)}
	work := t.TempDir()
	x.home = filepath.Join(work, "home")
	os.MkdirAll(filepath.Join(x.home, ".config", "satmux-flight"), 0o700)
	x.bin = filepath.Join(work, "satmux-flight")
	if out, err := exec.Command("go", "build", "-o", x.bin, "../../cmd/satmux-flight").CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	// The fake flyctl, the stand-in for the Hiddify app's link handler, and the server's key.
	bindir := filepath.Join(work, "bin")
	os.MkdirAll(bindir, 0o755)
	abs, _ := filepath.Abs("../fly/testdata/fakefly.sh")
	os.Symlink(abs, filepath.Join(bindir, "fly"))
	key, _, err := phone.LoadOrCreate(filepath.Join(x.home, ".config", "satmux-flight", "phone-key"))
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := phone.ServerConfig(key)
	cfgPath := filepath.Join(work, "server.json")
	os.WriteFile(cfgPath, bytes.Replace(cfg, []byte(`"level":"warn"`), []byte(`"level":"info"`), 1), 0o600)
	x.sbLog = filepath.Join(work, "server.log")
	lf, _ := os.Create(x.sbLog)
	srv := exec.Command(singbox, "run", "-c", cfgPath)
	srv.Stdout, srv.Stderr = lf, lf
	if err := srv.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { srv.Process.Kill(); srv.Wait(); lf.Close() })
	for i := 0; i < 50; i++ {
		if c, err := net.Dial("tcp", "127.0.0.1:8444"); err == nil {
			c.Close()
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "page through the node") }))
	t.Cleanup(ts.Close)
	x.target = ts.URL
	x.env = append(os.Environ(),
		"HOME="+x.home, "XDG_CONFIG_HOME=", "XDG_STATE_HOME=", "SATMUX_FLIGHT_CONFIG=", "SATMUX_FLIGHT_STATE=", "GH_CONFIG_DIR=",
		"PATH="+bindir+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_DIR="+filepath.Join(work, "fake"), "FAKE_WHOAMI=ok", "FAKE_PHONE_STATE=started", "FAKE_IPV4=127.0.0.1",
		"SATMUX_FLY_REGION=lhr", fmt.Sprintf("SATMUX_HTTP_PORT=%d", x.httpP), "SATMUX_CLIENT=hiddify", "SATMUX_HIDDIFY_PATH="+app,
		"SATMUX_FLIGHT_TEST_URL="+x.target)
	t.Cleanup(func() { x.cmd("off", "--now").Run() })
	return x
}

func (x *e2e) cmd(args ...string) *exec.Cmd {
	c := exec.Command(x.bin, args...)
	c.Env = x.env
	return c
}

func (x *e2e) run(args ...string) (string, int) {
	var o, e bytes.Buffer
	c := x.cmd(args...)
	c.Stdout, c.Stderr = &o, &e
	err := c.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		x.t.Fatal(err)
	}
	return o.String() + e.String(), code
}

func (x *e2e) fetchVia(port int) (string, error) {
	px, _ := url.Parse(fmt.Sprintf("http://127.0.0.1:%d", port))
	hc := &http.Client{Timeout: 20 * time.Second, Transport: &http.Transport{Proxy: http.ProxyURL(px), DisableKeepAlives: true}}
	r, err := hc.Get(x.target)
	if err != nil {
		return "", err
	}
	defer r.Body.Close()
	b, _ := io.ReadAll(r.Body)
	return string(b), nil
}

func (x *e2e) apps() string {
	b, _ := os.ReadFile(filepath.Join(x.env2("FAKE_DIR"), "apps"))
	return strings.TrimSpace(string(b))
}

func (x *e2e) env2(k string) string {
	v := ""
	for _, e := range x.env { // the last one wins, as it does for the program
		if strings.HasPrefix(e, k+"=") {
			v = strings.TrimPrefix(e, k+"=")
		}
	}
	return v
}

func (x *e2e) serverLog() string { b, _ := os.ReadFile(x.sbLog); return string(b) }

// Core mode: up starts Hiddify's own core in place of the satmux client, the test fetch goes through it to the
// local sing-box, the folder it works in is private, and off stops it and removes the folder.
func TestE2EHiddifyCoreMode(t *testing.T) {
	x := newE2E(t)
	x.env = append(x.env, "SATMUX_HIDDIFY_MODE=core")
	out, code := x.run("up", "--no-route", "30m")
	if code != 0 {
		t.Fatalf("up exit %d\n%s", code, out)
	}
	t.Logf("up:\n%s", out)
	body, err := x.fetchVia(x.httpP)
	if err != nil || body != "page through the node" {
		t.Fatalf("fetch through Hiddify's core: %q %v", body, err)
	}
	if !strings.Contains(x.serverLog(), "multiplex") {
		t.Errorf("the server saw no multiplexed connection:\n%s", x.serverLog())
	}
	dir := filepath.Join(x.home, ".local", "state", "satmux-flight", "hiddify")
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if fi, e := d.Info(); e == nil && fi.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is readable by others (%v)", p, fi.Mode().Perm())
		}
		return nil
	})
	st, _ := x.run("status")
	for _, want := range []string{"hiddify (core mode)", "Hiddify 5.9.15", "server port 127.0.0.1:8444 answers"} {
		if !strings.Contains(st, want) {
			t.Errorf("status lacks %q:\n%s", want, st)
		}
	}
	if app := x.apps(); app == "" {
		t.Error("the fake Fly holds no app after up")
	}
	if out, code := x.run("off", "--now"); code != 0 {
		t.Fatalf("off exit %d\n%s", code, out)
	}
	if _, err := x.fetchVia(x.httpP); err == nil {
		t.Error("Hiddify's core still answers after off")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("the folder holding the profile and the core's configuration remains after off")
	}
	if x.apps() != "" {
		t.Errorf("the node was not ended: %q", x.apps())
	}
}

// App mode: up serves the profile once at a 127.0.0.1 link handed to the app; a stand-in for the Hiddify app
// fetches it and runs the real core as its "connection"; up waits for that connection to reach port 8444 and
// then fetches a page. off then waits while the connection lasts and ends the node only after it is gone.
func TestE2EHiddifyAppMode(t *testing.T) {
	x := newE2E(t)
	x.env = append(x.env, "SATMUX_HIDDIFY_MODE=app")
	work := t.TempDir()
	// The stand-in for `open -a Hiddify.app <link>`: reads the link, fetches the profile and runs the core.
	app := filepath.Join(work, "Hiddify.app")
	os.MkdirAll(filepath.Join(app, "Contents"), 0o755)
	core := filepath.Join(x.hiddify, macCoreRel)
	proxyPort := freePort(t)
	pidFile := filepath.Join(work, "app.pid")
	open := fmt.Sprintf(`#!/bin/bash
link="${@: -1}"
case "$link" in hiddify://install-config*) ;; *) echo "unexpected link $link" >&2; exit 1;; esac
u="${link#*url=}"; u="${u%%%%#*}"
u=$(python3 -I -c 'import sys,urllib.parse;print(urllib.parse.unquote(sys.argv[1]))' "$u")
mkdir -p %[1]s/app && cd %[1]s/app
curl -fsS "$u" -o profile.json || exit 1
curl -fsS "$u" -o /dev/null && { echo "the profile was served twice" >&2; exit 1; }
nohup %[2]q run -c profile.json --in-proxy-port %[3]d >core.log 2>&1 &
echo $! > %[4]s
for i in $(seq 1 50); do curl -s -o /dev/null -x http://127.0.0.1:%[3]d %[5]s && break; sleep 0.2; done
`, work, core, proxyPort, pidFile, x.target)
	os.WriteFile(filepath.Join(filepath.Dir(x.env2("FAKE_DIR")), "bin", "open"), []byte(open), 0o755)
	out, code := x.run("up", "30m")
	if code != 0 {
		t.Fatalf("up exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "Hiddify is connected through the node") {
		t.Errorf("up did not report the connection:\n%s", out)
	}
	if !strings.Contains(x.serverLog(), "multiplex") {
		t.Errorf("the server saw no multiplexed connection:\n%s", x.serverLog())
	}
	// off asks for Disconnect and keeps the node while the connection lasts.
	offOut := &bytes.Buffer{}
	off := x.cmd("off", "--now")
	off.Stdout, off.Stderr = offOut, offOut
	if err := off.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- off.Wait() }()
	deadline := time.Now().Add(40 * time.Second)
	for !strings.Contains(offOut.String(), "press Disconnect") && time.Now().Before(deadline) {
		time.Sleep(200 * time.Millisecond)
	}
	if !strings.Contains(offOut.String(), "press Disconnect") {
		t.Fatalf("off never asked for Disconnect:\n%s", offOut)
	}
	if x.apps() == "" {
		t.Fatal("the node was ended while Hiddify was still connected")
	}
	select {
	case err := <-done:
		t.Fatalf("off finished while connected: %v\n%s", err, offOut)
	default:
	}
	// "Press Disconnect": the stand-in's connection ends.
	b, _ := os.ReadFile(pidFile)
	var pid int
	fmt.Sscan(strings.TrimSpace(string(b)), &pid)
	syscall.Kill(pid, syscall.SIGTERM)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("off after Disconnect: %v\n%s", err, offOut)
		}
	case <-time.After(90 * time.Second):
		off.Process.Kill()
		t.Fatalf("off did not finish after Disconnect:\n%s", offOut)
	}
	if x.apps() != "" {
		t.Errorf("the node was not ended after the connections ended: %q", x.apps())
	}
}

// Core mode with routing on, against stand-ins for networksetup, git's config and gh's config (this test never
// touches the real settings of the computer it runs on): the system proxies, git and gh point at Hiddify's core,
// gh's socket is served in front of the core's port and carries a request through the node, and off restores
// every setting.
func TestE2EHiddifyCoreModeRoutes(t *testing.T) {
	if _, err := exec.LookPath("lsof"); err != nil {
		t.Skip("lsof is needed to route")
	}
	x := newE2E(t)
	ns, ghDir := t.TempDir(), t.TempDir()
	stubs, _ := filepath.Abs("../route/testdata/bin")
	os.WriteFile(filepath.Join(ns, "services"), []byte("Wi-Fi\n"), 0o600)
	gitCfg := filepath.Join(t.TempDir(), "gitconfig")
	x.env = append(x.env, "SATMUX_HIDDIFY_MODE=core", "FAKE_NS="+ns, "GH_CONFIG_DIR="+ghDir, "GIT_CONFIG_GLOBAL="+gitCfg,
		"PATH="+stubs+string(os.PathListSeparator)+x.env2("PATH"))
	if out, code := x.run("up", "30m"); code != 0 {
		t.Fatalf("up exit %d\n%s", code, out)
	}
	if runtime.GOOS == "darwin" {
		got, _ := os.ReadFile(filepath.Join(ns, "Wi_Fi.web"))
		if want := fmt.Sprintf("Yes|127.0.0.1|%d", x.httpP); strings.TrimSpace(string(got)) != want {
			t.Errorf("system web proxy %q, want %q", got, want)
		}
		sock, _ := os.ReadFile(filepath.Join(ns, "Wi_Fi.socks"))
		if want := fmt.Sprintf("Yes|127.0.0.1|%d", x.httpP); strings.TrimSpace(string(sock)) != want {
			t.Errorf("system SOCKS proxy %q: Hiddify's mixed port serves SOCKS5 too, want %q", sock, want)
		}
	}
	cfgYml, _ := os.ReadFile(filepath.Join(ghDir, "config.yml"))
	line := ""
	for _, l := range strings.Split(string(cfgYml), "\n") {
		if strings.HasPrefix(l, "http_unix_socket:") {
			line = strings.TrimSpace(strings.TrimPrefix(l, "http_unix_socket:"))
		}
	}
	if line == "" {
		t.Fatalf("gh was not pointed at a socket:\n%s", cfgYml)
	}
	hc := &http.Client{Timeout: 30 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", line)
	}}}
	if c, err := net.DialTimeout("tcp", "example.com:443", 5*time.Second); err != nil {
		t.Logf("no internet here, so the gh request through the node is not made: %v", err)
	} else {
		c.Close()
		req, _ := http.NewRequest("GET", "http://example.com/", nil)
		resp, err := hc.Do(req)
		if err != nil {
			t.Fatalf("gh socket: %v", err)
		}
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(b), "Example Domain") {
			t.Errorf("gh socket answered %d %.80q; want example.com through Hiddify's core and the node", resp.StatusCode, b)
		}
	}
	if out, code := x.run("off", "--now"); code != 0 {
		t.Fatalf("off exit %d\n%s", code, out)
	}
	if runtime.GOOS == "darwin" {
		got, _ := os.ReadFile(filepath.Join(ns, "Wi_Fi.web"))
		if strings.HasPrefix(strings.TrimSpace(string(got)), "Yes") {
			t.Errorf("the system web proxy is still on after off: %q", got)
		}
	}
	if _, err := os.Stat(line); err == nil {
		t.Error("gh's socket remains after off")
	}
	after, _ := os.ReadFile(filepath.Join(ghDir, "config.yml"))
	if strings.Contains(string(after), x.home) || strings.Contains(string(after), "gh.sock") {
		t.Errorf("gh still points at the socket after off:\n%s", after)
	}
}
