package backend

import (
	"context"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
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
	if ep.Host != "127.0.0.1" || ep.Port != s.Port || !ep.Created {
		t.Errorf("endpoint %+v (a relay this call started is Created)", ep)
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
	if ep2, err := s.Up(ctx, key); err != nil || ep2.Created {
		t.Fatalf("reusing the running relay: %+v %v (Created must be false)", ep2, err)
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

func TestSSHRefusesDashHostAndMissingHost(t *testing.T) {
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
	if err != nil || ep != (Endpoint{Host: "198.51.100.7", Port: 8443, ID: "demo-1"}) {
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

// Intent (spec): the endpoint line is "ENDPOINT <host> <port> <id>" and is the last line.
func TestParseEndpointFollowsTheContract(t *testing.T) {
	for _, s := range []string{"", "hello", "ENDPOINT h notaport id", "ENDPOINT h 99999 id", "ENDPOINT h 8443", "ENDPOINT h 8443 id\nand then more"} {
		if _, err := ParseEndpoint(s); err == nil {
			t.Errorf("ParseEndpoint(%q) accepted", s)
		}
	}
	if e, err := ParseEndpoint("log\nENDPOINT h 8443 id-1\n"); err != nil || e != (Endpoint{Host: "h", Port: 8443, ID: "id-1"}) {
		t.Errorf("%+v %v", e, err)
	}
	if e, err := ParseEndpoint("ENDPOINT h 8443 id-1 new\n"); err != nil || !e.Created || e.ID != "id-1" {
		t.Errorf("a trailing new marks the node as made by this call: %+v %v", e, err)
	}
	if _, err := ParseEndpoint("ENDPOINT h 8443 id-1 maybe\n"); err == nil {
		t.Error("an unknown fifth word was accepted")
	}
}

// Intent (spec): plugin exit codes 2 to 6 keep their meaning, and the relay key never reaches an error message.
func TestPluginExitCodesAndKeyRedaction(t *testing.T) {
	writePlugin(t, "codes", `
case "$1" in
  check) exit "$CODE" ;;
  up) cat >/dev/null; echo "got key: $(cat /dev/null)" ; echo "bad THE-KEY here" >&2; exit 6 ;;
esac`)
	p := &Plugin{PluginName: "codes"}
	for _, c := range []int{2, 3, 4, 5, 6, 9} {
		t.Setenv("CODE", strconv.Itoa(c))
		want := c
		if c == 9 {
			want = ExitBackend
		}
		if got := CodeOf(p.Check(context.Background())); got != want {
			t.Errorf("plugin exit %d became %d, want %d", c, got, want)
		}
	}
	_, err := p.Up(context.Background(), "THE-KEY")
	if err == nil || strings.Contains(err.Error(), "THE-KEY") || CodeOf(err) != ExitClient {
		t.Errorf("up error must keep code 6 and hide the key: %v", err)
	}
	// Later verbs no longer receive the key, but a plugin may still echo it: the known key is hidden there too.
	writePlugin(t, "echoer", `echo "cleanup saw THE-KEY" >&2; exit 5`)
	e := &Plugin{PluginName: "echoer", Secret: "THE-KEY"}
	if err := e.Destroy(context.Background()); err == nil || strings.Contains(err.Error(), "THE-KEY") {
		t.Errorf("destroy error leaked the key: %v", err)
	}
}

// Intent (spec): the ssh backend only accepts a Linux server; it never copies a binary to anything else.
func TestSSHRejectsNonLinuxServer(t *testing.T) {
	dir := t.TempDir()
	fake := filepath.Join(dir, "ssh")
	os.WriteFile(fake, []byte("#!/bin/sh\necho 'Darwin arm64'\n"), 0o755)
	_, err := (&SSH{Host: "me@mac", SSHBin: fake, Binary: "unused"}).Up(context.Background(), "k")
	if CodeOf(err) != ExitBackend || !strings.Contains(err.Error(), "needs a Linux server") {
		t.Errorf("non-Linux host accepted: %v", err)
	}
}

// Intent: down must not signal a process that is not this relay, even if the pid file names a live pid.
func TestSSHDownIgnoresForeignPid(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FAKE_REMOTE_HOME", home)
	// A live process whose command line mentions "relay" but is not the relay: a loose match would signal it.
	sleeper := exec.Command("sh", "-c", "sleep 30 & wait", "relay")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(-sleeper.Process.Pid, syscall.SIGKILL)
	os.MkdirAll(filepath.Join(home, ".satmux-flight"), 0o700)
	os.WriteFile(filepath.Join(home, ".satmux-flight", "pid"), []byte(strconv.Itoa(sleeper.Process.Pid)+"\n"+startOf(t, sleeper.Process.Pid)+"\n"), 0o600)
	fakessh, _ := filepath.Abs("testdata/fakessh.sh")
	s := &SSH{Host: "me@vps", Dir: ".satmux-flight", SSHBin: fakessh}
	if st, _ := s.Status(context.Background()); !strings.Contains(st, "stopped") {
		t.Errorf("a foreign pid was reported as the relay: %q", st)
	}
	if _, err := s.Down(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(sleeper.Process.Pid, 0); err != nil {
		t.Errorf("down killed a process that is not the relay: %v", err)
	}
}

// Intent (review: process identity): a relay of another folder or port on the same server is not this session's.
func TestSSHDownIgnoresAnotherRelayInstance(t *testing.T) {
	home := t.TempDir()
	realHome, _ := filepath.EvalSymlinks(home) // the same folder as ours, only the port differs
	t.Setenv("FAKE_REMOTE_HOME", home)
	// The same program started elsewhere (another folder and port): matching on "relay --listen" alone would take it for ours.
	sleeper := exec.Command("bash", "-c", `exec -a "$0/.satmux-flight/relay relay --listen :9999" sleep 30`, realHome)
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(-sleeper.Process.Pid, syscall.SIGKILL)
	os.MkdirAll(filepath.Join(home, ".satmux-flight"), 0o700)
	os.WriteFile(filepath.Join(home, ".satmux-flight", "pid"), []byte(strconv.Itoa(sleeper.Process.Pid)+"\n"+startOf(t, sleeper.Process.Pid)+"\n"), 0o600)
	fakessh, _ := filepath.Abs("testdata/fakessh.sh")
	s := &SSH{Host: "me@vps", Dir: ".satmux-flight", SSHBin: fakessh}
	if st, _ := s.Status(context.Background()); !strings.Contains(st, "stopped") {
		t.Errorf("a foreign pid was reported as the relay: %q", st)
	}
	if _, err := s.Down(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Kill(sleeper.Process.Pid, 0); err != nil {
		t.Errorf("down killed a process that is not the relay: %v", err)
	}
}

// startOf reads a process's start time the way the remote script does.
func startOf(t *testing.T, pid int) string {
	t.Helper()
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "lstart=").Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(strings.Fields(string(out)), " ")
}

// Intent (review: process identity): a pid file whose process cannot be identified (no start time recorded)
// is neither signalled nor forgotten, and down reports it so the stop can be retried.
func TestSSHDownKeepsRecordsWhenIdentityIsUnreadable(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FAKE_REMOTE_HOME", home)
	sleeper := exec.Command("sleep", "30")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(-sleeper.Process.Pid, syscall.SIGKILL)
	pidFile := filepath.Join(home, ".satmux-flight", "pid")
	os.MkdirAll(filepath.Dir(pidFile), 0o700)
	os.WriteFile(pidFile, []byte(strconv.Itoa(sleeper.Process.Pid)+"\n"), 0o600)
	fakessh, _ := filepath.Abs("testdata/fakessh.sh")
	s := &SSH{Host: "me@vps", Dir: ".satmux-flight", SSHBin: fakessh}
	if _, err := s.Down(context.Background(), 0); err == nil {
		t.Error("down claimed a stop it could not verify")
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Error("the retry record was deleted")
	}
	if err := syscall.Kill(sleeper.Process.Pid, 0); err != nil {
		t.Errorf("an unidentified process was signalled: %v", err)
	}
}

// Intent (review: process identity): a recorded process that is alive but cannot be inspected (ps fails)
// is not taken for a different or finished one: down fails, keeps the records and signals nothing.
func TestSSHDownKeepsRecordsWhenInspectionFails(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FAKE_REMOTE_HOME", home)
	sleeper := exec.Command("sleep", "30")
	sleeper.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	defer syscall.Kill(-sleeper.Process.Pid, syscall.SIGKILL)
	pidFile := filepath.Join(home, ".satmux-flight", "pid")
	os.MkdirAll(filepath.Dir(pidFile), 0o700)
	os.WriteFile(pidFile, []byte(strconv.Itoa(sleeper.Process.Pid)+"\n"+startOf(t, sleeper.Process.Pid)+"\n"), 0o600)
	broken := t.TempDir()
	os.WriteFile(filepath.Join(broken, "ps"), []byte("#!/bin/sh\nexit 1\n"), 0o700)
	t.Setenv("PATH", broken+string(os.PathListSeparator)+os.Getenv("PATH"))
	fakessh, _ := filepath.Abs("testdata/fakessh.sh")
	s := &SSH{Host: "me@vps", Dir: ".satmux-flight", SSHBin: fakessh}
	if _, err := s.Down(context.Background(), 0); err == nil {
		t.Error("down claimed a stop of a process it could not inspect")
	}
	if _, err := os.Stat(pidFile); err != nil {
		t.Error("the retry record was deleted")
	}
	if err := syscall.Kill(sleeper.Process.Pid, 0); err != nil {
		t.Errorf("an uninspectable process was signalled: %v", err)
	}
}

// Intent (review: process identity): a pid record that exists but cannot be read or interpreted is not
// "nothing started": down fails and keeps every file, where a missing record is a clean no-op.
func TestSSHDownKeepsAnUnreadableOrMalformedPidRecord(t *testing.T) {
	fakessh, _ := filepath.Abs("testdata/fakessh.sh")
	for name, content := range map[string]string{"malformed": "not-a-pid\n", "empty": ""} {
		home := t.TempDir()
		t.Setenv("FAKE_REMOTE_HOME", home)
		pidFile := filepath.Join(home, ".satmux-flight", "pid")
		os.MkdirAll(filepath.Dir(pidFile), 0o700)
		os.WriteFile(pidFile, []byte(content), 0o600)
		s := &SSH{Host: "me@vps", Dir: ".satmux-flight", SSHBin: fakessh}
		if _, err := s.Down(context.Background(), 0); err == nil {
			t.Errorf("%s: down claimed a stop it could not verify", name)
		}
		if _, err := os.Stat(pidFile); err != nil {
			t.Errorf("%s: the record was deleted", name)
		}
	}
	home := t.TempDir()
	t.Setenv("FAKE_REMOTE_HOME", home)
	os.MkdirAll(filepath.Join(home, ".satmux-flight"), 0o700)
	s := &SSH{Host: "me@vps", Dir: ".satmux-flight", SSHBin: fakessh}
	if _, err := s.Down(context.Background(), 0); err != nil {
		t.Errorf("a missing record is nothing to stop, got %v", err)
	}
}

// Intent (review: confirmed acquisition needs a usable process record): when the relay's pid record cannot be
// written, Up fails, does not claim to have made the relay, and does not leave it running unrecorded.
func TestSSHUpFailsWhenTheProcessRecordCannotBeWritten(t *testing.T) {
	home := t.TempDir()
	t.Setenv("FAKE_REMOTE_HOME", home)
	t.Setenv("FAKE_BREAK_PID", "1")
	fakessh, _ := filepath.Abs("testdata/fakessh.sh")
	fakerelay, _ := filepath.Abs("testdata/fakerelay.sh")
	s := &SSH{Host: "me@vps.example.com", Dir: ".satmux-flight", Binary: fakerelay, Port: freePort(t), SSHBin: fakessh}
	ep, err := s.Up(context.Background(), "KEYKEYKEY")
	if err == nil || ep.Created {
		t.Fatalf("up claimed success without a process record: %+v %v", ep, err)
	}
	var be *Error
	if errors.As(err, &be) && be.Acquired {
		t.Errorf("the failed start was marked as a confirmed acquisition: %v", err)
	}
	time.Sleep(500 * time.Millisecond)
	if c, derr := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(s.Port)), time.Second); derr == nil {
		c.Close()
		t.Error("the relay was left running with no record to stop it by")
	}
}
