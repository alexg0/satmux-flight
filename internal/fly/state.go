package fly

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

const stateFile = "state.json"

// stamp is a name with the time it was recorded, for a create or address request that Fly's list may not show
// yet.
type stamp struct {
	Name string `json:"name"`
	At   int64  `json:"at"`
}

func (s *stamp) name() string {
	if s == nil {
		return ""
	}
	return s.Name
}

// state is everything this computer remembers about its Fly nodes. It lives in one file that is replaced
// whole, so no failure leaves one part of it ahead of another.
type state struct {
	// Current is the temp node this computer made.
	Current string `json:"current,omitempty"`
	// Owned journals every app this tool made, so a name never stays "ours" after the app is gone.
	Owned []string `json:"owned,omitempty"`
	// IDs is Fly's id for each app of ours; later deletes act only on the app that still has it.
	IDs map[string]string `json:"ids,omitempty"`
	// Keys is the identity of the relay key each app was set up with.
	Keys map[string]string `json:"keys,omitempty"`
	// Allocs holds a pending IPv4 request per app, stamped with that app's id.
	Allocs map[string]stamp `json:"allocs,omitempty"`
	// CreateProposal and KeptProposal are creates that Fly's list has not confirmed. The kept one is separate so
	// an interrupted kept create never holds the temp lifecycle.
	CreateProposal *stamp `json:"create_proposal,omitempty"`
	KeptProposal   *stamp `json:"kept_proposal,omitempty"`
	// Destroy is the scheduled delete of a temp node.
	Destroy *destroy `json:"destroy,omitempty"`
	// KeptApp is the pointer to the kept node, KeptHost its address, and KeptKey the client-only key a computer
	// that imported the node holds.
	KeptApp  string `json:"kept_app,omitempty"`
	KeptHost string `json:"kept_host,omitempty"`
	KeptKey  string `json:"kept_key,omitempty"`
	// Lifecycle stays raw so a record that cannot be parsed is reported as damaged, never as absent.
	Lifecycle json.RawMessage `json:"lifecycle,omitempty"`
	// Phone is the id of the phone machine this computer set up.
	Phone string       `json:"phone,omitempty"`
	Sweep *sweepRecord `json:"sweep,omitempty"`
}

type destroy struct {
	At  int64  `json:"at"`
	App string `json:"app"`
}

// load reads the state. A file that cannot be parsed is an error, never an empty state, so no writer replaces
// it. Without state.json the loose files of earlier versions are read instead (see legacyState).
func (f *Fly) load() (state, error) {
	b, err := os.ReadFile(filepath.Join(f.dir(), stateFile))
	if errors.Is(err, os.ErrNotExist) {
		return f.legacyState(), nil
	}
	var s state
	if err == nil {
		if err = json.Unmarshal(b, &s); err != nil {
			err = fmt.Errorf("%s is damaged: %w", filepath.Join(f.dir(), stateFile), err)
		}
	}
	return s, err
}

// st is load for readers: whatever cannot be read is absent, and the next update refuses to overwrite it.
func (f *Fly) st() state {
	s, _ := f.load()
	return s
}

// update applies fn to the state and replaces the file in one rename. The caller holds the lock.
func (f *Fly) update(fn func(*state)) error {
	s, err := f.load()
	if err != nil {
		return err
	}
	fn(&s)
	b, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(f.dir(), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(f.dir(), ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(append(b, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(f.dir(), stateFile)); err != nil {
		return err
	}
	removeLegacy(f.dir())
	return nil
}

func (f *Fly) idOf(app string) string  { return f.st().IDs[app] }
func (f *Fly) keyOf(app string) string { return f.st().Keys[app] }

// Current is the app recorded as this machine's node, or "".
func (f *Fly) Current() string { return f.st().Current }

func (f *Fly) owned(app string) bool { return slices.Contains(f.st().Owned, app) }

func (s *state) own(app string) {
	if !slices.Contains(s.Owned, app) {
		s.Owned = append(s.Owned, app)
	}
}

func (s *state) disown(app string) {
	var keep []string
	for _, o := range s.Owned {
		if o != app {
			keep = append(keep, o)
		}
	}
	s.Owned = keep
}

// put sets m[k], making the map first.
func put[V any](m *map[string]V, k string, v V) {
	if *m == nil {
		*m = map[string]V{}
	}
	(*m)[k] = v
}

// forgetApp drops what is recorded about a deleted app: its id, key, pending address request, ownership and
// the current pointer. The kept pointer and the kept node's own records are cleared by forgetKept.
func (s *state) forgetApp(app string) {
	if s.Current == app {
		s.Current = ""
	}
	delete(s.Keys, app)
	delete(s.IDs, app)
	delete(s.Allocs, app)
	s.disown(app)
}

// pending returns the scheduled delete: when and which app.
func (f *Fly) pending() (time.Time, string, bool) {
	d := f.st().Destroy
	if d == nil || d.App == "" {
		return time.Time{}, "", false
	}
	return time.Unix(d.At, 0), d.App, true
}

func (f *Fly) stampNow(name string) stamp { return stamp{Name: name, At: f.now().Unix()} }

// legacyFiles are the loose state files of versions before state.json, other than the per-app ones.
var legacyFiles = []string{"current-app", "owned-apps", "create-proposal", "kept-create-proposal", "destroy-at",
	"kept-app", "kept-endpoint", "kept-key", "kept-lifecycle", "phone-machine", "sweep-last"}

var legacyAppPrefixes = []string{"id-", "key-", "alloc-pending-"}

// legacyState reads the loose files of earlier versions. Reading never writes: the first update writes
// state.json and then removes them, and a stop in between leaves files that state.json already outranks.
func (f *Fly) legacyState() state {
	var s state
	read := func(name string) string {
		b, _ := os.ReadFile(filepath.Join(f.dir(), name))
		return strings.TrimSpace(string(b))
	}
	stamped := func(name string) *stamp {
		fs := strings.Fields(read(name))
		if len(fs) != 2 {
			return nil
		}
		n, err := strconv.ParseInt(fs[1], 10, 64)
		if err != nil {
			return nil
		}
		return &stamp{Name: fs[0], At: n}
	}
	s.Current = read("current-app")
	for _, l := range strings.Split(read("owned-apps"), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			s.own(l)
		}
	}
	s.CreateProposal = stamped("create-proposal")
	s.KeptProposal = stamped("kept-create-proposal")
	if fs := strings.Fields(read("destroy-at")); len(fs) == 2 {
		if n, err := strconv.ParseInt(fs[0], 10, 64); err == nil {
			s.Destroy = &destroy{At: n, App: fs[1]}
		}
	}
	s.KeptApp = read("kept-app")
	if fs := strings.Fields(read("kept-endpoint")); len(fs) == 2 {
		s.KeptHost = fs[0]
	}
	s.KeptKey = read("kept-key")
	if raw := read("kept-lifecycle"); raw != "" {
		if json.Valid([]byte(raw)) {
			s.Lifecycle = json.RawMessage(raw)
		} else {
			s.Lifecycle, _ = json.Marshal(raw) // a string, which no lifecycle parses from: still damaged
		}
	}
	s.Phone = read("phone-machine")
	var sw sweepRecord
	if json.Unmarshal([]byte(read("sweep-last")), &sw) == nil && sw.At != 0 {
		s.Sweep = &sw
	}
	for _, p := range legacyAppPrefixes {
		ms, _ := filepath.Glob(filepath.Join(f.dir(), p+"*"))
		for _, m := range ms {
			name := filepath.Base(m)
			app := strings.TrimPrefix(name, p)
			switch p {
			case "id-":
				if v := read(name); v != "" {
					put(&s.IDs, app, v)
				}
			case "key-":
				if v := read(name); v != "" {
					put(&s.Keys, app, v)
				}
			case "alloc-pending-":
				if st := stamped(name); st != nil {
					put(&s.Allocs, app, *st)
				}
			}
		}
	}
	return s
}

func removeLegacy(dir string) {
	for _, n := range legacyFiles {
		_ = os.Remove(filepath.Join(dir, n))
	}
	for _, p := range legacyAppPrefixes {
		ms, _ := filepath.Glob(filepath.Join(dir, p+"*"))
		for _, m := range ms {
			_ = os.Remove(m)
		}
	}
}
