// Package engine runs the two halves of the link: the relay on the ground and the client on the laptop.
// Both come from the copied satmux packages; this package only wires them to satmux-flight's key file and
// its status.
package engine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"

	"github.com/alexg0/satmux-flight/internal/client"
	"github.com/alexg0/satmux-flight/internal/keys"
	"github.com/alexg0/satmux-flight/internal/relay"
	"github.com/alexg0/satmux-flight/internal/wire"
)

// KeyEnv carries the relay identity into the relay process. The laptop makes it and stages it as a Fly
// secret (or writes it to a 0600 file on an ssh host); the relay never generates its own.
const KeyEnv = "SATMUX_FLIGHT_KEY"

// ExpiresEnv is the optional time (Unix seconds) after which the relay stops serving and exits, so a kept node
// ends its own service at its expiry with the computer that made it switched off.
const ExpiresEnv = "SATMUX_FLIGHT_EXPIRES"

// RunRelay serves until ctx ends. keyEnc is keys.Key.Encode output.
func RunRelay(ctx context.Context, listen, keyEnc string, quality int, log *slog.Logger) error {
	k, err := keys.Decode(keyEnc)
	if err != nil {
		return err
	}
	dir, err := os.MkdirTemp("", "satmux-relay-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	if err := k.Materialize(dir); err != nil {
		return err
	}
	st, err := relay.LoadState(dir)
	if err != nil {
		return fmt.Errorf("relay state: %w", err)
	}
	srv := relay.NewServer(listen, st, relay.New(relay.Options{Token: st.Token, Quality: quality, Log: log}))
	ln, err := net.Listen("tcp", listen)
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	log.Info("relay listening", "addr", ln.Addr().String())
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve: %w", err)
	}
	return nil
}

// ClientOptions configure the local half.
type ClientOptions struct {
	Endpoint wire.Endpoint
	Carriers int
	HTTP     string // 127.0.0.1:8118
	SOCKS    string // 127.0.0.1:1080
	Log      *slog.Logger
}

// RunClient starts the carriers and the proxies, and blocks until ctx ends.
func RunClient(ctx context.Context, o ClientOptions) error {
	c := client.New(client.Options{Endpoint: o.Endpoint, Carriers: o.Carriers, HTTPAddr: o.HTTP, SOCKSAddr: o.SOCKS, Quality: -1, Log: o.Log})
	if err := c.Start(ctx); err != nil {
		return fmt.Errorf("start client: %w", err)
	}
	o.Log.Info("client up", "relay", o.Endpoint.Addr, "http", c.HTTPAddr(), "socks", c.SOCKSAddr())
	<-ctx.Done()
	return nil
}
