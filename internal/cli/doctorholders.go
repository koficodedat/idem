package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/app"
	"github.com/koficodedat/idem/internal/load"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/sched"
)

// stuckHolderNotes names what has held a place for over 12 hours: the machine-wide locks, the running jobs and the
// waiters. idem frees a holder whose process is gone, but never one that is alive, however long it holds: a stopped
// process is the owner's to resolve. So the one thing doctor can do is say which they are.
func stuckHolderNotes(now time.Time) []string {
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
	if _, err := os.Stat(app.StateDir()); err != nil {
		return out
	}
	s := sched.Store{Dir: app.StateDir()}
	snap := load.NewSnapshot("", 0, sched.Sample{}, s.Leases(), s.Waiting(), nil, now)
	if h := snap.StuckHolders(); len(h) > 0 {
		out = append(out, "held over 12h: "+strings.Join(h, ", ")+": idem keeps a live holder's place however long it holds; if one is stuck, stop it yourself")
	}
	return out
}
