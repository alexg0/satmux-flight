package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alexg0/satmux-flight/internal/fly"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/alexg0/satmux-flight/internal/client"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/hiddify"
	"github.com/alexg0/satmux-flight/internal/route"
)

func stPath(cfg *config.Config, name string) string { return filepath.Join(cfg.Paths.State, name) }

// A pid file holds "pid<TAB>start time". The start time is what tells this process from a later one that was
// given the same number, so every lookup and every signal checks it as well as the command line.
func readProc(path string) (pid int, start string) {
	pid, start, err := readProcStrict(path)
	if err != nil {
		return 0, ""
	}
	return pid, start
}

// readProcStrict separates a record that does not exist (nothing was started) from one that exists but cannot
// be read or understood: the second may belong to a live process, so callers keep it and report it.
func readProcStrict(path string) (pid int, start string, err error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0, "", nil
	}
	if err != nil {
		return 0, "", fmt.Errorf("cannot read %s: %v; it was left in place", path, err)
	}
	p, s, _ := strings.Cut(strings.TrimSpace(string(b)), "\t")
	n, aerr := strconv.Atoi(strings.TrimSpace(p))
	if aerr != nil || n <= 0 {
		return 0, "", fmt.Errorf("%s does not hold a process id; it was left in place", path)
	}
	return n, strings.TrimSpace(s), nil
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
	return ownedProc(pid, start, markers...)
}

// ownedProc is procOwned for a record already read.
func ownedProc(pid int, start string, markers ...string) int {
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
	if err != nil {
		return true // signal 0 succeeded and ps cannot say more: assume it runs rather than call it gone
	}
	return !strings.HasPrefix(strings.TrimSpace(string(out)), "Z")
}

// pidIs is true only for a live process whose command line holds every marker. A pid file can outlive its process,
// and the number may since belong to an unrelated program that must never be signaled or trusted.
func pidIs(pid int, markers ...string) bool {
	if !pidAlive(pid) {
		return false
	}
	out, err := cmdOf(pid)
	return err == nil && hasMarkers(out, markers)
}

// cmdOf reads a process's command line once, so a caller classifies from one reading.
func cmdOf(pid int) (string, error) {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "command=").Output()
	if err == nil && strings.TrimSpace(string(out)) == "" {
		err = errors.New("ps returned no command line") // success without text tells nothing about the process
	}
	return string(out), err
}

func hasMarkers(cmd string, markers []string) bool {
	for _, m := range markers {
		if !strings.Contains(cmd, m) {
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
	s := readSession(cfg.Paths.State)
	if s == nil || s.Daemon == nil {
		return 0
	}
	return ownedProc(s.Daemon.PID, s.Daemon.Start, "_daemon", "--http "+http)
}

// clientPID is the process that holds the proxy ports: the supervisor itself runs satmux's client, while
// Hiddify's core is a child it started, recorded in client.child.
func clientPID(cfg *config.Config) int {
	if coreMode(cfg) {
		return procOwned(stPath(cfg, "client.child"), hiddify.CoreMarkers(cfg.Int("http_port"))...)
	}
	return daemonPID(cfg)
}

// session is what `up` started, kept so `off`, `status` and the supervisor act on the target that was really
// used, whatever the config or flags say later.
type session struct {
	Pins   map[string]string `json:"pins"`
	Addr   string            `json:"addr,omitempty"`
	ID     string            `json:"id,omitempty"`
	Routed bool              `json:"routed"` // `up` changed this Mac's settings and has not yet restored them
	// Services are the network services whose system proxy this session changed, the only ones recovery may clear.
	Services []string `json:"services,omitempty"`
	// Keep marks a failed start that did not confirm making its node: no teardown, timed or manual, may end the
	// node through the backend, because it may be one that was found or whose creation is uncertain.
	Keep bool `json:"keep,omitempty"`
	// Daemon is the supervisor `up` started. Its start time tells it from a later process given the same pid.
	Daemon *procRec `json:"daemon,omitempty"`
	// Client is the identity of the running client (relay, key, ports, carriers, gh socket): a later `up` that
	// asks for another one is refused until `off`.
	Client string `json:"client,omitempty"`
	// Deadline is when the supervisor turns everything off, in Unix seconds; 0 means none is armed.
	Deadline int64 `json:"deadline,omitempty"`
}

type procRec struct {
	PID   int    `json:"pid"`
	Start string `json:"start"`
}

// pinKeys are the settings that decide which node a session lives on and how its client listens.
var pinKeys = []string{"backend", "port", "ssh.host", "ssh.dir", "ssh.binary", "manual.host", "manual.port",
	"fly.org", "fly.image", "fly.memory_mb", "http_port", "socks_port", "carriers", "client", "hiddify.mode", "hiddify.path"}

// targetKeys are the pins that name the node itself; two sessions with different values here are different nodes.
var targetKeys = []string{"backend", "port", "ssh.host", "ssh.dir", "manual.host", "manual.port"}

// deadlineOf is the armed auto-off time in Unix seconds, or 0.
func deadlineOf(cfg *config.Config) int64 {
	if s := readSession(cfg.Paths.State); s != nil {
		return s.Deadline
	}
	return 0
}

func sessionPath(state string) string { return filepath.Join(state, "session.json") }

func readSession(state string) *session {
	s, _ := readSessionStrict(state)
	return s
}

// readSessionStrict tells a missing session record (nil, nil) from one that exists and cannot be read or
// understood (nil, error): the second says nothing about what was started, so nothing may be ended on the
// strength of it.
func readSessionStrict(state string) (*session, error) {
	b, err := os.ReadFile(sessionPath(state))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("the session record cannot be read: %w", err)
	}
	var s session
	if err := json.Unmarshal(b, &s); err != nil || s.Pins == nil {
		return nil, fmt.Errorf("the session record %s is not a valid session", sessionPath(state))
	}
	return &s, nil
}

// keptFlySession is true for a session that runs on this tool's kept Fly node. The name alone is not enough: an
// ssh host or a plugin's node id is chosen by someone else and may look the same.
func keptFlySession(s *session) bool {
	return s != nil && s.Pins["backend"] == "fly" && fly.KeptNameRE.MatchString(s.ID)
}

// sessionHeldOnTemp is true while a node is held for review, and also when the record cannot be read, because
// then it cannot be known that nothing is. It answers for a throwaway node's scheduled delete: a hold that belongs to a session on
// the kept node says nothing about an unrelated throwaway node; an unreadable record or a hold that names no
// node still holds.
func sessionHeldOnTemp(state string) bool {
	s, err := readSessionStrict(state)
	return err != nil || s != nil && s.Keep && !keptFlySession(s)
}

// recordProc captures a process's pid and start time for the session record.
func recordProc(pid int) (*procRec, error) {
	start := procStart(pid)
	if start == "" {
		return nil, fmt.Errorf("cannot read the start time of process %d", pid)
	}
	return &procRec{PID: pid, Start: start}, nil
}

// updateSession changes the recorded session in place, so the fields a caller does not mean to touch survive.
func updateSession(state string, change func(*session)) error {
	s, err := readSessionStrict(state)
	if err != nil {
		return err
	}
	if s == nil {
		return errors.New("there is no session record to update")
	}
	change(s)
	return writeSession(state, s)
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
// recordedServices lists the services a routed session changed, or nil when no session may clear anything.
func recordedServices(cfg *config.Config) []string {
	if s := readSession(cfg.Paths.State); s != nil && s.Routed {
		return s.Services
	}
	return nil
}

func routedByUs(cfg *config.Config) bool {
	s := readSession(cfg.Paths.State)
	return s != nil && s.Routed && len(s.Services) > 0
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
	if a.Globals.Client != "" {
		g = append(g, "--client", a.Globals.Client)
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
// A supervisor blocked on the state lock (an auto-off racing a manual off) cannot stop Hiddify's core, so the
// core's own pid file is followed too, after the supervisor is gone and can no longer restart it.
func stopDaemon(cfg *config.Config) error {
	sess, err := readSessionStrict(cfg.Paths.State)
	if err != nil {
		return err
	}
	type record struct {
		file    string
		pid     int
		start   string
		markers []string
	}
	var recs []record
	if sess != nil && sess.Daemon != nil {
		recs = append(recs, record{"the session record", sess.Daemon.PID, sess.Daemon.Start, []string{"_daemon", "--http " + httpAddr(cfg)}})
	}
	pid, start, err := readProcStrict(stPath(cfg, "client.child"))
	if err != nil {
		return err
	}
	if pid > 0 {
		recs = append(recs, record{"client.child", pid, start, hiddify.CoreMarkers(cfg.Int("http_port"))})
	}
	for _, t := range recs {
		if t.start == "" {
			// Alive, with this tool's command line, but no recorded start time: it cannot be told apart from
			// another instance, so it is neither signalled nor forgotten. A live process whose command line
			// cannot be read is the same: unknown, not absent.
			if pidAlive(t.pid) {
				cmd, err := cmdOf(t.pid)
				if err != nil {
					return fmt.Errorf("cannot inspect process %d from the record %s; it was left running and the record kept", t.pid, t.file)
				}
				if hasMarkers(cmd, t.markers) {
					return fmt.Errorf("process %d looks like this session's %s but its identity was not recorded; stop it yourself, then run off again", t.pid, t.markers[0])
				}
			}
			continue
		}
		// stopPID separates a process that is gone or is another one (nothing to do) from one that cannot be
		// inspected (an error, with the records kept).
		if err := stopPID(t.pid, t.start, t.markers...); err != nil {
			return err
		}
	}
	_ = os.Remove(stPath(cfg, "client.child"))
	if sess != nil && (sess.Daemon != nil || sess.Client != "") {
		// A record that stays names a process that is gone, which every lookup checks, so a failed write is no
		// reason to report the stop as failed.
		sess.Daemon, sess.Client = nil, ""
		_ = writeSession(cfg.Paths.State, sess)
	}
	return nil
}

// stopPID signals a process this tool started and waits for it to end. Its identity (command line and start
// time) is checked before the first signal and again before the forced kill, because the number may have been
// reused while the polite signal was pending.
func stopPID(pid int, start string, markers ...string) error {
	// who separates a confirmed answer from an inability to ask: a process that cannot be inspected is
	// reported, never taken for gone or for another process.
	const (
		gone = iota
		mine
		other
		unknown
	)
	who := func() int {
		if !pidAlive(pid) {
			return gone
		}
		out, err := cmdOf(pid)
		st := procStart(pid)
		if err != nil || st == "" || start == "" {
			if !pidAlive(pid) { // it ended while being inspected
				return gone
			}
			return unknown
		}
		if st != start {
			return other
		}
		for _, m := range markers {
			if !strings.Contains(out, m) {
				return other
			}
		}
		return mine
	}
	cannot := fmt.Errorf("cannot tell whether process %d is this session's client; it was not signalled", pid)
	switch who() {
	case gone, other:
		return nil
	case unknown:
		return cannot
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 25 && pidAlive(pid); i++ {
		time.Sleep(200 * time.Millisecond)
	}
	switch who() {
	case mine:
		_ = syscall.Kill(pid, syscall.SIGKILL)
		time.Sleep(500 * time.Millisecond)
	case unknown:
		return cannot
	}
	switch who() {
	case mine:
		return fmt.Errorf("process %d did not stop", pid)
	case unknown:
		return cannot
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

// clientOwnsListeners is true when the client process (clientPID) listens on both proxy ports, so a
// status answer or a fetch cannot come from another program that holds them. known is false where lsof is
// missing; callers then rely on the other checks.
func clientOwnsListeners(cfg *config.Config) (owns, known bool) {
	owner := clientPID(cfg)
	for _, addr := range []string{httpAddr(cfg), socksAddr(cfg)} {
		pids, ok := listeners(addr)
		if !ok {
			return false, false
		}
		if owner == 0 || !slices.Contains(pids, owner) {
			return false, true
		}
	}
	return true, true
}

// ownedStatus is fetchStatus for a decision that relies on the answer. It fails when something that is not
// this session's client holds the proxy ports. verified is false where the system cannot list listeners
// (lsof is missing): the answer is then shown, but no one can say who gave it, and callers say so.
func ownedStatus(cfg *config.Config) (st client.Status, verified bool, err error) {
	st, err = fetchStatus(cfg)
	if err != nil {
		return st, false, err
	}
	owns, known := clientOwnsListeners(cfg)
	if known && !owns {
		return client.Status{}, false, fmt.Errorf("something answers on %s but this session's client does not hold the proxy ports", httpAddr(cfg))
	}
	return st, known && owns, nil
}

const unverifiedNote = "the program answering could not be confirmed as this session's client (lsof is missing)"

func httpAddr(cfg *config.Config) string { return fmt.Sprintf("127.0.0.1:%d", cfg.Int("http_port")) }

// socksAddr is the local SOCKS5 address. Hiddify's core serves HTTP and SOCKS5 on one mixed port, so there it is
// the HTTP address.
func socksAddr(cfg *config.Config) string {
	if coreMode(cfg) {
		return httpAddr(cfg)
	}
	return fmt.Sprintf("127.0.0.1:%d", cfg.Int("socks_port"))
}

// ghSockPath lives under /tmp, not the state folder: a unix socket path is limited to about 100 bytes, which a
// long home folder name exceeds.
func ghSockPath() string {
	return filepath.Join("/tmp", fmt.Sprintf("satmux-flight-%d", os.Getuid()), "gh.sock")
}

// fetchStatus reads the running client's status. Hiddify's core has none to read: an answer on its proxy port is
// all there is to know, reported as one carrier up.
func fetchStatus(cfg *config.Config) (client.Status, error) {
	var s client.Status
	if coreMode(cfg) {
		c, err := net.DialTimeout("tcp", httpAddr(cfg), 4*time.Second)
		if err != nil {
			return s, err
		}
		c.Close()
		return client.Status{CarriersUp: 1, Carriers: []client.CarrierStatus{{Up: true}}}, nil
	}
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
