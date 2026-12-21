package fly

import (
	"context"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/phone"
)

// PhoneMachineName is the name of the second machine in the kept app. The relay's own machine is never given
// it, so the two can be told apart in every machine list.
const PhoneMachineName = "satmux-phone"

// phoneSecret holds the whole sing-box server configuration, key included, as base64: a machine file made from
// a secret (--file-secret) takes base64, and the key never appears in an argument list.
const phoneSecret = "SINGBOX_CONFIG"

const (
	phoneConfigPath = "/etc/sing-box/config.json"
	// phoneRecord is the fly state file that names the phone machine this computer set up.
	phoneRecord = "phone-machine"
)

// PhoneInfo is what `phone status` shows.
type PhoneInfo struct {
	App     string
	Host    string
	Port    int
	ID      string // empty when the app has no phone machine
	State   string
	Image   string
	Enabled bool // this computer's record names the machine
}

type phoneMachine struct{ id, state, image string }

// phoneMachine reads the app's machine list for the phone machine. An error means unknown, never absent.
func (f *Fly) phoneMachine(ctx context.Context, app string) (*phoneMachine, error) {
	l, err := f.jsonList(ctx, "fly machine list", "machine", "list", "-a", app, "--json")
	if err != nil {
		return nil, err
	}
	for _, m := range l {
		if str(m, "name") != PhoneMachineName {
			continue
		}
		pm := &phoneMachine{id: str(m, "id"), state: str(m, "state")}
		if cfg, ok := m["config"].(map[string]any); ok {
			pm.image, _ = cfg["image"].(string)
		}
		if pm.id == "" || pm.state == "" {
			return nil, backend.Errf(backend.ExitBackend, "", "fly machine list: the phone machine has no id or state, so the list cannot be trusted")
		}
		return pm, nil
	}
	return nil, nil
}

// keptForPhone is the recorded kept node, checked on Fly: the phone machine joins that app and no other.
func (f *Fly) keptForPhone(ctx context.Context) (*KeptInfo, error) {
	k := f.Kept()
	if k == nil || k.Host == "" {
		return nil, backend.Errf(backend.ExitUsage, "run `satmux-flight node keep` first, or `satmux-flight node import <bundle>`",
			"there is no kept node on this computer for the phone to use")
	}
	rows, err := f.appRows(ctx)
	if err != nil {
		return nil, err
	}
	if f.idUnreadable(rows, k.App) || !f.sameApp(rows, k.App) {
		return nil, backend.Errf(backend.ExitBackend, "run `satmux-flight nodes` to see it",
			"%s is not listed on Fly under the id recorded here, so nothing was changed", k.App)
	}
	return k, nil
}

// PhoneEnable adds the sing-box machine to the kept app: a Shadowsocks 2022 inbound on 8444 of the app's one
// IPv4 address, shared-cpu-1x with 256 MB, stopping when idle and starting on a connection. Nothing but the
// stopped machine's storage is added to the idle bill. The key travels on stdin inside the staged secret.
func (f *Fly) PhoneEnable(ctx context.Context, key string) (PhoneInfo, bool, error) {
	unlock, err := f.lock()
	if err != nil {
		return PhoneInfo{}, false, err
	}
	defer unlock()
	k, err := f.keptForPhone(ctx)
	if err != nil {
		return PhoneInfo{}, false, err
	}
	info, created, err := f.addPhoneMachine(ctx, k.App, k.Host, key)
	if err != nil {
		return info, created, err
	}
	if err := f.writeFile(phoneRecord, info.ID); err != nil {
		return PhoneInfo{}, false, err
	}
	return info, created, nil
}

// addPhoneMachine adds the sing-box machine to app unless it has one. The caller holds the fly lock.
func (f *Fly) addPhoneMachine(ctx context.Context, app, host, key string) (PhoneInfo, bool, error) {
	have, err := f.phoneMachine(ctx, app)
	if err != nil {
		return PhoneInfo{}, false, err
	}
	if have != nil {
		return PhoneInfo{App: app, Host: host, Port: phone.Port, ID: have.id, State: have.state, Image: have.image, Enabled: true}, false, nil
	}
	cfg, err := phone.ServerConfig(key)
	if err != nil {
		return PhoneInfo{}, false, err
	}
	enc := base64.StdEncoding.EncodeToString(cfg)
	if r := f.run(ctx, quick, phoneSecret+"="+enc+"\n", "secrets", "import", "--stage", "-a", app); r.err != nil {
		return PhoneInfo{}, false, f.fail("fly secrets import", redact(redact(r, key), enc))
	}
	args := []string{"machine", "run", phone.Image, "-a", app, "--name", PhoneMachineName, "--region", regionOf(app),
		"--vm-size", "shared-cpu-1x", "--vm-memory", strconv.Itoa(keptMemoryMB),
		"--port", fmt.Sprintf("%d:%d/tcp", phone.Port, phone.Port),
		"--autostop=stop", "--autostart",
		"--metadata", "satmux_role=phone",
		"--file-secret", phoneConfigPath + "=" + phoneSecret,
		"--", "-c", phoneConfigPath, "run"}
	if r := f.run(ctx, slow, "", args...); r.err != nil {
		return PhoneInfo{}, false, f.fail("fly machine run", r)
	}
	made, err := f.phoneMachine(ctx, app)
	if err != nil {
		return PhoneInfo{}, false, err
	}
	if made == nil {
		return PhoneInfo{}, false, backend.Errf(backend.ExitBackend, "run `satmux-flight phone status`", "fly machine run finished but the phone machine is not listed")
	}
	return PhoneInfo{App: app, Host: host, Port: phone.Port, ID: made.id, State: made.state, Image: made.image, Enabled: true}, true, nil
}

// ensurePhone gives every node the sing-box machine when the caller set a key (PhoneKey): the throwaway node
// and the kept one alike, whichever client is used, so either client works with any node. A machine that is
// already there is left as it is. The machine is part of the app, so deleting the app deletes it. Where
// PhoneRequired is set, a machine that cannot be added fails the start; otherwise it is only reported, since the
// satmux client does not need it.
func (f *Fly) ensurePhone(ctx context.Context, app, host string) error {
	if f.PhoneKey == "" {
		return nil
	}
	_, created, err := f.addPhoneMachine(ctx, app, host, f.PhoneKey)
	if err != nil {
		if f.PhoneRequired {
			return err
		}
		f.logf("could not add the sing-box machine to %s (%v); the satmux client does not need it", app, err)
		return nil
	}
	if created {
		f.logf("added the sing-box machine (port %d, stops when idle) to %s", phone.Port, app)
	}
	return nil
}

// PhoneConnectionsOn counts the connections to the sing-box machine of app, or says it cannot. A machine that is
// absent or stopped has none; it is never woken to be asked.
func (f *Fly) PhoneConnectionsOn(ctx context.Context, app string) (int, error) {
	pm, err := f.phoneMachine(ctx, app)
	if err != nil {
		return 0, err
	}
	if pm == nil {
		return 0, nil
	}
	return f.PhoneConnections(ctx, app, PhoneInfo{ID: pm.id, State: pm.state})
}

// PhoneStatus reads the phone machine on the kept app. It changes nothing.
func (f *Fly) PhoneStatus(ctx context.Context) (PhoneInfo, error) {
	k, err := f.keptForPhone(ctx)
	if err != nil {
		return PhoneInfo{}, err
	}
	info := PhoneInfo{App: k.App, Host: k.Host, Port: phone.Port}
	pm, err := f.phoneMachine(ctx, k.App)
	if err != nil {
		return info, err
	}
	if pm != nil {
		info.ID, info.State, info.Image = pm.id, pm.state, pm.image
	}
	info.Enabled = pm != nil && f.readFile(phoneRecord) == pm.id
	return info, nil
}

// PhoneRecorded is the id of the phone machine this computer set up, or "".
func (f *Fly) PhoneRecorded() string { return f.readFile(phoneRecord) }

// PhoneConnections counts established connections to the phone server's port by asking the running machine.
// The machine is not woken for it: a stopped machine has none by definition.
func (f *Fly) PhoneConnections(ctx context.Context, app string, pi PhoneInfo) (int, error) {
	if pi.State != "started" {
		return 0, nil
	}
	r := f.run(ctx, 45*time.Second, "", "ssh", "console", "-a", app, "--machine", pi.ID, "-q", "-C", "netstat -tn")
	if r.err != nil {
		return 0, f.fail("fly ssh console", r)
	}
	return CountConnections(r.out, phone.Port), nil
}

// CountConnections counts the ESTABLISHED lines of netstat -tn output whose local port is port.
func CountConnections(out string, port int) int {
	n := 0
	suffix := ":" + strconv.Itoa(port)
	for _, line := range strings.Split(out, "\n") {
		fs := strings.Fields(line)
		if len(fs) >= 6 && strings.HasPrefix(fs[0], "tcp") && strings.HasSuffix(fs[3], suffix) && fs[len(fs)-1] == "ESTABLISHED" {
			n++
		}
	}
	return n
}

// PhoneDisable removes the phone machine and its staged configuration. The relay machine and the address are
// not touched.
func (f *Fly) PhoneDisable(ctx context.Context) (removed bool, err error) {
	unlock, err := f.lock()
	if err != nil {
		return false, err
	}
	defer unlock()
	k, err := f.keptForPhone(ctx)
	if err != nil {
		return false, err
	}
	pm, err := f.phoneMachine(ctx, k.App)
	if err != nil {
		return false, err
	}
	if pm != nil {
		if r := f.run(ctx, quick, "", "machine", "destroy", "--force", pm.id, "-a", k.App); r.err != nil {
			return false, f.fail("fly machine destroy", r)
		}
		removed = true
	}
	if r := f.run(ctx, quick, "", "secrets", "unset", phoneSecret, "--stage", "-a", k.App); r.err != nil {
		// The machine is already gone, and the secret may never have been staged: say so and finish the record.
		f.logf("could not remove the staged secret %s: %s", phoneSecret, lastLine(redact(r, "").text()))
	}
	if err := os.Remove(filepath.Join(f.dir(), phoneRecord)); err != nil && !os.IsNotExist(err) {
		return removed, err
	}
	return removed, nil
}
