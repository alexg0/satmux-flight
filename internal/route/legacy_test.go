package route

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// legacyRig is a session an earlier version started: its saved-settings record, git's global config in a
// scratch file, and a folder for gh's config.
type legacyRig struct {
	t                *testing.T
	dir, saved, gitc string
}

func newLegacyRig(t *testing.T) *legacyRig {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	dir := t.TempDir()
	l := &legacyRig{t: t, dir: dir, saved: filepath.Join(dir, "state", "saved.json"), gitc: filepath.Join(dir, "gitconfig")}
	os.MkdirAll(filepath.Dir(l.saved), 0o700)
	os.WriteFile(l.gitc, nil, 0o600)
	t.Setenv("GIT_CONFIG_GLOBAL", l.gitc)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	return l
}

func (l *legacyRig) record(rec map[string]any) {
	b, err := json.Marshal(rec)
	if err != nil {
		l.t.Fatal(err)
	}
	os.WriteFile(l.saved, b, 0o600)
}

func (l *legacyRig) off() []string {
	l.t.Helper()
	var logs []string
	r := &Router{SavedPath: l.saved, ShellPath: filepath.Join(l.dir, "state", "shell-proxy"),
		Log: func(f string, a ...any) { logs = append(logs, f) }}
	if err := r.Restore(); err != nil {
		l.t.Fatalf("off: %v", err)
	}
	if r.Active() {
		l.t.Error("the earlier version's record was kept after a clean off")
	}
	return logs
}

func (l *legacyRig) git(args ...string) string {
	out, _ := exec.Command("git", append([]string{"config", "--global"}, args...)...).Output()
	return strings.TrimSpace(string(out))
}

// Intent (brief: off still undoes a session an earlier version started): git's http.proxy goes back to what it
// was, or away when it was unset.
func TestOffUndoesAnEarlierVersionsGitProxy(t *testing.T) {
	for _, tc := range []struct {
		name  string
		saved map[string]any
		want  string
	}{
		{"was set", map[string]any{"set": true, "value": "http://corp.example:3128"}, "http://corp.example:3128"},
		{"was unset", map[string]any{"set": false}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := newLegacyRig(t)
			l.git("http.proxy", "http://127.0.0.1:8118")
			l.record(map[string]any{"git": tc.saved})
			l.off()
			if got := l.git("--get-all", "http.proxy"); got != tc.want {
				t.Errorf("http.proxy = %q, want %q", got, tc.want)
			}
		})
	}
}

const (
	ghOriginal = "version: 1\ngit_protocol: https\n"
	ghOurLine  = "http_unix_socket: /state/gh.sock"
	ghRouted   = ghOriginal + ghOurLine + "\n"
)

// Intent (brief: off still undoes a session an earlier version started): gh's config file gets back what the
// earlier version changed, in each form it could be left in, with records from released 0.1 versions
// (directories as objects, a staging file) and from later ones (directories as paths).
func TestOffUndoesAnEarlierVersionsGhConfig(t *testing.T) {
	t.Run("as written", func(t *testing.T) {
		l := newLegacyRig(t)
		cfg := filepath.Join(l.dir, "gh", "config.yml")
		os.MkdirAll(filepath.Dir(cfg), 0o700)
		os.WriteFile(cfg, []byte(ghRouted), 0o640)
		scratch := cfg + ".satmux-flight-0123456789abcdef"
		os.WriteFile(scratch, []byte(ghRouted), 0o600)
		fi, _ := os.Lstat(scratch)
		l.record(map[string]any{"gh": map[string]any{"set": false}, "gh_file": map[string]any{
			"path": cfg, "existed": true, "mode": 0o600, "bytes": []byte(ghOriginal), "our_line": ghOurLine,
			"post_sum": fileSum([]byte(ghRouted)), "post_id": "1:2", "scratch": scratch, "scratch_id": fileID(fi)}})
		l.off()
		if b, _ := os.ReadFile(cfg); string(b) != ghOriginal {
			t.Errorf("config.yml = %q, want the original", b)
		}
		if fi, _ := os.Stat(cfg); fi.Mode().Perm() != 0o640 {
			t.Errorf("mode %v changed", fi.Mode().Perm())
		}
		if _, err := os.Lstat(scratch); err == nil {
			t.Error("the staging file the earlier version recorded was left")
		}
	})
	for _, form := range []string{"objects", "paths"} {
		t.Run("created with its folders, made_dirs as "+form, func(t *testing.T) {
			l := newLegacyRig(t)
			top := filepath.Join(l.dir, "xdg")
			cfg := filepath.Join(top, "gh", "config.yml")
			os.MkdirAll(filepath.Dir(cfg), 0o700)
			os.WriteFile(cfg, []byte(ourLineOnly()), 0o600)
			var dirs any = []string{top, filepath.Dir(cfg)}
			if form == "objects" {
				a, _ := os.Lstat(top)
				b, _ := os.Lstat(filepath.Dir(cfg))
				dirs = []map[string]string{{"path": top, "id": fileID(a)}, {"path": filepath.Dir(cfg), "id": fileID(b)}}
			}
			l.record(map[string]any{"gh_file": map[string]any{"path": cfg, "existed": false, "our_line": ghOurLine,
				"post_sum": fileSum([]byte(ourLineOnly())), "made_dirs": dirs}})
			l.off()
			if _, err := os.Lstat(top); err == nil {
				t.Error("the file or folders the earlier version made were left")
			}
		})
	}
	t.Run("edited during the session", func(t *testing.T) {
		l := newLegacyRig(t)
		cfg := filepath.Join(l.dir, "config.yml")
		os.WriteFile(cfg, []byte(ghRouted+"editor: vim\n"), 0o600)
		l.record(map[string]any{"gh_file": map[string]any{"path": cfg, "existed": true, "bytes": []byte(ghOriginal),
			"key_line": "http_unix_socket: /run/mine.sock", "our_line": ghOurLine, "post_sum": fileSum([]byte(ghRouted))}})
		logs := l.off()
		if b, _ := os.ReadFile(cfg); string(b) != ghOriginal+"http_unix_socket: /run/mine.sock\neditor: vim\n" {
			t.Errorf("config.yml = %q, want only the socket line put back", b)
		}
		if len(logs) == 0 || !strings.Contains(strings.Join(logs, "\n"), "only its http_unix_socket line") {
			t.Errorf("no note that only the socket line was put back: %q", logs)
		}
	})
	t.Run("was a symbolic link", func(t *testing.T) {
		l := newLegacyRig(t)
		cfg := filepath.Join(l.dir, "config.yml")
		os.WriteFile(filepath.Join(l.dir, "dotfiles.yml"), []byte(ghOriginal), 0o600)
		os.WriteFile(cfg, []byte(ghRouted), 0o600)
		l.record(map[string]any{"gh_file": map[string]any{"path": cfg, "link_target": "dotfiles.yml", "existed": true,
			"bytes": []byte(ghOriginal), "our_line": ghOurLine, "post_sum": fileSum([]byte(ghRouted))}})
		l.off()
		if lt, err := os.Readlink(cfg); err != nil || lt != "dotfiles.yml" {
			t.Errorf("link = %q %v, want dotfiles.yml back", lt, err)
		}
	})
	t.Run("socket line changed by hand", func(t *testing.T) {
		l := newLegacyRig(t)
		cfg := filepath.Join(l.dir, "config.yml")
		mine := ghOriginal + "http_unix_socket: /run/mine.sock\n"
		os.WriteFile(cfg, []byte(mine), 0o600)
		l.record(map[string]any{"gh_file": map[string]any{"path": cfg, "existed": true, "bytes": []byte(ghOriginal),
			"our_line": ghOurLine, "post_sum": fileSum([]byte(ghRouted))}})
		l.off()
		if b, _ := os.ReadFile(cfg); string(b) != mine {
			t.Errorf("a setting written by hand was changed: %q", b)
		}
	})
}

func ourLineOnly() string { return ghOurLine + "\n" }
