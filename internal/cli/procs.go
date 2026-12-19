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

func readPID(path string) int {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(b)))
	return n
}

func pidAlive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }

func daemonPID(cfg *config.Config) int {
	if p := readPID(stPath(cfg, "client.pid")); pidAlive(p) {
		return p
	}
	return 0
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
	_ = cmd.Process.Release()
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
	if pidAlive(readPID(stPath(cfg, "reaper.pid"))) {
		return nil
	}
	pid, err := a.spawn(cfg, "events.log", "_reap")
	if err != nil {
		return err
	}
	return os.WriteFile(stPath(cfg, "reaper.pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600)
}

// stopDaemon asks the supervisor to stop (it stops the client too) and waits up to 5 s.
func stopDaemon(cfg *config.Config) {
	pid := daemonPID(cfg)
	if pid == 0 {
		_ = os.Remove(stPath(cfg, "client.pid"))
		return
	}
	_ = syscall.Kill(pid, syscall.SIGTERM)
	for i := 0; i < 25 && pidAlive(pid); i++ {
		time.Sleep(200 * time.Millisecond)
	}
	if pidAlive(pid) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
	_ = os.Remove(stPath(cfg, "client.pid"))
}

func httpAddr(cfg *config.Config) string  { return fmt.Sprintf("127.0.0.1:%d", cfg.Int("http_port")) }
func socksAddr(cfg *config.Config) string { return fmt.Sprintf("127.0.0.1:%d", cfg.Int("socks_port")) }

// ghSock lives under /tmp, not the state folder: a unix socket path is limited to about 100 bytes, which a
// long home folder name exceeds.
func ghSock(*config.Config) string {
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
