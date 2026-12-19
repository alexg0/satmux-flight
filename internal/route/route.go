// Package route points the Mac's traffic at the local client and puts every setting back exactly as it was.
//
// It covers the macOS system proxies on every enabled network service except Tailscale, git's http.proxy,
// gh's http_unix_socket and, when asked, launchd's proxy variables. Before changing anything it saves the
// prior values to a file with mode 0600; that file is what `off` restores from, so a crash of the client
// never loses the originals. A second `up` never overwrites the saved originals with satmux's own settings.
package route

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/alexg0/satmux-flight/internal/sysproxy"
)

// Options say what to route.
type Options struct {
	System  bool
	Git     bool
	Gh      bool
	Launchd bool
}

// Target is the local client.
type Target struct {
	HTTPAddr  string // 127.0.0.1:8118
	SOCKSAddr string // 127.0.0.1:1080
	GhSocket  string // unix socket the client serves for gh
	RelayHost string // kept out of the proxy so the tunnel never loops through itself
}

// Saved is what was in place before.
type Saved struct {
	Services []sysproxy.Settings `json:"services,omitempty"`
	Git      *Value              `json:"git,omitempty"`
	Gh       *Value              `json:"gh,omitempty"`
	Launchd  map[string]Value    `json:"launchd,omitempty"`
}

// Value is a setting that may have been unset.
type Value struct {
	Set   bool   `json:"set"`
	Value string `json:"value,omitempty"`
}

// Router applies and restores routing. Commands run through PATH, so tests can put stand-ins first.
type Router struct {
	SavedPath string
	Log       func(format string, a ...any)
}

func (r *Router) logf(f string, a ...any) {
	if r.Log != nil {
		r.Log(f, a...)
	}
}

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	if err != nil {
		return o.String(), fmt.Errorf("%s %s: %s: %w", name, strings.Join(args, " "), strings.TrimSpace(e.String()), err)
	}
	return o.String(), nil
}

// Services lists enabled network services, skipping Tailscale, whose settings are never touched.
func Services() ([]string, error) {
	out, err := run("networksetup", "-listallnetworkservices")
	if err != nil {
		return nil, err
	}
	var svcs []string
	for i, l := range strings.Split(out, "\n") {
		l = strings.TrimSpace(l)
		if i == 0 || l == "" || strings.HasPrefix(l, "*") || strings.Contains(strings.ToLower(l), "tailscale") {
			continue
		}
		svcs = append(svcs, l)
	}
	return svcs, nil
}

// Active reports whether satmux-flight's saved originals exist, meaning routing is on.
func (r *Router) Active() bool { _, err := os.Stat(r.SavedPath); return err == nil }

func (r *Router) load() (*Saved, error) {
	b, err := os.ReadFile(r.SavedPath)
	if err != nil {
		return nil, err
	}
	var s Saved
	return &s, json.Unmarshal(b, &s)
}

func (r *Router) store(s *Saved) error {
	if err := os.MkdirAll(filepath.Dir(r.SavedPath), 0o700); err != nil {
		return err
	}
	b, _ := json.MarshalIndent(s, "", "  ")
	tmp := r.SavedPath + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.SavedPath)
}

func gitGet() Value {
	out, err := run("git", "config", "--global", "--get", "http.proxy")
	if err != nil {
		return Value{}
	}
	return Value{Set: true, Value: strings.TrimSpace(out)}
}

func ghGet() Value {
	out, err := run("gh", "config", "get", "http_unix_socket")
	if v := strings.TrimSpace(out); err == nil && v != "" {
		return Value{Set: true, Value: v}
	}
	return Value{}
}

func launchdVars() []string {
	return []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "http_proxy", "https_proxy", "all_proxy"}
}

// Enable saves the originals (unless already saved) and applies the routing.
func (r *Router) Enable(o Options, t Target) error {
	saved, err := r.load()
	fresh := errors.Is(err, os.ErrNotExist)
	if err != nil && !fresh {
		return fmt.Errorf("saved settings file is unreadable (%v); run `satmux-flight off` first", err)
	}
	if fresh {
		saved = &Saved{}
		if o.System {
			svcs, err := Services()
			if err != nil {
				return err
			}
			for _, s := range svcs {
				snap, err := sysproxy.Snapshot(s)
				if err != nil {
					return err //nolint:wrapcheck // descriptive
				}
				saved.Services = append(saved.Services, snap)
			}
		}
		if o.Git {
			v := gitGet()
			saved.Git = &v
		}
		if o.Gh && haveTool("gh") {
			v := ghGet()
			saved.Gh = &v
		}
		if o.Launchd {
			saved.Launchd = map[string]Value{}
			for _, k := range launchdVars() {
				out, err := run("launchctl", "getenv", k)
				v := strings.TrimSpace(out)
				saved.Launchd[k] = Value{Set: err == nil && v != "", Value: v}
			}
		}
		if err := r.store(saved); err != nil {
			return fmt.Errorf("cannot save the current settings, so nothing was changed: %w", err)
		}
	}
	bypass := append([]string{}, sysproxy.DefaultBypass...)
	if t.RelayHost != "" {
		bypass = append([]string{t.RelayHost}, bypass...)
	}
	var errs []error
	for _, s := range saved.Services {
		if err := sysproxy.Enable(s.Service, t.HTTPAddr, t.SOCKSAddr, bypass); err != nil {
			errs = append(errs, err)
		}
	}
	if len(saved.Services) > 0 {
		r.logf("system proxies on for %d network services", len(saved.Services))
	}
	if saved.Git != nil {
		if _, err := run("git", "config", "--global", "http.proxy", "http://"+t.HTTPAddr); err != nil {
			errs = append(errs, err)
		}
	}
	if saved.Gh != nil && t.GhSocket != "" {
		if _, err := run("gh", "config", "set", "http_unix_socket", t.GhSocket); err != nil {
			errs = append(errs, err)
		}
	}
	for k := range saved.Launchd {
		u := "http://" + t.HTTPAddr
		if strings.Contains(strings.ToLower(k), "all_proxy") {
			u = "socks5h://" + t.SOCKSAddr
		}
		if _, err := run("launchctl", "setenv", k, u); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// restoreService applies a snapshot. sysproxy.Restore leaves the server and port alone when the original had
// none, so a service that started with no proxy host would keep 127.0.0.1 behind a disabled switch. Clear
// it, then set the state again, because networksetup turns a proxy on when its host is set.
func restoreService(s sysproxy.Settings) error {
	if err := sysproxy.Restore(s); err != nil {
		return err //nolint:wrapcheck // descriptive
	}
	for _, k := range []struct {
		kind string
		p    sysproxy.Proxy
	}{{"webproxy", s.Web}, {"securewebproxy", s.Secure}, {"socksfirewallproxy", s.SOCKS}} {
		if k.p.Host != "" {
			continue
		}
		_, _ = run("networksetup", "-set"+k.kind, s.Service, "", "0")
		state := "off"
		if k.p.Enabled {
			state = "on"
		}
		if _, err := run("networksetup", "-set"+k.kind+"state", s.Service, state); err != nil {
			return err
		}
	}
	return nil
}

func haveTool(n string) bool { _, err := exec.LookPath(n); return err == nil }

// Restore puts every saved value back and forgets the file. If any step fails the file stays, so a later
// `off` tries again.
func (r *Router) Restore() error {
	saved, err := r.load()
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("saved settings file is unreadable: %w", err)
	}
	var errs []error
	for _, s := range saved.Services {
		if err := restoreService(s); err != nil {
			errs = append(errs, err)
		}
	}
	if saved.Git != nil {
		if saved.Git.Set {
			_, err = run("git", "config", "--global", "http.proxy", saved.Git.Value)
		} else if cur := gitGet(); cur.Set {
			_, err = run("git", "config", "--global", "--unset", "http.proxy")
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if saved.Gh != nil {
		if _, err := run("gh", "config", "set", "http_unix_socket", saved.Gh.Value); err != nil {
			errs = append(errs, err)
		}
	}
	for k, v := range saved.Launchd {
		var err error
		if v.Set {
			_, err = run("launchctl", "setenv", k, v.Value)
		} else {
			_, err = run("launchctl", "unsetenv", k)
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	r.logf("saved settings restored")
	return os.Remove(r.SavedPath)
}

// LocalProxies lists network services whose proxy points at this machine, whether or not satmux-flight put
// it there: the cause of "everything is down" when the client is not running.
func LocalProxies() ([]string, error) {
	svcs, err := Services()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, s := range svcs {
		snap, err := sysproxy.Snapshot(s)
		if err != nil {
			continue
		}
		for _, p := range []struct {
			kind string
			p    sysproxy.Proxy
		}{{"http", snap.Web}, {"https", snap.Secure}, {"socks", snap.SOCKS}} {
			if p.p.Enabled && (p.p.Host == "127.0.0.1" || p.p.Host == "localhost") {
				out = append(out, fmt.Sprintf("%s %s %s:%d", s, p.kind, p.p.Host, p.p.Port))
			}
		}
	}
	return out, nil
}

// ClearStale switches off every proxy that points at this machine on the enabled services, for the case
// where satmux-flight's saved settings are gone but a proxy still points at a client that is not running.
// It leaves proxies that point anywhere else alone.
func ClearStale() (int, error) {
	svcs, err := Services()
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, s := range svcs {
		snap, err := sysproxy.Snapshot(s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, k := range []struct {
			kind string
			p    sysproxy.Proxy
		}{{"webproxy", snap.Web}, {"securewebproxy", snap.Secure}, {"socksfirewallproxy", snap.SOCKS}} {
			if k.p.Enabled && (k.p.Host == "127.0.0.1" || k.p.Host == "localhost") {
				if _, err := run("networksetup", "-set"+k.kind+"state", s, "off"); err != nil {
					errs = append(errs, err)
					continue
				}
				n++
			}
		}
	}
	return n, errors.Join(errs...)
}
