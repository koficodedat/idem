// Package metrics is the scheduler's measurement log (design §4.8.9): one JSON line per job and per run, in a
// monthly file under ~/.local/state/idem/metrics/. `idem report` reads it; nothing leaves the machine.
package metrics

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	// Version is the line schema version. Readers skip lines of a newer version.
	Version = 1
	// Retention is how long monthly files are kept.
	Retention = 90 * 24 * time.Hour
	// MaxFileBytes caps one monthly file; further lines that month are dropped (ErrFull).
	MaxFileBytes = 32 << 20
	// maxLine keeps one line within a single atomic append.
	maxLine = 3500
)

// Kinds of line.
const (
	KindJob = "job"
	KindRun = "run"
	// KindHubRun is the hub's line for a run it decided (hub plan 7.4). It is not a "run" line: a hub run's jobs write
	// the same job and run lines as a sync run, and these figures, measured from the push to the verdict, would count
	// the run twice there.
	KindHubRun = "hub-run"
)

// ErrFull means the monthly file has reached MaxFileBytes and the line was dropped.
var ErrFull = errors.New("metrics file is full")

// Line is one measurement.
type Line struct {
	V    int       `json:"v"`
	At   time.Time `json:"at"`
	Kind string    `json:"kind"` // job | run
	Repo string    `json:"repo"`
	Sha  string    `json:"sha,omitempty"`
	Run  string    `json:"run"`
	Job  string    `json:"job,omitempty"`
	Idem string    `json:"idem,omitempty"`
	Mode string    `json:"mode"` // scheduler mode: observe | enforce
	// Native: a native run or `idem lock`, which has no container (design §4.8.7). The lane rule leaves such lines out
	// of a job's history. Lines from before this mark read as container lines, as they did.
	Native bool `json:"native,omitempty"`

	// NotStarted: the run ended before the job started. Cancelled: a queue limit after a failure stopped it while it
	// worked (design §4.8.5). Neither is a run of the job: the report leaves them out of its figures.
	NotStarted bool `json:"notStarted,omitempty"`
	Cancelled  bool `json:"cancelled,omitempty"`
	// TimedOut: the job's timeout or the run deadline stopped it while it worked. Lines from before 0.3.2 have it and
	// no stop; the report and the lane rule read it for them.
	TimedOut bool `json:"timedOut,omitempty"`
	// Stop says what stopped the job or the run before it could give a verdict: "timeout" (the job's own timeout),
	// "run-deadline" (limits.run), "interrupt" (a signal) or "no-progress" (a hang with the network on, design
	// §4.8.6). Such a job or run is not tested (design §7.1). Empty for a job that ended by itself, and on lines older
	// than this field.
	Stop string `json:"stop,omitempty"`

	// The facts a job's verdict is judged from (0.4, design §4.8.9), so the line can be judged again (the replay
	// test). Exit is the step's own exit code when its container started and exited by itself; nil otherwise, and on
	// older lines. Net: the job can reach the network. Hung: the hang rule fired (design §4.8.6). OOM: a container
	// was killed for memory; Attempt is 1 on the retry after a memory kill. IdemErr: idem or Docker failed, not the
	// command. CouldNotStart: Docker could not start a container (before 0.4 such a job was only marked notStarted).
	Exit          *int `json:"exit,omitempty"`
	Net           bool `json:"net,omitempty"`
	Hung          bool `json:"hung,omitempty"`
	OOM           bool `json:"oom,omitempty"`
	Attempt       int  `json:"attempt,omitempty"`
	IdemErr       bool `json:"idemErr,omitempty"`
	CouldNotStart bool `json:"couldNotStart,omitempty"`
	// Lane is "heavy" or "light" (design §4.8.4). IdemCPUs is the IDEM_CPUS the job got or, in observe, would have
	// got. WaitedFor is the last thing it waited for, or in observe would have: "mem", "heavy" or "lock".
	// LaneDeclared says the lane came from the job's `heavy:`, not from its history.
	Lane         string `json:"lane,omitempty"`
	LaneDeclared bool   `json:"laneDeclared,omitempty"`
	IdemCPUs     int    `json:"idemCpus,omitempty"`
	WaitedFor    string `json:"waitedFor,omitempty"`

	Outcome string `json:"outcome"` // pass | gate | load-affected | resource | cancelled-deadline | machine-busy | not-tested
	QueueMs int64  `json:"queueMs"` // waiting for admission (0 in observe)
	DurMs   int64  `json:"durMs"`

	// What the work used (container stats peak, or the process tree for native).
	PeakCPU float64 `json:"peakCpu,omitempty"` // cores
	PeakMem int64   `json:"peakMem,omitempty"` // bytes
	// CPUMean and CPUP90 are the mean and p90 of the job's CPU samples (cores).
	CPUMean float64 `json:"cpuMean,omitempty"`
	CPUP90  float64 `json:"cpuP90,omitempty"`
	// WorkCPU is the CPU work the job did, in core-seconds: the mean of its CPU samples times its duration. 0 when it
	// has no samples, and on lines older than this field.
	WorkCPU float64 `json:"workCpu,omitempty"`
	// WeightMem is the memory the job asked for. The name is older than 0.4 and kept: an older idem's lines read the
	// same.
	WeightMem int64 `json:"weightMem,omitempty"`
	// GrantCPU is the CPU quota (`--cpus`) the job's container ran under, 0 for none: observe, a native job, a light
	// one, or a quota of the whole VM. The name is kept from 0.3, which wrote the CPU it granted.
	GrantCPU float64 `json:"grantCpu,omitempty"`
	// Read only: lines from 0.3 hold a CPU ask (WeightCPU), the least CPU the job could start with (FloorCPU) and the
	// share of its samples above 90% of its grant (CPUOverShare). 0.4 writes none of them and nothing reads them but
	// the replay test, which decodes its fixture strictly.
	WeightCPU    float64 `json:"weightCpu,omitempty"`
	FloorCPU     float64 `json:"floorCpu,omitempty"`
	CPUOverShare float64 `json:"cpuOver,omitempty"`
	// The pools' capacities when the job was admitted.
	HostCapCPU float64 `json:"hostCapCpu,omitempty"`
	VMCapCPU   float64 `json:"vmCapCpu,omitempty"`
	HostCapMem int64   `json:"hostCapMem,omitempty"`
	VMCapMem   int64   `json:"vmCapMem,omitempty"`
	// OtherBelowFloor says other load alone left less than the job needs under the ceiling: on a 0.3 line its CPU
	// floor or its memory ask, on a 0.4 line its memory ask. The key keeps its 0.3 name.
	OtherBelowFloor bool `json:"otherBelowFloor,omitempty"`

	// The machine when the job was admitted (or started, in observe): fractions of capacity, 0..1.
	HostCPU         float64 `json:"hostCpu,omitempty"`
	HostMem         float64 `json:"hostMem,omitempty"`
	OtherCPU        float64 `json:"otherCpu,omitempty"`
	OtherMem        float64 `json:"otherMem,omitempty"`
	Load1           float64 `json:"load1,omitempty"`
	MemPressure     int     `json:"memPressure,omitempty"`
	SwapBytesPerSec float64 `json:"swapBps,omitempty"`
	Leases          int     `json:"leases,omitempty"` // idem jobs running at the time
	// WouldDelay is, in observe, the reason enforce mode would have made this job wait ("" when it would not).
	WouldDelay string `json:"wouldDelay,omitempty"`

	// Run lines only.
	JobsPassed int `json:"jobsPassed,omitempty"`
	JobsTotal  int `json:"jobsTotal,omitempty"`
	// JobsNotStarted counts jobs that never started because the run ended first.
	JobsNotStarted int `json:"jobsNotStarted,omitempty"`

	// Hub run lines only (KindHubRun). Outcome is the hub's: pass, failure, not-tested, error, cancelled or
	// superseded. DurMs is the time from the hub accepting the run to its verdict, QueueMs the time until its first
	// job began (0 when none did), Attempt how many times it was requeued. Class is held, reuse or normal. ETAMs is the
	// expected time to a verdict the hub first showed, 0 when it showed none; ETAActualMs is the time from when it
	// showed that figure to the verdict, the number the figure is compared with.
	Class       string `json:"class,omitempty"`
	ETAMs       int64  `json:"etaMs,omitempty"`
	ETAActualMs int64  `json:"etaActualMs,omitempty"`
}

func file(dir string, t time.Time) string {
	return filepath.Join(dir, t.UTC().Format("2006-01")+".jsonl")
}

// Append writes l to its month's file as one atomic append (a single write of one line, under the size limit
// that makes concurrent runs' lines never interleave), then prunes files past Retention. A failure to write
// must never fail a run: callers ignore the error.
func Append(dir string, l Line, now time.Time) error {
	if l.V == 0 {
		l.V = Version
	}
	if l.At.IsZero() {
		l.At = now
	}
	raw, err := json.Marshal(l)
	if err != nil {
		return err
	}
	if len(raw) > maxLine {
		return fmt.Errorf("metrics line is %d bytes, over %d", len(raw), maxLine)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	path := file(dir, l.At)
	if st, err := os.Stat(path); err == nil && st.Size() >= MaxFileBytes {
		return ErrFull
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, werr := f.Write(append(raw, '\n'))
	if cerr := f.Close(); werr == nil {
		werr = cerr
	}
	prune(dir, now)
	return werr
}

// prune removes monthly files that ended before now − Retention.
func prune(dir string, now time.Time) {
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		name := e.Name()
		if !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		month, err := time.Parse("2006-01", strings.TrimSuffix(name, ".jsonl"))
		if err != nil {
			continue
		}
		if end := month.AddDate(0, 1, 0); now.Sub(end) > Retention {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// Read returns every line at or after since, oldest first, from all monthly files. Unreadable lines and lines of
// a newer schema are skipped, not errors: a report should survive a half-written or foreign line.
func Read(dir string, since time.Time) ([]Line, error) {
	es, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range es {
		if strings.HasSuffix(e.Name(), ".jsonl") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	var out []Line
	for _, n := range names {
		if month, err := time.Parse("2006-01", strings.TrimSuffix(n, ".jsonl")); err == nil && month.AddDate(0, 1, 0).Before(since) {
			continue
		}
		f, err := os.Open(filepath.Join(dir, n))
		if err != nil {
			continue
		}
		br := bufio.NewReaderSize(f, 64<<10)
		for {
			raw, err := readLine(br, 1<<20)
			if len(raw) > 0 {
				var l Line
				if json.Unmarshal(raw, &l) == nil && l.V >= 1 && l.V <= Version && !l.At.Before(since) {
					out = append(out, l)
				}
			}
			if err != nil {
				break
			}
		}
		f.Close()
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].At.Before(out[j].At) })
	return out, nil
}

// readLine returns the next line without its newline. A line longer than max is skipped whole (nil, nil), so one
// foreign line cannot hide the measurements after it. The error is io.EOF at the end of the file.
func readLine(br *bufio.Reader, max int) ([]byte, error) {
	var line []byte
	over := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !over {
			line = append(line, chunk...)
			if len(line) > max {
				over, line = true, nil
			}
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		if over {
			return nil, err
		}
		return bytes.TrimRight(line, "\r\n"), err
	}
}

// Work is the job's CPU work in core-seconds: WorkCPU, or for a line older than that field its CPU mean times its
// duration. 0 when unknown.
func (l Line) Work() float64 {
	if l.WorkCPU > 0 {
		return l.WorkCPU
	}
	return l.CPUMean * float64(l.DurMs) / 1000
}
