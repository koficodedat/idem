package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/hub/core"
	"github.com/koficodedat/idem/internal/hub/hubtest"
)

// healthy returns a hub that reads a fake health source every few milliseconds.
func healthyHub(t *testing.T) (*hub, *hubtest.Health) {
	t.Helper()
	h := newHub(t)
	src := hubtest.NewHealth()
	h.o.Health = func(func() []string) core.HealthSource { return src }
	h.o.HealthEvery = 5 * time.Millisecond
	return h, src
}

func helloCheck(t *testing.T, h *hub, name string) (api.Check, bool) {
	t.Helper()
	_, res, err := client.Connect(context.Background(), h.opts())
	if err != nil {
		t.Fatal(err)
	}
	for _, ck := range res.Hello.Checks {
		if ck.Name == name {
			return ck, true
		}
	}
	return api.Check{}, false
}

// Docker stops answering: hello says the hub is paused and why, `idem queue` has the reason, the log says it once, and
// the run that was submitted stays queued. When Docker answers again the run starts by itself.
func TestAPausedHubSaysSoInHelloAndInTheQueueAndResumesByItself(t *testing.T) {
	h, src := healthyHub(t)
	h.start()
	eventually(t, "the dispatch check to be there and ok", func() bool {
		ck, ok := helloCheck(t, h, "dispatch")
		return ok && ck.OK
	})
	src.DockerDown()
	eventually(t, "the pause", func() bool { _, ok := helloCheck(t, h, "dispatch-docker"); return ok })
	ck, _ := helloCheck(t, h, "dispatch-docker")
	if ck.OK || !strings.Contains(ck.Detail, "Docker is not answering") || !strings.Contains(ck.Detail, "start by themselves") {
		t.Errorf("the check: %+v", ck)
	}
	if _, ok := helloCheck(t, h, "dispatch"); ok {
		t.Error("hello says both that the hub dispatches and that it is paused")
	}

	run := h.submit(shaA, "feature-a")
	time.Sleep(100 * time.Millisecond) // a hub that ignored the pause would have started it by now
	if got := h.runState(run.ID); got.State != api.StateQueued {
		t.Fatalf("state %s while paused, want queued", got.State)
	}
	q, err := h.client().Queue(context.Background())
	if err != nil || q.Pause == nil || q.Pause.Cause != api.PauseDocker || q.Pause.Text != "Docker is not answering" || len(q.Queued) != 1 {
		t.Errorf("queue: %+v, %v", q, err)
	}
	hl, err := h.client().Health(context.Background())
	if err != nil || hl.Pause == nil || hl.Queued != 1 {
		t.Errorf("health: %+v, %v", hl, err)
	}

	src.DockerUp()
	eventually(t, "the run to finish after the resume", func() bool { return h.runState(run.ID).State == api.StateDone })
	if _, ok := helloCheck(t, h, "dispatch"); !ok {
		t.Error("hello does not say the hub dispatches again")
	}
	log := h.log.String()
	if strings.Count(log, "pause: dispatch stopped") != 1 || strings.Count(log, "pause: dispatch resumed") != 1 {
		t.Errorf("the log should say each change once:\n%s", log)
	}
	if !strings.Contains(log, "Docker is not answering") {
		t.Errorf("the log does not name the cause:\n%s", log)
	}
}

// The min-free-gib of hub.yml is what the engine pauses on.
func TestTheConfiguredLimitIsTheEnginesLimit(t *testing.T) {
	h, src := healthyHub(t)
	h.o.Config.MinFreeGiB = 10
	src.SetFree(9)
	h.start()
	eventually(t, "a pause on 9 GiB under a 10 GiB limit", func() bool { _, ok := helloCheck(t, h, "dispatch-disk"); return ok })
	ck, _ := helloCheck(t, h, "dispatch-disk")
	if !strings.Contains(ck.Detail, "low disk (9.0 GiB free)") {
		t.Errorf("the check: %+v", ck)
	}
}

// A volume that does not answer leaves the health unknown: hello says so, under its own name, until it answers again.
func TestHelloSaysWhenTheHealthIsUnknown(t *testing.T) {
	h, src := healthyHub(t)
	h.start()
	eventually(t, "the dispatch check to be ok", func() bool {
		ck, ok := helloCheck(t, h, "dispatch")
		return ok && ck.OK
	})
	src.DiskHung(true)
	eventually(t, "the unknown health", func() bool { _, ok := helloCheck(t, h, "dispatch-unknown"); return ok })
	ck, _ := helloCheck(t, h, "dispatch-unknown")
	if ck.OK || !strings.Contains(ck.Detail, "health unknown") {
		t.Errorf("the check: %+v", ck)
	}
	if _, ok := helloCheck(t, h, "dispatch"); ok {
		t.Error("hello says both that the hub dispatches and that its health is unknown")
	}
	src.DiskHung(false)
	eventually(t, "the health to be known again", func() bool {
		ck, ok := helloCheck(t, h, "dispatch")
		return ok && ck.OK
	})
}

// A hub without a health source never pauses and says nothing about it.
func TestAHubWithoutAHealthSourceHasNoDispatchCheck(t *testing.T) {
	h := newHub(t)
	h.start()
	for _, name := range []string{"dispatch", "dispatch-docker", "dispatch-disk"} {
		if _, ok := helloCheck(t, h, name); ok {
			t.Errorf("hello has a %q check without a health source", name)
		}
	}
}
