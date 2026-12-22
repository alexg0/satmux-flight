package route

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

// Earlier versions routed git through its global http.proxy and gh through an http_unix_socket line they wrote
// into gh's config.yml. Nothing writes those settings any more; this file only undoes them for a session that
// such a version started and this one ends.

// gitGet reads git's http.proxy. `git config --get` exits 1 when the key is simply unset; any other failure
// means the value is unknown, and restore must not guess "unset" because it would then delete it.
func gitGet() (Value, error) {
	out, err := run("git", "config", "--global", "--get-all", "--null", "http.proxy")
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && ee.ExitCode() == 1 {
			return Value{}, nil
		}
		return Value{}, fmt.Errorf("cannot read git's http.proxy: %w", err)
	}
	vals := strings.Split(strings.TrimSuffix(out, "\x00"), "\x00")
	if len(vals) != 1 {
		return Value{}, fmt.Errorf("git's http.proxy is set %d times; remove the extra entries, then run `satmux-flight off` again", len(vals))
	}
	return Value{Set: true, Value: vals[0]}, nil
}

// restoreLegacyGit puts back the http.proxy an earlier version saved before it set its own.
func restoreLegacyGit(v Value) error {
	if v.Set {
		_, err := run("git", "config", "--global", "http.proxy", v.Value)
		return err
	}
	cur, err := gitGet()
	if err != nil || !cur.Set {
		return err
	}
	_, err = run("git", "config", "--global", "--unset", "http.proxy")
	return err
}

// legacyGhFile is the record an earlier version kept of gh's config file before it wrote its socket line. Only
// the fields this restore reads are named; the rest of the record is ignored.
type legacyGhFile struct {
	Path       string     `json:"path"`
	LinkTarget string     `json:"link_target,omitempty"` // the symbolic link that stood at Path, replaced by a copy
	Existed    bool       `json:"existed"`
	Bytes      []byte     `json:"bytes,omitempty"`
	KeyLine    string     `json:"key_line,omitempty"` // the http_unix_socket line as it was; "" when absent
	OurLine    string     `json:"our_line,omitempty"` // the line that version wrote, recorded before the write
	PostSum    string     `json:"post_sum,omitempty"` // checksum of the whole file as that version wrote it
	MadeDirs   legacyDirs `json:"made_dirs,omitempty"`
	// Scratch is the randomly named staging file of a write that 0.1.x versions recorded before making it, with
	// the device and inode it got and, for a staged symbolic link, its target.
	Scratch           string `json:"scratch,omitempty"`
	ScratchID         string `json:"scratch_id,omitempty"`
	ScratchLinkTarget string `json:"scratch_link_target,omitempty"`
}

// legacyDir is a directory made for gh's config, with its device and inode when the version recorded them.
type legacyDir struct {
	Path string `json:"path"`
	ID   string `json:"id,omitempty"`
}

// legacyDirs reads both record forms: released 0.1.x versions wrote {"path", "id"} objects, and later ones plain
// paths.
type legacyDirs []legacyDir

func (d *legacyDirs) UnmarshalJSON(b []byte) error {
	var paths []string
	if err := json.Unmarshal(b, &paths); err == nil {
		*d = nil
		for _, p := range paths {
			*d = append(*d, legacyDir{Path: p})
		}
		return nil
	}
	var dirs []legacyDir
	if err := json.Unmarshal(b, &dirs); err != nil {
		return err
	}
	*d = dirs
	return nil
}

// legacyTmpSuffix is the name earlier versions staged gh's config under, so what an interrupted write left goes.
const legacyTmpSuffix = ".satmux-flight.tmp"

func fileSum(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

// restoreLegacyGh undoes an earlier version's edit of gh's config, in the file it recorded and never in whatever
// file the environment names now. A file still exactly as that version wrote it gets its original bytes,
// symbolic link or absence back. A file edited since gets back only the socket line, and only while that line
// is the plain one routing wrote; anything else is left as it is, because that setting is no longer routing's.
func (r *Router) restoreLegacyGh(f *legacyGhFile) error {
	if f.OurLine == "" || !filepath.IsAbs(f.Path) {
		return nil // that version never decided on a write
	}
	_ = os.Remove(f.Path + legacyTmpSuffix)
	r.removeLegacyScratch(f)
	fi, err := os.Lstat(f.Path)
	switch {
	case errors.Is(err, os.ErrNotExist) && !f.Existed:
		return removeMadeDirs(f.MadeDirs)
	case errors.Is(err, os.ErrNotExist):
		return nil // removed by someone else: recreating it would overwrite their choice
	case err != nil:
		return err
	case !fi.Mode().IsRegular():
		return nil // the original link is back, or something that is not routing's stands there
	}
	cur, err := os.ReadFile(f.Path)
	if err != nil {
		return err
	}
	mode := fi.Mode().Perm()
	switch {
	case f.LinkTarget == "" && f.Existed && bytes.Equal(cur, f.Bytes):
		return nil
	case f.PostSum != "" && fileSum(cur) == f.PostSum && f.LinkTarget != "":
		return replaceFile(f.Path, func(tmp string) error { return os.Symlink(f.LinkTarget, tmp) })
	case f.PostSum != "" && fileSum(cur) == f.PostSum && !f.Existed:
		if err := os.Remove(f.Path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return removeMadeDirs(f.MadeDirs)
	case f.PostSum != "" && fileSum(cur) == f.PostSum:
		return replaceFile(f.Path, func(tmp string) error { return writeMode(tmp, f.Bytes, mode) })
	}
	text := string(cur)
	lines := strings.Split(text, "\n")
	at := -1
	for i, l := range lines {
		if strings.HasPrefix(l, "http_unix_socket:") {
			at = i
		}
	}
	if at < 0 || lines[at] != f.OurLine || strings.Count(text, "http_unix_socket") != 1 {
		if strings.Contains(text, f.OurLine) {
			r.logf("gh's config file %s still holds %q in a form that cannot be edited exactly, so it was left as it is; remove that line by hand", f.Path, f.OurLine)
		}
		return nil
	}
	if f.KeyLine == "" {
		lines = append(lines[:at], lines[at+1:]...)
	} else {
		lines[at] = f.KeyLine
	}
	if err := replaceFile(f.Path, func(tmp string) error { return writeMode(tmp, []byte(strings.Join(lines, "\n")), mode) }); err != nil {
		return err
	}
	r.logf("gh's config file changed during the session; only its http_unix_socket line was put back")
	return nil
}

func writeMode(path string, b []byte, mode os.FileMode) error {
	if err := os.WriteFile(path, b, 0o600); err != nil {
		return err
	}
	return os.Chmod(path, mode)
}

// replaceFile has create make the replacement beside path and renames it over, so an interruption never leaves
// a half-written config.
func replaceFile(path string, create func(tmp string) error) error {
	tmp := path + legacyTmpSuffix
	_ = os.Remove(tmp)
	if err := create(tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("cannot restore gh's config file %s: %w", path, err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("cannot restore gh's config file %s: %w", path, err)
	}
	return nil
}

// removeLegacyScratch removes the staging file or link an interrupted 0.1.x write left, and only while it is
// still the entry that version recorded making.
func (r *Router) removeLegacyScratch(f *legacyGhFile) {
	if f.Scratch == "" {
		return
	}
	fi, err := os.Lstat(f.Scratch)
	if err != nil {
		return
	}
	ours := f.ScratchID != "" && fileID(fi) == f.ScratchID
	if f.ScratchLinkTarget != "" {
		lt, lerr := os.Readlink(f.Scratch)
		ours = ours && lerr == nil && lt == f.ScratchLinkTarget
	} else {
		ours = ours && fi.Mode().IsRegular()
	}
	if !ours || os.Remove(f.Scratch) != nil {
		r.logf("%s may be left from an interrupted change to gh's config; remove it by hand if nothing of yours uses it", f.Scratch)
	}
}

// fileID names a file by device and inode, as the records of 0.1.x versions do.
func fileID(fi os.FileInfo) string {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return ""
	}
	return fmt.Sprintf("%d:%d", st.Dev, st.Ino)
}

// removeMadeDirs takes away the directories an earlier version made for gh's config, deepest first. Rmdir
// removes only an empty directory, so one that holds anything, was replaced, or is not the recorded directory
// ends the walk untouched.
func removeMadeDirs(dirs legacyDirs) error {
	for i := len(dirs) - 1; i >= 0; i-- {
		d := dirs[i]
		if d.ID != "" {
			fi, err := os.Lstat(d.Path)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil || !fi.IsDir() || fileID(fi) != d.ID {
				return nil
			}
		}
		switch err := syscall.Rmdir(d.Path); {
		case err == nil, errors.Is(err, syscall.ENOENT):
		case errors.Is(err, syscall.ENOTEMPTY), errors.Is(err, syscall.EEXIST), errors.Is(err, syscall.ENOTDIR):
			return nil
		default:
			return fmt.Errorf("cannot remove the directory %s that was made for gh's config: %w", d.Path, err)
		}
	}
	return nil
}
