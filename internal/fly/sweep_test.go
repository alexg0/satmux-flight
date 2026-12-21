package fly

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// tempNode puts a throwaway node on the account the way another computer would have left it: listed, with a
// relay machine in state, whose exit event happened ago before the rig's clock. A negative ago writes no event.
func (r *rig) tempNode(name, state string, ago time.Duration) {
	r.t.Helper()
	f, _ := os.OpenFile(filepath.Join(r.fake, "apps"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	f.WriteString(name + "\n")
	f.Close()
	if state != "" {
		os.WriteFile(filepath.Join(r.fake, "machines-"+name), []byte(state), 0o600)
	}
	if ago >= 0 {
		os.WriteFile(filepath.Join(r.fake, "events-"+name), []byte(strconv.FormatInt(r.now.Add(-ago).UnixMilli(), 10)), 0o600)
	}
}

func (r *rig) destroyed() []string {
	var out []string
	for _, c := range r.calls() {
		if strings.HasPrefix(c, "apps destroy ") {
			out = append(out, strings.Fields(c)[2])
		}
	}
	return out
}

func equal(a, b []string) bool { return strings.Join(a, ",") == strings.Join(b, ",") }

// Intent (task goal rule): a throwaway node that is not this computer's current node is deleted when every
// machine in it has been stopped longer than fly.leftover_after, whichever computer made it; a running machine, a
// stopped-since time flyctl cannot give and the current node mean nothing is deleted.
func TestSweepDeletesOnlyThrowawayNodesStoppedLongerThanTheSetting(t *testing.T) {
	r := newRig(t)
	ep, err := r.f.Up(context.Background(), testKey) // this computer's current node
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(r.fake, "events-"+ep.ID), []byte(strconv.FormatInt(r.now.Add(-90*time.Hour).UnixMilli(), 10)), 0o600)
	r.tempNode("satmux-temp-lhr-aaaaaa", "stopped", 25*time.Hour)
	r.tempNode("satmux-temp-lhr-bbbbbb", "stopped", 2*time.Hour)
	r.tempNode("satmux-temp-lhr-cccccc", "started", 90*time.Hour)
	r.tempNode("satmux-temp-lhr-dddddd", "stopped", -1) // flyctl gives no stopped-since time
	r.tempNode("satmux-temp-lhr-eeeeee", "stopped", 24*time.Hour-time.Minute)
	r.tempNode("satmux-temp-lhr-ffffff", "", -1) // no machine at all

	rep, err := r.f.Sweep(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"satmux-temp-lhr-aaaaaa"}; !equal(r.destroyed(), want) || !equal(rep.Deleted, want) {
		t.Errorf("destroyed %v, reported %v; want only %v", r.destroyed(), rep.Deleted, want)
	}
	if len(rep.Left) != 5 {
		t.Errorf("each node kept for a reason must say why: %q", rep.Left)
	}
	at, deleted, deletedAt, ok := r.f.LastSweep()
	if !ok || !at.Equal(r.now) || !equal(deleted, rep.Deleted) || !deletedAt.Equal(r.now) {
		t.Errorf("last sweep = %v %v %v %v", at, deleted, deletedAt, ok)
	}
}

// Intent (task goal rule): the setting is the length that counts; every machine of the node (the phone machine
// too) must have been stopped that long.
func TestSweepWaitsForEveryMachineAndHonoursTheSetting(t *testing.T) {
	r := newRig(t)
	r.tempNode("satmux-temp-lhr-aaaaaa", "stopped", 30*time.Hour)
	os.WriteFile(filepath.Join(r.fake, "phone-satmux-temp-lhr-aaaaaa"), []byte("stopped"), 0o600)
	os.WriteFile(filepath.Join(r.fake, "phone-image-satmux-temp-lhr-aaaaaa"), []byte("img"), 0o600)
	os.WriteFile(filepath.Join(r.fake, "phone-events-satmux-temp-lhr-aaaaaa"), []byte(strconv.FormatInt(r.now.Add(-time.Hour).UnixMilli(), 10)), 0o600)
	if _, err := r.f.Sweep(context.Background()); err != nil || len(r.destroyed()) != 0 {
		t.Fatalf("a phone machine stopped an hour ago kept the node: err=%v destroyed=%v", err, r.destroyed())
	}
	r.now = r.now.Add(24 * time.Hour)
	r.f.LeftoverAfter = 48 * time.Hour
	if _, err := r.f.Sweep(context.Background()); err != nil || len(r.destroyed()) != 0 {
		t.Fatalf("a 48h setting deleted a node whose phone machine stopped 25h ago: err=%v destroyed=%v", err, r.destroyed())
	}
	r.f.LeftoverAfter = 24 * time.Hour
	if _, err := r.f.Sweep(context.Background()); err != nil || !equal(r.destroyed(), []string{"satmux-temp-lhr-aaaaaa"}) {
		t.Fatalf("both machines stopped over 24h: err=%v destroyed=%v", err, r.destroyed())
	}
}

// Intent (task goal rule): a failed app list means nothing is deleted, and the pass is not recorded as having run.
func TestSweepWithAFailedAppListDeletesNothing(t *testing.T) {
	r := newRig(t)
	r.tempNode("satmux-temp-lhr-aaaaaa", "stopped", 30*time.Hour)
	t.Setenv("FAKE_APPS_FAIL", "1")
	if _, err := r.f.Sweep(context.Background()); err == nil {
		t.Error("a failed app list must be an error")
	}
	if len(r.destroyed()) != 0 {
		t.Errorf("deleted %v on a failed list", r.destroyed())
	}
	if _, _, _, ok := r.f.LastSweep(); ok {
		t.Error("a pass that never read the list was recorded as run")
	}
}

// Intent (task goal rule, kept-expired any-computer): `node keep` and `node extend` carry the deadline on the
// node, and any computer with the Fly login deletes the node a day after it; a node with no readable deadline is
// listed and never deleted.
func TestSweepDeletesAKeptNodeADayAfterItsDeadlineFromAnyComputer(t *testing.T) {
	maker := newRig(t)
	k := maker.keep() // deadline: 168h after the rig's clock
	deadline := maker.now.Add(168 * time.Hour)
	if got, _ := os.ReadFile(filepath.Join(maker.fake, "meta-"+k.App)); strings.TrimSpace(string(got)) != strconv.FormatInt(deadline.Unix(), 10) {
		t.Fatalf("node keep wrote deadline %q, want %d", got, deadline.Unix())
	}
	other := newRig(t)
	sharedAccount(t, maker, other)
	for _, tc := range []struct {
		at   time.Time
		gone bool
	}{
		{deadline.Add(-time.Hour), false},
		{deadline.Add(23 * time.Hour), false},
		{deadline.Add(25 * time.Hour), true},
	} {
		other.now = tc.at
		if _, err := other.f.Sweep(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got := len(other.destroyed()) == 1; got != tc.gone {
			t.Fatalf("at %v from the deadline: deleted=%v, want %v", tc.at.Sub(deadline), got, tc.gone)
		}
	}
	if other.destroyed()[0] != k.App {
		t.Errorf("deleted %v, want %s", other.destroyed(), k.App)
	}
}

// Intent (task goal rule): a kept node whose deadline is missing, not a number or on no machine is left alone.
func TestSweepNeverDeletesAKeptNodeWithoutAReadableDeadline(t *testing.T) {
	r := newRig(t)
	for _, tc := range []struct{ name, meta string }{
		{"satmux-kept-lhr-aaaaaa", ""},
		{"satmux-kept-lhr-bbbbbb", "tomorrow"},
		{"satmux-kept-lhr-cccccc", "-5"},
	} {
		r.tempNode(tc.name, "stopped", 1000*time.Hour)
		if tc.meta != "" {
			os.WriteFile(filepath.Join(r.fake, "meta-"+tc.name), []byte(tc.meta), 0o600)
		}
	}
	// a valid deadline long past on the relay machine does not outvote an unreadable one on the phone machine
	r.tempNode("satmux-kept-lhr-dddddd", "stopped", 1000*time.Hour)
	os.WriteFile(filepath.Join(r.fake, "meta-satmux-kept-lhr-dddddd"), []byte("1"), 0o600)
	os.WriteFile(filepath.Join(r.fake, "phone-satmux-kept-lhr-dddddd"), []byte("stopped"), 0o600)
	os.WriteFile(filepath.Join(r.fake, "phone-image-satmux-kept-lhr-dddddd"), []byte("img"), 0o600)
	os.WriteFile(filepath.Join(r.fake, "phone-meta-satmux-kept-lhr-dddddd"), []byte("soon"), 0o600)
	rep, err := r.f.Sweep(context.Background())
	if err != nil || len(r.destroyed()) != 0 || len(rep.Left) != 4 {
		t.Fatalf("err=%v destroyed=%v left=%q", err, r.destroyed(), rep.Left)
	}
}

// Intent (task goal rule, every deletion keeps today's checks): a kept node this computer made is deleted by the
// collector too, and its record is then cleared; the same node before its deadline is untouched, and so is a node
// whose lifecycle record cannot be read.
func TestSweepClearsTheMakersRecordAfterDeletingItsKeptNode(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	deadline := r.now.Add(168 * time.Hour)
	r.now = deadline.Add(2 * time.Hour)
	if _, err := r.f.Sweep(context.Background()); err != nil || len(r.destroyed()) != 0 {
		t.Fatalf("an hour past the deadline is the maker's own deletion's time, not the collector's: %v %v", err, r.destroyed())
	}
	good := r.f.st().Lifecycle
	r.now = deadline.Add(25 * time.Hour)
	r.f.update(func(s *state) { s.Lifecycle = json.RawMessage(`"{not json"`) })
	if rep, err := r.f.Sweep(context.Background()); err != nil || len(r.destroyed()) != 0 || len(rep.Left) != 1 {
		t.Fatalf("an unreadable record must keep the node: %v %v %q", err, r.destroyed(), rep.Left)
	}
	r.f.update(func(s *state) { s.Lifecycle = good })
	if _, err := r.f.Sweep(context.Background()); err != nil || !equal(r.destroyed(), []string{k.App}) {
		t.Fatalf("err=%v destroyed=%v", err, r.destroyed())
	}
	if r.f.Kept() != nil {
		t.Error("the maker's record of a deleted node was kept")
	}
}

// Intent (task goal rule): `node extend` never lets the deadline another computer reads fall below one the node
// may still hold: it is first set to the later of the old and new deadline, and lowered only once the node
// confirmed the new one. A refused write stops the extend before the node is told anything.
func TestExtendWritesTheLaterDeadlineBeforeTellingTheNode(t *testing.T) {
	r := newRig(t)
	k := r.keep()
	old := r.now.Add(168 * time.Hour)
	calls := len(r.calls())
	at, err := r.f.ExtendKept(context.Background(), 24*time.Hour) // shorter than the old deadline
	if err != nil {
		t.Fatal(err)
	}
	var seq []string
	for _, c := range r.calls()[calls:] {
		switch {
		case strings.HasPrefix(c, "machine metadata"):
			seq = append(seq, "meta="+c[strings.LastIndex(c, "=")+1:])
		case strings.HasPrefix(c, "secrets import"):
			seq = append(seq, "secrets")
		}
	}
	want := []string{"meta=" + itoa(old.Unix()), "secrets", "meta=" + itoa(at.Unix())}
	if !equal(seq, want) {
		t.Errorf("order %v, want %v", seq, want)
	}

	t.Setenv("FAKE_FAIL", "machine metadata")
	secrets := r.count("secrets import")
	if _, err := r.f.ExtendKept(context.Background(), 72*time.Hour); err == nil || r.count("secrets import") != secrets {
		t.Errorf("a failed deadline write must stop the extend before the node is told: err=%v", err)
	}
	_ = k
}

// Intent (reviewer finding): a missing local id file must not make the current node a leftover, and a lifecycle
// record that survived the loss of its pointer must keep the kept node it describes.
func TestSweepKeepsWhatLocalRecordsStillClaim(t *testing.T) {
	r := newRig(t)
	ep, err := r.f.Up(context.Background(), testKey)
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(r.fake, "events-"+ep.ID), []byte(strconv.FormatInt(r.now.Add(-90*time.Hour).UnixMilli(), 10)), 0o600)
	r.f.update(func(s *state) { delete(s.IDs, ep.ID) })
	if _, err := r.f.Sweep(context.Background()); err != nil || len(r.destroyed()) != 0 {
		t.Fatalf("the current node was deleted without its id file: %v %v", err, r.destroyed())
	}

	k := newRig(t)
	kept := k.keep()
	k.now = k.now.Add(10 * 24 * time.Hour)
	k.f.update(func(s *state) { s.KeptApp = "" })
	if _, err := k.f.Sweep(context.Background()); err != nil || len(k.destroyed()) != 0 {
		t.Fatalf("%s was deleted although this computer's lifecycle record still names it: %v %v", kept.App, err, k.destroyed())
	}
}

// Intent (reviewer finding): `node keep` on an existing kept node raises the deadline other computers read to the
// cleanup bound before it redeploys the node with a new one, as `node extend` does.
func TestKeepRaisesTheReadableDeadlineBeforeRedeploying(t *testing.T) {
	r := newRig(t)
	r.keep()
	r.f.KeptFor = 336 * time.Hour
	calls := len(r.calls())
	r.keep()
	var seq []string
	for _, c := range r.calls()[calls:] {
		switch {
		case strings.HasPrefix(c, "machine metadata"):
			seq = append(seq, "meta="+c[strings.LastIndex(c, "=")+1:])
		case strings.HasPrefix(c, "deploy"):
			seq = append(seq, "deploy")
		}
	}
	want := itoa(r.now.Add(336 * time.Hour).Unix())
	if !equal(seq, []string{"meta=" + want, "deploy", "meta=" + want}) {
		t.Errorf("order %v, want the new deadline written before and after the deploy", seq)
	}
}

// Intent (reviewer finding): a deadline write that reached no relay machine is an error, never a silent success.
func TestSetDeadlineWithoutARelayMachineIsAnErrorWhenRequired(t *testing.T) {
	r := newRig(t)
	r.tempNode("satmux-kept-lhr-aaaaaa", "", -1)
	if err := r.f.setDeadline(context.Background(), "satmux-kept-lhr-aaaaaa", 5, true); err == nil {
		t.Error("no relay machine, yet the write was reported as done")
	}
	if err := r.f.setDeadline(context.Background(), "satmux-kept-lhr-aaaaaa", 5, false); err != nil {
		t.Errorf("a node still being made has nothing to write: %v", err)
	}
}
