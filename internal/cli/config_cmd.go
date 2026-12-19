package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/keys"
)

// ConfigCmd shows or changes the config file.
type ConfigCmd struct {
	Init  ConfigInitCmd  `cmd:"" help:"Write the config file with every default, commented."`
	Set   ConfigSetCmd   `cmd:"" help:"Change one setting; creates the file and records only keys that differ from the default."`
	Unset ConfigUnsetCmd `cmd:"" help:"Remove one setting from the file, so its default applies."`
	Show  ConfigShowCmd  `cmd:"" default:"1" help:"Print every setting and where its value comes from."`
	Path  ConfigPathCmd  `cmd:"" help:"Print the config file, key file and state folder paths."`
	Key   ConfigKeyCmd   `cmd:"" help:"Print the relay key (a secret) for a relay you start yourself, making the key file if needed."`
	Edit  ConfigEditCmd  `cmd:"" help:"Open the existing config file in $EDITOR (create it first with config init or config set)."`
}

// ConfigInitCmd writes the full default file.
type ConfigInitCmd struct {
	Force bool `help:"Replace an existing file."`
}

// Run writes it.
func (c *ConfigInitCmd) Run(a *App) error {
	paths := config.FindPaths(os.Getenv)
	if err := config.Init(paths.Config, c.Force); err != nil {
		return usageErr("%v", err)
	}
	a.printf("wrote %s", paths.Config)
	return nil
}

// ConfigSetCmd changes a setting.
type ConfigSetCmd struct {
	Key   string `arg:""`
	Value string `arg:""`
}

// Run writes the file.
func (c *ConfigSetCmd) Run(a *App) error {
	paths := config.FindPaths(os.Getenv)
	if err := config.Set(paths.Config, c.Key, c.Value); err != nil {
		return usageErr("%v", err)
	}
	a.printf("%s = %s  (in %s)", c.Key, c.Value, paths.Config)
	return nil
}

// ConfigUnsetCmd removes a setting.
type ConfigUnsetCmd struct {
	Key string `arg:""`
}

// Run edits the file.
func (c *ConfigUnsetCmd) Run(a *App) error {
	paths := config.FindPaths(os.Getenv)
	if err := config.Unset(paths.Config, c.Key); err != nil {
		return usageErr("%v", err)
	}
	return nil
}

// ConfigShowCmd lists settings with sources.
type ConfigShowCmd struct {
	JSON bool `help:"Print JSON on stdout."`
}

// Run prints them. A broken file is reported, not fatal, so the user can see what applies.
func (c *ConfigShowCmd) Run(a *App) error {
	cfg, err := a.load(nil)
	if cfg == nil {
		return err
	}
	type row struct {
		Key    string `json:"key"`
		Value  string `json:"value"`
		Source string `json:"source"`
	}
	var rows []row
	for _, k := range config.Keys {
		rows = append(rows, row{k.Name, cfg.Get(k.Name), string(cfg.Source(k.Name))})
	}
	if c.JSON {
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(map[string]any{"file": cfg.Paths.Config, "settings": rows})
	}
	fmt.Fprintf(a.Out, "# file: %s\n", cfg.Paths.Config)
	for _, r := range rows {
		fmt.Fprintf(a.Out, "%-16s = %-18s (%s)\n", r.Key, r.Value, r.Source)
	}
	if len(cfg.Unknown) > 0 {
		fmt.Fprintf(a.Err, "warning: unknown keys in the file are ignored: %s\n", strings.Join(cfg.Unknown, ", "))
	}
	return err
}

// ConfigKeyCmd prints the key for the manual backend.
type ConfigKeyCmd struct{}

// Run prints the encoded key on stdout. It is the one command that shows the secret, and only when asked.
func (ConfigKeyCmd) Run(a *App) error {
	paths := config.FindPaths(os.Getenv)
	k, created, err := keys.LoadOrCreate(paths.Key)
	if err != nil {
		return err
	}
	if created {
		a.printf("made a new relay key at %s (mode 0600)", paths.Key)
	}
	a.printf("this is the relay key: keep it secret. Start your relay with it in SATMUX_FLIGHT_KEY: satmux-flight relay")
	fmt.Fprintln(a.Out, k.Encode())
	return nil
}

// ConfigPathCmd prints the paths.
type ConfigPathCmd struct{}

// Run prints them.
func (ConfigPathCmd) Run(a *App) error {
	p := config.FindPaths(os.Getenv)
	fmt.Fprintf(a.Out, "config %s\nkey    %s\nstate  %s\n", p.Config, p.Key, p.State)
	return nil
}

// ConfigEditCmd opens the file.
type ConfigEditCmd struct{}

// Run opens the editor.
func (ConfigEditCmd) Run(a *App) error {
	p := config.FindPaths(os.Getenv)
	if _, err := os.Stat(p.Config); err != nil {
		return usageErr("there is no config file at %s; `satmux-flight config init` or `config set` creates it", p.Config)
	}
	parts := strings.Fields(os.Getenv("EDITOR"))
	if len(parts) == 0 {
		parts = []string{"vi"}
	}
	cmd := exec.Command(parts[0], append(parts[1:], p.Config)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}
