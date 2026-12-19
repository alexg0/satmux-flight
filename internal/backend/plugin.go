package backend

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// PluginPrefix names executables that act as backends: satmux-flight-backend-<name> on PATH.
const PluginPrefix = "satmux-flight-backend-"

// Plugin runs an external backend. Verbs arrive as the first argument: check, up, status, down <delay>,
// destroy. The key arrives on stdin for up. Exit codes mean what they mean for satmux-flight itself.
// The last stdout line of up is "ENDPOINT <host> <port> <id>".
type Plugin struct {
	PluginName string
	Env        []string // extra KEY=value for the plugin
}

func (p *Plugin) Name() string { return p.PluginName }

func (p *Plugin) run(ctx context.Context, stdin string, verb string, args ...string) (string, error) {
	bin, err := exec.LookPath(PluginPrefix + p.PluginName)
	if err != nil {
		return "", Errf(ExitUsage, "install a "+PluginPrefix+p.PluginName+" executable on PATH, or set backend to fly, ssh or manual",
			"no backend named %q: %s%s not found on PATH", p.PluginName, PluginPrefix, p.PluginName)
	}
	cmd := exec.CommandContext(ctx, bin, append([]string{verb}, args...)...)
	cmd.Env = append(os.Environ(), p.Env...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		code := ExitBackend
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			if c := ee.ExitCode(); c == ExitLogin || c == ExitNetwork {
				code = c
			}
		}
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = strings.TrimSpace(out.String())
		}
		return out.String(), Errf(code, "", "backend %s %s failed: %s", p.PluginName, verb, lastLines(msg, 5))
	}
	return out.String(), nil
}

func lastLines(s string, n int) string {
	l := strings.Split(strings.TrimSpace(s), "\n")
	if len(l) > n {
		l = l[len(l)-n:]
	}
	return strings.Join(l, "\n")
}

func (p *Plugin) Check(ctx context.Context) error { _, err := p.run(ctx, "", "check"); return err }

func (p *Plugin) Up(ctx context.Context, key string) (Endpoint, error) {
	out, err := p.run(ctx, key+"\n", "up")
	if err != nil {
		return Endpoint{}, err
	}
	return ParseEndpoint(out)
}

// ParseEndpoint finds the last ENDPOINT line in a backend's output.
func ParseEndpoint(out string) (Endpoint, error) {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		f := strings.Fields(lines[i])
		if len(f) >= 3 && f[0] == "ENDPOINT" {
			port, err := strconv.Atoi(f[2])
			if err != nil || port < 1 || port > 65535 {
				return Endpoint{}, Errf(ExitBackend, "", "backend printed a bad port in %q", lines[i])
			}
			e := Endpoint{Host: f[1], Port: port, ID: "node"}
			if len(f) >= 4 {
				e.ID = f[3]
			}
			return e, nil
		}
	}
	return Endpoint{}, Errf(ExitBackend, "", "backend printed no ENDPOINT <host> <port> <id> line")
}

func (p *Plugin) Status(ctx context.Context) (string, error) {
	out, err := p.run(ctx, "", "status")
	return strings.TrimSpace(out), err
}

func (p *Plugin) Down(ctx context.Context, delay time.Duration) (string, error) {
	out, err := p.run(ctx, "", "down", fmt.Sprintf("%ds", int(delay.Seconds())))
	return strings.TrimSpace(lastLines(out, 1)), err
}

func (p *Plugin) Destroy(ctx context.Context) error { _, err := p.run(ctx, "", "destroy"); return err }
