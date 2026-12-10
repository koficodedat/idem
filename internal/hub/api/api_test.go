package api

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

func sampleRun() Run {
	return Run{
		ID:    "r-20261208-141502-3f1c2ab",
		Proto: Proto,
		Repo: RepoRef{
			CommonDir: "/work/alpha/.git",
			MainDir:   "/work/alpha",
			Name:      "alpha",
			GitHub:    []GitHubRemote{{Remote: "origin", Owner: "acme", Name: "alpha"}},
		},
		Sha:       "3f1c2ab000000000000000000000000000000000",
		Tree:      "9a8b7c6000000000000000000000000000000000",
		Ref:       "refs/heads/feature-x",
		Remotes:   []string{"origin"},
		Class:     ClassNormal,
		State:     StateQueued,
		Submitted: time.Date(2026, 12, 8, 14, 15, 2, 0, time.UTC),
		Source:    Source{Kind: SourceLocalRepo, Path: "/work/alpha/.git", Sha: "3f1c2ab000000000000000000000000000000000"},
		PinRef:    "refs/idem/hub/r-20261208-141502-3f1c2ab",
	}
}

func TestRunRoundTrip(t *testing.T) {
	want := sampleRun()
	b, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodeRun(b)
	if err != nil {
		t.Fatal(err)
	}
	b2, _ := json.Marshal(got)
	if string(b) != string(b2) {
		t.Fatalf("round trip changed the run:\n%s\n%s", b, b2)
	}
}

// The field names are the on-disk format. A rename breaks every hub state directory, so this test pins them.
func TestRunFieldNamesAreStable(t *testing.T) {
	b, _ := json.Marshal(sampleRun())
	for _, key := range []string{
		`"id"`, `"proto"`, `"repo"`, `"sha"`, `"tree"`, `"ref"`, `"remotes"`, `"class"`, `"state"`, `"submitted"`,
		`"source"`, `"pin_ref"`, `"common_dir"`, `"github"`, `"kind"`,
	} {
		if !strings.Contains(string(b), key) {
			t.Errorf("missing key %s in %s", key, b)
		}
	}
}

func TestDecodeRunIgnoresUnknownFields(t *testing.T) {
	in := `{"id":"r-1","proto":1,"sha":"abc","state":"queued","from_the_future":{"x":1},"repo":{"name":"alpha","extra":true}}`
	r, err := DecodeRun([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	if r.ID != "r-1" || r.Repo.Name != "alpha" {
		t.Fatalf("got %+v", r)
	}
}

func TestDecodeRunRejectsBrokenInput(t *testing.T) {
	for name, in := range map[string]string{
		"empty":      ``,
		"not json":   `{"id":`,
		"no id":      `{"proto":1}`,
		"wrong type": `{"id":5}`,
	} {
		if _, err := DecodeRun([]byte(in)); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestBranch(t *testing.T) {
	for ref, want := range map[string]string{
		"refs/heads/feature-x":   "feature-x",
		"refs/heads/team/fix":    "team/fix",
		"refs/tags/v1":           "",
		"":                       "",
		"feature-x":              "",
		"refs/remotes/origin/ab": "",
	} {
		if got := (Run{Ref: ref}).Branch(); got != want {
			t.Errorf("Branch(%q) = %q, want %q", ref, got, want)
		}
	}
}

func TestRunStateHelpers(t *testing.T) {
	if !StateDone.Terminal() || StateQueued.Terminal() || StatePosting.Terminal() {
		t.Fatal("only done is terminal")
	}
	for _, s := range []State{StatePreparing, StateRunning} {
		if !s.Active() {
			t.Errorf("%s should be active", s)
		}
	}
	for _, s := range []State{StateQueued, StatePosting, StateDone} {
		if s.Active() {
			t.Errorf("%s should not be active", s)
		}
	}
}

func TestDecodeOutboxEntryIgnoresUnknownFields(t *testing.T) {
	e, err := DecodeOutboxEntry([]byte(`{"id":"p-1","run_id":"r-1","sha":"abc","state":"pending","new":1}`))
	if err != nil {
		t.Fatal(err)
	}
	if e.ID != "p-1" || e.State != PostPending {
		t.Fatalf("got %+v", e)
	}
	if _, err := DecodeOutboxEntry([]byte(`{}`)); err == nil {
		t.Fatal("an entry without an id must fail")
	}
}

func TestHelloAndHealthRoundTrip(t *testing.T) {
	h := Hello{Proto: Proto, Version: "0.5.0", Binary: "/bin/idem", PID: 7, Checks: []Check{{Name: "docker", OK: true}}}
	b, _ := json.Marshal(h)
	var got Hello
	if err := json.Unmarshal(b, &got); err != nil || got.Checks[0].Name != "docker" {
		t.Fatalf("hello: %v %+v", err, got)
	}
	hb, _ := json.Marshal(Health{Proto: Proto, Queued: 2})
	if !strings.Contains(string(hb), `"queued":2`) {
		t.Fatalf("health: %s", hb)
	}
}
