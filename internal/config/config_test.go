package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func scratch(t *testing.T) (Paths, map[string]string) {
	home := t.TempDir()
	e := map[string]string{"HOME": home}
	return FindPaths(env(e)), e
}

// Intent (spec): flags, then SATMUX_* variables, then the file, then defaults.
func TestPrecedence(t *testing.T) {
	p, e := scratch(t)
	if err := Set(p.Config, "fly.region", "lhr"); err != nil {
		t.Fatal(err)
	}
	if err := Set(p.Config, "duration", "2h"); err != nil {
		t.Fatal(err)
	}
	e["SATMUX_FLY_REGION"] = "fra"
	flags := map[string]string{"fly.region": "sin"}
	c, err := Load(p, env(e), flags)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range []struct {
		key, val string
		src      Source
	}{
		{"fly.region", "sin", SourceFlag},
		{"duration", "2h", SourceFile},
		{"delete_after", "30m", SourceDefault},
		{"carriers", "4", SourceDefault},
	} {
		if c.Get(w.key) != w.val || c.Source(w.key) != w.src {
			t.Errorf("%s = %q from %s; want %q from %s", w.key, c.Get(w.key), c.Source(w.key), w.val, w.src)
		}
	}
	c, _ = Load(p, env(e), nil)
	if c.Get("fly.region") != "fra" || c.Source("fly.region") != SourceEnv {
		t.Errorf("without the flag the variable must win over the file, got %q from %s", c.Get("fly.region"), c.Source("fly.region"))
	}
	delete(e, "SATMUX_FLY_REGION")
	c, _ = Load(p, env(e), nil)
	if c.Get("fly.region") != "lhr" || c.Source("fly.region") != SourceFile {
		t.Errorf("without the variable the file must win over the default, got %q from %s", c.Get("fly.region"), c.Source("fly.region"))
	}
}

// Intent (captain): the file is written only by config init or config set; loading never creates it.
func TestLoadNeverWrites(t *testing.T) {
	p, e := scratch(t)
	c, err := Load(p, env(e), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Get("backend") != "fly" || c.Get("port") != "8443" {
		t.Errorf("defaults wrong: backend=%q port=%q", c.Get("backend"), c.Get("port"))
	}
	if _, err := os.Stat(filepath.Dir(p.Config)); !os.IsNotExist(err) {
		t.Errorf("Load created the config folder: %v", err)
	}
}

// Intent (captain): set records only the keys changed from their defaults; setting a default removes the key.
func TestSetRecordsOnlyChanges(t *testing.T) {
	p, _ := scratch(t)
	if err := Set(p.Config, "fly.region", "lhr"); err != nil {
		t.Fatal(err)
	}
	if err := Set(p.Config, "duration", "5h"); err != nil { // equals the default
		t.Fatal(err)
	}
	b, _ := os.ReadFile(p.Config)
	s := string(b)
	if !strings.Contains(s, "[fly]") || !strings.Contains(s, `region = "lhr"`) {
		t.Errorf("fly.region not recorded:\n%s", s)
	}
	if strings.Contains(s, "duration") || strings.Contains(s, "carriers") {
		t.Errorf("default-valued keys were written:\n%s", s)
	}
	if err := Set(p.Config, "fly.region", "auto"); err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(p.Config)
	if strings.Contains(string(b), "region") {
		t.Errorf("setting a key back to its default should remove it:\n%s", b)
	}
	if fi, _ := os.Stat(p.Config); fi.Mode().Perm() != 0o600 {
		t.Errorf("config mode %v", fi.Mode().Perm())
	}
}

func TestInitWritesAllDefaultsAndRefusesOverwrite(t *testing.T) {
	p, e := scratch(t)
	if err := Init(p.Config, false); err != nil {
		t.Fatal(err)
	}
	if err := Init(p.Config, false); err == nil {
		t.Error("second init without --force must fail")
	}
	c, err := Load(p, env(e), nil)
	if err != nil {
		t.Fatalf("a freshly written init file must load: %v", err)
	}
	for _, k := range Keys {
		if c.Source(k.Name) != SourceFile {
			t.Errorf("%s not read from the init file (source %s)", k.Name, c.Source(k.Name))
		}
		if c.Get(k.Name) != k.Default {
			t.Errorf("%s = %q, want default %q", k.Name, c.Get(k.Name), k.Default)
		}
	}
}

func TestRejectsBadValuesAndUnknownKeys(t *testing.T) {
	p, e := scratch(t)
	if err := Set(p.Config, "carriers", "many"); err == nil {
		t.Error("non-numeric carriers accepted")
	}
	if err := Set(p.Config, "nope", "1"); err == nil {
		t.Error("unknown key accepted")
	}
	e["SATMUX_CARRIERS"] = "x"
	if _, err := Load(p, env(e), nil); err == nil {
		t.Error("bad env value accepted")
	}
	os.MkdirAll(filepath.Dir(p.Config), 0o700)
	os.WriteFile(p.Config, []byte("bogus = 1\n[fly]\nregion = \"lhr\"\n"), 0o600)
	delete(e, "SATMUX_CARRIERS")
	c, err := Load(p, env(e), nil)
	if err != nil || len(c.Unknown) != 1 || c.Unknown[0] != "bogus" {
		t.Errorf("unknown key not reported: %v %v", err, c.Unknown)
	}
}

func TestPaths(t *testing.T) {
	p := FindPaths(env(map[string]string{"HOME": "/h"}))
	if p.Config != "/h/.config/satmux-flight/config.toml" || p.Key != "/h/.config/satmux-flight/psk" || p.State != "/h/.local/state/satmux-flight" {
		t.Errorf("%+v", p)
	}
	p = FindPaths(env(map[string]string{"HOME": "/h", "XDG_CONFIG_HOME": "/x", "SATMUX_FLIGHT_STATE": "/s"}))
	if p.Config != "/x/satmux-flight/config.toml" || p.State != "/s" {
		t.Errorf("%+v", p)
	}
	p = FindPaths(env(map[string]string{"HOME": "/h", "SATMUX_FLIGHT_CONFIG": "/c/my.toml"}))
	if p.Config != "/c/my.toml" || p.Key != "/c/psk" {
		t.Errorf("%+v", p)
	}
}

// Intent: route.git and route.gh, which `config init` once wrote into every file, stop doing anything when git
// and gh move to the shell hook. A file that still holds them reads without an unknown-key warning, `config
// set` names what replaced them, and `config unset` takes them out.
func TestRetiredRouteKeysAreQuietAndRemovable(t *testing.T) {
	p, e := scratch(t)
	os.MkdirAll(filepath.Dir(p.Config), 0o700)
	os.WriteFile(p.Config, []byte("[route]\nsystem = true\ngit = true\ngh = false\n"), 0o600)
	c, err := Load(p, env(e), nil)
	if err != nil || len(c.Unknown) != 0 {
		t.Fatalf("a file with retired keys: unknown %v, err %v", c.Unknown, err)
	}
	if c.Get("route.shell") != "true" {
		t.Errorf("route.shell = %q, want the default true", c.Get("route.shell"))
	}
	if err := Set(p.Config, "route.gh", "true"); err == nil || !strings.Contains(err.Error(), "route.shell") {
		t.Errorf("setting a retired key: %v", err)
	}
	for _, k := range []string{"route.git", "route.gh"} {
		if err := Unset(p.Config, k); err != nil {
			t.Fatalf("unset %s: %v", k, err)
		}
	}
	if text, _ := os.ReadFile(p.Config); string(text) != "[route]\nsystem = true\n" {
		t.Errorf("after unsetting the retired keys:\n%s", text)
	}
}

// Intent: setting one key must not damage the file's other content (comments, other keys, other tables), and
// whatever it writes must be valid TOML that reads back as typed.
func TestSetPreservesTheRestAndWritesValidTOML(t *testing.T) {
	p, e := scratch(t)
	original := "# my notes stay\nbackend = \"ssh\"\nport = 9000 # custom\n\n[ssh]\nhost = \"me@vps\"\n\n[route]\nlaunchd = true\n"
	os.MkdirAll(filepath.Dir(p.Config), 0o700)
	os.WriteFile(p.Config, []byte(original), 0o600)

	if err := Set(p.Config, "fly.region", "lhr"); err != nil { // new table
		t.Fatal(err)
	}
	if err := Set(p.Config, "ssh.dir", `we"ird\dir`); err != nil { // quoting, existing table
		t.Fatal(err)
	}
	if err := Set(p.Config, "carriers", "+08"); err != nil { // integer spelling is normalized
		t.Fatal(err)
	}
	if err := Set(p.Config, "port", "9100"); err != nil { // replace an existing line in place
		t.Fatal(err)
	}
	text, _ := os.ReadFile(p.Config)
	for _, keep := range []string{"# my notes stay", `backend = "ssh"`, `host = "me@vps"`, "launchd = true"} {
		if !strings.Contains(string(text), keep) {
			t.Errorf("%q was lost:\n%s", keep, text)
		}
	}
	c, err := Load(p, env(e), nil)
	if err != nil {
		t.Fatalf("the edited file does not load: %v\n%s", err, text)
	}
	for k, want := range map[string]string{"fly.region": "lhr", "ssh.dir": `we"ird\dir`, "carriers": "8", "port": "9100", "ssh.host": "me@vps", "route.launchd": "true"} {
		if got := c.Get(k); got != want {
			t.Errorf("%s = %q, want %q\n%s", k, got, want, text)
		}
	}
	if err := Unset(p.Config, "port"); err != nil {
		t.Fatal(err)
	}
	text, _ = os.ReadFile(p.Config)
	if strings.Contains(string(text), "port = 9100") || !strings.Contains(string(text), "# my notes stay") {
		t.Errorf("unset removed the wrong thing:\n%s", text)
	}
}

// Intent: out-of-range numbers are rejected with a message, wherever they come from.
func TestRejectsOutOfRangeNumbers(t *testing.T) {
	p, e := scratch(t)
	for k, v := range map[string]string{"http_port": "70000", "port": "0", "carriers": "500", "duration": "9999999999h", "delete_after": "banana"} {
		if err := Set(p.Config, k, v); err == nil {
			t.Errorf("Set %s=%s accepted", k, v)
		}
		e[EnvName(k)] = v
		if _, err := Load(p, env(e), nil); err == nil {
			t.Errorf("env %s=%s accepted", k, v)
		}
		delete(e, EnvName(k))
	}
}

// Intent (review: single-key edits): an assignment-looking line inside a multi-line string, or a table written
// with a quoted name, is never edited or duplicated; the file stays as it was and Set reports an error.
func TestSetRefusesStructureLineEditingCannotSee(t *testing.T) {
	cases := []struct{ name, text, key, val string }{
		{"multiline string", "note = \"\"\"\nport = 1234\n\"\"\"\n", "port", "9100"},
		{"quoted table", "[\"fly\"]\nregion = \"lhr\"\n", "fly.region", "ams"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(p, []byte(c.text), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := Set(p, c.key, c.val); err == nil {
				t.Error("Set edited a file it cannot edit safely")
			}
			if got, _ := os.ReadFile(p); string(got) != c.text {
				t.Errorf("file changed: %q", got)
			}
		})
	}
}

// Intent (review: single-key edits): unsetting a key that is not in the file leaves the file byte for byte
// as it was (no trailing-line rewrite), and a quoted dotted key is kept untouched beside the table value.
func TestUnsetAbsentKeyIsANoOpAndQuotedDottedKeyIsKept(t *testing.T) {
	p := filepath.Join(t.TempDir(), "config.toml")
	text := "# mine\nport = 9100\n\n\n\"fly.region\" = \"ams\"\n\n"
	os.WriteFile(p, []byte(text), 0o600)
	if err := Unset(p, "carriers"); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(p); string(got) != text {
		t.Errorf("file rewritten: %q", got)
	}
	if err := Set(p, "fly.region", "lhr"); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	vals, _, err := parse(got)
	if err != nil || vals["fly.region"] != "lhr" || !strings.Contains(string(got), `"fly.region" = "ams"`) {
		t.Errorf("the table value must be set and the quoted literal kept: %v %q", err, got)
	}
}

// Intent (review: one-key edits): a quoted key that contains a dot is not the table path of the same spelling,
// so when both are present the table's value is always the one that is read.
func TestQuotedDottedKeyNeverShadowsTheTablePath(t *testing.T) {
	text := "\"fly.region\" = \"nrt\"\n[fly]\nregion = \"cdg\"\n"
	for i := 0; i < 50; i++ { // map iteration order varies, so a flaw shows within a few rounds
		vals, unknown, err := parse([]byte(text))
		if err != nil {
			t.Fatal(err)
		}
		if vals["fly.region"] != "cdg" || len(unknown) != 1 {
			t.Fatalf("value %q unknown %v", vals["fly.region"], unknown)
		}
	}
}

// Intent (captain): fly.kept_for is a duration of at most 720h; anything else is refused.
func TestKeptForMustBeAShortEnoughDuration(t *testing.T) {
	p, _ := scratch(t)
	if err := Set(p.Config, "fly.kept_for", "72h"); err != nil {
		t.Errorf("72h refused: %v", err)
	}
	for _, bad := range []string{"soon", "0", "9999h"} {
		if err := Set(p.Config, "fly.kept_for", bad); err == nil {
			t.Errorf("fly.kept_for %q accepted", bad)
		}
	}
}

// Intent (task goal): fly.leftover_after defaults to 24h and takes a length of at least an hour.
func TestLeftoverAfterDefaultsTo24hAndNeedsAnHour(t *testing.T) {
	p, e := scratch(t)
	c, err := Load(p, env(e), nil)
	if err != nil || c.Get("fly.leftover_after") != "24h" {
		t.Fatalf("default = %q, %v", c.Get("fly.leftover_after"), err)
	}
	if err := Set(p.Config, "fly.leftover_after", "36h"); err != nil {
		t.Errorf("36h refused: %v", err)
	}
	for _, bad := range []string{"soon", "0", "30m", "9999h"} {
		if err := Set(p.Config, "fly.leftover_after", bad); err == nil {
			t.Errorf("fly.leftover_after %q accepted", bad)
		}
	}
}

// Intent (task goal): client = satmux by default, hiddify through SATMUX_CLIENT or the --client flag; anything else
// is refused; hiddify.mode is app by default and takes app or core.
func TestClientSettings(t *testing.T) {
	p, e := scratch(t)
	c, err := Load(p, env(e), nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.Get("client") != "satmux" || c.Get("hiddify.mode") != "app" || c.Get("hiddify.path") != "" {
		t.Errorf("defaults: client=%q mode=%q path=%q", c.Get("client"), c.Get("hiddify.mode"), c.Get("hiddify.path"))
	}
	e["SATMUX_CLIENT"] = "hiddify"
	e["SATMUX_HIDDIFY_MODE"] = "core"
	c, err = Load(p, env(e), nil)
	if err != nil || c.Get("client") != "hiddify" || c.Get("hiddify.mode") != "core" || c.Source("client") != SourceEnv {
		t.Fatalf("env: %v client=%q mode=%q", err, c.Get("client"), c.Get("hiddify.mode"))
	}
	c, _ = Load(p, env(e), map[string]string{"client": "satmux"})
	if c.Get("client") != "satmux" || c.Source("client") != SourceFlag {
		t.Errorf("the flag must win over the variable: %q from %s", c.Get("client"), c.Source("client"))
	}
	for _, bad := range []map[string]string{{"client": "xray"}, {"hiddify.mode": "tun"}} {
		delete(e, "SATMUX_CLIENT")
		delete(e, "SATMUX_HIDDIFY_MODE")
		if _, err := Load(p, env(e), bad); err == nil {
			t.Errorf("%v must be refused", bad)
		}
	}
	if err := Set(p.Config, "client", "hiddify"); err != nil {
		t.Fatal(err)
	}
	if err := Set(p.Config, "hiddify.path", "/Applications/Hiddify.app"); err != nil {
		t.Fatal(err)
	}
	c, err = Load(p, env(e), nil)
	if err != nil || c.Get("client") != "hiddify" || c.Get("hiddify.path") != "/Applications/Hiddify.app" {
		t.Errorf("file: %v %q %q", err, c.Get("client"), c.Get("hiddify.path"))
	}
}
