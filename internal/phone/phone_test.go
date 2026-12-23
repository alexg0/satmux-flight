package phone

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testKey = "AAECAwQFBgcICQoLDA0ODw==" // 0x00..0x0f

func unmarshal(t *testing.T, b []byte) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b)
	}
	return m
}

// Intent (task goal): the server is one Shadowsocks 2022 inbound, 2022-blake3-aes-128-gcm, multiplexing on,
// on port 8444.
func TestServerConfigIsShadowsocks2022WithMultiplexOnPort8444(t *testing.T) {
	b, err := ServerConfig(testKey)
	if err != nil {
		t.Fatal(err)
	}
	in := unmarshal(t, b)["inbounds"].([]any)
	if len(in) != 1 {
		t.Fatalf("want one inbound, got %d", len(in))
	}
	ib := in[0].(map[string]any)
	if ib["type"] != "shadowsocks" || ib["method"] != "2022-blake3-aes-128-gcm" || ib["listen_port"] != float64(8444) || ib["password"] != testKey {
		t.Errorf("inbound: %v", ib)
	}
	if mux, _ := ib["multiplex"].(map[string]any); mux["enabled"] != true {
		t.Errorf("multiplex: %v", ib["multiplex"])
	}
}

// Intent (task goal): the profile has one shadowsocks outbound with smux, max_connections 4 and min_streams 4,
// and UDP 443 refused by a route rule.
func TestProfileCarriesTheMultiplexBlockAndRefusesUDP443(t *testing.T) {
	b, err := Profile("203.0.113.9", testKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg := unmarshal(t, b)
	var ss []map[string]any
	for _, o := range cfg["outbounds"].([]any) {
		if m := o.(map[string]any); m["type"] == "shadowsocks" {
			ss = append(ss, m)
		}
	}
	if len(ss) != 1 {
		t.Fatalf("want one shadowsocks outbound, got %d", len(ss))
	}
	o := ss[0]
	if o["server"] != "203.0.113.9" || o["server_port"] != float64(8444) || o["method"] != Method || o["password"] != testKey {
		t.Errorf("outbound: %v", o)
	}
	want := map[string]any{"enabled": true, "protocol": "smux", "max_connections": float64(4), "min_streams": float64(4)}
	got := o["multiplex"].(map[string]any)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("multiplex.%s = %v, want %v", k, got[k], v)
		}
	}
	rules := cfg["route"].(map[string]any)["rules"].([]any)
	r := rules[0].(map[string]any)
	if r["network"] != "udp" || r["action"] != "reject" || r["port"].([]any)[0] != float64(443) {
		t.Errorf("route rule: %v", r)
	}
}

// Intent (task goal): the key is made on the Mac, 16 bytes, kept 0600, and a second call reads it back.
func TestKeyFileIsMadeOnceWithMode0600(t *testing.T) {
	path := filepath.Join(t.TempDir(), "phone-key")
	k, created, err := LoadOrCreate(path)
	if err != nil || !created {
		t.Fatalf("create: %v %v", err, created)
	}
	raw, _ := base64.StdEncoding.DecodeString(k)
	if len(raw) != 16 {
		t.Errorf("key is %d bytes, want 16", len(raw))
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", fi.Mode().Perm())
	}
	k2, created2, err := LoadOrCreate(path)
	if err != nil || created2 || k2 != k {
		t.Errorf("second call: %q %v %v", k2, created2, err)
	}
	os.WriteFile(path, []byte("short\n"), 0o600)
	if _, _, err := LoadOrCreate(path); err == nil {
		t.Error("a damaged key file was accepted")
	}
}

func TestKeyFileSitsBesideTheRelayKey(t *testing.T) {
	if got := KeyFile("/home/a/.config/satmux-flight/key"); got != "/home/a/.config/satmux-flight/phone-key" {
		t.Errorf("KeyFile = %s", got)
	}
}

// Intent (task goal): --qr shows the profile as a terminal QR code. The real profile has to fit one code, and
// the drawing must not hold the key as text.
func TestTheRealProfileFitsAQRCodeAndTheDrawingHoldsNoKeyText(t *testing.T) {
	prof, _ := Profile("203.0.113.9", testKey)
	compact, err := CompactProfile(prof)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := WriteQR(&out, compact); err != nil {
		t.Fatalf("the profile does not fit a QR code: %v", err)
	}
	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) < 20 {
		t.Errorf("only %d rows", len(lines))
	}
	if strings.Contains(out.String(), testKey) {
		t.Error("the QR drawing contains the key as text")
	}
}

// Intent (captain's report that Hiddify showed Unknown): scanned or pasted text is named from a
// #profile-title line. The line is a comment, so the JSON after it is the profile that was given.
func TestWithTitleNamesTheProfileWithoutChangingTheJSON(t *testing.T) {
	prof, err := Profile("203.0.113.9", testKey)
	if err != nil {
		t.Fatal(err)
	}
	const line = "#profile-title: satmux-flight\n"
	titled := WithTitle(prof, "satmux-flight")
	if !bytes.HasPrefix(titled, []byte(line)) || !bytes.Equal(titled[len(line):], prof) {
		t.Fatalf("pretty profile was not the title line plus the JSON")
	}
	compact, err := CompactProfile(prof)
	if err != nil {
		t.Fatal(err)
	}
	qr := WithTitle(compact, "satmux-flight")
	if !bytes.HasPrefix(qr, []byte(line)) || !bytes.Equal(qr[len(line):], compact) {
		t.Fatalf("QR text was not the title line plus the compact JSON")
	}
	lines := strings.Split(string(qr), "\n")
	window := lines
	if len(window) > 10 {
		window = window[:10]
	}
	if !strings.Contains(strings.Join(window, "\n"), "#profile-title: satmux-flight") {
		t.Error("the title line is not among the first 10 lines")
	}
}
