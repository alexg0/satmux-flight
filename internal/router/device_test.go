package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alexg0/satmux-flight/internal/client"
	"github.com/alexg0/satmux-flight/internal/fly"
	"github.com/alexg0/satmux-flight/internal/keys"
)

// fakeRouter stands in for the router's programs. It keeps the state the real ones would: which services run,
// which iptables rules and chains exist, and whether dnsmasq was restarted. Every call is logged in order, which
// is what the ordering tests read.
type fakeRouter struct {
	mu        sync.Mutex
	calls     []string
	running   map[string]bool
	rules     map[string]bool // "nat jump", "filter jump", "nat chain", "filter chain"
	nft       bool
	failStart map[string]error
	failDo    string // an iptables call containing this text fails
	haveNft   bool
	haveFw4   bool
}

func newFake() *fakeRouter {
	return &fakeRouter{running: map[string]bool{}, rules: map[string]bool{}, failStart: map[string]error{}}
}

func (f *fakeRouter) log(s string) { f.calls = append(f.calls, s) }

func (f *fakeRouter) Exec(ctx context.Context, stdin, name string, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	line := name + " " + strings.Join(args, " ")
	switch {
	case strings.HasPrefix(name, "/etc/init.d/"):
		svc := filepath.Base(name)
		switch args[0] {
		case "running":
			if f.running[svc] {
				return nil, nil
			}
			return nil, errors.New("not running")
		case "start":
			f.log("start " + svc)
			if err := f.failStart[svc]; err != nil {
				return nil, err
			}
			f.running[svc] = true
		case "stop":
			f.log("stop " + svc)
			f.running[svc] = false
		case "restart":
			f.log("restart " + svc)
		}
		return nil, nil
	case name == SingboxBin:
		f.log("sing-box " + strings.Join(args, " "))
		if args[0] == "version" {
			return []byte("sing-box version 1.14.10\n\nEnvironment: go1.26\n"), nil
		}
		return nil, nil
	case name == "iptables":
		args = args[1:] // -w
		joined := strings.Join(args, " ")
		if strings.Contains(args[2], "-S") || args[2] == "-C" || args[2] == "-S" {
			f.log("iptables " + joined)
		}
		return f.iptables(args)
	case name == "nft":
		f.log(line)
		if stdin != "" {
			f.nft = true
		}
		if args[0] == "list" && !f.nft {
			return nil, errors.New("no such table")
		}
		if args[0] == "delete" {
			f.nft = false
		}
		return nil, nil
	}
	return nil, fmt.Errorf("unexpected program %s", line)
}

func (f *fakeRouter) iptables(args []string) ([]byte, error) {
	table := args[1]
	joined := strings.Join(args, " ")
	op := args[2]
	if f.failDo != "" && strings.Contains(joined, f.failDo) {
		f.log("iptables " + joined + " (fails)")
		return nil, errors.New("iptables failed")
	}
	switch {
	case op == "-N":
		f.log("iptables " + joined)
		f.rules[table+" chain"] = true
	case op == "-A":
		f.log("iptables " + joined)
	case op == "-I":
		f.log("iptables " + joined)
		f.rules[table+" jump"] = true
	case op == "-C":
		if !f.rules[table+" jump"] {
			return nil, errors.New("no such rule")
		}
	case op == "-S":
		if !f.rules[table+" chain"] {
			return nil, errors.New("no such chain")
		}
	case op == "-D":
		f.log("iptables " + joined)
		f.rules[table+" jump"] = false
	case op == "-F":
		f.log("iptables " + joined)
	case op == "-X":
		f.log("iptables " + joined)
		f.rules[table+" chain"] = false
	}
	return nil, nil
}

type testDevice struct {
	*Device
	fake    *fakeRouter
	root    string
	proxy   *httptest.Server
	fetches int
	fetchOK bool
	clock   sync.Mutex
	now     time.Time
}

// advance moves the clock the device reads, which a running timer reads from its own goroutine.
func (td *testDevice) advance(d time.Duration) {
	td.clock.Lock()
	defer td.clock.Unlock()
	td.now = td.now.Add(d)
}

func (td *testDevice) current() time.Time {
	td.clock.Lock()
	defer td.clock.Unlock()
	return td.now
}

// newTestDevice makes a router root with the settings, a real kept-node bundle, a sing-box file, the upstream
// resolver file and the dnsmasq configuration OpenWrt generates, plus a local server that answers the client's
// status the way the running client does.
func newTestDevice(t *testing.T) *testDevice {
	t.Helper()
	root := t.TempDir()
	td := &testDevice{fake: newFake(), root: root, fetchOK: true, now: time.Date(2026, 12, 20, 9, 0, 0, 0, time.UTC)}
	td.fake.haveNft = false
	st := client.Status{CarriersUp: 4, Relay: "66.241.124.9:8443"}
	td.proxy = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == client.PathStatus {
			_ = json.NewEncoder(w).Encode(st)
		}
	}))
	t.Cleanup(td.proxy.Close)
	s := DefaultSettings()
	s.HTTP = strings.TrimPrefix(td.proxy.URL, "http://")
	write := func(path, text string, mode os.FileMode) {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(text), mode); err != nil {
			t.Fatal(err)
		}
	}
	write(SettingsPath, string(s.JSON()), 0o600)
	write(SingboxBin, "#!/bin/sh\n", 0o755)
	write("/tmp/resolv.conf.d/resolv.conf.auto", "# Interface wwan\nnameserver 10.20.30.1\n", 0o644)
	write("/var/etc/dnsmasq.conf.cfg01411c", "conf-dir=/tmp/dnsmasq.d\nlocal=/lan/\n", 0o644)
	if err := os.MkdirAll(filepath.Join(root, "/tmp/dnsmasq.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, svc := range Services {
		write(InitPath(svc), "#!/bin/sh\n", 0o755)
	}
	key, err := keys.Generate()
	if err != nil {
		t.Fatal(err)
	}
	pin, err := key.Pin()
	if err != nil {
		t.Fatal(err)
	}
	b := fly.Bundle{Version: 2, App: "satmux-kept-lhr-a1b2c3", ID: "id1", Address: "66.241.124.9", Port: 8443, Token: key.Token, Pin: pin, Cert: key.Cert, Expires: td.now.Add(72 * time.Hour).Unix()}
	data, _ := b.Marshal()
	write(BundlePath, string(data), 0o600)

	td.Device = &Device{Root: root, Exec: td.fake.Exec, Have: func(n string) bool {
		return n == "iptables" || (n == "nft" && td.fake.haveNft) || (n == "fw4" && td.fake.haveFw4)
	},
		Now:  td.current,
		Poll: time.Millisecond, Patience: 50 * time.Millisecond,
		Fetch: func(ctx context.Context, proxy, target string) error {
			td.fake.mu.Lock()
			td.fake.log("fetch " + target)
			td.fetches++
			td.fake.mu.Unlock()
			if !td.fetchOK {
				return errors.New("status 502")
			}
			return nil
		},
		Resolve: func(ctx context.Context, addr, name string) ([]string, error) { return []string{"198.18.0.7"}, nil },
	}
	td.Log = func(f string, a ...any) { t.Logf(f, a...) }
	return td
}

func (td *testDevice) index(prefix string) int {
	for i, c := range td.fake.calls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

// Intent: "up starts the client, waits for carriers, test-fetches, then adds the redirect ... points dnsmasq at
// the fake-IP DNS" - in that order, with the timer last.
func TestUpOrder(t *testing.T) {
	td := newTestDevice(t)
	if err := td.Up(context.Background(), 5*time.Hour); err != nil {
		t.Fatal(err)
	}
	order := []string{"start satmux-flight-client", "fetch http://example.com/", "start satmux-flight-singbox", "iptables -t nat -N SATMUX_FLIGHT", "iptables -t nat -I PREROUTING", "restart dnsmasq", "start satmux-flight-timer"}
	last := -1
	for _, p := range order {
		i := td.index(p)
		if i < 0 {
			t.Fatalf("no call %q in %v", p, td.fake.calls)
		}
		if i <= last {
			t.Errorf("%q came out of order in %v", p, td.fake.calls)
		}
		last = i
	}
	if i := td.index("iptables -t nat -A SATMUX_FLIGHT -d 66.241.124.9/32"); i < 0 {
		t.Error("the relay's address is not exempt from the redirect")
	}
	dnsFile := filepath.Join(td.root, "/tmp/dnsmasq.d", DnsmasqName)
	b, err := os.ReadFile(dnsFile)
	if err != nil || !strings.Contains(string(b), "server=127.0.0.1#15353") {
		t.Errorf("dnsmasq file: %q %v", b, err)
	}
	st := td.Status(context.Background(), "test")
	if !st.Up || !st.Rules || !st.DNS || st.Carriers != 4 {
		t.Errorf("status after up: %+v", st)
	}
	var state State
	sb, _ := os.ReadFile(filepath.Join(td.root, StatePath))
	_ = json.Unmarshal(sb, &state)
	if want := td.current().Add(5 * time.Hour).Unix(); state.Deadline != want {
		t.Errorf("deadline %d, want %d", state.Deadline, want)
	}
	cfg, _ := os.ReadFile(filepath.Join(td.root, SingboxConf))
	if !strings.Contains(string(cfg), `"server": "10.20.30.1"`) {
		t.Errorf("the upstream DNS the router uses is not in sing-box's config:\n%s", cfg)
	}
}

// Failure: a relay that connects but cannot fetch must not take the LAN's connections: no rule, no dnsmasq file,
// and the services started so far are stopped again.
func TestUpFailedFetchLeavesNothing(t *testing.T) {
	td := newTestDevice(t)
	td.fetchOK = false
	err := td.Up(context.Background(), time.Hour)
	if err == nil || !strings.Contains(err.Error(), "test fetch") {
		t.Fatalf("err = %v", err)
	}
	if i := td.index("iptables -t nat -N"); i >= 0 {
		t.Errorf("rules were added: %v", td.fake.calls)
	}
	if td.fake.running["satmux-flight-client"] {
		t.Error("the client is still running")
	}
	if _, err := os.Stat(filepath.Join(td.root, "/tmp/dnsmasq.d", DnsmasqName)); err == nil {
		t.Error("dnsmasq file left behind")
	}
	if _, err := os.Stat(filepath.Join(td.root, StateDir)); err == nil {
		t.Error("state folder left behind")
	}
}

// Failure: carriers that never come up end in the same clean state.
func TestUpWithoutCarriers(t *testing.T) {
	td := newTestDevice(t)
	td.proxy.Close()
	err := td.Up(context.Background(), time.Hour)
	if err == nil || !strings.Contains(err.Error(), "carriers") {
		t.Fatalf("err = %v", err)
	}
	if td.index("iptables -t nat -N") >= 0 || td.fake.running["satmux-flight-client"] {
		t.Errorf("not clean: %v", td.fake.calls)
	}
}

// Intent: "off and the auto-off timer remove rules first, then stop services". The DNS file goes before the
// firewall rules, so no device keeps a fake IP that nothing redirects.
func TestOffRemovesRulesBeforeStoppingServices(t *testing.T) {
	td := newTestDevice(t)
	if err := td.Up(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	td.fake.calls = nil
	if err := td.Off(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	del := td.index("iptables -t nat -D PREROUTING")
	restart := td.index("restart dnsmasq")
	stopTimer := td.index("stop satmux-flight-timer")
	stopBox := td.index("stop satmux-flight-singbox")
	stopClient := td.index("stop satmux-flight-client")
	if del < 0 || restart < 0 || stopTimer < 0 || stopBox < 0 || stopClient < 0 {
		t.Fatalf("calls: %v", td.fake.calls)
	}
	if !(restart < del) {
		t.Errorf("dnsmasq restart must come before the firewall rules go: %v", td.fake.calls)
	}
	if !(del < stopTimer && restart < stopTimer && stopTimer < stopBox && stopBox < stopClient) {
		t.Errorf("order wrong: %v", td.fake.calls)
	}
	if _, err := os.Stat(filepath.Join(td.root, "/tmp/dnsmasq.d", DnsmasqName)); err == nil {
		t.Error("dnsmasq file still there")
	}
	if _, err := os.Stat(filepath.Join(td.root, StateDir)); err == nil {
		t.Error("state still there")
	}
	if st := td.Status(context.Background(), "x"); st.Rules || st.Up {
		t.Errorf("status after off: %+v", st)
	}
	// Off again, with everything already gone, is quiet and succeeds.
	if err := td.Off(context.Background(), false); err != nil {
		t.Errorf("second off: %v", err)
	}
}

// Failure: when a rule cannot be removed the services stay up, so the LAN's redirected connections still reach
// something, and the error says so.
func TestOffKeepsServicesWhenRulesStay(t *testing.T) {
	td := newTestDevice(t)
	if err := td.Up(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	td.fake.failDo = "-D PREROUTING"
	err := td.Off(context.Background(), false)
	if err == nil || !strings.Contains(err.Error(), "left running") {
		t.Fatalf("err = %v", err)
	}
	if !td.fake.running["satmux-flight-singbox"] || !td.fake.running["satmux-flight-client"] {
		t.Error("services were stopped with the rules still in place")
	}
}

// Intent: a second up renews the deadline and never adds a rule twice.
func TestUpAgainRenewsWithoutDuplicates(t *testing.T) {
	td := newTestDevice(t)
	if err := td.Up(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	td.advance(10 * time.Minute)
	td.fake.calls = nil
	if err := td.Up(context.Background(), 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	if td.index("iptables -t nat -D PREROUTING") < 0 {
		t.Errorf("the old jump was not removed before the new one: %v", td.fake.calls)
	}
	if n := countPrefix(td.fake.calls, "iptables -t nat -I PREROUTING"); n != 1 {
		t.Errorf("%d jumps added", n)
	}
	if n := countPrefix(td.fake.calls, "start "); n != 0 {
		t.Errorf("running services were started again: %v", td.fake.calls)
	}
	var state State
	sb, _ := os.ReadFile(filepath.Join(td.root, StatePath))
	_ = json.Unmarshal(sb, &state)
	if want := td.current().Add(2 * time.Hour).Unix(); state.Deadline != want {
		t.Errorf("deadline %d, want %d", state.Deadline, want)
	}
}

func countPrefix(calls []string, p string) int {
	n := 0
	for _, c := range calls {
		if strings.HasPrefix(c, p) {
			n++
		}
	}
	return n
}

// Intent: on a router with fw4, the rules are nftables, and off deletes the table.
func TestNftDialect(t *testing.T) {
	td := newTestDevice(t)
	td.fake.haveNft, td.fake.haveFw4 = true, true
	if err := td.Up(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if td.index("nft -f -") < 0 || td.index("iptables -t nat -N") >= 0 {
		t.Errorf("calls: %v", td.fake.calls)
	}
	if err := td.Off(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if td.index("nft delete table inet satmux_flight") < 0 || td.fake.nft {
		t.Errorf("table not deleted: %v", td.fake.calls)
	}
}

// Intent: the auto-off timer turns router mode off at the deadline, and does not stop itself mid-way.
func TestTimerTurnsOffAtDeadline(t *testing.T) {
	td := newTestDevice(t)
	if err := td.Up(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	td.fake.calls = nil
	done := make(chan error, 1)
	go func() { done <- td.Timer(context.Background()) }()
	time.Sleep(20 * time.Millisecond)
	td.fake.mu.Lock()
	if n := len(td.fake.calls); n != 0 {
		t.Errorf("timer acted before the deadline: %v", td.fake.calls)
	}
	td.fake.mu.Unlock()
	td.advance(61 * time.Minute)
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timer did not finish")
	}
	if td.index("iptables -t nat -D PREROUTING") < 0 || td.index("stop satmux-flight-singbox") < 0 {
		t.Errorf("calls: %v", td.fake.calls)
	}
	if td.index("stop satmux-flight-timer") >= 0 {
		t.Error("the timer stopped itself")
	}
}

// Failure: an expired bundle or a router with no upstream DNS is refused before any service starts.
func TestUpRefusals(t *testing.T) {
	cases := []struct {
		name, want string
		setup      func(*testDevice)
	}{
		{"expired bundle", "expired", func(td *testDevice) { td.advance(100 * time.Hour) }},
		{"no upstream", "upstream DNS", func(td *testDevice) {
			_ = os.Remove(filepath.Join(td.root, "/tmp/resolv.conf.d/resolv.conf.auto"))
		}},
		{"no conf-dir", "conf-dir", func(td *testDevice) {
			_ = os.Remove(filepath.Join(td.root, "/var/etc/dnsmasq.conf.cfg01411c"))
		}},
		{"conf-dir that survives a restart", "survives a restart", func(td *testDevice) {
			conf := filepath.Join(td.root, "/var/etc/dnsmasq.conf.cfg01411c")
			if err := os.WriteFile(conf, []byte("conf-dir=/etc/dnsmasq.d,*.conf\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}},
	}
	for _, c := range cases {
		td := newTestDevice(t)
		c.setup(td)
		if err := td.Up(context.Background(), time.Hour); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", c.name, err)
		}
		if len(td.fake.calls) != 0 {
			t.Errorf("%s: something ran: %v", c.name, td.fake.calls)
		}
	}
}

// Intent: doctor on a configured router reports ok for a good install, and fails for a service linked into boot,
// a bundle that others can read, and rules left with no service behind them.
func TestDeviceDoctor(t *testing.T) {
	levels := func(td *testDevice) map[string]string {
		m := map[string]string{}
		for _, r := range td.Doctor(context.Background(), "test") {
			m[r.Name] = string(r.Level)
		}
		return m
	}
	td := newTestDevice(t)
	for name, level := range levels(td) {
		if level != "ok" {
			t.Errorf("good install: %s is %s", name, level)
		}
	}
	if err := os.MkdirAll(filepath.Join(td.root, "/etc/rc.d"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/init.d/satmux-flight-client", filepath.Join(td.root, "/etc/rc.d/S99satmux-flight-client")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(td.root, BundlePath), 0o644); err != nil {
		t.Fatal(err)
	}
	td.fake.rules["nat jump"] = true
	got := levels(td)
	for _, name := range []string{"services at boot", "node bundle", "router mode"} {
		if got[name] != "fail" {
			t.Errorf("%s is %q, want fail (all: %v)", name, got[name], got)
		}
	}
}

// Failure: uninstall after a partial install (rules and services but no settings file) must still take the
// rules off rather than refuse.
func TestOffWorksWithoutSettingsFile(t *testing.T) {
	td := newTestDevice(t)
	if err := td.Up(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(td.root, SettingsPath)); err != nil {
		t.Fatal(err)
	}
	if err := td.Off(context.Background(), false); err != nil {
		t.Fatalf("off: %v", err)
	}
	if st := td.Status(context.Background(), "x"); st.Rules {
		t.Errorf("rules remain: %+v", st)
	}
}

// Failure: with the redirect gone and only the UDP 443 reject left, status must not call router mode up and
// doctor must flag it.
func TestPartialRulesAreNotUp(t *testing.T) {
	td := newTestDevice(t)
	if err := td.Up(context.Background(), time.Hour); err != nil {
		t.Fatal(err)
	}
	td.fake.rules["nat jump"] = false
	st := td.Status(context.Background(), "x")
	if st.Up || !st.Rules || !st.Partial {
		t.Errorf("status: %+v", st)
	}
	found := false
	for _, r := range td.Doctor(context.Background(), "test") {
		if r.Name == "router mode" && r.Level == "fail" && strings.Contains(r.Detail, "only some") {
			found = true
		}
	}
	if !found {
		t.Error("doctor did not flag the partial rules")
	}
}
