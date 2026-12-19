package backend

import (
	"context"
	"fmt"
	"net"
	"strconv"
	"time"
)

// Manual is a relay you run yourself at a host and port. It has no lifecycle: satmux-flight never starts,
// stops or deletes it.
type Manual struct {
	Host string
	Port int
}

func (m *Manual) Name() string { return "manual" }

func (m *Manual) addr() string { return net.JoinHostPort(m.Host, strconv.Itoa(m.Port)) }

func (m *Manual) configured() error {
	if m.Host == "" {
		return Errf(ExitUsage, "satmux-flight config set manual.host <host>", "manual backend: manual.host is not set")
	}
	return nil
}

func (m *Manual) Check(ctx context.Context) error {
	if err := m.configured(); err != nil {
		return err
	}
	d := net.Dialer{Timeout: 10 * time.Second}
	c, err := d.DialContext(ctx, "tcp", m.addr())
	if err != nil {
		return Errf(ExitNetwork, "is the relay running there, and is the port open?", "cannot reach %s: %v", m.addr(), err)
	}
	return c.Close()
}

func (m *Manual) Up(ctx context.Context, _ string) (Endpoint, error) {
	if err := m.configured(); err != nil {
		return Endpoint{}, err
	}
	return Endpoint{Host: m.Host, Port: m.Port, ID: "manual"}, nil
}

func (m *Manual) Status(ctx context.Context) (string, error) {
	if err := m.configured(); err != nil {
		return "", err
	}
	if err := m.Check(ctx); err != nil {
		return fmt.Sprintf("manual relay %s: not reachable", m.addr()), nil
	}
	return fmt.Sprintf("manual relay %s: reachable", m.addr()), nil
}

func (m *Manual) Down(context.Context, time.Duration) (string, error) {
	return "manual relay left running: satmux-flight does not manage it", nil
}

func (m *Manual) Destroy(context.Context) error { return nil }
