package fly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/keys"
)

// keyID is the record of which relay key an app was set up with. A kept node is identified by the certificate
// and token a client checks, so a computer that holds only the client part of the key matches the same node as
// the one that holds the whole key; a temporary node keeps the hash of the whole key.
func (f *Fly) keyID(app, key string) string {
	if KeptNameRE.MatchString(app) {
		if k, err := keys.Decode(key); err == nil {
			return k.Identity()
		}
	}
	return keyHash(key)
}

// KeptNameRE is the name of the one long-lived node `node keep` makes. It never matches NameRE, so every
// delete path that works from NameRE (off, the delayed delete, the reaper, `nodes --delete`) skips it.
var KeptNameRE = regexp.MustCompile(`^satmux-kept-[a-z]{3}-[0-9a-f]{6}$`)

// KeptIdleCost is what a kept node costs while its machine is stopped: a dedicated IPv4 address (about $2)
// plus the stopped machine's root filesystem.
const KeptIdleCost = "about $2.30 a month idle: $2 for the IPv4 address plus stopped storage"

// keptMemoryMB is fixed: the kept node is one shared-cpu-1x machine with 256 MB whatever fly.memory_mb says.
const keptMemoryMB = 256

// keptPort is the kept node's relay port. It is fixed, whatever the temp-node `port` setting says, so the
// address a bundle advertises is always the one the machine listens on.
const keptPort = 8443

// keptProposal records an unconfirmed kept create. It is a file of its own so that an interrupted `node keep`
// never holds the temporary nodes' create, delete or cleanup.
const keptProposal = "kept-create-proposal"

func (f *Fly) portFor(app string) int {
	if KeptNameRE.MatchString(app) {
		return keptPort
	}
	return f.Port
}

func (f *Fly) memoryFor(app string) int {
	if KeptNameRE.MatchString(app) {
		return keptMemoryMB
	}
	return f.MemoryMB
}

// KeptInfo is the kept node this computer has recorded.
type KeptInfo struct {
	App  string
	Host string // IPv4 address; empty until the node has been provisioned
	Port int
	// Expires is the deadline the node is confirmed to hold: the time its relay stops serving. It is what `up`,
	// `doctor`, `nodes` and an exported bundle show. Zero when none is confirmed yet.
	Expires time.Time
	// DeleteAt is the earliest time the computer that made the node may delete it: the latest deadline the node
	// may still hold, which differs from Expires only while an update to the deadline is unconfirmed.
	DeleteAt time.Time
	// Maker is true on the computer that made the node. Only it deletes the node at expiry or extends it.
	Maker bool
	// Damaged is set when the lifecycle record exists but cannot be trusted (unreadable, damaged, or naming
	// another app or Fly id): the deadlines and who may delete the node are then unknown, so nothing uses,
	// exports, changes or deletes the node on its word until the person repairs or forgets the record.
	Damaged error
	// Unconfirmed is set when the record is sound but the node was never confirmed to hold a deadline (the first
	// provisioning was interrupted or its deadline could not be saved). Its relay may stop serving at a time no
	// record here confirms, so it is treated like an unknown expiry for reuse, export and diagnostics, while the
	// cleanup bound stays armed and `node keep` finishes the update.
	Unconfirmed bool
}

// errUnconfirmed explains an Unconfirmed node.
var errUnconfirmed = errors.New("the node was never confirmed to hold a deadline; run `satmux-flight node keep` on the computer that made it to finish setting it")

// ExpiryUnknown is non-nil when no confirmed expiry is known for the node, so nothing may reuse, export or
// contact it as though it had none.
func (k KeptInfo) ExpiryUnknown() error {
	if k.Damaged != nil {
		return k.Damaged
	}
	if k.Unconfirmed {
		return errUnconfirmed
	}
	return nil
}

// Expired reports whether the node is past its expiry at now.
func (k KeptInfo) Expired(now time.Time) bool { return !k.Expires.IsZero() && !now.Before(k.Expires) }

// lifecycle is the one record of a kept node's deadlines and of who may delete it. It names the app and the Fly
// id it was made with, so a record is never read for a different app that later takes the name, and it is
// replaced as a whole, so no failure leaves one part of it ahead of another.
type lifecycle struct {
	App   string `json:"app"`
	ID    string `json:"id"`
	Maker bool   `json:"maker"`
	// Serving is the deadline the node is confirmed to hold; 0 until the node has been told one.
	Serving int64 `json:"serving"`
	// Cleanup is the latest deadline the node may hold: an update that is not confirmed may or may not have
	// reached it, so deletion never happens before the later of the old and the proposed deadline.
	Cleanup int64 `json:"cleanup"`
	// Target is the deadline being applied to the node; 0 when nothing is waiting for confirmation.
	Target int64 `json:"target"`
}

const lifecycleFile = "kept-lifecycle"

// errNoLifecycle marks a recorded kept node with no lifecycle record at all: its deadline and who may delete it
// are unknown, which is not the same as having none.
var errNoLifecycle = errors.New("there is no lifecycle record for it")

// readLifecycle reads the stored record as it is. A missing file is os.ErrNotExist; a file that cannot be read
// or parsed is any other error, which no caller may treat as "no record": the record may be the only thing
// that schedules the deletion of a node that bills.
func (f *Fly) readLifecycle() (lifecycle, error) {
	b, err := os.ReadFile(filepath.Join(f.dir(), lifecycleFile))
	if err != nil {
		return lifecycle{}, err
	}
	var l lifecycle
	if err := json.Unmarshal(b, &l); err != nil {
		return lifecycle{}, fmt.Errorf("the lifecycle record %s is damaged: %w", lifecycleFile, err)
	}
	return l, nil
}

// lifecycleOf reads the record for the recorded kept app. It reports false, with no error, when there is no
// record, and an error when one exists that cannot be read or is not the one for the app and id now recorded.
func (f *Fly) lifecycleOf(app string) (lifecycle, bool, error) {
	l, err := f.readLifecycle()
	if errors.Is(err, os.ErrNotExist) {
		return lifecycle{}, false, nil
	}
	if err != nil {
		return lifecycle{}, false, err
	}
	id := f.readFile("id-" + app)
	if l.App != app || l.ID != id || id == "" {
		return lifecycle{}, false, fmt.Errorf("the lifecycle record %s names %q (id %q), not the %s (id %q) recorded here", lifecycleFile, l.App, l.ID, app, id)
	}
	return l, true, nil
}

// saveLifecycle replaces the record in one rename.
func (f *Fly) saveLifecycle(l lifecycle) error {
	b, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(f.dir(), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(f.dir(), ".lifecycle-*")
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
	return os.Rename(tmp.Name(), filepath.Join(f.dir(), lifecycleFile))
}

// Kept returns the recorded kept node, or nil. The name is checked on every read, so a damaged or edited
// record never names an app the kept rules do not allow.
func (f *Fly) Kept() *KeptInfo {
	app := f.readFile("kept-app")
	if !KeptNameRE.MatchString(app) {
		return nil
	}
	k := &KeptInfo{App: app}
	if fs := strings.Fields(f.readFile("kept-endpoint")); len(fs) == 2 {
		k.Host = fs[0]
	}
	k.Port = keptPort
	l, ok, lerr := f.lifecycleOf(app)
	k.Damaged = lerr
	if !ok && lerr == nil {
		k.Damaged = errNoLifecycle
	}
	if ok {
		k.Maker = l.Maker
		if l.Serving > 0 {
			k.Expires = time.Unix(l.Serving, 0)
		} else {
			k.Unconfirmed = true
		}
		if l.Cleanup > 0 {
			k.DeleteAt = time.Unix(l.Cleanup, 0)
		}
	}
	return k
}

// recordRepairHint says how to repair a lifecycle record this computer cannot use. `node drop --forget` finds
// its target through the kept-app pointer, so it is offered only while that pointer exists; without it nothing
// verified names the app, and nothing here clears the record on an unverified name.
func (f *Fly) recordRepairHint() string {
	if f.Kept() != nil {
		return "repair the file, or run `satmux-flight node drop --forget` to forget this computer's record"
	}
	return "repair " + filepath.Join(f.dir(), lifecycleFile) + " so it names the kept node's app and Fly id, then run again; if that app is no longer wanted, delete it in the Fly dashboard first, because nothing here can verify and remove it"
}

// idConflictHint says what to do when a bundle is for another Fly app than the one recorded here under the same
// name. Editing the lifecycle file cannot clear it, and nothing is deleted or rewritten on a name alone.
func (f *Fly) idConflictHint() string {
	if f.Kept() != nil {
		return "if the earlier app is gone, run `satmux-flight node drop --forget`, then import again"
	}
	return "import a bundle exported for the app recorded here, or recover this computer's original record; if that earlier app is gone, confirm it on Fly before clearing this computer's records, because a list that does not show it may only be hiding it"
}

// restorePointer writes the kept-app pointer back from a surviving lifecycle record, so every check that works
// from the pointer (keep, the deleting process) applies to the node the record describes, visible on Fly or not.
// It does nothing while a pointer exists or when there is no record, and refuses a record that names an app the
// kept rules do not allow, so nothing is made or deleted over it.
func (f *Fly) restorePointer() (restored bool, err error) {
	if f.Kept() != nil {
		return false, nil
	}
	l, err := f.readLifecycle()
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !KeptNameRE.MatchString(l.App) {
		return false, fmt.Errorf("the lifecycle record %s names %q, which is not a kept node's name", lifecycleFile, l.App)
	}
	if err := f.writeFile("kept-app", l.App); err != nil {
		return false, err
	}
	return true, nil
}

// proposeDeadline records the deadline about to be told to the node. The cleanup bound is raised to it before
// the node hears anything and is never lowered here, so however many updates fail or are interrupted, deletion
// never comes before a deadline the node may hold.
func (f *Fly) proposeDeadline(app string, at int64) error {
	l, ok, err := f.lifecycleOf(app)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("no lifecycle record for " + app)
	}
	l.Target = at
	if at > l.Cleanup {
		l.Cleanup = at
	}
	return f.saveLifecycle(l)
}

// commitDeadline records that the node was told its target: it is now the one deadline the node holds.
func (f *Fly) commitDeadline(app string) error {
	l, ok, err := f.lifecycleOf(app)
	if err != nil {
		return err
	}
	if !ok {
		if f.readFile("id-"+app) == "" {
			return nil
		}
		return errors.New("no lifecycle record for " + app)
	}
	if l.Target == 0 {
		return nil
	}
	l.Serving, l.Cleanup, l.Target = l.Target, l.Target, 0
	return f.saveLifecycle(l)
}

func (f *Fly) writeKeptEndpoint(host string, port int) error {
	return f.writeFile("kept-endpoint", fmt.Sprintf("%s %d", host, port))
}

// KeptClientKeyFile is the file holding the client part of a kept node's relay key on a computer that imported
// the node. Its own relay key file is never touched by an import.
func KeptClientKeyFile(stateDir string) string { return filepath.Join(stateDir, "fly", "kept-key") }

// KeptClientKey is the client-only key this computer imported for the kept node, or "" when it has none.
func (f *Fly) KeptClientKey() string { return f.readFile("kept-key") }

// forgetKept removes every local record of the kept app. It touches nothing on Fly. It returns every record
// that could not be removed, so a caller never reports a clean forget over a pointer that is still there; run
// again, it removes what is left.
func (f *Fly) forgetKept(app string) error {
	var errs []error
	rm := func(n string) {
		if err := os.Remove(filepath.Join(f.dir(), n)); err != nil && !errors.Is(err, os.ErrNotExist) {
			errs = append(errs, err)
		}
	}
	// The pointer and the Fly id go last: while either remains, the same command finds the record and can run
	// again, and no record about a removed node is left behind a missing pointer.
	for _, n := range []string{lifecycleFile, "kept-key", "kept-endpoint", phoneRecord, "key-" + app, f.allocFile(app)} {
		rm(n)
	}
	if _, pend, ok := f.pending(); ok && pend == app {
		rm("destroy-at")
	}
	if err := f.disownErr(app); err != nil {
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return errors.Join(errs...)
	}
	rm("id-" + app)
	if len(errs) == 0 {
		rm("kept-app")
	}
	return errors.Join(errs...)
}

// upKept reuses the recorded kept node for Up. ok is false when Up should go on to make a temporary node:
// no kept node is recorded, it is gone from Fly, or it was set up with another relay key. Whatever it
// finds, it creates nothing and deletes nothing.
func (f *Fly) upKept(ctx context.Context, rows [][2]string, key string) (ep backend.Endpoint, ok bool, err error) {
	k := f.Kept()
	if k == nil {
		return ep, false, nil
	}
	if uerr := k.ExpiryUnknown(); uerr != nil {
		hint := "repair the file, run `satmux-flight node drop --forget` to forget this computer's record, or `satmux-flight up --temp` for a throwaway node"
		if k.Damaged == nil {
			hint = "run `satmux-flight node keep` on the computer that made it, or `satmux-flight up --temp` for a throwaway node"
		}
		why := "has a lifecycle record that cannot be trusted, so its expiry is unknown"
		if k.Damaged == nil {
			why = "has no confirmed expiry"
		}
		e := backend.Errf(backend.ExitBackend, hint,
			"the kept node %s %s and it was not used: %v", k.App, why, uerr)
		e.Untouched = true
		return ep, false, e
	}
	if k.Expired(f.now()) {
		e := backend.Errf(backend.ExitBackend, expiredHint(k),
			"the kept node %s expired at %s and is no longer used; nothing was changed", k.App, k.Expires.Format("2006-01-02 15:04 MST"))
		e.Untouched = true
		return ep, false, e
	}
	if f.idUnreadable(rows, k.App) {
		return ep, false, backend.Errf(backend.ExitBackend, "run `satmux-flight up` again in a moment",
			"the kept node %s is listed on Fly but its id is missing here or on Fly, so it cannot be checked; nothing was changed", k.App)
	}
	if !f.sameApp(rows, k.App) {
		f.logf("the kept node %s is gone from Fly or is a different app now; making a temporary node (`satmux-flight node drop --forget` forgets this computer's record)", k.App)
		return ep, false, nil
	}
	if kc := f.KeptClientKey(); kc != "" {
		key = kc // the client part imported for this node; this computer's own key is for throwaway nodes
	}
	if have := f.readFile("key-" + k.App); have != f.keyID(k.App, key) {
		f.logf("the kept node %s uses a different relay key than this Mac's; making a temporary node (`satmux-flight node import` shares the kept node's key)", k.App)
		return ep, false, nil
	}
	f.logf("reusing the kept node %s", k.App)
	if err := f.watchExpiry(k); err != nil {
		f.logf("could not start the process that deletes the kept node at its expiry: %v", err)
	}
	// Reuse only reads: allocating an address or deploying a machine here could bill for a replacement and
	// would invalidate exported bundles, so a missing resource is reported and `node keep` is the way to repair it.
	missing := func(what string) (backend.Endpoint, bool, error) {
		e := backend.Errf(backend.ExitBackend, "run `satmux-flight node keep` to repair it, or `satmux-flight up --temp` for a throwaway node",
			"the kept node %s has %s", k.App, what)
		e.Untouched = true
		return ep, false, e
	}
	ip, err := f.ipv4(ctx, k.App)
	if err != nil {
		return ep, false, err
	}
	if ip == "" {
		return missing("no IPv4 address")
	}
	states, err := f.machineStates(ctx, k.App)
	if err != nil {
		return ep, false, err
	}
	if !healthy(states) {
		return missing("no runnable machine")
	}
	if ip != k.Host {
		// Exports read this local copy, so a start that could not record the address Fly shows now would let
		// export publish the old one: refuse instead of succeeding quietly.
		if err := f.writeKeptEndpoint(ip, keptPort); err != nil {
			e := backend.Errf(backend.ExitBackend, "check that the state folder is writable, then run `satmux-flight up` again",
				"the kept node %s now answers at %s but this computer could not record it: %v", k.App, ip, err)
			e.Untouched = true
			return ep, false, e
		}
	}
	if err := f.ensurePhone(ctx, k.App, ip); err != nil {
		return ep, false, err
	}
	return backend.Endpoint{Host: ip, Port: keptPort, ID: k.App}, true, nil
}

func expiryOf(k *KeptInfo) string {
	if k.Damaged == nil && k.Unconfirmed {
		return "unknown (its first deadline was never confirmed; `satmux-flight node keep` finishes it)"
	}
	if k.Damaged != nil {
		return "unknown (the lifecycle record cannot be read; `satmux-flight node drop --forget` clears it)"
	}
	if k.Expires.IsZero() {
		return "never (no expiry recorded)"
	}
	return k.Expires.Format("2006-01-02 15:04 MST")
}

func expiredHint(k *KeptInfo) string {
	if k.Maker {
		return "run `satmux-flight node extend` to keep it, or `satmux-flight up --temp` for a throwaway node"
	}
	return "ask whoever made it to run `node extend` and export a fresh bundle, then `node import` it; or `satmux-flight up --temp`"
}

// armExpiry records that this computer made app, with its first deadline, as one record bound to the Fly id.
// It runs as soon as the create is confirmed, before any provisioning, so a later failure and retry still has
// the deletion armed. Only a confirmed create reaches it: an imported node is never given this authority.
func (f *Fly) armExpiry(app string) error {
	if _, err := f.readLifecycle(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err // an unreadable record is never replaced
	}
	d := f.now().Add(f.keptPeriod()).Unix()
	return f.saveLifecycle(lifecycle{App: app, ID: f.readFile("id-" + app), Maker: true, Cleanup: d, Target: d})
}

// keptPeriod is how long a deadline set now lasts.
func (f *Fly) keptPeriod() time.Duration {
	if f.KeptFor > 0 {
		return f.KeptFor
	}
	return f.ttl()
}

// Keep creates the kept node, or finishes and returns the one this computer already has. It never makes a
// second: a kept app of the account that this computer did not make is refused, because a second dedicated
// address would be billed, and `node import` is how another computer shares the first.
func (f *Fly) Keep(ctx context.Context, key string) (k KeptInfo, created bool, err error) {
	unlock, err := f.lock()
	if err != nil {
		return k, false, err
	}
	defer unlock()
	if kk, derr := keys.Decode(key); derr == nil && !kk.HasPrivate() {
		e := backend.Errf(backend.ExitUsage, "run `satmux-flight node keep` on the computer that made the node",
			"this computer's relay key has no private part, which a node needs; nothing was changed")
		e.Untouched = true
		return k, false, e
	}
	rows, err := f.appRows(ctx)
	if err != nil {
		return k, false, err // cannot see Fly: never guess "none" and create a duplicate
	}
	if p, _ := f.stamped(keptProposal); p != "" && f.sameApp(rows, p) {
		// The create finished: Fly lists the app with the id this tool recorded when it made it. Only the
		// later records (ownership, pointer, hold cleanup) may be missing, so they are completed, never remade.
		if err := f.addOwned(p); err != nil {
			return k, false, err
		}
		if f.Kept() == nil {
			if err := f.writeFile("kept-app", p); err != nil {
				return k, false, err
			}
		}
		l, ok, lerr := f.lifecycleOf(p)
		if lerr != nil {
			return k, false, lerr
		}
		if !ok || !l.Maker {
			if err := f.armExpiry(p); err != nil {
				return k, false, err
			}
		}
		_ = os.Remove(filepath.Join(f.dir(), keptProposal))
	}
	if open, appeared := f.reconcileFile(rows, keptProposal); open != "" {
		return k, false, keptUnverified(open, appeared)
	}
	// A lifecycle record that survived the loss of the pointer still describes a node that may bill and that
	// this computer may owe a deletion: the pointer is restored from it, so the checks below apply to that app
	// (visible, hidden or replaced) and no second app is made over it.
	restored, rerr := f.restorePointer()
	if rerr != nil {
		return k, false, backend.Errf(backend.ExitBackend, f.recordRepairHint(),
			"this computer's lifecycle record cannot be used, so no node was made or changed: %v", rerr)
	}
	if restored {
		f.logf("restored the pointer to the kept node %s from its lifecycle record", f.Kept().App)
		if err := f.watchExpiry(f.Kept()); err != nil {
			f.logf("could not start the process that deletes the kept node at its expiry: %v", err)
		}
	}
	var existing []string
	for _, r := range rows {
		existing = append(existing, r[0])
	}
	app := ""
	if rec := f.Kept(); rec != nil {
		switch {
		case f.idUnreadable(rows, rec.App):
			return k, false, backend.Errf(backend.ExitBackend, "run `satmux-flight node keep` again in a moment",
				"the kept node %s is listed on Fly but its id is missing here or on Fly, so it cannot be checked; nothing was changed", rec.App)
		case f.sameApp(rows, rec.App):
			app = rec.App
		default:
			// A list that does not show the app is not proof it is gone: another login or a narrower token hides
			// apps, and a hidden one still bills. Only the person's explicit forget removes the record.
			return k, false, keptRetained(rec.App, rows)
		}
	}
	if app == "" {
		for _, n := range existing {
			if KeptNameRE.MatchString(n) {
				return k, false, backend.Errf(backend.ExitBackend, "on the computer that made it run `satmux-flight node export`, then `satmux-flight node import <bundle>` here; or delete it with `satmux-flight node drop`",
					"the account already has a kept node, %s, that this computer has no record of making; a second one would cost another $2 a month for its address", n)
			}
		}
		region, err := f.resolveRegionOf(ctx, f.KeptRegion, "fly.kept_region")
		if err != nil {
			return k, false, err
		}
		if app, err = f.createApp(ctx, existing, "satmux-kept", region, "kept-app"); err != nil {
			return k, false, err
		}
		created = true
		if err := f.armExpiry(app); err != nil {
			return k, created, err
		}
		_ = os.Remove(filepath.Join(f.dir(), keptProposal))
	} else {
		f.logf("using the kept node %s", app)
	}
	// One boundary for every way to this point (a recorded app, a created one): only the computer that made the
	// node, with its ID-bound maker record, sets its deadline or provisions it. A computer that merely shares the
	// relay key leaves that to the maker, whose deletion time would not move.
	if l, ok, lerr := f.lifecycleOf(app); lerr != nil {
		return k, created, lerr
	} else if !ok || !l.Maker {
		e := backend.Errf(backend.ExitUsage, "run `satmux-flight node keep` on the computer that made the node",
			"%s was not made by this computer, so it cannot be kept, extended or set up here; nothing was changed", app)
		e.Untouched = true
		return k, created, e
	}
	if have := f.readFile("key-" + app); have != "" && have != f.keyID(app, key) {
		e := backend.Errf(backend.ExitBackend, "use the key file this node was made with (`satmux-flight node import`), or delete the node with `satmux-flight node drop`",
			"the kept node %s was set up with a different relay key; it was left unchanged", app)
		e.Untouched = true
		return k, false, e
	}
	// The deadline is settled before provisioning so the node is given the one this computer will enforce, and
	// the deletion is scheduled before anything that bills is started, so a failure after the address is
	// allocated still has its cleanup running.
	if err := f.setExpiry(app); err != nil {
		return k, created, err
	}
	// The maker's deletion must be running before anything that bills starts: a process that could not be
	// started stops the keep here, with nothing allocated.
	if err := f.watchExpiry(f.Kept()); err != nil {
		return k, created, backend.Errf(backend.ExitBackend, "run `satmux-flight node keep` again",
			"the process that deletes the kept node at its expiry could not be started (%v); nothing was allocated or deployed", err)
	}
	// An existing node may be redeployed with a new deadline: the copy other computers read is raised first, as
	// in ExtendKept. A node still being made has no machine yet and no deadline to read.
	if !created {
		if err := f.raiseDeadline(ctx, app, false); err != nil {
			return k, created, err
		}
	}
	ip, err := f.provision(ctx, app, regionOf(app), key)
	if err != nil {
		return k, created, err
	}
	if err := f.commitDeadline(app); err != nil {
		return k, created, err
	}
	f.publishDeadline(ctx, app)
	if err := f.writeKeptEndpoint(ip, keptPort); err != nil {
		return k, created, err
	}
	info := f.Kept()
	if info == nil {
		return KeptInfo{App: app, Host: ip, Port: keptPort}, created, nil
	}
	return *info, created, nil
}

// DefaultKeptTTL is how long a kept node lives when nothing says otherwise.
const DefaultKeptTTL = 7 * 24 * time.Hour

// watchExpiry makes sure the process that deletes the kept node at its expiry is running. Only the computer
// that made the node deletes it. It returns the start failure: a caller about to bill must stop on it, and one
// that only reads logs it.
func (f *Fly) watchExpiry(k *KeptInfo) error {
	if f.Spawn == nil || k == nil || !k.Maker || k.DeleteAt.IsZero() {
		return nil
	}
	return f.Spawn()
}

func (f *Fly) ttl() time.Duration {
	if f.KeptTTL > 0 {
		return f.KeptTTL
	}
	return DefaultKeptTTL
}

// setExpiry proposes the deadline for the node just made or recorded as made here. A new node, a node with no deadline yet,
// or an explicit KeptFor starts a fresh period from now; otherwise a deadline already recorded, confirmed or
// waiting for confirmation, is kept and a retry finishes telling it to the node.
func (f *Fly) setExpiry(app string) error {
	l, ok, err := f.lifecycleOf(app)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New("no lifecycle record for " + app) // only a confirmed create writes one, as the maker's
	}
	if f.KeptFor == 0 && (l.Serving != 0 || l.Target != 0) {
		return nil
	}
	return f.proposeDeadline(app, f.now().Add(f.keptPeriod()).Unix())
}

// expiryState gives the secret line that tells a kept node's relay when to stop serving, or "" for any other
// app and for a kept node with no expiry, and whether a deadline is still waiting to be told to the node. The
// relay checks the deadline itself, so the node ends its own service at the expiry even while the computer that
// made it is off; the app and its address stay until they are deleted. An unreadable record is an error, never
// "no expiry".
func (f *Fly) expiryState(app string) (secret string, unsettled bool, err error) {
	if !KeptNameRE.MatchString(app) {
		return "", false, nil
	}
	l, ok, err := f.lifecycleOf(app)
	if err != nil || !ok {
		return "", false, err
	}
	switch {
	case l.Target != 0:
		return fmt.Sprintf("SATMUX_FLIGHT_EXPIRES=%d", l.Target), true, nil
	case l.Serving != 0:
		return fmt.Sprintf("SATMUX_FLIGHT_EXPIRES=%d", l.Serving), false, nil
	}
	return "", false, nil
}

// ExtendKept starts a fresh period of d (the default length when d is zero) from now, so the node is deleted
// at the new time instead of the old one. Only the computer that made the node deletes it, so only it extends.
func (f *Fly) ExtendKept(ctx context.Context, d time.Duration) (time.Time, error) {
	unlock, err := f.lock()
	if err != nil {
		return time.Time{}, err
	}
	defer unlock()
	k := f.Kept()
	if k == nil {
		return time.Time{}, backend.Errf(backend.ExitUsage, "", "no kept node is recorded on this computer")
	}
	if k.Damaged != nil {
		return time.Time{}, backend.Errf(backend.ExitBackend, "repair the file, or run `satmux-flight node drop --forget` to forget this computer's record",
			"the lifecycle record of %s cannot be read, so its expiry cannot be moved: %v", k.App, k.Damaged)
	}
	if !k.Maker {
		return time.Time{}, backend.Errf(backend.ExitUsage, "run `node extend` on the computer that made it, then export a fresh bundle and import it here",
			"%s was made on another computer, which is the one that deletes it at expiry", k.App)
	}
	if d <= 0 {
		d = f.ttl()
	}
	at := f.now().Add(d)
	// The app is verified before anything is recorded. After that the deadline is only proposed until the node
	// has been told, and deletion waits for the later of the two.
	rows, err := f.appRows(ctx)
	if err != nil {
		return time.Time{}, err
	}
	if f.idUnreadable(rows, k.App) || !f.sameApp(rows, k.App) {
		return time.Time{}, keptRetained(k.App, rows)
	}
	// One path for every deadline change: propose (the cleanup bound rises first), tell the node, commit.
	if err := f.proposeDeadline(k.App, at.Unix()); err != nil {
		return time.Time{}, err
	}
	// Other computers delete the node a day after the deadline they can read, so the copy they read never falls
	// below a deadline the relay may still hold: it is first set to the cleanup bound (the later of the old and
	// the new deadline) and lowered to the new one only after the node confirmed it.
	if err := f.raiseDeadline(ctx, k.App, true); err != nil {
		return time.Time{}, err
	}
	secret := fmt.Sprintf("SATMUX_FLIGHT_EXPIRES=%d", at.Unix())
	if r := f.run(ctx, quick, secret+"\n", "secrets", "import", "-a", k.App); r.err != nil {
		return time.Time{}, f.fail("fly secrets import", r)
	}
	if err := f.commitDeadline(k.App); err != nil {
		return time.Time{}, backend.Errf(backend.ExitBackend, "run `satmux-flight node extend` again",
			"the node was told its new expiry, but this computer could not record it: %v", err)
	}
	f.publishDeadline(ctx, k.App)
	if f.Spawn != nil {
		if err := f.Spawn(); err != nil {
			return at, err
		}
	}
	return at, nil
}

// keptRetained is the error for a recorded kept app this list does not confirm. The record is kept: the app may
// still be billing under another login, so only the person's explicit forget removes it.
func keptRetained(app string, rows [][2]string) error {
	for _, r := range rows {
		if r[0] == app {
			return backend.Errf(backend.ExitBackend, "if the earlier one is gone, `satmux-flight node drop --forget` forgets this computer's record; nothing is deleted",
				"an app named %s is in this Fly account, but it is not the app this tool made; the record was kept and nothing was changed", app)
		}
	}
	return backend.Errf(backend.ExitBackend, "log in to the Fly account that made it, or `satmux-flight node drop --forget` to forget this computer's record (an app a different login hides keeps billing)",
		"the kept node %s is not in the list Fly returned for this login; the record was kept and nothing was changed", app)
}

// ForgetKept removes this computer's record of the kept node without deleting anything, for the person who has
// decided the node is gone. app and id are what they were shown.
func (f *Fly) ForgetKept(app, id string) error {
	unlock, err := f.lock()
	if err != nil {
		return err
	}
	defer unlock()
	k := f.Kept()
	if k == nil || k.App != app || f.readFile("id-"+app) != id {
		return backend.Errf(backend.ExitUsage, "run `satmux-flight node drop --forget` again",
			"the kept node changed since you were asked about %s; nothing was forgotten", app)
	}
	if err := f.forgetKept(app); err != nil {
		return backend.Errf(backend.ExitBackend, "run `satmux-flight node drop --forget` again to finish clearing it",
			"nothing was deleted on Fly, but this computer could not clear all of its record of %s: %v", app, err)
	}
	return nil
}

// KeptElsewhere lists the kept apps in the account that this computer has no record of, each as {name, Fly id}.
// The id is the one a person is shown before DropElsewhere deletes the app.
func (f *Fly) KeptElsewhere(ctx context.Context) ([][2]string, error) {
	rows, err := f.appRows(ctx)
	if err != nil {
		return nil, err
	}
	rec := f.Kept()
	var out [][2]string
	for _, r := range rows {
		if KeptNameRE.MatchString(r[0]) && (rec == nil || r[0] != rec.App) {
			out = append(out, r)
		}
	}
	return out, nil
}

// DropElsewhere deletes a kept app this computer did not make or import, for the person who confirmed it by its
// name and the Fly id they were shown. Without it, a node whose maker is gone, off or signed out could only be
// deleted outside this tool. It deletes only while Fly still lists that name with that id, so an app that
// replaced it meanwhile is left alone. The computer that made the node keeps its record, which only that
// computer's `node drop --forget` clears.
func (f *Fly) DropElsewhere(ctx context.Context, app, shownID string) (string, error) {
	unlock, err := f.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	if !KeptNameRE.MatchString(app) {
		return "", backend.Errf(backend.ExitUsage, "", "%s is not a kept node's name", app)
	}
	if k := f.Kept(); k != nil && k.App == app {
		return "", backend.Errf(backend.ExitUsage, "run `satmux-flight node drop` again", "%s is now the kept node recorded on this computer; nothing was deleted", app)
	}
	rows, err := f.appRows(ctx)
	if err != nil {
		return "", err
	}
	for _, r := range rows {
		if r[0] != app {
			continue
		}
		if shownID == "" || r[1] != shownID {
			return "", backend.Errf(backend.ExitBackend, "run `satmux-flight nodes` to see it",
				"refusing to delete %s: it is not the app you were shown", app)
		}
		if r := f.run(ctx, quick, "", "apps", "destroy", app, "--yes"); r.err != nil {
			return "", f.fail("fly apps destroy", r)
		}
		return "deleted " + app + "; on the computer that made it, `satmux-flight node drop --forget` clears its record", nil
	}
	return "", backend.Errf(backend.ExitUsage, "run `satmux-flight nodes` to see what is on Fly",
		"%s is no longer in this Fly account's list; nothing was deleted", app)
}

// DropKept deletes the kept node the caller confirmed (name and recorded Fly id, from KeptID), only if it is
// still the recorded one and Fly still shows the app with that id. An app the list does not show is never assumed gone: the record is kept, and only `node drop --forget` clears it.
func (f *Fly) DropKept(ctx context.Context, app, id string) (string, error) {
	unlock, err := f.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	k := f.Kept()
	if k == nil {
		return "", backend.Errf(backend.ExitUsage, "", "no kept node is recorded on this computer")
	}
	if k.App != app || f.readFile("id-"+app) != id || id == "" {
		return "", backend.Errf(backend.ExitUsage, "run `satmux-flight node drop` again",
			"the kept node changed since you were asked about %s; nothing was deleted", app)
	}
	rows, err := f.appRows(ctx)
	if err != nil {
		return "", err
	}
	listed := false
	for _, r := range rows {
		listed = listed || r[0] == k.App
	}
	if !listed {
		// A list that does not show the app is not proof it is gone: a different login or a narrower token
		// hides apps that still bill. Only an explicit forget clears the record.
		return "", keptRetained(k.App, rows)
	}
	if f.idUnreadable(rows, k.App) || !f.sameApp(rows, k.App) {
		return "", backend.Errf(backend.ExitBackend, "run `satmux-flight nodes` to see it; `satmux-flight node drop --forget` forgets this computer's record without deleting anything",
			"refusing to delete %s: it is not the app this tool knows under that name", k.App)
	}
	if r := f.run(ctx, quick, "", "apps", "destroy", k.App, "--yes"); r.err != nil {
		return "", f.fail("fly apps destroy", r)
	}
	// The app is gone from Fly whatever happens to the local record, so a failure to clear it is reported
	// beside that fact and never asks for the deletion to be repeated.
	if err := f.forgetKept(k.App); err != nil {
		return "", backend.Errf(backend.ExitBackend, "run `satmux-flight node drop --forget` to clear this computer's record; the app itself is deleted",
			"deleted %s on Fly, but this computer could not clear all of its record: %v", k.App, err)
	}
	return "deleted " + k.App, nil
}

// KeptID is the recorded kept node's name and the Fly id recorded for it, which `node drop` confirms with the
// person and DropKept then requires.
func (f *Fly) KeptID() (app, id string) {
	if k := f.Kept(); k != nil {
		return k.App, f.readFile("id-" + k.App)
	}
	return "", ""
}

// keptUnverified is the error for an open kept proposal. Nothing here deletes an app this tool cannot prove it made.
func keptUnverified(open string, appeared bool) error {
	if appeared {
		return backend.Errf(backend.ExitBackend, "if that app is yours, share it with `satmux-flight node import <bundle>`; if you delete it yourself with `fly apps destroy "+open+"`, `satmux-flight nodes --delete` clears this hold after ten minutes",
			"an app named %s exists, but this tool cannot prove it made it, so it is neither used nor deleted", open)
	}
	return backend.Errf(backend.ExitBackend, "wait a few minutes and run `satmux-flight node keep` again; if the app never appears, `satmux-flight nodes --delete` asks before clearing this hold after ten minutes",
		"an earlier create of %s was not confirmed; no second kept app is made until it is", open)
}

// ImportKept records an existing kept app as this computer's, from a bundle made on another one. The app must
// be in this Fly account with the very id the bundle was exported with, so a stale bundle can never make a
// replacement app eligible for `node drop`. ownKey is this computer's own relay key: when it already has the
// bundle's identity nothing more is stored for the key, and otherwise the client part is kept beside the
// records, never in place of the computer's own key, so a throwaway node still starts with a full key. If any
// step fails the earlier records are put back and a restore failure is reported with the cause. It returns the
// address Fly shows for the node, which is the one recorded.
func (f *Fly) ImportKept(ctx context.Context, b Bundle, ownKey string) (addr string, err error) {
	unlock, err := f.lock()
	if err != nil {
		return "", err
	}
	defer unlock()
	if b.Port != keptPort {
		return "", backend.Errf(backend.ExitUsage, "", "the bundle's port is %d; the kept node's port is %d", b.Port, keptPort)
	}
	if b.Version != 2 || b.Cert == "" {
		return "", backend.Errf(backend.ExitUsage, "export a fresh bundle with this version of satmux-flight", "the bundle is not a client bundle of this version")
	}
	if b.Expires <= 0 {
		return "", backend.Errf(backend.ExitUsage, "export a fresh bundle on the computer that made the node", "the bundle carries no expiry, and a node with no confirmed expiry is not used here; nothing was changed")
	}
	rec := f.Kept()
	if rec != nil && rec.App != b.App {
		return "", backend.Errf(backend.ExitUsage, "run `satmux-flight node drop` first",
			"this computer already has the kept node %s", rec.App)
	}
	// What this computer already holds for the app is judged from its own files, never from the pointer alone:
	// a lost pointer must not let an import replace the maker's surviving record.
	if have := f.readFile("id-" + b.App); have != "" && have != b.ID {
		return "", backend.Errf(backend.ExitUsage, f.idConflictHint(),
			"this computer's record of %s is for a different app than the bundle's; nothing was changed", b.App)
	}
	held, herr := f.readLifecycle()
	if herr != nil && !errors.Is(herr, os.ErrNotExist) {
		return "", backend.Errf(backend.ExitBackend, f.recordRepairHint(),
			"this computer's lifecycle record cannot be read, so it was left as it is and nothing was changed: %v", herr)
	}
	hasHeld := herr == nil
	if hasHeld && held.Maker && held.App != b.App {
		return "", backend.Errf(backend.ExitUsage, "run `satmux-flight node drop` first",
			"this computer made the kept node %s and still holds its record", held.App)
	}
	if hasHeld && held.App == b.App && held.ID != "" && held.ID != b.ID {
		return "", backend.Errf(backend.ExitUsage, f.idConflictHint(),
			"this computer's lifecycle record of %s is for a different app than the bundle's; nothing was changed", b.App)
	}
	makerHere := hasHeld && held.Maker && held.App == b.App && held.ID == b.ID
	rows, err := f.appRows(ctx)
	if err != nil {
		return "", err
	}
	id := ""
	for _, r := range rows {
		if r[0] == b.App {
			id = r[1]
		}
	}
	if id == "" {
		return "", backend.Errf(backend.ExitBackend, "log in to the Fly account that owns it",
			"%s is not in this Fly account, or Fly gave no id for it", b.App)
	}
	if id != b.ID {
		return "", backend.Errf(backend.ExitBackend, "export a fresh bundle from the computer that made the node",
			"%s in this Fly account is not the app the bundle was made for (its id differs); nothing was changed", b.App)
	}
	// The address recorded is the one Fly shows now, never the bundle's, which may be older than a refresh.
	ip, err := f.ipv4(ctx, b.App)
	if err != nil {
		return "", err
	}
	if ip == "" {
		return "", backend.Errf(backend.ExitBackend, "ask whoever made the node to run `satmux-flight node keep` there, then export again",
			"%s has no IPv4 address in this Fly account, so there is nothing to connect to", b.App)
	}
	client := &keys.Key{Cert: b.Cert, Token: b.Token}
	own := false
	if o, derr := keys.Decode(ownKey); derr == nil && o.Identity() == client.Identity() {
		own = true
	}
	undoRecords, err := f.snapshot("id-"+b.App, "owned-apps", "key-"+b.App, "kept-endpoint", "kept-app", lifecycleFile, "kept-key")
	if err != nil {
		return "", err
	}
	defer func() {
		if err == nil {
			return
		}
		for _, rerr := range undoRecords() {
			err = fmt.Errorf("%w; and an earlier record could not be put back: %v", err, rerr)
		}
	}()
	if err := f.recordID(b.App, id); err != nil {
		return "", err
	}
	if err := f.addOwned(b.App); err != nil {
		return "", err
	}
	if err := f.writeFile("key-"+b.App, client.Identity()); err != nil {
		return "", err
	}
	if own {
		if err := os.Remove(filepath.Join(f.dir(), "kept-key")); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
	} else if err := f.writeFile("kept-key", client.Encode()); err != nil {
		return "", err
	}
	// The computer that made the node owns its expiry; a bundle, which may be older than an extension, never
	// moves it. An importer follows the bundle.
	if !makerHere {
		if err := f.saveLifecycle(lifecycle{App: b.App, ID: id, Serving: b.Expires, Cleanup: b.Expires}); err != nil {
			return "", err
		}
	}
	if err := f.writeKeptEndpoint(ip, keptPort); err != nil {
		return "", err
	}
	if err := f.writeFile("kept-app", b.App); err != nil {
		return "", err
	}
	return ip, nil
}

// KeptState is what `nodes` and `doctor` show about the kept node.
type KeptState struct {
	Recorded   *KeptInfo
	OnFly      bool     // listed with the recorded id
	Unverified bool     // listed, but an id is missing here or on Fly
	Replaced   bool     // listed under another id: a different app with the recorded name
	Others     []string // kept-named apps in the account that this computer did not make
}

// keptStateFrom reads the kept node's state from an app list already read.
func (f *Fly) keptStateFrom(rows [][2]string) KeptState {
	var st KeptState
	st.Recorded = f.Kept()
	for _, r := range rows {
		n := r[0]
		if KeptNameRE.MatchString(n) && (st.Recorded == nil || n != st.Recorded.App) {
			st.Others = append(st.Others, n)
		}
	}
	if st.Recorded != nil {
		st.Unverified = f.idUnreadable(rows, st.Recorded.App)
		st.OnFly = !st.Unverified && f.sameApp(rows, st.Recorded.App)
		if !st.OnFly && !st.Unverified {
			for _, r := range rows {
				st.Replaced = st.Replaced || r[0] == st.Recorded.App
			}
		}
	}
	return st
}

// KeptMachine names the kept machine's states for display. It is best effort: "unknown" when Fly cannot say,
// so a failed machine query never hides anything else.
func (f *Fly) KeptMachine(ctx context.Context, app string) string {
	states, err := f.machineStates(ctx, app)
	switch {
	case err != nil:
		return "unknown"
	case len(states) == 0:
		return "none"
	}
	return strings.Join(states, ",")
}

// ProbeKept opens a raw TCP connection to the kept node's relay port. Fly starts a stopped machine on it, so
// this costs a few seconds of machine time.
func ProbeKept(ctx context.Context, k KeptInfo, timeout time.Duration) error {
	if k.Host == "" {
		return errors.New("no address recorded")
	}
	d := net.Dialer{Timeout: timeout}
	c, err := d.DialContext(ctx, "tcp", net.JoinHostPort(k.Host, strconv.Itoa(k.Port)))
	if err != nil {
		return err
	}
	return c.Close()
}

// Bundle is what the router or a second Mac needs to reach the kept node, and no more: the relay's certificate
// (public), its token and pin, which are what a client checks. It never holds the certificate's private key, so a
// copy that leaks cannot be used to run a relay. ID is the Fly id of the app at export time: import refuses an
// app whose id differs. Expires is the confirmed deadline the node holds; a bundle without one is refused.
type Bundle struct {
	Version int    `json:"version"`
	App     string `json:"app"`
	ID      string `json:"id"`
	Address string `json:"address"`
	Port    int    `json:"port"`
	Token   string `json:"token"`
	Pin     string `json:"pin"`
	Cert    string `json:"cert"`
	Expires int64  `json:"expires,omitempty"`
}

// Marshal is the file's text: indented JSON ending in a newline.
func (b Bundle) Marshal() ([]byte, error) {
	data, err := json.MarshalIndent(b, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

// WriteBundle writes b to path with mode 0600. The bytes are staged in a 0600 file of their own and published
// in one step, so a reader never sees a partial file, an old file is never truncated into new credentials, and
// without force an existing file is never replaced.
func WriteBundle(path string, b Bundle, force bool) error {
	data, err := b.Marshal()
	if err != nil {
		return err
	}
	return WriteBundleBytes(path, data, force)
}

// WriteBundleBytes is WriteBundle for any secret-bearing file: the phone profile is published the same way.
func WriteBundleBytes(path string, data []byte, force bool) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".kept-bundle-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if force {
		return os.Rename(tmp.Name(), path)
	}
	return os.Link(tmp.Name(), path) // fails if path exists
}

// ReadBundle reads a bundle. The mode check and the read use the same open file, which must be a regular file
// that other users cannot read: it holds the relay token.
func ReadBundle(path string) (Bundle, error) {
	var b Bundle
	fh, err := os.Open(path)
	if err != nil {
		return b, err
	}
	defer fh.Close()
	fi, err := fh.Stat()
	if err != nil {
		return b, err
	}
	if !fi.Mode().IsRegular() {
		return b, fmt.Errorf("%s is not a regular file", path)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return b, fmt.Errorf("%s is readable by other users (mode %04o); run chmod 600 on it first, and treat its secrets as exposed if it was ever shared that way", path, fi.Mode().Perm())
	}
	raw, err := io.ReadAll(io.LimitReader(fh, 1<<20))
	if err != nil {
		return b, err
	}
	if err := json.Unmarshal(raw, &b); err != nil {
		return b, fmt.Errorf("%s is not a kept-node bundle: %w", path, err)
	}
	if b.Version != 2 || !KeptNameRE.MatchString(b.App) || b.ID == "" || b.Address == "" || b.Port != keptPort || b.Cert == "" || b.Token == "" || b.Pin == "" || b.Expires <= 0 {
		return b, fmt.Errorf("%s is not a complete kept-node bundle", path)
	}
	return b, nil
}

// KeyMatches reports whether key is the relay key the kept node was set up with.
func (f *Fly) KeyMatches(app, key string) bool {
	return f.readFile("key-"+app) == f.keyID(app, key)
}

// snapshot remembers the named state files and returns a function that puts back each one that has changed
// since, or removes it if it did not exist, returning every failure. A file that cannot be read is an error:
// it is never taken for an absent one, since restoring it as absent would delete a record.
func (f *Fly) snapshot(names ...string) (func() []error, error) {
	type saved struct {
		name string
		data []byte
		had  bool
	}
	var all []saved
	for _, n := range names {
		d, err := os.ReadFile(filepath.Join(f.dir(), n))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("cannot read the record %s, so nothing was changed: %w", n, err)
		}
		all = append(all, saved{n, d, err == nil})
	}
	return func() []error {
		var errs []error
		for _, sv := range all {
			p := filepath.Join(f.dir(), sv.name)
			cur, err := os.ReadFile(p)
			switch {
			case err == nil && sv.had && string(cur) == string(sv.data):
			case sv.had:
				if err := os.WriteFile(p, sv.data, 0o600); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", sv.name, err))
				}
			case err == nil:
				if err := os.Remove(p); err != nil {
					errs = append(errs, fmt.Errorf("%s: %w", sv.name, err))
				}
			}
		}
		return errs
	}, nil
}

// KeptSnapshot reads the recorded kept node's name, address and Fly id together under the node lock, so no
// writer is half way through. It refuses an incomplete record, which is not worth publishing.
func (f *Fly) KeptSnapshot() (KeptInfo, string, error) {
	unlock, err := f.lock()
	if err != nil {
		return KeptInfo{}, "", err
	}
	defer unlock()
	k := f.Kept()
	if k == nil {
		return KeptInfo{}, "", errors.New("no kept node is recorded on this computer")
	}
	if k.Damaged != nil {
		return *k, "", fmt.Errorf("the lifecycle record of %s cannot be trusted, so its expiry is unknown and nothing is exported: %w; `satmux-flight node drop --forget` forgets the record", k.App, k.Damaged)
	}
	if k.Unconfirmed {
		return *k, "", fmt.Errorf("%s has no confirmed expiry, so nothing is exported: %w", k.App, errUnconfirmed)
	}
	id := f.readFile("id-" + k.App)
	if id == "" || k.Host == "" {
		return *k, id, fmt.Errorf("the record of %s is incomplete (no address or Fly id); run `satmux-flight node keep` to repair it", k.App)
	}
	return *k, id, nil
}
