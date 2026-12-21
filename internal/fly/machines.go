package fly

import (
	"context"
	"strconv"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
)

// machineRecord is one machine of an app as `fly machine list --json` gives it. Every reader of that list uses
// listMachines, so a field is parsed in one place.
type machineRecord struct {
	ID, Name, State string
	// Image is the machine's configured image; "" when the list shows none, which is an unknown, never a match.
	Image string
	// StoppedAt is when the machine stopped; zero when its state is not stopped or flyctl gave no usable time.
	StoppedAt time.Time
	// Deadline is the machine's kept-node deadline in Unix seconds; DeadlineBad is set when the key is there
	// but is not a positive number.
	Deadline    int64
	DeadlineBad bool
}

// stoppedAt reads when a stopped machine stopped: the time of its newest event, which must itself be the exit
// event (type exit or status stopped). Any other newest event (a start, a restart, a launch) means the state and the history disagree, and the
// time is then unknown rather than guessed.
func stoppedAt(m map[string]any) time.Time {
	evs, _ := m["events"].([]any)
	var newest map[string]any
	var newestAt float64
	for _, e := range evs {
		em, ok := e.(map[string]any)
		if !ok {
			return time.Time{}
		}
		em = lower(em)
		ts, ok := em["timestamp"].(float64)
		if !ok || ts <= 0 {
			return time.Time{}
		}
		if newest == nil || ts > newestAt {
			newest, newestAt = em, ts
		}
	}
	if newest == nil || (str(newest, "type") != "exit" && str(newest, "status") != "stopped") {
		return time.Time{}
	}
	if newestAt > 1e11 { // milliseconds; seconds would be a date before 1973 in this unit
		return time.UnixMilli(int64(newestAt))
	}
	return time.Unix(int64(newestAt), 0)
}

// listMachines reads the app's machines. An error means unknown, never "none".
func (f *Fly) listMachines(ctx context.Context, app string) ([]machineRecord, error) {
	l, err := f.jsonList(ctx, "fly machine list", "machine", "list", "-a", app, "--json")
	if err != nil {
		return nil, err
	}
	var out []machineRecord
	for _, m := range l {
		r := machineRecord{ID: str(m, "id"), Name: str(m, "name"), State: str(m, "state")}
		if r.State == "stopped" {
			r.StoppedAt = stoppedAt(m)
		}
		if cfg, ok := m["config"].(map[string]any); ok {
			r.Image, _ = cfg["image"].(string)
			if md, ok := cfg["metadata"].(map[string]any); ok {
				if v, present := md[deadlineKey]; present {
					s, _ := v.(string)
					if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
						r.Deadline = n
					} else {
						r.DeadlineBad = true
					}
				}
			}
		}
		out = append(out, r)
	}
	return out, nil
}

// relayMachines is listMachines without the phone machine, which is not the relay: it must not make a
// relay-less app look healthy. A relay machine with no state makes the list untrustworthy.
func (f *Fly) relayMachines(ctx context.Context, app string) ([]machineRecord, error) {
	all, err := f.listMachines(ctx, app)
	if err != nil {
		return nil, err
	}
	var out []machineRecord
	for _, m := range all {
		if m.Name == PhoneMachineName {
			continue
		}
		if m.State == "" {
			return nil, backend.Errf(backend.ExitBackend, "", "fly machine list: a machine has no state, so the list cannot be trusted")
		}
		out = append(out, m)
	}
	return out, nil
}

// machineStates is the states of the app's relay machines.
func (f *Fly) machineStates(ctx context.Context, app string) ([]string, error) {
	ms, err := f.relayMachines(ctx, app)
	if err != nil {
		return nil, err
	}
	var st []string
	for _, m := range ms {
		st = append(st, m.State)
	}
	return st, nil
}

// relayImage is the image of the first relay machine that lists one, "" when none does.
func relayImage(ms []machineRecord) string {
	for _, m := range ms {
		if m.Image != "" {
			return m.Image
		}
	}
	return ""
}

// phoneMachine reads the app's machine list for the phone machine. An error means unknown, never absent.
func (f *Fly) phoneMachine(ctx context.Context, app string) (*machineRecord, error) {
	all, err := f.listMachines(ctx, app)
	if err != nil {
		return nil, err
	}
	for _, m := range all {
		if m.Name != PhoneMachineName {
			continue
		}
		if m.ID == "" || m.State == "" {
			return nil, backend.Errf(backend.ExitBackend, "", "fly machine list: the phone machine has no id or state, so the list cannot be trusted")
		}
		return &m, nil
	}
	return nil, nil
}
