package worker

import (
	"testing"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/load"
)

// Every run of a worker attaches to one machine poll: the worker owns it, so six runs ask Docker as often as one.
func TestAWorkerOwnsOneMachinePollForItsRuns(t *testing.T) {
	w := New(Options{StateDir: t.TempDir(), Docker: &docker.CLI{Host: "test"}})
	if w.o.Shared == nil || w.o.Shared.Readings == nil {
		t.Fatal("a worker made without a shared poll")
	}
	given := load.NewShared(nil, nil)
	w = New(Options{StateDir: t.TempDir(), Docker: &docker.CLI{Host: "test"}, Shared: given})
	if w.o.Shared != given {
		t.Error("the poll the caller gave was replaced")
	}
}
