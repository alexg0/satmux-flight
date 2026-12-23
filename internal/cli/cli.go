// Package cli wires the satmux-flight commands.
package cli

import (
	"errors"
	"fmt"
	"github.com/alexg0/satmux-flight/internal/duration"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alecthomas/kong"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/route"
)

// Globals are settings every command accepts. Each overrides the config file and SATMUX_* variables.
type Globals struct {
	Backend string           `help:"Backend: fly (default), ssh, manual, or a plugin name." name:"backend"`
	Region  string           `help:"Fly region: auto or a code such as lhr." name:"region"`
	Client  string           `help:"Client: satmux (default) or hiddify (Hiddify carries this computer's traffic; fly backend only)." name:"client"`
	Version kong.VersionFlag `help:"Print the version and exit."`
}

// CLI is the command tree.
type CLI struct {
	Globals

	Up     UpCmd     `cmd:"" help:"Get a relay, start the local client and route this Mac through it."`
	Off    OffCmd    `cmd:"" help:"Restore the Mac's settings, stop the client and delete a throwaway relay after a delay; a kept node stays."`
	Status StatusCmd `cmd:"" help:"Show the client, the relay node, the proxies and the auto-off time."`
	Doctor DoctorCmd `cmd:"" help:"Check everything flights depend on, with a fix for each problem."`
	Config ConfigCmd `cmd:"" help:"Show, create or change the config file."`
	Nodes  NodesCmd  `cmd:"" help:"Delete leftover nodes that stopped long ago, then list the Fly relay nodes in your account, the kept node apart; --delete removes the rest."`
	Node   NodeCmd   `cmd:"" help:"Keep one long-lived Fly node for flights: keep, update, extend, drop, export, import."`
	Phone  PhoneCmd  `cmd:"" help:"Serve an iPhone running Hiddify. phone enable is the one setup command; profile, status and disable stay."`
	Router RouterCmd `cmd:"" help:"Run router mode on a GL.iNet router from here: install, up, off, status, doctor, uninstall."`
	Run    RunCmd    `cmd:"" help:"Run the client in the foreground from a kept-node bundle (what the router's client service runs)."`
	Bench  BenchCmd  `cmd:"" help:"Time a few URLs direct and through the running client."`

	ShellHook ShellHookCmd `cmd:"" name:"shell-hook" help:"Write the hook that routes shells through proxy variables and print the line for ~/.zshenv (or ~/.bashrc)."`

	Relay  RelayCmd        `cmd:"" help:"Run the relay (the same binary runs on Fly or your own server)." group:"internal"`
	Device RouterDeviceCmd `cmd:"" name:"_router" hidden:""`
	Daemon DaemonCmd       `cmd:"" name:"_daemon" hidden:""`
	Reap   ReapCmd         `cmd:"" name:"_reap" hidden:""`
}

// exitError carries an exit code.
type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string { return e.err.Error() }
func (e *exitError) Unwrap() error { return e.err }

func usageErr(format string, a ...any) error {
	return &exitError{backend.ExitUsage, fmt.Errorf(format, a...)}
}

// App is what commands share.
type App struct {
	Version string
	Globals *Globals
	Out     io.Writer
	Err     io.Writer
	In      *os.File
	Self    string // path of this executable
	pinned  map[string]string
	// degraded is set when the last cleanup load had to ignore an unusable config: the backend is then known
	// only from a recorded session, never from defaults.
	degraded bool
}

// executable names the program started for the background processes (client, reaper). Tests replace it so a
// start never runs the test binary itself, which would run the whole suite again as a background process.
var executable = os.Executable

// Run parses args and runs the selected command, returning the process exit code.
func Run(version string, args []string, out, errw io.Writer) int {
	route.UndoShellEnv()
	var c CLI
	self, _ := executable()
	app := &App{Version: version, Globals: &c.Globals, Out: out, Err: errw, In: os.Stdin, Self: self}
	exited := -1
	parser, err := kong.New(&c,
		kong.Name("satmux-flight"),
		kong.Description("Run a satmux relay on Fly.io (throwaway by default, or one you keep), route your Mac through it on a flight, and delete a throwaway relay after you land."),
		kong.UsageOnError(),
		kong.Vars{"version": version},
		kong.Writers(out, errw),
		kong.Exit(func(code int) { exited = code }),
	)
	if err != nil {
		fmt.Fprintln(errw, err)
		return 1
	}
	kctx, err := parser.Parse(args)
	if exited >= 0 { // --help or --version
		return exited
	}
	if err != nil {
		fmt.Fprintln(errw, "satmux-flight:", err)
		return backend.ExitUsage
	}
	if err := kctx.Run(app); err != nil {
		var ee *exitError
		var be *backend.Error
		switch {
		case errors.As(err, &ee):
			if ee.err != nil && ee.err.Error() != "" {
				fmt.Fprintln(errw, "satmux-flight:", ee.err)
			}
			return ee.code
		case errors.As(err, &be):
			fmt.Fprintln(errw, "satmux-flight:", be)
			return be.Code
		}
		fmt.Fprintln(errw, "satmux-flight:", err)
		return backend.ExitBackend
	}
	return 0
}

// flags maps the global flags to config keys.
func (a *App) flags(extra map[string]string) map[string]string {
	m := map[string]string{}
	if a.Globals.Backend != "" {
		m["backend"] = a.Globals.Backend
	}
	if a.Globals.Region != "" {
		m["fly.region"] = a.Globals.Region
	}
	if a.Globals.Client != "" {
		m["client"] = a.Globals.Client
	}
	for k, v := range extra {
		m[k] = v
	}
	for k, v := range a.pinned { // a running session's target beats flags and config
		m[k] = v
	}
	return m
}

// load resolves the config. A broken file is an error only when strict.
func (a *App) load(extra map[string]string) (*config.Config, error) {
	paths := config.FindPaths(os.Getenv)
	cfg, err := config.Load(paths, os.Getenv, a.flags(extra))
	if err != nil && cfg != nil && cfg.FileErr == err {
		return cfg, usageErr("%v (fix or remove the file, or run `satmux-flight doctor`)", err)
	}
	if err != nil {
		return cfg, usageErr("%v", err)
	}
	return cfg, nil
}

// loadActive is load for commands that act on a session already started: its pinned target wins over the
// config file, the environment and flags, so off and status address what `up` really used.
func (a *App) loadActive(extra map[string]string) (*config.Config, error) {
	a.pinned = nil
	cfg, err := a.load(extra)
	if cfg == nil {
		return cfg, err
	}
	if s := readSession(cfg.Paths.State); s != nil {
		a.pinned = s.Pins
		return a.load(extra)
	}
	return cfg, err
}

// loadForCleanup is loadActive for the commands that end a session. A broken config file must not stop the
// local restore, so when only the file is at fault the settings without it (the session's pins still win)
// are used; the backend is then addressed from the pins alone.
func (a *App) loadForCleanup(extra map[string]string) (*config.Config, error) {
	a.degraded = false
	cfg, err := a.loadActive(extra)
	if err == nil {
		return cfg, nil
	}
	a.degraded = true
	// Any setting the editable config or environment holds, valid or not, is unrelated to undoing the session
	// that is recorded; only the session's pins and the explicit arguments of this command are used.
	bare, berr := a.loadBare(extra)
	if berr != nil {
		return bare, berr
	}
	a.say(bare, "warning: the config is unusable (%v); restoring with the session's own settings", err)
	return bare, nil
}

// loadBare resolves settings from defaults, the current pins and explicit arguments alone, ignoring the config
// file and the environment.
func (a *App) loadBare(extra map[string]string) (*config.Config, error) {
	paths := config.FindPaths(os.Getenv)
	paths.Config = ""
	cfg, err := config.Load(paths, func(string) string { return "" }, a.flags(extra))
	if err != nil {
		return cfg, usageErr("%v", err)
	}
	return cfg, nil
}

func (a *App) printf(format string, v ...any) { fmt.Fprintf(a.Err, format+"\n", v...) }

// eventLog appends to the state folder's events.log.
func (a *App) eventLog(cfg *config.Config, msg string) {
	_ = os.MkdirAll(cfg.Paths.State, 0o700)
	f, err := os.OpenFile(filepath.Join(cfg.Paths.State, "events.log"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, "%s %s\n", time.Now().Format("2006-01-02 15:04:05"), msg)
}

// say prints to the user and records it.
func (a *App) say(cfg *config.Config, format string, v ...any) {
	msg := fmt.Sprintf(format, v...)
	fmt.Fprintln(a.Err, msg)
	a.eventLog(cfg, msg)
}

// buildBackend makes the backend named by the config.
func (a *App) buildBackend(cfg *config.Config) (backend.Backend, error) {
	switch name := cfg.Get("backend"); name {
	case "fly":
		return &fly.Fly{
			Org: cfg.Get("fly.org"), Region: cfg.Get("fly.region"), KeptRegion: cfg.Get("fly.kept_region"), Image: cfg.Get("fly.image"),
			Version: a.Version, MemoryMB: cfg.Int("fly.memory_mb"), Port: cfg.Int("port"), KeptTTL: keptTTL(cfg), LeftoverAfter: leftoverAfter(cfg),
			StateDir: cfg.Paths.State, LinuxBinary: os.Getenv("SATMUX_FLIGHT_LINUX_BINARY"),
			Held:  func() bool { return sessionHeldOnTemp(cfg.Paths.State) },
			Spawn: func() error { return a.spawnReaper(cfg) },
			Log:   func(f string, v ...any) { a.say(cfg, f, v...) },
		}, nil
	case "ssh":
		return &backend.SSH{Host: cfg.Get("ssh.host"), Dir: cfg.Get("ssh.dir"), Binary: cfg.Get("ssh.binary"),
			Port: cfg.Int("port"), SSHBin: os.Getenv("SATMUX_FLIGHT_SSH"), Self: a.Self}, nil
	case "manual":
		return &backend.Manual{Host: cfg.Get("manual.host"), Port: cfg.Int("manual.port")}, nil
	default:
		if name == "" || strings.ContainsAny(name, "/ \t") {
			return nil, usageErr("backend %q is not a valid name", name)
		}
		dir := filepath.Join(cfg.Paths.State, "plugin-"+name)
		_ = os.MkdirAll(dir, 0o700)
		secret := ""
		if b, err := os.ReadFile(cfg.Paths.Key); err == nil {
			secret = string(b)
		}
		return &backend.Plugin{PluginName: name, Secret: secret, Env: []string{
			"SATMUX_FLIGHT_PORT=" + cfg.Get("port"), "SATMUX_FLIGHT_STATE=" + dir, "SATMUX_FLIGHT_REGION=" + cfg.Get("fly.region"),
		}}, nil
	}
}

// leftoverAfter is fly.leftover_after as a length, or zero (the built-in default) when it cannot be read.
func leftoverAfter(cfg *config.Config) time.Duration {
	d, err := duration.Parse(cfg.Get("fly.leftover_after"), false)
	if err != nil {
		return 0
	}
	return d
}

// keptTTL is fly.kept_for as a length, or zero (the built-in default) when it cannot be read.
func keptTTL(cfg *config.Config) time.Duration {
	d, err := duration.Parse(cfg.Get("fly.kept_for"), false)
	if err != nil {
		return 0
	}
	return d
}
