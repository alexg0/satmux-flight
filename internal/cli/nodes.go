package cli

import (
	"bufio"
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/alexg0/satmux-flight/internal/backend"
	"github.com/alexg0/satmux-flight/internal/fly"
)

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
	nodes, err := f.Nodes(ctx)
	if err != nil {
		return err
	}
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
				fmt.Fprintf(a.Err, "Fly never showed %s, which an earlier `up` tried to create. Forget it, so `up` may create a new app? [y/N] ", name)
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
	if len(nodes) == 0 {
		fmt.Fprintln(a.Out, "no satmux nodes on this Fly account")
		return nil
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
	gone, err := f.DeleteLeftovers(ctx, leftNodes)
	for _, g := range gone {
		a.printf("deleted %s", g)
	}
	return err
}
