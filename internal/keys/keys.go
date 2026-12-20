// Package keys makes, stores and stages the relay's identity: a TLS key pair and the shared token.
//
// The identity lives in one file with mode 0600 (the "key file"). Backends receive it on stdin as a single
// base64 line, which a relay reads back from SATMUX_FLIGHT_KEY. It never appears in arguments or logs.
package keys

import (
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/alexg0/satmux-flight/internal/relay"
	"github.com/alexg0/satmux-flight/internal/wire"
)

// Key is the relay identity.
type Key struct {
	Cert  string `json:"cert"` // PEM
	Key   string `json:"key"`  // PEM
	Token string `json:"token"`
}

// Generate makes a new identity, using the relay package's own generator so both sides agree on the format.
func Generate() (*Key, error) {
	dir, err := os.MkdirTemp("", "satmux-flight-key-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	if _, err := relay.LoadState(dir); err != nil {
		return nil, err
	}
	read := func(name string) (string, error) {
		b, err := os.ReadFile(filepath.Join(dir, name))
		return string(b), err
	}
	k := &Key{}
	if k.Cert, err = read("cert.pem"); err != nil {
		return nil, err
	}
	if k.Key, err = read("key.pem"); err != nil {
		return nil, err
	}
	tok, err := read("token")
	if err != nil {
		return nil, err
	}
	k.Token = strings.TrimSpace(tok)
	return k, nil
}

// LoadOrCreate reads the key file, generating it (mode 0600) when it does not exist.
func LoadOrCreate(path string) (*Key, bool, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		k, err := Decode(strings.TrimSpace(string(b)))
		return k, false, err
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	k, err := Generate()
	if err != nil {
		return nil, false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, false, err
	}
	if err := os.WriteFile(path, []byte(k.Encode()+"\n"), 0o600); err != nil {
		return nil, false, err
	}
	return k, true, nil
}

// Encode is the single-line form passed on stdin and in SATMUX_FLIGHT_KEY.
func (k *Key) Encode() string {
	b, _ := json.Marshal(k)
	return base64.StdEncoding.EncodeToString(b)
}

// Decode reverses Encode.
func Decode(s string) (*Key, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(s))
	if err != nil {
		return nil, fmt.Errorf("key is not valid base64: %w", err)
	}
	var k Key
	if err := json.Unmarshal(b, &k); err != nil || k.Cert == "" || k.Token == "" {
		return nil, errors.New("key file is damaged; delete it to make a new one (the old node will then be a leftover)")
	}
	return &k, nil
}

// HasPrivate reports whether this is a full identity, able to run a relay. A client-only identity (see
// ClientOnly) has the certificate and token, which is all a client needs to connect, and no private key.
func (k *Key) HasPrivate() bool { return k.Key != "" }

// ClientOnly is k without its private key: what a second computer or a router needs to connect to the relay.
func (k *Key) ClientOnly() *Key { return &Key{Cert: k.Cert, Token: k.Token} }

// Identity names the certificate and token a client checks. A full key and its client-only form share it.
func (k *Key) Identity() string {
	h := sha256.Sum256([]byte(k.Cert + "\x00" + k.Token))
	return hex.EncodeToString(h[:8])
}

// Pin is the SPKI pin of the certificate, as the client checks it.
func (k *Key) Pin() (string, error) {
	blk, _ := pem.Decode([]byte(k.Cert))
	if blk == nil {
		return "", errors.New("key file has no certificate")
	}
	c, err := x509.ParseCertificate(blk.Bytes)
	if err != nil {
		return "", err
	}
	return wire.Pin(c), nil
}

// Endpoint builds the client's connection details for a relay at host:port.
func (k *Key) Endpoint(addr string) (wire.Endpoint, error) {
	pin, err := k.Pin()
	if err != nil {
		return wire.Endpoint{}, err
	}
	return wire.Endpoint{Addr: addr, Token: k.Token, Pin: pin}, nil
}

// Materialize writes the identity into dir (mode 0700) in the layout relay.LoadState reads.
func (k *Key) Materialize(dir string) error {
	if !k.HasPrivate() {
		return errors.New("this is a client-only key: it has no private key, so it cannot run a relay")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	for name, data := range map[string]string{"cert.pem": k.Cert, "key.pem": k.Key, "token": k.Token + "\n"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), 0o600); err != nil {
			return err
		}
	}
	return nil
}

// Fingerprint names this key in logs and session records without revealing it.
func (k *Key) Fingerprint() string {
	h := sha256.Sum256([]byte(k.Encode()))
	return hex.EncodeToString(h[:6])
}
