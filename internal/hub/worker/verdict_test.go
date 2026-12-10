package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/config"
	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/record"
	"github.com/koficodedat/idem/internal/runner"
	"github.com/koficodedat/idem/internal/status"
)

var (
	sha  = strings.Repeat("c", 40)
	tree = strings.Repeat("a", 40)
	zero = 0
	one  = 1
)

func cfg(order ...string) *config.Config { return &config.Config{JobOrder: order} }

// job is a finished job as the runner reports it: exit is the last step's own exit code, nil when something else
// ended the job.
func job(name string, exit *int) runner.JobResult {
	return runner.JobResult{Name: name, Mode: "observe", Exit: exit, OK: exit != nil && *exit == 0}
}

func outcome(ok bool, jobs ...runner.JobResult) *app.RunOutcome {
	order := make([]string, len(jobs))
	for i, j := range jobs {
		order[i] = j.Name
	}
	return &app.RunOutcome{Tree: tree, Config: cfg(order...), Result: &runner.Result{OK: ok, Jobs: jobs}}
}

// storeWith has a pass record for sha, as a green full run leaves one.
func storeWith(t *testing.T, reusedFrom string) record.Store {
	t.Helper()
	s := record.Store{Dir: t.TempDir()}
	p := record.Pass{Sha: sha, Tree: tree, Idem: "0.5.0", DurationMs: 93500, ReusedFrom: reusedFrom,
		Image: record.ImageRef{Platform: "linux/arm64", Digest: "sha256:" + strings.Repeat("d", 64)}}
	if err := s.WritePass(p); err != nil {
		t.Fatal(err)
	}
	return s
}

func judge(t *testing.T, ctx context.Context, store record.Store, out *app.RunOutcome, err error) api.Verdict {
	t.Helper()
	return verdictOf(ctx, store, sha, out, err)
}

func wantKind(t *testing.T, v api.Verdict, kind api.VerdictKind, reason string) {
	t.Helper()
	if v.Kind != kind || (reason != "" && v.Reason != reason) {
		t.Errorf("verdict %+v, want %s %q", v, kind, reason)
	}
	if v.Kind != api.VerdictPass && v.Detail == "" {
		t.Errorf("verdict %+v has no detail for the status", v)
	}
	if strings.ContainsAny(v.Detail, "\n\t") {
		t.Errorf("detail %q is not one line", v.Detail)
	}
}

func TestAGreenRunPassesWithTheAttestation(t *testing.T) {
	v := judge(t, context.Background(), storeWith(t, ""), outcome(true, job("a", &zero), job("b", &zero)), nil)
	wantKind(t, v, api.VerdictPass, "")
	if want := "img=linux/arm64 v=0.5.0 93s"; v.Detail != want {
		t.Errorf("detail %q, want %q", v.Detail, want)
	}
	// The detail is what follows the prefix in the posted description, so verify reads the whole line back.
	a, ok := status.Parse("idem/1 tree=" + tree + " " + v.Detail)
	if !ok || !a.OK || a.Tree != tree || a.Platform != "linux/arm64" {
		t.Errorf("verify cannot read %q: %+v", v.Detail, a)
	}
}

func TestAPassThatReusedAnotherCommitSaysSo(t *testing.T) {
	other := strings.Repeat("e", 40)
	v := judge(t, context.Background(), storeWith(t, other), outcome(true, job("a", &zero)), nil)
	wantKind(t, v, api.VerdictPass, "")
	if !strings.HasSuffix(v.Detail, " reused="+other[:7]) {
		t.Errorf("detail %q", v.Detail)
	}
}

// The run passed but left no pass record to vouch for it: idem's fault, never a pass.
func TestAGreenRunWithoutAPassRecordIsNotTested(t *testing.T) {
	v := judge(t, context.Background(), record.Store{Dir: t.TempDir()}, outcome(true, job("a", &zero)), nil)
	wantKind(t, v, api.VerdictNotTested, "records")
}

// A run that passed in every job but could not store its records is not tested, not failed: the code is fine.
func TestARunThatCouldNotWriteItsRecordsIsNotTested(t *testing.T) {
	v := judge(t, context.Background(), storeWith(t, ""), outcome(true, job("a", &zero)), errors.New("write run record: disk full"))
	wantKind(t, v, api.VerdictNotTested, "records")
	if !strings.Contains(v.Detail, "disk full") {
		t.Errorf("detail %q", v.Detail)
	}
}

func TestAFailedJobFailsTheRunNamingTheJobsInConfigOrder(t *testing.T) {
	out := outcome(false, job("lint", &zero), job("e2e", &one), job("audit", &one))
	v := judge(t, context.Background(), storeWith(t, ""), out, nil)
	wantKind(t, v, api.VerdictFailure, "")
	if want := "failed: e2e,audit"; v.Detail != want {
		t.Errorf("detail %q, want %q", v.Detail, want)
	}
	if _, ok := status.Parse("idem/1 tree=" + tree + " " + v.Detail); !ok {
		t.Errorf("verify cannot read %q", v.Detail)
	}
}

// A failure is a failure whatever else went wrong around it (a clock, a queue): the code failed.
func TestAFailureBeatsASlowJobBesideIt(t *testing.T) {
	out := outcome(false, job("lint", &one), job("e2e", nil))
	slow := &runner.SlowError{Jobs: []runner.JobResult{{Name: "e2e", Stop: runner.StopTimeout}}}
	v := judge(t, context.Background(), storeWith(t, ""), out, slow)
	wantKind(t, v, api.VerdictFailure, "")
	if v.Detail != "failed: lint" {
		t.Errorf("detail %q", v.Detail)
	}
}

// With a long list of failures the detail still fits the description and keeps whole names.
func TestALongFailureListIsCut(t *testing.T) {
	var jobs []runner.JobResult
	for i := range 20 {
		jobs = append(jobs, job(fmt.Sprintf("a-rather-long-job-name-%d", i), &one))
	}
	v := judge(t, context.Background(), storeWith(t, ""), outcome(false, jobs...), nil)
	line := "idem/1 tree=" + tree + " " + v.Detail
	if n := utf8.RuneCountInString(line); n > status.MaxDescription || !strings.HasSuffix(v.Detail, "…") {
		t.Errorf("detail %q (%d characters)", v.Detail, n)
	}
	if a, ok := status.Parse(line); !ok || !a.Cut || len(a.Failed) == 0 {
		t.Errorf("verify cannot read %q: %+v", line, a)
	}
}

func TestAJobTheTimeoutStoppedIsNotTested(t *testing.T) {
	out := outcome(false, job("lint", &zero), job("e2e", nil))
	slow := &runner.SlowError{Jobs: []runner.JobResult{{Name: "e2e", Stop: runner.StopTimeout, Limit: 8 * time.Minute}}}
	v := judge(t, context.Background(), storeWith(t, ""), out, slow)
	wantKind(t, v, api.VerdictNotTested, "timeout")
	if v.Detail != "e2e too slow (8m0s timeout)" {
		t.Errorf("detail %q", v.Detail)
	}
}

func TestAHungJobIsNotTested(t *testing.T) {
	slow := &runner.SlowError{Jobs: []runner.JobResult{{Name: "e2e", Stop: runner.StopNoProgress, Limit: 5 * time.Minute}}}
	v := judge(t, context.Background(), storeWith(t, ""), outcome(false, job("e2e", nil)), slow)
	wantKind(t, v, api.VerdictNotTested, "no-progress")
	if v.Detail != "e2e made no progress for 5m0s" {
		t.Errorf("detail %q", v.Detail)
	}
}

func TestDockerFailingToStartAJobIsNotTested(t *testing.T) {
	nt := &runner.NotTestedError{Jobs: []string{"e2e"}, Reason: "docker could not start the container (exit 125): no space left"}
	v := judge(t, context.Background(), storeWith(t, ""), outcome(false, job("e2e", nil)), nt)
	wantKind(t, v, api.VerdictNotTested, "docker")
	if !strings.Contains(v.Detail, "e2e") || !strings.Contains(v.Detail, "no space left") {
		t.Errorf("detail %q", v.Detail)
	}
	other := &runner.NotTestedError{Jobs: []string{"e2e"}, Reason: "no log file"}
	wantKind(t, judge(t, context.Background(), storeWith(t, ""), outcome(false, job("e2e", nil)), other), api.VerdictNotTested, "idem")
}

func TestARepeatedMemoryKillIsNotTested(t *testing.T) {
	// As the runner reports it in enforce: the job is marked Resource (which Failed counts), has no exit, and the run ends
	// with a ResourceError. The hook refuses that run and posts nothing; the hub must not call it a failure.
	err := &load.ResourceError{Job: "e2e", Attempts: 2, Exhausted: "memory"}
	killed := runner.JobResult{Name: "e2e", Mode: "enforce", Resource: true}
	v := judge(t, context.Background(), storeWith(t, ""), outcome(false, killed), err)
	wantKind(t, v, api.VerdictNotTested, "memory")
	if !strings.Contains(v.Detail, "e2e") {
		t.Errorf("detail %q does not name the job", v.Detail)
	}
	// Another job failed by itself in the same run: the refusal still comes first, as it does in the hook.
	failed := job("unit", &one)
	wantKind(t, judge(t, context.Background(), storeWith(t, ""), outcome(false, failed, killed), err), api.VerdictNotTested, "memory")
	// Killed for memory in observe mode (no refusal): the runner counts it a resource failure, as the hook records it.
	seen := runner.JobResult{Name: "e2e", Mode: "observe", Resource: true}
	wantKind(t, judge(t, context.Background(), storeWith(t, ""), outcome(false, seen), nil), api.VerdictFailure, "")
}

// A cancelled run says it was stopped; the engine ignores the answer, but it must not read as a pass or a failure.
func TestACancelledRunIsNotTested(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	out := outcome(false, job("a", &one)) // a job that failed because the container was killed
	v := judge(t, ctx, storeWith(t, ""), out, fmt.Errorf("%w (context canceled): not tested", runner.ErrInterrupted))
	wantKind(t, v, api.VerdictNotTested, "interrupted")
	v = judge(t, ctx, storeWith(t, ""), nil, errors.New("anything"))
	wantKind(t, v, api.VerdictNotTested, "interrupted")
}

// Docker down is worth a retry.
func TestDockerDownIsNotTested(t *testing.T) {
	err := fmt.Errorf("%w (exit status 1). Start Docker Desktop", app.ErrDockerDown)
	wantKind(t, judge(t, context.Background(), storeWith(t, ""), nil, err), api.VerdictNotTested, "docker-down")
}

// A precondition a retry cannot change is an error.
func TestPreconditionsAreErrors(t *testing.T) {
	for name, c := range map[string]struct {
		err    error
		reason string
	}{
		"inputs changed": {&runner.PreconditionError{Err: fmt.Errorf("%w: the pin was made for x", runner.ErrInputsChanged)}, "inputs-changed"},
		"not pinned":     {&runner.PreconditionError{Err: fmt.Errorf("%w: run `idem image bump`", runner.ErrNotPinned)}, "not-pinned"},
		"idem too old":   {fmt.Errorf("%w: it needs idem 9.0.0", app.ErrTooOld), "idem-too-old"},
		"no config":      {errors.New(".idem.yml at abc1234: file does not exist"), "precondition"},
		"other":          {&runner.PreconditionError{Err: errors.New("this machine runs linux/riscv; .idem.yml pins only linux/arm64")}, "precondition"},
	} {
		t.Run(name, func(t *testing.T) {
			wantKind(t, judge(t, context.Background(), storeWith(t, ""), nil, c.err), api.VerdictError, c.reason)
		})
	}
}

func TestInputsChangedSaysToBumpTheImage(t *testing.T) {
	err := &runner.PreconditionError{Err: fmt.Errorf("%w: the pin was made for x", runner.ErrInputsChanged)}
	if v := judge(t, context.Background(), storeWith(t, ""), nil, err); v.Detail != "image inputs changed; bump the image" {
		t.Errorf("detail %q", v.Detail)
	}
}

// A missing image after the hub pulled is a pull that did not take: worth one more try.
func TestAMissingImageIsNotTested(t *testing.T) {
	err := &runner.PreconditionError{Err: fmt.Errorf("%w: x@sha256:1", runner.ErrImageMissing)}
	wantKind(t, judge(t, context.Background(), storeWith(t, ""), nil, err), api.VerdictNotTested, "image-missing")
}

// Nothing failed, nothing errored, and the run still did not pass: say so, never pass.
func TestARunWithNoVerdictIsNotTested(t *testing.T) {
	v := judge(t, context.Background(), storeWith(t, ""), outcome(false, job("a", nil)), nil)
	wantKind(t, v, api.VerdictNotTested, "no-verdict")
}

func TestEveryVerdictDetailFitsTheDescription(t *testing.T) {
	long := strings.Repeat("word ", 80)
	for _, err := range []error{
		&runner.NotTestedError{Jobs: []string{"e2e"}, Reason: long},
		fmt.Errorf("%s: %w", long, app.ErrTooOld),
		errors.New(long),
	} {
		v := judge(t, context.Background(), storeWith(t, ""), nil, err)
		if n := len([]rune(status.Describe(tree, v.Detail))); n > status.MaxDescription {
			t.Errorf("%d runes for %+v", n, v)
		}
		if len([]rune(v.Detail)) > status.MaxDescription-len("idem/1 tree=")-len(tree)-1-len("not tested: ") {
			t.Errorf("detail is not cut to fit after the prefixes: %d runes", len([]rune(v.Detail)))
		}
	}
}
