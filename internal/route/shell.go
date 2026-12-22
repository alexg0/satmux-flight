package route

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
)

// Shells reach the client through proxy variables. While a session routes them, a one-line file (ShellPath)
// holds the client's addresses; a hook that each shell sources sets the variables from it when the shell starts
// and before each prompt, and puts the shell's own values back once the file is gone. git, gh, curl and most
// other command-line tools read these variables, and nothing of theirs is edited.

// EnvNoProxy is what stays direct for programs that read proxy variables: this computer, local networks and
// Tailscale.
const EnvNoProxy = "localhost,127.0.0.1,::1,.local,10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,100.64.0.0/10,.ts.net"

// shellVars are the variables the hook sets, in both cases, since tools differ in which one they read.
var shellVars = []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY", "NO_PROXY", "http_proxy", "https_proxy", "all_proxy", "no_proxy"}

// The hook marks what it did in exported variables, so a shell started from a routed one, and satmux-flight
// itself, can tell the hook's values from the person's own: HookMarker says the hook is loaded, proxyMarker
// holds the line it applied, and savedPrefix+name holds that variable's value from before ("1" and the value,
// or "0" when it was unset).
const (
	HookMarker  = "SATMUX_FLIGHT_HOOK"
	proxyMarker = "SATMUX_FLIGHT_PROXY"
	savedPrefix = "_SATMUX_FLIGHT_SAVED_"
)

// shellLine is the shell file's one line: the HTTP proxy, the SOCKS proxy and the no-proxy list, separated by
// single spaces (none of them holds one).
func shellLine(t Target) string {
	no := EnvNoProxy
	if t.RelayHost != "" && !slices.Contains(strings.Split(EnvNoProxy, ","), t.RelayHost) {
		no = t.RelayHost + "," + no
	}
	return "http://" + t.HTTPAddr + " socks5h://" + t.SOCKSAddr + " " + no
}

// shellValues splits a shell line into the value the hook gives each variable.
func shellValues(line string) map[string]string {
	httpURL, rest, _ := strings.Cut(line, " ")
	socks, no, _ := strings.Cut(rest, " ")
	m := map[string]string{}
	for _, v := range shellVars {
		switch strings.ToUpper(v) {
		case "ALL_PROXY":
			m[v] = socks
		case "NO_PROXY":
			m[v] = no
		default:
			m[v] = httpURL
		}
	}
	return m
}

// writeShell refreshes the hook and then publishes the shell file by renaming it into place, so a shell never
// reads half a line.
func (r *Router) writeShell(t Target) error {
	if r.HookPath != "" {
		if err := WriteHook(r.HookPath, r.ShellPath); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(r.ShellPath), 0o700); err != nil {
		return err
	}
	tmp := r.ShellPath + ".tmp"
	if err := os.WriteFile(tmp, []byte(shellLine(t)+"\n"), 0o600); err != nil {
		return fmt.Errorf("cannot write the proxy file for shells: %w", err)
	}
	if err := os.Rename(tmp, r.ShellPath); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("cannot write the proxy file for shells: %w", err)
	}
	return nil
}

func (r *Router) removeShell() error {
	if r.ShellPath == "" {
		return nil
	}
	if err := os.Remove(r.ShellPath); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("cannot remove the proxy file for shells: %w", err)
	}
	return nil
}

// ShellRouted reports whether the shell file is in place, so shells that load the hook use the client.
func (r *Router) ShellRouted() bool {
	_, err := os.Stat(r.ShellPath)
	return r.ShellPath != "" && err == nil
}

// hookScript is sourced from ~/.zshenv, which zsh reads for every shell including the non-interactive ones other
// programs start to run one command, or from ~/.bashrc. It runs that often, so it reads its file with builtins
// and forks nothing; it must also stay quiet and work in zsh and bash, under `set -u` too. Restoring before
// applying keeps one rule for every change (on, off, or a new port): only a variable that still holds the
// hook's value is given back its earlier one, so a value set by hand during the session stays.
const hookScript = `# satmux-flight shell hook. satmux-flight writes this file; ` + "`satmux-flight shell-hook`" + ` writes it again.
# While satmux-flight routes this Mac, the file named below holds its client's addresses, and this hook points
# the proxy variables at them when a shell starts and before each prompt. Once that file is gone, the hook puts
# back the values this shell had before, unless they were changed in the meantime.
SATMUX_FLIGHT_HOOK=1
export SATMUX_FLIGHT_HOOK
_satmux_flight_file=%s
_satmux_flight_values() {
	_sf_http=${1%%%% *}
	_sf_rest=${1#* }
	_sf_socks=${_sf_rest%%%% *}
	_sf_no=${_sf_rest#* }
}
_satmux_flight_ours() {
	case $1 in
	ALL_PROXY | all_proxy) _sf_ours=$_sf_socks ;;
	NO_PROXY | no_proxy) _sf_ours=$_sf_no ;;
	*) _sf_ours=$_sf_http ;;
	esac
}
_satmux_flight_sync() {
	local _sf_want= _sf_have _sf_v _sf_cur _sf_saved _sf_ours _sf_http _sf_socks _sf_no _sf_rest
	{ IFS= read -r _sf_want <"$_satmux_flight_file"; } 2>/dev/null
	_sf_have=${SATMUX_FLIGHT_PROXY-}
	[ "$_sf_want" = "$_sf_have" ] && return 0
	if [ -n "$_sf_have" ]; then
		_satmux_flight_values "$_sf_have"
		for _sf_v in HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY http_proxy https_proxy all_proxy no_proxy; do
			_satmux_flight_ours "$_sf_v"
			eval "_sf_cur=\${$_sf_v-} _sf_saved=\${_SATMUX_FLIGHT_SAVED_$_sf_v-}"
			if [ "$_sf_cur" = "$_sf_ours" ]; then
				case $_sf_saved in
				1*) eval "$_sf_v=\${_sf_saved#1}"; export "$_sf_v" ;;
				*) unset "$_sf_v" ;;
				esac
			fi
			unset "_SATMUX_FLIGHT_SAVED_$_sf_v"
		done
		unset SATMUX_FLIGHT_PROXY
	fi
	if [ -n "$_sf_want" ]; then
		_satmux_flight_values "$_sf_want"
		for _sf_v in HTTP_PROXY HTTPS_PROXY ALL_PROXY NO_PROXY http_proxy https_proxy all_proxy no_proxy; do
			_satmux_flight_ours "$_sf_v"
			eval "if [ -n \"\${$_sf_v+x}\" ]; then _SATMUX_FLIGHT_SAVED_$_sf_v=1\$$_sf_v; else _SATMUX_FLIGHT_SAVED_$_sf_v=0; fi"
			export "_SATMUX_FLIGHT_SAVED_$_sf_v"
			eval "$_sf_v=\$_sf_ours"
			export "$_sf_v"
		done
		SATMUX_FLIGHT_PROXY=$_sf_want
		export SATMUX_FLIGHT_PROXY
	fi
	return 0
}
_satmux_flight_sync
case $- in
*i*)
	if [ -n "${ZSH_VERSION-}" ]; then
		autoload -Uz add-zsh-hook && add-zsh-hook precmd _satmux_flight_sync
	elif [ -n "${BASH_VERSION-}" ]; then
		case ";${PROMPT_COMMAND-};" in
		*";_satmux_flight_sync;"*) ;;
		*) PROMPT_COMMAND="_satmux_flight_sync${PROMPT_COMMAND:+;$PROMPT_COMMAND}" ;;
		esac
	fi
	;;
esac
`

// HookScript is the hook's text for the shell file at shellPath.
func HookScript(shellPath string) string { return fmt.Sprintf(hookScript, shQuote(shellPath)) }

// WriteHook writes the hook to path unless it already holds exactly this text. It is replaced by a rename, so a
// shell starting meanwhile sources either the old hook or the new one.
func WriteHook(path, shellPath string) error {
	text := HookScript(shellPath)
	if b, err := os.ReadFile(path); err == nil && string(b) == text {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(text), 0o644); err != nil {
		return fmt.Errorf("cannot write the shell hook: %w", err)
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("cannot write the shell hook: %w", err)
	}
	return nil
}

var plainPath = regexp.MustCompile(`^[A-Za-z0-9_./-]+$`)

// HookLine is the line that loads the hook from a shell's startup file. Under the home folder it is written
// with $HOME, so the same startup file works for another account; it does nothing while the hook is missing.
func HookLine(hookPath, home string) string {
	p := shQuote(hookPath)
	if rest, ok := strings.CutPrefix(hookPath, strings.TrimSuffix(home, "/")+"/"); ok && home != "" && plainPath.MatchString(rest) {
		p = `"$HOME/` + rest + `"`
	}
	return "[ -r " + p + " ] && . " + p + "  # satmux-flight: proxy variables while a flight is routed"
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// UndoShellEnv gives this process back the proxy variables its shell had before the hook pointed them at the
// client. satmux-flight manages that client, so its own requests, and the fly, ssh and client processes it
// starts, must never depend on it: a client that is stopped or restarting would cut them off. Only variables
// that still hold the hook's values are changed. The hook's markers stay, so a shell this process starts sees
// the session as already handled and leaves the variables as they now are.
func UndoShellEnv() {
	have := os.Getenv(proxyMarker)
	if have == "" {
		return
	}
	ours := shellValues(have)
	for _, v := range shellVars {
		cur, ok := os.LookupEnv(v)
		if !ok || cur != ours[v] {
			continue
		}
		if val, ok := strings.CutPrefix(os.Getenv(savedPrefix+v), "1"); ok {
			os.Setenv(v, val)
		} else {
			os.Unsetenv(v)
		}
	}
}
