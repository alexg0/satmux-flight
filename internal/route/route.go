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
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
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

type madeDir struct {
	Path string `json:"path"`
	ID   string `json:"id"`
}

// ghFile is gh's config file as it was before routing. gh answers "" both for an unset key and for one set to
// empty, and writes a whole default file when none exists, so exact restoration works on the file: it keeps the
// original bytes, and PostSum identifies the file as gh left it after routing wrote the socket.
type ghFile struct {
	Path string `json:"path"`
	// LinkTarget, when non-empty, is the raw target of the symbolic link that stood at Path when routing started.
	// Enable replaces that link with a temporary regular-file copy (leaving the symlink target untouched) and
	// Restore puts the original symbolic link back atomically while the copy is still ours.
	LinkTarget string `json:"link_target,omitempty"`
	// LinkID is the device and inode of the original symbolic link before Enable replaced it.
	LinkID  string `json:"link_id,omitempty"`
	Existed bool   `json:"existed"`
	Mode    uint32 `json:"mode,omitempty"`
	Bytes   []byte `json:"bytes,omitempty"`
	// KeyLine is the http_unix_socket line exactly as it was ("" when the key was absent), so an edited file can
	// still get that one line back, or lose it, without touching the rest.
	KeyLine string `json:"key_line,omitempty"`
	// OurLine is the line routing writes, recorded before the write: a restore puts the original line back only
	// over this one, so a setting someone else wrote is left as it is, whether or not the write was recorded.
	OurLine string `json:"our_line,omitempty"`
	// FileID is the device and inode of the file that was saved; a later file with the same bytes and another
	// identity is not the original.
	FileID string `json:"file_id,omitempty"`
	// PostSum is the checksum of the bytes routing writes, recorded before the write, so a file that matches it
	// is known to be ours and a file that does not has been edited since.
	PostSum string `json:"post_sum,omitempty"`
	// PostID is the device and inode of the file routing published, recorded with the staging file before it is
	// published: a file with the same bytes and another identity is a copy someone else put there.
	PostID string `json:"post_id,omitempty"`
	// MadeDirs are the directories this attempt made for a file that did not exist, highest first, each with
	// the identity it had right after it was made. Only these are ever removed.
	MadeDirs []madeDir `json:"made_dirs,omitempty"`
	// RealDir is the config directory with every symbolic link resolved, as it was when routing started. A path
	// that resolves elsewhere later, or a leaf that has become a link, is not the file that was saved.
	RealDir string `json:"real_dir,omitempty"`
	// AncDir and AncID name the deepest directory that existed when routing started and its device and inode: a
	// different directory at the same pathname resolves to the same RealDir but not to the same identity.
	// DirID is the same for the config directory itself once routing has made it.
	AncDir string `json:"anc_dir,omitempty"`
	AncID  string `json:"anc_id,omitempty"`
	DirID  string `json:"dir_id,omitempty"`
	// Scratch is the temporary file of the write in progress, named at random and recorded before it is
	// created; ScratchSum is the checksum of what is written to it. Recovery removes a file at that name only
	// when its contents match, so a file that was never ours is not taken for ours.
	// ScratchID is the device and inode of the file the write created, recorded right after the exclusive create:
	// a replacement at the same name has the same contents at best, never the same inode.
	Scratch    string `json:"scratch,omitempty"`
	ScratchSum string `json:"scratch_sum,omitempty"`
	// ScratchLen is how many bytes the write will put in it: a file of the recorded inode that is shorter was
	// stopped part-way, which is the session's own incomplete staging and not an unknown entry.
	ScratchID  string `json:"scratch_id,omitempty"`
	ScratchLen int    `json:"scratch_len,omitempty"`
	// ScratchLinkTarget is set when Scratch is a staged symbolic link (used while restoring LinkTarget), so
	// recovery verifies the link target and never mistakes a foreign symbolic link for a staged file.
	ScratchLinkTarget string `json:"scratch_link_target,omitempty"`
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
		linkID := fileID(lfi)
		if linkID == "" {
			return skip(path, "", "symbolic link cannot be identified", nil)
		}
		linkTarget, rerr := os.Readlink(path)
		if rerr != nil {
			return skip(path, "", "symbolic link cannot be read", rerr)
		}
		realDir, derr := realParent(path)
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
		f.LinkID = linkID
	}
	if f.RealDir, err = realParent(f.Path); err != nil {
		if isLink {
			return skip(path, targetPath, "config directory cannot be resolved", err)
		}
		return refuse(path, targetPath, "config directory cannot be resolved", err, false)
	}
	if f.AncDir, f.AncID, err = existingAncestor(f.RealDir); err != nil {
		if isLink {
			return skip(path, targetPath, "config directory cannot be identified", err)
		}
		return refuse(path, targetPath, "config directory cannot be identified", err, false)
	}
	var text string
	b, was, rerr := readDest(readPath)
	if rerr != nil {
		if isLink {
			return skip(path, targetPath, "symbolic link target cannot be read", rerr)
		}
		return refuse(path, targetPath, "config file unreadable", rerr, false)
	}
	if isLink && was.missing {
		return skip(path, targetPath, "symbolic link target does not exist", os.ErrNotExist)
	}
	if !was.missing {
		f.Existed, f.Bytes, text, f.FileID, f.Mode = true, b, string(b), was.id, was.mode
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

// realParent resolves every symbolic link in a file's directory, or in its deepest existing ancestor when the
// directory is not made yet, and appends the part that does not exist.
func realParent(path string) (string, error) {
	d, rest := filepath.Dir(path), ""
	for {
		if real, err := filepath.EvalSymlinks(d); err == nil {
			return filepath.Join(real, rest), nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		if filepath.Dir(d) == d {
			return "", errors.New("no existing ancestor")
		}
		rest = filepath.Join(filepath.Base(d), rest)
		d = filepath.Dir(d)
	}
}

// ghTarget refuses a saved config path that no longer names the file that was saved: a leaf that has become a
// symbolic link, or a directory chain that now resolves somewhere else. Writes and restores go through it, and
// a refusal keeps the saved record.
func ghTarget(f *ghFile) error {
	if f == nil || !filepath.IsAbs(f.Path) || f.RealDir == "" || f.AncID == "" {
		return errors.New("gh's saved config file record is missing, relative or unverified, so its setting cannot be changed exactly")
	}
	if f.LinkTarget != "" {
		if f.LinkID == "" {
			return errors.New("gh's saved config symbolic link record is missing or unverified, so its setting cannot be changed exactly")
		}
		if dfi, derr := os.Stat(f.RealDir); derr != nil || !dfi.IsDir() || !ownedByMe(dfi) {
			return fmt.Errorf("gh's config directory %s is no longer a directory owned by you; nothing was changed", f.RealDir)
		}
	} else if fi, err := os.Lstat(f.Path); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("gh's config file %s is now a symbolic link, not the file that was saved; nothing was changed", f.Path)
	}
	real, err := realParent(f.Path)
	if err != nil {
		return fmt.Errorf("cannot resolve gh's config directory: %w", err)
	}
	if real != f.RealDir {
		return fmt.Errorf("gh's config directory now resolves to %s, not %s where it was saved; nothing was changed", real, f.RealDir)
	}
	if id, err := dirID(f.AncDir); err != nil || id != f.AncID {
		return fmt.Errorf("%s is no longer the directory it was when gh's setting was saved; nothing was changed", f.AncDir)
	}
	if _, serr := os.Stat(f.RealDir); f.DirID != "" && !errors.Is(serr, os.ErrNotExist) {
		// A missing directory is the one routing made and already took away on an earlier, partly failed
		// restore; one that exists must still be that directory.
		if id, err := dirID(f.RealDir); err != nil || id != f.DirID {
			return fmt.Errorf("%s is no longer the directory routing made for gh's config; nothing was changed", f.RealDir)
		}
	}
	return nil
}

// fileID names a file by device and inode.
func fileID(fi os.FileInfo) string {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

// dirID names a directory by device and inode, which a replacement at the same pathname does not share.
func dirID(path string) (string, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return "", err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok || !fi.IsDir() {
		return "", fmt.Errorf("%s is not a directory that can be identified", path)
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino), nil
}

// existingAncestor returns the deepest existing directory at or above dir, and its identity.
func existingAncestor(dir string) (string, string, error) {
	for d := dir; ; d = filepath.Dir(d) {
		if id, err := dirID(d); err == nil {
			return d, id, nil
		} else if !errors.Is(err, os.ErrNotExist) || filepath.Dir(d) == d {
			return "", "", err
		}
	}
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

// ghInterrupt is a test seam: it is called at the named points of the first write so a test can stop the
// process exactly there, as a crash would.
var ghInterrupt = func(stage string) {}

// scratchName is a test seam for the random name of a write's temporary file.
var scratchName = defaultScratchName

func defaultScratchName(path string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // the system's random source is unavailable; nothing safe can be named
	}
	return path + ".satmux-flight-" + hex.EncodeToString(b[:])
}

// destState is what the config file was when a write or removal was decided: no entry at all, or a regular
// file with this identity (device and inode) and checksum. It is checked again just before the file is replaced
// or removed, so a replacement that holds the same bytes, or a link where no file was expected, is not mistaken
// for it.
type destState struct {
	missing    bool
	symlink    bool
	linkTarget string
	id, sum    string
	mode       uint32
}

// readDest reads the config file and describes it from one open file: the bytes and the identity come from the
// same descriptor, and the path must still name that file afterwards. A link, a non-regular entry or a file that
// changed under the read is an error; an absent file is a state, not an error.
func readDest(path string) ([]byte, destState, error) {
	changed := fmt.Errorf("gh's config file %s changed while it was being read, so it was left as it is; run `satmux-flight off` again", path)
	fh, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if errors.Is(err, os.ErrNotExist) {
		return nil, destState{missing: true}, nil
	}
	if err != nil {
		return nil, destState{}, fmt.Errorf("cannot read gh's config file %s: %w", path, err)
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil, destState{}, fmt.Errorf("gh's config file %s is not a regular file, so it was left as it is", path)
	}
	ghInterrupt("read-open")
	b, err := io.ReadAll(fh)
	if err != nil {
		return nil, destState{}, fmt.Errorf("cannot read gh's config file %s: %w", path, err)
	}
	if now, lerr := os.Lstat(path); lerr != nil || fileID(now) != fileID(fi) || now.Mode().Perm() != fi.Mode().Perm() {
		return nil, destState{}, changed
	}
	return b, destState{id: fileID(fi), sum: fileSum(b), mode: uint32(fi.Mode().Perm())}, nil
}

// check reads the destination again, by the same single-descriptor rule, and refuses anything but the state
// that was decided on.
func (d destState) check(path string) error {
	changed := fmt.Errorf("gh's config file %s changed while this was being done, so it was left as it is; run `satmux-flight off` again", path)
	if d.symlink {
		lfi, err := os.Lstat(path)
		if err != nil || lfi.Mode()&os.ModeSymlink == 0 || d.id == "" || fileID(lfi) != d.id || !ownedByMe(lfi) {
			return changed
		}
		if lt, err := os.Readlink(path); err != nil || lt != d.linkTarget {
			return changed
		}
		return nil
	}
	_, now, err := readDest(path)
	switch {
	case err != nil:
		return err
	case d.missing && now.missing:
		return nil
	case d.missing || now.missing || d.id == "" || now.id != d.id || now.sum != d.sum || now.mode != d.mode:
		return changed
	}
	return nil
}

// notPublished marks a failure of gh's config write that happened before the file was changed in any way.
type notPublished struct{ error }

func (n notPublished) Unwrap() error { return n.error }

// replaceFile writes data to a temporary file beside path and renames it over, so an interrupted write never
// leaves a truncated config file. The temporary name and the checksum of its contents are recorded (store)
// before the file is created, and the file is created exclusively: a name that is already taken is not ours, is
// left alone and is replaced in the record by a fresh one before anything is written. After a failed write it
// removes only the file it created, and says so when it cannot.
func replaceFile(f *ghFile, data []byte, mode os.FileMode, store func() error, was destState) error {
	var w *os.File
	for try := 0; ; try++ {
		f.Scratch, f.ScratchSum, f.ScratchID, f.ScratchLen, f.ScratchLinkTarget = scratchName(f.Path), fileSum(data), "", len(data), ""
		if err := store(); err != nil {
			return notPublished{fmt.Errorf("cannot record the temporary file for gh's config, so nothing was written: %w", err)}
		}
		var err error
		if w, err = os.OpenFile(f.Scratch, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode); err == nil {
			break
		} else if !errors.Is(err, os.ErrExist) || try >= 4 {
			f.Scratch, f.ScratchSum, f.ScratchID = "", "", ""
			_ = store()
			return notPublished{fmt.Errorf("cannot create a temporary file beside gh's config: %w", err)}
		}
	}
	// drop removes the file this write created, but only while the name still holds that same file (by inode): a
	// replacement put there meanwhile is not ours to remove.
	drop := func(cause error) error {
		if fi, lerr := os.Lstat(f.Scratch); lerr == nil && f.ScratchID != "" && fileID(fi) == f.ScratchID && fi.Mode().IsRegular() {
			if rerr := os.Remove(f.Scratch); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
				return errors.Join(cause, fmt.Errorf("the temporary file %s could not be removed: %w", f.Scratch, rerr))
			}
		} else if lerr == nil || !errors.Is(lerr, os.ErrNotExist) {
			return errors.Join(cause, fmt.Errorf("%s is no longer the temporary file this write created, so it was left alone", f.Scratch))
		}
		return notPublished{cause}
	}
	ghInterrupt("after-create")
	if fi, serr := w.Stat(); serr == nil {
		f.ScratchID = fileID(fi)
	}
	if f.ScratchID == "" {
		w.Close()
		return drop(errors.New("cannot identify the temporary file created beside gh's config"))
	}
	if err := store(); err != nil {
		w.Close()
		return drop(fmt.Errorf("cannot record the temporary file for gh's config, so nothing was written: %w", err))
	}
	ghInterrupt("before-write")
	half := len(data) / 2
	_, err := w.Write(data[:half])
	ghInterrupt("mid-write")
	if err == nil {
		_, err = w.Write(data[half:])
	}
	// The mode is applied through the open file, not by name, so it can never land on a replacement.
	if err == nil {
		err = w.Chmod(mode)
	}
	if cerr := w.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return drop(err)
	}
	ghInterrupt("before-rename")
	// The staged file is verified first, then the destination, then the identity of the staging name once more,
	// so the destination check is the last one before publication. Only the file this write created, still
	// holding exactly what was written with the intended permissions, is published.
	if _, st, serr := readDest(f.Scratch); serr != nil || st.missing || st.id != f.ScratchID || st.sum != f.ScratchSum || st.mode != uint32(mode.Perm()) {
		return drop(fmt.Errorf("%s no longer holds what this write staged, so gh's config was not replaced", f.Scratch))
	}
	// A config edited since it was read is not replaced: that edit is not ours to lose.
	if err := was.check(f.Path); err != nil {
		return drop(err)
	}
	if fi, lerr := os.Lstat(f.Scratch); lerr != nil || !fi.Mode().IsRegular() || fileID(fi) != f.ScratchID {
		return drop(fmt.Errorf("%s is no longer the temporary file this write created, so gh's config was not replaced", f.Scratch))
	}
	ghInterrupt("before-publish")
	if was.missing {
		// No file was expected: a hard link cannot replace one that appeared meanwhile, as a rename would.
		if err := os.Link(f.Scratch, f.Path); err != nil {
			return drop(fmt.Errorf("gh's config file %s appeared or cannot be created, so it was left as it is: %w", f.Path, err))
		}
		ghInterrupt("after-link")
		if fi, lerr := os.Lstat(f.Scratch); lerr != nil || !fi.Mode().IsRegular() || fileID(fi) != f.ScratchID {
			return fmt.Errorf("gh's config was written but %s is no longer the temporary file this write created, so it was left alone; check it and run `satmux-flight off`", f.Scratch)
		}
		if err := os.Remove(f.Scratch); err != nil {
			return fmt.Errorf("gh's config was written but its temporary file %s could not be removed: %w", f.Scratch, err)
		}
	} else if err := os.Rename(f.Scratch, f.Path); err != nil {
		return drop(err)
	}
	// What was published is read back: a staged file changed in place after it was verified cannot be stopped
	// from here, but it is reported rather than taken for what was written.
	if _, st, serr := readDest(f.Path); serr != nil || st.missing || st.id != f.ScratchID || st.sum != f.ScratchSum || st.mode != uint32(mode.Perm()) {
		return fmt.Errorf("%s does not hold exactly what this write staged, so it was published over by something else; check it and run `satmux-flight off`", f.Path)
	}
	ghInterrupt("after-rename")
	return nil
}

// replaceWithSymlink atomically replaces the temporary config copy at f.Path with a symbolic link pointing to
// f.LinkTarget, using the same exclusive staging and identity verification as replaceFile.
func replaceWithSymlink(f *ghFile, store func() error, was destState) error {
	for try := 0; ; try++ {
		f.Scratch, f.ScratchSum, f.ScratchID, f.ScratchLen, f.ScratchLinkTarget = scratchName(f.Path), "", "", 0, f.LinkTarget
		if err := store(); err != nil {
			return notPublished{fmt.Errorf("cannot record the temporary symbolic link for gh's config, so nothing was written: %w", err)}
		}
		if err := os.Symlink(f.LinkTarget, f.Scratch); err == nil {
			break
		} else if !errors.Is(err, os.ErrExist) || try >= 4 {
			f.Scratch, f.ScratchLinkTarget = "", ""
			_ = store()
			return notPublished{fmt.Errorf("cannot create a temporary symbolic link beside gh's config: %w", err)}
		}
	}
	drop := func(cause error) error {
		if fi, lerr := os.Lstat(f.Scratch); lerr == nil && f.ScratchID != "" && fi.Mode()&os.ModeSymlink != 0 && fileID(fi) == f.ScratchID && ownedByMe(fi) {
			if lt, rerr := os.Readlink(f.Scratch); rerr == nil && lt == f.LinkTarget {
				if rerr := os.Remove(f.Scratch); rerr != nil && !errors.Is(rerr, os.ErrNotExist) {
					return errors.Join(cause, fmt.Errorf("the temporary symbolic link %s could not be removed: %w", f.Scratch, rerr))
				}
				return notPublished{cause}
			}
		}
		if _, lerr := os.Lstat(f.Scratch); lerr == nil || !errors.Is(lerr, os.ErrNotExist) {
			return errors.Join(cause, fmt.Errorf("%s is no longer the temporary symbolic link this restore created, so it was left alone", f.Scratch))
		}
		return notPublished{cause}
	}
	ghInterrupt("after-create")
	if fi, serr := os.Lstat(f.Scratch); serr == nil && fi.Mode()&os.ModeSymlink != 0 {
		f.ScratchID = fileID(fi)
	}
	if f.ScratchID == "" {
		return drop(errors.New("cannot identify the temporary symbolic link created beside gh's config"))
	}
	if err := store(); err != nil {
		return drop(fmt.Errorf("cannot record the temporary symbolic link for gh's config, so nothing was written: %w", err))
	}
	ghInterrupt("before-rename")
	if fi, lerr := os.Lstat(f.Scratch); lerr != nil || fi.Mode()&os.ModeSymlink == 0 || fileID(fi) != f.ScratchID || !ownedByMe(fi) {
		return drop(fmt.Errorf("%s is no longer the temporary symbolic link this restore created, so gh's config was not replaced", f.Scratch))
	}
	if lt, rerr := os.Readlink(f.Scratch); rerr != nil || lt != f.LinkTarget {
		return drop(fmt.Errorf("%s no longer points to %q, so gh's config was not replaced", f.Scratch, f.LinkTarget))
	}
	if err := was.check(f.Path); err != nil {
		return drop(err)
	}
	ghInterrupt("before-publish")
	if err := os.Rename(f.Scratch, f.Path); err != nil {
		return drop(err)
	}
	if fi, lerr := os.Lstat(f.Path); lerr != nil || fi.Mode()&os.ModeSymlink == 0 || fileID(fi) != f.ScratchID {
		return fmt.Errorf("%s does not hold the symbolic link this restore staged; check it and run `satmux-flight off`", f.Path)
	}
	if lt, rerr := os.Readlink(f.Path); rerr != nil || lt != f.LinkTarget {
		return fmt.Errorf("%s does not point to %q after restore; check it and run `satmux-flight off`", f.Path, f.LinkTarget)
	}
	ghInterrupt("after-rename")
	return nil
}

// removeScratch takes away the temporary file (or staged symbolic link) of an interrupted write, but only the
// very entry that write created. A replacement with identical contents, a different type, a foreign symbolic
// link, or a name whose creation was never recorded is not ours: it is left alone and stops the restore.
func removeScratch(f *ghFile) error {
	if f.Scratch == "" {
		return nil
	}
	fi, err := os.Lstat(f.Scratch)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("the temporary file %s cannot be checked, so gh's setting is not restored: %w", f.Scratch, err)
	}
	notOurs := fmt.Errorf("%s is not the temporary file this session wrote, so it was left alone and gh's setting is not restored; remove it by hand if it is yours, then run `satmux-flight off` again", f.Scratch)
	if f.ScratchLinkTarget != "" {
		if f.ScratchID == "" && fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s was left by a restore stopped before it could be recorded, so it cannot be told from another program's symbolic link and was left alone; remove it by hand if it is yours, then run `satmux-flight off` again", f.Scratch)
		}
		if fi.Mode()&os.ModeSymlink == 0 || fileID(fi) != f.ScratchID || !ownedByMe(fi) {
			return notOurs
		}
		if lt, rerr := os.Readlink(f.Scratch); rerr != nil || lt != f.ScratchLinkTarget {
			return notOurs
		}
		if err := os.Remove(f.Scratch); err != nil {
			return fmt.Errorf("the temporary symbolic link %s could not be removed, so gh's setting is not restored: %w", f.Scratch, err)
		}
		return nil
	}
	if f.ScratchID == "" && fi.Mode().IsRegular() {
		// A stop between creating the file and recording its identity: the file cannot be told from another
		// program's, so it is not removed.
		return fmt.Errorf("%s was left by a write stopped before it could be recorded, so it cannot be told from another program's file and was left alone; if it is empty and yours, remove it by hand, then run `satmux-flight off` again", f.Scratch)
	}
	if !fi.Mode().IsRegular() || fileID(fi) != f.ScratchID {
		return notOurs
	}
	b, err := os.ReadFile(f.Scratch)
	if err != nil {
		return fmt.Errorf("the temporary file %s cannot be checked, so gh's setting is not restored: %w", f.Scratch, err)
	}
	// Our own file stopped before its data was complete is removed too; one that is complete must hold exactly
	// the recorded bytes.
	if fileSum(b) != f.ScratchSum && len(b) >= f.ScratchLen {
		return notOurs
	}
	if err := os.Remove(f.Scratch); err != nil {
		return fmt.Errorf("the temporary file %s could not be removed, so gh's setting is not restored: %w", f.Scratch, err)
	}
	return nil
}

// writeGhSocket sets gh's http_unix_socket in the saved config file. The file is written here, not by gh, so
// the bytes are known before the write and their checksum is recorded first: whatever stops the process
// afterwards, restore can tell the file is routing's own, or that the write never happened. When gh's config
// started as a symbolic link, this writes a temporary regular-file copy over the link path without modifying
// the symlink target, and restore puts the original symbolic link back.
func (r *Router) writeGhSocket(saved *Saved, sock string, fresh bool) error {
	f := saved.GhFile
	if err := ghTarget(f); err != nil {
		return notPublished{err}
	}
	ghInterrupt("before-read")
	var cur []byte
	var was destState
	var err error
	mode := os.FileMode(0o600)
	if f.LinkTarget != "" {
		lfi, lerr := os.Lstat(f.Path)
		switch {
		case lerr == nil && lfi.Mode()&os.ModeSymlink != 0:
			if fileID(lfi) != f.LinkID || !ownedByMe(lfi) {
				return notPublished{fmt.Errorf("gh's config symbolic link %s changed after its original was saved, so it was not changed; run `satmux-flight up` again", f.Path)}
			}
			lt, rerr := os.Readlink(f.Path)
			if rerr != nil || lt != f.LinkTarget {
				return notPublished{fmt.Errorf("gh's config symbolic link %s changed target after its original was saved, so it was not changed; run `satmux-flight up` again", f.Path)}
			}
			resolved, eerr := filepath.EvalSymlinks(f.Path)
			if eerr != nil {
				return notPublished{fmt.Errorf("gh's config symbolic link %s can no longer be resolved: %w", f.Path, eerr)}
			}
			tb, twas, rerr := readDest(resolved)
			if rerr != nil {
				return notPublished{rerr}
			}
			if twas.missing || !bytes.Equal(tb, f.Bytes) || twas.id != f.FileID || twas.mode != f.Mode {
				return notPublished{fmt.Errorf("gh's config target %s changed after its original was saved, so it was not changed; run `satmux-flight up` again", resolved)}
			}
			cur = tb
			was = destState{symlink: true, id: f.LinkID, linkTarget: f.LinkTarget}
		case !fresh:
			cur, was, err = readDest(f.Path)
			if err != nil {
				return notPublished{err}
			}
			if !was.missing {
				mode = os.FileMode(was.mode)
			}
		default:
			return notPublished{fmt.Errorf("gh's config symbolic link %s changed after its original was saved, so it was not changed; run `satmux-flight up` again", f.Path)}
		}
	} else {
		cur, was, err = readDest(f.Path)
		if err != nil {
			return notPublished{err}
		}
		missing := was.missing
		// The first write is made only over the file that was saved: an edit since then would be replaced by the
		// older snapshot when routing is undone.
		if fresh && (missing == f.Existed || (!missing && (!bytes.Equal(cur, f.Bytes) || was.id != f.FileID || was.mode != f.Mode))) {
			return notPublished{fmt.Errorf("gh's config file %s changed after its original was saved, so it was not changed; run `satmux-flight up` again", f.Path)}
		}
		if !missing {
			mode = os.FileMode(was.mode) // a permission change made meanwhile is kept
		}
	}
	missing := was.missing
	f.OurLine = socketLine(sock)
	next, err := withKeyLine(string(cur), socketLine(sock))
	if err != nil {
		return notPublished{err}
	}
	if !missing && next == string(cur) {
		return nil
	}
	if !missing && !was.symlink && f.PostSum != "" && fileSum(cur) != f.PostSum {
		f.PostSum = "" // edited since the last write: restore puts back the one line only
	} else {
		f.PostSum = fileSum([]byte(next))
	}
	if missing {
		// gh would create the directories too. Each is made here, one at a time and none that exists, so the
		// ones recorded are exactly those this attempt made and a directory that appears meanwhile is not ours.
		var chain []string
		for d := filepath.Dir(f.Path); ; d = filepath.Dir(d) {
			if _, serr := os.Stat(d); serr == nil || filepath.Dir(d) == d {
				break
			}
			chain = append([]string{d}, chain...)
		}
		if len(chain) > 0 {
			ghInterrupt("before-mkdir")
			for _, d := range chain {
				if err := os.Mkdir(d, 0o755); err != nil {
					return notPublished{fmt.Errorf("cannot make gh's config directory %s: %w", d, err)}
				}
				id, err := dirID(d)
				if err != nil {
					return notPublished{err}
				}
				f.MadeDirs = append(f.MadeDirs, madeDir{Path: d, ID: id})
				if err := r.store(saved); err != nil {
					return notPublished{err}
				}
				ghInterrupt("after-mkdir")
			}
			f.DirID = f.MadeDirs[len(f.MadeDirs)-1].ID
		}
	}
	if err := r.store(saved); err != nil {
		return notPublished{fmt.Errorf("cannot record gh's config change, so it was not made: %w", err)}
	}
	if err := replaceFile(f, []byte(next), mode, func() error { f.PostID = f.ScratchID; return r.store(saved) }, was); err != nil {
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
	// No record of a write having been decided on means gh's file was never touched by routing, so there is
	// nothing to undo and nothing of gh's to rewrite.
	if f != nil && f.OurLine == "" {
		return nil
	}
	if err := ghTarget(f); err != nil {
		return err
	}
	// A replacement stopped before its rename left its temporary file or link, which is removed only if ours.
	if err := removeScratch(f); err != nil {
		return err
	}
	if f.LinkTarget != "" {
		lfi, lerr := os.Lstat(f.Path)
		switch {
		case errors.Is(lerr, os.ErrNotExist):
			r.logf("gh's config file is gone, so it was left as it is")
			return nil
		case lerr != nil:
			return fmt.Errorf("cannot inspect gh's config file %s: %w", f.Path, lerr)
		case lfi.Mode()&os.ModeSymlink != 0:
			lt, rerr := os.Readlink(f.Path)
			if rerr == nil && lt == f.LinkTarget && ownedByMe(lfi) {
				return nil // original symbolic link is already in place (e.g. interrupted before rename)
			}
			return fmt.Errorf("gh's config file %s is now a symbolic link to %q, not %q as saved; nothing was changed", f.Path, lt, f.LinkTarget)
		}
	}
	cur, was, err := readDest(f.Path)
	if err != nil {
		return err
	}
	missing := was.missing
	switch {
	case missing && !f.Existed:
		return removeGhFile(f, was) // the write never happened; take away any directory made for it
	case f.LinkTarget == "" && !missing && f.Existed && bytes.Equal(cur, f.Bytes):
		return nil // already as it was
	case missing && f.Existed:
		// The file routing wrote has been taken away by someone else; recreating it would be their
		// setting overwritten, not ours restored.
		r.logf("gh's config file is gone, so it was left as it is")
		return nil
	case f.PostSum != "" && fileSum(cur) == f.PostSum && f.PostID != "" && was.id == f.PostID:
		if f.LinkTarget != "" {
			return replaceWithSymlink(f, func() error { return r.store(saved) }, was)
		}
		if !f.Existed {
			return removeGhFile(f, was)
		}
		return writeGhFile(r, saved, was)
	}
	// Only the setting routing wrote is put back, and only through the one plain line this file reader can edit
	// exactly. Anything else is judged by what gh itself reads from the saved directory: a setting that no
	// longer selects routing's socket belongs to someone else and stays; one that still does, in a form that
	// cannot be edited exactly (another spelling of the key or value), keeps the record for a retry.
	lines := strings.Split(string(cur), "\n")
	idx := ghKeyLines(lines)
	ours := ghValue(f.OurLine)
	if ghAmbiguous(string(cur)) || len(idx) != 1 || ghValue(lines[idx[0]]) != ours {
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
	next, err := withKeyLine(string(cur), f.KeyLine)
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
	mode := os.FileMode(0o600)
	if !missing {
		mode = os.FileMode(was.mode)
	}
	if err := replaceFile(f, []byte(next), mode, func() error { return r.store(saved) }, was); err != nil {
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
// means the key was absent). The text reaches gh through a named pipe in a scratch directory, so no copy of the
// person's config is written to disk and nothing is left behind to find if the check is interrupted; the
// directory holds only the empty pipe. The pipe is served once, then closed so gh sees end of file, and the
// result counts only if gh consumed the candidate: comment padding after it is larger than the pipe's buffer,
// so the writer can finish only after gh has read every byte of the candidate. The writer is always stopped and
// joined before this returns, so nothing still holds the candidate or the pipe afterwards.
func ghReadsOriginal(text, keyLine string) error {
	dir, err := os.MkdirTemp("", "satmux-gh-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	pipe := filepath.Join(dir, "config.yml")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		return err
	}
	ghInterrupt("verify-pipe")
	payload := []byte(text + "\n# " + strings.Repeat("padding after the candidate\n# ", 1<<15) + "\n")
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() { done <- servePipe(pipe, payload, stop) }()
	cmd, ctx, cancel, o, e := ghCommand(dir, "config", "get", "http_unix_socket")
	defer cancel()
	runErr := cmd.Run()
	close(stop)
	werr := <-done
	if runErr != nil {
		return fmt.Errorf("gh config get: %s: %w", strings.TrimSpace(e.String()), ghErr(ctx, runErr))
	}
	if werr != nil {
		return fmt.Errorf("gh did not read the whole candidate config: %w", werr)
	}
	if want := ghValue(keyLine); strings.TrimSpace(o.String()) != want {
		return fmt.Errorf("gh reads %q, expected %q", strings.TrimSpace(o.String()), want)
	}
	return nil
}

// servePipe writes payload to the pipe once, for the first reader that opens it, and returns when the write has
// completed, failed, or stop is closed. The pipe is opened and written without blocking, and both are retried
// every millisecond, because a blocking open or write cannot be cancelled when gh never reads.
func servePipe(pipe string, payload []byte, stop <-chan struct{}) error {
	fin := make(chan struct{})
	defer close(fin)
	var w *os.File
	for off := 0; ; {
		select {
		case <-stop:
			if w != nil {
				w.Close()
			}
			return errors.New("gh did not finish reading the pipe")
		default:
		}
		if w == nil {
			f, err := os.OpenFile(pipe, os.O_WRONLY|syscall.O_NONBLOCK, 0)
			switch {
			case err == nil:
				w = f
				// On Linux a write to a pipe waits in Go's poller and ignores the retry loop, so closing the
				// file is what cancels it; where the file is not pollable the loop's stop check does.
				go func() {
					select {
					case <-stop:
						f.Close()
					case <-fin:
					}
				}()
			case errors.Is(err, syscall.ENXIO):
				time.Sleep(time.Millisecond)
				continue
			default:
				return err
			}
		}
		n, err := w.Write(payload[off:])
		off += n
		switch {
		case off == len(payload):
			if err := w.Close(); err != nil && !errors.Is(err, os.ErrClosed) {
				return err
			}
			return nil
		case err == nil || errors.Is(err, syscall.EAGAIN):
			time.Sleep(time.Millisecond)
		default:
			w.Close()
			return err
		}
	}
}

// removeGhFile deletes the file routing created and any directory it had to make, when they are empty.
func removeGhFile(f *ghFile, was destState) error {
	if err := was.check(f.Path); err != nil {
		return err
	}
	// A destination known to be absent is not unlinked: whatever appears there now is not ours.
	if !was.missing {
		if err := os.Remove(f.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return removeNewDirs(f)
}

// removeNewDirs takes away the directories this attempt recorded making, deepest first. One already gone is
// skipped; one that is no longer a real directory with the recorded identity, or is not empty, is left as it is
// and ends the walk without error. Any other failure to remove is returned so the record is kept for a retry.
func removeNewDirs(f *ghFile) error {
	for i := len(f.MadeDirs) - 1; i >= 0; i-- {
		d := f.MadeDirs[i]
		fi, err := os.Lstat(d.Path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return fmt.Errorf("cannot check the directory %s that was made for gh's config: %w", d.Path, err)
		}
		if !fi.IsDir() || fileID(fi) != d.ID {
			return nil // not the directory this attempt made: left as it is
		}
		if err := syscall.Rmdir(d.Path); err != nil {
			if errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.ENOENT) {
				return nil
			}
			return fmt.Errorf("cannot remove the directory %s that was made for gh's config: %w", d.Path, err)
		}
	}
	return nil
}

// writeGhFile puts the original bytes and mode back in one atomic replacement.
func writeGhFile(r *Router, saved *Saved, was destState) error {
	f := saved.GhFile
	mode := os.FileMode(f.Mode)
	if !was.missing {
		mode = os.FileMode(was.mode) // a permission change made during the session is kept
	}
	return replaceFile(f, f.Bytes, mode, func() error { return r.store(saved) }, was)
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
