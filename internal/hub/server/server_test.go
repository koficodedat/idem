package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
)

func TestHello(t *testing.T) {
	r := newRig(t)
	rec := r.call("GET", "/v1/hello", nil)
	if rec.Code != 200 {
		t.Fatalf("code %d", rec.Code)
	}
	h := decode[api.Hello](t, rec)
	if h.Proto != api.Proto || h.Version != "0.5.0" || h.Binary != "/opt/homebrew/bin/idem" || h.PID != 4242 {
		t.Errorf("hello: %+v", h)
	}
	if len(h.Checks) != 1 || h.Checks[0].Name != "docker" {
		t.Errorf("checks: %+v", h.Checks)
	}
}

// The run page's address and whether it asks for a token are the hub's to say: a client must not guess them from hub.yml,
// which the running hub may have read differently (a port that was taken, a token that could not be written).
func TestHelloSaysWhereThePageIs(t *testing.T) {
	r := newRig(t)
	h := decode[api.Hello](t, r.call("GET", "/v1/hello", nil))
	if h.PageURL != "" || h.PageToken {
		t.Errorf("a hub with no page said %q, token %v", h.PageURL, h.PageToken)
	}
	r.srv.o.PageURL, r.srv.o.PageToken = "http://127.0.0.1:7717", true
	rec := r.call("GET", "/v1/hello", nil)
	h = decode[api.Hello](t, rec)
	if h.PageURL != "http://127.0.0.1:7717" || !h.PageToken {
		t.Errorf("hello: %+v", h)
	}
	if strings.Contains(rec.Body.String(), "token\":\"") {
		t.Errorf("hello carries a token value: %s", rec.Body)
	}
}

func TestSubmitAcceptsAndPins(t *testing.T) {
	r := newRig(t)
	resp := r.submit(shaA, "feature-x")
	if resp.Run.ID == "" || resp.Run.Sha != shaA || resp.Run.Tree != "tree-aaaa" || resp.Run.PinRef != "refs/idem/hub/"+resp.Run.ID {
		t.Errorf("run: %+v", resp.Run)
	}
	if resp.Duplicate {
		t.Error("a first submission is not a duplicate")
	}
	if len(r.acc.got) != 1 || r.acc.got[0].ID != resp.Run.ID {
		t.Fatalf("accepter saw %+v", r.acc.got)
	}
}

func TestSubmitReportsThePlaceInTheQueue(t *testing.T) {
	r := newRig(t)
	r.eng.Pause() // nothing dispatches, so both runs wait
	first := r.submit(shaA, "one")
	second := r.submit(shaB, "two")
	if first.Position != 1 || second.Position != 2 {
		t.Errorf("positions %d and %d, want 1 and 2", first.Position, second.Position)
	}
}

// A run that is accepted while the hub is paused is told why it waits, so the hook of a held push can say so instead of
// saying nothing for as long as the outage lasts.
func TestSubmitSaysWhyAWaitingRunWaits(t *testing.T) {
	h := hubtest.NewHealth()
	r := newRigWithHealth(t, h)
	r.eng.CheckHealth(context.Background()) // the first reading ends the hold
	if got := r.submit(shaA, "one"); got.Pause != nil {
		t.Errorf("a hub that is well says it is paused: %+v", got.Pause)
	}
	h.DockerDown()
	r.eng.CheckHealth(context.Background())
	r.eng.CheckHealth(context.Background())
	got := r.submit(shaB, "two")
	if got.Pause == nil || got.Pause.Cause != api.PauseDocker || got.Pause.Text != "Docker is not answering" {
		t.Errorf("submit while paused: pause %+v", got.Pause)
	}
}

// Accepting is repeatable, and a duplicate must not be told "accepted" before the pin is known to exist: the first
// request may have failed after the run file was written.
func TestSubmittingTheSameShaTwiceKeepsOneRunAndAcceptsEachTime(t *testing.T) {
	r := newRig(t)
	one := r.submit(shaA, "feature-x")
	two := r.submit(shaA, "feature-x")
	if !two.Duplicate || two.Run.ID != one.Run.ID {
		t.Errorf("second: %+v", two)
	}
	if len(r.acc.got) != 2 || r.acc.got[0].ID != r.acc.got[1].ID {
		t.Errorf("accepter saw %d calls, want one per request for the same run", len(r.acc.got))
	}
}

// partialEngine writes the run, then fails like a disk that gave out while the queued status was written.
type partialEngine struct{ *spyEngine }

func (p partialEngine) Submit(in api.Run) (core.SubmitResult, error) {
	res, err := p.spyEngine.Submit(in)
	if err != nil {
		return res, err
	}
	return res, errors.New("write outbox: disk full")
}

func TestARunThatExistsAfterASubmitErrorIsStillAcceptedAndPinned(t *testing.T) {
	r := newRig(t)
	r.srv = New(Options{Engine: partialEngine{r.eng}, Resolver: fakeResolver{}, Accepter: r.acc, Poll: time.Millisecond})
	r.handler = r.srv.Handler()
	rec := r.call("POST", "/v1/runs", api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaA, Ref: "refs/heads/x"})
	if rec.Code != http.StatusOK {
		t.Fatalf("code %d %s: the run is on disk, so the push is gated", rec.Code, rec.Body)
	}
	resp := decode[api.SubmitResponse](t, rec)
	if resp.Warning == "" || resp.Run.ID == "" {
		t.Errorf("response %+v: want the run and a warning", resp)
	}
	if len(r.acc.got) != 1 {
		t.Errorf("accepter called %d times, want 1: the run must be pinned", len(r.acc.got))
	}
}

// The hub saved a run but died before it pinned it. The hook retries the push, the server sees a duplicate, and must
// still pin it (plan 3.2): otherwise the run has no pin and no runs directory for ever.
func TestADuplicateOfARunThatWasSavedButNeverPinnedGetsPinned(t *testing.T) {
	r := newRig(t)
	in, err := fakeResolver{}.Resolve(context.Background(), api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaA, Ref: "refs/heads/x", Remotes: []string{"origin"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.eng.Submit(in); err != nil { // saved; the process dies here
		t.Fatal(err)
	}
	rec := r.call("POST", "/v1/runs", api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaA, Ref: "refs/heads/x", Remotes: []string{"origin"}})
	if rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	if resp := decode[api.SubmitResponse](t, rec); !resp.Duplicate || len(r.acc.got) != 1 {
		t.Errorf("duplicate=%v, accepter calls=%d: the run was accepted with no pin", resp.Duplicate, len(r.acc.got))
	}
}

func TestTrailingDataAfterTheRequestIsRefused(t *testing.T) {
	r := newRig(t)
	one := `{"repo_path":"/w/alpha","sha":"` + shaA + `","ref":"refs/heads/x"}`
	for name, body := range map[string]string{
		"a second object": one + one,
		"junk":            one + " x",
	} {
		if rec := r.call("POST", "/v1/runs", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code %d, want 400", name, rec.Code)
		}
	}
	if rec := r.call("POST", "/v1/runs", one+"\n  \n"); rec.Code != http.StatusOK {
		t.Errorf("trailing white space is fine: code %d %s", rec.Code, rec.Body)
	}
}

func TestEachPartOfARefIsChecked(t *testing.T) {
	for _, ref := range []string{"refs/heads/a/.hidden", "refs/heads/a//b", "refs/heads/.a", "refs/heads/a.lock/b", "refs/heads/a/b.lock", "refs/heads//a"} {
		if err := checkRef(ref); err == nil {
			t.Errorf("%q: want an error", ref)
		}
	}
	for _, ref := range []string{"refs/heads/main", "refs/heads/team/fix-1", "refs/heads/v1.2", "refs/heads/a.b/c"} {
		if err := checkRef(ref); err != nil {
			t.Errorf("%q: %v", ref, err)
		}
	}
}

func TestSubmitChecksItsInput(t *testing.T) {
	r := newRig(t)
	good := api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaA, Ref: "refs/heads/x"}
	cases := map[string]func(*api.SubmitRequest){
		"short sha":      func(q *api.SubmitRequest) { q.Sha = "abc123" },
		"not hex":        func(q *api.SubmitRequest) { q.Sha = strings.Repeat("z", 40) },
		"zero sha":       func(q *api.SubmitRequest) { q.Sha = strings.Repeat("0", 40) },
		"empty sha":      func(q *api.SubmitRequest) { q.Sha = "" },
		"relative path":  func(q *api.SubmitRequest) { q.RepoPath = "alpha" },
		"empty path":     func(q *api.SubmitRequest) { q.RepoPath = "" },
		"nul in path":    func(q *api.SubmitRequest) { q.RepoPath = "/w/al\x00pha" },
		"a tag":          func(q *api.SubmitRequest) { q.Ref = "refs/tags/v1" },
		"dots in ref":    func(q *api.SubmitRequest) { q.Ref = "refs/heads/a..b" },
		"newline in ref": func(q *api.SubmitRequest) { q.Ref = "refs/heads/a\nb" },
		"unknown class":  func(q *api.SubmitRequest) { q.Class = "vip" },
		"odd remote":     func(q *api.SubmitRequest) { q.Remotes = []string{"o rigin;rm"} },
		"many remotes":   func(q *api.SubmitRequest) { q.Remotes = make([]string, 40) },
	}
	for name, mutate := range cases {
		q := good
		mutate(&q)
		rec := r.call("POST", "/v1/runs", q)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code %d, want 400 (%s)", name, rec.Code, rec.Body)
			continue
		}
		if b := decode[api.ErrorBody](t, rec); b.Code != api.CodeBadRequest || b.Error == "" {
			t.Errorf("%s: body %+v", name, b)
		}
	}
	if len(r.eng.Runs()) != 0 {
		t.Errorf("a bad request made %d runs", len(r.eng.Runs()))
	}
	for name, body := range map[string]string{"not json": "{", "empty": "", "huge": `{"repo_path":"` + strings.Repeat("a", 2<<20) + `"}`} {
		if rec := r.call("POST", "/v1/runs", body); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: code %d, want 400", name, rec.Code)
		}
	}
}

func TestSubmitRefusals(t *testing.T) {
	r := newRig(t)
	rec := r.call("POST", "/v1/runs", api.SubmitRequest{RepoPath: "/w/alpha", Sha: strings.Repeat("c", 40), Ref: "refs/heads/x"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("resolver refusal: code %d", rec.Code)
	}
	if b := decode[api.ErrorBody](t, rec); b.Code != api.CodeRefused || !strings.Contains(b.Error, "not in this repository") {
		t.Errorf("body %+v", b)
	}
	r.val.err = api.Refuse("the config at that commit does not parse")
	rec = r.call("POST", "/v1/runs", api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaA, Ref: "refs/heads/x"})
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("validator refusal: code %d", rec.Code)
	}
	mustContain(t, rec.Body.String(), "does not parse")
	if len(r.eng.Runs()) != 0 {
		t.Error("a refused submission must not become a run")
	}
}

func TestSubmitInternalFailuresAreNotRefusals(t *testing.T) {
	r := newRig(t)
	rec := r.call("POST", "/v1/runs", api.SubmitRequest{RepoPath: "/w/alpha", Sha: strings.Repeat("d", 40), Ref: "refs/heads/x"})
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("resolver failure: code %d, want 500", rec.Code)
	}
	r.val.err = errors.New("disk on fire")
	rec = r.call("POST", "/v1/runs", api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaA, Ref: "refs/heads/x"})
	if rec.Code != http.StatusInternalServerError {
		t.Errorf("validator failure: code %d, want 500", rec.Code)
	}
}

// A run that cannot be pinned is not safe to keep, so the push is refused and the run ends cancelled.
func TestSubmitThatCannotBePinnedFailsAndEndsTheRun(t *testing.T) {
	r := newRig(t)
	r.acc.fail = errors.New("update-ref failed")
	rec := r.call("POST", "/v1/runs", api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaA, Ref: "refs/heads/x"})
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code %d, want 500", rec.Code)
	}
	runs := r.eng.Runs()
	if len(runs) != 1 || runs[0].Outcome != api.OutcomeCancelled {
		t.Fatalf("the unpinned run must end cancelled: %+v", runs)
	}
}

func TestDrainingRefusesNewRunsOnly(t *testing.T) {
	r := newRig(t)
	r.srv.Drain()
	rec := r.call("POST", "/v1/runs", api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaA, Ref: "refs/heads/x"})
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code %d, want 503", rec.Code)
	}
	if b := decode[api.ErrorBody](t, rec); b.Code != api.CodeDraining {
		t.Errorf("body %+v", b)
	}
	if r.call("GET", "/v1/queue", nil).Code != 200 || r.call("GET", "/v1/health", nil).Code != 200 {
		t.Error("reads must keep working while draining")
	}
}

func TestListFiltersByRepoAndSha(t *testing.T) {
	r := newRig(t)
	a := r.submit(shaA, "one")
	r.submit(shaB, "two")
	got := decode[[]api.Run](t, r.call("GET", "/v1/runs", nil))
	if len(got) != 2 {
		t.Fatalf("all runs: %d", len(got))
	}
	got = decode[[]api.Run](t, r.call("GET", "/v1/runs?repo=/w/alpha&sha="+shaA[:7], nil))
	if len(got) != 1 || got[0].ID != a.Run.ID {
		t.Errorf("by short sha: %+v", got)
	}
	got = decode[[]api.Run](t, r.call("GET", "/v1/runs?sha="+shaB, nil))
	if len(got) != 1 || got[0].Sha != shaB {
		t.Errorf("by full sha: %+v", got)
	}
	if rec := r.call("GET", "/v1/runs?repo=/elsewhere", nil); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("a path that is no repo: code %d", rec.Code)
	}
	if rec := r.call("GET", "/v1/runs?sha=zz", nil); rec.Code != http.StatusBadRequest {
		t.Errorf("a bad sha filter: code %d", rec.Code)
	}
}

func TestGetOneRun(t *testing.T) {
	r := newRig(t)
	a := r.submit(shaA, "one")
	rec := r.call("GET", "/v1/runs/"+a.Run.ID, nil)
	if rec.Code != 200 || decode[api.Run](t, rec).ID != a.Run.ID {
		t.Fatalf("get: %d %s", rec.Code, rec.Body)
	}
	rec = r.call("GET", "/v1/runs/r-nope", nil)
	if rec.Code != http.StatusNotFound || decode[api.ErrorBody](t, rec).Code != api.CodeUnknownRun {
		t.Errorf("unknown: %d %s", rec.Code, rec.Body)
	}
}

func TestCancel(t *testing.T) {
	r := newRig(t)
	r.eng.Pause()
	a := r.submit(shaA, "one")
	rec := r.call("POST", "/v1/runs/"+a.Run.ID+"/cancel", nil)
	if rec.Code != 200 {
		t.Fatalf("cancel: %d %s", rec.Code, rec.Body)
	}
	if got := decode[api.Run](t, rec); got.Outcome != api.OutcomeCancelled {
		t.Errorf("outcome %q, want cancelled", got.Outcome)
	}
	if rec := r.call("POST", "/v1/runs/r-nope/cancel", nil); rec.Code != http.StatusNotFound {
		t.Errorf("cancel unknown: code %d", rec.Code)
	}
}

func TestLandedNudgesThePosts(t *testing.T) {
	r := newRig(t)
	if rec := r.call("POST", "/v1/landed", api.LandedRequest{Sha: shaA}); rec.Code != 200 {
		t.Fatalf("landed: %d %s", rec.Code, rec.Body)
	}
	if len(r.eng.nudged) != 1 || r.eng.nudged[0] != shaA {
		t.Errorf("nudged %v", r.eng.nudged)
	}
	if rec := r.call("POST", "/v1/landed", api.LandedRequest{Sha: "nope"}); rec.Code != http.StatusBadRequest {
		t.Errorf("bad sha: code %d", rec.Code)
	}
}

func TestBranchDeletedUsesTheReposCommonDir(t *testing.T) {
	r := newRig(t)
	rec := r.call("POST", "/v1/branch-deleted", api.BranchDeletedRequest{RepoPath: "/w/alpha", Ref: "refs/heads/old"})
	if rec.Code != 200 {
		t.Fatalf("code %d %s", rec.Code, rec.Body)
	}
	if len(r.eng.deleted) != 1 || r.eng.deleted[0] != [2]string{"/w/alpha/.git", "refs/heads/old"} {
		t.Errorf("deleted %v", r.eng.deleted)
	}
	bad := r.call("POST", "/v1/branch-deleted", api.BranchDeletedRequest{RepoPath: "/w/alpha", Ref: "refs/tags/v1"})
	if bad.Code != http.StatusBadRequest {
		t.Errorf("a tag: code %d", bad.Code)
	}
}

func TestQueueSplitsRunningFromWaiting(t *testing.T) {
	r := newRig(t)
	r.eng.Pause()
	r.submit(shaA, "one")
	r.submit(shaB, "two")
	q := decode[api.Queue](t, r.call("GET", "/v1/queue", nil))
	if q.Proto != api.Proto || len(q.Running) != 0 || len(q.Queued) != 2 || q.Queued[0].Sha != shaA {
		t.Errorf("queue: %+v", q)
	}
	if q.Place[q.Queued[0].ID] != 1 || q.Place[q.Queued[1].ID] != 2 {
		t.Errorf("places %v", q.Place)
	}
}

func TestQueueShowsAHeldRunFirst(t *testing.T) {
	r := newRig(t)
	r.eng.Pause()
	r.submit(shaA, "one")
	rec := r.call("POST", "/v1/runs", api.SubmitRequest{RepoPath: "/w/alpha", Sha: shaB, Ref: "refs/heads/main", Class: api.ClassHeld, DefaultBranch: true})
	if rec.Code != 200 {
		t.Fatal(rec.Body)
	}
	q := decode[api.Queue](t, r.call("GET", "/v1/queue", nil))
	if len(q.Queued) != 2 || q.Queued[0].Sha != shaB {
		t.Errorf("the held run must lead: %+v", q.Queued)
	}
}

func TestHealth(t *testing.T) {
	r := newRig(t)
	r.eng.Pause()
	r.submit(shaA, "one")
	h := decode[api.Health](t, r.call("GET", "/v1/health", nil))
	if h.Proto != api.Proto || h.Queued != 1 || h.Goroutines < 1 {
		t.Errorf("health: %+v", h)
	}
	if h.Outbox != 1 {
		t.Errorf("outbox backlog %d, want the queued status", h.Outbox)
	}
}

func TestUnknownPathsAnswerJSON(t *testing.T) {
	r := newRig(t)
	rec := r.call("GET", "/v1/nope", nil)
	if rec.Code != http.StatusNotFound || !strings.Contains(rec.Header().Get("Content-Type"), "json") {
		t.Errorf("unknown path: %d %q", rec.Code, rec.Header().Get("Content-Type"))
	}
}
