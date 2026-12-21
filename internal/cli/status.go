package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"runtime"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/client"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/hiddify"
	"github.com/alexg0/satmux-flight/internal/phone"
	"github.com/alexg0/satmux-flight/internal/route"
)

// StatusCmd prints the whole picture.
type StatusCmd struct {
	JSON bool `help:"Print JSON on stdout."`
}

type statusOut struct {
	Client           *client.Status `json:"client,omitempty"`
	ClientError      string         `json:"client_error,omitempty"`
	Backend          string         `json:"backend"`
	Node             string         `json:"node,omitempty"`
	NodeError        string         `json:"node_error,omitempty"`
	ClientUnverified string         `json:"client_unverified,omitempty"`
	SessionUnknown   string         `json:"session_unknown,omitempty"` // the session record cannot be read, so which client and node are this session's is unknown
	RoutingOn        bool           `json:"routing_on"`
	LocalProxy       []string       `json:"local_proxies,omitempty"`
	LocalProxyError  string         `json:"local_proxy_error,omitempty"` // some service's settings could not be read, so "none" is unknown
	AutoOff          string         `json:"auto_off,omitempty"`
	ClientKind       string         `json:"client_kind"`
	Hiddify          *hiddifyStatus `json:"hiddify,omitempty"`
}

// hiddifyStatus is what status and doctor say about Hiddify when it is the client.
type hiddifyStatus struct {
	Mode          string `json:"mode"`
	Version       string `json:"version"`
	InstallError  string `json:"install_error,omitempty"`
	Server        string `json:"server,omitempty"` // the node's sing-box port, host:8444
	ServerAnswers bool   `json:"server_answers"`   // a connection to it was accepted
	ServerError   string `json:"server_error,omitempty"`
}

// serverDialTimeout is how long status and doctor wait for a node's sing-box port: a stopped machine wakes on the
// connection. Tests shorten it.
var serverDialTimeout = 6 * time.Second

// hiddifyInfo reads the install and, when a session is recorded, asks the node's sing-box port. Dialing the port
// wakes a stopped machine, which a Hiddify session is using anyway.
func hiddifyInfo(cfg *config.Config) *hiddifyStatus {
	h := &hiddifyStatus{Mode: cfg.Get("hiddify.mode"), Version: "unknown"}
	if in, err := hiddify.Locate(hiddifyEnv(), h.Mode, cfg.Get("hiddify.path")); err != nil {
		h.InstallError = err.Error()
	} else {
		h.Version = in.Version
	}
	if sess := readSession(cfg.Paths.State); sess != nil && sess.Addr != "" {
		if host, _, err := net.SplitHostPort(sess.Addr); err == nil {
			h.Server = relayAddr(host, phone.Port)
			c, derr := net.DialTimeout("tcp", h.Server, serverDialTimeout)
			if derr != nil {
				h.ServerError = derr.Error()
			} else {
				c.Close()
				h.ServerAnswers = true
			}
		}
	}
	return h
}

func (h *hiddifyStatus) text(cfg *config.Config) string {
	v := "Hiddify " + h.Version
	if h.InstallError != "" {
		v = "Hiddify NOT FOUND (" + h.InstallError + ")"
	}
	srv := "no node recorded"
	switch {
	case h.Server != "" && h.ServerAnswers:
		srv = "server port " + h.Server + " answers"
	case h.Server != "":
		srv = "server port " + h.Server + " does not answer (" + h.ServerError + ")"
	}
	return fmt.Sprintf("%s, %s mode, %s", v, h.Mode, srv)
}

// Run prints status. It exits 0 whatever it finds: a missing client is a fact to report, not a failure.
func (s *StatusCmd) Run(a *App) error {
	cfg, err := a.loadActive(nil)
	if err != nil {
		return err
	}
	var o statusOut
	o.Backend = cfg.Get("backend")
	o.ClientKind = clientLabel(cfg)
	if hiddifyClient(cfg) {
		o.Hiddify = hiddifyInfo(cfg)
	}
	// With no readable record there are no pins: whatever answers on the default ports or whatever the default
	// backend lists is not known to be this session's, so neither is read or presented as it.
	if _, serr := readSessionStrict(cfg.Paths.State); serr != nil {
		o.SessionUnknown = serr.Error()
		o.Backend = "unknown"
	}
	// Neither the listener nor the backend is contacted: without pins there is no way to say which is this
	// session's, and building a plugin backend would already run it.
	if o.SessionUnknown != "" {
	} else if appMode(cfg) {
		// The Hiddify app is not this tool's process: whether it is connected is told by the node's port.
	} else if st, verified, err := ownedStatus(cfg); err == nil {
		o.Client = &st
		if !verified {
			o.ClientUnverified = unverifiedNote
		}
	} else {
		o.ClientError = err.Error()
	}
	var be backend.Backend
	err = errors.New("no pins")
	if o.SessionUnknown == "" {
		be, err = a.buildBackend(cfg)
	}
	if err == nil {
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
		defer cancel()
		if n, err := be.Status(ctx); err != nil {
			o.NodeError = err.Error()
		} else {
			o.Node = n
		}
	}
	o.RoutingOn = router(cfg, a).Active()
	// System proxies exist only on macOS; elsewhere networksetup is absent and that is not a failure.
	if macProxySettings {
		var lerr error
		o.LocalProxy, lerr = route.LocalProxies(proxyPorts(cfg))
		if lerr != nil {
			o.LocalProxyError = lerr.Error()
		}
	}
	if dl := readInt(stPath(cfg, "deadline")); dl > 0 {
		left := time.Until(time.Unix(dl, 0))
		o.AutoOff = fmt.Sprintf("%s (%s left)", time.Unix(dl, 0).Format("2006-01-02 15:04 MST"), left.Round(time.Second))
	}
	if s.JSON {
		enc := json.NewEncoder(a.Out)
		enc.SetIndent("", "  ")
		return enc.Encode(o)
	}
	w := a.Out
	if o.SessionUnknown != "" {
		fmt.Fprintf(w, "client:   UNKNOWN: the session record cannot be read (%s), so which client is this session's is not known\n", o.SessionUnknown)
		fmt.Fprintf(w, "node:     UNKNOWN: no pins, so no backend is addressed. %s\n", unreadableHint(cfg))
	} else if appMode(cfg) {
		fmt.Fprintf(w, "client:   %s: %s\n", o.ClientKind, o.Hiddify.text(cfg))
		fmt.Fprintln(w, "          connect and disconnect in the Hiddify app; `satmux-flight off` asks you to disconnect before it ends the node")
	} else if o.Client != nil && coreMode(cfg) {
		state := "UP"
		if o.ClientUnverified != "" {
			state = "UNVERIFIED (" + o.ClientUnverified + ")"
		}
		fmt.Fprintf(w, "client:   %s, %s on %s: %s\n", state, o.ClientKind, httpAddr(cfg), o.Hiddify.text(cfg))
	} else if o.Client != nil {
		c := o.Client
		var rtts []string
		for _, cs := range c.Carriers {
			if cs.Up {
				rtts = append(rtts, fmt.Sprintf("%.0fms", cs.RTTms))
			} else {
				rtts = append(rtts, "down")
			}
		}
		state := "UP"
		if o.ClientUnverified != "" {
			state = "UNVERIFIED (an answer, not confirmed as this session's client; the figures are what it reports)"
		}
		fmt.Fprintf(w, "client:   %s, relay %s, carriers %d/%d (%s), saved %.0f%% of bytes, %d fetches %d tunnels %d errors\n",
			state, c.Relay, c.CarriersUp, len(c.Carriers), strings.Join(rtts, " "), c.SavedPercent, c.Fetches, c.Tunnels, c.Errors)
		if o.ClientUnverified != "" {
			fmt.Fprintf(w, "          %s\n", o.ClientUnverified)
		}
	} else {
		fmt.Fprintln(w, "client:   DOWN (start it with `satmux-flight up`)")
		if o.Hiddify != nil {
			fmt.Fprintf(w, "          %s: %s\n", o.ClientKind, o.Hiddify.text(cfg))
		}
	}
	switch {
	case o.SessionUnknown != "":
	case o.NodeError != "":
		fmt.Fprintf(w, "node:     could not read: %s\n", o.NodeError)
	case o.Node != "":
		fmt.Fprintf(w, "%s: %s\n", o.Backend, strings.ReplaceAll(o.Node, "\n", "\n          "))
	}
	state := "off"
	if o.RoutingOn {
		state = "ON (settings saved; `satmux-flight off` restores them)"
	}
	fmt.Fprintf(w, "routing:  %s\n", state)
	if o.LocalProxyError != "" {
		fmt.Fprintf(w, "warning:  could not read every service's proxy settings, so proxies may be on that are not listed: %s\n", o.LocalProxyError)
	}
	if len(o.LocalProxy) > 0 && o.Client == nil && o.SessionUnknown == "" {
		eligible, eligErr := route.LocalProxiesFor(proxyPorts(cfg), append([]string{}, recordedServices(cfg)...))
		if eligErr != nil && len(eligible) == 0 {
			fmt.Fprintf(w, "warning:  a proxy points at this Mac and whether it can be cleaned up could not be checked: %v\n          run `satmux-flight off` again\n", eligErr)
		} else if len(eligible) > 0 {
			fmt.Fprintf(w, "warning:  a proxy points at this Mac but the client is not running: %s\n          run `satmux-flight off`\n", strings.Join(eligible, "; "))
		} else {
			fmt.Fprintf(w, "note:     a proxy on this tool's port is set, but no session of this tool recorded setting it; it will be left alone: %s\n", strings.Join(o.LocalProxy, "; "))
		}
	}
	if o.AutoOff != "" {
		fmt.Fprintf(w, "auto-off: %s\n", o.AutoOff)
	} else {
		fmt.Fprintln(w, "auto-off: none armed")
	}
	return nil
}

// macProxySettings is true where system proxy settings exist to be read. It is a variable so a test can stand in
// for another platform.
var macProxySettings = runtime.GOOS == "darwin"
