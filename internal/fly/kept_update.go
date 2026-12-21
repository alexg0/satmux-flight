package fly

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/phone"
)

// UpdateResult says what `node update` found and did.
type UpdateResult struct {
	App string
	// RelayBefore and RelayAfter are the relay machine's image before the update and the one it now runs. They
	// are equal when the relay was already on this version and was left alone.
	RelayBefore, RelayAfter string
	RelayDeployed           bool
	// PhoneBefore and PhoneAfter are the sing-box machine's image; both empty when the app has no such machine.
	PhoneBefore, PhoneAfter string
	PhoneUpdated            bool
}

// relayImage reads the relay machine's image from the machine list: "" when the list shows none, which is an
// unknown, never a match. The phone machine is not the relay.
func (f *Fly) relayImage(ctx context.Context, app string) (string, error) {
	l, err := f.jsonList(ctx, "fly machine list", "machine", "list", "-a", app, "--json")
	if err != nil {
		return "", err
	}
	for _, m := range l {
		if str(m, "name") == PhoneMachineName {
			continue
		}
		if cfg, ok := m["config"].(map[string]any); ok {
			if img, _ := cfg["image"].(string); img != "" {
				return img, nil
			}
		}
	}
	return "", nil
}

// KeptRelayImage is the kept node's relay image as Fly lists it, best effort: "" when it cannot be read, so a
// failed query never hides the rest of a listing.
func (f *Fly) KeptRelayImage(ctx context.Context, app string) string {
	img, err := f.relayImage(ctx, app)
	if err != nil {
		return ""
	}
	return img
}

// imageTag is the tag of an image reference ("" when it has none or is pinned only by digest).
func imageTag(image string) string {
	image = strings.SplitN(image, "@", 2)[0]
	i := strings.LastIndex(image, ":")
	if i < 0 || strings.Contains(image[i:], "/") {
		return ""
	}
	return image[i+1:]
}

// semver reads v1.2.3 or 1.2.3 into numbers.
func semver(s string) ([3]int, bool) {
	var v [3]int
	parts := strings.Split(strings.TrimPrefix(s, "v"), ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil || n < 0 {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

// RelayVersionNote compares the relay's image with this satmux-flight. It returns "" when they match, when the
// relay is newer, when this build has no version to compare with, or when no image is known; otherwise it says
// that the relay is older (a release tag below this version) or is not pinned to a release (such as :latest,
// which names whatever was newest when the node was made).
func (f *Fly) RelayVersionNote(image string) string {
	if image == "" || f.Image != "" || f.Version == "" || f.Version == "dev" {
		return ""
	}
	have := imageTag(image)
	want := "v" + strings.TrimPrefix(f.Version, "v")
	if have == want {
		return ""
	}
	hv, hok := semver(have)
	wv, wok := semver(want)
	switch {
	case hok && wok:
		for i := range hv {
			if hv[i] > wv[i] {
				return ""
			}
			if hv[i] < wv[i] {
				return fmt.Sprintf("its relay is %s, older than this satmux-flight %s", have, want)
			}
		}
		return ""
	case have == "":
		return "its relay image has no release tag, so it may be older than this satmux-flight " + want
	}
	return fmt.Sprintf("its relay image tag is %s, which is not a release, so it may be older than this satmux-flight %s", have, want)
}

// UpdateKept puts this version's relay on the kept node and brings its sing-box machine to the pinned image.
// The app, address, keys, secrets and lifecycle record are never written: only the image of each machine
// changes. Only the computer that made the node runs it, as with `node extend`.
func (f *Fly) UpdateKept(ctx context.Context) (UpdateResult, error) {
	var res UpdateResult
	unlock, err := f.lock()
	if err != nil {
		return res, err
	}
	defer unlock()
	k := f.Kept()
	if k == nil {
		return res, backend.Errf(backend.ExitUsage, "", "no kept node is recorded on this computer")
	}
	res.App = k.App
	if k.Damaged != nil {
		return res, backend.Errf(backend.ExitBackend, "repair the file, or run `satmux-flight node drop --forget` to forget this computer's record",
			"the lifecycle record of %s cannot be read, so nothing was changed: %v", k.App, k.Damaged)
	}
	if !k.Maker {
		return res, backend.Errf(backend.ExitUsage, "run `node update` on the computer that made it",
			"%s was made on another computer, which is the only one that updates it", k.App)
	}
	if f.Image == "" && (f.Version == "" || f.Version == "dev") {
		return res, backend.Errf(backend.ExitUsage, "install a release of satmux-flight, or set fly.image to the relay image to deploy",
			"this satmux-flight is a build without a version, so there is no release relay image to put on %s", k.App)
	}
	rows, err := f.appRows(ctx)
	if err != nil {
		return res, err
	}
	if f.idUnreadable(rows, k.App) || !f.sameApp(rows, k.App) {
		return res, keptRetained(k.App, rows)
	}
	want := f.image()
	have, err := f.relayImage(ctx, k.App)
	if err != nil {
		return res, err
	}
	res.RelayBefore, res.RelayAfter = have, have
	// An image built from a local binary has no tag to compare, so it is always put on.
	if f.Image == "build" || have != want {
		if err := f.deploy(ctx, k.App, regionOf(k.App)); err != nil {
			return res, err
		}
		res.RelayDeployed = true
		res.RelayAfter = want
	}
	pm, err := f.phoneMachine(ctx, k.App)
	if err != nil {
		return res, f.relayDone(res, err)
	}
	if pm != nil {
		res.PhoneBefore, res.PhoneAfter = pm.image, pm.image
		if pm.image != phone.Image {
			// A machine update changes the image and nothing else: the config secret, port, metadata and the
			// stopped state stay as they are.
			if r := f.run(ctx, slow, "", "machine", "update", pm.id, "-a", k.App, "--image", phone.Image, "--skip-start", "--yes"); r.err != nil {
				return res, f.relayDone(res, f.fail("fly machine update", r))
			}
			res.PhoneUpdated = true
			res.PhoneAfter = phone.Image
		}
	}
	return res, nil
}

// relayDone keeps a failure after the relay was deployed from hiding that it was.
func (f *Fly) relayDone(res UpdateResult, err error) error {
	if !res.RelayDeployed {
		return err
	}
	return backend.Errf(backend.ExitBackend, "run `satmux-flight node update` again to finish the sing-box machine",
		"the relay of %s was updated to %s, but the sing-box machine was not: %v", res.App, res.RelayAfter, err)
}
