package worker

import (
	"context"
	"fmt"
	"testing"

	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/ui"
)

// gatedView is a core.View that is also the hub's gate on the heavy lane.
type gatedView struct{ *recView }

func (gatedView) Turn(context.Context, string, func(string)) (func(), error) {
	return func() {}, nil
}

var _ core.Gate = gatedView{}

// stagedView is a core.View that is also told which job began.
type stagedView struct {
	*recView
	stages []string
}

func (v *stagedView) Stage(done, total int, job string) {
	v.stages = append(v.stages, fmt.Sprintf("%d/%d %s", done, total, job))
}

var _ core.Staged = (*stagedView)(nil)

// The hub's view is told each job that begins, with how many have ended, so its status can say so.
func TestProgressTellsAStagedViewWhichJobBegan(t *testing.T) {
	v := &stagedView{recView: &recView{}}
	p := newProgress(v, newTick().now)
	p.planned(threeJobs())(false)
	p.Started("a")
	p.Started("b")
	p.Done(ui.Job{Name: "a", OK: true})
	p.Started("c")
	want := []string{"0/3 a", "0/3 b", "1/3 c"}
	if fmt.Sprint(v.stages) != fmt.Sprint(want) {
		t.Errorf("stages %v, want %v", v.stages, want)
	}
	if v.started != 1 {
		t.Errorf("Started was called %d times, want once", v.started)
	}
}

// A view that does not take stages is not an error: a hub with policy fifo and the tests' views.
func TestProgressWithAPlainViewSendsNoStages(t *testing.T) {
	v := &recView{}
	p := newProgress(v, newTick().now)
	p.planned(threeJobs())(false)
	p.Started("a")
	if v.started != 1 {
		t.Errorf("started %d", v.started)
	}
}
