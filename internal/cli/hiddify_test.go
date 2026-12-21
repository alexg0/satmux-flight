package cli

import (
	"context"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/hiddify"
)

// hiddifyInstalled makes the computer hold Hiddify for the test, found at the paths the test names.
func hiddifyInstalled(t *testing.T, in hiddify.Install) {
	t.Helper()
	old := hiddifyEnv
	t.Cleanup(func() { hiddifyEnv = old })
	dir := t.TempDir()
	app := filepath.Join(dir, "Hiddify.app")
	core := filepath.Join(app, "Contents/Helpers/Hiddify Core.app/Contents/MacOS/Hiddify")
	os.MkdirAll(filepath.Dir(core), 0o755)
	os.WriteFile(core, []byte("#!/bin/sh\n"), 0o755)
	e := hiddify.OS("darwin")
	e.Run = func(string, ...string) (string, error) { return "5.9.15\n", nil }
	hiddifyEnv = func() hiddify.Env { return e }
	run("config", "set", "hiddify.path", app)
}

// Intent (task goal): ssh, manual and plugin backends refuse client = hiddify, with a clear message and before
// anything is started or any backend is called.
func TestHiddifyClientIsRefusedOnBackendsWithoutTheSingboxMachine(t *testing.T) {
	home := setup(t)
	calls := plugin(t, "mine", `echo "ENDPOINT 127.0.0.1 1 mine-1 new"`)
	for _, b := range []string{"ssh", "manual", "mine"} {
		code, _, errOut := run("up", "--client", "hiddify", "--backend", b)
		if code != 2 || !strings.Contains(errOut, "client = hiddify needs the fly backend") || !strings.Contains(errOut, b) {
			t.Errorf("backend %s: exit %d, want 2 with the reason\n%s", b, code, errOut)
		}
	}
	if b, _ := os.ReadFile(calls); len(b) != 0 {
		t.Errorf("the plugin backend was called:\n%s", b)
	}
	if readSession(stateDir(home)) != nil {
		t.Error("a session was recorded for a refused start")
	}
	// The setting alone, from the environment, is refused the same way.
	t.Setenv("SATMUX_CLIENT", "hiddify")
	if code, _, _ := run("up", "--backend", "manual"); code != 2 {
		t.Errorf("SATMUX_CLIENT=hiddify with manual: exit %d, want 2", code)
	}
}

// Intent (task goal): a missing Hiddify is found before a node is acquired, so it never costs one.
func TestHiddifyMissingIsFoundBeforeAcquiringANode(t *testing.T) {
	setup(t)
	fakeFly(t, "ok")
	old := hiddifyEnv
	t.Cleanup(func() { hiddifyEnv = old })
	e := hiddify.OS("darwin")
	e.Home = t.TempDir()
	e.Stat = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	hiddifyEnv = func() hiddify.Env { return e }
	code, _, errOut := run("up", "--client", "hiddify")
	if code != 2 || !strings.Contains(errOut, "Hiddify app was not found") || !strings.Contains(errOut, "never bundle") {
		t.Errorf("exit %d\n%s", code, errOut)
	}
	if b, _ := os.ReadFile(filepath.Join(os.Getenv("FAKE_DIR"), "calls.log")); strings.Contains(string(b), "apps create") {
		t.Errorf("a node was made although Hiddify is missing:\n%s", b)
	}
}

// Intent (task goal): up writes a 0600 profile with the multiplex block (smux, 4 connections, min_streams 4) in a
// 0700 folder; core mode also writes the full settings file, 0600; both go when the session ends.
func TestHiddifyFilesAreOwnerOnlyAndHoldTheMultiplexBlock(t *testing.T) {
	home := setup(t)
	run("config", "set", "hiddify.mode", "core")
	a := testApp()
	cfg, err := a.load(map[string]string{"client": "hiddify"})
	if err != nil {
		t.Fatal(err)
	}
	const key = "AAECAwQFBgcICQoLDA0ODw=="
	profile, err := writeHiddifyFiles(cfg, "203.0.113.7", key)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(stateDir(home), "hiddify")
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Errorf("folder mode %v, want 0700", fi.Mode().Perm())
	}
	for _, n := range []string{"profile.json", "settings.json"} {
		if fi, err := os.Stat(filepath.Join(dir, n)); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("%s: %v %v, want 0600", n, fi, err)
		}
	}
	var p struct {
		Outbounds []struct {
			Type, Server string
			Port         int `json:"server_port"`
			Multiplex    struct {
				Protocol       string
				MaxConnections int `json:"max_connections"`
				MinStreams     int `json:"min_streams"`
			}
		}
	}
	if err := json.Unmarshal(profile, &p); err != nil {
		t.Fatal(err)
	}
	o := p.Outbounds[0]
	if o.Type != "shadowsocks" || o.Server != "203.0.113.7" || o.Port != 8444 || o.Multiplex.Protocol != "smux" || o.Multiplex.MaxConnections != 4 || o.Multiplex.MinStreams != 4 {
		t.Errorf("outbound %+v", o)
	}
	removeHiddifyFiles(cfg)
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("the folder with the key stays after the session")
	}
}

func appSession(t *testing.T, home string) {
	t.Helper()
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	writeSession(st, &session{Pins: map[string]string{"backend": "fly", "port": "8443", "client": "hiddify", "hiddify.mode": "app", "http_port": "8118", "socks_port": "1080", "carriers": "4"},
		Addr: "127.0.0.1:8443", ID: "satmux-temp-lhr-abcdef"})
}

// Intent (task goal): off and auto-off ask the person to press Disconnect, and the node is ended only after the
// connections to port 8444 have ended.
func TestOffWaitsForHiddifyToDisconnectBeforeEndingTheNode(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	appSession(t, home)
	oldPoll, oldProbe := appPollEvery, phoneProbe
	appPollEvery = 10 * time.Millisecond
	t.Cleanup(func() { appPollEvery, phoneProbe = oldPoll, oldProbe })
	var asks atomic.Int32
	phoneProbe = func(_ context.Context, _ *fly.Fly, app string) (int, error) {
		if app != "satmux-temp-lhr-abcdef" {
			t.Errorf("asked about %s, not the session's node", app)
		}
		if asks.Add(1) < 4 {
			return 2, nil // still connected
		}
		return 0, nil
	}
	a := testApp()
	cfg, err := a.loadActive(nil)
	if err != nil {
		t.Fatal(err)
	}
	proceed, err := a.awaitDisconnect(context.Background(), cfg, nil)
	if err != nil || !proceed || asks.Load() != 4 {
		t.Fatalf("proceed=%v err=%v asks=%d; want it to wait for the 4th reading", proceed, err, asks.Load())
	}
	if !strings.Contains(a.Err.(interface{ String() string }).String(), "press Disconnect in the Hiddify app") {
		t.Errorf("the person was never asked to disconnect:\n%s", a.Err)
	}
}

// Intent (task goal): a shutdown that an `up` renewed while it waited does not end anything, and a readout that
// fails is not taken for "disconnected".
func TestDisconnectWaitStopsForARenewalAndNeverTreatsAnErrorAsDone(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	appSession(t, home)
	oldPoll, oldProbe := appPollEvery, phoneProbe
	appPollEvery = 10 * time.Millisecond
	t.Cleanup(func() { appPollEvery, phoneProbe = oldPoll, oldProbe })
	phoneProbe = func(context.Context, *fly.Fly, string) (int, error) { return 0, os.ErrDeadlineExceeded }
	a := testApp()
	cfg, _ := a.loadActive(nil)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if proceed, err := a.awaitDisconnect(ctx, cfg, nil); proceed || err == nil {
		t.Errorf("an unreadable connection count let the node go: proceed=%v err=%v", proceed, err)
	}
	calls := 0
	if proceed, err := a.awaitDisconnect(context.Background(), cfg, func() bool { calls++; return false }); proceed || err != nil || calls != 1 {
		t.Errorf("renewed: proceed=%v err=%v guard calls=%d", proceed, err, calls)
	}
}

// Intent (task goal): the node is deleted only after the connections end applies to a node that off would delete;
// a kept node stays and a satmux client has nothing to wait for.
func TestDisconnectWaitAppliesOnlyToANodeOffWouldDelete(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	oldProbe := phoneProbe
	t.Cleanup(func() { phoneProbe = oldProbe })
	phoneProbe = func(context.Context, *fly.Fly, string) (int, error) {
		t.Error("connections were counted")
		return 5, nil
	}
	st := stateDir(home)
	os.MkdirAll(st, 0o700)
	a := testApp()
	pins := map[string]string{"backend": "fly", "port": "8443", "client": "hiddify", "hiddify.mode": "app"}
	writeSession(st, &session{Pins: pins, ID: "satmux-kept-lhr-abcdef"})
	cfg, _ := a.loadActive(nil)
	if proceed, err := a.awaitDisconnect(context.Background(), cfg, nil); !proceed || err != nil {
		t.Errorf("kept node: proceed=%v err=%v", proceed, err)
	}
	writeSession(st, &session{Pins: map[string]string{"backend": "fly", "port": "8443"}, ID: "satmux-temp-lhr-abcdef"})
	cfg, _ = a.loadActive(nil)
	if proceed, err := a.awaitDisconnect(context.Background(), cfg, nil); !proceed || err != nil {
		t.Errorf("satmux client: proceed=%v err=%v", proceed, err)
	}
}

// Intent (task goal): status and doctor show the client, Hiddify's version and whether port 8444 answers.
func TestStatusAndDoctorShowTheClientHiddifyVersionAndPort8444(t *testing.T) {
	home := setup(t)
	fakeFly(t, "ok")
	hiddifyInstalled(t, hiddify.Install{})
	appSession(t, home)
	old := serverDialTimeout
	serverDialTimeout = 300 * time.Millisecond
	t.Cleanup(func() { serverDialTimeout = old })
	code, out, errOut := run("status", "--json")
	if code != 0 {
		t.Fatalf("status exit %d\n%s", code, errOut)
	}
	var s struct {
		ClientKind string `json:"client_kind"`
		Hiddify    struct {
			Mode, Version, Server string
			ServerAnswers         bool `json:"server_answers"`
		}
	}
	if err := json.Unmarshal([]byte(out), &s); err != nil {
		t.Fatal(err, out)
	}
	if s.ClientKind != "hiddify (app mode)" || s.Hiddify.Version != "5.9.15" || s.Hiddify.Server != "127.0.0.1:8444" || s.Hiddify.ServerAnswers {
		t.Errorf("status with nothing on 8444: %+v", s)
	}
	l, err := net.Listen("tcp", "127.0.0.1:8444")
	if err != nil {
		t.Skipf("port 8444 is busy here: %v", err)
	}
	defer l.Close()
	_, text, _ := run("status")
	for _, want := range []string{"hiddify (app mode)", "Hiddify 5.9.15", "server port 127.0.0.1:8444 answers"} {
		if !strings.Contains(text, want) {
			t.Errorf("status text lacks %q:\n%s", want, text)
		}
	}
	_, rep, _ := run("doctor", "--json")
	for _, want := range []string{"client setting", "version 5.9.15", "127.0.0.1:8444 answers"} {
		if !strings.Contains(rep, want) {
			t.Errorf("doctor lacks %q:\n%s", want, rep)
		}
	}
}
