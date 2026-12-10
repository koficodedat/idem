package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/hub/api"
	"github.com/koficodedat/idem/internal/hub/hubtest/hubrig"
)

func TestHubLeasesWithNoneSaysSo(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{})
	code, out, errOut := r.run("hub", "leases")
	if code != 0 || !strings.Contains(out, "no leases") {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
}

func TestHubLeasesListsHolderAndVersion(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{Fair: true})
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	flag := filepath.Join(t.TempDir(), "go")
	done := make(chan int, 1)
	go func() {
		var o, e lockedBuf
		done <- Execute([]string{"lock", "e2e", "--heavy", "--", "sh", "-c", `while [ ! -f "$0" ]; do sleep 0.02; done`, flag}, &o, &e)
	}()
	untilTrue(t, "the lease", 5*time.Second, func() bool { return len(r.hub.Engine.Leases().Leases) == 1 })
	code, out, errOut := r.run("hub", "leases")
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	mustContain(t, out, "LEASE", "VERSION", "CLASS", "heavy", "lock e2e", "granted", "0.0.0-dev")
	code, out, _ = r.run("hub", "leases", "--json")
	var list api.LeaseList
	if code != 0 || json.Unmarshal([]byte(out), &list) != nil || len(list.Leases) != 1 || list.Leases[0].Version == "" {
		t.Errorf("json: exit %d %s", code, out)
	}
	_ = os.WriteFile(flag, nil, 0o644)
	<-done
}

func TestQueueShowsLeasesUnderTheRuns(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{Fair: true})
	l := r.hub.Engine.OpenLease(api.LeaseRequest{Command: "lock e2e", Cwd: "/w/x", Class: api.LeaseHeavy, Version: "0.5.0"}, api.RepoRef{CommonDir: "/w/x/.git", Name: "x"})
	defer l.Close()
	code, out, errOut := r.run("queue")
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	mustContain(t, out, "nothing is running or waiting", "LEASE", "lock e2e", "granted")
}

// The hub says how many leases came from an idem older than the hub's own, so the owner can see when no old binary asks any
// more. A hub that cannot say (it is older) is a quiet line, not a failure.
func TestHubLeasesCountsOlderClients(t *testing.T) {
	r := newCmdRig(t, hubrig.Options{Version: "0.7.0"})
	for _, v := range []string{"0.6.0", "0.6.0", "0.7.0"} {
		r.hub.Engine.OpenLease(api.LeaseRequest{Command: "lock x", Cwd: "/w/x", Class: api.LeaseLight, Version: v}, api.RepoRef{CommonDir: "/w/x/.git", Name: "x"}).Close()
	}
	code, out, errOut := r.run("hub", "leases")
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	mustContain(t, out, "since the hub started", "idem 0.6.0: 2", "idem 0.7.0: 1", "2 from an idem older than the hub's 0.7.0")
}
