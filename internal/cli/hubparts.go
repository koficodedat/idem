package cli

import (
	"context"
	"errors"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/config"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/server"
)

// HubParts are the pieces of the hub that touch the outside world: the worker that runs a run, the poster that sends
// statuses to GitHub, the deep checks of a submission and the hub's self-checks. `idem hub run` builds them with
// newHubParts and hands them to the daemon.
type HubParts struct {
	Worker    core.Worker
	Poster    core.Poster
	Validator server.Validator   // nil: no deep checks yet
	Checks    func() []api.Check // nil: no self-checks yet
}

// newHubParts builds the parts for one hub run. cfg is the parsed hub.yml; stateDir is the hub's state directory.
//
// TODO(worker): this is the seam. The worker PR replaces the body with the real parts:
//
//	return HubParts{Worker: worker.New(...), Poster: gh.NewPoster(...)}, nil
//
// and the hook PR adds its Validator. Until then the hub has stand-ins, so the daemon, the socket and the queue can
// be built and tried on their own. A hub built with the stand-ins ends every run in error and never posts.
var newHubParts = func(config.Config, string) (HubParts, error) {
	return HubParts{Worker: noWorker{}, Poster: noPoster{}}, nil
}

// noWorker is the stand-in worker: it gives no verdict but an error that says why.
type noWorker struct{}

func (noWorker) Run(_ context.Context, _ api.Run, view core.View) api.Verdict {
	view.Started()
	return api.Verdict{Kind: api.VerdictError, Reason: "no-worker", Detail: "this idem build has no hub worker yet"}
}

// noPoster is the stand-in poster: it never delivers, so every status waits in the outbox.
type noPoster struct{}

func (noPoster) Post(context.Context, api.OutboxEntry) (int, error) {
	return 0, errors.New("this idem build has no GitHub poster yet")
}
