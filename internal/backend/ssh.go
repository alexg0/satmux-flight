package backend

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// SSH runs the relay on a Linux server you already have. It copies the relay binary and the key over ssh,
// starts the relay with nohup, and `down` stops it. It never deletes or reboots the host.
type SSH struct {
	Host   string // user@host or an ssh config alias
	Dir    string // folder on the server, relative to its home
	Binary string // Linux relay binary to copy; empty means this executable when it is the right kind
	Port   int
	SSHBin string   // "ssh" by default
	Self   string   // path of this executable
	Opts   []string // extra ssh options
}

func (s *SSH) Name() string { return "ssh" }

func (s *SSH) ssh() string {
	if s.SSHBin != "" {
		return s.SSHBin
	}
	return "ssh"
}

func (s *SSH) configured() error {
	if s.Host == "" {
		return Errf(ExitUsage, "satmux-flight config set ssh.host user@host", "ssh backend: ssh.host is not set")
	}
	if strings.HasPrefix(s.Host, "-") {
		return Errf(ExitUsage, "", "ssh.host %q must not start with a dash", s.Host)
	}
	return nil
}

func (s *SSH) dir() string {
	if s.Dir == "" {
		return ".satmux-flight"
	}
	return s.Dir
}

func q(x string) string { return "'" + strings.ReplaceAll(x, "'", `'\''`) + "'" }

// run runs a remote shell command with stdin.
func (s *SSH) run(ctx context.Context, stdin io.Reader, script string) (string, error) {
	args := append([]string{"-o", "BatchMode=yes", "-o", "ConnectTimeout=20"}, s.Opts...)
	args = append(args, "--", s.Host, script)
	cmd := exec.CommandContext(ctx, s.ssh(), args...)
	cmd.Stdin = stdin
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(e.String())
		code := ExitBackend
		if strings.Contains(msg, "Could not resolve") || strings.Contains(msg, "timed out") || strings.Contains(msg, "Connection refused") || strings.Contains(msg, "No route") {
			code = ExitNetwork
		}
		return o.String(), Errf(code, "check that `ssh "+s.Host+"` works without a password prompt", "ssh %s: %s", s.Host, lastLines(msg+"\n"+o.String(), 4))
	}
	return o.String(), nil
}

func (s *SSH) Check(ctx context.Context) error {
	if err := s.configured(); err != nil {
		return err
	}
	_, err := s.run(ctx, nil, "true")
	return err
}

func (s *SSH) remoteHost(ctx context.Context) string {
	out, err := exec.CommandContext(ctx, s.ssh(), "-G", "--", s.Host).Output()
	if err == nil {
		for _, l := range strings.Split(string(out), "\n") {
			if h, ok := strings.CutPrefix(l, "hostname "); ok && strings.TrimSpace(h) != "" {
				return strings.TrimSpace(h)
			}
		}
	}
	if _, h, ok := strings.Cut(s.Host, "@"); ok {
		return h
	}
	return s.Host
}

// binary picks the file to copy. The remote must be Linux; this executable qualifies only when it is
// Linux on the same architecture.
func (s *SSH) binary(ctx context.Context) (string, error) {
	out, err := s.run(ctx, nil, "uname -sm")
	if err != nil {
		return "", err
	}
	f := strings.Fields(out)
	if len(f) != 2 || f[0] != "Linux" {
		return "", Errf(ExitBackend, "the ssh backend needs a Linux server", "ssh %s is %q, not Linux", s.Host, strings.TrimSpace(out))
	}
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[f[1]]
	if s.Binary != "" {
		return s.Binary, nil
	}
	if runtime.GOOS == "linux" && runtime.GOARCH == arch && s.Self != "" {
		return s.Self, nil
	}
	return "", Errf(ExitUsage, "build one with GOOS=linux GOARCH="+arch+" go build ./cmd/satmux-flight, then satmux-flight config set ssh.binary /path/to/it",
		"the server is Linux %s but this machine is %s/%s: set ssh.binary to a Linux build of satmux-flight", f[1], runtime.GOOS, runtime.GOARCH)
}

// lstart is the remote shell's reading of a process's start time, with spaces normalised.
const lstart = `ps -p "$p" -o lstart= 2>/dev/null | sed 's/^ *//; s/  */ /g'`

// aliveCmd is true only when the pid file names a live process that is this relay. A pid file can outlive
// its process, and the number may by then belong to something else on a shared server.
//
// The pid file holds the pid and the process's start time, and both must still match, as well as the full
// command line: this folder's absolute relay path and this port. Another instance of the same program, or a
// process that reused the number, is never taken for this one.
func aliveCmd(d, port string) string {
	return `p=$(sed -n 1p ` + d + `/pid 2>/dev/null); st=$(sed -n 2p ` + d + `/pid 2>/dev/null); ` +
		`want="$(cd ` + d + ` 2>/dev/null && pwd -P)/relay relay --listen :` + port + `"; ` +
		`[ -n "$p" ] && [ -n "$st" ] && [ "$(` + lstart + `)" = "$st" ] && ps -p "$p" -o args= 2>/dev/null | grep -F -q -- "$want"`
}

// stopCmd stops that relay, waits for it to exit, fails if it will not, then removes the pid, version and key
// files. It never signals a process it cannot identify as this relay.
func stopCmd(d, port string) string {
	// ident answers 0 for this relay, 1 for a process that is positively something else (another start time
	// or command line), 2 for no process, and 3 when a live process cannot be inspected. 3 is never taken for
	// 1 or 2: the files stay so the stop can be retried, and nothing is signalled.
	ident := `ident() { kill -0 "$p" 2>/dev/null || return 2; c=$(` + lstart + `); a=$(ps -p "$p" -o args= 2>/dev/null); ` +
		`if [ -z "$st" ] || [ -z "$c" ] || [ -z "$a" ]; then return 3; fi; ` +
		`[ "$c" = "$st" ] && printf '%s' "$a" | grep -F -q -- "$want" && return 0; return 1; }; `
	unsure := `echo "cannot tell whether process $p is the relay; left running" >&2; exit 1`
	return `p=$(sed -n 1p ` + d + `/pid 2>/dev/null); st=$(sed -n 2p ` + d + `/pid 2>/dev/null); ` +
		`want="$(cd ` + d + ` 2>/dev/null && pwd -P)/relay relay --listen :` + port + `"; ` + ident +
		// A record that exists but gives no process id is not "nothing started": it may name a live relay.
		`if [ -e ` + d + `/pid ] && ! [ "$p" -gt 0 ] 2>/dev/null; then echo "the pid record exists but cannot be read; left in place" >&2; exit 1; fi; ` +
		`if [ -n "$p" ]; then ident; r=$?; [ $r -eq 3 ] && { ` + unsure + `; }; ` +
		`if [ $r -eq 0 ]; then kill "$p" || exit 1; i=0; while kill -0 "$p" 2>/dev/null && [ $i -lt 20 ]; do sleep 0.25; i=$((i+1)); done; ` +
		`ident; r=$?; [ $r -eq 3 ] && { ` + unsure + `; }; ` +
		`if [ $r -eq 0 ]; then kill -9 "$p" 2>/dev/null; sleep 0.5; ident; r=$?; [ $r -eq 1 ] || [ $r -eq 2 ] || { ` + unsure + `; }; fi; fi; fi; ` +
		`rm -f ` + d + `/pid ` + d + `/version ` + d + `/key`
}

func sha(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:8]) }

func (s *SSH) Up(ctx context.Context, key string) (Endpoint, error) {
	started := false
	ep, err := s.up(ctx, key, &started)
	if err != nil && started {
		return ep, MarkAcquired(err)
	}
	ep.Created = started
	return ep, err
}

// up does the work of Up and sets started once this call has started the relay, as opposed to finding one running.
func (s *SSH) up(ctx context.Context, key string, started *bool) (Endpoint, error) {
	if err := s.configured(); err != nil {
		return Endpoint{}, err
	}
	bin, err := s.binary(ctx)
	if err != nil {
		return Endpoint{}, err
	}
	bb, err := os.ReadFile(bin)
	if err != nil {
		return Endpoint{}, Errf(ExitUsage, "", "cannot read %s: %v", bin, err)
	}
	d, port := q(s.dir()), strconv.Itoa(s.Port)
	want := sha(bb) + "-" + sha([]byte(key))

	have, _ := s.run(ctx, nil, "cat "+d+"/version 2>/dev/null; if "+aliveCmd(d, port)+"; then echo running; fi")
	if strings.TrimSpace(have) != want+"\nrunning" {
		if _, err := s.run(ctx, nil, "mkdir -p "+d+" && chmod 700 "+d+" && { "+stopCmd(d, port)+"; }"); err != nil {
			return Endpoint{}, err
		}
		if _, err := s.run(ctx, bytes.NewReader([]byte(key+"\n")), "umask 077 && cat > "+d+"/key.new && mv "+d+"/key.new "+d+"/key"); err != nil {
			return Endpoint{}, err
		}
		if _, err := s.run(ctx, bytes.NewReader(bb), "cat > "+d+"/relay.new && chmod 700 "+d+"/relay.new && mv "+d+"/relay.new "+d+"/relay"); err != nil {
			return Endpoint{}, err
		}
		start := fmt.Sprintf("cd %s && { SATMUX_FLIGHT_KEY=\"$(cat key)\" nohup \"$(pwd -P)/relay\" relay --listen :%s </dev/null >relay.log 2>&1 & p=$!; st=$(%s); "+
			"if [ -z \"$st\" ]; then kill \"$p\" 2>/dev/null; echo 'cannot read the relay start time' >&2; exit 1; fi; "+
			"{ echo $p; echo \"$st\"; } > pid && [ -s pid ] || { kill \"$p\" 2>/dev/null; echo 'cannot record the relay process' >&2; exit 1; }; "+
			"echo %s > version || { kill \"$p\" 2>/dev/null; i=0; while kill -0 \"$p\" 2>/dev/null && [ $i -lt 20 ]; do sleep 0.25; i=$((i+1)); done; "+
			"if kill -0 \"$p\" 2>/dev/null; then echo 'cannot record the relay version, and the relay did not stop; its process record was kept for a later stop' >&2; "+
			"else rm -f pid; echo 'cannot record the relay version' >&2; fi; exit 1; }; }",
			d, port, lstart, want)
		if _, err := s.run(ctx, nil, start); err != nil {
			return Endpoint{}, err
		}
		*started = true
	}
	host := s.remoteHost(ctx)
	deadline := time.Now().Add(25 * time.Second)
	for {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, port), 3*time.Second)
		if err == nil {
			c.Close()
			return Endpoint{Host: host, Port: s.Port, ID: s.Host}, nil
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			log, _ := s.run(ctx, nil, "tail -n 5 "+d+"/relay.log 2>/dev/null")
			return Endpoint{}, Errf(ExitBackend, "open port "+port+"/tcp on the server's firewall", "the relay started on %s but port %s does not answer: %v\n%s", s.Host, port, err, strings.TrimSpace(log))
		}
		time.Sleep(time.Second)
	}
}

func (s *SSH) Status(ctx context.Context) (string, error) {
	if err := s.configured(); err != nil {
		return "", err
	}
	d := q(s.dir())
	out, err := s.run(ctx, nil, "if "+aliveCmd(d, strconv.Itoa(s.Port))+"; then echo running; else echo stopped; fi")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("ssh relay on %s: %s", s.Host, strings.TrimSpace(out)), nil
}

// stop kills the relay and removes the key. The host and its other files are left alone.
func (s *SSH) stop(ctx context.Context) error {
	d := q(s.dir())
	_, err := s.run(ctx, nil, stopCmd(d, strconv.Itoa(s.Port)))
	return err
}

func (s *SSH) Down(ctx context.Context, _ time.Duration) (string, error) {
	if err := s.configured(); err != nil {
		return "", err
	}
	if err := s.stop(ctx); err != nil {
		return "", err
	}
	return "stopped the relay on " + s.Host + " (the server itself is untouched)", nil
}

func (s *SSH) Destroy(ctx context.Context) error {
	if err := s.configured(); err != nil {
		return err
	}
	return s.stop(ctx)
}
