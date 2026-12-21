// Package route points the Mac's traffic at the local client and puts every setting back exactly as it was.
//
// It covers the macOS system proxies on every enabled network service except Tailscale, git's http.proxy,
// gh's http_unix_socket and, when asked, launchd's proxy variables. Before changing anything it saves the
// prior values to a file with mode 0600; that file is what `off` restores from, so a crash of the client
// never loses the originals. A second `up` never overwrites the saved originals with satmux's own settings.
package route

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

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
	GhFile   *ghFile             `json:"gh_file,omitempty"`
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

// SavedServices names the network services whose proxy settings are saved, which are exactly the ones routing
// changed.
func (r *Router) SavedServices() []string {
	saved, err := r.load()
	if err != nil {
		return nil
	}
	var out []string
	for _, s := range saved.Services {
		out = append(out, s.Service)
	}
	return out
}

// SavedGh reports whether the saved settings include gh routing.
func (r *Router) SavedGh() bool {
	saved, err := r.load()
	return err == nil && saved.Gh != nil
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

// gitGet reads git's http.proxy. `git config --get` exits 1 when the key is simply unset; any other failure
// means the value is unknown, and routing must not guess "unset" because restore would then delete it.
func gitGet() (Value, error) {
	out, err := run("git", "config", "--global", "--get-all", "--null", "http.proxy")
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return Value{}, nil
		}
		return Value{}, fmt.Errorf("cannot read git's http.proxy: %w", err)
	}
	// --null keeps the value byte for byte (no trimming) and shows a setting written more than once, which
	// one `git config` write could not put back.
	vals := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(vals) != 1 {
		return Value{}, fmt.Errorf("git's http.proxy is set %d times; remove the extra entries first so it can be restored exactly", len(vals))
	}
	return Value{Set: true, Value: vals[0]}, nil
}

// ghFile is gh's config file as it was before routing. gh answers "" both for an unset key and for one set to
// empty, and writes a whole default file when none exists, so exact restoration works on the file: it keeps the
// original bytes, and PostSum identifies the file as routing wrote it.
type ghFile struct {
	Path string `json:"path"`
	// LinkTarget, when non-empty, is the raw target of the symbolic link that stood at Path when routing started.
	// Enable replaces that link with a regular-file copy (leaving the link's target untouched) and Restore puts
	// the original link back while the copy is still as routing wrote it.
	LinkTarget string `json:"link_target,omitempty"`
	Existed    bool   `json:"existed"`
	Mode       uint32 `json:"mode,omitempty"`
	Bytes      []byte `json:"bytes,omitempty"`
	// KeyLine is the http_unix_socket line exactly as it was ("" when the key was absent), so an edited file can
	// still get that one line back, or lose it, without touching the rest.
	KeyLine string `json:"key_line,omitempty"`
	// OurLine is the line routing writes, recorded before the write: a restore puts the original line back only
	// over this one, so a setting someone else wrote is left as it is, whether or not the write was recorded.
	OurLine string `json:"our_line,omitempty"`
	// PostSum is the checksum of the bytes routing writes, recorded before the write, so a file that matches it
	// is known to be routing's and a file that does not has been edited since.
	PostSum string `json:"post_sum,omitempty"`
	// MadeDirs are the directories routing makes for a file that did not exist, highest first, recorded before
	// they are made. They are removed only while empty, so a directory that holds anything is never taken.
	MadeDirs []string `json:"made_dirs,omitempty"`
}

// ghConfigPath names gh's config file as an absolute path. A relative GH_CONFIG_DIR or XDG_CONFIG_HOME would
// name a different file when `off` later runs from another directory.
func ghConfigPath() (string, error) {
	var p string
	switch {
	case os.Getenv("GH_CONFIG_DIR") != "":
		p = filepath.Join(os.Getenv("GH_CONFIG_DIR"), "config.yml")
	case os.Getenv("XDG_CONFIG_HOME") != "":
		p = filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "gh", "config.yml")
	default:
		h, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("cannot find gh's config file: %w", err)
		}
		p = filepath.Join(h, ".config", "gh", "config.yml")
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", fmt.Errorf("cannot make gh's config path absolute: %w", err)
	}
	return abs, nil
}

// ghKeyLines returns the indexes of gh's top-level http_unix_socket lines in config.yml text.
func ghKeyLines(lines []string) []int {
	var idx []int
	for i, l := range lines {
		if strings.HasPrefix(l, "http_unix_socket:") {
			idx = append(idx, i)
		}
	}
	return idx
}

// ghValue is the value a key line holds: without quotes and without a trailing comment.
func ghValue(line string) string {
	v := strings.TrimSpace(strings.TrimPrefix(line, "http_unix_socket:"))
	if v != "" && (v[0] == '"' || v[0] == '\'') {
		if end := strings.IndexByte(v[1:], v[0]); end >= 0 {
			return v[1 : 1+end]
		}
		return v
	}
	if i := strings.Index(v, " #"); i >= 0 {
		v = strings.TrimSpace(v[:i])
	}
	return v
}

// ghAmbiguous is true when the key's name appears in the text in any form other than the plain top-level line
// that ghKeyLines finds (a quoted key, flow style, a nested copy): such a file cannot be edited exactly.
func ghAmbiguous(text string) bool {
	lines := strings.Split(text, "\n")
	idx := ghKeyLines(lines)
	if strings.Count(text, "http_unix_socket") != len(idx) {
		return true
	}
	// A value that is not a single-line scalar (block scalar, anchor, tag, alias, flow collection, or a plain
	// scalar continued on indented lines) has an effective value this file reader cannot establish.
	for _, i := range idx {
		v := strings.TrimSpace(strings.TrimPrefix(lines[i], "http_unix_socket:"))
		if v != "" && strings.ContainsRune("|>&*![{", rune(v[0])) {
			return true
		}
		if strings.HasPrefix(v, `"`) && strings.Contains(v, `\`) {
			return true // a double-quoted escape can spell the socket another way
		}
		if i+1 < len(lines) && lines[i+1] != "" && (lines[i+1][0] == ' ' || lines[i+1][0] == '\t') && !strings.HasPrefix(strings.TrimSpace(lines[i+1]), "#") {
			return true
		}
	}
	return false
}

// ghTimeout bounds every gh call, so a gh that hangs cannot hold up off before the client and relay are
// cleaned up; the call then fails and the record is kept for a retry.
var ghTimeout = 10 * time.Second

// ghCommand builds a gh run bound to one config directory and to ghTimeout. WaitDelay also bounds the wait for
// output descriptors that a child of gh may still hold after gh itself has been killed.
func ghCommand(dir string, args ...string) (*exec.Cmd, context.Context, context.CancelFunc, *bytes.Buffer, *bytes.Buffer) {
	ctx, cancel := context.WithTimeout(context.Background(), ghTimeout)
	cmd := exec.CommandContext(ctx, "gh", args...)
	cmd.Env = append(os.Environ(),
		"GH_CONFIG_DIR="+dir,
		"GH_NO_UPDATE_NOTIFIER=1",
		"GH_NO_EXTENSION_UPDATE_NOTIFIER=1",
		"GH_PROMPT_DISABLED=1",
		"GH_TELEMETRY=0",
	)
	cmd.WaitDelay = time.Second
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	return cmd, ctx, cancel, &o, &e
}

// errGhTimeout marks a gh call that did not finish in time. Nothing was learned about the config, so the
// problem is retryable and no edit by the person is called for.
var errGhTimeout = errors.New("gh did not answer in time")

// ghErr wraps a failed gh call, as a retryable timeout when the deadline or the wait for its output ran out.
func ghErr(ctx context.Context, err error) error {
	if ctx.Err() != nil || errors.Is(err, exec.ErrWaitDelay) {
		return fmt.Errorf("%w (limit %v plus about a second to collect its output): %v", errGhTimeout, ghTimeout, err)
	}
	return err
}

// runGh runs gh against one named config directory, so the file that was saved is the file that is changed
// whatever the environment says later.
func runGh(dir string, args ...string) (string, error) {
	cmd, ctx, cancel, o, e := ghCommand(dir, args...)
	defer cancel()
	if err := cmd.Run(); err != nil {
		return o.String(), fmt.Errorf("gh %s: %s: %w", strings.Join(args, " "), strings.TrimSpace(e.String()), ghErr(ctx, err))
	}
	return o.String(), nil
}

// GhKind describes the state of gh's config file before routing starts.
type GhKind int

const (
	// GhOK means gh's config is absent or a regular file that routing can save and restore exactly.
	GhOK GhKind = iota
	// GhNotInstalled means `gh` is not on PATH, so gh routing does not apply.
	GhNotInstalled
	// GhSymlinkCopy means gh's config is a symbolic link in a user-owned, writable directory pointing to a
	// readable regular file, and gh agrees with its contents; routing will temporarily replace the link with
	// a regular-file copy (leaving the target untouched) and restore the original symbolic link on `off`.
	GhSymlinkCopy
	// GhSymlinkSkipped means gh's config is a symbolic link that cannot be safely replaced and restored (for
	// example its config directory is not owned by you or not writable, the link is not owned by you, or the
	// target is dangling, unreadable, looping, or not a regular file); routing skips gh with a warning.
	GhSymlinkSkipped
	// GhError means gh's config cannot be saved and restored safely for a reason other than an uneditable
	// symbolic link (for example ambiguous YAML, gh disagreeing with the file, or an unreadable regular file).
	GhError
)

// GhCheck is the result of inspecting gh's config file before starting or diagnosing a session.
type GhCheck struct {
	Kind       GhKind
	Path       string
	TargetPath string
	Reason     string
	Err        error
	// Raw marks an error whose text includes output from gh itself, which a shareable report leaves out.
	Raw bool
}

// currentUID is a test seam for file ownership checks.
var currentUID = os.Geteuid

func ownedByMe(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == currentUID()
}

// writableByMe checks both owner write permission and kernel W_OK (2), catching read-only modes even under
// root as well as read-only filesystems and immutable flags.
func writableByMe(path string, fi os.FileInfo) bool {
	return fi.Mode().Perm()&0o200 != 0 && syscall.Access(path, 0x2) == nil
}

// CheckGh inspects gh's config file without changing anything, so `doctor` can warn and `up` can decide
// whether to route gh, skip it, or refuse before acquiring a relay node.
func CheckGh() GhCheck {
	chk, _, _ := inspectGh()
	return chk
}

// inspectGh reads gh's http_unix_socket together with whether the key exists, and keeps the file for restoring
// it. A symbolic link in a user-owned, writable config directory pointing to a readable regular file returns
// GhSymlinkCopy so routing can replace the link with a temporary copy and restore the original link on `off`
// without ever modifying the target. A symbolic link that cannot be replaced or read safely returns
// GhSymlinkSkipped so callers skip gh routing with a warning.
func inspectGh() (GhCheck, Value, *ghFile) {
	if !haveTool("gh") {
		return GhCheck{Kind: GhNotInstalled}, Value{}, nil
	}
	refuse := func(path, targetPath, why string, err error, raw bool) (GhCheck, Value, *ghFile) {
		e := fmt.Errorf("gh's http_unix_socket cannot be saved and restored exactly (%s); nothing was changed. Use --no-route or route.gh=false: %w", why, err)
		return GhCheck{Kind: GhError, Path: path, TargetPath: targetPath, Reason: why, Err: e, Raw: raw}, Value{}, nil
	}
	skip := func(path, targetPath, why string, err error) (GhCheck, Value, *ghFile) {
		return GhCheck{Kind: GhSymlinkSkipped, Path: path, TargetPath: targetPath, Reason: why, Err: err}, Value{}, nil
	}
	path, err := ghConfigPath()
	if err != nil {
		return refuse("", "", "no config path", err, false)
	}
	f := &ghFile{Path: path}
	readPath := path
	var targetPath string
	isLink := false
	if lfi, lerr := os.Lstat(path); lerr == nil && lfi.Mode()&os.ModeSymlink != 0 {
		isLink = true
		if !ownedByMe(lfi) {
			return skip(path, "", "symbolic link is not owned by you", nil)
		}
		linkTarget, rerr := os.Readlink(path)
		if rerr != nil {
			return skip(path, "", "symbolic link cannot be read", rerr)
		}
		realDir, derr := filepath.EvalSymlinks(filepath.Dir(path))
		if derr != nil {
			return skip(path, "", "config directory cannot be resolved", derr)
		}
		dfi, serr := os.Stat(realDir)
		switch {
		case serr != nil || !dfi.IsDir():
			return skip(path, "", "config directory cannot be checked", serr)
		case !ownedByMe(dfi):
			return skip(path, "", "config directory is not owned by you", nil)
		case !writableByMe(realDir, dfi):
			return skip(path, "", "config directory is not writable", nil)
		}
		resolved, eerr := filepath.EvalSymlinks(path)
		switch {
		case errors.Is(eerr, os.ErrNotExist):
			return skip(path, linkTarget, "symbolic link target does not exist", eerr)
		case errors.Is(eerr, syscall.ELOOP) || (eerr != nil && strings.Contains(eerr.Error(), "too many links")):
			return skip(path, linkTarget, "symbolic link loops", eerr)
		case eerr != nil:
			return skip(path, linkTarget, "symbolic link target cannot be inspected", eerr)
		}
		tfi, terr := os.Lstat(resolved)
		if terr != nil {
			return skip(path, resolved, "symbolic link target cannot be inspected", terr)
		}
		if !tfi.Mode().IsRegular() {
			return skip(path, resolved, "symbolic link target is not a regular file", nil)
		}
		targetPath = resolved
		readPath = resolved
		f.LinkTarget = linkTarget
	}
	cfg, rerr := readGhState(readPath)
	if rerr != nil {
		if isLink {
			return skip(path, targetPath, "symbolic link target cannot be read", rerr)
		}
		return refuse(path, targetPath, "config file unreadable", rerr, false)
	}
	if isLink && cfg.missing {
		return skip(path, targetPath, "symbolic link target does not exist", os.ErrNotExist)
	}
	text := string(cfg.b)
	if !cfg.missing {
		f.Existed, f.Bytes, f.Mode = true, cfg.b, uint32(cfg.mode)
	}
	if ghAmbiguous(text) {
		return refuse(path, targetPath, "config file ambiguous", errors.New("http_unix_socket appears in a form other than one plain top-level line"), false)
	}
	lines := strings.Split(text, "\n")
	idx := ghKeyLines(lines)
	if len(idx) > 1 {
		return refuse(path, targetPath, "config file ambiguous", errors.New("http_unix_socket appears more than once in gh's config file"), false)
	}
	raw := ""
	if len(idx) == 1 {
		f.KeyLine, raw = lines[idx[0]], ghValue(lines[idx[0]])
	}
	out, err := runGh(filepath.Dir(path), "config", "get", "http_unix_socket")
	if err != nil {
		return refuse(path, targetPath, "gh could not read it", err, true)
	}
	if strings.TrimSpace(out) != raw {
		return refuse(path, targetPath, "gh and its config file disagree", fmt.Errorf("gh reports %q, file holds %q", strings.TrimSpace(out), raw), false)
	}
	kind := GhOK
	if isLink {
		kind = GhSymlinkCopy
	}
	return GhCheck{Kind: kind, Path: path, TargetPath: targetPath}, Value{Set: len(idx) == 1, Value: raw}, f
}

func fileSum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// authenticated reports whether a service has a proxy with a password. networksetup cannot read the password
// back, so such a proxy cannot be restored exactly and must not be overwritten.
func authenticated(service string) (bool, error) {
	for _, kind := range []string{"webproxy", "securewebproxy", "socksfirewallproxy"} {
		out, err := run("networksetup", "-get"+kind, service)
		if err != nil {
			return false, err
		}
		for _, l := range strings.Split(out, "\n") {
			if k, v, ok := strings.Cut(l, ":"); ok && strings.TrimSpace(k) == "Authenticated Proxy Enabled" && strings.TrimSpace(v) == "1" {
				return true, nil
			}
		}
	}
	return false, nil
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
				if auth, err := authenticated(s); err != nil {
					return err
				} else if auth {
					return fmt.Errorf("the proxy on %q uses a password, which cannot be saved and restored; nothing was changed. Use --no-route or --env, or remove that service's proxy password first", s)
				}
				snap, err := sysproxy.Snapshot(s)
				if err != nil {
					return err //nolint:wrapcheck // descriptive
				}
				saved.Services = append(saved.Services, snap)
			}
		}
		if o.Git {
			v, err := gitGet()
			if err != nil {
				return err
			}
			saved.Git = &v
		}
		if o.Gh && haveTool("gh") {
			chk, v, f := inspectGh()
			switch chk.Kind {
			case GhNotInstalled:
			case GhSymlinkSkipped:
				r.logf("warning: skipping gh routing: %s is a symbolic link (%s)", chk.Path, chk.Reason)
			case GhError:
				return chk.Err
			default:
				saved.Gh, saved.GhFile = &v, f
			}
		}
		if o.Launchd {
			saved.Launchd = map[string]Value{}
			for _, k := range launchdVars() {
				out, err := run("launchctl", "getenv", k)
				if err != nil {
					return fmt.Errorf("cannot read launchd's %s: %w", k, err)
				}
				// getenv prints the value and a newline for a variable that is set, even to empty, and nothing at
				// all for one that is not, so presence survives the round trip.
				saved.Launchd[k] = Value{Set: out != "", Value: strings.TrimSuffix(out, "\n")}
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
		if err := r.writeGhSocket(saved, t.GhSocket, fresh); err != nil {
			errs = append(errs, err)
			// A write refused before it changed anything leaves nothing of gh's to undo: the setting, which
			// another program may have edited meanwhile, must not be rewritten by the rollback that follows.
			var np notPublished
			if fresh && errors.As(err, &np) {
				if derr := removeNewDirs(saved.GhFile); derr != nil {
					errs = append(errs, derr) // the record stays, so a later off retries the removal
				} else {
					saved.Gh, saved.GhFile = nil, nil
				}
				if serr := r.store(saved); serr != nil {
					errs = append(errs, fmt.Errorf("cannot record that gh's config was not changed: %w", serr))
				}
			}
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
		if _, err := run("networksetup", "-set"+k.kind, s.Service, "", "0"); err != nil {
			return err
		}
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

var plainYAML = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

// socketLine is the config line routing installs, quoted unless the path is plain, so any path survives.
func socketLine(sock string) string {
	if plainYAML.MatchString(sock) {
		return "http_unix_socket: " + sock
	}
	return "http_unix_socket: '" + strings.ReplaceAll(sock, "'", "''") + "'"
}

// withKeyLine returns config text with the http_unix_socket line set to line, or removed when line is "".
func withKeyLine(text, line string) (string, error) {
	if ghAmbiguous(text) {
		return "", errors.New("http_unix_socket appears in a form other than one plain top-level line")
	}
	lines := strings.Split(text, "\n")
	idx := ghKeyLines(lines)
	if len(idx) > 1 {
		return "", errors.New("http_unix_socket appears more than once in gh's config file")
	}
	switch {
	case len(idx) == 1 && line == "":
		lines = append(lines[:idx[0]], lines[idx[0]+1:]...)
	case len(idx) == 1:
		lines[idx[0]] = line
	case line == "":
	case text == "":
		return line + "\n", nil
	default:
		if n := len(lines); lines[n-1] == "" {
			lines = append(lines[:n-1], line, "")
		} else {
			lines = append(lines, line)
		}
	}
	return strings.Join(lines, "\n"), nil
}

// ghInterrupt is a test seam: it is called at the named points of a write so a test can stop the process
// exactly there, as a crash would.
var ghInterrupt = func(stage string) {}

// tmpSuffix names the one temporary file a write stages beside the config. A fixed name lets a restore clear what
// a crashed write left, and the staging step replaces whatever a crash left at that name.
const tmpSuffix = ".satmux-flight.tmp"

// ghState is what stands at the config path: nothing, a symbolic link, or a regular file with its bytes.
type ghState struct {
	missing bool
	isLink  bool
	link    string
	b       []byte
	mode    os.FileMode
}

// readGhState describes the entry at path without following a link. A directory or other special file is an
// error; an absent entry is a state.
func readGhState(path string) (ghState, error) {
	fi, err := os.Lstat(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return ghState{missing: true}, nil
	case err != nil:
		return ghState{}, fmt.Errorf("cannot read gh's config file %s: %w", path, err)
	case fi.Mode()&os.ModeSymlink != 0:
		lt, err := os.Readlink(path)
		return ghState{isLink: true, link: lt}, err
	case !fi.Mode().IsRegular():
		return ghState{}, fmt.Errorf("gh's config file %s is not a regular file, so it was left as it is", path)
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ghState{}, fmt.Errorf("cannot read gh's config file %s: %w", path, err)
	}
	return ghState{b: b, mode: fi.Mode().Perm()}, nil
}

func (s ghState) same(o ghState) bool {
	return s.missing == o.missing && s.isLink == o.isLink && s.link == o.link && s.mode == o.mode && bytes.Equal(s.b, o.b)
}

// notPublished marks a failure of gh's config write that happened before the file was changed in any way.
type notPublished struct{ error }

func (n notPublished) Unwrap() error { return n.error }

func changedErr(path string) error {
	return fmt.Errorf("gh's config file %s changed while this was being done, so it was left as it is; run `satmux-flight off` again", path)
}

// publish stages data in a temporary file beside path and renames it over, so an interrupted write never leaves
// a truncated config file. The destination is read again just before publication and must still be exactly
// `was`: a config edited since it was read is not replaced, because that edit is not ours to lose. Where no
// file was expected, a hard link is used instead of a rename, which cannot replace one that appeared meanwhile.
func publish(path string, data []byte, mode os.FileMode, was ghState) error {
	tmp := path + tmpSuffix
	_ = os.Remove(tmp)
	w, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return notPublished{fmt.Errorf("cannot create a temporary file beside gh's config: %w", err)}
	}
	_, err = w.Write(data)
	if err == nil {
		err = w.Chmod(mode)
	}
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		_ = os.Remove(tmp)
		return notPublished{err}
	}
	ghInterrupt("before-rename")
	if now, err := readGhState(path); err != nil || !now.same(was) {
		_ = os.Remove(tmp)
		return notPublished{changedErr(path)}
	}
	if was.missing {
		err = os.Link(tmp, path)
		_ = os.Remove(tmp)
	} else {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
		return notPublished{fmt.Errorf("gh's config file %s cannot be replaced, so it was left as it is: %w", path, err)}
	}
	ghInterrupt("after-rename")
	return nil
}

// publishLink atomically puts the symbolic link at path in place of the copy that `was` describes.
func publishLink(path, target string, was ghState) error {
	tmp := path + tmpSuffix
	_ = os.Remove(tmp)
	if err := os.Symlink(target, tmp); err != nil {
		return fmt.Errorf("cannot create a temporary symbolic link beside gh's config: %w", err)
	}
	ghInterrupt("before-rename")
	if now, err := readGhState(path); err != nil || !now.same(was) {
		_ = os.Remove(tmp)
		return changedErr(path)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	ghInterrupt("after-rename")
	return nil
}

// writeGhSocket sets gh's http_unix_socket in the saved config file. The file is written here, not by gh, so
// the bytes are known before the write and their checksum is recorded first: whatever stops the process
// afterwards, restore can tell the file is routing's own, or that the write never happened. When gh's config
// started as a symbolic link, this writes a regular-file copy over the link path without modifying the link's
// target, and restore puts the original symbolic link back.
func (r *Router) writeGhSocket(saved *Saved, sock string, fresh bool) error {
	f := saved.GhFile
	changed := func(what string) error {
		return notPublished{fmt.Errorf("gh's config %s %s changed after its original was saved, so it was not changed; run `satmux-flight up` again", what, f.Path)}
	}
	was, err := readGhState(f.Path)
	if err != nil {
		return notPublished{err}
	}
	cur, mode := was.b, was.mode
	switch {
	case was.isLink:
		if f.LinkTarget == "" || was.link != f.LinkTarget {
			return changed("symbolic link")
		}
		// The link's target is what was saved, so it is what the copy starts from.
		if cur, err = os.ReadFile(f.Path); err != nil || !bytes.Equal(cur, f.Bytes) {
			return changed("symbolic link target of")
		}
		mode = 0o600
	case f.LinkTarget != "" && fresh:
		return changed("symbolic link")
	case fresh && (was.missing == f.Existed || !bytes.Equal(was.b, f.Bytes) || uint32(was.mode) != f.Mode):
		// The first write is made only over the file that was saved: an edit since then would be replaced by the
		// older snapshot when routing is undone.
		return changed("file")
	case was.missing:
		mode = 0o600
	}
	f.OurLine = socketLine(sock)
	next, err := withKeyLine(string(cur), f.OurLine)
	if err != nil {
		return notPublished{err}
	}
	if !was.missing && next == string(cur) {
		return nil
	}
	if !was.missing && !was.isLink && f.PostSum != "" && fileSum(cur) != f.PostSum {
		f.PostSum = "" // edited since the last write: restore puts back the one line only
	} else {
		f.PostSum = fileSum([]byte(next))
	}
	if was.missing {
		// gh would create the directories too. They are recorded before they are made, so a stop part-way leaves
		// a list restore can walk; only empty ones are ever removed.
		var chain []string
		for d := filepath.Dir(f.Path); ; d = filepath.Dir(d) {
			if _, serr := os.Stat(d); serr == nil || filepath.Dir(d) == d {
				break
			}
			chain = append([]string{d}, chain...)
		}
		f.MadeDirs = append(f.MadeDirs, chain...)
		if err := r.store(saved); err != nil {
			return notPublished{fmt.Errorf("cannot record gh's config change, so it was not made: %w", err)}
		}
		for _, d := range chain {
			if err := os.Mkdir(d, 0o755); err != nil {
				return notPublished{fmt.Errorf("cannot make gh's config directory %s: %w", d, err)}
			}
		}
	} else if err := r.store(saved); err != nil {
		return notPublished{fmt.Errorf("cannot record gh's config change, so it was not made: %w", err)}
	}
	if err := publish(f.Path, []byte(next), mode, was); err != nil {
		return err
	}
	out, err := runGh(filepath.Dir(f.Path), "config", "get", "http_unix_socket")
	if err != nil {
		return fmt.Errorf("gh's config file was written, but gh could not confirm the socket it reads from %s: %w", f.Path, err)
	}
	if strings.TrimSpace(out) != sock {
		return fmt.Errorf("gh does not read the socket that was written to %s (it reports %q)", f.Path, strings.TrimSpace(out))
	}
	return nil
}

// restoreGh puts gh's setting back in the config file that was saved, never in whatever file the environment
// names now. When nothing has changed that file since routing wrote it, the original bytes, symbolic link, or
// absence of the file come back exactly. When something has, or when the write's outcome is unknown because
// the record of it was never made, only the one http_unix_socket line is put back or removed and everything
// else stays, so an originally absent key is absent again rather than empty. A state that cannot be resolved
// this way is an error, which keeps the saved record for a retry.
func (r *Router) restoreGh(saved *Saved) error {
	f := saved.GhFile
	if f == nil || !filepath.IsAbs(f.Path) {
		return errors.New("gh's saved config file record is missing or relative, so its setting cannot be changed exactly")
	}
	// No record of a write having been decided on means gh's file was never touched by routing, so there is
	// nothing to undo and nothing of gh's to rewrite.
	if f.OurLine == "" {
		return nil
	}
	_ = os.Remove(f.Path + tmpSuffix) // what a write or restore stopped before its rename left
	cur, err := readGhState(f.Path)
	if err != nil {
		return err
	}
	switch {
	case cur.isLink:
		if f.LinkTarget != "" && cur.link == f.LinkTarget {
			return nil // the original symbolic link is already in place
		}
		return fmt.Errorf("gh's config file %s is now a symbolic link to %q, not the file that was saved; nothing was changed", f.Path, cur.link)
	case cur.missing && !f.Existed:
		return removeNewDirs(f) // the write never happened or was already undone; take away any directory made for it
	case cur.missing:
		// The file routing wrote has been taken away by someone else; recreating it would be their
		// setting overwritten, not ours restored.
		r.logf("gh's config file is gone, so it was left as it is")
		return nil
	case f.LinkTarget == "" && f.Existed && bytes.Equal(cur.b, f.Bytes):
		return nil // already as it was
	case f.PostSum != "" && fileSum(cur.b) == f.PostSum:
		switch {
		case f.LinkTarget != "":
			return publishLink(f.Path, f.LinkTarget, cur)
		case !f.Existed:
			if err := os.Remove(f.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
			return removeNewDirs(f)
		}
		return publish(f.Path, f.Bytes, cur.mode, cur)
	}
	// Only the setting routing wrote is put back, and only through the one plain line this file reader can edit
	// exactly. Anything else is judged by what gh itself reads from the saved directory: a setting that no
	// longer selects routing's socket belongs to someone else and stays; one that still does, in a form that
	// cannot be edited exactly (another spelling of the key or value), keeps the record for a retry.
	text := string(cur.b)
	lines := strings.Split(text, "\n")
	idx := ghKeyLines(lines)
	ours := ghValue(f.OurLine)
	if ghAmbiguous(text) || len(idx) != 1 || ghValue(lines[idx[0]]) != ours {
		eff, gerr := runGh(filepath.Dir(f.Path), "config", "get", "http_unix_socket")
		if gerr != nil {
			return fmt.Errorf("gh's config file cannot be checked for routing's socket (%v), so it was not restored; run `satmux-flight off` again", gerr)
		}
		if strings.TrimSpace(eff) != ours {
			if f.LinkTarget != "" {
				r.logf("gh's config copy changed and its http_unix_socket is not the setting routing wrote, so it was left as it is (original symbolic link -> %s was not restored)", f.LinkTarget)
			} else {
				r.logf("gh's http_unix_socket is not the setting routing wrote, so it was left as it is")
			}
			return nil
		}
		return errors.New("gh's config file still selects routing's socket in a form that cannot be edited exactly, so it was not restored; fix it by hand and run `satmux-flight off` again")
	}
	next, err := withKeyLine(text, f.KeyLine)
	if err != nil {
		return fmt.Errorf("gh's config file cannot be restored exactly (%v); fix it by hand and run `satmux-flight off` again", err)
	}
	// A spelling of the key that no text scan sees (an escaped key) can sit beside the plain line, so the edit is
	// tried in a scratch directory first: gh must read back the original setting from it, or nothing is written.
	if err := ghReadsOriginal(next, f.KeyLine); err != nil {
		if errors.Is(err, errGhTimeout) {
			return fmt.Errorf("gh did not answer in time, so its config file was left as it is and the record is kept (other settings may already be restored); run `satmux-flight off` again: %w", err)
		}
		return fmt.Errorf("gh's config file would still not hold its original socket setting after the edit (%v), so it was not restored; fix it by hand and run `satmux-flight off` again", err)
	}
	if err := publish(f.Path, []byte(next), cur.mode, cur); err != nil {
		return err
	}
	if f.LinkTarget != "" {
		r.logf("gh's config copy changed during the session; only its http_unix_socket line was put back and the original symbolic link (-> %s) was not restored over your edits", f.LinkTarget)
	} else {
		r.logf("gh's config file changed during the session; only its http_unix_socket line was put back")
	}
	return nil
}

// ghReadsOriginal reports an error unless gh, reading text, sees the setting that keyLine held (an empty keyLine
// means the key was absent). gh reads a private copy in a mode-0700 scratch directory that is removed afterwards,
// so the person's file is never the one gh is pointed at.
func ghReadsOriginal(text, keyLine string) error {
	dir, err := os.MkdirTemp("", "satmux-gh-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := os.WriteFile(filepath.Join(dir, "config.yml"), []byte(text), 0o600); err != nil {
		return err
	}
	out, err := runGh(dir, "config", "get", "http_unix_socket")
	if err != nil {
		return err
	}
	if want := ghValue(keyLine); strings.TrimSpace(out) != want {
		return fmt.Errorf("gh reads %q, expected %q", strings.TrimSpace(out), want)
	}
	return nil
}

// removeNewDirs takes away the directories routing recorded making, deepest first. Rmdir only removes an empty
// directory and never a file or link, so an entry that was replaced or filled is left as it is and ends the walk
// without error. Any other failure is returned so the record is kept for a retry.
func removeNewDirs(f *ghFile) error {
	for i := len(f.MadeDirs) - 1; i >= 0; i-- {
		switch err := syscall.Rmdir(f.MadeDirs[i]); {
		case err == nil, errors.Is(err, syscall.ENOENT):
		case errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, syscall.EEXIST), errors.Is(err, syscall.ENOTDIR):
			return nil
		default:
			return fmt.Errorf("cannot remove the directory %s that was made for gh's config: %w", f.MadeDirs[i], err)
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
		} else if cur, gerr := gitGet(); gerr != nil {
			err = gerr
		} else if cur.Set {
			_, err = run("git", "config", "--global", "--unset", "http.proxy")
		}
		if err != nil {
			errs = append(errs, err)
		}
	}
	if saved.Gh != nil {
		if err := r.restoreGh(saved); err != nil {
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

// ours reports whether one proxy setting is exactly what Enable installs for its kind: 127.0.0.1 and the
// client's HTTP port for web and secure web, 127.0.0.1 and its SOCKS port for SOCKS (ports is {http, socks}).
// Anything else, including another port or kind and "localhost", belongs to someone else and is never touched.
func ours(kind string, p sysproxy.Proxy, ports []int) bool {
	if !p.Enabled || p.Host != "127.0.0.1" || len(ports) != 2 {
		return false
	}
	if kind == "socksfirewallproxy" {
		return p.Port == ports[1]
	}
	return p.Port == ports[0]
}

var proxyLabel = map[string]string{"webproxy": "http", "securewebproxy": "https", "socksfirewallproxy": "socks"}

// LocalProxies lists network services whose proxy points at one of ports on this machine, whether or not
// satmux-flight put it there: the cause of "everything is down" when the client is not running.
func LocalProxies(ports []int) ([]string, error) { return LocalProxiesFor(ports, nil) }

// eligible says whether recovery may switch off settings on a service: it must be one the session recorded
// (only nil means no limit, for diagnostics) and carry no password, since a proxy with authentication is a
// replacement this tool never wrote and cannot be restored.
// A failed read of the password flag is an error, never "not eligible": recovery must report it and keep its
// record so a retry can try the service again.
func eligible(service string, only []string) (bool, error) {
	if only == nil {
		return true, nil
	}
	if !slices.Contains(only, service) {
		return false, nil
	}
	auth, err := authenticated(service)
	if err != nil {
		return false, fmt.Errorf("cannot tell whether %s has a proxy password: %w", service, err)
	}
	return !auth, nil
}

// LocalProxiesFor (its error lists services it could not read or check, beside the matches it did find) is LocalProxies limited, when only is not nil, to the settings recovery could switch off
// (see eligible), so a diagnostic never offers cleanup of what cleanup would leave alone.
func LocalProxiesFor(ports []int, only []string) ([]string, error) {
	svcs, err := Services()
	if err != nil {
		return nil, err
	}
	var out []string
	var errs []error
	for _, s := range svcs {
		ok, err := eligible(s, only)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue
		}
		snap, err := sysproxy.Snapshot(s)
		if err != nil {
			errs = append(errs, fmt.Errorf("cannot read the proxy settings of %s: %w", s, err))
			continue
		}
		for _, p := range []struct {
			kind string
			p    sysproxy.Proxy
		}{{"webproxy", snap.Web}, {"securewebproxy", snap.Secure}, {"socksfirewallproxy", snap.SOCKS}} {
			if ours(p.kind, p.p, ports) {
				out = append(out, fmt.Sprintf("%s %s %s:%d", s, proxyLabel[p.kind], p.p.Host, p.p.Port))
			}
		}
	}
	return out, errors.Join(errs...)
}

// ClearStale switches off every proxy setting that exactly matches what Enable installs (see ours), for the case where
// satmux-flight's saved settings are gone but a proxy still points at a client that is not running. The
// caller must have checked that no client answers. only, when not nil, limits it to those services. It leaves proxies that point anywhere else alone.
func ClearStale(ports []int, only []string) (int, error) {
	svcs, err := Services()
	if err != nil {
		return 0, err
	}
	n := 0
	var errs []error
	for _, s := range svcs {
		ok, err := eligible(s, only)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !ok {
			continue // not a service the session changed, or a replacement with a password: not its to clear
		}
		snap, err := sysproxy.Snapshot(s)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, k := range []struct {
			kind string
			p    sysproxy.Proxy
		}{{"webproxy", snap.Web}, {"securewebproxy", snap.Secure}, {"socksfirewallproxy", snap.SOCKS}} {
			if ours(k.kind, k.p, ports) {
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
