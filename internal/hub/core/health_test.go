package core_test

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
	"github.com/koficodedat/idem/internal/hub/policy"
)

// These tests drive the engine's pause (design 4.10): a fake health source says what Docker and the disk are doing, the
// fake clock moves between readings, and the worker is scripted. Nothing here touches Docker or a real disk.

const probeEvery = 10 * time.Second

const (
	dockerText = "Docker is not answering"
	pausedDock = "queued · " + dockerText
)

// healthRig is a rig whose engine reads a fake health source. The first reading is already done, so the engine
// dispatches as usual.
func healthRig(t *testing.T, set policy.Settings) (*rig, *hubtest.Health) {
	t.Helper()
	r := newRig(t, set)
	h := hubtest.NewHealth()
	r.health = h
	r.restart()
	r.probe(1)
	return r, h
}

// probe makes the engine read its health source n times, a reading interval apart.
func (r *rig) probe(n int) {
	r.t.Helper()
	for i := 0; i < n; i++ {
		r.eng.CheckHealth(context.Background())
		r.clock.Advance(probeEvery)
	}
}

func (r *rig) pause() *api.Pause { return r.eng.Health().Pause }

func (r *rig) wantRunning(why string) {
	r.t.Helper()
	if p := r.pause(); p != nil {
		r.t.Fatalf("%s: paused: %+v", why, p)
	}
}

func (r *rig) wantPaused(why string, cause api.PauseCause, text string) {
	r.t.Helper()
	p := r.pause()
	if p == nil {
		r.t.Fatalf("%s: not paused", why)
	}
	if p.Cause != cause || p.Text != text {
		r.t.Fatalf("%s: paused for %s %q, want %s %q", why, p.Cause, p.Text, cause, text)
	}
}

// Until the first reading the engine does not know whether Docker answers, so it starts nothing. That matters after a
// restart in the middle of an outage: the queue must not run into a dead Docker before the first check.
func TestNothingStartsBeforeTheFirstReading(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 2, Fair: true})
	r.health = hubtest.NewHealth()
	r.restart()
	r.submit(branchSub("a"))
	r.settle()
	if got := r.get("a").State; got != api.StateQueued {
		t.Fatalf("state %s before any reading, want queued", got)
	}
	if n := r.worker.CallsFor(hex40("a")); n != 0 {
		t.Fatalf("the worker ran %d times before the first reading", n)
	}
	r.wantRunning("held at start is not a pause to report")
	r.probe(1)
	r.settle()
	if got := r.get("a").State; got != api.StateDone {
		t.Errorf("state %s after a healthy reading, want done", got)
	}
}

// OnPause hears of a pause, of a change of its cause, and of its end, and not of the start-up hold ending.
func TestOnPauseHearsOnlyWhatTheOwnerWouldCareAbout(t *testing.T) {
	var heard []string
	r := newRig(t, policy.Settings{Cap: 2, Fair: true})
	h := hubtest.NewHealth()
	r.health = h
	r.onPause = func(p *api.Pause) {
		if p == nil {
			heard = append(heard, "resumed")
			return
		}
		heard = append(heard, p.Text)
	}
	r.restart()
	r.probe(1) // the hold ends
	h.SetFree(1)
	r.probe(1)
	h.SetFree(0.5)
	r.probe(3) // the same cause, a smaller figure: not news
	h.DockerDown()
	r.probe(2)
	h.DockerUp()
	h.SetFree(50)
	r.probe(2)
	want := []string{"low disk (1.0 GiB free)", dockerText, "resumed"}
	if len(heard) != len(want) {
		t.Fatalf("heard %q, want %q", heard, want)
	}
	for i := range want {
		if heard[i] != want[i] {
			t.Errorf("heard %q, want %q", heard, want)
			break
		}
	}
}

// A first reading in which Docker does not answer keeps the hold, and a second one makes it a pause.
func TestADeadDockerAtStartIsAPauseAfterTwoReadings(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 2, Fair: true})
	h := hubtest.NewHealth()
	h.DockerDown()
	r.health = h
	r.restart()
	r.submit(branchSub("a"))
	r.probe(1)
	r.wantRunning("one failed reading")
	r.settle()
	if n := r.worker.CallsFor(hex40("a")); n != 0 {
		t.Fatalf("the worker ran after one failed reading at start")
	}
	r.probe(1)
	r.wantPaused("two failed readings", api.PauseDocker, dockerText)
}

func TestDockerNotAnsweringPausesAfterTwoFailedChecks(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.DockerDown()
	r.probe(1)
	r.wantRunning("one failed check")
	r.submit(branchSub("a")) // one failed check is a blip: this one still starts
	r.settle()
	if got := r.get("a").State; got != api.StateDone {
		t.Fatalf("run a: state %s after one failed check, want done", got)
	}
	r.probe(1)
	r.wantPaused("two failed checks", api.PauseDocker, dockerText)
	if !r.pause().Since.After(epoch) {
		t.Errorf("since %v was not set", r.pause().Since)
	}
	r.submit(branchSub("b"))
	r.settle()
	if got := r.get("b").State; got != api.StateQueued {
		t.Errorf("run b: state %s while paused, want queued", got)
	}
	if n := r.worker.CallsFor(hex40("b")); n != 0 {
		t.Errorf("the worker ran b %d times while paused", n)
	}
	r.noErrors()
}

// One good check between two failures is not a recovery: the failures must be in a row.
func TestAFailedCheckThenAGoodOneIsNotAPause(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	for i := 0; i < 4; i++ {
		h.DockerDown()
		r.probe(1)
		h.DockerUp()
		r.probe(1)
	}
	r.wantRunning("failures that never come in a row")
}

func TestLowDiskPausesAtOnceAndNamesTheFreeSpace(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.SetFree(2) // exactly the limit is enough
	r.probe(1)
	r.wantRunning("free space at the limit")
	h.SetFree(1.4)
	r.probe(1)
	r.wantPaused("1.4 GiB free", api.PauseDisk, "low disk (1.4 GiB free)")
	r.submit(branchSub("a"))
	r.settle()
	if got := r.get("a").State; got != api.StateQueued {
		t.Errorf("state %s on a low disk, want queued", got)
	}
	if got := r.texts("a"); len(got) != 1 || got[0] != "queued · low disk (1.4 GiB free)" {
		t.Errorf("a was told %q", got)
	}
}

// The limit is the hub's own setting, not a constant.
func TestTheLimitIsTheOptionsMinFree(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 2, Fair: true})
	h := hubtest.NewHealth()
	r.health, r.minFree = h, 10<<30
	r.restart()
	h.SetFree(9)
	r.probe(1)
	r.wantPaused("9 GiB free under a 10 GiB limit", api.PauseDisk, "low disk (9.0 GiB free)")
}

// Docker first when both hold: it is the one that needs the owner.
func TestDockerIsNamedBeforeTheDisk(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.SetFree(0.5)
	r.probe(1)
	r.wantPaused("disk", api.PauseDisk, "low disk (0.5 GiB free)")
	h.DockerDown()
	r.probe(2)
	r.wantPaused("disk and docker", api.PauseDocker, dockerText)
}

// Docker comes back, and the hub waits for two good checks in a row before it starts anything. A failure in between
// starts the count again, and it does not end the pause.
func TestResumeNeedsTwoGoodChecksInARow(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.DockerDown()
	r.probe(2)
	r.wantPaused("down", api.PauseDocker, dockerText)
	r.submit(branchSub("a"))

	h.DockerUp()
	r.probe(1)
	r.wantPaused("one good check", api.PauseDocker, dockerText)
	h.DockerDown()
	r.probe(1) // a single failure while paused is still the same pause
	r.wantPaused("flap", api.PauseDocker, dockerText)
	h.DockerUp()
	r.probe(1)
	r.wantPaused("one good check after the flap", api.PauseDocker, dockerText)
	r.settle()
	if n := r.worker.CallsFor(hex40("a")); n != 0 {
		t.Fatalf("a started on one good check")
	}
	r.probe(1)
	r.wantRunning("two good checks in a row")
	r.settle()
	if got := r.get("a").State; got != api.StateDone || r.get("a").Outcome != api.OutcomePass {
		t.Errorf("run a: %s/%s after the resume, want done/pass", got, r.get("a").Outcome)
	}
	r.noErrors()
}

// The disk resumes only when it is well over the limit, so a volume that hovers around it does not make the hub flap.
func TestDiskResumesOnlyWellAboveTheLimit(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.SetFree(1.9)
	r.probe(1)
	r.wantPaused("1.9", api.PauseDisk, "low disk (1.9 GiB free)")
	h.SetFree(2.1) // over the limit, under the resume level
	r.probe(4)
	r.wantPaused("2.1 for four checks", api.PauseDisk, "low disk (1.9 GiB free)")
	h.SetFree(2.6)
	r.probe(1)
	r.wantPaused("one check at 2.6", api.PauseDisk, "low disk (1.9 GiB free)")
	r.probe(1)
	r.wantRunning("two checks at 2.6")
}

// A volume the engine cannot read is not a reason to stop: the checks say so elsewhere.
func TestUnreadableFreeSpaceDoesNotPause(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.FreeUnknown()
	r.probe(3)
	r.wantRunning("free space unknown")
}

// A queued run's status says why it waits, tells it only when the reason appears or goes, and goes back to the place and
// the wait when the hub starts again. The limits of progress.go decide how soon.
func TestTheStatusSaysWhyAndOnlyWhenTheStateChanges(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 1, Fair: true})
	r.submit(branchSub("a")) // takes the only slot; its worker has not run yet
	r.submit(branchSub("b"))
	r.deliver()
	if got := r.texts("b"); len(got) != 1 || got[0] != "queued #1" {
		t.Fatalf("b was told %q before the pause", got)
	}
	h.DockerDown()
	r.probe(2)
	r.wantPaused("down", api.PauseDocker, dockerText)
	r.deliver()
	if got := r.texts("b"); len(got) != 1 {
		t.Fatalf("b was told %q inside the gap between queued posts", got)
	}
	// The pause is told as soon as the gap allows, with no other event to carry it.
	r.clock.Advance(core.MinQueuedGap)
	r.probe(1)
	r.deliver()
	got := r.texts("b")
	if len(got) != 2 || got[1] != pausedDock {
		t.Fatalf("b was told %q, want the place and then %q", got, pausedDock)
	}
	// Hours of the same trouble are not news.
	for i := 0; i < 60; i++ {
		r.probe(1)
		r.deliver()
	}
	r.clock.Advance(time.Hour)
	r.probe(3)
	r.deliver()
	if got := r.texts("b"); len(got) != 2 {
		t.Errorf("b was told %q while nothing changed", got)
	}
	// Docker is back: the place returns, once.
	h.DockerUp()
	r.probe(2)
	r.wantRunning("docker back")
	r.clock.Advance(core.MinQueuedGap)
	r.probe(1)
	r.deliver()
	got = r.texts("b")
	if len(got) != 3 || got[2] != "queued #1" {
		t.Errorf("b was told %q after the resume, want the place again", got)
	}
	if !strings.HasPrefix(got[1], "queued · ") {
		t.Errorf("the reason does not read as a queued line: %q", got[1])
	}
	r.noErrors()
}

// A hub on policy fifo has no progress posts, but a run that arrives while it is paused still says why it waits.
func TestAFifoHubSaysWhyOnSubmit(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2})
	h.DockerDown()
	r.probe(2)
	r.submit(branchSub("a"))
	r.deliver()
	if got := r.texts("a"); len(got) != 1 || got[0] != pausedDock {
		t.Errorf("a was told %q, want %q", got, pausedDock)
	}
	r.settle()
	if n := r.worker.CallsFor(hex40("a")); n != 0 {
		t.Errorf("the worker ran a %d times while paused", n)
	}
}

// Submissions are accepted and kept on disk while paused, and a hub that restarts in the middle of the outage still
// holds them.
func TestSubmissionsAreKeptOnDiskWhilePaused(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.SetFree(0.2)
	r.probe(1)
	got := r.submit(branchSub("a"))
	if got.State != api.StateQueued || got.ID == "" {
		t.Fatalf("submit answered %+v", got)
	}
	runs, _, err := r.store.LoadRuns()
	if err != nil || len(runs) != 1 || runs[0].Sha != hex40("a") || runs[0].State != api.StateQueued {
		t.Fatalf("on disk: %+v, %v", runs, err)
	}
	r.restart() // the hub died and came back; the disk is still full
	r.settle()
	if n := r.worker.CallsFor(hex40("a")); n != 0 {
		t.Fatalf("the restarted hub ran a before its first reading")
	}
	r.probe(1)
	r.wantPaused("after the restart", api.PauseDisk, "low disk (0.2 GiB free)")
	r.settle()
	if n := r.worker.CallsFor(hex40("a")); n != 0 {
		t.Fatalf("the restarted hub ran a on a full disk")
	}
	h.SetFree(50)
	r.probe(2)
	r.settle()
	if got := r.get("a"); got.State != api.StateDone || got.Outcome != api.OutcomePass {
		t.Errorf("run a: %s/%s once the disk has room", got.State, got.Outcome)
	}
}

// A low disk stops new runs. It does not stop a run that has begun.
func TestALowDiskDoesNotKillARunningRun(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	var stopped atomic.Bool
	r.custom = workerFunc(func(ctx context.Context, _ api.Run, view core.View) api.Verdict {
		view.Started()
		h.SetFree(0.3)
		r.probe(2)
		stopped.Store(ctx.Err() != nil)
		return api.Verdict{Kind: api.VerdictPass, Detail: "ok"}
	})
	r.restart()
	r.probe(1)
	r.submit(branchSub("a"))
	r.sp.RunAll()
	if stopped.Load() {
		t.Error("the worker's context ended when the disk ran low")
	}
	r.wantPaused("disk", api.PauseDisk, "low disk (0.3 GiB free)")
	r.settle()
	if got := r.get("a"); got.State != api.StateDone || got.Outcome != api.OutcomePass {
		t.Errorf("run a: %s/%s, want done/pass", got.State, got.Outcome)
	}
}

type workerFunc func(ctx context.Context, run api.Run, view core.View) api.Verdict

func (f workerFunc) Run(ctx context.Context, run api.Run, view core.View) api.Verdict {
	return f(ctx, run, view)
}

// A run whose Docker dies while it runs ends not tested with a reason that names Docker. The engine requeues it once
// for that reason, and counts it as a requeue and not as a hub restart. It also takes the verdict as proof that Docker
// is down, so the requeued run does not start again into the same outage and use up its one retry.
func TestDockerDyingMidRunRequeuesOnceWithoutARestart(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	r.worker.On(hex40("a"), hubtest.NotTested(api.ReasonDockerDown), hubtest.Pass("ok"))
	r.submit(branchSub("a"))
	r.sp.RunAll() // the first attempt: Docker dies; the health source has not noticed yet
	run := r.get("a")
	if run.State != api.StateQueued || run.Restarts != 0 || run.Attempt != 1 || len(run.Requeued) != 1 || run.Requeued[0] != api.ReasonDockerDown {
		t.Fatalf("after the verdict: %s restarts %d attempt %d requeued %v", run.State, run.Restarts, run.Attempt, run.Requeued)
	}
	r.wantPaused("a docker verdict", api.PauseDocker, dockerText)
	r.settle()
	if n := r.worker.CallsFor(hex40("a")); n != 1 {
		t.Fatalf("the worker ran %d times while Docker was down, want 1", n)
	}
	r.probe(1)
	r.wantPaused("one good check", api.PauseDocker, dockerText)
	r.probe(1)
	r.wantRunning("two good checks")
	r.settle()
	run = r.get("a")
	if run.State != api.StateDone || run.Outcome != api.OutcomePass || run.Attempt != 1 {
		t.Errorf("run a: %s/%s attempt %d, want done/pass after one retry", run.State, run.Outcome, run.Attempt)
	}
	_ = h
	r.noErrors()
}

// Docker that dies again for the same run ends it not tested: one retry for each reason, as before.
func TestDockerDyingTwiceEndsTheRunNotTested(t *testing.T) {
	r, _ := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	r.worker.On(hex40("a"), hubtest.NotTested(api.ReasonDocker))
	r.submit(branchSub("a"))
	for i := 0; i < 4; i++ {
		r.sp.RunAll()
		r.probe(2)
	}
	r.settle()
	run := r.get("a")
	if run.State != api.StateDone || run.Outcome != api.OutcomeNotTested || run.Reason != api.ReasonDocker {
		t.Fatalf("run a: %s/%s reason %q, want done/not-tested/docker", run.State, run.Outcome, run.Reason)
	}
	if n := r.worker.CallsFor(hex40("a")); n != 2 {
		t.Errorf("the worker ran %d times, want 2", n)
	}
}

// "docker" and "docker-down" are one thing to a run: Docker failed it. A run that Docker fails a second time ends, even
// when the two verdicts name it differently.
func TestDockerFailingARunTwiceUnderTwoNamesEndsIt(t *testing.T) {
	r, _ := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	r.worker.On(hex40("a"), hubtest.NotTested(api.ReasonDocker), hubtest.NotTested(api.ReasonDockerDown), hubtest.Pass("ok"))
	r.submit(branchSub("a"))
	for i := 0; i < 5; i++ {
		r.sp.RunAll()
		r.probe(2)
	}
	r.settle()
	run := r.get("a")
	if run.State != api.StateDone || run.Outcome != api.OutcomeNotTested {
		t.Fatalf("run a: %s/%s, want done/not-tested", run.State, run.Outcome)
	}
	if n := r.worker.CallsFor(hex40("a")); n != 2 {
		t.Errorf("the worker ran %d times, want 2", n)
	}
}

// A job that could not start a container ("docker") says little about Docker as a whole: the probe answers, so the hub
// is not paused and the other runs are not told that Docker is down. Only a verdict that Docker did not answer at all
// ("docker-down") is taken as proof.
func TestAJobStartFailureDoesNotPauseWhileTheProbeAnswers(t *testing.T) {
	r, _ := healthRig(t, policy.Settings{Cap: 1, Fair: true})
	r.worker.On(hex40("a"), hubtest.NotTested(api.ReasonDocker), hubtest.Pass("ok"))
	r.submit(branchSub("a"))
	r.submit(sub("o", "br-o", "o"))
	r.clock.Advance(core.MinQueuedGap)
	r.sp.RunAll()
	r.wantRunning("a docker verdict while every reading says Docker answers")
	r.probe(1)
	r.wantRunning("a healthy reading after it")
	for _, text := range r.texts("o") {
		if strings.Contains(text, dockerText) {
			t.Errorf("run o was told %q although Docker answers", text)
		}
	}
	r.settle()
	if run := r.get("a"); run.State != api.StateDone || run.Outcome != api.OutcomePass || run.Attempt != 1 {
		t.Errorf("run a: %s/%s attempt %d, want done/pass after one retry", run.State, run.Outcome, run.Attempt)
	}
}

// The same verdict counts as one failed reading: with the next reading failing too, the hub pauses.
func TestAJobStartFailureAndOneFailedReadingPause(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 1, Fair: true})
	r.worker.On(hex40("a"), hubtest.NotTested(api.ReasonDocker), hubtest.Pass("ok"))
	r.submit(branchSub("a"))
	r.sp.RunAll()
	r.wantRunning("the verdict alone")
	h.DockerDown()
	r.probe(1)
	r.wantPaused("the verdict and one failed reading", api.PauseDocker, dockerText)
}

// The pause is not forgotten when its cause moves from the disk to Docker and back: the disk still resumes only at 25%
// over the limit, so a volume at 2.1 GiB does not end a pause that began at 1.9.
func TestTheDiskResumeLevelHoldsAcrossADockerPause(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.SetFree(1.9)
	r.probe(1)
	r.wantPaused("the disk is low", api.PauseDisk, "low disk (1.9 GiB free)")
	h.DockerDown()
	r.probe(2)
	r.wantPaused("Docker is down too", api.PauseDocker, dockerText)
	h.DockerUp()
	h.SetFree(2.1) // over the limit of 2, under the resume level of 2.5
	r.probe(3)
	r.wantPaused("Docker is back, the disk is still under the resume level", api.PauseDisk, "low disk (2.1 GiB free)")
	h.SetFree(2.6)
	r.probe(1)
	r.wantPaused("one good reading", api.PauseDisk, "low disk (2.1 GiB free)")
	r.probe(1)
	r.wantRunning("two good readings over the resume level")
}

// The pause is not forgotten the other way round either: a disk that fell under the limit while Docker was the cause
// is held to the resume level when Docker comes back.
func TestTheDiskResumeLevelAppliesToADiskThatFellDuringADockerPause(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.DockerDown()
	r.probe(2)
	h.SetFree(1.9)
	r.probe(1)
	h.DockerUp()
	h.SetFree(2.1)
	r.probe(3)
	r.wantPaused("Docker is back, the disk is under the resume level", api.PauseDisk, "low disk (2.1 GiB free)")
}

// A reading that never returns must not stop the pause from working. The engine gives up on it after the read limit,
// says the health is unknown, and goes on with the next reading; it asks a source that is still stuck only once.
func TestAHungReadingIsUnknownAndDoesNotFreezeThePause(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 2, Fair: true})
	block := make(chan struct{})
	var entered atomic.Int32
	var answer atomic.Pointer[core.Vitals]
	r.health = core.HealthFunc(func(ctx context.Context) core.Vitals {
		entered.Add(1)
		if v := answer.Load(); v != nil {
			return *v
		}
		<-block
		return core.Vitals{}
	})
	r.restart()
	r.submit(branchSub("a"))

	done := make(chan struct{})
	go func() { r.eng.CheckHealth(context.Background()); close(done) }()
	waitFor(t, func() bool { return r.clock.Waiting() > 0 })
	r.clock.Advance(core.DefaultHealthTimeout)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("CheckHealth did not return after the read limit")
	}
	if !r.eng.Health().HealthUnknown {
		t.Errorf("the health is not shown as unknown")
	}
	r.settle()
	if n := r.worker.CallsFor(hex40("a")); n != 0 {
		t.Errorf("the worker ran %d times with the health unknown at start", n)
	}
	r.eng.CheckHealth(context.Background()) // the source is still stuck: not asked again
	if n := entered.Load(); n != 1 {
		t.Errorf("the stuck source was entered %d times, want 1", n)
	}

	good := core.Vitals{DockerOK: true, FreeKnown: true, FreeBytes: 100 << 30}
	answer.Store(&good)
	close(block) // the stuck read ends; its answer is old and is dropped
	waitFor(t, func() bool { r.eng.CheckHealth(context.Background()); return !r.eng.Health().HealthUnknown })
	r.settle()
	if got := r.get("a").State; got != api.StateDone {
		t.Errorf("state %s once the source answers, want done", got)
	}
}

// One volume that does not answer (a hung mount) leaves the disk part of the reading unknown: a pause for the disk is
// kept, and the other volumes' room does not end it. Docker's part is read as usual.
func TestAnUnreadableVolumeKeepsADiskPause(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.SetFree(1.9)
	r.probe(1)
	r.wantPaused("low disk", api.PauseDisk, "low disk (1.9 GiB free)")
	h.SetFree(50)
	h.DiskHung(true)
	r.probe(4)
	r.wantPaused("another volume has room, one does not answer", api.PauseDisk, "low disk (1.9 GiB free)")
	if !r.eng.Health().HealthUnknown {
		t.Errorf("an unreadable volume is not shown as unknown health")
	}
	h.DiskHung(false)
	r.probe(2)
	r.wantRunning("the volume answers again")
	if r.eng.Health().HealthUnknown {
		t.Errorf("the health is still shown as unknown")
	}
}

// And a healthy hub is not paused by a volume that does not answer: nothing says the disk is low.
func TestAnUnreadableVolumeDoesNotPauseAHealthyHub(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 2, Fair: true})
	h.DiskHung(true)
	r.probe(4)
	r.wantRunning("one volume does not answer")
	h.DockerDown()
	r.probe(2)
	r.wantPaused("Docker's part is still read", api.PauseDocker, dockerText)
}

// A pause and its end are told to the runs that wait, in their event logs: the hook of a held push follows that log,
// and would otherwise print nothing for as long as the outage lasts.
func TestQueuedRunsAreToldWhenAPauseBeginsAndEnds(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 1, Fair: true})
	r.submit(branchSub("a")) // takes the only slot; its worker has not run yet
	q := r.submit(branchSub("q"))
	notes := func() []string {
		evs, err := r.eng.Events(q.ID)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, ev := range evs {
			if ev.Kind == api.EventNote {
				out = append(out, ev.Text)
			}
		}
		return out
	}
	h.DockerDown()
	r.probe(1)
	if got := notes(); len(got) != 0 {
		t.Fatalf("notes after one failed reading: %q, want none", got)
	}
	r.probe(1)
	got := notes()
	if len(got) != 1 || !strings.Contains(got[0], dockerText) {
		t.Fatalf("notes after the pause began: %q, want one that says %q", got, dockerText)
	}
	r.probe(3) // still paused for the same cause: nothing new to say
	h.DockerUp()
	r.probe(2)
	got = notes()
	if len(got) != 2 || !strings.Contains(got[1], "dispatch resumed") {
		t.Fatalf("notes after the pause ended: %q, want a second one that says dispatch resumed", got)
	}
}

// The pause changes nothing on disk but statuses, and the hub that restarts still runs everything once. A hub with no
// health source never pauses: Pause is nil and the options do nothing.
func TestAHubWithoutAHealthSourceNeverPauses(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 2, Fair: true})
	r.eng.CheckHealth(context.Background()) // harmless
	r.submit(branchSub("a"))
	r.settle()
	if got := r.get("a").State; got != api.StateDone {
		t.Errorf("state %s", got)
	}
	if r.pause() != nil {
		t.Errorf("paused: %+v", r.pause())
	}
}

// The drain's pause is still a pause of its own and has no way back, whatever the health says.
func TestTheDrainStaysPausedWhenHealthReturns(t *testing.T) {
	r, h := healthRig(t, policy.Settings{Cap: 1, Fair: true})
	h.DockerDown()
	r.probe(2)
	r.eng.Pause()
	h.DockerUp()
	r.probe(3)
	r.wantRunning("health is back")
	r.submit(branchSub("a"))
	r.settle()
	if got := r.get("a").State; got != api.StateQueued {
		t.Errorf("state %s after Pause, want queued", got)
	}
}

// The watcher reads until its context ends, then stops.
func TestWatchHealthReadsOnTheClockAndStops(t *testing.T) {
	r := newRig(t, policy.Settings{Cap: 2, Fair: true})
	h := hubtest.NewHealth()
	r.health = h
	r.restart()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.eng.WatchHealth(ctx); close(done) }()
	waitFor(t, func() bool { return h.Reads() >= 1 && r.clock.Waiting() >= 1 })
	for want := 2; want <= 3; want++ {
		r.clock.Advance(core.DefaultHealthEvery)
		waitFor(t, func() bool { return h.Reads() >= want && r.clock.Waiting() >= 1 })
	}
	cancel()
	r.clock.Advance(core.DefaultHealthEvery)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("WatchHealth did not stop")
	}
}
