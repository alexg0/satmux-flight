package cli

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/alexg0/satmux-flight/internal/fly"
	rt "github.com/alexg0/satmux-flight/internal/router"
)

// routerSSH puts a stand-in for ssh in front of the Mac's commands. It saves each remote script and its stdin
// under a folder, answers the probe with the given text, answers a copy with the digest of what it received (as
// the router's sha256sum does), and fails any script that contains FAKE_ROUTER_FAIL.
func routerSSH(t *testing.T, probe string) string {
	t.Helper()
	dir := t.TempDir()
	script := `#!/bin/bash
d="$FAKE_ROUTER_DIR"
script="${@: -1}"
n=$(( $(cat "$d/n" 2>/dev/null || echo 0) + 1 )); echo $n > "$d/n"
printf '%s\n' "$*" > "$d/args.$n"
printf '%s' "$script" > "$d/script.$n"
cat > "$d/stdin.$n"
if [ -n "$FAKE_ROUTER_FAIL" ] && [[ "$script" == *"$FAKE_ROUTER_FAIL"* ]]; then echo "remote failure" >&2; exit 1; fi
if [[ "$script" == *"uname -m"* ]]; then cat "$d/probe"; exit 0; fi
if [[ "$script" == *"_router status"* ]]; then cat "$d/status.json"; exit 0; fi
if [[ "$script" == *"_router doctor"* ]]; then cat "$d/doctor.json"; exit 0; fi
if [[ "$script" == *sha256sum* ]]; then shasum -a 256 "$d/stdin.$n" | cut -d' ' -f1; fi
if [[ "$script" == *"sing-box version"* ]]; then echo ok; fi
if [[ "$script" == *"_router up"* ]]; then echo "router mode is on" >&2; fi
exit 0
`
	bin := filepath.Join(t.TempDir(), "ssh")
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "probe"), []byte(probe), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SATMUX_FLIGHT_SSH", bin)
	t.Setenv("FAKE_ROUTER_DIR", dir)
	t.Setenv("FAKE_ROUTER_FAIL", "")
	return dir
}

const beryl = "machine=aarch64\narch=aarch64_cortex-a53\nrelease=OpenWrt 21.02-SNAPSHOT\nfw4=no\nfree_kb=190000\ninstalled=\nup=no\n"

func remoteScripts(t *testing.T, dir string) []string {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(dir, "script.*"))
	var out []string
	for i := 1; i <= len(files); i++ {
		b, err := os.ReadFile(filepath.Join(dir, "script."+strconv.Itoa(i)))
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, string(b))
	}
	return out
}

// fakeIPKFile writes a sing-box package shaped like SagerNet's, and registers its digest for arch for this test.
func fakeIPKFile(t *testing.T, arch string) string {
	t.Helper()
	tarGz := func(files map[string]string) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for n, c := range files {
			_ = tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(c)), Typeflag: tar.TypeReg})
			_, _ = tw.Write([]byte(c))
		}
		tw.Close()
		gz.Close()
		return buf.Bytes()
	}
	data := tarGz(map[string]string{"./usr/bin/sing-box": "SINGBOX", "./usr/share/licenses/sing-box/LICENSE": "GPL"})
	ipk := tarGz(map[string]string{"./data.tar.gz": string(data)})
	path := filepath.Join(t.TempDir(), "sing-box.ipk")
	if err := os.WriteFile(path, ipk, 0o644); err != nil {
		t.Fatal(err)
	}
	old, had := rt.SingboxSHA256[arch]
	rt.SingboxSHA256[arch] = rt.SHA256(ipk)
	t.Cleanup(func() {
		if had {
			rt.SingboxSHA256[arch] = old
		} else {
			delete(rt.SingboxSHA256, arch)
		}
	})
	return path
}

func elfFile(t *testing.T) string {
	p := filepath.Join(t.TempDir(), "satmux-flight-linux")
	if err := os.WriteFile(p, []byte("\x7fELF satmux"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// Intent (captain): install copies the matching linux program, sing-box checked by SHA-256, and "the kept node
// bundle from node export at 0600", then leaves the services disabled at boot.
func TestRouterInstallCopiesVerifiedFilesAndTheKeptNodeBundle(t *testing.T) {
	_, app := keepNode(t)
	dir := routerSSH(t, beryl)
	ipk := fakeIPKFile(t, "aarch64_cortex-a53")

	code, _, errOut := run("router", "install", "--host", "root@router.test", "--binary", elfFile(t), "--sing-box-ipk", ipk)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	scripts := strings.Join(remoteScripts(t, dir), "\n---\n")
	for _, want := range []string{"/usr/bin/satmux-flight", "/etc/satmux-flight/node.json", "umask 077", "chmod 600", "satmux-flight-client disable"} {
		if !strings.Contains(scripts, want) {
			t.Errorf("no script mentions %q:\n%s", want, scripts)
		}
	}
	// The bundle the router receives is the one node export writes.
	exported := filepath.Join(t.TempDir(), "export.json")
	if code, _, e := run("node", "export", exported); code != 0 {
		t.Fatalf("node export: %s", e)
	}
	want, _ := os.ReadFile(exported)
	found := false
	files, _ := filepath.Glob(filepath.Join(dir, "stdin.*"))
	for _, f := range files {
		if b, _ := os.ReadFile(f); bytes.Equal(b, want) {
			found = true
		}
	}
	if !found {
		t.Errorf("no copy carried the exported bundle for %s", app)
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args.1"))
	if !strings.Contains(string(args), "root@router.test") {
		t.Errorf("--host not used: %s", args)
	}
}

// Failure: a package with the wrong SHA-256 is refused before anything is copied to the router.
func TestRouterInstallRefusesAPackageWithTheWrongDigest(t *testing.T) {
	keepNode(t)
	dir := routerSSH(t, beryl)
	ipk := fakeIPKFile(t, "aarch64_cortex-a53")
	if err := os.WriteFile(ipk, []byte("tampered"), 0o644); err != nil {
		t.Fatal(err)
	}
	code, _, errOut := run("router", "install", "--binary", elfFile(t), "--sing-box-ipk", ipk)
	if code == 0 || !strings.Contains(errOut, "SHA-256") {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	if n := len(remoteScripts(t, dir)); n != 1 {
		t.Errorf("%d remote commands ran; only the probe may run before the check", n)
	}
}

// Intent: up takes the duration as its argument (or the duration setting) and runs the router's own up.
func TestRouterUpPassesTheDuration(t *testing.T) {
	setup(t)
	dir := routerSSH(t, beryl)
	if code, _, e := run("router", "up", "90m"); code != 0 {
		t.Fatalf("exit %d: %s", code, e)
	}
	got := remoteScripts(t, dir)
	if len(got) != 1 || got[0] != "/usr/bin/satmux-flight _router up --for '1h30m0s'" {
		t.Errorf("scripts: %q", got)
	}
	if code, _, _ := run("router", "up", "banana"); code != 2 {
		t.Errorf("bad duration exit %d", code)
	}
}

// Failure: a router that cannot be reached or refuses is a failed command with the reason, not a success.
func TestRouterUpAndOffReportFailures(t *testing.T) {
	setup(t)
	routerSSH(t, beryl)
	t.Setenv("FAKE_ROUTER_FAIL", "_router up")
	code, _, e := run("router", "up")
	if code != 5 || !strings.Contains(e, "left as it was") {
		t.Errorf("up: %d %s", code, e)
	}
	t.Setenv("FAKE_ROUTER_FAIL", "_router off")
	if code, _, e := run("router", "off"); code != 5 || !strings.Contains(e, "router off failed") {
		t.Errorf("off: %d %s", code, e)
	}
}

func TestRouterStatusShowsCarriersNodeAndRules(t *testing.T) {
	setup(t)
	dir := routerSSH(t, beryl)
	st := rt.Status{Version: "0.2.0", Installed: true, Up: true, Client: true, Singbox: true, Timer: true, Carriers: 3, Wanted: 4,
		Relay: "66.241.124.9:8443", Node: "satmux-kept-lhr-a1b2c3", Expires: time.Date(2026, 12, 28, 10, 0, 0, 0, time.Local).Unix(),
		Deadline: time.Now().Add(3 * time.Hour).Unix(), Firewall: "iptables", Rules: true, DNS: true}
	b, _ := json.Marshal(st)
	_ = os.WriteFile(filepath.Join(dir, "status.json"), b, 0o644)
	code, out, e := run("router", "status")
	if code != 0 {
		t.Fatalf("%d %s", code, e)
	}
	for _, want := range []string{"router mode: ON", "3 of 4 carriers up", "66.241.124.9:8443", "present (iptables)", "points at sing-box", "satmux-kept-lhr-a1b2c3", "auto-off:    in 3h"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
	_ = os.WriteFile(filepath.Join(dir, "status.json"), []byte(`{"installed":false}`), 0o644)
	if _, out, _ := run("router", "status"); !strings.Contains(out, "not installed") {
		t.Errorf("status of a bare router:\n%s", out)
	}
}

// Intent: doctor checks a configured router: its own results are shown after the Mac's, and a failure exits 1.
func TestRouterDoctor(t *testing.T) {
	setup(t)
	dir := routerSSH(t, strings.Replace(beryl, "installed=\n", "installed=test\n", 1))
	_ = os.WriteFile(filepath.Join(dir, "doctor.json"), []byte(`[{"level":"ok","name":"sing-box","detail":"sing-box version 1.14.10"},{"level":"fail","name":"node bundle","detail":"expired","fix":"satmux-flight router install"}]`), 0o644)
	code, out, _ := run("router", "doctor")
	if code != 1 || !strings.Contains(out, "node bundle: expired") || !strings.Contains(out, "-> satmux-flight router install") || !strings.Contains(out, "ok    sing-box") {
		t.Errorf("exit %d\n%s", code, out)
	}
	t.Setenv("FAKE_ROUTER_FAIL", "uname -m")
	if code, out, _ := run("router", "doctor"); code != 1 || !strings.Contains(out, "ssh") {
		t.Errorf("unreachable router: %d\n%s", code, out)
	}
}

func TestRouterUninstall(t *testing.T) {
	setup(t)
	dir := routerSSH(t, beryl)
	if code, _, e := run("router", "uninstall"); code != 0 {
		t.Fatalf("%d %s", code, e)
	}
	got := remoteScripts(t, dir)
	if len(got) != 2 || !strings.Contains(got[0], "_router off") || !strings.Contains(got[1], "rm -rf") {
		t.Errorf("scripts: %q", got)
	}
}

// Intent: `run` is the foreground client: it refuses an expired bundle and a bundle readable by others.
func TestRunRefusesBadBundles(t *testing.T) {
	keepNode(t)
	good := filepath.Join(t.TempDir(), "b.json")
	if code, _, e := run("node", "export", good); code != 0 {
		t.Fatal(e)
	}
	b, err := fly.ReadBundle(good)
	if err != nil {
		t.Fatal(err)
	}
	b.Expires = time.Now().Add(-time.Hour).Unix()
	data, _ := b.Marshal()
	expired := filepath.Join(t.TempDir(), "old.json")
	_ = os.WriteFile(expired, data, 0o600)
	if code, _, e := run("run", "--bundle", expired); code != 2 || !strings.Contains(e, "expired") {
		t.Errorf("expired: %d %s", code, e)
	}
	open := filepath.Join(t.TempDir(), "open.json")
	_ = os.WriteFile(open, data, 0o644)
	if code, _, e := run("run", "--bundle", open); code != 2 || !strings.Contains(e, "readable by other users") {
		t.Errorf("open mode: %d %s", code, e)
	}
}
