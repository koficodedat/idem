package cli

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/koficodedat/idem/internal/hub/client"
	"github.com/koficodedat/idem/internal/lock"
	"github.com/koficodedat/idem/internal/metrics"
	"github.com/koficodedat/idem/internal/sched"
)

// The old scheduler store (tickets, `admit.lock`, `last-admit*`, presample sharing and the 0.3 lease reading) can go in
// slice 3b only when no idem that reads or writes it is still in use (hub plan 12.1). A hub cannot tell: idem 0.4 to 0.6
// never ask it for leases. So doctor reads what those binaries do leave: the version on each job line of the metrics log,
// and the version on the lease, ticket and lock records that are alive now. It only reads; nothing is removed.
const (
	// storeMinVersion is the first release that holds its leases at the hub, so the files only back it up. Every idem
	// older than this one is a user of the old store.
	storeMinVersion = "0.7.0"
	// storeWindow is how far back the metrics log is read: the 14 days of the plan's precondition.
	storeWindow = 14 * 24 * time.Hour
)

// oldStoreChecks says which idem versions used the scheduler's files in the last 14 days, and whether the old store can be
// removed. Both lines are notes: this is information for the owner, not a fault to fix.
func oldStoreChecks(env hubDoctorEnv) []check {
	now := env.Now()
	lines, _ := metrics.Read(filepath.Join(env.StateDir, "metrics"), now.Add(-storeWindow))
	jobs := map[string]int{} // idem version → job lines in the window
	for _, l := range lines {
		if l.Kind == metrics.KindJob {
			jobs[l.Idem]++
		}
	}
	// Records alive now: a lease or ticket in the scheduler's directory, and a held machine-wide lock. A record with no
	// version was written by an idem older than the version field.
	s := sched.Store{Dir: filepath.Join(env.StateDir, "sched"), Alive: env.Alive}
	holders := s.HolderRecords()
	files, _ := filepath.Glob(filepath.Join(env.LockDir, "*.lock"))
	for _, f := range files {
		name := strings.TrimSuffix(filepath.Base(f), ".lock")
		if h := lock.Held(env.LockDir, name); h != nil && lock.PIDAlive(h.PID) {
			holders = append(holders, *h)
		}
	}
	unversioned := 0
	for _, h := range holders {
		if h.Version == "" {
			unversioned++
		}
	}
	return []check{note(seenVersionsText(jobs, unversioned)), note(storeVerdict(jobs, unversioned))}
}

// seenVersionsText names the versions that ran jobs, oldest first, and says what live records lack a version.
func seenVersionsText(jobs map[string]int, unversioned int) string {
	var vs []string
	for v := range jobs {
		vs = append(vs, v)
	}
	sort.Slice(vs, func(i, j int) bool { return versionLess(vs[i], vs[j]) })
	text := "old scheduler store, last 14 days: "
	if len(vs) == 0 {
		text += "no job line in the metrics log"
	} else {
		first := vs[0]
		text += fmt.Sprintf("oldest idem seen: %s (%s)", versionName(first), plural(jobs[first], "job line"))
		if len(vs) > 1 {
			var rest []string
			for _, v := range vs[1:] {
				rest = append(rest, fmt.Sprintf("%s (%d)", versionName(v), jobs[v]))
			}
			text += "; also " + strings.Join(rest, ", ")
		}
	}
	if unversioned > 0 {
		text += fmt.Sprintf("; %d live lease, ticket or lock record(s) with no version (from an old idem)", unversioned)
	}
	return text
}

// storeVerdict is the line slice 3b is gated on: yes only when no job line in the window and no live record comes from an
// idem older than storeMinVersion. Nothing to read counts as no: an unused store cannot be told from an unread one.
func storeVerdict(jobs map[string]int, unversioned int) string {
	var older []string
	for v, n := range jobs {
		if v == "" || client.Older(v, storeMinVersion) {
			older = append(older, fmt.Sprintf("%s ran %s", versionName(v), plural(n, "job")))
		}
	}
	sort.Strings(older)
	switch {
	case len(older) > 0:
		return fmt.Sprintf("safe to remove the old store: no (%s in the last 14 days; every idem must be %s or newer)", strings.Join(older, ", "), storeMinVersion)
	case unversioned > 0:
		return fmt.Sprintf("safe to remove the old store: no (%d live record(s) with no version, so an idem older than %s still uses the files)", unversioned, storeMinVersion)
	case len(jobs) == 0:
		return "safe to remove the old store: no (no job line in the last 14 days, so nothing shows that no old idem is in use; scheduler: off writes none)"
	}
	return fmt.Sprintf("safe to remove the old store: yes (no idem older than %s ran a job in the last 14 days, and no live record lacks a version)", storeMinVersion)
}

func versionName(v string) string {
	if v == "" {
		return "an idem with no version on its lines"
	}
	return v
}

func plural(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// versionLess orders versions oldest first: no version, then releases by number, then anything else (a build from source).
func versionLess(a, b string) bool {
	rank := func(v string) int {
		switch {
		case v == "":
			return 0
		case client.Older(v, "999999.0.0"):
			return 1 // a release
		}
		return 2
	}
	if ra, rb := rank(a), rank(b); ra != rb {
		return ra < rb
	}
	if client.Older(a, b) != client.Older(b, a) {
		return client.Older(a, b)
	}
	return a < b
}
