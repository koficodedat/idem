package validate

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
)

// submit sends sha of r through a real hub with the validator on and returns the answer.
func submit(t *testing.T, v Validator, r *hubrig.Repo, sha string) (api.SubmitResponse, error) {
	t.Helper()
	h := hubrig.Start(t, hubrig.Options{Validator: v})
	c, err := client.Dial(context.Background(), client.Options{Socket: h.Sock})
	if err != nil {
		t.Fatal(err)
	}
	return c.Submit(context.Background(), api.SubmitRequest{RepoPath: r.Dir, Sha: sha, Ref: "refs/heads/feature-x", Remotes: []string{"origin"}})
}

func refusal(t *testing.T, err error) string {
	t.Helper()
	var se *client.StatusError
	if !errors.As(err, &se) || !se.Refused() {
		t.Fatalf("want a refusal, got %v", err)
	}
	return se.Error()
}

func TestAGoodCommitIsAccepted(t *testing.T) {
	r := hubrig.NewRepo(t, map[string]string{".idem.yml": hubrig.ValidConfig})
	r.Register()
	resp, err := submit(t, Validator{}, r, r.Head())
	if err != nil || resp.Run.Tree == "" || resp.Run.Sha != r.Head() {
		t.Fatalf("got %+v, %v", resp, err)
	}
	if want := r.Git("rev-parse", r.Head()+"^{tree}"); resp.Run.Tree != want {
		t.Errorf("tree %s, want the one the hub computed: %s", resp.Run.Tree, want)
	}
}

func TestABrokenConfigRefusesThePushWithTheSyncPathsMessage(t *testing.T) {
	r := hubrig.NewRepo(t, map[string]string{".idem.yml": "version: 1\nnot_a_key: true\n"})
	r.Register()
	msg := refusal(t, func() error { _, err := submit(t, Validator{}, r, r.Head()); return err }())
	a, err := app.Open(r.Dir, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	_, want := a.Config(r.Head())
	if want == nil || msg != want.Error() {
		t.Errorf("hub said %q, the sync path says %v", msg, want)
	}
}

func TestAMissingConfigRefusesThePush(t *testing.T) {
	r := hubrig.NewRepo(t, map[string]string{"a.txt": "a"})
	r.Register()
	_, err := submit(t, Validator{}, r, r.Head())
	if msg := refusal(t, err); !strings.Contains(msg, ".idem.yml at") {
		t.Errorf("message %q", msg)
	}
}

func TestAnIdemOlderThanTheMinimumRefusesThePush(t *testing.T) {
	r := hubrig.NewRepo(t, map[string]string{".idem.yml": "idem: 9.9.9\n" + hubrig.ValidConfig})
	r.Register()
	_, err := submit(t, Validator{Version: "0.5.0"}, r, r.Head())
	msg := refusal(t, err)
	if !strings.Contains(msg, "needs idem 9.9.9 or newer") || !strings.Contains(msg, "this is 0.5.0") {
		t.Errorf("message %q", msg)
	}
	// A development build passes the same commit, as it does on the sync path.
	if _, err := submit(t, Validator{Version: "0.5.0-dev"}, r, r.Head()); err != nil {
		t.Errorf("a -dev build must pass: %v", err)
	}
}

func TestASubmoduleRefusesThePush(t *testing.T) {
	r := hubrig.NewRepo(t, map[string]string{".idem.yml": hubrig.ValidConfig})
	r.Register()
	other := hubrig.NewRepo(t, map[string]string{"b": "b"})
	r.Git("-c", "protocol.file.allow=always", "submodule", "add", "-q", other.Dir, "deps/sub")
	r.Git("commit", "-q", "-m", "sub")
	_, err := submit(t, Validator{}, r, r.Head())
	if msg := refusal(t, err); !strings.Contains(msg, "deps/sub") || !strings.Contains(msg, "submodules are not supported") {
		t.Errorf("message %q", msg)
	}
}

func TestACommitThatIsNotInTheRepoIsRefused(t *testing.T) {
	r := hubrig.NewRepo(t, map[string]string{".idem.yml": hubrig.ValidConfig})
	r.Register()
	_, err := submit(t, Validator{}, r, strings.Repeat("c", 40))
	if msg := refusal(t, err); !strings.Contains(msg, "is not in this repository") {
		t.Errorf("message %q", msg)
	}
}

func TestARepoThatRanNoHubAddIsRefused(t *testing.T) {
	r := hubrig.NewRepo(t, map[string]string{".idem.yml": hubrig.ValidConfig})
	_, err := submit(t, Validator{}, r, r.Head())
	if msg := refusal(t, err); !strings.Contains(msg, "idem hub add") {
		t.Errorf("message %q", msg)
	}
}

// The gate tests the commit, never the working tree: the validator must judge what git has.
func TestTheValidatorJudgesTheCommitNotTheWorkingTree(t *testing.T) {
	r := hubrig.NewRepo(t, map[string]string{".idem.yml": "version: 1\nnot_a_key: true\n"})
	r.Register()
	bad := r.Head()
	if err := os.WriteFile(filepath.Join(r.Dir, ".idem.yml"), []byte(hubrig.ValidConfig), 0o644); err != nil {
		t.Fatal(err)
	}
	_, err := submit(t, Validator{}, r, bad)
	refusal(t, err) // the commit is broken although the file on disk is fine

	good := r.Commit(map[string]string{".idem.yml": hubrig.ValidConfig})
	if err := os.WriteFile(filepath.Join(r.Dir, ".idem.yml"), []byte("garbage: ["), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := submit(t, Validator{}, r, good); err != nil {
		t.Errorf("a good commit was refused because of the file on disk: %v", err)
	}
}

func TestACommitSubmittedFromAnotherWorktreeIsJudgedByItsOwnTree(t *testing.T) {
	r := hubrig.NewRepo(t, map[string]string{".idem.yml": "version: 1\nnot_a_key: true\n"})
	r.Register()
	bad := r.Head()
	good := r.Commit(map[string]string{".idem.yml": hubrig.ValidConfig})
	wt := filepath.Join(t.TempDir(), "wt")
	r.Git("worktree", "add", "-q", "-b", "wtb", wt, bad) // this checkout holds the broken commit
	other := &hubrig.Repo{Dir: wt, Common: r.Common}
	if _, err := submit(t, Validator{}, other, good); err != nil {
		t.Errorf("the good commit was refused from a worktree at the broken one: %v", err)
	}
}

// A run the validator cannot even open is the hub's own failure, not the pusher's.
func TestARepoThatVanishedIsNotARefusal(t *testing.T) {
	err := Validator{}.Validate(context.Background(), api.Run{Sha: strings.Repeat("a", 40), Repo: api.RepoRef{MainDir: "/nonexistent/idem-test"}})
	var ref *api.Refusal
	if err == nil || errors.As(err, &ref) {
		t.Fatalf("want a plain error, got %v", err)
	}
}
