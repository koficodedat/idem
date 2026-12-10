package app

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
)

// landedHub is a hub that only records POST /v1/landed. delay makes it slow to answer.
func landedHub(t *testing.T, delay time.Duration) (string, chan api.LandedRequest) {
	t.Helper()
	d, err := os.MkdirTemp("", "inl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(d) })
	got := make(chan api.LandedRequest, 8)
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/landed", func(w http.ResponseWriter, r *http.Request) {
		var req api.LandedRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		got <- req
		time.Sleep(delay)
		_, _ = w.Write([]byte("{}"))
	})
	sock := filepath.Join(d, "hub.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	hs := &http.Server{Handler: mux}
	go hs.Serve(ln)
	t.Cleanup(func() { hs.Close() })
	return sock, got
}

// moved is the stdin git gives reference-transaction when origin/feature-x moves to sha.
func moved(sha string) string {
	return zeros + " " + sha + " refs/remotes/origin/feature-x\n"
}

func landedRepo(t *testing.T, register bool) (*hubrig.Repo, *App) {
	t.Helper()
	repo := hubrig.NewRepo(t, map[string]string{"a": "a"})
	if register {
		repo.Register()
	}
	a, err := Open(repo.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	return repo, a
}

func makeRunsDir(t *testing.T, repo *hubrig.Repo) {
	t.Helper()
	if err := os.MkdirAll(repo.RunsDir(repo.Head()), 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestReferenceTransactionNudgesTheHubWithTheRemoteAndSha(t *testing.T) {
	sock, got := landedHub(t, 0)
	useHub(t, fastEnsure(sock))
	repo, a := landedRepo(t, true)
	makeRunsDir(t, repo)
	if code := a.ReferenceTransaction(context.Background(), "committed", strings.NewReader(moved(repo.Head()))); code != 0 {
		t.Fatalf("exit %d", code)
	}
	select {
	case req := <-got:
		if req.Sha != repo.Head() || req.Remote != "origin" {
			t.Errorf("nudge %+v", req)
		}
	default:
		t.Fatal("the hub got no nudge")
	}
}

func TestNoRunsDirectoryMeansNoNudge(t *testing.T) {
	noHub(t)
	repo, a := landedRepo(t, true)
	a.ReferenceTransaction(context.Background(), "committed", strings.NewReader(moved(repo.Head())))
}

func TestARepoNotInHubModeIsNeverNudged(t *testing.T) {
	noHub(t)
	repo, a := landedRepo(t, false)
	makeRunsDir(t, repo)
	a.ReferenceTransaction(context.Background(), "committed", strings.NewReader(moved(repo.Head())))
}

func TestIdemSyncTurnsTheNudgeOff(t *testing.T) {
	t.Setenv("IDEM_SYNC", "1")
	noHub(t)
	repo, a := landedRepo(t, true)
	makeRunsDir(t, repo)
	a.ReferenceTransaction(context.Background(), "committed", strings.NewReader(moved(repo.Head())))
}

func TestAnUncommittedTransactionIsNotNudged(t *testing.T) {
	noHub(t)
	repo, a := landedRepo(t, true)
	makeRunsDir(t, repo)
	a.ReferenceTransaction(context.Background(), "prepared", strings.NewReader(moved(repo.Head())))
}

// movedAll is the stdin of one transaction that moves several remote-tracking refs.
func movedAll(shas ...string) string {
	var b strings.Builder
	for i, sha := range shas {
		b.WriteString(zeros + " " + sha + " refs/remotes/origin/b" + string(rune('a'+i)) + "\n")
	}
	return b.String()
}

// Several refs moving in one transaction share one dial and one second: git waits for the hook once.
func TestOneTransactionNudgesEveryShaWithinOneBudget(t *testing.T) {
	repo, a := landedRepo(t, true)
	var shas []string
	for i := 0; i < 3; i++ {
		shas = append(shas, repo.Commit(map[string]string{"f": string(rune('a' + i))}))
		makeRunsDir(t, repo)
	}
	t.Run("every sha is nudged", func(t *testing.T) {
		sock, got := landedHub(t, 0)
		useHub(t, fastEnsure(sock))
		a.ReferenceTransaction(context.Background(), "committed", strings.NewReader(movedAll(shas...)))
		if len(got) != 3 {
			t.Errorf("%d nudges, want 3", len(got))
		}
	})
	t.Run("a stuck hub costs one second in all, not one per sha", func(t *testing.T) {
		sock, _ := landedHub(t, 10*time.Second)
		useHub(t, fastEnsure(sock))
		start := time.Now()
		a.ReferenceTransaction(context.Background(), "committed", strings.NewReader(movedAll(shas...)))
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("took %v for 3 shas; the budget is one second per hook call", d)
		}
	})
}

// The nudge never keeps git waiting: a hub that is down or stuck costs at most the second it is given.
func TestADeadOrStuckHubNeverBlocksGit(t *testing.T) {
	repo, a := landedRepo(t, true)
	makeRunsDir(t, repo)
	t.Run("no socket", func(t *testing.T) {
		useHub(t, fastEnsure(filepath.Join(os.TempDir(), "idem-no-such-hub.sock")))
		start := time.Now()
		if code := a.ReferenceTransaction(context.Background(), "committed", strings.NewReader(moved(repo.Head()))); code != 0 {
			t.Errorf("exit %d", code)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("took %v", d)
		}
	})
	t.Run("a hub that never answers", func(t *testing.T) {
		sock, _ := landedHub(t, 10*time.Second)
		useHub(t, fastEnsure(sock))
		start := time.Now()
		if code := a.ReferenceTransaction(context.Background(), "committed", strings.NewReader(moved(repo.Head()))); code != 0 {
			t.Errorf("exit %d", code)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Errorf("took %v: the nudge must give up after about a second", d)
		}
	})
}
