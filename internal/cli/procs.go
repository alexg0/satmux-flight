package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/alexg0/satmux-flight/internal/client"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/route"
)

func stPath(cfg *config.Config, name string) string { return filepath.Join(cfg.Paths.State, name) }

// A pid file holds "pid<TAB>start time". The start time is what tells this process from a later one that was
// given the same number, so every lookup and every signal checks it as well as the command line.
func readProc(path string) (pid int, start string) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, ""
	}
	p, s, _ := strings.Cut(strings.TrimSpace(string(b)), "\t")
	n, _ := strconv.Atoi(strings.TrimSpace(p))
	return n, strings.TrimSpace(s)
}

func readPID(path string) int { p, _ := readProc(path); return p }

func procStart(pid int) string {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "lstart=").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// writePIDFile records the pid with its start time. Without a start time the process could never be told
// apart from a later one that reuses the number, so that is an error.
func writePIDFile(path string, pid int) error {
	start := procStart(pid)
	if start == "" {
		return fmt.Errorf("cannot read the start time of process %d", pid)
	}
	return os.WriteFile(path, []byte(strconv.Itoa(pid)+"\t"+start+"\n"), 0o600)
}

// procOwned returns the pid in a pid file when that process is alive, has every marker in its command line and
// started at the recorded time. A record without a start time proves nothing and returns 0.
func procOwned(path string, markers ...string) int {
	pid, start := readProc(path)
	if start == "" || !pidIs(pid, markers...) || procStart(pid) != start {
		return 0
	}
	return pid
}

// pidAlive is true for a running process. A zombie (dead, but not yet collected by its parent) answers
// signal 0 and must not count as running.
func pidAlive(pid int) bool {
	if pid <= 0 || syscall.Kill(pid, 0) != nil {
		return false
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "stat=").Output()
	return err == nil && !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// pidIs is true only for a live process whose command line holds every marker. A pid file can outlive its process,
// and the number may since belong to an unrelated program that must never be signaled or trusted.
func pidIs(pid int, markers ...string) bool {
	if !pidAlive(pid) {
		return false
	}
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err != nil {
		return false
	}
	for _, m := range markers {
		if !strings.Contains(string(out), m) {
			return false
		}
	}
	return true
}

// daemonPID is the supervisor's pid, or 0 when none is running.
func daemonPID(cfg *config.Config) int { return daemonPIDAt(cfg, httpAddr(cfg)) }

// daemonPIDAt looks for the supervisor listening on http. The listener address is part of the identity:
// another instance of this program on other ports is not this session's supervisor.
func daemonPIDAt(cfg *config.Config, http string) int {
	return procOwned(stPath(cfg, "client.pid"), "_daemon", "--http "+http)
}

// session is what `up` started, kept so `off`, `status` and the supervisor act on the target that was really
// used, whatever the config or flags say later.
type session struct {
	Pins   map[string]string `json:"pins"`
	Addr   string            `json:"addr,omitempty"`
	ID     string            `json:"id,omitempty"`
	Routed bool              `json:"routed"` // `up` was allowed to change this Mac's settings
}

// pinKeys are the settings that decide which node a session lives on and how its client listens.
var pinKeys = []string{"backend", "port", "ssh.host", "ssh.dir", "ssh.binary", "manual.host", "manual.port",
	"fly.org", "fly.image", "fly.memory_mb", "http_port", "socks_port", "carriers"}

// targetKeys are the pins that name the node itself; two sessions with different values here are different nodes.
var targetKeys = []string{"backend", "port", "ssh.host", "ssh.dir", "manual.host", "manual.port"}

func sessionPath(state string) string { return filepath.Join(state, "session.json") }

func readSession(state string) *session {
	b, err := os.ReadFile(sessionPath(state))
	if err != nil {
		return nil
	}
	var s session
	if json.Unmarshal(b, &s) != nil || s.Pins == nil {
		return nil
	}
	return &s
}

func writeSession(state string, s *session) error {
	if err := os.MkdirAll(state, 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := sessionPath(state) + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, sessionPath(state))
}

// routedByUs is true when a recorded session was allowed to change this Mac's settings. A proxy on this
// tool's port with no such session was set by something else and is reported, never changed.
func routedByUs(cfg *config.Config) bool {
	s := readSession(cfg.Paths.State)
	return s != nil && s.Routed
}

func pinsOf(cfg *config.Config) map[string]string {
	m := map[string]string{}
	for _, k := range pinKeys {
		m[k] = cfg.Get(k)
	}
	return m
}

func sameTarget(a, b map[string]string) bool {
	for _, k := range targetKeys {
		if a[k] != b[k] {
			return false
		}
	}
	return true
}

// lockState takes the state folder's lock, so up, off and the deadline watcher never interleave.
func lockState(cfg *config.Config) (func(), error) {
	if err := os.MkdirAll(cfg.Paths.State, 0o700); err != nil {
		return nil, err
	}
	fh, err := os.OpenFile(stPath(cfg, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(fh.Fd()), syscall.LOCK_EX); err != nil {
		fh.Close()
		return nil, err
	}
	return func() { _ = syscall.Flock(int(fh.Fd()), syscall.LOCK_UN); fh.Close() }, nil
}

// spawn starts this executable detached from the terminal, with output appended to a log in the state folder.
func (a *App) spawn(cfg *config.Config, logName string, args ...string) (int, error) {
	if err := os.MkdirAll(cfg.Paths.State, 0o700); err != nil {
		return 0, err
	}
	lf, err := os.OpenFile(stPath(cfg, logName), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return 0, err
	}
	defer lf.Close()
	devnull, _ := os.Open(os.DevNull)
	defer devnull.Close()
	cmd := exec.Command(a.Self, append(a.globalArgs(), args...)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, lf, lf
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	// Collect the child's exit if it dies while this process is still running (a failed `up` stops it before
	// returning); otherwise it would linger as a zombie that still answers signal 0.
	go func() { _ = cmd.Wait() }()
	return pid, nil
}

func (a *App) globalArgs() []string {
	var g []string
	if a.Globals.Backend != "" {
		g = append(g, "--backend", a.Globals.Backend)
	}
	if a.Globals.Region != "" {
		g = append(g, "--region", a.Globals.Region)
	}
	return g
}

// spawnReaper starts the delayed-delete process unless one is already running.
func (a *App) spawnReaper(cfg *config.Config) error {
	if procOwned(stPath(cfg, "reaper.pid"), "_reap") != 0 {
		return nil
	}
	pid, err := a.spawn(cfg, "events.log", "_reap")
	if err != nil {
		return err
	}
	return writePIDFile(stPath(cfg, "reaper.pid"), pid)
}

// stopDaemon asks the supervisor to stop (it stops the client too) and waits up to 5 s, then kills it. It
// reports a supervisor that is still running afterwards, so `off` never claims a stop that failed.
//
// A supervisor blocked on the state lock (an auto-off racing a manual off) cannot stop its child, so the
// child's own pid file is followed too, after the supervisor is gone and can no longer restart it.
func stopDaemon(cfg *config.Config) error {
	daemon := []string{"_daemon", "--http " + httpAddr(cfg)}
	child := []string{"_client", "--http " + httpAddr(cfg)}
	for _, t := range []struct {
		file    string
		markers []string
	}{{"client.pid", daemon}, {"client.child", child}} {
		path := stPath(cfg, t.file)
		if pid := procOwned(path, t.markers...); pid != 0 {
			_, start := readProc(path)
			if err := stopPID(pid, start, t.markers...); err != nil {
				return err
			}
		} else if pid, start := readProc(path); start == "" && pidIs(pid, t.markers...) {
			// Alive, with this tool's command line, but no recorded start time: it cannot be told apart from
			// another instance, so it is neither signalled nor forgotten.
			return fmt.Errorf("process %d looks like this session's %s but its identity was not recorded; stop it yourself, then run off again", pid, t.markers[0])
		}
	}
	_ = os.Remove(stPath(cfg, "client.pid"))
	_ = os.Remove(stPath(cfg, "client.child"))
	return nil
}

// stopPID signals a process this tool started and waits for it to end. Its identity (command line and start
// time) is checked before the first signal and again before the forced kill, because the number may have been
// reused while the polite signal was pending.
func stopPID(pid int, start string, markers ...string) error {
	same := func() bool { return start != "" && pidIs(pid, markers...) && procStart(pid) == start }
	if !same() {
		return nil // already gone, or no longer the process that was recorded
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 25 && pidAlive(pid); i++ {
		time.Sleep(200 * time.Millisecond)
	}
	if same() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		time.Sleep(500 * time.Millisecond)
	}
	if same() {
		return fmt.Errorf("process %d did not stop", pid)
	}
	return nil
}

// listeners returns the pids that listen on addr, and whether the system could say (lsof exists).
func listeners(addr string) ([]int, bool) {
	if _, err := exec.LookPath("lsof"); err != nil {
		return nil, false
	}
	out, _ := exec.Command("lsof", "-nP", "-a", "-iTCP@"+addr, "-sTCP:LISTEN", "-t").Output() // exit 1 means none
	var pids []int
	for _, f := range strings.Fields(string(out)) {
		if n, err := strconv.Atoi(f); err == nil {
			pids = append(pids, n)
		}
	}
	return pids, true
}

// clientOwnsListeners is true when the supervisor's own client process listens on both proxy ports, so a
// status answer or a fetch cannot come from another program that holds them. known is false where lsof is
// missing; callers then rely on the other checks.
func clientOwnsListeners(cfg *config.Config) (owns, known bool) {
	child := procOwned(stPath(cfg, "client.child"), "_client", "--http "+httpAddr(cfg))
	for _, addr := range []string{httpAddr(cfg), socksAddr(cfg)} {
		pids, ok := listeners(addr)
		if !ok {
			return false, false
		}
		if child == 0 || !contains(pids, child) {
			return false, true
		}
	}
	return true, true
}

// ownedStatus is fetchStatus for a decision that trusts the answer: it fails unless the answering client is
// this session's own child (confirmed by its listeners, or by the recorded child process where the system
// cannot list listeners).
func ownedStatus(cfg *config.Config) (client.Status, error) {
	st, err := fetchStatus(cfg)
	if err != nil {
		return st, err
	}
	owns, known := clientOwnsListeners(cfg)
	if known && !owns {
		return client.Status{}, fmt.Errorf("something answers on %s but this session's client does not hold the proxy ports", httpAddr(cfg))
	}
	if !known && procOwned(stPath(cfg, "client.child"), "_client", "--http "+httpAddr(cfg)) == 0 {
		return client.Status{}, fmt.Errorf("an answer on %s cannot be tied to this session's client", httpAddr(cfg))
	}
	return st, nil
}

func contains(l []int, n int) bool {
	for _, x := range l {
		if x == n {
			return true
		}
	}
	return false
}

func httpAddr(cfg *config.Config) string  { return fmt.Sprintf("127.0.0.1:%d", cfg.Int("http_port")) }
func socksAddr(cfg *config.Config) string { return fmt.Sprintf("127.0.0.1:%d", cfg.Int("socks_port")) }

// ghSockPath lives under /tmp, not the state folder: a unix socket path is limited to about 100 bytes, which a
// long home folder name exceeds.
func ghSockPath() string {
	return filepath.Join("/tmp", fmt.Sprintf("satmux-flight-%d", os.Getuid()), "gh.sock")
}

// fetchStatus reads the running client's status.
func fetchStatus(cfg *config.Config) (client.Status, error) {
	var s client.Status
	hc := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{Proxy: nil}}
	resp, err := hc.Get("http://" + httpAddr(cfg) + client.PathStatus)
	if err != nil {
		return s, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return s, fmt.Errorf("status answered %s: something else is using port %d", resp.Status, cfg.Int("http_port"))
	}
	return s, json.NewDecoder(resp.Body).Decode(&s)
}

func router(cfg *config.Config, a *App) *route.Router {
	return &route.Router{SavedPath: stPath(cfg, "saved-settings.json"), Log: func(f string, v ...any) { a.say(cfg, f, v...) }}
}

// isTTY is true only for a real terminal: /dev/null is a character device too, so the file mode is no test.
func isTTY(f *os.File) bool { return term.IsTerminal(int(f.Fd())) }
