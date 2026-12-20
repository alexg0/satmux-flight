package keys

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/alexg0/satmux-flight/internal/relay"
)

// Intent (spec): the key file is generated on first run with mode 0600, and a relay started from it
// presents the certificate whose pin the client computes.
func TestKeyFileAndRelayAgree(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cfg", "psk")
	k, created, err := LoadOrCreate(path)
	if err != nil || !created {
		t.Fatalf("create: %v %v", created, err)
	}
	fi, _ := os.Stat(path)
	if fi.Mode().Perm() != 0o600 {
		t.Errorf("key file mode %v, want 0600", fi.Mode().Perm())
	}
	k2, created, err := LoadOrCreate(path)
	if err != nil || created || k2.Token != k.Token {
		t.Fatalf("reload: created=%v err=%v", created, err)
	}
	dec, err := Decode(k.Encode())
	if err != nil || dec.Token != k.Token {
		t.Fatalf("round trip: %v", err)
	}
	dir := filepath.Join(t.TempDir(), "relay")
	if err := dec.Materialize(dir); err != nil {
		t.Fatal(err)
	}
	st, err := relay.LoadState(dir)
	if err != nil {
		t.Fatal(err)
	}
	pin, _ := k.Pin()
	if st.Pin != pin || st.Token != k.Token {
		t.Errorf("relay state pin %q token ok=%v; client pin %q", st.Pin, st.Token == k.Token, pin)
	}
}

func TestDecodeRejectsGarbage(t *testing.T) {
	for _, s := range []string{"", "%%%", "e30="} {
		if _, err := Decode(s); err == nil {
			t.Errorf("Decode(%q) accepted", s)
		}
	}
}
