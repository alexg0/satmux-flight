package fly

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/alexg0/satmux-flight/internal/phone"
)

// oldPhone is a sing-box image other than the pin, as a node made by an earlier release holds.
const oldPhone = "ghcr.io/sagernet/sing-box:v1.12.0"

func (r *rig) lifecycleBytes() string {
	b, err := os.ReadFile(filepath.Join(r.f.dir(), lifecycleFile))
	if err != nil {
		r.t.Fatal(err)
	}
	return string(b)
}

// keptOnOlder makes a kept node with the sing-box machine on oldPhone and then moves this build to 0.1.1.
func (r *rig) keptOnOlder() KeptInfo {
	r.t.Helper()
	k := r.keep() // deploys ghcr.io/alexg0/satmux-flight:v0.1.0
	if _, _, err := r.f.PhoneEnable(context.Background(), phoneTestKey); err != nil {
		r.t.Fatal(err)
	}
	os.WriteFile(filepath.Join(r.fake, "phone-image-"+k.App), []byte(oldPhone+"\n"), 0o600)
	r.f.Version = "0.1.1"
	return k
}

// Intent (task goal): node update puts this version's relay on the kept node and changes nothing else: the
// secrets are not set again, the lifecycle record and address stay.
func TestUpdateKeptDeploysThisVersionsRelayAndKeepsTheRecord(t *testing.T) {
	r := newRig(t)
	k := r.keptOnOlder()
	before := r.lifecycleBytes()
	secretsBefore := r.count("secrets import")
	deploysBefore := r.count("deploy")
	res, err := r.f.UpdateKept(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !res.RelayDeployed || res.RelayBefore != "ghcr.io/alexg0/satmux-flight:v0.1.0" || res.RelayAfter != "ghcr.io/alexg0/satmux-flight:v0.1.1" {
		t.Errorf("result %+v", res)
	}
	if r.count("deploy")-deploysBefore != 1 || !strings.Contains(strings.Join(r.calls(), "\n"), "--image ghcr.io/alexg0/satmux-flight:v0.1.1") {
		t.Errorf("calls %v", r.calls())
	}
	if r.count("secrets import") != secretsBefore || r.count("ips allocate-v4") != 1 || r.count("apps create") != 1 {
		t.Errorf("update changed secrets, addresses or apps: %v", r.calls())
	}
	if got := r.lifecycleBytes(); got != before {
		t.Errorf("lifecycle record changed:\n%s\n%s", before, got)
	}
	if kk := r.f.Kept(); kk.Host != k.Host || !kk.Expires.Equal(k.Expires) || kk.App != k.App {
		t.Errorf("kept record %+v, was %+v", kk, k)
	}
}

// Intent (task goal): the sing-box machine goes to the pinned image with its config secret, port and metadata
// kept, which is what `machine update --image` alone does; a machine already on the pin is not touched.
func TestUpdateKeptMovesOnlyAnOutOfDatePhoneImage(t *testing.T) {
	r := newRig(t)
	k := r.keptOnOlder()
	res, err := r.f.UpdateKept(context.Background())
	if err != nil || !res.PhoneUpdated || res.PhoneBefore != oldPhone || res.PhoneAfter != phone.Image {
		t.Fatalf("result %+v err %v", res, err)
	}
	up := r.phoneCalls("machine update")
	for _, want := range []string{"machine update p1", "-a " + k.App, "--image " + phone.Image, "--skip-start"} {
		if !strings.Contains(up, want) {
			t.Errorf("machine update lacks %q: %s", want, up)
		}
	}
	for _, not := range []string{"--file-secret", "--port", "--metadata"} {
		if strings.Contains(up, not) {
			t.Errorf("machine update restates %s, which would replace what the machine has: %s", not, up)
		}
	}
	img, _ := os.ReadFile(filepath.Join(r.fake, "phone-image-"+k.App))
	if strings.TrimSpace(string(img)) != phone.Image {
		t.Errorf("phone image %q", img)
	}
	r.f.Version = "0.1.2" // a later relay, the same pinned sing-box image
	res, err = r.f.UpdateKept(context.Background())
	if err != nil || res.PhoneUpdated || r.count("machine update") != 1 {
		t.Errorf("a machine on the pin was updated again: %+v err %v updates %d", res, err, r.count("machine update"))
	}
}

// Intent (task goal): a node already on this version is left alone and says so.
func TestUpdateKeptLeavesANodeOnThisVersionAlone(t *testing.T) {
	r := newRig(t)
	r.keptOnOlder()
	if _, err := r.f.UpdateKept(context.Background()); err != nil {
		t.Fatal(err)
	}
	deploys, updates := r.count("deploy"), r.count("machine update")
	res, err := r.f.UpdateKept(context.Background())
	if err != nil || res.RelayDeployed || res.PhoneUpdated || res.RelayAfter != "ghcr.io/alexg0/satmux-flight:v0.1.1" {
		t.Fatalf("result %+v err %v", res, err)
	}
	if r.count("deploy") != deploys || r.count("machine update") != updates {
		t.Errorf("a current node was changed: %v", r.calls())
	}
}

// Intent (task goal): a node made by a build without a version runs :latest, which is not this version, so
// update deploys the release image over it.
func TestUpdateKeptReplacesALatestRelay(t *testing.T) {
	r := newRig(t)
	r.f.Version = "dev"
	r.keep()
	r.f.Version = "0.1.1"
	res, err := r.f.UpdateKept(context.Background())
	if err != nil || !res.RelayDeployed || res.RelayBefore != "ghcr.io/alexg0/satmux-flight:latest" {
		t.Errorf("result %+v err %v", res, err)
	}
}

// Intent (task goal): a build without a version refuses with a clear message unless fly.image is set, and
// nothing is deployed.
func TestUpdateKeptRefusesABuildWithoutAVersion(t *testing.T) {
	r := newRig(t)
	r.keptOnOlder()
	r.f.Version = "dev"
	deploys := r.count("deploy")
	_, err := r.f.UpdateKept(context.Background())
	if err == nil || !strings.Contains(err.Error(), "without a version") || r.count("deploy") != deploys {
		t.Fatalf("err %v deploys %d", err, r.count("deploy"))
	}
	r.f.Image = "ghcr.io/alexg0/satmux-flight:v0.1.1"
	res, err := r.f.UpdateKept(context.Background())
	if err != nil || !res.RelayDeployed || res.RelayAfter != r.f.Image {
		t.Errorf("with fly.image: %+v %v", res, err)
	}
}

// Intent (task goal): only the computer that made the node updates it, and a damaged record is not guessed at.
func TestUpdateKeptRefusesAnImporterAndADamagedRecord(t *testing.T) {
	r := newRig(t)
	k := r.keptOnOlder()
	l, _, _ := r.f.lifecycleOf(k.App)
	l.Maker = false
	if err := r.f.saveLifecycle(l); err != nil {
		t.Fatal(err)
	}
	deploys := r.count("deploy")
	if _, err := r.f.UpdateKept(context.Background()); err == nil || !strings.Contains(err.Error(), "another computer") {
		t.Errorf("importer: %v", err)
	}
	os.WriteFile(filepath.Join(r.f.dir(), lifecycleFile), []byte("{broken"), 0o600)
	if _, err := r.f.UpdateKept(context.Background()); err == nil || !strings.Contains(err.Error(), "cannot be read") {
		t.Errorf("damaged: %v", err)
	}
	if r.count("deploy") != deploys || r.count("machine update") != 0 {
		t.Errorf("a refused update changed the node: %v", r.calls())
	}
	if _, err := newRig(t).f.UpdateKept(context.Background()); err == nil || !strings.Contains(err.Error(), "no kept node") {
		t.Errorf("no node: %v", err)
	}
}

// Intent (task goal): when the sing-box update fails after the relay was updated, the error says the relay is
// done, so a retry is understood.
func TestUpdateKeptReportsARelayDoneWhenThePhoneFails(t *testing.T) {
	r := newRig(t)
	r.keptOnOlder()
	t.Setenv("FAKE_FAIL_UPDATE", "p1")
	res, err := r.f.UpdateKept(context.Background())
	if err == nil || !strings.Contains(err.Error(), "relay of") || !res.RelayDeployed {
		t.Errorf("err %v res %+v", err, res)
	}
}

// Intent (task goal): `nodes` and `doctor` say when the relay is older than this satmux-flight.
func TestRelayVersionNote(t *testing.T) {
	f := &Fly{Version: "0.1.1"}
	for image, older := range map[string]bool{
		"ghcr.io/alexg0/satmux-flight:v0.1.0":            true,
		"ghcr.io/alexg0/satmux-flight:v0.0.9":            true,
		"ghcr.io/alexg0/satmux-flight:latest":            true,
		"ghcr.io/alexg0/satmux-flight":                   true,
		"ghcr.io/alexg0/satmux-flight:v0.1.1":            false,
		"ghcr.io/alexg0/satmux-flight:v0.2.0":            false,
		"ghcr.io/alexg0/satmux-flight:v1.0.0":            false,
		"ghcr.io/alexg0/satmux-flight:v0.1.1@sha256:abc": false,
		"": false,
	} {
		if got := f.RelayVersionNote(image) != ""; got != older {
			t.Errorf("%q: older=%v, want %v (%q)", image, got, older, f.RelayVersionNote(image))
		}
	}
	if (&Fly{Version: "main-3f2a"}).RelayVersionNote("ghcr.io/alexg0/satmux-flight:v0.1.0") != "" {
		t.Error("a build whose version is not a release number was compared")
	}
	if (&Fly{Version: "dev"}).RelayVersionNote("x:v0.0.1") != "" || (&Fly{Version: "0.1.1", Image: "build"}).RelayVersionNote("x:v0.0.1") != "" {
		t.Error("a build with no version, or an image override, was compared")
	}
}

// Intent (review): a node whose setup was interrupted has no staged secrets, address or confirmed deadline to
// update, so update refuses and points at node keep, which finishes it.
func TestUpdateKeptRefusesAnUnconfirmedNode(t *testing.T) {
	r := newRig(t)
	k := r.keptOnOlder()
	l, _, _ := r.f.lifecycleOf(k.App)
	l.Serving = 0
	if err := r.f.saveLifecycle(l); err != nil {
		t.Fatal(err)
	}
	deploys := r.count("deploy")
	if _, err := r.f.UpdateKept(context.Background()); err == nil || !strings.Contains(err.Error(), "node keep") || r.count("deploy") != deploys {
		t.Errorf("err %v deploys %d", err, r.count("deploy"))
	}
}

// Intent (task goal, adverse case): when Fly lists no image for the relay machine, node update cannot tell its
// version and changes nothing, rather than redeploying blind.
func TestUpdateKeptRefusesWhenTheRelayImageIsUnreadable(t *testing.T) {
	r := newRig(t)
	k := r.keptOnOlder()
	os.Remove(filepath.Join(r.fake, "relay-image-"+k.App))
	deploys := r.count("deploy")
	if _, err := r.f.UpdateKept(context.Background()); err == nil || !strings.Contains(err.Error(), "lists no image") || r.count("deploy") != deploys || r.count("machine update") != 0 {
		t.Errorf("err %v", err)
	}
	if st, img := r.f.KeptMachineAndImage(context.Background(), k.App); st != "stopped" || img != "" {
		t.Errorf("display read %q %q: an unreadable image must not hide the machine state", st, img)
	}
}

// Intent (review): an image listed with a digest is the same release; node update reports it as current.
func TestUpdateKeptTreatsADigestPinnedImageAsCurrent(t *testing.T) {
	r := newRig(t)
	k := r.keptOnOlder()
	os.WriteFile(filepath.Join(r.fake, "relay-image-"+k.App), []byte("ghcr.io/alexg0/satmux-flight:v0.1.1@sha256:abc\n"), 0o600)
	deploys := r.count("deploy")
	res, err := r.f.UpdateKept(context.Background())
	if err != nil || res.RelayDeployed || r.count("deploy") != deploys {
		t.Errorf("res %+v err %v", res, err)
	}
}

// Intent (task goal, adverse case): when the relay deploy fails, the error is reported, the sing-box machine is
// not touched and the lifecycle record is as it was.
func TestUpdateKeptDeployFailureChangesNothing(t *testing.T) {
	r := newRig(t)
	r.keptOnOlder()
	before := r.lifecycleBytes()
	t.Setenv("FAKE_FAIL", "deploy -a")
	res, err := r.f.UpdateKept(context.Background())
	if err == nil || res.RelayDeployed || r.count("machine update") != 0 || r.lifecycleBytes() != before {
		t.Errorf("res %+v err %v", res, err)
	}
}
