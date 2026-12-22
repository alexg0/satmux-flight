package route

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const corp = "http://corp.example:3128"

var line = shellLine(target)

// shellRig is a hook written for a scratch shell file, with a zsh startup folder and a bash rc file that load it
// through the line `satmux-flight shell-hook` prints.
type shellRig struct {
	t                     *testing.T
	dir, file, hook, zdot string
	bashrc                string
}

func newShellRig(t *testing.T) *shellRig {
	t.Helper()
	dir := t.TempDir()
	s := &shellRig{t: t, dir: dir, file: filepath.Join(dir, "state", "shell-proxy"), hook: filepath.Join(dir, "state", "shell-hook.sh"),
		zdot: filepath.Join(dir, "zdot"), bashrc: filepath.Join(dir, "bashrc")}
	if err := WriteHook(s.hook, s.file); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(s.zdot, 0o700)
	load := HookLine(s.hook, dir) + "\n"
	os.WriteFile(filepath.Join(s.zdot, ".zshenv"), []byte(load), 0o600)
	os.WriteFile(s.bashrc, []byte(load), 0o600)
	return s
}

func (s *shellRig) on()  { os.WriteFile(s.file, []byte(line+"\n"), 0o600) }
func (s *shellRig) off() { os.Remove(s.file) }

// env is a bare environment with the person's own HTTPS_PROXY and no other proxy variable.
func (s *shellRig) env(extra ...string) []string {
	return append([]string{"PATH=/usr/bin:/bin", "HOME=" + s.dir, "ZDOTDIR=" + s.zdot, "HTTPS_PROXY=" + corp, "BASH_SILENCE_DEPRECATION_WARNING=1"}, extra...)
}

func needShell(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skip(name + " is not installed")
	}
	return p
}

const show = `printf '%s|%s|%s|%s|%s\n' "${HTTPS_PROXY-unset}" "${http_proxy-unset}" "${ALL_PROXY-unset}" "${NO_PROXY-unset}" "${SATMUX_FLIGHT_HOOK-unset}"`

// Intent (captain's choice: the shell hook in ~/.zshenv): zsh reads ~/.zshenv for every shell, including the
// `zsh -c` that Infinitary and other programs start for one command, so each such command takes the proxy
// variables while the shell file exists and the person's own values once it is gone. Nothing is printed, also
// under `set -u`.
func TestHookRoutesEachNewZshCommandFromZshenv(t *testing.T) {
	zsh := needShell(t, "zsh")
	s := newShellRig(t)
	run := func(args ...string) string {
		cmd := exec.Command(zsh, args...)
		cmd.Env = s.env()
		var errb strings.Builder
		cmd.Stderr = &errb
		out, err := cmd.Output()
		if err != nil || errb.Len() != 0 {
			t.Fatalf("zsh %v: %v %q", args, err, errb.String())
		}
		return strings.TrimSpace(string(out))
	}
	ours := shellValues(line)
	if got, want := run("-c", show), corp+"|unset|unset|unset|1"; got != want {
		t.Errorf("before up: %q, want %q", got, want)
	}
	s.on()
	if got, want := run("-u", "-c", show), ours["HTTPS_PROXY"]+"|"+ours["http_proxy"]+"|"+ours["ALL_PROXY"]+"|"+ours["NO_PROXY"]+"|1"; got != want {
		t.Errorf("while routed: %q, want %q", got, want)
	}
	s.off()
	if got, want := run("-u", "-c", show), corp+"|unset|unset|unset|1"; got != want {
		t.Errorf("after off: %q, want %q", got, want)
	}
}

// Intent (captain's choice: open terminals follow up and off): an interactive zsh or bash that was open before up
// picks the variables up at its next prompt and gives back its own values at the prompt after off. A value set by
// hand during the session stays.
func TestHookMakesAnOpenTerminalFollowUpAndOff(t *testing.T) {
	for _, sh := range []string{"zsh", "bash"} {
		t.Run(sh, func(t *testing.T) {
			bin := needShell(t, sh)
			s := newShellRig(t)
			script := strings.Join([]string{
				`echo "A=$HTTPS_PROXY|${http_proxy-unset}|${ALL_PROXY-unset}"`,
				`printf '%s\n' '` + line + `' > '` + s.file + `'`,
				`echo "B=$HTTPS_PROXY|${http_proxy-unset}|${ALL_PROXY-unset}"`,
				`export http_proxy=http://mine.example:1`,
				`rm '` + s.file + `'`,
				`echo "C=$HTTPS_PROXY|${http_proxy-unset}|${ALL_PROXY-unset}"`,
				`exit`,
			}, "\n") + "\n"
			args := []string{"-d", "-i"} // -d: no /etc/zshrc, which only sets a prompt
			if sh == "bash" {
				args = []string{"--rcfile", s.bashrc, "-i"}
			}
			cmd := exec.Command(bin, args...)
			cmd.Env = s.env()
			cmd.Stdin = strings.NewReader(script)
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("%s: %v", sh, err)
			}
			http, socks := "http://"+target.HTTPAddr, "socks5h://"+target.SOCKSAddr
			want := "A=" + corp + "|unset|unset\nB=" + http + "|" + http + "|" + socks + "\nC=" + corp + "|http://mine.example:1|unset\n"
			if got := string(out); got != want {
				t.Errorf("%s printed\n%s\nwant\n%s", sh, got, want)
			}
		})
	}
}

// Intent: a shell started from a routed one inherits the variables and the hook's record of what came before,
// so after off it gives back the first shell's own values, not the client's.
func TestHookInANestedShellGivesBackTheOriginalValues(t *testing.T) {
	for _, sh := range []string{"zsh", "bash"} {
		t.Run(sh, func(t *testing.T) {
			bin := needShell(t, sh)
			s := newShellRig(t)
			s.on()
			inner := `rm '` + s.file + `'; ` + sh + ` -c '. "$HOOK"; ` + strings.ReplaceAll(show, `'`, `'\''`) + `'`
			cmd := exec.Command(bin, "-c", `. "$HOOK"; `+inner)
			cmd.Env = s.env("HOOK=" + s.hook)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s: %v %s", sh, err, out)
			}
			if got, want := strings.TrimSpace(string(out)), corp+"|unset|unset|unset|1"; got != want {
				t.Errorf("nested %s after off: %q, want %q", sh, got, want)
			}
		})
	}
}

// Intent: satmux-flight never goes through the client it manages, even when started from a routed shell: the
// hook's values are swapped back for the shell's own, a value changed by hand stays, and the hook's markers
// stay so a shell it starts leaves the variables alone.
func TestUndoShellEnvGivesBackTheShellsOwnValues(t *testing.T) {
	ours := shellValues(line)
	for _, v := range shellVars {
		t.Setenv(v, ours[v])
		t.Setenv(savedPrefix+v, "0")
	}
	t.Setenv(savedPrefix+"HTTPS_PROXY", "1"+corp)
	t.Setenv("HTTP_PROXY", "http://set-by-hand.example:1")
	t.Setenv(proxyMarker, line)
	UndoShellEnv()
	if got := os.Getenv("HTTPS_PROXY"); got != corp {
		t.Errorf("HTTPS_PROXY = %q, want the shell's own %q", got, corp)
	}
	if got := os.Getenv("HTTP_PROXY"); got != "http://set-by-hand.example:1" {
		t.Errorf("a value set by hand was changed: %q", got)
	}
	for _, v := range []string{"http_proxy", "https_proxy", "ALL_PROXY", "all_proxy", "NO_PROXY", "no_proxy"} {
		if got, ok := os.LookupEnv(v); ok {
			t.Errorf("%s = %q, want unset as before", v, got)
		}
	}
	if os.Getenv(proxyMarker) != line {
		t.Error("the hook's marker was removed")
	}
}

// Intent: the line for the startup file loads the hook through $HOME when it can, quotes any other path, and
// does nothing while the hook is missing.
func TestHookLine(t *testing.T) {
	if got := HookLine("/Users/me/.local/state/satmux-flight/shell-hook.sh", "/Users/me"); !strings.HasPrefix(got, `[ -r "$HOME/.local/state/satmux-flight/shell-hook.sh" ] && . "$HOME/.local/state/satmux-flight/shell-hook.sh"`) {
		t.Errorf("under home: %s", got)
	}
	if got := HookLine("/Volumes/My Disk/it's/hook.sh", "/Users/me"); !strings.HasPrefix(got, `[ -r '/Volumes/My Disk/it'\''s/hook.sh' ] && . '/Volumes/My Disk/it'\''s/hook.sh'`) {
		t.Errorf("elsewhere: %s", got)
	}
	sh := needShell(t, "sh")
	cmd := exec.Command(sh, "-c", HookLine(filepath.Join(t.TempDir(), "missing.sh"), "/nowhere")+"\necho fine")
	if out, err := cmd.CombinedOutput(); err != nil || string(out) != "fine\n" {
		t.Errorf("a missing hook: %v %q", err, out)
	}
}

// Intent: NO_PROXY keeps the relay direct, and a relay already on the list (one on this computer) is named once.
func TestShellLineKeepsTheRelayDirect(t *testing.T) {
	if got := shellValues(shellLine(target))["NO_PROXY"]; got != target.RelayHost+","+EnvNoProxy {
		t.Errorf("NO_PROXY = %q", got)
	}
	local := Target{HTTPAddr: "127.0.0.1:8118", SOCKSAddr: "127.0.0.1:1080", RelayHost: "127.0.0.1"}
	if got := shellValues(shellLine(local))["NO_PROXY"]; got != EnvNoProxy {
		t.Errorf("NO_PROXY with a relay on this computer = %q", got)
	}
}
