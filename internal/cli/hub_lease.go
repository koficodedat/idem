package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/koficodedat/idem/internal/hub/connect"
	"github.com/koficodedat/idem/internal/hub/lease"
	"github.com/koficodedat/idem/internal/load"
)

// hubLeaser looks for the hub for a host command (`idem lock`, `idem run --native`). It starts nothing and gives up after
// 300 ms, and the hub need not be on for the repo: a command that asks for a lease only joins the hub's order. It returns
// nil, with nothing said, when no hub answers or the hub does not speak this protocol or does not know leases; the command
// then uses the scheduler's files exactly as before (design §4.10).
func hubLeaser(ctx context.Context, label, cwd string, stderr io.Writer) load.Leaser {
	opts, err := connect.Options()
	if err != nil {
		return nil
	}
	g := lease.Open(ctx, lease.Options{Client: opts, Label: label, Cwd: cwd, Note: func(s string) { fmt.Fprintln(stderr, s) }})
	if g == nil {
		return nil // a nil *Gate in an interface would not be nil
	}
	return g
}
