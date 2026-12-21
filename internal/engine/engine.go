// Package engine runs the two halves of the link: the relay on the ground and the client on the laptop.
// Both come from the copied satmux packages; this package only wires them to satmux-flight's key file,
// its status and the gh socket.
package engine

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"syscall"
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
	GhSocket string // unix socket path for gh; empty disables
	Log      *slog.Logger
}

// RunClient starts the carriers, the proxies and the gh socket, and blocks until ctx ends.
func RunClient(ctx context.Context, o ClientOptions) error {
	c := client.New(client.Options{Endpoint: o.Endpoint, Carriers: o.Carriers, HTTPAddr: o.HTTP, SOCKSAddr: o.SOCKS, Quality: -1, Log: o.Log})
	if err := c.Start(ctx); err != nil {
		return fmt.Errorf("start client: %w", err)
	}
	if o.GhSocket != "" {
		stop, err := serveGh(o.GhSocket, c.HTTPAddr(), o.Log)
		if err != nil {
			return err
		}
		defer stop()
	}
	o.Log.Info("client up", "relay", o.Endpoint.Addr, "http", c.HTTPAddr(), "socks", c.SOCKSAddr())
	<-ctx.Done()
	return nil
}

// ghTLS is nil in production, so GitHub's certificate is verified against the system roots. Tests set it.
var ghTLS *tls.Config

// serveGh answers gh's http_unix_socket. gh sends plain HTTP over the socket with the real host in the Host
// header; each request is sent on as HTTPS through the local proxy, so TLS to GitHub is verified on the Mac.
func serveGh(path, proxyAddr string, log *slog.Logger) (func(), error) {
	return ServeGh(path, proxyAddr, log)
}

// ServeGh serves gh's socket in front of any local HTTP proxy, so a client that is not satmux's (Hiddify's core)
// can carry gh too.
func ServeGh(path, proxyAddr string, log *slog.Logger) (func(), error) {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// The socket's folder sits in a shared /tmp: refuse it unless it is ours alone.
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || int(st.Uid) != os.Getuid() || fi.Mode().Perm()&0o077 != 0 || !fi.IsDir() {
		return nil, fmt.Errorf("gh socket folder %s must be a directory owned by you with mode 0700", dir)
	}
	// Checking, removing and binding happen under one lock, and so does the removal at shutdown, so two
	// sessions of this user cannot interleave and one never removes the other's socket.
	lk, err := os.OpenFile(filepath.Join(dir, "gh.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lk.Fd()), syscall.LOCK_EX); err != nil {
		lk.Close()
		return nil, err
	}
	defer lk.Close() // closing the file releases the lock
	// Only now is it safe to clear an old socket: the folder is ours, and a path that is not a socket is
	// never removed.
	if li, err := os.Lstat(path); err == nil {
		if li.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("gh socket path %s exists and is not a socket", path)
		}
		// The path is per user, not per session: a socket that still answers belongs to a live session,
		// whose gh routing this one must not break.
		c, derr := net.DialTimeout("unix", path, 500*time.Millisecond)
		if derr == nil {
			c.Close()
			return nil, fmt.Errorf("gh socket %s is in use by another running satmux-flight session; stop it first or turn off route.gh", path)
		}
		// Only a refused connection proves nobody listens; a timeout or any other error may be a busy
		// session, so the path is left alone. The owner is checked again at removal.
		if !errors.Is(derr, syscall.ECONNREFUSED) {
			return nil, fmt.Errorf("gh socket %s could not be checked (%v); not replacing it", path, derr)
		}
		if li2, err := os.Lstat(path); err != nil || li2.Mode()&os.ModeSocket == 0 || li2.Sys().(*syscall.Stat_t).Uid != uint32(os.Getuid()) {
			return nil, fmt.Errorf("gh socket path %s is not a socket of yours", path)
		}
		_ = os.Remove(path)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return nil, fmt.Errorf("gh socket: %w", err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		ln.Close()
		return nil, err
	}
	// Closing the listener must not unlink the path by itself: it may name another session's socket by then.
	ln.(*net.UnixListener).SetUnlinkOnClose(false)
	mine, err := os.Lstat(path)
	if err != nil {
		ln.Close()
		return nil, err
	}
	proxy, _ := url.Parse("http://" + proxyAddr)
	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = "https"
			r.Out.URL.Host = r.In.Host
			r.Out.Host = r.In.Host
			r.Out.Header.Set("Connection", "close")
		},
		Transport: &http.Transport{Proxy: http.ProxyURL(proxy), ForceAttemptHTTP2: false, DisableKeepAlives: true, TLSClientConfig: ghTLS},
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			log.Warn("gh request failed", "host", r.Host, "err", err)
			http.Error(w, "satmux-flight: "+err.Error(), http.StatusBadGateway)
		},
	}
	srv := &http.Server{Handler: rp, ReadHeaderTimeout: 30 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return func() {
		_ = srv.Close()
		l2, err := os.OpenFile(filepath.Join(dir, "gh.lock"), os.O_CREATE|os.O_RDWR, 0o600)
		if err == nil {
			defer l2.Close()
			_ = syscall.Flock(int(l2.Fd()), syscall.LOCK_EX)
		}
		if now, err := os.Lstat(path); err == nil && os.SameFile(now, mine) && now.ModTime().Equal(mine.ModTime()) { // never a replacement made since
			_ = os.Remove(path)
		}
	}, nil
}
