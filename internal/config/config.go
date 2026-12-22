// Package config reads settings with one precedence: flag, then SATMUX_* variable, then the file, then the default.
// The file is written only by Init and Set; reading never creates it.
package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	toml "github.com/pelletier/go-toml/v2"

	"github.com/alexg0/satmux-flight/internal/duration"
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
	// Check, when set, validates a value of this key beyond its Kind and returns it normalized.
	Check func(string) (string, error)
}

// Keys lists every setting in file order. Sections are the part of Name before the dot.
var Keys = []Key{
	{"backend", String, "fly", "fly | ssh | manual | the name of a satmux-flight-backend-<name> plugin", nil},
	{"client", String, "satmux", "satmux | hiddify: what carries this computer's traffic; hiddify needs the fly backend and Hiddify installed", oneOf("satmux", "hiddify")},
	{"duration", String, "5h", "auto-off after this long, e.g. 90m, 5h, 2h30m", checkDuration(false, 0)},
	{"delete_after", String, "30m", "delete a throwaway node this long after `off`; 0 deletes at once; a kept node is deleted only at its own expiry (fly.kept_for)", checkDuration(true, 0)},
	{"port", Int, "8443", "port the relay listens on", intRange(1, 65535)},
	{"carriers", Int, "4", "parallel connections to the relay", intRange(1, 64)},
	{"http_port", Int, "8118", "local HTTP proxy port", intRange(1, 65535)},
	{"socks_port", Int, "1080", "local SOCKS5 port", intRange(1, 65535)},
	{"fly.region", String, "auto", "auto, or one of iad sjc lhr fra sin nrt; auto picks the one nearest the internet exit", nil},
	{"fly.kept_region", String, "auto", "region of the kept node `node keep` makes: auto, or a code such as lhr; used only when it is created", nil},
	{"fly.kept_for", String, "168h", "how long a new kept node lives before it is deleted unless extended with `node extend`, e.g. 72h or 168h; at most 720h", checkDuration(false, 0)},
	{"fly.leftover_after", String, "24h", "delete a throwaway node this long after every machine in it stopped, whichever computer made it, when it is not this computer's current node; at least 1h, at most 720h", checkDuration(false, time.Hour)},
	{"fly.org", String, "personal", "Fly organization that owns the node", nil},
	{"fly.image", String, "", "relay image; empty uses the release image for this version, \"build\" builds one from SATMUX_FLIGHT_LINUX_BINARY", nil},
	{"fly.memory_mb", Int, "256", "machine memory in MB", intRange(128, 16384)},
	{"ssh.host", String, "", "user@host of a Linux server you run", nil},
	{"ssh.dir", String, ".satmux-flight", "folder on the server for the relay and its key", nil},
	{"ssh.binary", String, "", "Linux relay binary to copy when this machine is not Linux of the same architecture", nil},
	{"manual.host", String, "", "host of a relay you run yourself", nil},
	{"manual.port", Int, "8443", "port of that relay", intRange(1, 65535)},
	{"router.host", String, "root@192.168.8.1", "user@host of the GL.iNet router that `router` commands manage, as ssh reaches it", nil},
	{"router.lan", String, "br-lan", "the router's LAN bridge whose TCP goes through the relay", nil},
	{"router.direct_domains", String, "", "comma-separated domain suffixes that bypass the relay, added to the built-in airline sign-in names", nil},
	{"route.system", Bool, "true", "macOS system proxies on every service except Tailscale", nil},
	{"route.shell", Bool, "true", "proxy variables in shells that load the hook from `satmux-flight shell-hook` (git, gh, curl and most command-line tools)", nil},
	{"route.launchd", Bool, "false", "launchd proxy environment variables while on", nil},
	{"hiddify.mode", String, "app", "app | core, with client = hiddify: app imports the profile into the Hiddify app, which you connect (it covers every app); core runs Hiddify's own core as a local proxy, started and stopped by satmux-flight", oneOf("app", "core")},
	{"hiddify.path", String, "", "where Hiddify is installed when it is not in the usual place: the Hiddify.app folder, or the core program (Hiddify Core's Hiddify, or HiddifyCli)", nil},
}

var byName = func() map[string]*Key {
	m := map[string]*Key{}
	for i := range Keys {
		m[Keys[i].Name] = &Keys[i]
	}
	return m
}()

// retired names keys that earlier versions wrote into every new file and that no longer do anything. A file
// that still holds one reads without an unknown-key warning, `config unset` removes it, and `config set` says
// what replaced it.
var retired = map[string]string{
	"route.git": "git now reads the proxy variables in shells that load the hook; see route.shell",
	"route.gh":  "gh now reads the proxy variables in shells that load the hook; see route.shell",
}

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
	var file map[string]string
	if paths.Config != "" { // an empty path means "use no file", never a file by that name
		var unknown []string
		var err error
		file, unknown, err = readFile(paths.Config)
		c.Unknown = unknown
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			c.FileErr = err
		}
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
		norm, err := validate(k, v.Raw)
		if err != nil {
			return c, fmt.Errorf("%s (from %s): %w", k.Name, v.Source, err)
		}
		v.Raw = norm
		c.values[k.Name] = v
	}
	return c, c.FileErr
}

// validate checks s as a value of k, and returns it normalized (an integer without a sign or leading zeros).
func validate(k Key, s string) (string, error) {
	switch k.Kind {
	case Int:
		n, err := strconv.Atoi(s)
		if err != nil {
			return "", fmt.Errorf("%q is not a whole number", s)
		}
		s = strconv.Itoa(n)
	case Bool:
		if s != "true" && s != "false" {
			return "", fmt.Errorf("%q must be true or false", s)
		}
	}
	if k.Check != nil {
		return k.Check(s)
	}
	return s, nil
}

func oneOf(allowed ...string) func(string) (string, error) {
	return func(s string) (string, error) {
		if !slices.Contains(allowed, s) {
			return "", fmt.Errorf("%q must be %s", s, strings.Join(allowed, " or "))
		}
		return s, nil
	}
}

// intRange bounds an integer setting: ports must be usable, and the rest sensible.
func intRange(lo, hi int) func(string) (string, error) {
	return func(s string) (string, error) {
		if n, _ := strconv.Atoi(s); n < lo || n > hi {
			return "", fmt.Errorf("%d is outside %d to %d", n, lo, hi)
		}
		return s, nil
	}
}

// checkDuration parses a duration setting. Throwaway nodes stop themselves whenever they are idle, so a
// minimum on fly.leftover_after keeps it from deleting a node another computer uses between connections.
func checkDuration(zeroOK bool, min time.Duration) func(string) (string, error) {
	return func(s string) (string, error) {
		d, err := duration.Parse(s, zeroOK)
		if err != nil {
			return "", err
		}
		if d < min {
			return "", fmt.Errorf("%q is shorter than %s", s, min)
		}
		return s, nil
	}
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
	out, unknown, err := parse(b)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	return out, unknown, nil
}

func parse(b []byte) (map[string]string, []string, error) {
	var raw map[string]any
	if err := toml.Unmarshal(b, &raw); err != nil {
		return nil, nil, err
	}
	out := map[string]string{}
	var unknown []string
	var walk func(prefix string, m map[string]any)
	walk = func(prefix string, m map[string]any) {
		for k, v := range m {
			name := prefix + k
			// A quoted key that merely contains a dot ("fly.region" = ...) is a different key from the table
			// path fly.region; matching it by its flattened name would let either one win by map order.
			if strings.Contains(k, ".") {
				unknown = append(unknown, strconv.Quote(k))
				continue
			}
			if sub, ok := v.(map[string]any); ok {
				walk(name+".", sub)
				continue
			}
			if _, ok := byName[name]; !ok {
				if _, old := retired[name]; !old {
					unknown = append(unknown, name)
				}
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
	return writeDefaults(path)
}

// Set records key=value in the file, creating it if needed, and leaves every other line of an existing file
// as it was, comments included. A value equal to the key's default removes the key, so the file only ever
// lists what differs from the defaults.
func Set(path, key, value string) error {
	k, ok := byName[key]
	if why, old := retired[key]; old {
		return fmt.Errorf("%s is no longer used: %s", key, why)
	}
	if !ok {
		return fmt.Errorf("unknown setting %q (see `satmux-flight config show`)", key)
	}
	norm, err := validate(*k, value)
	if err != nil {
		return fmt.Errorf("%s: %w", key, err)
	}
	text, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		var b bytes.Buffer
		b.WriteString(header(false))
		if norm != k.Default {
			if sec, _, ok := strings.Cut(key, "."); ok {
				fmt.Fprintf(&b, "\n[%s]\n", sec)
			}
			fmt.Fprintf(&b, "%s = %s\n", leafOf(key), tomlValue(*k, norm))
		}
		return writeFile(path, b.Bytes())
	}
	if err != nil {
		return err
	}
	if _, _, err := readFile(path); err != nil {
		return err
	}
	line := ""
	if norm != k.Default {
		line = fmt.Sprintf("%s = %s", leafOf(key), tomlValue(*k, norm))
	}
	out, err := editLines(string(text), key, line)
	if err != nil {
		return err
	}
	if out == string(text) {
		return nil
	}
	return writeFile(path, []byte(out))
}

// Unset removes key from the file. It does nothing when there is no file.
func Unset(path, key string) error {
	if _, old := retired[key]; !old && byName[key] == nil {
		return fmt.Errorf("unknown setting %q", key)
	}
	text, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if _, _, err := readFile(path); err != nil {
		return err
	}
	out, err := editLines(string(text), key, "")
	if err != nil {
		return err
	}
	if out == string(text) {
		return nil
	}
	return writeFile(path, []byte(out))
}

func leafOf(key string) string {
	_, leaf, ok := strings.Cut(key, ".")
	if !ok {
		return key
	}
	return leaf
}

var (
	tableLine = regexp.MustCompile(`^\s*\[([^\[\]]+)\]\s*(#.*)?$`)
	assignKey = regexp.MustCompile(`^\s*([A-Za-z0-9_.-]+)\s*=`)
)

// editLines replaces, removes or adds the line for key (newLine empty removes it) and keeps all other lines.
// A key written in a form it cannot edit line by line (a dotted key or an inline table) is reported rather
// than guessed at.
func editLines(text, key, newLine string) (string, error) {
	sec, leaf, dotted := strings.Cut(key, ".")
	if !dotted {
		sec, leaf = "", key
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	cur := ""
	found, lastInSec, firstTable := -1, -1, -1
	for i, l := range lines {
		if m := tableLine.FindStringSubmatch(l); m != nil {
			cur = strings.TrimSpace(m[1])
			if firstTable < 0 {
				firstTable = i
			}
			if cur == sec {
				lastInSec = i
			}
			continue
		}
		if m := assignKey.FindStringSubmatch(l); m != nil && cur == sec {
			lastInSec = i
			if m[1] == leaf {
				found = i
			}
		}
	}
	if found < 0 {
		if cur2, _, err := parse([]byte(strings.Join(lines, "\n"))); err == nil {
			if _, present := cur2[key]; present {
				return "", fmt.Errorf("%s is written in a form `config set` cannot edit in place; change it by hand", key)
			}
		}
	}
	switch {
	case found >= 0 && newLine != "":
		lines[found] = newLine
	case found >= 0:
		lines = append(lines[:found], lines[found+1:]...)
	case newLine == "":
	case lastInSec >= 0:
		lines = append(lines[:lastInSec+1], append([]string{newLine}, lines[lastInSec+1:]...)...)
	case sec == "":
		at := len(lines)
		if firstTable >= 0 {
			at = firstTable
		}
		lines = append(lines[:at], append([]string{newLine, ""}, lines[at:]...)...)
	default:
		lines = append(lines, "", "["+sec+"]", newLine)
	}
	if found < 0 && newLine == "" {
		return text, nil // nothing to remove: leave the file byte for byte as it is
	}
	out := strings.Join(lines, "\n") + "\n"
	if err := verifyEdit(text, out, key, newLine); err != nil {
		return "", err
	}
	return out, nil
}

func decode(text string) (map[string]any, error) {
	raw := map[string]any{}
	if err := toml.Unmarshal([]byte(text), &raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// verifyEdit parses the file before and after a line edit and refuses unless the decoded result is the
// original with only the requested key set or removed. Line matching cannot see TOML's own structure (a
// multi-line string holding an assignment-like line, a quoted table header), so the decoded tree, compared as
// a whole, decides whether the edit is safe to write.
func verifyEdit(before, after, key, newLine string) error {
	refuse := func(why string) error {
		return fmt.Errorf("%s cannot be edited line by line in this file (%s); change it by hand", key, why)
	}
	want, err := decode(before) // an independent copy to apply the expected change to
	if err != nil {
		return err
	}
	got, err := decode(after)
	if err != nil {
		return refuse("the result would not be valid TOML")
	}
	sec, leaf, dotted := strings.Cut(key, ".")
	if !dotted {
		sec, leaf = "", key
	}
	table := want
	if sec != "" {
		t, ok := want[sec].(map[string]any)
		if !ok {
			t = map[string]any{}
			want[sec] = t
		}
		table = t
	}
	if newLine == "" {
		delete(table, leaf)
	} else {
		nl, err := decode(newLine)
		if err != nil || len(nl) != 1 {
			return fmt.Errorf("internal: bad setting line %q", newLine)
		}
		table[leaf] = nl[leaf]
	}
	if !reflect.DeepEqual(want, got) {
		return refuse("another setting would change")
	}
	return nil
}

func header(all bool) string {
	h := "# satmux-flight config\n# Written only by `satmux-flight config init` and `satmux-flight config set`.\n"
	if !all {
		h += "# Keys not listed here use the built-in default (see `satmux-flight config show`).\n"
	}
	return h
}

// tomlValue writes s as a TOML value. Strings are escaped by TOML's own rules, not Go's.
func tomlValue(k Key, s string) string {
	if k.Kind != String {
		return s
	}
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"' || r == '\\':
			b.WriteByte('\\')
			b.WriteRune(r)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\t':
			b.WriteString(`\t`)
		case r < 0x20 || r == 0x7f:
			fmt.Fprintf(&b, `\u%04X`, r)
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}

func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// writeDefaults renders a whole file: every default, commented.
func writeDefaults(path string) error {
	var b bytes.Buffer
	b.WriteString(header(true))
	section := ""
	for _, k := range Keys {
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
		fmt.Fprintf(&b, "%s = %s  # %s\n", leaf, tomlValue(k, k.Default), k.Help)
	}
	return writeFile(path, b.Bytes())
}
