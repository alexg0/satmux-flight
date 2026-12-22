package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/route"
)

// ShellHookCmd writes the hook that shells source and prints the line that loads it.
type ShellHookCmd struct {
	Shell string `arg:"" optional:"" help:"zsh or bash; the default follows $SHELL."`
}

// shellPaths are the hook that shells source and the file it reads, which exists only while shells are routed.
func shellPaths(state string) (hook, proxy string) {
	return filepath.Join(state, "shell-hook.sh"), filepath.Join(state, "shell-proxy")
}

func defaultShell() string {
	if filepath.Base(os.Getenv("SHELL")) == "bash" {
		return "bash"
	}
	return "zsh"
}

// startupFile is where the line goes: zsh reads ~/.zshenv for every shell, including the non-interactive ones
// other programs start for one command, while bash reads ~/.bashrc only for interactive shells.
func startupFile(shell string) string {
	if shell == "bash" {
		return "~/.bashrc"
	}
	return "~/.zshenv"
}

// shellNote says whether the shell that ran `up` follows the routing.
func shellNote() string {
	if os.Getenv(route.HookMarker) != "" {
		return "shells that load satmux-flight's hook, this one included, use the relay from their next prompt or command"
	}
	return "this shell does not load satmux-flight's hook, so git and gh here go direct; run `satmux-flight shell-hook >> " +
		startupFile(defaultShell()) + "` once, then open a new terminal"
}

// Run writes the hook and prints the line for the shell's startup file on stdout, so it can be appended directly.
// A startup file that already loads the hook gets no second line, so running the setup command again is harmless.
func (s *ShellHookCmd) Run(a *App) error {
	shell := s.Shell
	if shell == "" {
		shell = defaultShell()
	}
	if shell != "zsh" && shell != "bash" {
		return usageErr("%q is not a shell this hook supports; use zsh or bash", shell)
	}
	hook, proxy := shellPaths(config.FindPaths(os.Getenv).State)
	if err := route.WriteHook(hook, proxy); err != nil {
		return err
	}
	file := startupFile(shell)
	if b, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), strings.TrimPrefix(file, "~/"))); err == nil && strings.Contains(string(b), filepath.Base(hook)) {
		a.printf("wrote %s; %s already loads it, so there is no line to add", hook, file)
		return nil
	}
	fmt.Fprintln(a.Out, route.HookLine(hook, os.Getenv("HOME")))
	if f, ok := a.Out.(*os.File); ok && isTTY(f) {
		a.printf("wrote %s; add the line above to %s once, for example with `satmux-flight shell-hook %s >> %s`, then open a new terminal", hook, file, shell, file)
		return nil
	}
	a.printf("wrote %s; once the line printed on standard output is in %s, new terminals load it", hook, file)
	return nil
}
