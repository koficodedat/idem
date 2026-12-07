// Package record keeps pass records and run records under <git-common-dir>/idem/ (design §6).
package record

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"
)

// ImageRef is the image a run used.
type ImageRef struct {
	Index    string `json:"index"`
	Platform string `json:"platform"`
	Digest   string `json:"digest"`
}

// JobRec is one job's result.
type JobRec struct {
	Name    string            `json:"name"`
	Ms      int64             `json:"ms"`
	OK      bool              `json:"ok"`
	Outputs map[string]string `json:"outputs,omitempty"`
	// What the job's containers peaked at (run records only; scheduler §4.8): cores and bytes.
	PeakCPU float64 `json:"peakCpu,omitempty"`
	PeakMem int64   `json:"peakMem,omitempty"`
	// The lane the job ran in ("heavy" or "light", design §4.8.4), the CPU quota its container ran under (`--cpus`, in
	// cores; 0 for none) and the IDEM_CPUS its steps got, the other load in cores when it started, and how long it
	// waited for the machine. Records from 0.3 hold an askCpu and a grantCpu, which are read as nothing.
	Lane     string  `json:"lane,omitempty"`
	QuotaCPU float64 `json:"quotaCpu,omitempty"`
	IdemCPUs int     `json:"idemCpus,omitempty"`
	OtherCPU float64 `json:"otherCpu,omitempty"`
	QueueMs  int64   `json:"queueMs,omitempty"`
	// NotStarted: the run ended before the job started (design §4.8.5). Cancelled: a queue limit after a failure
	// ended the run while it worked. Neither is a failure of the job.
	NotStarted bool `json:"notStarted,omitempty"`
	Cancelled  bool `json:"cancelled,omitempty"`
	// Stop: a clock stopped the job before it gave a verdict, "timeout" or "run-deadline" (design §7.1). Not a failure.
	Stop string `json:"stop,omitempty"`
	// Hung: the hang rule stopped the job (design §4.8.6).
	Hung bool `json:"hung,omitempty"`
}

// Pass is a pass record (design §6.2): the reproducible part of a green full container run.
type Pass struct {
	Version    int       `json:"version"`
	Sha        string    `json:"sha"`
	Tree       string    `json:"tree"`
	Image      ImageRef  `json:"image"`
	Idem       string    `json:"idem"`
	StartedAt  time.Time `json:"startedAt"`
	DurationMs int64     `json:"durationMs"`
	Jobs       []JobRec  `json:"jobs"`
	ReusedFrom string    `json:"reusedFrom,omitempty"`
}

// Run modes.
const (
	ModeContainer = "container"
	ModeNative    = "native"
)

// Run is a run record (design §6.4): every run, pass or fail.
type Run struct {
	ID      string    `json:"id"`
	Sha     string    `json:"sha"`
	Mode    string    `json:"mode"`
	Partial bool      `json:"partial"`
	Reuse   bool      `json:"reuse"`
	OK      bool      `json:"ok"`
	At      time.Time `json:"at"` // when the run finished
	Jobs    []JobRec  `json:"jobs"`
	Live    []JobRec  `json:"live"`
	Failed  []string  `json:"failed,omitempty"`
	// Jobs that never started, and jobs a queue limit after a failure cancelled while working (design §4.8.5).
	// Never in Failed.
	NotStarted []string `json:"notStarted,omitempty"`
	Cancelled  []string `json:"cancelled,omitempty"`
	// Slow: jobs a clock (their timeout, limits.run) stopped in a run that also had a real failure. Not tested, and
	// never in Failed (design §7.1).
	Slow []string `json:"slow,omitempty"`
	// The key of the pass this run produced or reused (container runs): attestation needs this exact pass.
	Tree     string `json:"tree,omitempty"`
	Platform string `json:"platform,omitempty"`
	Digest   string `json:"digest,omitempty"`
	Idem     string `json:"idem,omitempty"`
	// Scheduler fields (design §4.8, §6.4). Outcome is pass, gate, load-affected, resource or cancelled-deadline;
	// absent when the scheduler was off. QueueMs is the wait for the machine (0 in observe). HostBusy says the host
	// was over the ceiling at some point in the run.
	Outcome  string `json:"outcome,omitempty"`
	QueueMs  int64  `json:"queueMs,omitempty"`
	HostBusy bool   `json:"hostBusy,omitempty"`
	// Post-deploy fields (design §4.9 Records). Kind is "" for an ordinary run and KindPostDeploy for a target's
	// attempt, which names its Target and lists the Steps that ran. Only ordinary runs count for attest.
	Kind   string    `json:"kind,omitempty"`
	Target string    `json:"target,omitempty"`
	Steps  []StepRec `json:"steps,omitempty"`
}

// KindPostDeploy is the Kind of a post-deploy target's run record.
const KindPostDeploy = "post-deploy"

// StepRec is one step of a post-deploy attempt: its kind, a short name, how long it took and whether it passed.
type StepRec struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Ms   int64  `json:"ms"`
	OK   bool   `json:"ok"`
}

// Store is the record directory, <git-common-dir>/idem.
type Store struct{ Dir string }

// Key is what a pass record vouches for (design §6.3).
type Key struct{ Tree, Digest, Idem string }

var (
	hexID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
	runID = regexp.MustCompile(`^[0-9A-Za-z][0-9A-Za-z-]*$`)
)

// ValidSha reports a full hex object id; everything that builds a path from a sha checks it.
func ValidSha(sha string) bool { return hexID.MatchString(sha) }

func (s Store) passPath(sha string) string { return filepath.Join(s.Dir, "pass", sha+".json") }
func (s Store) treeDir(tree string) string { return filepath.Join(s.Dir, "by-tree", tree) }
func (s Store) runsDir(sha string) string  { return filepath.Join(s.Dir, "runs", sha) }

// LogsDir is a run's log directory; sha and run must be valid ids (callers create them), else it panics
// rather than return a path outside the store.
func (s Store) LogsDir(sha, run string) string {
	if !hexID.MatchString(sha) || !runID.MatchString(run) {
		panic(fmt.Sprintf("record: invalid sha %q or run id %q", sha, run))
	}
	return filepath.Join(s.Dir, "logs", sha, run)
}

// WritePass stores a pass record and indexes it by tree.
func (s Store) WritePass(p Pass) error {
	if !hexID.MatchString(p.Sha) || !hexID.MatchString(p.Tree) {
		return fmt.Errorf("pass record: bad sha %q or tree %q", p.Sha, p.Tree)
	}
	p.Version = 1
	if err := writeJSON(s.passPath(p.Sha), p); err != nil {
		return err
	}
	if err := os.MkdirAll(s.treeDir(p.Tree), 0o755); err != nil {
		return err
	}
	// One empty file per sha: creating it is atomic, so concurrent writers never lose an entry.
	return os.WriteFile(filepath.Join(s.treeDir(p.Tree), p.Sha), nil, 0o644)
}

// ReadPass returns the pass record for sha, or nil unless it parses, names this sha and has valid ids.
func (s Store) ReadPass(sha string) *Pass {
	if !hexID.MatchString(sha) {
		return nil
	}
	b, err := os.ReadFile(s.passPath(sha))
	if err != nil {
		return nil
	}
	var p Pass
	if json.Unmarshal(b, &p) != nil || p.Version != 1 || p.Sha != sha || !hexID.MatchString(p.Tree) {
		return nil
	}
	return &p
}

// FindReuse returns a pass record that can stand in for a run of sha with key k: the record for sha itself, or
// one for another sha with the same key. A record is trusted only if its commit's real tree (treeOf) equals the
// record's tree (today's trustedRecords). The lookup reads only the by-tree index for k.Tree.
func (s Store) FindReuse(sha string, k Key, treeOf func(sha string) (string, error)) *Pass {
	matches := func(p *Pass) bool {
		if p == nil || p.Tree != k.Tree || p.Image.Digest != k.Digest || p.Idem != k.Idem {
			return false
		}
		real, err := treeOf(p.Sha)
		return err == nil && real == p.Tree
	}
	if p := s.ReadPass(sha); matches(p) {
		return p
	}
	if !hexID.MatchString(k.Tree) {
		return nil
	}
	entries, _ := os.ReadDir(s.treeDir(k.Tree))
	for _, e := range entries {
		if p := s.ReadPass(e.Name()); matches(p) {
			return p
		}
	}
	return nil
}

// NewRunID is a sortable, unique run id: UTC time plus random bytes.
func NewRunID(now time.Time) string {
	b := make([]byte, 3)
	_, _ = rand.Read(b)
	return now.UTC().Format("20060102T150405Z") + "-" + hex.EncodeToString(b)
}

// WriteRun stores a run record.
func (s Store) WriteRun(r Run) error {
	if !hexID.MatchString(r.Sha) || !runID.MatchString(r.ID) {
		return fmt.Errorf("run record: bad sha %q or id %q", r.Sha, r.ID)
	}
	return writeJSON(filepath.Join(s.runsDir(r.Sha), r.ID+".json"), r)
}

// Runs returns sha's run records, oldest first. Only finalized "<id>.json" files whose content names that id
// count. A record that can't be read or decoded is an error, not skipped: skipping a newer failed run would let
// an older pass be attested (§6.4).
func (s Store) Runs(sha string) ([]Run, error) {
	if !hexID.MatchString(sha) {
		return nil, fmt.Errorf("record: bad sha %q", sha)
	}
	entries, err := os.ReadDir(s.runsDir(sha))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var runs []Run
	for _, e := range entries {
		name := e.Name()
		if strings.HasPrefix(name, ".") || !strings.HasSuffix(name, ".json") {
			continue // temp files from an interrupted write
		}
		b, err := os.ReadFile(filepath.Join(s.runsDir(sha), name))
		if err != nil {
			return nil, err
		}
		var r Run
		if err := json.Unmarshal(b, &r); err != nil || r.Sha != sha || r.ID+".json" != name {
			return nil, fmt.Errorf("run record %s is unreadable or doesn't match its name", name)
		}
		runs = append(runs, r)
	}
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].At.Before(runs[j].At) })
	return runs, nil
}

// LatestFull is sha's most recent full container-mode run, or nil if there is none. Partial and native runs
// don't count (§6.4), nor do post-deploy runs (§4.9). An unreadable record makes it an error: the latest run can't
// be determined.
func (s Store) LatestFull(sha string) (*Run, error) {
	runs, err := s.Runs(sha)
	if err != nil {
		return nil, err
	}
	for i := len(runs) - 1; i >= 0; i-- {
		if runs[i].Kind == "" && runs[i].Mode == ModeContainer && !runs[i].Partial {
			return &runs[i], nil
		}
	}
	return nil, nil
}

var repoPart = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)

func (s Store) postedPath(owner, name, sha string) (string, bool) {
	if !hexID.MatchString(sha) || !repoPart.MatchString(owner) || !repoPart.MatchString(name) || owner == ".." || name == ".." {
		return "", false
	}
	return filepath.Join(s.Dir, "posted", owner, name, sha), true
}

// MarkPosted records that success was posted for sha to owner/name (the hook posts once per repository).
func (s Store) MarkPosted(owner, name, sha string, at time.Time) error {
	p, ok := s.postedPath(owner, name, sha)
	if !ok {
		return fmt.Errorf("record: bad repository %s/%s or sha %q", owner, name, sha)
	}
	return writeFile(p, []byte(at.UTC().Format(time.RFC3339)+"\n"))
}

// Posted reports whether success was posted for sha to owner/name.
func (s Store) Posted(owner, name, sha string) bool {
	p, ok := s.postedPath(owner, name, sha)
	if !ok {
		return false
	}
	_, err := os.Stat(p)
	return err == nil
}

// WithPostLock runs fn while holding this sha's posting lock (flock on posting/<sha>.lock): checking whether
// success may be posted and posting it, or posting a failure, never interleave for one commit (§7.1).
func (s Store) WithPostLock(sha string, fn func() error) error {
	if !hexID.MatchString(sha) {
		return fmt.Errorf("record: bad sha %q", sha)
	}
	if err := os.MkdirAll(filepath.Join(s.Dir, "posting"), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(filepath.Join(s.Dir, "posting", sha+".lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(f.Fd()), syscall.LOCK_UN) //nolint:errcheck
	return fn()
}

// ClearPosted forgets every success posted for sha: after a failure it must be posted again (§7.1).
func (s Store) ClearPosted(sha string) {
	if !hexID.MatchString(sha) {
		return
	}
	matches, _ := filepath.Glob(filepath.Join(s.Dir, "posted", "*", "*", sha))
	for _, m := range matches {
		_ = os.Remove(m)
	}
}

func writeJSON(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	return writeFile(path, append(b, '\n'))
}

// writeFile writes via a private temp file and rename, so readers never see a partial file.
func writeFile(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".tmp-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}
