package cli

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strings"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/connect"
)

// connectHub reaches the hub without starting it: the commands that only read or cancel report a hub that is down.
func connectHub(ctx context.Context) (*client.Client, error) {
	c, _, err := connectHubHello(ctx)
	return c, err
}

// connectHubHello is connectHub with what the hub said about itself.
func connectHubHello(ctx context.Context) (*client.Client, api.Hello, error) {
	o, err := connect.Options()
	if err != nil {
		return nil, api.Hello{}, &ExitError{Code: ExitUsage, Err: err}
	}
	c, res, err := client.Connect(ctx, o)
	if err != nil {
		return nil, api.Hello{}, &ExitError{Code: ExitUsage, Err: fmt.Errorf("hub: %s", describeDown(err))}
	}
	return c, res.Hello, nil
}

// ensureHub reaches the hub and, when its service is installed, starts it once (plan 3.4). `idem submit` uses it,
// as a push does.
func ensureHub(ctx context.Context) (*client.Client, error) {
	o, err := connect.EnsureOptions()
	if err != nil {
		return nil, &ExitError{Code: ExitUsage, Err: err}
	}
	c, _, err := client.Ensure(ctx, o)
	if err != nil {
		return nil, &ExitError{Code: ExitUsage, Err: fmt.Errorf("hub: %s", describeDown(err))}
	}
	return c, nil
}

var hexPrefix = regexp.MustCompile(`^[0-9a-fA-F]{7,64}$`)

// shaArg is the repo and commit an argument names. An empty argument is HEAD. A ref or sha this repo knows gives the
// repo's path and the full sha; a bare hex prefix this repo does not know is searched for across every repo.
func shaArg(arg string) (repo, sha string, err error) {
	ref := arg
	if ref == "" {
		ref = "HEAD"
	}
	if a, err := app.Open(".", io.Discard); err == nil {
		if full, err := a.Repo.Run("rev-parse", "--verify", "--end-of-options", ref+"^{commit}"); err == nil {
			return a.Repo.Dir, full, nil
		}
	}
	if hexPrefix.MatchString(arg) {
		return "", strings.ToLower(arg), nil
	}
	return "", "", &ExitError{Code: ExitUsage, Err: fmt.Errorf("%q is not a commit of this repo or a run id (r-...)", arg)}
}

// runsFor lists the hub's runs an argument names: a run id, or a sha (HEAD when empty). Oldest first.
func runsFor(ctx context.Context, c *client.Client, arg string) ([]api.Run, error) {
	if strings.HasPrefix(arg, "r-") {
		r, err := c.Get(ctx, arg)
		if err != nil {
			return nil, hubError(err)
		}
		return []api.Run{r}, nil
	}
	repo, sha, err := shaArg(arg)
	if err != nil {
		return nil, err
	}
	runs, err := c.List(ctx, repo, sha)
	if err != nil {
		return nil, hubError(err)
	}
	return runs, nil
}

// pickRun is the newest run an argument names, among those that pass keep (nil keeps all).
func pickRun(ctx context.Context, c *client.Client, arg string, keep func(api.Run) bool) (api.Run, error) {
	runs, err := runsFor(ctx, c, arg)
	if err != nil {
		return api.Run{}, err
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if keep == nil || keep(runs[i]) {
			return runs[i], nil
		}
	}
	what := arg
	if what == "" {
		what = "HEAD"
	}
	return api.Run{}, &ExitError{Code: ExitUsage, Err: fmt.Errorf("the hub has no matching run for %s (idem submit sends one)", what)}
}

// hubError wraps a hub call's failure as a command error.
func hubError(err error) error {
	return &ExitError{Code: ExitUsage, Err: fmt.Errorf("hub: %w", err)}
}

// positionOf is a run's place among the queued runs, 1 for the next to start; 0 when it is not waiting.
func positionOf(ctx context.Context, c *client.Client, id string) int {
	q, err := c.Queue(ctx)
	if err != nil {
		return 0
	}
	for i, r := range q.Queued {
		if r.ID == id {
			return i + 1
		}
	}
	return 0
}
