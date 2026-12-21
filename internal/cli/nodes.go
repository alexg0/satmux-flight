package cli

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/config"
	"github.com/alexg0/satmux-flight/internal/fly"
)

// collectEvery is how often `up` and `off` run the leftover collector: they are what a person waits on, and the
// collector reads Fly once for every leftover app.
const collectEvery = time.Hour

// collectLeftovers runs one pass of the leftover collector. With every > 0 it does nothing when a pass completed
// that recently. It deleted nothing when err is set.
func collectLeftovers(f *fly.Fly, every time.Duration) (fly.SweepReport, error) {
	if at, _, _, ok := f.LastSweep(); every > 0 && ok && time.Since(at) < every {
		return fly.SweepReport{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	defer cancel()
	return f.Sweep(ctx)
}

// quietCollect is the collector as `up` and `off` run it: a failure is said, never fatal.
func (a *App) quietCollect(cfg *config.Config, be backend.Backend) {
	f, ok := be.(*fly.Fly)
	if !ok {
		return
	}
	if _, err := collectLeftovers(f, collectEvery); err != nil {
		a.say(cfg, "the leftover collector could not run, so no leftover node was deleted: %v", err)
	}
}

// NodesCmd lists Fly nodes.
type NodesCmd struct {
	Delete bool `help:"Delete every leftover node (all but the current one). Asks first."`
	Yes    bool `short:"y" help:"Do not ask."`
}

// Run lists and optionally deletes.
func (n *NodesCmd) Run(a *App) error {
	cfg, err := a.load(map[string]string{"backend": "fly"})
	if err != nil {
		return err
	}
	be, _ := a.buildBackend(cfg)
	f := be.(*fly.Fly)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if err := f.Check(ctx); err != nil {
		return err
	}
	// The collector runs before the listing, so what is listed is what is left.
	rep, cerr := collectLeftovers(f, 0)
	if cerr != nil {
		a.say(cfg, "the leftover collector could not run, so no leftover node was deleted: %v", cerr)
	}
	for _, l := range rep.Left {
		fmt.Fprintf(a.Err, "collector left %s\n", l)
	}
	nodes, kept, err := f.Overview(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintln(a.Err, f.SweepSummary())
	in := bufio.NewReader(a.In)
	// yes accepts only y or yes; one reader serves both questions so a second answer typed ahead is not lost.
	yes := func() bool {
		ans, _ := in.ReadString('\n')
		s := strings.ToLower(strings.TrimSpace(ans))
		return s == "y" || s == "yes"
	}
	if n.Delete {
		if name, err := f.ExpiredProposal(ctx); err != nil {
			return err
		} else if name != "" {
			// Lifting the hold that stops a second create is its own confirmation, never implied by deleting leftovers.
			ok := n.Yes
			if !ok {
				again := "`up`"
				if fly.KeptNameRE.MatchString(name) {
					again = "`node keep`"
				}
				fmt.Fprintf(a.Err, "Fly never showed %s, which an earlier create tried to make. Forget it, so %s may create a new app? [y/N] ", name, again)
				ok = yes()
			}
			if ok {
				if err := f.ForgetUnconfirmed(ctx, name); err != nil {
					return err
				}
				a.printf("forgot the unconfirmed create of %s", name)
			}
		}
	}
	hasKept := printKept(a, f, ctx, kept)
	if len(nodes) == 0 {
		if !hasKept {
			fmt.Fprintln(a.Out, "no satmux nodes on this Fly account")
		}
		return nil
	}
	if hasKept { // with no kept node the listing is exactly what it was before kept nodes existed
		fmt.Fprintln(a.Out, "temporary and leftover nodes:")
	}
	var left []string
	var leftNodes []fly.Node
	for _, nd := range nodes {
		tag := "leftover"
		switch {
		case nd.Unverified:
			tag = "listed but unverified (an id is missing, so it cannot be told whether this tool made it)"
		case nd.Current:
			tag = "current"
		case nd.Owned:
			tag = "leftover (made by this tool)"
		default:
			tag = "leftover (not made by this tool: an older script or another computer)"
		}
		fmt.Fprintf(a.Out, "%s  %s\n", nd.App, tag)
		if nd.Leftover {
			left = append(left, nd.App)
			leftNodes = append(leftNodes, nd)
		}
	}
	if !n.Delete {
		if len(left) > 0 {
			a.printf("%d leftover node(s) cost up to about $4 a month each; `satmux-flight nodes --delete` removes them", len(left))
		}
		return nil
	}
	if len(left) == 0 {
		a.printf("nothing to delete")
		return nil
	}
	if !n.Yes {
		fmt.Fprintf(a.Err, "Delete %s? [y/N] ", strings.Join(left, ", "))
		if !yes() {
			return &exitError{backend.ExitUsage, fmt.Errorf("nothing deleted")}
		}
	}
	// DeleteLeftovers says "deleted <app>" for each app as it goes, so nothing more is printed here.
	_, err = f.DeleteLeftovers(ctx, leftNodes)
	return err
}

// printKept prints the kept node apart from the temporary ones, and says whether there was anything to print.
// No kept node is ever listed as a leftover, so `nodes --delete` cannot offer it; `node drop` deletes one.
func printKept(a *App, f *fly.Fly, ctx context.Context, k fly.KeptState) bool {
	printed := false
	if k.Recorded != nil {
		printed = true
		state := "kept (made or imported by this computer)"
		switch {
		case k.Unverified:
			state = "kept, but listed on Fly with an id that cannot be verified"
		case k.Replaced:
			state = "recorded here, but the app with that name is a different one (`satmux-flight node drop --forget` forgets the record; nothing is deleted)"
		case !k.OnFly:
			state = "recorded here but not in this login's list (log in to the account that made it, or `satmux-flight node drop --forget` to forget the record)"
		}
		fmt.Fprintf(a.Out, "kept node:\n%s  %s\n", k.Recorded.App, state)
		if k.Recorded.Damaged != nil {
			fmt.Fprintf(a.Out, "  expiry unknown: its lifecycle record cannot be trusted (%v); it is not used or exported until `satmux-flight node drop --forget` clears it\n", k.Recorded.Damaged)
		} else if k.Recorded.Unconfirmed {
			fmt.Fprintf(a.Out, "  expiry unknown: %v; it is not used or exported until then\n", k.Recorded.ExpiryUnknown())
		}
		if k.OnFly {
			end := "expires " + expiryText(k.Recorded.Expires)
			if k.Recorded.ExpiryUnknown() != nil {
				end = "expiry unknown"
			} else if k.Recorded.Expired(time.Now()) {
				end = "EXPIRED at " + expiryText(k.Recorded.Expires) + " and no longer used"
			}
			fmt.Fprintf(a.Out, "  %s port %d, machine %s; %s; %s; `satmux-flight node drop` deletes it now\n", k.Recorded.Host, k.Recorded.Port, f.KeptMachine(ctx, k.Recorded.App), fly.KeptIdleCost, end)
			if img := f.KeptRelayImage(ctx, k.Recorded.App); img != "" {
				line := "  relay image " + img
				if note := f.RelayVersionNote(img); note != "" {
					line += "; " + note + "; `satmux-flight node update` puts this version on it"
					if !k.Recorded.Maker {
						line += " (run it on the computer that made the node)"
					}
				}
				fmt.Fprintln(a.Out, line)
			}
		}
	}
	for _, o := range k.Others {
		printed = true
		fmt.Fprintf(a.Out, "kept node not recorded on this computer:\n%s  (made on another computer, which deletes it at its expiry, or any computer a day after; `satmux-flight node import <bundle>` shares it, `satmux-flight node drop` deletes it now)\n", o)
	}
	if printed {
		fmt.Fprintln(a.Out)
	}
	return printed
}
