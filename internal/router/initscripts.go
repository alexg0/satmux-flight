package router

import (
	"fmt"
	"strconv"
	"strings"
)

// goMemLimit is each program's soft heap limit on the router.
var goMemLimit = map[string]string{"satmux-flight-client": "40MiB", "satmux-flight-singbox": "60MiB"}

// InitScript is the procd init script of one service. They are plain /etc/rc.common scripts that `install`
// never enables, so none starts at boot: `up` starts them and a restart leaves them stopped.
func InitScript(service string, s Settings) (string, error) {
	var command string
	respawn := true
	switch service {
	case "satmux-flight-client":
		command = fmt.Sprintf("%s run --bundle %s --carriers %d --socks %s --http %s", SatmuxBin, BundlePath, s.Carriers, s.Socks, s.HTTP)
	case "satmux-flight-singbox":
		command = fmt.Sprintf("%s run -c %s", SingboxBin, SingboxConf)
	case "satmux-flight-timer":
		command = SatmuxBin + " _router timer"
		respawn = false // the timer ends itself after turning the router off
	default:
		return "", fmt.Errorf("no service named %q", service)
	}
	var b strings.Builder
	b.WriteString("#!/bin/sh /etc/rc.common\n")
	fmt.Fprintf(&b, "# %s: installed by `satmux-flight router install`, started and stopped by `router up` and `router off`.\n", service)
	b.WriteString("# It is never enabled at boot.\n")
	b.WriteString("USE_PROCD=1\nSTART=99\nSTOP=1\n\nstart_service() {\n\tprocd_open_instance\n")
	fmt.Fprintf(&b, "\tprocd_set_param command %s\n", command)
	if service != "satmux-flight-timer" {
		// A Beryl AX has about 140 MB free beside its own services, and a client at its default Go heap was
		// killed by the kernel's out-of-memory killer once sing-box ran too; a soft limit makes the collector keep
		// each program near its share.
		b.WriteString("\tprocd_set_param env GOGC=50 GOMEMLIMIT=" + goMemLimit[service] + "\n")
	}
	if respawn {
		// Restart a crash up to five times an hour, waiting five seconds; a crash loop then stays stopped.
		b.WriteString("\tprocd_set_param respawn " + strconv.Itoa(3600) + " 5 5\n")
	}
	b.WriteString("\tprocd_set_param stdout 1\n\tprocd_set_param stderr 1\n\tprocd_close_instance\n}\n")
	return b.String(), nil
}
