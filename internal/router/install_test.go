package router

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// recordRemote stands in for ssh. It answers the copy scripts the way the router's sha256sum would, with the
// digest of what it was sent, and records every script with its stdin.
type recordRemote struct {
	scripts []string
	stdin   [][]byte
	corrupt bool // answer copies with the wrong digest
	reply   func(script string) (string, bool)
}

func (r *recordRemote) Run(ctx context.Context, stdin io.Reader, script string) (string, error) {
	var in []byte
	if stdin != nil {
		in, _ = io.ReadAll(stdin)
	}
	r.scripts = append(r.scripts, script)
	r.stdin = append(r.stdin, in)
	if r.reply != nil {
		if out, ok := r.reply(script); ok {
			return out, nil
		}
	}
	switch {
	case strings.Contains(script, "sing-box version"):
		if r.corrupt {
			return "", fmt.Errorf("the package arrived damaged")
		}
		return "ok\n", nil
	case strings.Contains(script, "sha256sum"):
		if r.corrupt {
			return strings.Repeat("0", 64) + "\n", nil
		}
		return SHA256(in) + "\n", nil
	}
	return "", nil
}

func goodPayload() Payload {
	return Payload{Satmux: []byte("\x7fELFsatmux"), Singbox: []byte("sing-box payload"), Bundle: []byte(`{"version":2}`), Settings: DefaultSettings()}
}

func info() Info {
	return Info{Machine: "aarch64", Arch: "aarch64_cortex-a53", FreeKB: 200 << 10}
}

// Intent: install copies the program, sing-box, the bundle at 0600, settings and three init scripts, and leaves
// none enabled at boot.
func TestInstallCopiesEverythingAndDisablesBoot(t *testing.T) {
	r := &recordRemote{}
	if err := Install(context.Background(), r, info(), goodPayload(), func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	joined := strings.Join(r.scripts, "\n")
	for _, want := range []string{
		"cat > '/usr/bin/satmux-flight'.new && chmod 755",
		"cat > '/etc/satmux-flight/node.json'.new && chmod 600",
		"cat > '/etc/satmux-flight/router.json'.new && chmod 600",
		"cat > '/etc/init.d/satmux-flight-client'.new && chmod 755",
		"cat > '/etc/init.d/satmux-flight-singbox'.new && chmod 755",
		"cat > '/etc/init.d/satmux-flight-timer'.new && chmod 755",
		"/etc/init.d/satmux-flight-timer disable",
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("no script contains %q", want)
		}
	}
	if !strings.Contains(joined, "umask 077") {
		t.Error("files are not written under umask 077")
	}
	for _, s := range r.scripts {
		if strings.Contains(s, " enable") {
			t.Errorf("a service is enabled: %s", s)
		}
	}
}

// Failure: a copy that arrives with a different digest stops the install and is not moved into place.
func TestInstallStopsOnCorruptCopy(t *testing.T) {
	r := &recordRemote{corrupt: true}
	err := Install(context.Background(), r, info(), goodPayload(), func(string, ...any) {})
	if err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Fatalf("err = %v", err)
	}
	if len(r.scripts) > 2 {
		t.Errorf("went on after the failure: %d scripts", len(r.scripts))
	}
}

// Failure: a service still linked into /etc/rc.d after disable is an error, not a quiet pass.
func TestInstallFailsIfEnabledAtBoot(t *testing.T) {
	r := &recordRemote{reply: func(s string) (string, bool) {
		if strings.Contains(s, "ls /etc/rc.d") {
			return "S99satmux-flight-client\n", true
		}
		return "", false
	}}
	if err := Install(context.Background(), r, info(), goodPayload(), func(string, ...any) {}); err == nil || !strings.Contains(err.Error(), "enabled at boot") {
		t.Fatalf("err = %v", err)
	}
}

// Failure: the router replaces a file only after its own digest check, so a damaged transfer cannot overwrite the
// live program, bundle or init script, and the staging folder for sing-box is removed on any exit.
func TestInstallMovesIntoPlaceOnlyAfterTheDigestCheck(t *testing.T) {
	r := &recordRemote{}
	if err := Install(context.Background(), r, info(), goodPayload(), func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	checked := 0
	for _, s := range r.scripts {
		if !strings.Contains(s, "mv -f") {
			continue
		}
		cmp := strings.Index(s, `[ "$got" = `)
		if cmp < 0 || cmp > strings.Index(s, "mv -f") {
			t.Errorf("a move comes before the digest comparison:\n%s", s)
		}
		if strings.Contains(s, "/tmp/satmux-flight-stage") && !strings.Contains(s, "trap 'rm -rf /tmp/satmux-flight-stage' EXIT") {
			t.Errorf("sing-box staging is not cleaned on exit:\n%s", s)
		}
		checked++
	}
	if checked < 6 {
		t.Errorf("only %d scripts move a file into place", checked)
	}
}

func TestInstallRefusals(t *testing.T) {
	i := info()
	i.StateOnFile = true
	r := &recordRemote{}
	if err := Install(context.Background(), r, i, goodPayload(), func(string, ...any) {}); err == nil || len(r.scripts) != 0 {
		t.Errorf("install over a running router mode: %v, %d scripts", err, len(r.scripts))
	}
	i = info()
	i.FreeKB = 30 << 10
	p := goodPayload()
	p.Singbox = make([]byte, 28<<20)
	if err := Install(context.Background(), r, i, p, func(string, ...any) {}); err == nil || !strings.Contains(err.Error(), "free") || len(r.scripts) != 0 {
		t.Errorf("install on a full flash: %v, %d scripts", err, len(r.scripts))
	}
	p = goodPayload()
	p.Settings.LAN = `br-lan"; reboot; "`
	if err := Install(context.Background(), r, info(), p, func(string, ...any) {}); err == nil {
		t.Error("hostile LAN name accepted")
	}
}

func TestProbe(t *testing.T) {
	r := &recordRemote{reply: func(string) (string, bool) {
		return "machine=aarch64\narch=aarch64_cortex-a53\nrelease=OpenWrt 21.02-SNAPSHOT\nfw4=no\nfree_kb=183000\ninstalled=\nup=no\n", true
	}}
	i, err := Probe(context.Background(), r)
	if err != nil || i.Arch != "aarch64_cortex-a53" || i.FW4 || i.FreeKB != 183000 || i.Machine != "aarch64" {
		t.Errorf("%+v %v", i, err)
	}
	r = &recordRemote{reply: func(string) (string, bool) { return "machine=Linux\narch=\n", true }}
	if _, err := Probe(context.Background(), r); err == nil {
		t.Error("a machine with no OpenWrt release was accepted")
	}
}

func TestUninstallTurnsOffThenRemoves(t *testing.T) {
	r := &recordRemote{}
	if err := Uninstall(context.Background(), r, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(r.scripts[0], "/usr/bin/satmux-flight _router off") {
		t.Errorf("first script: %s", r.scripts[0])
	}
	for _, p := range []string{"/etc/satmux-flight", "/usr/bin/sing-box", "/usr/bin/satmux-flight", "/etc/init.d/satmux-flight-client"} {
		if !strings.Contains(r.scripts[1], "'"+p+"'") {
			t.Errorf("%s is not removed", p)
		}
	}
}

func fakeIPK(t *testing.T, binary string) []byte {
	t.Helper()
	tarGz := func(files map[string]string, order []string) []byte {
		var buf bytes.Buffer
		gz := gzip.NewWriter(&buf)
		tw := tar.NewWriter(gz)
		for _, n := range order {
			if err := tw.WriteHeader(&tar.Header{Name: n, Mode: 0o644, Size: int64(len(files[n])), Typeflag: tar.TypeReg}); err != nil {
				t.Fatal(err)
			}
			_, _ = tw.Write([]byte(files[n]))
		}
		tw.Close()
		gz.Close()
		return buf.Bytes()
	}
	data := tarGz(map[string]string{"./usr/bin/sing-box": binary, "./usr/share/licenses/sing-box/LICENSE": "GPL", "./etc/init.d/sing-box": "x"},
		[]string{"./usr/bin/sing-box", "./usr/share/licenses/sing-box/LICENSE", "./etc/init.d/sing-box"})
	return tarGz(map[string]string{"./debian-binary": "2.0\n", "./data.tar.gz": string(data)}, []string{"./debian-binary", "./data.tar.gz"})
}

// Intent: only sing-box and its licence are taken from the package; its init script and firewall4 dependency,
// which this firmware cannot use, are never installed.
func TestSingboxPayloadKeepsOnlyBinaryAndLicence(t *testing.T) {
	payload, err := SingboxPayload(fakeIPK(t, "BINARY"))
	if err != nil {
		t.Fatal(err)
	}
	gr, _ := gzip.NewReader(bytes.NewReader(payload))
	tr := tar.NewReader(gr)
	got := map[string]string{}
	modes := map[string]int64{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		b, _ := io.ReadAll(tr)
		got[h.Name], modes[h.Name] = string(b), h.Mode
	}
	if len(got) != 2 || got["usr/bin/sing-box"] != "BINARY" || got["usr/share/licenses/sing-box/LICENSE"] != "GPL" || modes["usr/bin/sing-box"] != 0o755 {
		t.Errorf("payload: %v %v", got, modes)
	}
	if _, err := SingboxPayload([]byte("not a package")); err == nil {
		t.Error("garbage accepted")
	}
}

// Intent: "installs SagerNet's sing-box 1.14.10 ... with its SHA-256 checked": a package whose digest differs
// from the one compiled in is refused, and so is an architecture SagerNet does not build.
func TestFetchSingboxChecksSHA256(t *testing.T) {
	ipk := fakeIPK(t, "BINARY")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1.14.10/sing-box_1.14.10_openwrt_testarch.ipk" {
			http.NotFound(w, r)
			return
		}
		w.Write(ipk)
	}))
	defer srv.Close()
	oldBase, oldTable := SingboxBase, SingboxSHA256
	SingboxBase = srv.URL
	SingboxSHA256 = map[string]string{"testarch": SHA256(ipk), "badarch": strings.Repeat("a", 64)}
	defer func() { SingboxBase, SingboxSHA256 = oldBase, oldTable }()

	if _, err := FetchSingbox(context.Background(), "testarch", nil); err != nil {
		t.Errorf("good package refused: %v", err)
	}
	if _, err := FetchSingbox(context.Background(), "testarch", append([]byte{}, append(ipk, 0)...)); err == nil || !strings.Contains(err.Error(), "SHA-256") {
		t.Errorf("a modified local package was accepted: %v", err)
	}
	SingboxSHA256["testarch"] = strings.Repeat("b", 64)
	if _, err := FetchSingbox(context.Background(), "testarch", nil); err == nil || !strings.Contains(err.Error(), "nothing was copied") {
		t.Errorf("a download with the wrong digest was accepted: %v", err)
	}
	if _, err := FetchSingbox(context.Background(), "mystery_arch", nil); err == nil {
		t.Error("an unknown architecture was accepted")
	}
}

// Intent: the release binary is the asset of the same version, checked against the release's checksums.txt.
func TestFetchSatmuxUsesReleaseChecksums(t *testing.T) {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	_ = tw.WriteHeader(&tar.Header{Name: "satmux-flight", Mode: 0o755, Size: 4, Typeflag: tar.TypeReg})
	_, _ = tw.Write([]byte("ELF!"))
	tw.Close()
	gz.Close()
	archive := buf.Bytes()
	sum := SHA256(archive)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v0.2.0/checksums.txt":
			w.Write([]byte(sum + "  satmux-flight_0.2.0_linux_arm64.tar.gz\n"))
		case "/v0.2.0/satmux-flight_0.2.0_linux_arm64.tar.gz":
			w.Write(archive)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := ReleaseBase
	ReleaseBase = srv.URL
	defer func() { ReleaseBase = old }()

	for _, v := range []string{"0.2.0", "v0.2.0"} {
		b, err := FetchSatmux(context.Background(), v, "arm64")
		if err != nil || string(b) != "ELF!" {
			t.Errorf("%s: %q %v", v, b, err)
		}
	}
	if _, err := FetchSatmux(context.Background(), "dev", "arm64"); err == nil || !strings.Contains(err.Error(), "--binary") {
		t.Errorf("a development build downloaded a release: %v", err)
	}
	if _, err := FetchSatmux(context.Background(), "0.2.0", "amd64"); err == nil {
		t.Error("an asset the checksums do not list was accepted")
	}
	ReleaseBase = srv.URL + "/bad"
	if _, err := FetchSatmux(context.Background(), "0.2.0", "arm64"); err == nil {
		t.Error("an unreachable release was accepted")
	}
}

func TestGoArch(t *testing.T) {
	for in, want := range map[string]string{"aarch64": "arm64", "x86_64": "amd64"} {
		if got, err := GoArch(in + "\n"); err != nil || got != want {
			t.Errorf("%s: %q %v", in, got, err)
		}
	}
	if _, err := GoArch("mips"); err == nil {
		t.Error("mips accepted")
	}
}

func TestInitScripts(t *testing.T) {
	s := DefaultSettings()
	c, _ := InitScript("satmux-flight-client", s)
	if !strings.Contains(c, "procd_set_param command /usr/bin/satmux-flight run --bundle /etc/satmux-flight/node.json --carriers 4 --socks 127.0.0.1:1080 --http 127.0.0.1:8118") {
		t.Errorf("client script:\n%s", c)
	}
	b, _ := InitScript("satmux-flight-singbox", s)
	if !strings.Contains(b, "procd_set_param command /usr/bin/sing-box run -c /tmp/satmux-flight/sing-box.json") {
		t.Errorf("sing-box script:\n%s", b)
	}
	tm, _ := InitScript("satmux-flight-timer", s)
	if strings.Contains(tm, "respawn") {
		t.Error("the timer respawns, so it would turn router mode off again after every up")
	}
	for _, sc := range []string{c, b, tm} {
		if strings.Contains(sc, "enable") && !strings.Contains(sc, "never enabled") {
			t.Errorf("script enables itself:\n%s", sc)
		}
	}
	if _, err := InitScript("other", s); err == nil {
		t.Error("unknown service accepted")
	}
}

// Failure: a reinstall onto a Beryl AX that already holds both programs (77 MB free after the first install, as
// measured on one) must go through; the same free space is too little for a first install.
func TestReinstallNeedsRoomOnlyForTheLargestFile(t *testing.T) {
	p := goodPayload()
	p.Satmux = make([]byte, 16<<20)
	p.Singbox = make([]byte, 29<<20)
	i := info()
	i.FreeKB = 77 << 10
	r := &recordRemote{}
	if err := Install(context.Background(), r, i, p, func(string, ...any) {}); err == nil || len(r.scripts) != 0 {
		t.Errorf("first install on 77 MB free: %v, %d scripts", err, len(r.scripts))
	}
	i.Installed = "dev"
	if err := Install(context.Background(), r, i, p, func(string, ...any) {}); err != nil {
		t.Errorf("reinstall on 77 MB free: %v", err)
	}
}

// Failure: the client and sing-box share a router with about 140 MB free, so their init scripts must cap each
// program's heap; the timer, which only sleeps, needs none.
func TestInitScriptsCapGoMemory(t *testing.T) {
	for svc, want := range map[string]string{"satmux-flight-client": "GOMEMLIMIT=40MiB", "satmux-flight-singbox": "GOMEMLIMIT=60MiB"} {
		s, err := InitScript(svc, DefaultSettings())
		if err != nil || !strings.Contains(s, "procd_set_param env GOGC=50 "+want) {
			t.Errorf("%s: %v\n%s", svc, err, s)
		}
	}
	s, _ := InitScript("satmux-flight-timer", DefaultSettings())
	if strings.Contains(s, "GOMEMLIMIT") {
		t.Errorf("timer capped:\n%s", s)
	}
}
