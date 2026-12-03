package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sched"
)

func TestQueuedRunsFiltersByRepoButKeepsTheGlobalPosition(t *testing.T) {
	state := t.TempDir()
	a := &App{Repo: &git.Repo{Dir: "/work/gamma"}, StateDir: state, Docker: &docker.CLI{Bin: "/nonexistent/docker"}}
	st := sched.Store{Dir: filepath.Join(state, "sched")}
	for i, repo := range []string{"delta", "gamma", "beta", "gamma"} {
		if _, err := st.Ticket(context.Background(), lock.Holder{PID: os.Getpid(), RunID: string(rune('a' + i)), Repo: repo, Sha: "abcdef0123"}); err != nil {
			t.Fatal(err)
		}
	}
	q := a.QueuedRuns()
	if len(q) != 2 || q[0].Position != 2 || q[1].Position != 4 || q[0].Repo != "gamma" {
		t.Errorf("%+v", q)
	}
}
