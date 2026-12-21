// Package hiddify finds the Hiddify the person installed and makes what satmux-flight hands it: the settings file
// and command line for Hiddify's own core, and the link that imports a profile into the Hiddify app.
//
// Hiddify is GPL-3.0. Nothing of it is bundled or linked: this package only runs the copy found on the computer.
package hiddify

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// Modes of client = hiddify.
const (
	ModeApp  = "app"
	ModeCore = "core"
)

// ProfileName is the name Hiddify lists the imported profile under.
const ProfileName = "satmux-flight"

// Fixed ports of Hiddify's own core (5.9.15): the core opens its control interface here whatever the settings
// say, so a second core, or the Hiddify app with its VPN on, makes a start fail.
var CorePorts = []int{17078, 16756}

// Install is what was found.
type Install struct {
	App     string // Hiddify.app on macOS, the hiddify program on Linux; empty when not found
	Core    string // the headless core: Hiddify Core's Hiddify on macOS, HiddifyCli on Linux; empty when not found
	Version string // from the app's Info.plist; the core prints none. "unknown" when it cannot be read
}

// Env is what Locate looks at, so a test can stand in for a computer.
type Env struct {
	GOOS     string
	Home     string
	LookPath func(string) (string, error)
	Stat     func(string) (os.FileInfo, error)
	Run      func(name string, args ...string) (string, error)
}

// OS is the real computer.
func OS(goos string) Env {
	home, _ := os.UserHomeDir()
	return Env{GOOS: goos, Home: home, LookPath: exec.LookPath, Stat: os.Stat, Run: func(n string, a ...string) (string, error) {
		out, err := exec.Command(n, a...).Output()
		return string(out), err
	}}
}

const macCoreRel = "Contents/Helpers/Hiddify Core.app/Contents/MacOS/Hiddify"

// Locate finds Hiddify for mode. path overrides the usual places: the Hiddify.app folder, or the core program.
// It reports what is missing in words that say how to fix it; an app it cannot find in app mode is an error,
// and so is a core it cannot find in core mode.
func Locate(e Env, mode, path string) (Install, error) {
	var in Install
	isFile := func(p string) bool { fi, err := e.Stat(p); return err == nil && fi.Mode().IsRegular() }
	isDir := func(p string) bool { fi, err := e.Stat(p); return err == nil && fi.IsDir() }
	switch e.GOOS {
	case "darwin":
		apps := []string{"/Applications/Hiddify.app", filepath.Join(e.Home, "Applications", "Hiddify.app")}
		if path != "" {
			switch {
			case strings.HasSuffix(strings.TrimRight(path, "/"), ".app"):
				apps = []string{strings.TrimRight(path, "/")}
			case isFile(path):
				in.Core = path
				apps = nil
			default:
				return in, fmt.Errorf("hiddify.path %s is neither a Hiddify.app folder nor the core program", path)
			}
		}
		for _, a := range apps {
			if isDir(a) {
				in.App = a
				if c := filepath.Join(a, macCoreRel); isFile(c) {
					in.Core = c
				}
				break
			}
		}
	default:
		if path != "" {
			if !isFile(path) {
				return in, fmt.Errorf("hiddify.path %s is not a file", path)
			}
			if strings.Contains(strings.ToLower(filepath.Base(path)), "cli") {
				in.Core = path
			} else {
				in.App = path
			}
		} else {
			if p, err := e.LookPath("HiddifyCli"); err == nil {
				in.Core = p
			}
			if p, err := e.LookPath("hiddify"); err == nil {
				in.App = p
			} else if isFile("/opt/hiddify/hiddify") {
				in.App = "/opt/hiddify/hiddify"
			}
		}
	}
	switch {
	case mode == ModeApp && in.App == "":
		return in, errors.New("the Hiddify app was not found; install it from https://github.com/hiddify/hiddify-app/releases (satmux-flight never bundles it), or set hiddify.path")
	case mode == ModeCore && in.Core == "":
		if e.GOOS == "darwin" {
			return in, errors.New("Hiddify's core was not found in Hiddify.app (Contents/Helpers/Hiddify Core.app); install the Hiddify app, or set hiddify.path")
		}
		return in, errors.New("HiddifyCli was not found; take it from the hiddify-core release at https://github.com/hiddify/hiddify-core/releases, put it on PATH, or set hiddify.path")
	}
	in.Version = version(e, in)
	return in, nil
}

func version(e Env, in Install) string {
	if e.GOOS == "darwin" && in.App != "" {
		out, err := e.Run("plutil", "-extract", "CFBundleShortVersionString", "raw", "-o", "-", filepath.Join(in.App, "Contents/Info.plist"))
		if v := strings.TrimSpace(out); err == nil && v != "" {
			return v
		}
	}
	return "unknown"
}

// Settings is Hiddify's settings file for core mode. The core stops with "invalid server address" on a file with
// only some keys, so every key it reads is written. The local proxy is the one mixed (HTTP and SOCKS5) port, no
// TUN and no system proxy: satmux-flight routes this computer itself. NTP is off, which is the one background
// request these settings can stop; webSecret protects the core's web interface, which this core version starts
// whatever the settings say.
func Settings(httpPort int, webSecret string) ([]byte, error) {
	if httpPort < 1 || httpPort > 65535 {
		return nil, fmt.Errorf("port %d is not a port", httpPort)
	}
	if webSecret == "" {
		return nil, errors.New("no web secret")
	}
	s := map[string]any{
		"enable-ntp":                  false,
		"remote-dns-address":          "1.1.1.1",
		"direct-dns-address":          "1.1.1.1",
		"enable-fake-dns":             false,
		"enable-tun":                  false,
		"enable-tun-service":          false,
		"set-system-proxy":            false,
		"mixed-port":                  httpPort,
		"tproxy-port":                 12335,
		"redirect-port":               12336,
		"direct-port":                 12337,
		"lan-sharing-port":            12338,
		"mtu":                         9000,
		"strict-route":                true,
		"tun-implementation":          "sing15",
		"auto-redirect":               true,
		"connection-test-url":         "http://cp.cloudflare.com/",
		"url-test-interval":           600,
		"resolve-destination":         false,
		"bypass-lan":                  false,
		"allow-connection-from-lan":   false,
		"block-quic":                  false,
		"log-level":                   "warn",
		"log-file":                    "data/box.log",
		"region":                      "other",
		"enable-clash-api":            false,
		"clash-api-port":              16756,
		"web-secret":                  webSecret,
		"rules":                       []any{},
		"mux":                         map[string]any{"enable": false, "padding": true, "max-streams": 8, "protocol": "h2mux"},
		"tls-tricks":                  map[string]any{"enable-fragment": false, "fragment-size": "10-100", "fragment-sleep": "50-200", "mixed-sni-case": false, "enable-padding": false, "padding-size": "1200-1500"},
		"use-xray-core-when-possible": false,
	}
	return json.MarshalIndent(s, "", "  ")
}

// NewSecret is 16 random bytes in hex.
func NewSecret() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// CoreArgs is the command line of Hiddify's core: the profile, the full settings file and the local proxy port.
func CoreArgs(profile, settings string, httpPort int) []string {
	return []string{"run", "-c", profile, "-d", settings, "--in-proxy-port", strconv.Itoa(httpPort)}
}

// CoreMarkers identify a core's process by its command line: nothing else on a computer runs with this port.
func CoreMarkers(httpPort int) []string {
	return []string{" run ", "--in-proxy-port " + strconv.Itoa(httpPort)}
}

// ImportLink is the link the Hiddify app opens to import the profile served at profileURL.
func ImportLink(profileURL string) string {
	return "hiddify://install-config?url=" + url.QueryEscape(profileURL) + "#" + ProfileName
}

// Open hands link to the Hiddify app.
func Open(e Env, in Install, link string) error {
	var cmd *exec.Cmd
	if e.GOOS == "darwin" {
		cmd = exec.Command("open", "-a", in.App, link)
	} else {
		cmd = exec.Command("xdg-open", link)
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("could not open the Hiddify app: %v %s", err, strings.TrimSpace(string(out)))
	}
	return nil
}

// Offer serves profile once, at an address nobody can guess, on 127.0.0.1 only. The first request gets the
// profile and every later one is refused, so the key is handed to one reader. Fetched is closed after that read.
type Offer struct {
	URL     string
	Fetched <-chan struct{}
	ln      net.Listener
	srv     *http.Server
}

// ServeOnce starts an Offer.
func ServeOnce(profile []byte) (*Offer, error) {
	tok, err := NewSecret()
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	var used atomic.Bool
	done := make(chan struct{})
	path := "/" + tok + ".json"
	mux := http.NewServeMux()
	mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			http.NotFound(w, r)
			return
		}
		if !used.CompareAndSwap(false, true) {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Profile-Title", ProfileName)
		_, _ = w.Write(profile)
		close(done)
	})
	o := &Offer{URL: "http://" + ln.Addr().String() + path, Fetched: done, ln: ln,
		srv: &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second}}
	go func() { _ = o.srv.Serve(ln) }()
	return o, nil
}

// Close stops serving.
func (o *Offer) Close() { _ = o.srv.Close() }
