package fly

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// legacyFixture is the loose state files of version 0.1.2, written by that version's own code for a computer
// holding a kept node and a temp node.
func legacyFixture(t *testing.T, r *rig) {
	t.Helper()
	if err := os.CopyFS(r.f.dir(), os.DirFS("testdata/legacy-state")); err != nil {
		t.Fatal(err)
	}
}

// Intent (task goal): state moves from loose files to one state.json by a one-time migration that loses
// nothing: every record of the 0.1.2 files reads the same before and after, and the old files are gone.
func TestLegacyFilesMigrateIntoStateJSON(t *testing.T) {
	r := newRig(t)
	legacyFixture(t, r)
	const kept, temp = "satmux-kept-lhr-f3eaa7", "satmux-temp-lhr-242477"
	want := state{
		Current: temp,
		Owned:   []string{kept, temp},
		IDs:     map[string]string{kept: "id-" + kept, temp: "id-" + temp},
		Keys:    map[string]string{kept: "01c1e3424bd8c21d", temp: "dec1cc9c60b3e4aa"},
		Allocs: map[string]stamp{
			kept: {Name: "id-" + kept, At: 1800000000},
			temp: {Name: "id-" + temp, At: 1800000000},
		},
		CreateProposal: &stamp{Name: "satmux-temp-sin-0a1b2c", At: 1800000000},
		KeptProposal:   &stamp{Name: "satmux-kept-sin-aaaaaa", At: 1800000000},
		Destroy:        &destroy{At: 1800003600, App: temp},
		KeptApp:        kept,
		KeptHost:       "203.0.113.89",
		KeptKey:        "client-key-encoded",
		Lifecycle:      json.RawMessage(`{"app":"` + kept + `","id":"id-` + kept + `","maker":true,"serving":1800604800,"cleanup":1800604800,"target":0}`),
		Phone:          "9080e1d1a2b3c4",
		Sweep:          &sweepRecord{At: 1799990000, DeletedAt: 1799900000, Deleted: []string{"satmux-temp-ams-ffffff"}},
	}
	// Before any write the loose files are read as they are.
	if got, err := r.f.load(); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("legacy read: %v\n got %+v\nwant %+v", err, got, want)
	}
	if k := r.f.Kept(); k == nil || k.App != kept || k.Host != "203.0.113.89" || !k.Maker {
		t.Fatalf("kept node from legacy files: %+v", k)
	}
	if err := r.f.update(func(*state) {}); err != nil {
		t.Fatal(err)
	}
	got, err := r.f.load()
	var compact bytes.Buffer // the file is indented, which does not change the record
	if err == nil && json.Compact(&compact, got.Lifecycle) == nil {
		got.Lifecycle = compact.Bytes()
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("state.json after migration: %v\n got %+v\nwant %+v", err, got, want)
	}
	left, _ := filepath.Glob(filepath.Join(r.f.dir(), "*"))
	for _, p := range left {
		if n := filepath.Base(p); n != stateFile {
			t.Errorf("legacy file %s survived the migration", n)
		}
	}
}

// Intent (task goal): a state.json that cannot be read is never replaced by an empty one, because it may
// be the only record of a node that bills.
func TestDamagedStateIsNeverOverwritten(t *testing.T) {
	r := newRig(t)
	os.MkdirAll(r.f.dir(), 0o700)
	path := filepath.Join(r.f.dir(), stateFile)
	os.WriteFile(path, []byte("{not json"), 0o600)
	if err := r.f.update(func(s *state) { s.Current = "satmux-temp-lax-abcdef" }); err == nil {
		t.Error("a damaged state was replaced")
	}
	if b, _ := os.ReadFile(path); string(b) != "{not json" {
		t.Errorf("the damaged file changed: %q", b)
	}
	if _, err := r.f.Up(context.Background(), testKey); err == nil || r.count("apps create") != 0 {
		t.Errorf("up made an app over a state it could not read: %v", err)
	}
}

// flyctl's machine list as a node that has run for a while shows it: a relay machine with its kept deadline, an
// exit event and an image, and the phone machine beside it.
const machineListJSON = `[
 {"ID":"148e21d9a3d1e8","Name":"relay","State":"stopped","Config":{"image":"ghcr.io/alexg0/satmux-flight:v0.1.2","metadata":{"satmux_expires":"1800604800"}},
  "Events":[{"Type":"start","Timestamp":1799990000000},{"Type":"exit","Timestamp":1799999000000}]},
 {"id":"9080e1d1a2b3c4","name":"satmux-phone","state":"stopped","config":{"image":"ghcr.io/sagernet/sing-box:v1.12.0"}}
]`

func machineListRig(t *testing.T, out string) *rig {
	t.Helper()
	r := newRig(t)
	script := filepath.Join(t.TempDir(), "flyctl")
	os.WriteFile(script, []byte("#!/bin/sh\ncat <<'EOF'\n"+out+"\nEOF\n"), 0o700)
	r.f.Bin = script
	return r
}

// Intent (task goal): every reader of `fly machine list` gets the same typed machine, so the phone
// machine is never taken for the relay and no field is parsed twice.
func TestListMachinesReadsEveryFieldOnce(t *testing.T) {
	r := machineListRig(t, machineListJSON)
	ctx := context.Background()
	all, err := r.f.listMachines(ctx, "satmux-kept-lhr-f3eaa7")
	want := []machineRecord{
		{ID: "148e21d9a3d1e8", Name: "relay", State: "stopped", Image: "ghcr.io/alexg0/satmux-flight:v0.1.2", StoppedAt: time.UnixMilli(1799999000000), Deadline: 1800604800},
		{ID: "9080e1d1a2b3c4", Name: PhoneMachineName, State: "stopped", Image: "ghcr.io/sagernet/sing-box:v1.12.0", StoppedAt: time.Time{}},
	}
	if err != nil || !reflect.DeepEqual(all, want) {
		t.Fatalf("listMachines: %v\n got %+v\nwant %+v", err, all, want)
	}
	relay, err := r.f.relayMachines(ctx, "a")
	if err != nil || len(relay) != 1 || relay[0].ID != "148e21d9a3d1e8" || relayImage(relay) != "ghcr.io/alexg0/satmux-flight:v0.1.2" {
		t.Errorf("relayMachines: %+v %v", relay, err)
	}
	if st, err := r.f.machineStates(ctx, "a"); err != nil || !reflect.DeepEqual(st, []string{"stopped"}) {
		t.Errorf("machineStates: %v %v", st, err)
	}
	if pm, err := r.f.phoneMachine(ctx, "a"); err != nil || pm == nil || pm.ID != "9080e1d1a2b3c4" || pm.Image != "ghcr.io/sagernet/sing-box:v1.12.0" {
		t.Errorf("phoneMachine: %+v %v", pm, err)
	}
}

// Intent (task goal): a list that cannot be trusted is an error for the readers that need it, never an
// empty answer: a relay machine without a state, or a phone machine without an id.
func TestListMachinesRefusesAnUntrustworthyList(t *testing.T) {
	ctx := context.Background()
	r := machineListRig(t, `[{"id":"m1","name":"relay"}]`)
	if _, err := r.f.relayMachines(ctx, "a"); err == nil {
		t.Error("a relay machine with no state was accepted")
	}
	r = machineListRig(t, `[{"name":"satmux-phone","state":"started"}]`)
	if _, err := r.f.phoneMachine(ctx, "a"); err == nil {
		t.Error("a phone machine with no id was accepted")
	}
	r = machineListRig(t, `null`)
	if ms, err := r.f.relayMachines(ctx, "a"); err != nil || len(ms) != 0 {
		t.Errorf("an app with no machines: %+v %v", ms, err)
	}
}
