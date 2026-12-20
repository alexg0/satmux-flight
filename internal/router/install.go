package router

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strconv"
	"strings"
)

// Remote runs a shell command on the router with stdin, returning its output.
type Remote interface {
	Run(ctx context.Context, stdin io.Reader, script string) (string, error)
}

// SSH is a Remote that runs commands with the system's ssh, so the user's ssh config, keys and agent apply.
type SSH struct {
	Host string // user@host or an ssh config alias
	Bin  string // "ssh" by default
	// Out, when set, also receives the remote command's output as it arrives, for commands that take a while.
	Out io.Writer
}

func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// Run implements Remote. The script is one argument to the remote shell.
func (s SSH) Run(ctx context.Context, stdin io.Reader, script string) (string, error) {
	if s.Host == "" || strings.HasPrefix(s.Host, "-") {
		return "", fmt.Errorf("router host %q is not a host to connect to", s.Host)
	}
	bin := s.Bin
	if bin == "" {
		bin = "ssh"
	}
	cmd := exec.CommandContext(ctx, bin, "-o", "BatchMode=yes", "-o", "ConnectTimeout=15", "--", s.Host, script)
	cmd.Stdin = stdin
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	if s.Out != nil {
		cmd.Stderr = io.MultiWriter(&e, s.Out)
	}
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(e.String())
		if msg == "" {
			msg = strings.TrimSpace(o.String())
		}
		return o.String(), fmt.Errorf("ssh %s: %w: %s", s.Host, err, lastLines(msg, 4))
	}
	return o.String(), nil
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

// Info is what Probe learns about a router before anything is copied to it.
type Info struct {
	Machine     string // uname -m
	Arch        string // OpenWrt package architecture, e.g. aarch64_cortex-a53
	Release     string // e.g. OpenWrt 21.02-SNAPSHOT
	FW4         bool
	FreeKB      int64
	Installed   string // version of satmux-flight already on the router, if any
	StateOnFile bool   // router mode is up right now
}

const probeScript = `echo "machine=$(uname -m)"
. /etc/openwrt_release 2>/dev/null
echo "arch=$DISTRIB_ARCH"
echo "release=$DISTRIB_DESCRIPTION"
if command -v fw4 >/dev/null 2>&1; then echo fw4=yes; else echo fw4=no; fi
echo "free_kb=$(df -k /usr | awk 'NR==2 {print $4}')"
echo "installed=$(` + SatmuxBin + ` --version 2>/dev/null)"
if [ -e ` + StatePath + ` ]; then echo up=yes; else echo up=no; fi
`

// Probe reads the router's processor, OpenWrt package architecture, firewall and free flash.
func Probe(ctx context.Context, r Remote) (Info, error) {
	out, err := r.Run(ctx, nil, probeScript)
	if err != nil {
		return Info{}, err
	}
	var i Info
	for _, line := range strings.Split(out, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "machine":
			i.Machine = v
		case "arch":
			i.Arch = strings.Trim(v, "'\" ")
		case "release":
			i.Release = strings.Trim(v, "'\"")
		case "fw4":
			i.FW4 = v == "yes"
		case "free_kb":
			i.FreeKB, _ = strconv.ParseInt(v, 10, 64)
		case "installed":
			i.Installed = v
		case "up":
			i.StateOnFile = v == "yes"
		}
	}
	if i.Machine == "" || i.Arch == "" {
		return i, errors.New("this does not look like an OpenWrt router: it has no /etc/openwrt_release with DISTRIB_ARCH")
	}
	return i, nil
}

// Payload is everything install copies.
type Payload struct {
	Satmux   []byte // the linux satmux-flight program
	Singbox  []byte // SingboxPayload output
	Bundle   []byte // node export's file
	Settings Settings
}

// installReserveKB is kept free on the flash beyond the files themselves, so the router can still save its own
// settings.
const installReserveKB = 20 << 10

// Install copies the payload to the router and adds the services, disabled at boot. It stops before copying
// anything when router mode is up or the flash is too small, and replaces each file in one rename.
func Install(ctx context.Context, r Remote, info Info, p Payload, log func(string, ...any)) error {
	if err := p.Settings.Validate(); err != nil {
		return err
	}
	if info.StateOnFile {
		return errors.New("router mode is on right now; run `satmux-flight router off` before installing")
	}
	need := int64(len(p.Satmux)+singboxInstalledBytes(p.Singbox))/1024 + installReserveKB
	if info.Installed != "" {
		// A reinstall replaces the files one at a time, so only the largest new file needs room beside its old copy.
		// The router's flash compresses programs about as well as gzip, so the payload's size stands for the file's;
		// both programs together took 44 MB of a Beryl AX's flash on a first install.
		need = int64(max(len(p.Satmux), len(p.Singbox)))/1024 + installReserveKB
	}
	if info.FreeKB > 0 && info.FreeKB < need {
		return fmt.Errorf("the router has %d MB free on its flash and this needs about %d MB", info.FreeKB>>10, need>>10)
	}
	put := func(what, path string, data []byte, mode string) error {
		log("copying %s (%d KB)", what, len(data)/1024)
		want := SHA256(data)
		// The file replaces the live one only after the router's own sha256sum matches, so a damaged transfer
		// never overwrites a working program, bundle or init script.
		script := fmt.Sprintf(`umask 077; mkdir -p %[1]s && cat > %[2]s.new && chmod %[3]s %[2]s.new && got=$(sha256sum %[2]s.new | cut -d' ' -f1) && echo "$got" && [ "$got" = %[4]s ] && mv -f %[2]s.new %[2]s || { rm -f %[2]s.new; exit 1; }`,
			quote(dir(path)), quote(path), mode, quote(want))
		out, err := r.Run(ctx, bytes.NewReader(data), script)
		if got := strings.TrimSpace(out); got != "" && got != want {
			return fmt.Errorf("%s arrived with SHA-256 %s, not %s; the router's copy was left as it was", what, got, want)
		}
		if err != nil {
			return fmt.Errorf("copying %s: %w", what, err)
		}
		return nil
	}
	if err := put("satmux-flight", SatmuxBin, p.Satmux, "755"); err != nil {
		return err
	}
	if err := installSingbox(ctx, r, p.Singbox, log); err != nil {
		return err
	}
	if err := put("the node bundle", BundlePath, p.Bundle, "600"); err != nil {
		return err
	}
	if err := put("settings", SettingsPath, p.Settings.JSON(), "600"); err != nil {
		return err
	}
	for _, svc := range Services {
		script, err := InitScript(svc, p.Settings)
		if err != nil {
			return err
		}
		if err := put("service "+svc, InitPath(svc), []byte(script), "755"); err != nil {
			return err
		}
	}
	// disable removes any boot link; the check afterwards is the proof that none exists.
	var cmds []string
	for _, svc := range Services {
		cmds = append(cmds, InitPath(svc)+" disable")
	}
	out, err := r.Run(ctx, nil, strings.Join(cmds, "; ")+"; ls /etc/rc.d 2>/dev/null | grep satmux-flight || true")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != "" {
		return fmt.Errorf("a service is still enabled at boot (%s)", strings.TrimSpace(out))
	}
	return nil
}

func dir(p string) string { return p[:strings.LastIndex(p, "/")] }

// singboxInstalledBytes is a safe size for the unpacked program: the compressed payload is under half of it.
func singboxInstalledBytes(payload []byte) int { return len(payload) * 3 }

func installSingbox(ctx context.Context, r Remote, payload []byte, log func(string, ...any)) error {
	log("copying sing-box %s (%d KB, SHA-256 checked)", SingboxVersion, len(payload)/1024)
	stage := "/tmp/satmux-flight-stage" // tmpfs: it is gone after a restart, and the trap removes it sooner
	script := fmt.Sprintf(`set -e; trap 'rm -rf %[1]s' EXIT; rm -rf %[1]s; mkdir -p %[1]s/x; cat > %[1]s/payload.tgz
got=$(sha256sum %[1]s/payload.tgz | cut -d' ' -f1)
[ "$got" = %[6]s ] || { echo "the package arrived damaged: $got" >&2; exit 1; }
tar xzf %[1]s/payload.tgz -C %[1]s/x; rm -f %[1]s/payload.tgz
chmod 755 %[1]s/x/usr/bin/sing-box
v=$(%[1]s/x/usr/bin/sing-box version | head -1)
case "$v" in *%[2]s) ;; *) echo "unexpected: $v" >&2; exit 1;; esac
mkdir -p %[3]s
mv -f %[1]s/x/usr/share/licenses/sing-box/LICENSE %[4]s
mv -f %[1]s/x/usr/bin/sing-box %[5]s.new && mv -f %[5]s.new %[5]s
echo ok`, stage, SingboxVersion, ConfDir, LicensePath, SingboxBin, quote(SHA256(payload)))
	out, err := r.Run(ctx, bytes.NewReader(payload), script)
	if err != nil {
		return fmt.Errorf("unpacking sing-box on the router: %w", err)
	}
	if !strings.HasSuffix(strings.TrimSpace(out), "ok") {
		return fmt.Errorf("unpacking sing-box on the router: %s", out)
	}
	return nil
}

// Uninstall turns router mode off and removes everything install added.
func Uninstall(ctx context.Context, r Remote, log func(string, ...any)) error {
	log("turning router mode off")
	if out, err := r.Run(ctx, nil, fmt.Sprintf("[ ! -x %[1]s ] || %[1]s _router off", SatmuxBin)); err != nil {
		return fmt.Errorf("router off: %w (%s); nothing was removed", err, strings.TrimSpace(out))
	}
	var rm []string
	for _, svc := range Services {
		rm = append(rm, InitPath(svc))
	}
	rm = append(rm, SatmuxBin, SingboxBin, SatmuxBin+".new", SingboxBin+".new", ConfDir, StateDir, "/tmp/satmux-flight-stage")
	log("removing satmux-flight, sing-box and the node bundle from the router")
	var qs []string
	for _, p := range rm {
		qs = append(qs, quote(p))
	}
	_, err := r.Run(ctx, nil, "rm -rf "+strings.Join(qs, " "))
	return err
}
