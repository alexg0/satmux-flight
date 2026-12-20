package engine

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Intent (SCR-595/spec): gh talks plain HTTP to its unix socket with the real host in the Host header; the
// request must leave over the local proxy as verified HTTPS to that host, and the answer must come back.
func TestGhSocketSendsHTTPSThroughProxy(t *testing.T) {
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Seen-Path", r.URL.Path)
		io.WriteString(w, "github says hi to "+r.Header.Get("Authorization"))
	}))
	defer origin.Close()
	pool := x509.NewCertPool()
	pool.AddCert(origin.Certificate())
	ghTLS = &tls.Config{RootCAs: pool, ServerName: "example.com"}
	defer func() { ghTLS = nil }()

	var gotConnect string
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			http.Error(w, "want CONNECT", 400)
			return
		}
		gotConnect = r.Host
		up, err := net.Dial("tcp", origin.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		hj := w.(http.Hijacker)
		c, _, _ := hj.Hijack()
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		go io.Copy(up, c)
		io.Copy(c, up)
		c.Close()
		up.Close()
	}))
	defer proxy.Close()

	dir, _ := os.MkdirTemp("/tmp", "sf-gh-")
	defer os.RemoveAll(dir)
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "gh.sock")
	stop, err := serveGh(sock, strings.TrimPrefix(proxy.URL, "http://"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()
	if fi, _ := os.Stat(sock); fi.Mode().Perm() != 0o600 {
		t.Errorf("socket mode %v", fi.Mode().Perm())
	}

	hc := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", sock)
	}}}
	req, _ := http.NewRequest("GET", "http://example.com:443/user", nil)
	req.Header.Set("Authorization", "token t0k3n")
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "github says hi to token t0k3n" || resp.Header.Get("X-Seen-Path") != "/user" {
		t.Errorf("status %d body %q path %q", resp.StatusCode, body, resp.Header.Get("X-Seen-Path"))
	}
	if gotConnect != "example.com:443" {
		t.Errorf("proxy was asked to CONNECT %q, want example.com:443", gotConnect)
	}
}

func TestServeGhRefusesForeignSocketFolder(t *testing.T) {
	dir, _ := os.MkdirTemp("/tmp", "sf-gh-")
	defer os.RemoveAll(dir)
	os.Chmod(dir, 0o777)
	victim := filepath.Join(dir, "gh.sock")
	os.WriteFile(victim, []byte("not ours to delete"), 0o600)
	if _, err := serveGh(victim, "127.0.0.1:1", slog.Default()); err == nil {
		t.Error("accepted a world-writable socket folder")
	}
	if _, err := os.Stat(victim); err != nil {
		t.Errorf("serveGh removed a path inside a folder it then refused: %v", err)
	}
}

// Intent (review: gh socket lifecycle): the socket path is shared by every session of a user, so a second
// session must refuse a live socket instead of unlinking it, while a stale socket file is cleared.
func TestServeGhRefusesLiveIncumbentAndClearsStale(t *testing.T) {
	dir, _ := os.MkdirTemp("/tmp", "sf-gh-")
	defer os.RemoveAll(dir)
	os.Chmod(dir, 0o700)
	sock := filepath.Join(dir, "gh.sock")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	stop, err := serveGh(sock, "127.0.0.1:1", log)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := serveGh(sock, "127.0.0.1:1", log); err == nil {
		t.Error("a second session took over a live socket")
	}
	if c, err := net.Dial("unix", sock); err != nil {
		t.Errorf("the incumbent's socket was broken: %v", err)
	} else {
		c.Close()
	}
	stop()
	stale, _ := net.Listen("unix", sock) // a socket file left behind by a dead process
	stale.(*net.UnixListener).SetUnlinkOnClose(false)
	stale.Close()
	stop2, err := serveGh(sock, "127.0.0.1:1", log)
	if err != nil {
		t.Fatalf("stale socket not cleared: %v", err)
	}
	stop2()
}

// Intent (review: real gh client): the gh binary itself, configured with http_unix_socket in a scratch config
// folder and a throwaway token, sends its request over the socket and gets the proxied answer back. No
// account, network or real GitHub host is involved. Skipped where gh is not installed.
func TestRealGhClientUsesTheSocket(t *testing.T) {
	ghBin, err := exec.LookPath("gh")
	if err != nil {
		t.Skip("gh is not installed")
	}
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"seen_path":"`+r.URL.Path+`","auth":"`+r.Header.Get("Authorization")+`"}`)
	}))
	defer origin.Close()
	pool := x509.NewCertPool()
	pool.AddCert(origin.Certificate())
	ghTLS = &tls.Config{RootCAs: pool, ServerName: "example.com"}
	defer func() { ghTLS = nil }()
	var mu sync.Mutex
	var connects []string
	seen := func() []string { // the proxy handler appends from its own goroutine
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), connects...)
	}
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		connects = append(connects, r.Host)
		mu.Unlock()
		up, err := net.Dial("tcp", origin.Listener.Addr().String())
		if err != nil {
			http.Error(w, err.Error(), 502)
			return
		}
		c, _, _ := w.(http.Hijacker).Hijack()
		io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")
		go io.Copy(up, c)
		io.Copy(c, up)
		c.Close()
		up.Close()
	}))
	defer proxy.Close()
	dir, _ := os.MkdirTemp("/tmp", "sf-gh-")
	defer os.RemoveAll(dir)
	os.Chmod(dir, 0o700)
	sock := filepath.Join(dir, "gh.sock")
	stop, err := serveGh(sock, strings.TrimPrefix(proxy.URL, "http://"), slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	// The host is under .invalid, which never resolves, so a gh that ignored the socket setting would fail
	// instead of leaving the machine. The environment carries no proxy, and every call is time-limited.
	const host = "gh.invalid"
	var env []string
	for _, kv := range os.Environ() {
		if k := strings.ToUpper(strings.SplitN(kv, "=", 2)[0]); k != "HTTPS_PROXY" && k != "HTTP_PROXY" && k != "ALL_PROXY" && k != "NO_PROXY" {
			env = append(env, kv)
		}
	}
	gh := func(env []string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, ghBin, args...)
		cmd.Env = env
		return cmd.CombinedOutput()
	}
	base := append(env, "GH_ENTERPRISE_TOKEN=throwaway", "GH_PROMPT_DISABLED=1", "GH_NO_UPDATE_NOTIFIER=1", "GH_HOST="+host)
	plain := append(append([]string{}, base...), "GH_CONFIG_DIR="+t.TempDir())
	if out, err := gh(plain, "api", "--hostname", host, "/user"); err == nil {
		t.Fatalf("gh reached %s without the socket setting, so this test would prove nothing: %s", host, out)
	}
	if n := len(seen()); n != 0 {
		t.Fatalf("the proxy saw %d connections without the socket setting", n)
	}
	env = append(append([]string{}, base...), "GH_CONFIG_DIR="+t.TempDir())
	if out, err := gh(env, "config", "set", "http_unix_socket", sock); err != nil {
		t.Fatalf("gh config set: %v\n%s", err, out)
	}
	out, err := gh(env, "api", "--hostname", host, "/user")
	if err != nil {
		t.Fatalf("gh api: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), `"auth": "token throwaway"`) && !strings.Contains(string(out), `"auth":"token throwaway"`) {
		t.Errorf("gh's request did not arrive through the socket with its token: %s", out)
	}
	if got := seen(); len(got) == 0 || !strings.HasPrefix(got[0], host) {
		t.Errorf("the proxy never saw a CONNECT to the gh host: %v", got)
	}
}

// Intent (review: gh socket lifecycle): when another session has replaced the socket at the shared path,
// this session's shutdown leaves that socket in place.
func TestServeGhStopLeavesAReplacementSocket(t *testing.T) {
	dir, _ := os.MkdirTemp("/tmp", "sf-gh-")
	defer os.RemoveAll(dir)
	os.Chmod(dir, 0o700)
	sock := filepath.Join(dir, "gh.sock")
	stop, err := serveGh(sock, "127.0.0.1:1", slog.New(slog.NewTextHandler(io.Discard, nil)))
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(sock)
	other, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	stop()
	if c, err := net.Dial("unix", sock); err != nil {
		t.Fatalf("shutdown removed another session's socket: %v", err)
	} else {
		c.Close()
	}
}
