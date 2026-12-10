package cli

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/docker"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sched"
)

// stuckHolderNotes names what has held a place for over 12 hours: the machine-wide locks, the running jobs and the
// waiters. idem frees a holder whose process is gone, but never one that is alive, however long it holds: a stopped
// process is the owner's to resolve. So the one thing doctor can do is say which they are.
func stuckHolderNotes(now time.Time, d *docker.CLI) []string {
	var out []string
	files, _ := filepath.Glob(filepath.Join(LockDir(), "*.lock"))
	sort.Strings(files)
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".lock")
		h := lock.Held(LockDir(), name)
		if h == nil || !lock.PIDAlive(h.PID) || now.Sub(h.Since) <= load.StuckAfter {
			continue
		}
		out = append(out, fmt.Sprintf("lock %s held by %s for %s, over 12h: idem keeps a live holder's lock however long it holds; if it is stuck, stop it yourself",
			name, h.Name(), now.Sub(h.Since).Round(time.Minute)))
	}
	// The scheduler's files are in <state>/sched, where every run and `idem load` keep them. Doctor only looks: it
	// lists the live leases and removes nothing, and judges a holder by the rule the runs use (HolderAlive).
	s := sched.Store{Dir: filepath.Join(app.StateDir(), "sched"), Alive: HolderAlive(d)}
	snap := load.NewSnapshot("", 0, sched.Sample{}, s.LiveLeases(), s.Waiting(), nil, now)
	if h := snap.StuckHolders(); len(h) > 0 {
		out = append(out, "held over 12h: "+strings.Join(h, ", ")+": idem keeps a live holder's place however long it holds; if one is stuck, stop it yourself")
	}
	return out
}
