package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/runner"
)

// prepare gets the run ready before the first job: the config at the commit reads and its minimum idem is met, Docker
// answers, and the gate image is on this machine. The sync path stops at a missing image ("the hooks never pull");
// the hub pulls it, bounded by Options.PullTimeout, and tells the run's log while it does (owner decision 7).
// It returns nil when the run can go on, else the verdict that ends it.
func (w *Worker) prepare(ctx context.Context, a *app.App, sha string, p *progress) *api.Verdict {
	c, err := a.Config(sha)
	if err == nil {
		err = a.CheckVersion(c)
	}
	if err == nil && !c.Image.Pinned() {
		err = fmt.Errorf("%w: run `idem image bump`", runner.ErrNotPinned)
	}
	if err != nil {
		v := fromError(err, false)
		return &v
	}
	// One question to Docker, not two: a hiccup between them, or a cancel, must not read as a setup error.
	platform, err := a.Docker.ServerPlatform(ctx)
	if err != nil {
		v := dockerDown(ctx, err)
		return &v
	}
	ref, err := app.ImageRefFor(c, platform)
	if err != nil {
		v := fromError(err, false)
		return &v
	}
	if a.Docker.HasImage(ctx, ref) {
		return nil
	}
	return w.pull(ctx, a, ref, p)
}

func dockerDown(ctx context.Context, err error) api.Verdict {
	if ctx.Err() != nil {
		return notTested("interrupted", "the run was stopped")
	}
	return notTested("docker-down", "Docker is not answering: "+err.Error())
}

// pull pulls ref, and says so first. A pull that fails or runs out of time is not tested: the network may be back, or
// the registry. A pull the run's end stopped is no verdict at all.
func (w *Worker) pull(ctx context.Context, a *app.App, ref string, p *progress) *api.Verdict {
	p.v.Progress("pulling image " + ref)
	pctx, cancel := context.WithTimeout(ctx, w.o.PullTimeout)
	defer cancel()
	var said tail
	err := a.Docker.Pull(pctx, ref, &said)
	switch {
	case err == nil:
		return nil
	case ctx.Err() != nil:
		v := notTested("interrupted", "the run was stopped")
		return &v
	case errors.Is(pctx.Err(), context.DeadlineExceeded):
		v := notTested("image-pull", fmt.Sprintf("pulling the image took longer than %s", w.o.PullTimeout))
		return &v
	}
	why := said.last()
	if why == "" {
		why = err.Error()
	}
	v := notTested("image-pull", "could not pull the image: "+why)
	return &v
}

// tail keeps the end of what was written to it, to read the last line from: what docker said before it failed.
type tail struct {
	mu  sync.Mutex
	buf []byte
}

const tailSize = 4096

func (t *tail) Write(b []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, b...)
	if len(t.buf) > tailSize {
		t.buf = t.buf[len(t.buf)-tailSize:]
	}
	return len(b), nil
}

// last is the last line with something on it.
func (t *tail) last() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	lines := strings.Split(string(t.buf), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if s := strings.TrimSpace(lines[i]); s != "" {
			return s
		}
	}
	return ""
}
