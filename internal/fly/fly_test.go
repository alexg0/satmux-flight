package fly

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/netinfo"
)

const testKey = "S0ME-SECRET-KEY-VALUE"

type rig struct {
	t     *testing.T
	f     *Fly
	fake  string
	now   time.Time
	spawn int
}

func newRig(t *testing.T) *rig {
	t.Helper()
	abs, _ := filepath.Abs("testdata/fakefly.sh")
	r := &rig{t: t, fake: t.TempDir(), now: time.Unix(1_800_000_000, 0)}
	t.Setenv("FAKE_DIR", r.fake)
	r.f = &Fly{
		Bin: abs, Org: "personal", Region: "auto", Version: "0.1.0", MemoryMB: 256, Port: 8443,
		StateDir: t.TempDir(),
		Now:      func() time.Time { return r.now },
		Spawn:    func() error { r.spawn++; return nil },
		Exit: func(context.Context) (netinfo.Info, error) {
			return netinfo.Info{Lat: 48.85, Lon: 2.35, HasLoc: true, Org: "AS206433 SITA"}, nil // Paris
		},
	}
	return r
}

func (r *rig) calls() []string {
	b, _ := os.ReadFile(filepath.Join(r.fake, "calls.log"))
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

func (r *rig) count(prefix string) int {
	n := 0
	for _, c := range r.calls() {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (r *rig) apps() []string {
	b, _ := os.ReadFile(filepath.Join(r.fake, "apps"))
	return strings.Fields(string(b))
}

// Intent (spec): one app named satmux-temp-<region>-<6 hex>, region auto, key on stdin, dedicated IPv4,
// never a second app while one exists.
func TestUpCreatesOnceAndReuses(t *testing.T) {
	r := newRig(t)
	ep, err := r.f.Up(context.Background(), testKey)
	if err != nil {
		t.Fatal(err)
	}
	if !NameRE.MatchString(ep.ID) || !strings.HasPrefix(ep.ID, "satmux-temp-lhr-") {
		t.Errorf("app name %q: want satmux-temp-lhr-<6 hex> (Paris exit -> lhr; fra is deprecated in the fake)", ep.ID)
	}
	if ep.Port != 8443 || !strings.HasPrefix(ep.Host, "203.0.113.") {
		t.Errorf("endpoint %+v", ep)
	}
	secret, _ := os.ReadFile(filepath.Join(r.fake, "secrets-"+ep.ID))
	if strings.TrimSpace(string(secret)) != "SATMUX_FLIGHT_KEY="+testKey {
		t.Errorf("secrets import stdin = %q", secret)
	}
	if got := strings.Join(r.calls(), "\n"); strings.Contains(got, testKey) {
		t.Errorf("the key appeared in a flyctl argument list:\n%s", got)
	}
	for _, want := range []string{"apps create " + ep.ID + " --org personal", "secrets import --stage", "ips allocate-v4 --yes", "deploy -a " + ep.ID} {
		if r.count(want) != 1 {
			t.Errorf("want exactly one %q call, calls:\n%s", want, strings.Join(r.calls(), "\n"))
		}
	}
	deployCall := ""
	for _, c := range r.calls() {
		if strings.HasPrefix(c, "deploy") {
			deployCall = c
		}
	}
	if !strings.Contains(deployCall, "--image ghcr.io/alexg0/satmux-flight:v0.1.0") || !strings.Contains(deployCall, "--ha=false") {
		t.Errorf("deploy call %q", deployCall)
	}
	toml, _ := os.ReadFile(filepath.Join(r.f.dir(), "fly.toml"))
	for _, want := range []string{`size = "shared-cpu-1x"`, `memory = "256mb"`, `auto_stop_machines = "stop"`, "internal_port = 8443", `app = "` + ep.ID + `"`} {
		if !strings.Contains(string(toml), want) {
			t.Errorf("fly.toml lacks %s:\n%s", want, toml)
		}
	}

	ep2, err := r.f.Up(context.Background(), testKey)
	if err != nil || ep2.ID != ep.ID || ep2.Host != ep.Host {
		t.Fatalf("second up: %+v %v", ep2, err)
	}
	if !ep.Created || ep2.Created {
		t.Errorf("created flags: first %v (want true), reuse %v (want false)", ep.Created, ep2.Created)
	}
	if r.count("apps create") != 1 || r.count("deploy") != 1 || len(r.apps()) != 1 {
		t.Errorf("second up created or deployed again; apps=%v", r.apps())
	}
}

// Intent (spec): reuse a node only if its key matches. A different key leaves the app untouched (no new
// secret, no redeploy, no second app) and says how to resolve it.
func TestUpWithDifferentKeyLeavesTheAppAlone(t *testing.T) {
	r := newRig(t)
	if _, err := r.f.Up(context.Background(), testKey); err != nil {
		t.Fatal(err)
	}
	_, err := r.f.Up(context.Background(), "ANOTHER-KEY")
	if err == nil || backend.CodeOf(err) != backend.ExitBackend || !strings.Contains(err.Error(), "fly apps destroy") || strings.Contains(err.Error(), "off --now") {
		t.Fatalf("want a backend error with a way out, got %v", err)
	}
	if r.count("apps create") != 1 || r.count("secrets import") != 1 || r.count("deploy") != 1 {
		t.Errorf("calls:\n%s", strings.Join(r.calls(), "\n"))
	}
}

// Intent (spec): nodes --delete deletes what was confirmed. An app that reuses a confirmed name but is a
// different app (new id) is not what the person saw.
func TestDeleteLeftoversSkipsReplacedApp(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, _ := r.f.Up(ctx, testKey)
	os.WriteFile(filepath.Join(r.fake, "apps"), []byte(ep.ID+"\nsatmux-temp-lax-abcdef\n"), 0o600)
	listed, _ := r.f.Nodes(ctx)
	t.Setenv("FAKE_ID_SUFFIX", "-replacement")
	gone, err := r.f.DeleteLeftovers(ctx, []Node{listed[1]})
	if err != nil || len(gone) != 0 {
		t.Fatalf("deleted a replaced app: gone=%v err=%v", gone, err)
	}
}

// Intent (spec, one app only): an app that already holds the proposed name is never taken for ours.
func TestProposalNeverAdoptsAnExistingApp(t *testing.T) {
	r := newRig(t)
	t.Setenv("FAKE_CREATE_AMBIG", "1")
	if _, err := r.f.Up(context.Background(), testKey); err == nil {
		t.Fatal("create failure not reported")
	}
	// Fly did not make the proposed app in this variant: it is absent, so the record is forgotten.
	os.WriteFile(filepath.Join(r.fake, "apps"), []byte("satmux-temp-lax-abcdef\n"), 0o600)
	if _, err := r.f.Down(context.Background(), 0); err == nil {
		t.Fatal("an unconfirmed create was reported as cleaned up inside the settle window")
	}
	r.now = r.now.Add(settleWindow + time.Minute)
	created := r.count("apps create")
	if _, err := r.f.Up(context.Background(), testKey); err == nil || r.count("apps create") != created {
		t.Fatalf("an automatic up repeated a create that was never confirmed: %v", err)
	}
	if _, err := r.f.Down(context.Background(), 0); err == nil {
		t.Fatal("down forgot an unconfirmed create by itself")
	}
	name, err := r.f.ExpiredProposal(context.Background())
	if err != nil || name == "" {
		t.Fatalf("the proposal should be expired and unseen: %q %v", name, err)
	}
	if err := r.f.ForgetUnconfirmed(context.Background(), name); err != nil {
		t.Fatal(err)
	}
	if _, err := r.f.Down(context.Background(), 0); err != nil {
		t.Fatal(err)
	}
	if left := strings.Join(r.apps(), " "); !strings.Contains(left, "lax-abcdef") {
		t.Errorf("deleted an app this tool never made: %s", left)
	}
}

// Intent (spec): a region list that Fly returned is final; none of ours in it is reported, not guessed.
func TestAutoRegionWithNoOfferedRegionIsAnError(t *testing.T) {
	r := newRig(t)
	t.Setenv("FAKE_REGIONS", "xyz")
	_, err := r.f.Up(context.Background(), testKey)
	if err == nil || r.count("apps create") != 0 {
		t.Fatalf("err=%v creates=%d", err, r.count("apps create"))
	}
}

// Intent (SCR-594/spec): if Fly cannot be queried, up must not guess "no app" and create a duplicate.
func TestUpDoesNotCreateWhenFlyListFails(t *testing.T) {
	r := newRig(t)
	t.Setenv("FAKE_APPS_FAIL", "1")
	_, err := r.f.Up(context.Background(), testKey)
	if err == nil || backend.CodeOf(err) != backend.ExitNetwork {
		t.Fatalf("want a network error, got %v", err)
	}
	if r.count("apps create") != 0 {
		t.Error("created an app after a failed list")
	}
}

// Intent (spec): surface Fly's own error text, with a hint for a missing payment method.
func TestCreateFailureShowsFlyTextAndPaymentHint(t *testing.T) {
	r := newRig(t)
	t.Setenv("FAKE_FAIL", "apps create")
	_, err := r.f.Up(context.Background(), testKey)
	be, ok := err.(*backend.Error)
	if !ok || be.Code != backend.ExitBackend || !strings.Contains(be.Msg, "simulated apps create failure") || !strings.Contains(be.Hint, "payment method") {
		t.Fatalf("%#v", err)
	}
}

// Intent (spec): only apps this tool created are deleted automatically; nodes --delete is the explicit way for leftovers.
func TestOwnershipAndLeftovers(t *testing.T) {
	r := newRig(t)
	ep, _ := r.f.Up(context.Background(), testKey)
	os.WriteFile(filepath.Join(r.fake, "apps"), []byte(ep.ID+"\nsatmux-temp-lax-abcdef\nmy-production-app\nsatmux-temp-lhr-XYZ123\n"), 0o600)
	ctx := context.Background()
	if err := r.f.destroyApp(ctx, "satmux-temp-lax-abcdef", "", false); err == nil {
		t.Error("deleted a satmux-named app this tool did not create")
	}
	if err := r.f.destroyApp(ctx, "my-production-app", "x", true); err == nil {
		t.Error("deleted an app whose name is not a node name, even when asked")
	}
	nodes, _ := r.f.Nodes(ctx)
	if len(nodes) != 2 || !nodes[0].Current || !nodes[1].Leftover || nodes[1].Owned {
		t.Errorf("nodes %+v", nodes)
	}
	gone, err := r.f.DeleteLeftovers(ctx, []Node{nodes[1]})
	if err != nil || len(gone) != 1 || gone[0] != "satmux-temp-lax-abcdef" {
		t.Fatalf("gone=%v err=%v", gone, err)
	}
	left := strings.Join(r.apps(), " ")
	if !strings.Contains(left, ep.ID) || !strings.Contains(left, "my-production-app") || strings.Contains(left, "lax-abcdef") {
		t.Errorf("apps after delete: %s", left)
	}
}

// Intent (spec): delayed delete with a retrying reaper; up cancels a pending delete; an overdue node is
// deleted by the next run instead of being reused.
func TestDelayedDeleteCancelAndOverdue(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, _ := r.f.Up(ctx, testKey)
	msg, err := r.f.Down(ctx, 30*time.Minute)
	if err != nil || r.spawn != 1 || !strings.Contains(msg, ep.ID) {
		t.Fatalf("down: %q %v spawn=%d", msg, err, r.spawn)
	}
	if pend, err := r.f.Reap(ctx); !pend || err != nil || len(r.apps()) != 1 {
		t.Fatalf("reap before due: pending=%v err=%v apps=%v", pend, err, r.apps())
	}
	ep2, _ := r.f.Up(ctx, testKey) // inside the delay: cancels and reuses
	if ep2.ID != ep.ID {
		t.Errorf("up inside the delay made a new app")
	}
	if _, _, ok := r.f.pending(); ok {
		t.Error("pending delete not cancelled by up")
	}

	r.f.Down(ctx, 30*time.Minute)
	r.now = r.now.Add(time.Hour)
	ep3, err := r.f.Up(ctx, testKey) // the laptop slept past the deadline
	if err != nil || ep3.ID == ep.ID || len(r.apps()) != 1 || r.apps()[0] != ep3.ID {
		t.Errorf("overdue node must be deleted and replaced: %+v %v apps=%v", ep3, err, r.apps())
	}

	r.f.Down(ctx, time.Minute)
	r.now = r.now.Add(2 * time.Minute)
	t.Setenv("FAKE_FAIL", "apps destroy")
	if pend, err := r.f.Reap(ctx); !pend || err == nil || len(r.apps()) != 1 {
		t.Errorf("a failed delete must stay pending and retry: pending=%v err=%v", pend, err)
	}
	t.Setenv("FAKE_FAIL", "")
	r.now = r.now.Add(2 * time.Minute)
	if pend, err := r.f.Reap(ctx); pend || err != nil || len(r.apps()) != 0 {
		t.Errorf("retry should delete: pending=%v err=%v apps=%v", pend, err, r.apps())
	}
	if r.f.Current() != "" {
		t.Error("current-app still recorded after delete")
	}
}

func TestDownZeroDeletesNow(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.f.Up(ctx, testKey)
	if _, err := r.f.Down(ctx, 0); err != nil || len(r.apps()) != 0 || r.spawn != 0 {
		t.Errorf("err=%v apps=%v spawn=%d", err, r.apps(), r.spawn)
	}
}

func TestRegionPinAndValidation(t *testing.T) {
	r := newRig(t)
	r.f.Region = "nrt"
	ep, _ := r.f.Up(context.Background(), testKey)
	if !strings.HasPrefix(ep.ID, "satmux-temp-nrt-") {
		t.Errorf("pinned region ignored: %s", ep.ID)
	}
	r2 := newRig(t)
	r2.f.Region = "Atlantis"
	if _, err := r2.f.Up(context.Background(), testKey); backend.CodeOf(err) != backend.ExitUsage {
		t.Errorf("bad region: %v", err)
	}
}

// Intent (SCR-595 capture): Check sorts fly auth whoami and maps it to exit codes 3 and 4.
func TestCheckExitCodes(t *testing.T) {
	cases := map[string]int{"ok": 0, "notoken": backend.ExitLogin, "rejected": backend.ExitLogin, "proxy": backend.ExitNetwork}
	for mode, want := range cases {
		r := newRig(t)
		t.Setenv("FAKE_WHOAMI", mode)
		err := r.f.Check(context.Background())
		got := 0
		if err != nil {
			got = backend.CodeOf(err)
		}
		if got != want {
			t.Errorf("%s: code %d (%v), want %d", mode, got, err, want)
		}
		if mode == "proxy" && !strings.Contains(err.Error(), "stale") {
			t.Errorf("unreachable message should name a stale proxy: %v", err)
		}
	}
}

// Intent (spec, delete only its own): when flyctl fails after Fly may have made the app, an app that later
// shows under the proposed name is not proven to be ours, so up and down leave it alone; the person can still
// delete it after confirming it, which also settles the proposal.
func TestAmbiguousCreateIsNeverAdoptedButCanBeDeletedWhenConfirmed(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	t.Setenv("FAKE_CREATE_AMBIG", "1")
	if _, err := r.f.Up(ctx, testKey); err == nil {
		t.Fatal("create failure not reported")
	}
	if len(r.apps()) != 1 {
		t.Fatalf("fake should hold the app Fly made: %v", r.apps())
	}
	if _, err := r.f.Down(ctx, 0); err == nil || len(r.apps()) != 1 || r.count("apps destroy") != 0 {
		t.Fatalf("down touched an app it cannot prove it made: %v %v", err, r.apps())
	}
	if _, err := r.f.Up(ctx, testKey); err == nil || r.count("apps create") != 1 {
		t.Fatalf("up went on while an unverified app held the proposal: %v", err)
	}
	nodes, err := r.f.Nodes(ctx)
	if err != nil || len(nodes) != 1 || !nodes[0].Leftover || nodes[0].Owned || nodes[0].Current {
		t.Fatalf("the unverified app must be a plain leftover: %+v %v", nodes, err)
	}
	if gone, err := r.f.DeleteLeftovers(ctx, nodes); err != nil || len(gone) != 1 || len(r.apps()) != 0 {
		t.Fatalf("confirmed deletion: %v %v %v", gone, err, r.apps())
	}
	t.Setenv("FAKE_CREATE_AMBIG", "")
	if _, err := r.f.Up(ctx, testKey); err != nil {
		t.Fatalf("up after the proposal was settled: %v", err)
	}
}

// Intent (spec, one IPv4): an IP listing that fails is unknown, not empty, so no second address is allocated.
func TestIPListFailureDoesNotAllocate(t *testing.T) {
	r := newRig(t)
	t.Setenv("FAKE_FAIL", "ips list")
	if _, err := r.f.Up(context.Background(), testKey); err == nil {
		t.Fatal("ips list failure not reported")
	}
	if n := r.count("ips allocate-v4"); n != 0 {
		t.Errorf("allocated %d address(es) while the listing was unreadable", n)
	}
}

// Intent (spec): region auto only picks regions Fly still lists; flyctl omits retired ones.
func TestAutoRegionSkipsRegionsMissingFromFlyListing(t *testing.T) {
	r := newRig(t)
	t.Setenv("FAKE_REGIONS", "iad sjc sin nrt") // no lhr, no fra
	ep, err := r.f.Up(context.Background(), testKey)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(ep.ID, "satmux-temp-iad-") {
		t.Errorf("Paris exit with lhr and fra unlisted: got %s, want iad", ep.ID)
	}
}

// Intent: nodes --delete removes exactly what the user confirmed, nothing newer.
func TestDeleteLeftoversOnlyConfirmedNames(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, _ := r.f.Up(ctx, testKey)
	os.WriteFile(filepath.Join(r.fake, "apps"), []byte(ep.ID+"\nsatmux-temp-lax-abcdef\nsatmux-temp-sin-123abc\n"), 0o600)
	listed, _ := r.f.Nodes(ctx)
	gone, err := r.f.DeleteLeftovers(ctx, []Node{listed[1], listed[0]}) // the current node is confirmed too, and must stay
	if err != nil || len(gone) != 1 || gone[0] != "satmux-temp-lax-abcdef" {
		t.Fatalf("gone=%v err=%v (the current node and unconfirmed nodes must stay)", gone, err)
	}
	if left := strings.Join(r.apps(), " "); !strings.Contains(left, "sin-123abc") || !strings.Contains(left, ep.ID) {
		t.Errorf("deleted something not confirmed: %s", left)
	}
}

// Intent (spec, delete only what it made): an app with no recorded id is never deleted automatically, and an
// unconfirmed address request blocks a second one however long it takes.
func TestAutomaticDeleteNeedsARecordedIDAndAddressRequestStaysPending(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, err := r.f.Up(ctx, testKey)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(r.f.dir(), "id-"+ep.ID))
	if _, err := r.f.Down(ctx, 0); err == nil || r.count("apps destroy") != 0 {
		t.Fatalf("deleted an app with no recorded id: err=%v\n%s", err, strings.Join(r.calls(), "\n"))
	}
	r2 := newRig(t)
	t.Setenv("FAKE_NO_IP", "1")
	r2.f.stamp(r2.f.allocFile("satmux-temp-cdg-aaaaaa"), "id-satmux-temp-cdg-aaaaaa")
	r2.f.writeFile("current-app", "satmux-temp-cdg-aaaaaa")
	r2.f.addOwned("satmux-temp-cdg-aaaaaa")
	r2.f.recordID("satmux-temp-cdg-aaaaaa", "id-satmux-temp-cdg-aaaaaa")
	os.WriteFile(filepath.Join(r2.fake, "apps"), []byte("satmux-temp-cdg-aaaaaa\n"), 0o600)
	r2.now = r2.now.Add(3 * settleWindow)
	if _, err := r2.f.Up(ctx, testKey); err == nil || r2.count("ips allocate-v4") != 0 {
		t.Fatalf("a second address was requested: err=%v", err)
	}
}

// Intent (one IPv4): deleting an unrelated leftover never clears the pending address request of the current app.
func TestDeletingALeftoverKeepsTheCurrentAppsPendingAddress(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, err := r.f.Up(ctx, testKey)
	if err != nil {
		t.Fatal(err)
	}
	r.f.stamp(r.f.allocFile(ep.ID), r.f.readFile("id-"+ep.ID))
	os.WriteFile(filepath.Join(r.fake, "apps"), []byte(ep.ID+"\nsatmux-temp-lax-abcdef\n"), 0o600)
	nodes, _ := r.f.Nodes(ctx)
	if _, err := r.f.DeleteLeftovers(ctx, nodes[1:]); err != nil {
		t.Fatal(err)
	}
	if p, _ := r.f.stamped(r.f.allocFile(ep.ID)); p == "" {
		t.Errorf("the current app's pending address request was dropped: %q", p)
	}
}

// Intent (one app only): a listing that shows the current app's name without an id is not proof it vanished or
// was replaced; up keeps the record and makes no second app, and a later good read reuses the app.
func TestListedAppWithoutIDIsNotTreatedAsGone(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, err := r.f.Up(ctx, testKey)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_NO_ID", "1")
	if _, err := r.f.Up(ctx, testKey); err == nil || r.count("apps create") != 1 || r.f.Current() != ep.ID || !r.f.owned(ep.ID) {
		t.Fatalf("err=%v creates=%d current=%q", err, r.count("apps create"), r.f.Current())
	}
	t.Setenv("FAKE_NO_ID", "")
	if got, err := r.f.Up(ctx, testKey); err != nil || got.ID != ep.ID || r.count("apps create") != 1 {
		t.Fatalf("good read: %v %v creates=%d", got, err, r.count("apps create"))
	}
}

// Intent (one app only): a listed current app whose own recorded id is lost is kept too: not reused, not
// deleted, not replaced by a second app.
func TestListedAppWithLostLocalIDIsKept(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, err := r.f.Up(ctx, testKey)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(r.f.dir(), "id-"+ep.ID))
	if _, err := r.f.Up(ctx, testKey); err == nil || r.count("apps create") != 1 || r.f.Current() != ep.ID || !r.f.owned(ep.ID) {
		t.Fatalf("err=%v creates=%d current=%q", err, r.count("apps create"), r.f.Current())
	}
	if r.count("apps destroy") != 0 {
		t.Error("the app was deleted")
	}
}

// Intent (one app only): with the current-app pointer lost, a still-listed app from the ownership journal whose
// id is unknown (here on Fly's side) holds acquisition instead of being skipped for a second app; status and
// nodes call it unverified, not missing or foreign.
func TestLostPointerWithListedOwnedAppOfUnknownIDHoldsAcquisition(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, err := r.f.Up(ctx, testKey)
	if err != nil {
		t.Fatal(err)
	}
	os.Remove(filepath.Join(r.f.dir(), "current-app"))
	t.Setenv("FAKE_NO_ID", "1")
	if _, err := r.f.Up(ctx, testKey); err == nil || r.count("apps create") != 1 {
		t.Fatalf("a second app was made or the hold was skipped: err=%v creates=%d", err, r.count("apps create"))
	}
	if st, err := r.f.Status(ctx); err != nil || !strings.Contains(st, "could not be verified") || strings.Contains(st, "node: none\n") {
		t.Errorf("status hides the blocking entry: %q %v", st, err)
	}
	nodes, _ := r.f.Nodes(ctx)
	if len(nodes) != 1 || !nodes[0].Unverified || nodes[0].App != ep.ID {
		t.Errorf("nodes: %+v", nodes)
	}
	t.Setenv("FAKE_NO_ID", "")
	if got, err := r.f.Up(ctx, testKey); err != nil || got.ID != ep.ID || r.count("apps create") != 1 {
		t.Fatalf("good read: %v %v creates=%d", got, err, r.count("apps create"))
	}
}

// Intent (one IPv4): confirming an address and deleting an app each remove that app's pending marker from the
// state folder only: a same-named file in the working directory and another app's marker stay.
func TestPendingAddressMarkerIsRemovedFromStateOnly(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, err := r.f.Up(ctx, testKey)
	if err != nil {
		t.Fatal(err)
	}
	wd := t.TempDir()
	t.Chdir(wd)
	decoy := filepath.Join(wd, r.f.allocFile(ep.ID))
	os.WriteFile(decoy, []byte("keep"), 0o600)
	other := r.f.allocFile("satmux-temp-lax-abcdef")
	r.f.stamp(other, "id-other")
	marker := filepath.Join(r.f.dir(), r.f.allocFile(ep.ID))
	r.f.stamp(r.f.allocFile(ep.ID), r.f.readFile("id-"+ep.ID))
	if _, err := r.f.Up(ctx, testKey); err != nil { // the address is listed: the pending marker is confirmed away
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("confirming the address left the marker in the state folder")
	}
	r.f.stamp(r.f.allocFile(ep.ID), r.f.readFile("id-"+ep.ID))
	if _, err := r.f.Down(ctx, 0); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("deleting the app left the marker in the state folder")
	}
	if _, err := os.Stat(decoy); err != nil {
		t.Error("a same-named file outside the state folder was removed")
	}
	if p, _ := r.f.stamped(other); p == "" {
		t.Error("another app's marker was removed")
	}
}

// Intent (one app only): looking up an expired unseen proposal changes nothing; only the confirmed forget does,
// and an unexpired one is never offered, so it cannot be forgotten early.
func TestExpiredProposalIsReadOnlyUntilForgotten(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	r.f.stamp("create-proposal", "satmux-temp-lhr-aaaaaa")
	if n, err := r.f.ExpiredProposal(ctx); err != nil || n != "" {
		t.Fatalf("an unexpired proposal was offered: %q %v", n, err)
	}
	if err := r.f.ForgetUnconfirmed(ctx, "satmux-temp-lhr-aaaaaa"); err == nil {
		t.Fatal("an unexpired proposal was forgotten")
	}
	r.now = r.now.Add(settleWindow + time.Minute)
	if n, _ := r.f.ExpiredProposal(ctx); n == "" || r.f.readFile("create-proposal") == "" {
		t.Fatalf("lookup must offer it and leave it in place: %q", n)
	}
}

func acquiredFlag(err error) bool {
	var be *backend.Error
	return errors.As(err, &be) && be.Acquired
}

// Intent (captain's choice: clean up confirmed new resources, keep uncertain ones): a failure after this call
// made and recorded the app is marked acquired, so the caller may end it; the same failure on an app it merely
// found, or before any app exists, is not.
func TestUpFailureIsMarkedAcquiredOnlyForAnAppThisCallMade(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	t.Setenv("FAKE_FAIL", "ips list")
	if _, err := r.f.Up(ctx, testKey); err == nil || !acquiredFlag(err) {
		t.Fatalf("a failure after creating the app must be marked acquired: %v", err)
	}
	t.Setenv("FAKE_FAIL", "")
	if _, err := r.f.Up(ctx, testKey); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FAKE_FAIL", "ips list")
	if _, err := r.f.Up(ctx, testKey); err == nil || acquiredFlag(err) {
		t.Fatalf("a failure on an app that already existed must not be marked acquired: %v", err)
	}
	r2 := newRig(t)
	t.Setenv("FAKE_FAIL", "apps list")
	if _, err := r2.f.Up(ctx, testKey); err == nil || acquiredFlag(err) {
		t.Fatalf("a failure before anything was made must not be marked acquired: %v", err)
	}
}

// Intent (review: a hold covers delayed deletes): an app whose delete was scheduled earlier and has come due is
// neither reaped while the caller holds the node, nor deleted by a following up that knows of the hold; both
// leave the app, and the schedule stays on file. Once the hold is lifted the reaper deletes as before.
func TestAHeldAppSurvivesAScheduledDeleteThatCameDue(t *testing.T) {
	r := newRig(t)
	ctx := context.Background()
	ep, _ := r.f.Up(ctx, testKey)
	r.f.Down(ctx, time.Minute)
	r.now = r.now.Add(time.Hour)
	held := true
	r.f.Held = func() bool { return held }
	if pend, err := r.f.Reap(ctx); pend || err != nil || len(r.apps()) != 1 {
		t.Fatalf("a held app was reaped or looped: pending=%v err=%v apps=%v", pend, err, r.apps())
	}
	if _, _, ok := r.f.pending(); !ok {
		t.Error("the held app's schedule was dropped")
	}
	r.f.KeepOverdue = true
	ep2, err := r.f.Up(ctx, testKey)
	if err != nil || ep2.ID != ep.ID || len(r.apps()) != 1 || r.apps()[0] != ep.ID {
		t.Fatalf("a held, overdue app was replaced: %+v %v apps=%v", ep2, err, r.apps())
	}
	r.f.KeepOverdue = false
	r.f.Down(ctx, time.Minute)
	r.now = r.now.Add(time.Hour)
	held = false
	if pend, err := r.f.Reap(ctx); pend || err != nil || len(r.apps()) != 0 {
		t.Errorf("without a hold the due delete must run: pending=%v err=%v apps=%v", pend, err, r.apps())
	}
}
