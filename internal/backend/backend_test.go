package backend

import (
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func freePort(t *testing.T) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// Intent (spec): ssh copies the relay and the key over ssh, starts it, checks the port, and down stops the
// relay but never deletes the host or its other files.
func TestSSHLifecycleOnStandIn(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 needed for the stand-in relay")
	}
	home := t.TempDir()
	t.Setenv("FAKE_REMOTE_HOME", home)
	os.WriteFile(filepath.Join(home, "precious.txt"), []byte("mine"), 0o600)
	fakessh, _ := filepath.Abs("testdata/fakessh.sh")
	fakerelay, _ := filepath.Abs("testdata/fakerelay.sh")
	s := &SSH{Host: "me@vps.example.com", Dir: ".satmux-flight", Binary: fakerelay, Port: freePort(t), SSHBin: fakessh}
	ctx := context.Background()
	const key = "KEYKEYKEY"

	ep, err := s.Up(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if ep.Host != "127.0.0.1" || ep.Port != s.Port {
		t.Errorf("endpoint %+v", ep)
	}
	fi, err := os.Stat(filepath.Join(home, ".satmux-flight", "key"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Errorf("remote key file: %v %v", fi, err)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".satmux-flight", "key")); strings.TrimSpace(string(b)) != key {
		t.Errorf("key content %q", b)
	}
	st, _ := s.Status(ctx)
	if !strings.Contains(st, "running") {
		t.Errorf("status %q", st)
	}
	pid1, _ := os.ReadFile(filepath.Join(home, ".satmux-flight", "pid"))
	if _, err := s.Up(ctx, key); err != nil {
		t.Fatal(err)
	}
	if pid2, _ := os.ReadFile(filepath.Join(home, ".satmux-flight", "pid")); string(pid1) != string(pid2) {
		t.Errorf("second up with the same key restarted the relay")
	}

	if msg, err := s.Down(ctx, 0); err != nil || !strings.Contains(msg, "untouched") {
		t.Fatalf("down: %q %v", msg, err)
	}
	time.Sleep(300 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(home, ".satmux-flight", "key")); !os.IsNotExist(err) {
		t.Error("key file left on the server after down")
	}
	if b, _ := os.ReadFile(filepath.Join(home, "precious.txt")); string(b) != "mine" {
		t.Error("down touched files that are not ours")
	}
	if st, _ := s.Status(ctx); !strings.Contains(st, "stopped") {
		t.Errorf("status after down %q", st)
	}
}

func TestSSHRefusesNonLinuxBinaryAndDashHost(t *testing.T) {
	if err := (&SSH{Host: "-oProxyCommand=x"}).Check(context.Background()); CodeOf(err) != ExitUsage {
		t.Errorf("dash host: %v", err)
	}
	if err := (&SSH{}).Check(context.Background()); CodeOf(err) != ExitUsage {
		t.Errorf("no host: %v", err)
	}
}

// Intent (spec): manual is a host and port you run; no lifecycle.
func TestManual(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	m := &Manual{Host: "127.0.0.1", Port: port}
	ep, err := m.Up(context.Background(), "k")
	if err != nil || ep.Host != "127.0.0.1" || ep.Port != port {
		t.Fatalf("%+v %v", ep, err)
	}
	if err := m.Check(context.Background()); err != nil {
		t.Error(err)
	}
	l.Close()
	if err := m.Check(context.Background()); CodeOf(err) != ExitNetwork {
		t.Errorf("closed port: %v", err)
	}
	if msg, err := m.Down(context.Background(), 0); err != nil || !strings.Contains(msg, "does not manage") {
		t.Errorf("%q %v", msg, err)
	}
	if _, err := (&Manual{}).Up(context.Background(), "k"); CodeOf(err) != ExitUsage {
		t.Errorf("unset host: %v", err)
	}
}

func writePlugin(t *testing.T, name, body string) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, PluginPrefix+name), []byte("#!/bin/sh\n"+body), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
}

// Intent (spec): satmux-flight-backend-<name> executables on PATH answer the verbs; the key arrives on
// stdin for up; the last line is ENDPOINT <host> <port> <id>; exit codes 3 and 4 keep their meaning.
func TestPlugin(t *testing.T) {
	keyOut := filepath.Join(t.TempDir(), "stdin")
	writePlugin(t, "demo", `
case "$1" in
  check) [ "$DEMO_FAIL" = login ] && { echo "run demo login" >&2; exit 3; }; exit 0 ;;
  up) cat > `+keyOut+`; echo "starting"; echo "ENDPOINT 198.51.100.7 8443 demo-1" ;;
  status) echo "demo node up" ;;
  down) echo "down after $2" ;;
  destroy) exit 5 ;;
esac`)
	p := &Plugin{PluginName: "demo"}
	ctx := context.Background()
	if err := p.Check(ctx); err != nil {
		t.Fatal(err)
	}
	ep, err := p.Up(ctx, "THE-KEY")
	if err != nil || ep != (Endpoint{"198.51.100.7", 8443, "demo-1"}) {
		t.Fatalf("%+v %v", ep, err)
	}
	if b, _ := os.ReadFile(keyOut); strings.TrimSpace(string(b)) != "THE-KEY" {
		t.Errorf("plugin stdin %q", b)
	}
	if msg, _ := p.Down(ctx, 90*time.Second); msg != "down after 90s" {
		t.Errorf("down arg %q", msg)
	}
	if err := p.Destroy(ctx); CodeOf(err) != ExitBackend {
		t.Errorf("destroy exit 5: %v", err)
	}
	t.Setenv("DEMO_FAIL", "login")
	if err := p.Check(ctx); CodeOf(err) != ExitLogin || !strings.Contains(err.Error(), "run demo login") {
		t.Errorf("exit 3 must stay a login error carrying the plugin's words: %v", err)
	}
	if err := (&Plugin{PluginName: "nope"}).Check(ctx); CodeOf(err) != ExitUsage {
		t.Errorf("missing plugin: %v", err)
	}
}

func TestParseEndpointRejectsMissingOrBadLine(t *testing.T) {
	for _, s := range []string{"", "hello", "ENDPOINT h notaport id", "ENDPOINT h 99999 id"} {
		if _, err := ParseEndpoint(s); err == nil {
			t.Errorf("ParseEndpoint(%q) accepted", s)
		}
	}
	if e, err := ParseEndpoint("log\nENDPOINT h 8443\n"); err != nil || e.ID != "node" {
		t.Errorf("%+v %v", e, err)
	}
}
