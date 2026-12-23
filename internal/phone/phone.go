// Package phone makes what an iPhone needs to use the kept node: the Shadowsocks 2022 key, the sing-box server
// configuration that runs on Fly, and the sing-box profile Hiddify imports.
package phone

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/skip2/go-qrcode"
)

// Image is the upstream sing-box server image, never rebuilt into satmux-flight's own image (sing-box is
// GPL-3.0 with added terms). The digest is the linux/amd64 manifest of v1.14.10: Fly runs amd64, and a tag
// alone could move.
const Image = "ghcr.io/sagernet/sing-box:v1.14.10@sha256:f626d861a9ace329f7e9b1d30b7229cab20a5e0ab601312a983f7f3dfe3e2764"

const (
	Port   = 8444
	Method = "2022-blake3-aes-128-gcm"
	// Tag names the profile's one outbound, and so what Hiddify lists.
	Tag = "satmux-phone"
)

// NewKey is 16 random bytes in standard base64, the form 2022-blake3-aes-128-gcm takes as its password.
func NewKey() (string, error) {
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(b), nil
}

// ValidKey reports whether k is a base64 string of exactly 16 bytes; sing-box refuses any other length at start,
// which on Fly would show only as a machine that stops at once.
func ValidKey(k string) error {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(k))
	if err != nil || len(b) != 16 {
		return errors.New("the phone key is not 16 bytes of base64")
	}
	return nil
}

// KeyFile is where the key lives: beside the relay key, so a copy of one folder holds both.
func KeyFile(relayKeyPath string) string {
	return filepath.Join(filepath.Dir(relayKeyPath), "phone-key")
}

// LoadOrCreate reads the key file, or makes a key and writes it with mode 0600. created says which.
func LoadOrCreate(path string) (key string, created bool, err error) {
	if b, rerr := os.ReadFile(path); rerr == nil {
		k := strings.TrimSpace(string(b))
		if err := ValidKey(k); err != nil {
			return "", false, fmt.Errorf("%s: %w", path, err)
		}
		return k, false, nil
	} else if !errors.Is(rerr, os.ErrNotExist) {
		return "", false, rerr
	}
	k, err := NewKey()
	if err != nil {
		return "", false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", false, err
	}
	fh, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", false, err
	}
	_, werr := fh.WriteString(k + "\n")
	if cerr := fh.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		os.Remove(path)
		return "", false, werr
	}
	return k, true, nil
}

// ServerConfig is the sing-box configuration the Fly machine runs: one Shadowsocks 2022 inbound with
// multiplexing on, and a direct outbound.
func ServerConfig(key string) ([]byte, error) {
	if err := ValidKey(key); err != nil {
		return nil, err
	}
	cfg := map[string]any{
		"log": map[string]any{"level": "warn"},
		"inbounds": []any{map[string]any{
			"type":        "shadowsocks",
			"tag":         "ss-in",
			"listen":      "::",
			"listen_port": Port,
			"method":      Method,
			"password":    key,
			"multiplex":   map[string]any{"enabled": true},
		}},
		"outbounds": []any{map[string]any{"type": "direct", "tag": "direct"}},
	}
	return json.Marshal(cfg)
}

// Profile is the sing-box profile Hiddify imports: one shadowsocks outbound that multiplexes with smux over 4
// connections, and a route rule that refuses UDP 443. Hiddify's own Mux setting is not applied by its current
// core, so the multiplex block has to be in the profile. QUIC refused makes browsers fall back to TCP, which
// the multiplexed carrier handles; QUIC through it would run a congestion loop inside another one.
func Profile(host string, key string) ([]byte, error) { return ProfileAt(host, Port, key) }

// ProfileAt is Profile for a server on another port: Fly always uses Port, a test server cannot.
func ProfileAt(host string, port int, key string) ([]byte, error) {
	if host == "" {
		return nil, errors.New("the kept node has no address recorded")
	}
	if err := ValidKey(key); err != nil {
		return nil, err
	}
	cfg := map[string]any{
		"log": map[string]any{"level": "warn"},
		"outbounds": []any{
			map[string]any{
				"type":        "shadowsocks",
				"tag":         Tag,
				"server":      host,
				"server_port": port,
				"method":      Method,
				"password":    key,
				"multiplex": map[string]any{
					"enabled":         true,
					"protocol":        "smux",
					"max_connections": 4,
					"min_streams":     4,
				},
			},
			map[string]any{"type": "direct", "tag": "direct"},
		},
		"route": map[string]any{
			"rules": []any{map[string]any{"network": "udp", "port": []int{443}, "action": "reject"}},
			"final": Tag,
		},
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	if err := enc.Encode(cfg); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// CompactProfile is the profile without indentation, which is what the QR code holds: fewer bytes scan faster.
func CompactProfile(profile []byte) ([]byte, error) {
	var buf bytes.Buffer
	if err := json.Compact(&buf, profile); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// WithTitle prefixes profile with the line Hiddify reads as the profile name.
// Hiddify 5.9.15 and 6.2.1 take a #profile-title line among the first 10 lines of scanned or pasted text, and
// name the profile Unknown when that line is missing. sing-box skips lines that start with #, so the JSON is unchanged.
func WithTitle(profile []byte, name string) []byte {
	line := "#profile-title: " + name + "\n"
	out := make([]byte, len(line)+len(profile))
	copy(out, line)
	copy(out[len(line):], profile)
	return out
}

// WriteQR draws data as a terminal QR code in black on white whatever the terminal's own colors, since a
// scanner expects dark modules on a light ground and a dark theme would otherwise invert the code. Each
// character cell is an upper half block whose foreground is one module and background the module below it.
func WriteQR(w io.Writer, data []byte) error {
	q, err := qrcode.New(string(data), qrcode.Low)
	if err != nil {
		return err
	}
	bm := q.Bitmap() // true is dark; the quiet zone is included
	color := func(dark bool) string {
		if dark {
			return "16"
		}
		return "231"
	}
	for y := 0; y < len(bm); y += 2 {
		var line strings.Builder
		for x := range bm[y] {
			bottom := y+1 < len(bm) && bm[y+1][x]
			if y+1 >= len(bm) {
				bottom = false
			}
			fmt.Fprintf(&line, "\x1b[38;5;%sm\x1b[48;5;%sm▀", color(bm[y][x]), color(bottom))
		}
		line.WriteString("\x1b[0m")
		if _, err := fmt.Fprintln(w, line.String()); err != nil {
			return err
		}
	}
	return nil
}

// Load reads the key file; a missing one is os.ErrNotExist.
func Load(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	k := strings.TrimSpace(string(b))
	if err := ValidKey(k); err != nil {
		return "", fmt.Errorf("%s: %w", path, err)
	}
	return k, nil
}
