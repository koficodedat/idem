package core_test

import (
	"context"
	"testing"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// logWorker tells the hub where its job logs go, as the real worker does, and passes.
type logWorker struct{ dir string }

func (w logWorker) Run(_ context.Context, _ api.Run, v core.View) api.Verdict {
	if l, ok := v.(core.Logged); ok {
		l.LogDir(w.dir)
	}
	v.Started()
	return api.Verdict{Kind: api.VerdictPass}
}

func pageLink(id string) string { return "http://127.0.0.1:7717/r/" + id }

// The log directory a worker reports is kept on the run, on disk, so the page and `idem watch` find the logs after a
// restart.
func TestTheLogDirIsKeptOnTheRun(t *testing.T) {
	for name, set := range map[string]policy.Settings{"fifo": policy.DefaultSettings(), "fair": {Cap: 2, Fair: true}} {
		t.Run(name, func(t *testing.T) {
			r := newRig(t, set)
			r.custom = logWorker{dir: "/w/alpha/.git/idem/logs/" + hex40("a") + "/20261208-140000-ab"}
			r.restart()
			r.submit(sub("a", "feat", "1"))
			r.settle()
			if got := r.get("a").LogDir; got != "/w/alpha/.git/idem/logs/"+hex40("a")+"/20261208-140000-ab" {
				t.Fatalf("log dir %q", got)
			}
			r.restart() // the run file is what a restarted hub reads
			if got := r.get("a").LogDir; got == "" {
				t.Fatal("the log dir did not survive a restart")
			}
			r.noErrors()
		})
	}
}

// With the page on, every status of a run links to it; with the page off none does.
func TestStatusesLinkToTheRunPage(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1, Fair: true})
	r.pageURL = pageLink
	r.restart()
	run := r.submit(sub("a", "feat", "1"))
	r.settle()
	posts := r.gh.Accepted(hex40("a"))
	if len(posts) == 0 {
		t.Fatal("no posts")
	}
	for _, p := range posts {
		if p.TargetURL != pageLink(run.ID) {
			t.Errorf("%s post links to %q, want %q", p.Kind, p.TargetURL, pageLink(run.ID))
		}
	}
}

func TestStatusesHaveNoLinkWhenThePageIsOff(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 1, Fair: true})
	r.submit(sub("a", "feat", "1"))
	r.settle()
	for _, p := range r.gh.Accepted(hex40("a")) {
		if p.TargetURL != "" {
			t.Errorf("%s post links to %q with the page off", p.Kind, p.TargetURL)
		}
	}
}
