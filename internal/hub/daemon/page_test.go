package daemon

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
)

// freePort is a port nothing listens on now.
func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func fetch(t *testing.T, port int, path string) (int, string) {
	t.Helper()
	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// posts are the statuses GitHub took for the run of shaA.
func (h *hub) posts(runID string) []api.OutboxEntry {
	var out []api.OutboxEntry
	for _, e := range h.gh.Accepted(shaA) {
		if e.RunID == runID {
			out = append(out, e)
		}
	}
	return out
}

// With the page on, the hub serves it on its port and every status of a run links to the run's page there.
func TestThePageIsServedAndStatusesLinkToIt(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = true, port
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	if code, body := fetch(t, port, "/"); code != 200 || !strings.Contains(body, "Recently finished") {
		t.Errorf("queue page: %d %s", code, body)
	}
	if code, body := fetch(t, port, "/r/"+run.ID); code != 200 || !strings.Contains(body, run.ID) {
		t.Errorf("run page: %d %s", code, body)
	}
	want := fmt.Sprintf("http://127.0.0.1:%d/r/%s", port, run.ID)
	posts := h.posts(run.ID)
	if len(posts) == 0 {
		t.Fatal("nothing was posted")
	}
	for _, p := range posts {
		if p.TargetURL != want {
			t.Errorf("%s post links to %q, want %q", p.Kind, p.TargetURL, want)
		}
	}
}

func TestThePageIsOffWhenTheConfigSaysSo(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = false, port
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	if c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
		c.Close()
		t.Error("something listens on the page port with the page off")
	}
	for _, p := range h.posts(run.ID) {
		if p.TargetURL != "" {
			t.Errorf("%s post links to %q with the page off", p.Kind, p.TargetURL)
		}
	}
}

// A port that is taken must not stop the hub: it runs, warns once, and posts no link to a page it does not have.
func TestAPortInUseLeavesTheHubRunningWithoutALink(t *testing.T) {
	other, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	port := other.Addr().(*net.TCPAddr).Port
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = true, port
	h.start()
	run := h.submit(shaA, "feature-x")
	eventually(t, "the run to end", func() bool { return h.runState(run.ID).State == api.StateDone })
	if got := h.runState(run.ID); got.Outcome != api.OutcomePass {
		t.Errorf("outcome %q", got.Outcome)
	}
	log := h.log.String()
	if !strings.Contains(log, "run page") || !strings.Contains(log, fmt.Sprint(port)) || strings.Count(log, "run page") != 1 {
		t.Errorf("want one warning that names the run page and the port, log:\n%s", log)
	}
	for _, p := range h.posts(run.ID) {
		if p.TargetURL != "" {
			t.Errorf("%s post links to %q although the page did not start", p.Kind, p.TargetURL)
		}
	}
}

func TestThePageStopsWithTheHub(t *testing.T) {
	port := freePort(t)
	h := newHub(t)
	h.o.Config.Page, h.o.Config.PagePort = true, port
	h.start()
	if code, _ := fetch(t, port, "/"); code != 200 {
		t.Fatalf("the page is not up: %d", code)
	}
	h.cancel()
	h.wait(5 * time.Second)
	if c, err := net.DialTimeout("tcp4", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond); err == nil {
		c.Close()
		t.Error("the page port is still open after the hub stopped")
	}
}
