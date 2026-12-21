package fly

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexg0/satmux-flight/internal/phone"
)

const phoneTestKey = "AAECAwQFBgcICQoLDA0ODw=="

func (r *rig) phoneCalls(prefix string) string {
	for _, c := range r.calls() {
		if strings.HasPrefix(c, prefix) {
			return c
		}
	}
	return ""
}

// Intent (task goal): phone enable adds a second machine to the kept app from the pinned upstream image,
// shared-cpu-1x 256 MB, port 8444, auto-stop and auto-start, with the key staged as a secret on stdin and never
// on a command line.
func TestPhoneEnableAddsTheSecondMachineWithTheKeyOnStdin(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	info, created, err := r.f.PhoneEnable(context.Background(), phoneTestKey)
	if err != nil || !created {
		t.Fatalf("enable: %v created=%v", err, created)
	}
	if info.App != k.App || info.Port != 8444 || info.ID != "p1" {
		t.Errorf("info %+v", info)
	}
	run := r.phoneCalls("machine run")
	for _, want := range []string{
		"machine run " + phone.Image, "-a " + k.App, "--name satmux-phone", "--vm-size shared-cpu-1x", "--vm-memory 256",
		"--port 8444:8444/tcp", "--autostop=stop", "--autostart", "--file-secret /etc/sing-box/config.json=SINGBOX_CONFIG", "-- -c /etc/sing-box/config.json run",
	} {
		if !strings.Contains(run, want) {
			t.Errorf("machine run lacks %q:\n%s", want, run)
		}
	}
	if !strings.Contains(phone.Image, "@sha256:") || !strings.Contains(phone.Image, "sing-box:v1.14.10") {
		t.Errorf("image is not v1.14.10 pinned by digest: %s", phone.Image)
	}
	if strings.Contains(strings.Join(r.calls(), "\n"), phoneTestKey) {
		t.Error("the key is in a flyctl argument list")
	}
	if r.count("ips allocate-v4") != 1 {
		t.Errorf("phone enable allocated an address: %d allocations", r.count("ips allocate-v4"))
	}
	staged, _ := os.ReadFile(filepath.Join(r.fake, "secrets-"+k.App))
	line := strings.TrimSpace(string(staged))
	if !strings.HasPrefix(line, "SINGBOX_CONFIG=") {
		t.Fatalf("staged: %q", line)
	}
	cfg, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(line, "SINGBOX_CONFIG="))
	if err != nil || !strings.Contains(string(cfg), phoneTestKey) || !strings.Contains(string(cfg), "2022-blake3-aes-128-gcm") {
		t.Errorf("staged secret is not the server config: %v %s", err, cfg)
	}
	if r.f.PhoneRecorded() != "p1" {
		t.Errorf("record %q", r.f.PhoneRecorded())
	}
}

// Intent (task goal): a second enable adds nothing; it never makes a second machine.
func TestPhoneEnableTwiceMakesOneMachine(t *testing.T) {
	r := newRig(t)
	r.keep()
	r.f.PhoneEnable(context.Background(), phoneTestKey)
	_, created, err := r.f.PhoneEnable(context.Background(), phoneTestKey)
	if err != nil || created || r.count("machine run") != 1 {
		t.Errorf("second enable: created=%v err=%v runs=%d", created, err, r.count("machine run"))
	}
}

// Intent (task goal): there is nothing to add the phone to without a kept node, and nothing is changed.
func TestPhoneEnableNeedsAKeptNode(t *testing.T) {
	r := newRig(t)
	if _, _, err := r.f.PhoneEnable(context.Background(), phoneTestKey); err == nil || !strings.Contains(err.Error(), "no kept node") {
		t.Errorf("err = %v", err)
	}
	if r.count("machine run") != 0 || r.count("secrets") != 0 {
		t.Error("something was changed without a kept node")
	}
}

// Intent (reviewer risk): the phone machine is not the relay. An app whose only machine is the phone's must
// still be redeployed by up, or the relay would be missing while the app looked healthy.
func TestPhoneMachineDoesNotCountAsTheRelay(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	r.f.PhoneEnable(context.Background(), phoneTestKey)
	os.Remove(filepath.Join(r.fake, "machines-"+k.App))
	states, err := r.f.machineStates(context.Background(), k.App)
	if err != nil || len(states) != 0 {
		t.Errorf("states %v err %v: the phone machine counted as a relay machine", states, err)
	}
}

// Intent (task goal): phone status shows the machine; phone disable removes it and the staged secret, and
// leaves the relay and the address.
func TestPhoneStatusAndDisable(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	st, err := r.f.PhoneStatus(context.Background())
	if err != nil || st.ID != "" {
		t.Fatalf("before enable: %+v %v", st, err)
	}
	r.f.PhoneEnable(context.Background(), phoneTestKey)
	st, err = r.f.PhoneStatus(context.Background())
	if err != nil || st.ID != "p1" || st.State != "stopped" || !st.Enabled || st.Image != phone.Image {
		t.Fatalf("after enable: %+v %v", st, err)
	}
	removed, err := r.f.PhoneDisable(context.Background())
	if err != nil || !removed {
		t.Fatalf("disable: %v %v", removed, err)
	}
	if st, _ := r.f.PhoneStatus(context.Background()); st.ID != "" {
		t.Errorf("machine still listed: %+v", st)
	}
	if got := r.phoneCalls("secrets unset"); !strings.Contains(got, "SINGBOX_CONFIG") {
		t.Errorf("staged secret not removed: %q", got)
	}
	if r.f.PhoneRecorded() != "" || len(r.apps()) != 1 || r.apps()[0] != k.App {
		t.Errorf("record %q apps %v", r.f.PhoneRecorded(), r.apps())
	}
}

// Intent (task goal): phone status shows connections, counted from the established sockets on port 8444.
func TestCountConnectionsReadsNetstat(t *testing.T) {
	out := `Active Internet connections (w/o servers)
Proto Recv-Q Send-Q Local Address           Foreign Address         State
tcp        0      0 172.19.2.130:8444       172.19.2.129:51234      ESTABLISHED
tcp        0      0 172.19.2.130:8444       172.19.2.129:51236      ESTABLISHED
tcp        0      0 172.19.2.130:8444       172.19.2.129:51240      TIME_WAIT
tcp        0      0 172.19.2.130:22         172.19.2.1:40000        ESTABLISHED
tcp        0      0 fdaa:0:1::2:44123       fdaa:0:1::3:443         ESTABLISHED
`
	if n := CountConnections(out, 8444); n != 2 {
		t.Errorf("CountConnections = %d, want 2", n)
	}
}
