package metrics

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var t0 = time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)

func TestAppendReadRoundTrip(t *testing.T) {
	dir := t.TempDir()
	a := Line{Kind: KindJob, Repo: "gamma", Run: "r1", Job: "e2e", Mode: "observe", Outcome: "pass", DurMs: 508000, PeakCPU: 3.2, PeakMem: 6 << 30, At: t0}
	b := Line{Kind: KindRun, Repo: "gamma", Run: "r1", Mode: "observe", Outcome: "gate", At: t0.Add(time.Minute), JobsPassed: 2, JobsTotal: 3, WouldDelay: "vm mem: over ceiling"}
	for _, l := range []Line{b, a} { // out of order on purpose
		if err := Append(dir, l, t0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Read(dir, t0.Add(-time.Hour))
	if err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if got[0].Job != "e2e" || got[0].V != Version || got[0].PeakMem != 6<<30 || got[1].WouldDelay == "" || got[1].JobsTotal != 3 {
		t.Errorf("%+v", got)
	}
}

func TestReadMissingDirIsEmpty(t *testing.T) {
	if got, err := Read(filepath.Join(t.TempDir(), "nope"), t0); err != nil || got != nil {
		t.Errorf("%v %v", got, err)
	}
}

func TestReadSkipsBadAndNewerLinesAndOldOnes(t *testing.T) {
	dir := t.TempDir()
	_ = Append(dir, Line{Kind: KindJob, Run: "keep", At: t0}, t0)
	_ = Append(dir, Line{Kind: KindJob, Run: "old", At: t0.Add(-48 * time.Hour)}, t0)
	f, _ := os.OpenFile(filepath.Join(dir, "2026-12.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	fmt.Fprintln(f, "not json")
	fmt.Fprintln(f, `{"v":99,"at":"2026-12-03T12:00:00Z","run":"future"}`)
	fmt.Fprintln(f, `{"at":"2026-12-03T12:00:00Z","run":"noversion"}`)
	f.Close()
	got, _ := Read(dir, t0.Add(-time.Hour))
	if len(got) != 1 || got[0].Run != "keep" {
		t.Errorf("%+v", got)
	}
}

// The native mark is written only when set, and a line without it (an older idem's) reads as a container line.
func TestNativeMarkIsOptional(t *testing.T) {
	dir := t.TempDir()
	_ = Append(dir, Line{V: Version, Kind: KindJob, Run: "n", Native: true, At: t0}, t0)
	_ = Append(dir, Line{V: Version, Kind: KindJob, Run: "c", At: t0}, t0)
	f, _ := os.OpenFile(filepath.Join(dir, "2026-12.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	fmt.Fprintln(f, `{"v":1,"at":"2026-12-03T12:00:00Z","kind":"job","run":"old","mode":"enforce"}`)
	f.Close()
	raw, _ := os.ReadFile(filepath.Join(dir, "2026-12.jsonl"))
	if n := strings.Count(string(raw), `"native":true`); n != 1 || strings.Contains(string(raw), `"native":false`) {
		t.Errorf("native written %d times:\n%s", n, raw)
	}
	got, _ := Read(dir, t0.Add(-time.Hour))
	if len(got) != 3 || !got[0].Native || got[1].Native || got[2].Native {
		t.Errorf("%+v", got)
	}
}

func TestAppendPrunesMonthsPastRetention(t *testing.T) {
	dir := t.TempDir()
	for _, m := range []string{"2026-07", "2026-08", "2026-09", "2026-12"} {
		_ = os.WriteFile(filepath.Join(dir, m+".jsonl"), []byte("{}\n"), 0o644)
	}
	_ = os.WriteFile(filepath.Join(dir, "notes.txt"), nil, 0o644)
	if err := Append(dir, Line{Kind: KindRun, Run: "r"}, t0); err != nil {
		t.Fatal(err)
	}
	var left []string
	es, _ := os.ReadDir(dir)
	for _, e := range es {
		left = append(left, e.Name())
	}
	// 2026-09 ended Oct 1 (63 days ago) so it stays; 2026-08 ended Sep 1 (93 days) and 2026-07 go.
	if got := strings.Join(left, " "); got != "2026-09.jsonl 2026-12.jsonl notes.txt" {
		t.Errorf("left: %s", got)
	}
}

func TestSizeCap(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "2026-12.jsonl")
	f, _ := os.Create(path)
	_ = f.Truncate(MaxFileBytes)
	f.Close()
	if err := Append(dir, Line{Kind: KindRun, Run: "r", At: t0}, t0); err != ErrFull {
		t.Errorf("err = %v", err)
	}
	if st, _ := os.Stat(path); st.Size() != MaxFileBytes {
		t.Error("a full file grew")
	}
}

func TestOversizedLineRejected(t *testing.T) {
	if err := Append(t.TempDir(), Line{Run: strings.Repeat("x", 4000)}, t0); err == nil {
		t.Error("accepted a line that could interleave")
	}
}

func TestConcurrentAppendsNeverInterleave(t *testing.T) {
	dir := t.TempDir()
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = Append(dir, Line{Kind: KindJob, Run: fmt.Sprintf("r%d-%d", i, j), Job: strings.Repeat("j", 200), At: t0}, t0)
			}
		}(i)
	}
	wg.Wait()
	got, _ := Read(dir, t0.Add(-time.Hour))
	if len(got) != 400 {
		t.Errorf("%d of 400 lines survived", len(got))
	}
}

func TestOversizedForeignLineDoesNotHideLaterLines(t *testing.T) {
	dir := t.TempDir()
	_ = Append(dir, Line{Kind: KindJob, Run: "before", At: t0}, t0)
	f, _ := os.OpenFile(filepath.Join(dir, "2026-12.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	fmt.Fprintln(f, strings.Repeat("x", 3<<20))
	f.Close()
	_ = Append(dir, Line{Kind: KindJob, Run: "after", At: t0.Add(time.Minute)}, t0)
	got, err := Read(dir, t0.Add(-time.Hour))
	if err != nil || len(got) != 2 || got[1].Run != "after" {
		t.Errorf("%v %+v", err, got)
	}
}

func TestOldLinesReadAndNewFieldsFit(t *testing.T) {
	dir := t.TempDir()
	// A line from an idem older than grants: weights only.
	old := `{"v":1,"at":"2026-12-03T12:00:00Z","kind":"job","repo":"gamma","run":"r0","job":"e2e","mode":"observe","outcome":"pass","queueMs":0,"durMs":5,"peakCpu":4,"weightCpu":9,"weightMem":4294967296}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "2026-12.jsonl"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	full := Line{Kind: KindJob, Repo: "gamma", Run: "r1", Job: "e2e", Mode: "enforce", Outcome: "pass", At: t0, WeightCPU: 9, WeightMem: 4 << 30,
		GrantCPU: 4.2, FloorCPU: 2.25, HostCapCPU: 12, VMCapCPU: 12, HostCapMem: 32 << 30, VMCapMem: 17 << 30, OtherBelowFloor: true,
		WouldDelay: strings.Repeat("x", 300)}
	if err := Append(dir, full, t0); err != nil {
		t.Fatal(err)
	}
	got, err := Read(dir, t0.Add(-24*time.Hour))
	if err != nil || len(got) != 2 {
		t.Fatalf("%v %v", got, err)
	}
	if o := got[0]; o.Run != "r0" || o.WeightCPU != 9 || o.GrantCPU != 0 || o.FloorCPU != 0 {
		t.Errorf("old line: %+v", o)
	}
	if n := got[1]; n.GrantCPU != 4.2 || n.FloorCPU != 2.25 || n.VMCapMem != 17<<30 || !n.OtherBelowFloor {
		t.Errorf("new line: %+v", n)
	}
	// A raw 0.3.1 observe line, with the fields 0.4 no longer writes.
	raw := `{"v":1,"at":"2026-12-03T13:00:00Z","kind":"job","repo":"gamma","run":"r2","job":"e2e","mode":"observe","outcome":"pass","queueMs":0,"durMs":5,"weightCpu":9,"weightMem":4294967296,"wouldGrantCpu":4.2,"floorCpu":2.25,"cpuOver":0.4,"cpuP90":4.1}` + "\n"
	dir2 := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir2, "2026-12.jsonl"), []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	if ls, err := Read(dir2, t0.Add(-24*time.Hour)); err != nil || len(ls) != 1 || ls[0].Run != "r2" || ls[0].FloorCPU != 2.25 || ls[0].CPUOverShare != 0.4 || ls[0].CPUP90 != 4.1 || ls[0].WeightCPU != 9 {
		t.Errorf("0.3.1 observe line: %+v %v", ls, err)
	}
	b, _ := json.Marshal(Line{Kind: KindJob})
	if strings.Contains(string(b), "grantCpu") || strings.Contains(string(b), "otherBelowFloor") || strings.Contains(string(b), "jobsNotStarted") {
		t.Errorf("empty new fields must be omitted: %s", b)
	}
}

// 0.3.2 adds stop and workCpu. They round-trip, are omitted when empty, and a line written before them still reads,
// its work worked out from its CPU mean and duration.
func TestStopAndWorkRoundTripAndOldLinesRead(t *testing.T) {
	dir := t.TempDir()
	old := `{"v":1,"at":"2026-12-03T12:00:00Z","kind":"job","repo":"gamma","run":"r0","job":"e2e","mode":"observe","outcome":"gate","queueMs":0,"durMs":480000,"cpuMean":6,"timedOut":true}` + "\n"
	if err := os.WriteFile(filepath.Join(dir, "2026-12.jsonl"), []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	job := Line{Kind: KindJob, Repo: "gamma", Run: "r1", Job: "e2e", Mode: "observe", Outcome: "not-tested", At: t0, DurMs: 480000,
		CPUMean: 5.9, WorkCPU: 2832, TimedOut: true, Stop: "timeout"}
	run := Line{Kind: KindRun, Repo: "gamma", Run: "r1", Mode: "observe", Outcome: "not-tested", At: t0.Add(time.Second), Stop: "run-deadline"}
	for _, l := range []Line{job, run} {
		if err := Append(dir, l, t0); err != nil {
			t.Fatal(err)
		}
	}
	got, err := Read(dir, t0.Add(-24*time.Hour))
	if err != nil || len(got) != 3 {
		t.Fatalf("%v %v", got, err)
	}
	if o := got[0]; o.Stop != "" || o.WorkCPU != 0 || o.Work() != 2880 || !o.TimedOut {
		t.Errorf("old line: %+v, work %v", o, o.Work())
	}
	if j := got[1]; j.Stop != "timeout" || j.WorkCPU != 2832 || j.Work() != 2832 {
		t.Errorf("job line: %+v", j)
	}
	if r := got[2]; r.Stop != "run-deadline" || r.Outcome != "not-tested" {
		t.Errorf("run line: %+v", r)
	}
	if (Line{}).Work() != 0 {
		t.Error("a line with no samples has no work")
	}
	b, _ := json.Marshal(Line{Kind: KindJob})
	if strings.Contains(string(b), `"stop"`) || strings.Contains(string(b), "workCpu") {
		t.Errorf("empty new fields must be omitted: %s", b)
	}
}

// 0.4 adds the facts a verdict is judged from (design §4.8.9) and the lane figures. Each has its short name, is
// omitted when empty, and an exit of 0 is kept: it is the fact that the step passed.
func TestVerdictFactsRoundTrip(t *testing.T) {
	zero, one := 0, 1
	l := Line{Kind: KindJob, Repo: "alpha", Run: "r1", Job: "e2e", Mode: "enforce", Outcome: "gate", At: t0,
		Exit: &one, Net: true, Hung: true, Lane: "heavy", IdemCPUs: 10, WaitedFor: "heavy", OOM: true, Attempt: 1,
		IdemErr: true, CouldNotStart: true, Stop: "no-progress"}
	b, err := json.Marshal(l)
	if err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{`"exit":1`, `"net":true`, `"hung":true`, `"lane":"heavy"`, `"idemCpus":10`, `"waitedFor":"heavy"`,
		`"oom":true`, `"attempt":1`, `"idemErr":true`, `"couldNotStart":true`, `"stop":"no-progress"`} {
		if !strings.Contains(string(b), k) {
			t.Errorf("%s missing from %s", k, b)
		}
	}
	var back Line
	if err := json.Unmarshal(b, &back); err != nil || back.Exit == nil || *back.Exit != 1 || !back.Net || !back.Hung || back.Lane != "heavy" ||
		back.IdemCPUs != 10 || back.WaitedFor != "heavy" || !back.OOM || back.Attempt != 1 || !back.IdemErr || !back.CouldNotStart {
		t.Errorf("%v %+v", err, back)
	}
	empty, _ := json.Marshal(Line{Kind: KindJob})
	for _, k := range []string{`"exit"`, `"net"`, `"hung"`, `"lane"`, `"idemCpus"`, `"waitedFor"`, `"oom"`, `"attempt"`, `"idemErr"`, `"couldNotStart"`} {
		if strings.Contains(string(empty), k) {
			t.Errorf("empty %s must be omitted: %s", k, empty)
		}
	}
	passed, _ := json.Marshal(Line{Kind: KindJob, Exit: &zero})
	if !strings.Contains(string(passed), `"exit":0`) {
		t.Errorf("exit 0 must be kept: %s", passed)
	}
}
