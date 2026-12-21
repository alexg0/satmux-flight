package fly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
)

// DefaultLeftoverAfter is how long every machine of a throwaway node must have been stopped before any
// computer deletes it (fly.leftover_after).
const DefaultLeftoverAfter = 24 * time.Hour

// keptGrace is how long after a kept node's readable deadline any computer waits before deleting it, so the
// computer that made it has had a day to extend it or delete it itself.
const keptGrace = 24 * time.Hour

// deadlineKey is the machine metadata key holding a kept node's deadline as Unix seconds. `node keep` and
// `node extend` write it, so any computer with the Fly login can read the deadline without this computer's
// records.
const deadlineKey = "satmux_expires"

const sweepFile = "sweep-last"

// SweepReport is what one pass of the collector did.
type SweepReport struct {
	At      time.Time
	Deleted []string
	// Left says why a node that looked like a candidate was not deleted, one line each.
	Left []string
}

type sweepRecord struct {
	At int64 `json:"at"`
	// DeletedAt and Deleted are the last pass that deleted anything, kept across later passes that found nothing.
	DeletedAt int64    `json:"deleted_at"`
	Deleted   []string `json:"deleted"`
}

// LastSweep is when the collector last read Fly's app list to completion, and what the last pass that deleted
// anything deleted, and when. ok is false
// when it never has, or the record cannot be read.
func (f *Fly) LastSweep() (at time.Time, deleted []string, deletedAt time.Time, ok bool) {
	var r sweepRecord
	if json.Unmarshal([]byte(f.readFile(sweepFile)), &r) != nil || r.At == 0 {
		return time.Time{}, nil, time.Time{}, false
	}
	if r.DeletedAt != 0 {
		deletedAt = time.Unix(r.DeletedAt, 0)
	}
	return time.Unix(r.At, 0), r.Deleted, deletedAt, true
}

func (f *Fly) leftoverAfter() time.Duration {
	if f.LeftoverAfter > 0 {
		return f.LeftoverAfter
	}
	return DefaultLeftoverAfter
}

// machineRecord is one machine as the collector needs it.
type machineRecord struct {
	ID, Name, State string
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

// machineRecords reads the app's machines. An error means unknown, never "none".
func (f *Fly) machineRecords(ctx context.Context, app string) ([]machineRecord, error) {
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

// tempExpired reports whether every machine has been stopped for longer than the setting at now. A running
// machine, a stopped-since time flyctl cannot give, and an app with no machine at all (nothing says since when
// it has been idle) are all "no", with the reason.
func tempExpired(ms []machineRecord, now time.Time, after time.Duration) (bool, string) {
	if len(ms) == 0 {
		return false, "it has no machine, so nothing says how long it has been idle"
	}
	var latest time.Time
	for _, m := range ms {
		switch {
		case m.State != "stopped":
			return false, fmt.Sprintf("its machine %s is %s", m.Name, orUnknown(m.State))
		case m.StoppedAt.IsZero():
			return false, fmt.Sprintf("flyctl gave no stopped-since time for its machine %s", m.Name)
		}
		if m.StoppedAt.After(latest) {
			latest = m.StoppedAt
		}
	}
	if now.Sub(latest) <= after {
		return false, "its machines stopped " + now.Sub(latest).Round(time.Minute).String() + " ago"
	}
	return true, ""
}

func orUnknown(s string) string {
	if s == "" {
		return "in an unknown state"
	}
	return s
}

// keptDeadline is the latest deadline any machine of the app carries. ok is false when none carries one or any
// carries one that cannot be read: a deadline that is unclear is never guessed.
func keptDeadline(ms []machineRecord) (at time.Time, ok bool) {
	var latest int64
	for _, m := range ms {
		if m.DeadlineBad {
			return time.Time{}, false
		}
		if m.Deadline > latest {
			latest = m.Deadline
		}
	}
	if latest == 0 {
		return time.Time{}, false
	}
	return time.Unix(latest, 0), true
}

// Sweep deletes the nodes nobody is going to use again, whichever computer made them:
//
//   - a throwaway node (satmux-temp-*) that is not this computer's current node, when every machine in it has
//     been stopped for longer than fly.leftover_after;
//   - a kept node a day after the deadline its machines carry (written by `node keep` and `node extend`).
//
// A running machine, a stopped-since time or deadline flyctl cannot give, and a failed app list delete nothing.
// Every deletion is by a name the node patterns allow and the Fly id the list just showed.
func (f *Fly) Sweep(ctx context.Context) (SweepReport, error) {
	rep := SweepReport{At: f.now()}
	unlock, err := f.lock()
	if err != nil {
		return rep, err
	}
	defer unlock()
	rows, err := f.appRows(ctx)
	if err != nil {
		return rep, err
	}
	cur := f.Current()
	rec := f.Kept()
	for _, r := range rows {
		app, id := r[0], r[1]
		switch {
		case NameRE.MatchString(app):
			if id == "" {
				rep.Left = append(rep.Left, app+": Fly gave no id to confirm it, so it is left alone")
				continue
			}
			if app == cur { // by name: an id file that is missing here must not make the current node a leftover
				continue
			}
			if p, _ := f.stamped("create-proposal"); p == app {
				continue // this computer is still settling its own create
			}
			ms, merr := f.machineRecords(ctx, app)
			if merr != nil {
				rep.Left = append(rep.Left, fmt.Sprintf("%s: could not read its machines (%v)", app, lastLine(merr.Error())))
				continue
			}
			if ok, why := tempExpired(ms, rep.At, f.leftoverAfter()); !ok {
				rep.Left = append(rep.Left, app+": "+why)
				continue
			}
			if err := f.destroyApp(ctx, app, id, true); err != nil {
				rep.Left = append(rep.Left, fmt.Sprintf("%s: not deleted (%v)", app, lastLine(err.Error())))
				continue
			}
			rep.Deleted = append(rep.Deleted, app)
		case KeptNameRE.MatchString(app):
			if why := f.sweepKept(ctx, app, id, rec, rep.At); why == "" {
				rep.Deleted = append(rep.Deleted, app)
			} else {
				rep.Left = append(rep.Left, app+": "+why)
			}
		}
	}
	out := sweepRecord{At: rep.At.Unix(), DeletedAt: rep.At.Unix(), Deleted: rep.Deleted}
	if len(rep.Deleted) == 0 {
		out.DeletedAt = 0
		if _, prevApps, prev, ok := f.LastSweep(); ok && !prev.IsZero() {
			out.Deleted, out.DeletedAt = prevApps, prev.Unix()
		}
	}
	b, _ := json.Marshal(out)
	if err := f.writeFile(sweepFile, string(b)); err != nil {
		f.logf("could not record that the leftover collector ran: %v", err)
	}
	return rep, nil
}

// sweepKept deletes one kept node when its deadline and a day have passed. It returns "" when it deleted the
// node and otherwise why it did not.
func (f *Fly) sweepKept(ctx context.Context, app, id string, rec *KeptInfo, now time.Time) string {
	if id == "" {
		return "Fly gave no id to confirm it, so it is left alone"
	}
	ms, err := f.machineRecords(ctx, app)
	if err != nil {
		return "could not read its machines (" + lastLine(err.Error()) + ")"
	}
	at, ok := keptDeadline(ms)
	if !ok {
		return "no readable deadline on it, so it is listed and never deleted by another computer (`satmux-flight node drop` deletes it)"
	}
	rows := [][2]string{{app, id}}
	switch {
	case rec != nil && rec.App == app:
		if f.idUnreadable(rows, app) || !f.sameApp(rows, app) {
			return "this computer's record of it has no id that matches Fly's, so it is left alone"
		}
		if rec.Damaged != nil {
			return "this computer's lifecycle record of it cannot be read, so it is left alone"
		}
		if rec.DeleteAt.After(at) {
			at = rec.DeleteAt // a deadline this computer sent but that no machine shows yet
		}
	case rec == nil:
		// The pointer may be lost while the lifecycle record, the only note of a deadline not yet on the node,
		// survives: nothing is deleted on a name while the record is unreadable or names this app.
		if l, err := f.readLifecycle(); !errors.Is(err, os.ErrNotExist) && (err != nil || l.App == app) {
			return "this computer has a lifecycle record for it but no pointer (`satmux-flight node keep` restores it), so it is left alone"
		}
	}
	if now.Before(at.Add(keptGrace)) {
		return "its deadline is " + at.Format("2006-01-02 15:04 MST") + "; it is deleted a day after"
	}
	list, err := f.appRows(ctx)
	if err != nil {
		return "the app list failed, so it was not deleted"
	}
	found := false
	for _, r := range list {
		found = found || (r[0] == app && r[1] == id)
	}
	if !found {
		return "it is not the app that was just listed, so it was not deleted"
	}
	if r := f.run(ctx, quick, "", "apps", "destroy", app, "--yes"); r.err != nil {
		return "not deleted (" + lastLine(f.fail("fly apps destroy", r).Error()) + ")"
	}
	f.logf("deleted %s, a day past its deadline", app)
	if rec != nil && rec.App == app && f.readFile("id-"+app) == id {
		if err := f.forgetKept(app); err != nil {
			f.logf("deleted %s, but this computer could not clear its record: %v (`satmux-flight node drop --forget` clears it)", app, err)
		}
	}
	return ""
}

// setDeadline writes the deadline to every relay machine of app. It is the only copy another computer can
// read, so a machine that cannot take it is an error for the caller to weigh. With required, an app with no
// relay machine to write to is an error too; without it (a node still being made) that is nothing to do.
func (f *Fly) setDeadline(ctx context.Context, app string, at int64, required bool) error {
	ms, err := f.machineRecords(ctx, app)
	if err != nil {
		return err
	}
	written := 0
	for _, m := range ms {
		if m.Name == PhoneMachineName {
			continue
		}
		if m.ID == "" {
			return backend.Errf(backend.ExitBackend, "", "fly machine list: the relay machine of %s has no id, so its deadline cannot be written", app)
		}
		if r := f.run(ctx, quick, "", "machine", "metadata", "set", m.ID, "-a", app, deadlineKey+"="+strconv.FormatInt(at, 10)); r.err != nil {
			return f.fail("fly machine metadata set", r)
		}
		written++
	}
	if required && written == 0 {
		return backend.Errf(backend.ExitBackend, "", "%s has no relay machine to carry its deadline", app)
	}
	return nil
}

// raiseDeadline writes the cleanup bound (the later of the old and the proposed deadline) before the node is
// told anything, so the deadline other computers read never falls below one the node may still hold.
func (f *Fly) raiseDeadline(ctx context.Context, app string, required bool) error {
	l, ok, err := f.lifecycleOf(app)
	if err != nil || !ok {
		return fmt.Errorf("the lifecycle record of %s cannot be read: %v", app, err)
	}
	return f.setDeadline(ctx, app, l.Cleanup, required)
}

// publishDeadline writes the deadline the node confirmed holding. A failure only means another computer cannot
// read the deadline yet, which keeps the node from being deleted by it: it is said, not fatal.
func (f *Fly) publishDeadline(ctx context.Context, app string) {
	l, ok, err := f.lifecycleOf(app)
	if err != nil || !ok || l.Serving == 0 {
		return
	}
	if err := f.setDeadline(ctx, app, l.Serving, true); err != nil {
		f.logf("could not write %s's deadline where other computers can read it, so only this computer deletes it at its expiry (run `satmux-flight node keep` again to retry): %v", app, lastLine(err.Error()))
	}
}

// SweepSummary says in one line when the collector last ran and what it last deleted.
func (f *Fly) SweepSummary() string {
	at, deleted, deletedAt, ok := f.LastSweep()
	if !ok {
		return "the leftover collector has not run yet"
	}
	s := "the leftover collector last ran " + at.Format("2006-01-02 15:04")
	if len(deleted) == 0 || deletedAt.IsZero() {
		return s + " and has deleted nothing so far"
	}
	return s + "; it last deleted " + strings.Join(deleted, ", ") + " at " + deletedAt.Format("2006-01-02 15:04")
}
