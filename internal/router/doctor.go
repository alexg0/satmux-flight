package router

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/doctor"
	"github.com/alexg0/satmux-flight/internal/fly"
)

// Doctor checks a configured router from the inside. Each failure comes with the command that fixes it.
func (d *Device) Doctor(ctx context.Context, version string) []doctor.Result {
	var rs []doctor.Result
	add := func(l doctor.Level, name, detail, fix string) {
		rs = append(rs, doctor.Result{Level: l, Name: name, Detail: detail, Fix: fix})
	}
	const reinstall = "satmux-flight router install"
	s, err := d.loadSettings()
	if err != nil {
		add(doctor.Fail, "router settings", err.Error(), reinstall)
		return rs
	}
	add(doctor.OK, "satmux-flight on the router", version, "")

	if out, err := d.Exec(ctx, "", SingboxBin, "version"); err != nil {
		add(doctor.Fail, "sing-box", err.Error(), reinstall)
	} else if first := strings.SplitN(strings.TrimSpace(string(out)), "\n", 2)[0]; !strings.HasSuffix(first, SingboxVersion) {
		add(doctor.Warn, "sing-box", first+" is not the "+SingboxVersion+" this program was written for", reinstall)
	} else {
		add(doctor.OK, "sing-box", first, "")
	}

	switch fi, err := os.Stat(d.p(BundlePath)); {
	case err != nil:
		add(doctor.Fail, "node bundle", err.Error(), reinstall)
	case fi.Mode().Perm()&0o077 != 0:
		add(doctor.Fail, "node bundle", fmt.Sprintf("mode %04o lets other users read the relay token", fi.Mode().Perm()), "chmod 600 "+BundlePath)
	default:
		b, err := fly.ReadBundle(d.p(BundlePath))
		switch {
		case err != nil:
			add(doctor.Fail, "node bundle", err.Error(), reinstall)
		case !d.Now().Before(time.Unix(b.Expires, 0)):
			add(doctor.Fail, "node bundle", "the kept node expired at "+time.Unix(b.Expires, 0).Format(time.RFC3339), "satmux-flight node extend, then satmux-flight router install")
		case time.Unix(b.Expires, 0).Sub(d.Now()) < 48*time.Hour:
			add(doctor.Warn, "node bundle", "the kept node expires at "+time.Unix(b.Expires, 0).Format(time.RFC3339), "satmux-flight node extend, then satmux-flight router install")
		default:
			add(doctor.OK, "node bundle", b.App+", mode 0600", "")
		}
	}

	var missing, boot []string
	for _, svc := range Services {
		if _, err := os.Stat(d.p(InitPath(svc))); err != nil {
			missing = append(missing, svc)
		}
	}
	if links, _ := filepath.Glob(d.p("/etc/rc.d/*satmux-flight*")); len(links) > 0 {
		for _, l := range links {
			boot = append(boot, filepath.Base(l))
		}
	}
	switch {
	case len(missing) > 0:
		add(doctor.Fail, "services", "missing "+strings.Join(missing, ", "), reinstall)
	case len(boot) > 0:
		add(doctor.Fail, "services at boot", "enabled at boot: "+strings.Join(boot, ", "), reinstall)
	default:
		add(doctor.OK, "services", "installed and not enabled at boot", "")
	}

	if fw, err := d.firewall(s); err != nil {
		add(doctor.Fail, "firewall", err.Error(), "")
	} else {
		add(doctor.OK, "firewall", "rules will be added with "+fw, "")
	}
	if dir, err := d.dnsmasqDir(); err != nil {
		add(doctor.Fail, "dnsmasq", err.Error(), "")
	} else {
		add(doctor.OK, "dnsmasq", "reads extra files from "+dir, "")
	}
	if up := d.upstreamDNS(); up == "" && s.Upstream == "" {
		add(doctor.Warn, "upstream DNS", "the router has none yet, so `up` cannot start", "join the Wi-Fi and pass its sign-in page")
	} else {
		add(doctor.OK, "upstream DNS", firstNonEmpty(s.Upstream, up), "")
	}

	st := d.Status(ctx, version)
	switch {
	case st.Up:
		add(doctor.OK, "router mode", fmt.Sprintf("on, %d of %d carriers up", st.Carriers, st.Wanted), "")
	case st.Partial:
		add(doctor.Fail, "router mode", "only some firewall rules are present, so LAN connections may go nowhere", "satmux-flight router off")
	case st.Rules || st.DNS:
		add(doctor.Fail, "router mode", "rules or the dnsmasq file are present but a service is not running, so LAN connections go nowhere", "satmux-flight router off")
	case st.Client || st.Singbox:
		add(doctor.Warn, "router mode", "a service is running but the rules are not there (a firewall reload removes them)", "satmux-flight router up, or router off")
	default:
		add(doctor.OK, "router mode", "off", "")
	}
	return rs
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
