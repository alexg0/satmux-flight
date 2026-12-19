// Package config reads settings with one precedence: flag, then SATMUX_* variable, then the file, then the default.
// The file is written only by Init and Set; reading never creates it.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	toml "github.com/pelletier/go-toml/v2"
)

// Kind is the type of a setting.
type Kind int

const (
	String Kind = iota
	Int
	Bool
)

// Key describes one setting.
type Key struct {
	Name    string // dotted, as in the file: fly.region
	Kind    Kind
	Default string
	Help    string
}

// Keys lists every setting in file order. Sections are the part of Name before the dot.
var Keys = []Key{
	{"backend", String, "fly", "fly | ssh | manual | the name of a satmux-flight-backend-<name> plugin"},
	{"duration", String, "5h", "auto-off after this long, e.g. 90m, 5h, 2h30m"},
	{"delete_after", String, "30m", "delete the node this long after `off`; 0 deletes at once"},
	{"port", Int, "8443", "port the relay listens on"},
	{"carriers", Int, "4", "parallel connections to the relay"},
	{"http_port", Int, "8118", "local HTTP proxy port"},
	{"socks_port", Int, "1080", "local SOCKS5 port"},
	{"fly.region", String, "auto", "auto, or one of iad sjc lhr fra sin nrt; auto picks the one nearest the internet exit"},
	{"fly.org", String, "personal", "Fly organization that owns the node"},
	{"fly.image", String, "", "relay image; empty uses the release image for this version, \"build\" builds one from SATMUX_FLIGHT_LINUX_BINARY"},
	{"fly.memory_mb", Int, "256", "machine memory in MB"},
	{"ssh.host", String, "", "user@host of a Linux server you run"},
	{"ssh.dir", String, ".satmux-flight", "folder on the server for the relay and its key"},
	{"ssh.binary", String, "", "Linux relay binary to copy when this machine is not Linux of the same architecture"},
	{"manual.host", String, "", "host of a relay you run yourself"},
	{"manual.port", Int, "8443", "port of that relay"},
	{"route.system", Bool, "true", "macOS system proxies on every service except Tailscale"},
	{"route.git", Bool, "true", "git http.proxy while on"},
	{"route.gh", Bool, "true", "gh through a local socket while on"},
	{"route.launchd", Bool, "false", "launchd proxy environment variables while on"},
}

var byName = func() map[string]*Key {
	m := map[string]*Key{}
	for i := range Keys {
		m[Keys[i].Name] = &Keys[i]
	}
	return m
}()

// Lookup returns the definition of a key.
func Lookup(name string) (*Key, bool) { k, ok := byName[name]; return k, ok }

// Source says where a value came from.
type Source string

const (
	SourceFlag    Source = "flag"
	SourceEnv     Source = "env"
	SourceFile    Source = "file"
	SourceDefault Source = "default"
)

// Value is a resolved setting.
type Value struct {
	Raw    string
	Source Source
}

// EnvName is the variable that overrides a key: fly.region becomes SATMUX_FLY_REGION.
func EnvName(key string) string {
	return "SATMUX_" + strings.ToUpper(strings.ReplaceAll(key, ".", "_"))
}

// Paths locates the config file, the key file and the state folder.
type Paths struct{ Config, Key, State string }

// FindPaths honors SATMUX_FLIGHT_CONFIG, SATMUX_FLIGHT_STATE, XDG_CONFIG_HOME and XDG_STATE_HOME.
func FindPaths(getenv func(string) string) Paths {
	home := getenv("HOME")
	cfgDir := filepath.Join(home, ".config", "satmux-flight")
	if x := getenv("XDG_CONFIG_HOME"); x != "" {
		cfgDir = filepath.Join(x, "satmux-flight")
	}
	cfg := filepath.Join(cfgDir, "config.toml")
	if p := getenv("SATMUX_FLIGHT_CONFIG"); p != "" {
		cfg = p
		cfgDir = filepath.Dir(p)
	}
	st := filepath.Join(home, ".local", "state", "satmux-flight")
	if x := getenv("XDG_STATE_HOME"); x != "" {
		st = filepath.Join(x, "satmux-flight")
	}
	if p := getenv("SATMUX_FLIGHT_STATE"); p != "" {
		st = p
	}
	return Paths{Config: cfg, Key: filepath.Join(cfgDir, "psk"), State: st}
}

// Config is a resolved set of settings.
type Config struct {
	Paths   Paths
	values  map[string]Value
	FileErr error // the file exists but could not be read; defaults and env still apply
	Unknown []string
}

// Load resolves every key. flags holds explicit command-line overrides by key name.
func Load(paths Paths, getenv func(string) string, flags map[string]string) (*Config, error) {
	c := &Config{Paths: paths, values: map[string]Value{}}
	file, unknown, err := readFile(paths.Config)
	c.Unknown = unknown
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		c.FileErr = err
	}
	for _, k := range Keys {
		v := Value{Raw: k.Default, Source: SourceDefault}
		if s, ok := file[k.Name]; ok {
			v = Value{s, SourceFile}
		}
		if s := getenv(EnvName(k.Name)); s != "" {
			v = Value{s, SourceEnv}
		}
		if s, ok := flags[k.Name]; ok && s != "" {
			v = Value{s, SourceFlag}
		}
		if err := validate(k, v.Raw); err != nil {
			return c, fmt.Errorf("%s (from %s): %w", k.Name, v.Source, err)
		}
		c.values[k.Name] = v
	}
	return c, c.FileErr
}

func validate(k Key, s string) error {
	switch k.Kind {
	case Int:
		if _, err := strconv.Atoi(s); err != nil {
			return fmt.Errorf("%q is not a whole number", s)
		}
	case Bool:
		if s != "true" && s != "false" {
			return fmt.Errorf("%q must be true or false", s)
		}
	}
	return nil
}

// Get returns the raw value of key.
func (c *Config) Get(key string) string { return c.values[key].Raw }

// Source returns where key's value came from.
func (c *Config) Source(key string) Source { return c.values[key].Source }

// Int returns an integer setting.
func (c *Config) Int(key string) int { n, _ := strconv.Atoi(c.values[key].Raw); return n }

// Bool returns a boolean setting.
func (c *Config) Bool(key string) bool { return c.values[key].Raw == "true" }

// readFile flattens the TOML file into dotted keys, reporting keys it does not know.
func readFile(path string) (map[string]string, []string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var raw map[string]any
	if err := toml.Unmarshal(b, &raw); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	out := map[string]string{}
	var unknown []string
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			name := prefix + k
			if sub, ok := v.(map[string]any); ok {
				walk(name+".", sub)
				continue
			}
			if _, ok := byName[name]; !ok {
				unknown = append(unknown, name)
				continue
			}
			out[name] = fmt.Sprint(v)
		}
	}
	walk("", raw)
	sort.Strings(unknown)
	return out, unknown, nil
}

// Init writes every default, commented. It refuses to replace an existing file unless force is set.
func Init(path string, force bool) error {
	if _, err := os.Stat(path); err == nil && !force {
		return fmt.Errorf("%s already exists (use --force to replace it)", path)
	}
	return write(path, nil, true)
}

// Set records key=value in the file, creating it if needed. Only keys that differ from their default
// are kept, so setting a key back to its default removes it.
func Set(path, key, value string) error {
	k, ok := byName[key]
	if !ok {
		return fmt.Errorf("unknown setting %q (see `satmux-flight config show`)", key)
	}
	if err := validate(*k, value); err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	cur, _, err := readFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if cur == nil {
		cur = map[string]string{}
	}
	cur[key] = value
	return write(path, cur, false)
}

// Unset removes key from the file. It does nothing when there is no file.
func Unset(path, key string) error {
	if _, ok := byName[key]; !ok {
		return fmt.Errorf("unknown setting %q", key)
	}
	cur, _, err := readFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	delete(cur, key)
	return write(path, cur, false)
}

func tomlValue(k Key, s string) string {
	if k.Kind == String {
		return strconv.Quote(s)
	}
	return s
}

func write(path string, vals map[string]string, all bool) error {
	var b bytes.Buffer
	fmt.Fprintf(&b, "# %s\n# Written only by `satmux-flight config init` and `satmux-flight config set`.\n", "satmux-flight config")
	if !all {
		b.WriteString("# Keys not listed here use the built-in default (see `satmux-flight config show`).\n")
	}
	section := ""
	for _, k := range Keys {
		v, set := vals[k.Name], false
		if _, ok := vals[k.Name]; ok && v != k.Default {
			set = true
		}
		if !all && !set {
			continue
		}
		if all {
			v = k.Default
		}
		sec, leaf, dotted := strings.Cut(k.Name, ".")
		if !dotted {
			sec, leaf = "", k.Name
		}
		if sec != section {
			if sec != "" {
				fmt.Fprintf(&b, "\n[%s]\n", sec)
			}
			section = sec
		}
		line := fmt.Sprintf("%s = %s", leaf, tomlValue(k, v))
		if all {
			line += "  # " + k.Help
		}
		b.WriteString(line + "\n")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b.Bytes(), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
