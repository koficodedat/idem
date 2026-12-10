package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

var storeNow = time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)

// storeRig is a scratch state directory the old-store check reads.
type storeRig struct {
	t   *testing.T
	env hubDoctorEnv
}

func newStoreRig(t *testing.T) *storeRig {
	t.Helper()
	d := t.TempDir()
	return &storeRig{t: t, env: hubDoctorEnv{StateDir: d, LockDir: filepath.Join(d, "locks"), Now: func() time.Time { return storeNow }}}
}

// job records a job line of idem version v, ago before now.
func (r *storeRig) job(v string, ago time.Duration) {
	r.t.Helper()
	at := storeNow.Add(-ago)
	if err := metrics.Append(filepath.Join(r.env.StateDir, "metrics"), metrics.Line{Kind: metrics.KindJob, Job: "e2e", Idem: v, At: at}, at); err != nil {
		r.t.Fatal(err)
	}
}

// lease writes a live lease file (this process holds it) from idem version v, "" for a record with no version.
func (r *storeRig) lease(name, v string) {
	r.t.Helper()
	dir := filepath.Join(r.env.StateDir, "sched", "leases")
	_ = os.MkdirAll(dir, 0o755)
	raw, _ := json.Marshal(map[string]any{
		"Lease":  sched.Lease{ID: name, Repo: "alpha", Job: "e2e", Lane: sched.Heavy, Admitted: time.Now()},
		"Holder": lock.Holder{PID: os.Getpid(), RunID: name, Repo: "alpha", Version: v, Since: time.Now()},
		"Beat":   time.Now(),
	})
	if err := os.WriteFile(filepath.Join(dir, name+".json"), raw, 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// lockFile writes a held machine-wide lock.
func (r *storeRig) lockFile(name, v string) {
	r.t.Helper()
	_ = os.MkdirAll(r.env.LockDir, 0o755)
	raw, _ := json.Marshal(lock.Holder{PID: os.Getpid(), RunID: "r", Repo: "alpha", Version: v, Since: time.Now()})
	if err := os.WriteFile(lock.Path(r.env.LockDir, name), raw, 0o644); err != nil {
		r.t.Fatal(err)
	}
}

func (r *storeRig) text() string {
	var b strings.Builder
	for _, c := range oldStoreChecks(r.env) {
		if !c.ok {
			r.t.Errorf("the old-store check is information, never a problem: %+v", c)
		}
		b.WriteString(c.what + "\n")
	}
	return b.String()
}

const day = 24 * time.Hour

func TestOldStoreNotSafeWhileAnOlderIdemRanInTheLast14Days(t *testing.T) {
	r := newStoreRig(t)
	r.job("0.6.1", 3*day)
	r.job("0.6.1", 2*day)
	r.job("0.4.0", 10*day)
	r.job("0.7.0", day)
	got := r.text()
	mustContain(t, got, "oldest idem seen: 0.4.0 (1 job line)", "0.6.1 (2)", "0.7.0 (1)", "safe to remove the old store: no", "0.4.0")
}

func TestOldStoreSafeWhenOnlyCurrentIdemRanAndOldRecordsAreOutsideTheWindow(t *testing.T) {
	r := newStoreRig(t)
	r.job("0.4.0", 20*day) // outside the 14 days
	r.job("0.7.0", 2*day)
	r.job("0.8.1", day)
	r.job("0.0.0-dev", day) // a build from source is newer than any release
	got := r.text()
	mustContain(t, got, "oldest idem seen: 0.7.0", "safe to remove the old store: yes")
}

func TestOldStoreNotSafeWithNothingToJudgeBy(t *testing.T) {
	r := newStoreRig(t)
	mustContain(t, r.text(), "safe to remove the old store: no", "no job line in the last 14 days")
}

// A live lease, ticket or lock written by an idem that records no version is an old idem, whatever the metrics say.
func TestOldStoreNotSafeWhileALiveRecordHasNoVersion(t *testing.T) {
	for name, set := range map[string]func(*storeRig){
		"lease": func(r *storeRig) { r.lease("l1", "") },
		"lock":  func(r *storeRig) { r.lockFile("e2e", "") },
		"ticket": func(r *storeRig) {
			s := sched.Store{Dir: filepath.Join(r.env.StateDir, "sched")}
			if _, err := s.TicketFor(context.Background(), lock.Holder{PID: os.Getpid(), RunID: "t", Repo: "alpha"}, sched.InVM, sched.Heavy, 1<<30); err != nil {
				r.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newStoreRig(t)
			r.job("0.7.0", day)
			set(r)
			mustContain(t, r.text(), "safe to remove the old store: no", "no version")
		})
	}
}

func TestOldStoreSafeWithLiveRecordsOfCurrentVersions(t *testing.T) {
	r := newStoreRig(t)
	r.job("0.7.0", day)
	r.lease("l1", "0.7.0")
	r.lockFile("e2e", "0.7.2")
	mustContain(t, r.text(), "safe to remove the old store: yes")
}

// Doctor only looks: a stale record is left where it is.
func TestOldStoreCheckRemovesNothing(t *testing.T) {
	r := newStoreRig(t)
	r.job("0.7.0", day)
	dir := filepath.Join(r.env.StateDir, "sched", "leases")
	_ = os.MkdirAll(dir, 0o755)
	raw, _ := json.Marshal(map[string]any{"Lease": sched.Lease{ID: "dead"}, "Holder": lock.Holder{PID: 1 << 30, RunID: "dead", Version: "0.4.0", Since: time.Now()}, "Beat": time.Now()})
	path := filepath.Join(dir, "dead.json")
	if err := os.WriteFile(path, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	got := r.text()
	if _, err := os.Stat(path); err != nil {
		t.Errorf("the check removed a record: %v", err)
	}
	mustContain(t, got, "safe to remove the old store: yes") // a record whose holder is gone does not count
}

// The version of an idem that wrote the record is what the store keeps for the next reader.
func TestHolderRecordsCarryTheWritersVersion(t *testing.T) {
	r := newStoreRig(t)
	r.lease("l1", "0.7.0")
	hs := sched.Store{Dir: filepath.Join(r.env.StateDir, "sched")}.HolderRecords()
	if len(hs) != 1 || hs[0].Version != "0.7.0" {
		t.Errorf("records %+v", hs)
	}
}
