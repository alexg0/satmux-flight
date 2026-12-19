package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func setup(t *testing.T) (home string) {
	home = filepath.Join(t.TempDir(), "Users", "alice")
	os.MkdirAll(home, 0o700)
	for k, v := range map[string]string{
		"HOME": home, "XDG_CONFIG_HOME": "", "XDG_STATE_HOME": "", "SATMUX_FLIGHT_CONFIG": "", "SATMUX_FLIGHT_STATE": "",
		"SATMUX_BACKEND": "", "SATMUX_DURATION": "", "SATMUX_FLY_REGION": "", "FLY_API_TOKEN": "",
	} {
		t.Setenv(k, v)
	}
	return home
}

func run(args ...string) (int, string, string) {
	var o, e bytes.Buffer
	code := Run("test", args, &o, &e)
	return code, o.String(), e.String()
}

func fakeFly(t *testing.T, whoami string) {
	abs, _ := filepath.Abs("../fly/testdata/fakefly.sh")
	dir := t.TempDir()
	if err := os.Symlink(abs, filepath.Join(dir, "fly")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("FAKE_DIR", t.TempDir())
	t.Setenv("FAKE_WHOAMI", whoami)
}

// Intent (spec): exit codes 0 ok, 2 usage, 3 needs login, 4 network unreachable.
func TestExitCodes(t *testing.T) {
	setup(t)
	if code, _, _ := run("up", "banana"); code != 2 {
		t.Errorf("bad duration: exit %d, want 2", code)
	}
	if code, _, _ := run("up", "0"); code != 2 {
		t.Errorf("zero duration: exit %d, want 2", code)
	}
	if code, _, _ := run("bogus"); code != 2 {
		t.Errorf("unknown command: exit %d, want 2", code)
	}
	if code, _, _ := run("config", "set", "carriers", "many"); code != 2 {
		t.Errorf("bad config value: exit %d, want 2", code)
	}
	if code, out, _ := run("--version"); code != 0 || strings.TrimSpace(out) != "test" {
		t.Errorf("--version: %d %q", code, out)
	}
	for mode, want := range map[string]int{"notoken": 3, "rejected": 3, "proxy": 4} {
		fakeFly(t, mode)
		code, _, errOut := run("up", "1h")
		if code != want {
			t.Errorf("fly whoami %s: exit %d, want %d\n%s", mode, code, want, errOut)
		}
		if mode == "notoken" && !strings.Contains(errOut, "auth login") {
			t.Errorf("without a terminal, the login command must be printed: %s", errOut)
		}
		if mode == "proxy" && strings.Contains(errOut, "[y/N]") {
			t.Errorf("an unreachable Fly must not prompt: %s", errOut)
		}
	}
}

// Intent (captain): up, doctor, status and the installers never write the config file; only config init/set do.
func TestOnlyConfigCommandsWriteTheFile(t *testing.T) {
	home := setup(t)
	fakeFly(t, "notoken")
	cfgFile := filepath.Join(home, ".config", "satmux-flight", "config.toml")
	run("up", "1h")
	run("doctor", "--offline")
	run("status")
	run("config", "show")
	run("config", "path")
	run("off", "0")
	if _, err := os.Stat(cfgFile); !os.IsNotExist(err) {
		t.Fatalf("a command other than config init/set wrote %s", cfgFile)
	}
	if code, _, _ := run("config", "set", "fly.region", "lhr"); code != 0 {
		t.Fatalf("config set failed")
	}
	if b, _ := os.ReadFile(cfgFile); !strings.Contains(string(b), `region = "lhr"`) {
		t.Errorf("set did not write the file: %s", b)
	}
	code, out, _ := run("config", "show")
	if code != 0 || !strings.Contains(out, "fly.region") || !strings.Contains(out, "lhr") || !strings.Contains(out, "(file)") {
		t.Errorf("config show: %d\n%s", code, out)
	}
	code, out, _ = run("--region", "sin", "config", "show")
	if !strings.Contains(out, "sin") || !strings.Contains(out, "(flag)") {
		t.Errorf("the flag must win and say so:\n%s", out)
	}
}

// Intent (spec): doctor --json for agents; --report removes IPs; a key file readable by others is a failure with a fix.
func TestDoctorJSONAndKeyMode(t *testing.T) {
	home := setup(t)
	keyFile := filepath.Join(home, ".config", "satmux-flight", "psk")
	os.MkdirAll(filepath.Dir(keyFile), 0o700)
	os.WriteFile(keyFile, []byte("x"), 0o644)
	code, out, _ := run("doctor", "--offline", "--json")
	if code != 1 || !strings.Contains(out, `"name": "key file"`) || !strings.Contains(out, `"level": "fail"`) || !strings.Contains(out, "chmod") {
		t.Errorf("exit %d\n%s", code, out)
	}
	_, rep, _ := run("doctor", "--offline", "--report")
	if strings.Contains(rep, "alice") || !strings.Contains(rep, "[user]") {
		t.Errorf("--report leaked the home folder:\n%s", rep)
	}
}
