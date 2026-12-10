package app

import (
	"context"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/git"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
)

const alphaURL = "https://github.com/acme/alpha.git"

func (r *hookRig) pushTo(ctx context.Context, remote string, lines ...string) int {
	r.t.Helper()
	return r.app().PrePush(ctx, remote, strings.NewReader(strings.Join(lines, "\n")+"\n"))
}

// setOriginHead makes origin/HEAD name branch, as `git clone` or `git remote set-head` does.
func setOriginHead(repo *hubrig.Repo, branch string) {
	repo.Git("update-ref", "refs/remotes/origin/"+branch, repo.Head())
	repo.Git("symbolic-ref", "refs/remotes/origin/HEAD", "refs/remotes/origin/"+branch)
}

func hubRef(name, sha string) git.PushedRef {
	return git.PushedRef{LocalRef: "refs/heads/" + name, LocalSha: sha, RemoteRef: "refs/heads/" + name, RemoteSha: zeros}
}

// A push to the deploy branch must wait for its verdict, whatever the repo knows about its default branch. The
// default is not always on file: a repo made with `git init`, `remote add` and a first push has no origin/HEAD, and
// a URL push names no remote at all.
func TestWhichBranchesAreHeld(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(*hubrig.Repo)
		remote string
		branch string
		held   bool
	}{
		{"main with no origin/HEAD", func(*hubrig.Repo) {}, "origin", "main", true},
		{"master with no origin/HEAD", func(*hubrig.Repo) {}, "origin", "master", true},
		{"a feature branch", func(*hubrig.Repo) {}, "origin", "feature-x", false},
		{"init.defaultBranch", func(r *hubrig.Repo) { r.Git("config", "init.defaultBranch", "trunk") }, "origin", "trunk", true},
		{"origin/HEAD names develop", func(r *hubrig.Repo) { setOriginHead(r, "develop") }, "origin", "develop", true},
		{"a URL push of the branch origin/HEAD names", func(r *hubrig.Repo) { setOriginHead(r, "develop") }, alphaURL, "develop", true},
		{"a URL push of master", func(*hubrig.Repo) {}, alphaURL, "master", true},
		{"a URL push of a feature branch", func(r *hubrig.Repo) { setOriginHead(r, "develop") }, alphaURL, "feature-x", false},
		{"a URL no remote has: origin/HEAD tells nothing", func(r *hubrig.Repo) { setOriginHead(r, "develop") }, "https://example.com/other.git", "develop", false},
		{"a stale origin/HEAD does not hide main", func(r *hubrig.Repo) { setOriginHead(r, "old-trunk") }, "origin", "main", true},
		{"a stale origin/HEAD is still held", func(r *hubrig.Repo) { setOriginHead(r, "old-trunk") }, "origin", "old-trunk", true},
		{"a stale origin/HEAD, a feature branch", func(r *hubrig.Repo) { setOriginHead(r, "old-trunk") }, "origin", "feature-x", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			repo := hubrig.NewRepo(t, map[string]string{"a": "a"})
			c.setup(repo)
			a, err := Open(repo.Dir, io.Discard)
			if err != nil {
				t.Fatal(err)
			}
			req := a.HubRequest(c.remote, hubRef(c.branch, repo.Head()))
			if held := req.Class == api.ClassHeld && req.DefaultBranch; held != c.held {
				t.Errorf("held = %v, want %v (class %q, default %v)", held, c.held, req.Class, req.DefaultBranch)
			}
		})
	}
}

// holdsPush pushes branch to remote against a worker that waits, and reports whether the hook waited for it.
func holdsPush(t *testing.T, r *hookRig, remote, name string) bool {
	t.Helper()
	sha := r.repo.Head()
	step, release := hold(sha, api.VerdictPass, "ok")
	r.hub.Worker.On(sha, step)
	done := make(chan int, 1)
	go func() { done <- r.pushTo(context.Background(), remote, branch(name, sha)) }()
	waitUntil(t, func() bool { return strings.Contains(r.out.String(), "jobs started") || len(done) > 0 })
	held := true
	select {
	case <-done:
		held = false
	case <-time.After(150 * time.Millisecond):
	}
	close(release)
	if held {
		select {
		case code := <-done:
			if code != HookOK {
				t.Errorf("exit %d after the verdict\n%s", code, r.out)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("the held push never ended:\n%s", r.out)
		}
	}
	return held
}

func TestAPushToMasterWithoutOriginHeadWaitsForTheVerdict(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	if !holdsPush(t, r, "origin", "master") {
		t.Errorf("a push to master went ahead before its verdict:\n%s", r.out)
	}
}

func TestAPushByURLToTheBranchOriginHeadNamesWaitsForTheVerdict(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	setOriginHead(r.repo, "develop")
	if !holdsPush(t, r, alphaURL, "develop") {
		t.Errorf("a URL push to the default branch went ahead before its verdict:\n%s", r.out)
	}
}

func TestAPushToAFeatureBranchStillGoesAhead(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	setOriginHead(r.repo, "develop")
	if holdsPush(t, r, "origin", "feature-x") {
		t.Error("a feature branch must not be held")
	}
}

// git cancels the whole push when one ref is refused, so the deleted branch is still there: its run must stay.
func TestARefusedPushDoesNotCancelTheRunOfABranchItDeletes(t *testing.T) {
	v := &refuseSha{}
	r := newHookRig(t, hubrig.Options{Validator: v})
	r.hub.Engine.Pause()
	gone := r.repo.Head()
	if code := r.push(context.Background(), branch("gone", gone)); code != HookOK {
		t.Fatalf("setup: %d\n%s", code, r.out)
	}
	bad := r.repo.Commit(map[string]string{"x": "1"})
	v.sha = bad
	del := "(delete) " + zeros + " refs/heads/gone " + gone
	if code := r.push(context.Background(), del, branch("bad", bad)); code != HookRefused {
		t.Fatalf("exit %d, want %d\n%s", code, HookRefused, r.out)
	}
	if o := r.hub.Runs()[0].Outcome; o != api.OutcomeNone {
		t.Errorf("gone's run ended %q although git cancelled the delete", o)
	}
}

func TestADeleteAndAGoodPushTogetherCancelTheDeletedBranchsRun(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	gone := r.repo.Head()
	r.push(context.Background(), branch("gone", gone))
	next := r.repo.Commit(map[string]string{"x": "1"})
	del := "(delete) " + zeros + " refs/heads/gone " + gone
	if code := r.push(context.Background(), del, branch("next", next)); code != HookOK {
		t.Fatalf("exit %d\n%s", code, r.out)
	}
	for _, run := range r.hub.Runs() {
		if run.Sha == gone && run.Outcome != api.OutcomeCancelled {
			t.Errorf("gone's run is %q, want cancelled", run.Outcome)
		}
		if run.Sha == next && run.Outcome != api.OutcomeNone {
			t.Errorf("the new branch's run ended %q", run.Outcome)
		}
	}
}

type refuseSha struct{ sha string }

func (v *refuseSha) Validate(_ context.Context, run api.Run) error {
	if run.Sha == v.sha {
		return api.Refuse("bad config")
	}
	return nil
}

// A push that is cancelled must not have told the person "the push goes ahead".
func TestARefusedSecondBranchPrintsNoQueuedBlockForTheFirst(t *testing.T) {
	v := &refuseSha{}
	r := newHookRig(t, hubrig.Options{Validator: v})
	r.hub.Engine.Pause()
	first := r.repo.Head()
	second := r.repo.Commit(map[string]string{"y": "1"})
	v.sha = second
	if code := r.push(context.Background(), branch("a", first), branch("b", second)); code != HookRefused {
		t.Fatalf("exit %d\n%s", code, r.out)
	}
	out := r.out.String()
	if strings.Contains(out, "the push goes ahead") || strings.Contains(out, "queued") {
		t.Errorf("a cancelled push printed that it goes ahead:\n%s", out)
	}
	if !strings.Contains(out, "bad config; the push is cancelled (nothing ran)") {
		t.Errorf("output:\n%s", out)
	}
}

func TestEveryBranchOfASuccessfulPushGetsItsBlock(t *testing.T) {
	r := newHookRig(t, hubrig.Options{})
	r.hub.Engine.Pause()
	first := r.repo.Head()
	second := r.repo.Commit(map[string]string{"y": "1"})
	if code := r.push(context.Background(), branch("a", first), branch("b", second)); code != HookOK {
		t.Fatalf("exit %d\n%s", code, r.out)
	}
	out := r.out.String()
	for _, want := range []string{"queued " + first[:7] + " (a)", "queued " + second[:7] + " (b)"} {
		if !strings.Contains(out, want) {
			t.Errorf("output lacks %q:\n%s", want, out)
		}
	}
}

// The sync path is what a repo without idem.hub has run since 0.1: a refusal prints exactly this and nothing else.
func TestTheSyncPathsRefusalOutputIsByteForByteWhatItWas(t *testing.T) {
	noHub(t)
	repo := hubrig.NewRepo(t, map[string]string{"a.txt": "a"}) // no .idem.yml: the commit cannot be gated
	var out syncBuf
	a, err := Open(repo.Dir, &out)
	if err != nil {
		t.Fatal(err)
	}
	sha := repo.Head()
	line := branch("main", sha) + "\n"
	if code := a.PrePush(context.Background(), "origin", strings.NewReader(line)); code != HookRefused {
		t.Fatalf("exit %d", code)
	}
	want := "idem: .idem.yml at " + sha[:7] + ": read .idem.yml: file does not exist; the push is cancelled (nothing ran)\n"
	if got := out.String(); got != want {
		t.Errorf("sync refusal output changed:\ngot  %q\nwant %q", got, want)
	}
}
