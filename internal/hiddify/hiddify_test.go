package hiddify

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
)

// tree is a computer holding the listed files and folders; a name ending in "/" is a folder.
func tree(goos string, present ...string) Env {
	have := map[string]bool{}
	for _, p := range present {
		have[strings.TrimSuffix(p, "/")] = strings.HasSuffix(p, "/")
		have[p] = strings.HasSuffix(p, "/")
	}
	return Env{
		GOOS: goos, Home: "/Users/alice",
		LookPath: func(n string) (string, error) {
			for _, d := range []string{"/usr/local/bin/", "/usr/bin/"} {
				if _, ok := have[d+n]; ok {
					return d + n, nil
				}
			}
			return "", os.ErrNotExist
		},
		Stat: func(p string) (os.FileInfo, error) {
			isDir, ok := have[p]
			if !ok {
				return nil, os.ErrNotExist
			}
			return fakeInfo{dir: isDir}, nil
		},
		Run: func(name string, args ...string) (string, error) { return "5.9.15\n", nil },
	}
}

type fakeInfo struct {
	os.FileInfo
	dir bool
}

func (f fakeInfo) IsDir() bool { return f.dir }
func (f fakeInfo) Mode() os.FileMode {
	if f.dir {
		return os.ModeDir
	}
	return 0o755
}

const macCore = "/Applications/Hiddify.app/Contents/Helpers/Hiddify Core.app/Contents/MacOS/Hiddify"

// Intent (task goal): on macOS the core is Hiddify.app/Contents/Helpers/Hiddify Core.app/Contents/MacOS/Hiddify, and
// the version comes from the app's Info.plist because the core prints none.
func TestLocateOnMacFindsTheCoreInsideTheApp(t *testing.T) {
	in, err := Locate(tree("darwin", "/Applications/Hiddify.app/", macCore), ModeCore, "")
	if err != nil {
		t.Fatal(err)
	}
	if in.Core != macCore || in.App != "/Applications/Hiddify.app" || in.Version != "5.9.15" {
		t.Errorf("%+v", in)
	}
}

// Intent (task goal): hiddify.path overrides where Hiddify is: an app folder, or the core program itself.
func TestLocatePathOverridesTheUsualPlaces(t *testing.T) {
	e := tree("darwin", "/Users/alice/Apps/Hiddify.app/", "/Users/alice/Apps/Hiddify.app/"+macCoreRel, "/opt/core/Hiddify")
	in, err := Locate(e, ModeCore, "/Users/alice/Apps/Hiddify.app")
	if err != nil || in.Core != "/Users/alice/Apps/Hiddify.app/"+macCoreRel {
		t.Errorf("app folder override: %+v %v", in, err)
	}
	in, err = Locate(e, ModeCore, "/opt/core/Hiddify")
	if err != nil || in.Core != "/opt/core/Hiddify" || in.App != "" {
		t.Errorf("core program override: %+v %v", in, err)
	}
	if _, err = Locate(e, ModeCore, "/nowhere"); err == nil {
		t.Error("a path that is neither is refused")
	}
}

// Intent (task goal): on Linux the core is HiddifyCli from Hiddify's hiddify-core release.
func TestLocateOnLinuxFindsHiddifyCli(t *testing.T) {
	in, err := Locate(tree("linux", "/usr/local/bin/HiddifyCli"), ModeCore, "")
	if err != nil || in.Core != "/usr/local/bin/HiddifyCli" {
		t.Errorf("%+v %v", in, err)
	}
	if _, err := Locate(tree("linux"), ModeCore, ""); err == nil || !strings.Contains(err.Error(), "HiddifyCli") {
		t.Errorf("a missing core must say what to install: %v", err)
	}
}

// Intent (task goal): app mode needs the app and core mode needs the core; the other missing piece is no error.
func TestLocateNeedsOnlyWhatTheModeUses(t *testing.T) {
	e := tree("darwin", "/Applications/Hiddify.app/")
	if _, err := Locate(e, ModeApp, ""); err != nil {
		t.Errorf("app mode with the app installed: %v", err)
	}
	if _, err := Locate(e, ModeCore, ""); err == nil {
		t.Error("core mode without the core must fail")
	}
	if _, err := Locate(tree("darwin"), ModeApp, ""); err == nil || !strings.Contains(err.Error(), "never bundles") {
		t.Errorf("a missing app must say it is not bundled: %v", err)
	}
}

// Intent (task goal, SAF-12 finding): a settings file with only some keys makes the core stop with "invalid
// server address", so the file is full; the local proxy is the mixed port, with no TUN and no system proxy.
func TestSettingsAreFullAndLocalOnly(t *testing.T) {
	b, err := Settings(8118, "s3cret")
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"remote-dns-address", "direct-dns-address", "mixed-port", "mtu", "tun-implementation", "connection-test-url", "log-level", "region", "mux", "tls-tricks", "rules"} {
		if _, ok := m[k]; !ok {
			t.Errorf("settings lack %q", k)
		}
	}
	if m["mixed-port"] != float64(8118) || m["enable-tun"] != false || m["set-system-proxy"] != false {
		t.Errorf("proxy settings: %v", m)
	}
	if m["enable-ntp"] != false || m["enable-clash-api"] != false || m["web-secret"] != "s3cret" {
		t.Errorf("background requests are not turned off where settings allow: %v", m)
	}
	if _, err := Settings(0, "x"); err == nil {
		t.Error("port 0 is not a port")
	}
}

// Intent (task goal): macOS runs `run -c <profile> -d <settings> --in-proxy-port <http_port>`.
func TestCoreArgs(t *testing.T) {
	got := strings.Join(CoreArgs("/s/hiddify/profile.json", "/s/hiddify/settings.json", 8118), " ")
	want := "run -c /s/hiddify/profile.json -d /s/hiddify/settings.json --in-proxy-port 8118"
	if got != want {
		t.Errorf("got %q want %q", got, want)
	}
	m := CoreMarkers(8118)
	if !strings.Contains(" "+got, m[0]) || !strings.Contains(got, m[1]) {
		t.Errorf("markers %v do not identify %q", m, got)
	}
}

// Intent (task goal): the link is hiddify://install-config?url=<one-time URL>#satmux-flight.
func TestImportLink(t *testing.T) {
	l := ImportLink("http://127.0.0.1:5000/abc.json")
	if l != "hiddify://install-config?url=http%3A%2F%2F127.0.0.1%3A5000%2Fabc.json#satmux-flight" {
		t.Errorf("link %q", l)
	}
	u, _ := url.Parse(l)
	if u.Query().Get("url") != "http://127.0.0.1:5000/abc.json" {
		t.Errorf("the URL does not round-trip: %q", u.Query().Get("url"))
	}
}

// Intent (task goal): the profile is served once, on 127.0.0.1 only, at an address nobody can guess.
func TestOfferServesTheProfileOnce(t *testing.T) {
	o, err := ServeOnce([]byte(`{"key":"k"}`))
	if err != nil {
		t.Fatal(err)
	}
	defer o.Close()
	u, _ := url.Parse(o.URL)
	if !strings.HasPrefix(u.Host, "127.0.0.1:") || len(strings.Trim(u.Path, "/.json")) < 32 {
		t.Errorf("address %s", o.URL)
	}
	if r, err := http.Get("http://" + u.Host + "/guess.json"); err != nil || r.StatusCode != 404 {
		t.Errorf("a guessed path must be 404: %v %v", r, err)
	}
	r, err := http.Get(o.URL)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r.Body)
	r.Body.Close()
	if string(body) != `{"key":"k"}` {
		t.Errorf("body %q", body)
	}
	select {
	case <-o.Fetched:
	default:
		t.Error("Fetched was not closed by the read")
	}
	if r, err := http.Get(o.URL); err != nil || r.StatusCode != 404 {
		t.Errorf("the second read must be refused: %v %v", r, err)
	}
}
