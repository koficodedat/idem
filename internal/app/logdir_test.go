package app

import (
	"context"
	"path/filepath"
	"testing"
)

// A run says where its job logs go before any job starts, so the hub can show them while the job runs.
func TestRunTellsTheLogDirBeforeItsFirstJob(t *testing.T) {
	work, sha := targetRepo(t, targetConfig)
	a, _ := targetApp(t, work, newTargetHub(t, sha), &fakeTarget{})
	var told []string
	out, err := a.Run(context.Background(), RunOptions{Sha: sha, Native: true, Logs: func(dir string) { told = append(told, dir) }})
	if err != nil {
		t.Fatal(err)
	}
	if len(told) != 1 {
		t.Fatalf("told %q, want one log dir", told)
	}
	want := filepath.Dir(out.Result.Jobs[0].LogPath)
	if told[0] != want {
		t.Errorf("told %q, the job's log is in %q", told[0], want)
	}
}
