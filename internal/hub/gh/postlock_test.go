package gh

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/record"
)

// posterIn is a Poster for a repository whose git dir is common, and the store the hook reads its markers from.
func posterIn(t *testing.T, f *fakeGitHub, common string) (*Poster, record.Store) {
	t.Helper()
	p, _ := newPoster(t, f, func(o *Options) { o.RepoDir = func(string) string { return common } })
	return p, record.Store{Dir: filepath.Join(common, "idem")}
}

// A success the hub delivered is marked posted, as the sync path marks one, so the pre-push hook does not post the
// same status again.
func TestADeliveredFinalSuccessIsMarkedPosted(t *testing.T) {
	common := t.TempDir()
	p, st := posterIn(t, newGitHub(t), common)
	if st.Posted("o", "r", sha) {
		t.Fatal("marked before anything was posted")
	}
	deliver(t, p, entry(api.PostRunning, api.PostPending, "running"))
	if st.Posted("o", "r", sha) {
		t.Error("a pending status marked the commit posted")
	}
	deliver(t, p, entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s"))
	p.Wait()
	if !st.Posted("o", "r", sha) {
		t.Error("the delivered success is not marked posted")
	}
}

// A success already on GitHub (the same status delivered again) is just as posted.
func TestASuccessThatIsAlreadyThereIsMarkedPosted(t *testing.T) {
	common := t.TempDir()
	f := newGitHub(t)
	f.existing = append(f.existing, st(1, "success", "idem/1 tree="+tree+" img=linux/arm64 v=0.5.0 93s", f.login))
	p, store := posterIn(t, f, common)
	deliver(t, p, entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s"))
	p.Wait()
	if len(f.posts()) != 0 {
		t.Fatalf("posted again: %v", f.posts())
	}
	if !store.Posted("o", "r", sha) {
		t.Error("an already delivered success is not marked posted")
	}
}

// A failure the hub delivered forgets the mark, so a later success is posted again (design §7.1).
func TestADeliveredFailureClearsThePostedMark(t *testing.T) {
	common := t.TempDir()
	p, st := posterIn(t, newGitHub(t), common)
	if err := st.MarkPosted("o", "r", sha, time.Now()); err != nil {
		t.Fatal(err)
	}
	deliver(t, p, entry(api.PostFinal, api.PostFailure, "failed: e2e"))
	if st.Posted("o", "r", sha) {
		t.Error("the mark of an earlier success stands after a failure")
	}
}

// A post that did not reach GitHub marks nothing.
func TestAFailedPostIsNotMarked(t *testing.T) {
	common := t.TempDir()
	f := newGitHub(t)
	f.postStatus = []int{500}
	p, st := posterIn(t, f, common)
	if code, err := p.Post(t.Context(), entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s")); err == nil || code != 500 {
		t.Fatalf("code %d, err %v", code, err)
	}
	if st.Posted("o", "r", sha) {
		t.Error("an undelivered success is marked posted")
	}
}

// The hub posts under the commit's posting lock, the one the hook and `idem attest` hold while they check and post.
func TestThePostWaitsForThePostingLock(t *testing.T) {
	common := t.TempDir()
	f := newGitHub(t)
	p, st := posterIn(t, f, common)
	held := make(chan struct{})
	release := make(chan struct{})
	go func() {
		_ = st.WithPostLock(sha, func() error {
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	done := make(chan struct{})
	go func() {
		defer close(done)
		deliver(t, p, entry(api.PostFinal, api.PostFailure, "failed: e2e"))
	}()
	select {
	case <-done:
		t.Fatal("the post went out while another process held the posting lock")
	case <-time.After(300 * time.Millisecond):
	}
	if n := len(f.posts()); n != 0 {
		t.Fatalf("%d posts under a held lock", n)
	}
	close(release)
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the post did not go out after the lock was released")
	}
	if n := len(f.posts()); n != 1 {
		t.Errorf("%d posts", n)
	}
}

// Without a repository to read (no RepoDir) the poster posts as before and marks nothing.
func TestWithoutARepositoryThereIsNoLockAndNoMark(t *testing.T) {
	f := newGitHub(t)
	p, _ := newPoster(t, f)
	deliver(t, p, entry(api.PostFinal, api.PostSuccess, "img=linux/arm64 v=0.5.0 93s"))
	if len(f.posts()) != 1 {
		t.Errorf("posts %v", f.posts())
	}
}
