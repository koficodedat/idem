package record

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

var (
	shaA  = strings.Repeat("a", 40)
	shaB  = strings.Repeat("b", 40)
	tree1 = strings.Repeat("1", 40)
	tree2 = strings.Repeat("2", 40)
	key1  = Key{Tree: tree1, Digest: "sha256:arm", Idem: "0.1.0"}
	now   = time.Date(2026, 12, 2, 18, 0, 0, 0, time.UTC)
)

func pass(sha, tree string) Pass {
	return Pass{Sha: sha, Tree: tree, Image: ImageRef{Digest: "sha256:arm", Platform: "linux/arm64"}, Idem: "0.1.0", StartedAt: now}
}

func trees(m map[string]string) func(string) (string, error) {
	return func(sha string) (string, error) {
		if t, ok := m[sha]; ok {
			return t, nil
		}
		return "", fmt.Errorf("unknown commit %s", sha)
	}
}

// Ported from refs.test.ts "reuse" and trustedRecords.
func TestFindReuse(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if err := s.WritePass(pass(shaB, tree1)); err != nil {
		t.Fatal(err)
	}
	real := trees(map[string]string{shaA: tree1, shaB: tree1})

	if p := s.FindReuse(shaB, key1, real); p == nil || p.Sha != shaB {
		t.Error("same sha not reused")
	}
	if p := s.FindReuse(shaA, key1, real); p == nil || p.Sha != shaB {
		t.Error("same tree under another sha not reused")
	}
	if p := s.FindReuse(shaA, Key{Tree: tree2, Digest: "sha256:arm", Idem: "0.1.0"}, real); p != nil {
		t.Error("different tree reused")
	}
	if p := s.FindReuse(shaA, Key{Tree: tree1, Digest: "sha256:amd", Idem: "0.1.0"}, real); p != nil {
		t.Error("different platform digest reused")
	}
	if p := s.FindReuse(shaA, Key{Tree: tree1, Digest: "sha256:arm", Idem: "0.2.0"}, real); p != nil {
		t.Error("different idem version reused")
	}
	lying := trees(map[string]string{shaA: tree1, shaB: tree2})
	if p := s.FindReuse(shaA, key1, lying); p != nil {
		t.Error("a record whose commit's real tree differs was trusted")
	}
	if p := s.FindReuse(shaA, key1, trees(map[string]string{shaA: tree1})); p != nil {
		t.Error("a record for an unknown commit was trusted")
	}
}

func TestReadPassRejectsMismatches(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	s.WritePass(pass(shaA, tree1))
	os.Rename(s.passPath(shaA), s.passPath(shaB)) // file named for another sha
	if s.ReadPass(shaB) != nil {
		t.Error("record named for one sha but holding another was read")
	}
	os.WriteFile(s.passPath(shaA), []byte("{not json"), 0o644)
	if s.ReadPass(shaA) != nil {
		t.Error("garbage read as a record")
	}
	if s.ReadPass("../../etc/passwd") != nil {
		t.Error("path-like sha accepted")
	}
	if err := s.WritePass(pass("nothex", tree1)); err == nil {
		t.Error("bad sha written")
	}
}

func TestReuseLookupUsesTreeIndex(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	real := map[string]string{}
	for i := range 500 {
		sha := fmt.Sprintf("%040x", i+1)
		tr := fmt.Sprintf("%040x", 10000+i)
		real[sha] = tr
		if err := s.WritePass(pass(sha, tr)); err != nil {
			t.Fatal(err)
		}
	}
	target := fmt.Sprintf("%040x", 500)
	real[shaA] = real[target]
	// Corrupt every other record: a scan of pass/*.json would trip over them, the index never reads them.
	for sha := range real {
		if sha != target && sha != shaA {
			os.WriteFile(s.passPath(sha), []byte("corrupt"), 0o644)
		}
	}
	key := Key{Tree: real[shaA], Digest: "sha256:arm", Idem: "0.1.0"}
	if p := s.FindReuse(shaA, key, trees(real)); p == nil || p.Sha != target {
		t.Fatalf("found %v via the index", p)
	}
	os.Remove(filepath.Join(s.treeDir(real[shaA]), target))
	if p := s.FindReuse(shaA, key, trees(real)); p != nil {
		t.Error("found a record without its index entry: the lookup scans")
	}
}

func TestIDsValidated(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if err := s.WriteRun(Run{ID: "../../x", Sha: shaA}); err == nil {
		t.Error("run id with a path accepted")
	}
	if runs, _ := s.Runs("../.."); runs != nil || s.Posted("o", "r", "../x") {
		t.Error("path-like sha read")
	}
	if err := s.MarkPosted("o", "r", "../x", now); err == nil {
		t.Error("path-like sha marked posted")
	}
	if s.FindReuse(shaA, Key{Tree: "../x"}, trees(nil)) != nil {
		t.Error("path-like tree looked up")
	}
}

func TestConcurrentWritesStayWhole(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := pass(shaA, tree1)
			p.DurationMs = int64(i)
			if err := s.WritePass(p); err != nil {
				t.Error(err)
			}
		}()
	}
	wg.Wait()
	if s.ReadPass(shaA) == nil {
		t.Fatal("record unreadable after concurrent writes")
	}
	left, _ := filepath.Glob(filepath.Join(s.Dir, "pass", ".tmp-*"))
	if len(left) != 0 {
		t.Errorf("temp files left: %v", left)
	}
}

func run(id string, at time.Time, mode string, partial, ok bool) Run {
	return Run{ID: id, Sha: shaA, Mode: mode, Partial: partial, OK: ok, At: at}
}

func TestLatestFullIgnoresPartialAndNative(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	s.WriteRun(run("1", now.Add(-3*time.Hour), ModeContainer, false, true))
	s.WriteRun(run("2", now.Add(-2*time.Hour), ModeContainer, true, false))
	s.WriteRun(run("3", now.Add(-time.Hour), ModeNative, false, false))
	if l, _ := s.LatestFull(shaA); l == nil || l.ID != "1" {
		t.Errorf("latest full = %+v, want run 1", l)
	}
	s.WriteRun(run("4", now, ModeContainer, false, false))
	if l, _ := s.LatestFull(shaA); l == nil || l.ID != "4" {
		t.Errorf("latest full = %+v, want run 4", l)
	}
}

// A post-deploy run is a full container run by its fields, yet never the latest full run: it depends on a live
// site and must never satisfy attest (design §4.9 Records).
func TestPostDeployRunIsReadBackButIsNeverTheLatestFull(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	s.WriteRun(run("1", now.Add(-time.Hour), ModeContainer, false, false))
	pd := run("2", now, ModeContainer, false, true)
	pd.Kind, pd.Target, pd.Failed = KindPostDeploy, "preview", nil
	pd.Steps = []StepRec{{Kind: "wait", Name: "workflow ci.yml", Ms: 1200, OK: true}, {Kind: "match", Name: "health", Ms: 300, OK: true}}
	if err := s.WriteRun(pd); err != nil {
		t.Fatal(err)
	}
	runs, err := s.Runs(shaA)
	if err != nil || len(runs) != 2 {
		t.Fatalf("runs %+v err %v", runs, err)
	}
	got := runs[1]
	if got.Kind != KindPostDeploy || got.Target != "preview" || len(got.Steps) != 2 || got.Steps[0] != pd.Steps[0] || got.Steps[1] != pd.Steps[1] {
		t.Errorf("read back %+v, want %+v", got, pd)
	}
	b, _ := os.ReadFile(filepath.Join(s.runsDir(shaA), "2.json"))
	for _, want := range []string{`"kind": "post-deploy"`, `"target": "preview"`, `"steps"`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("record lacks %s:\n%s", want, b)
		}
	}
	b, _ = os.ReadFile(filepath.Join(s.runsDir(shaA), "1.json"))
	for _, absent := range []string{`"kind"`, `"target"`, `"steps"`} {
		if strings.Contains(string(b), absent) {
			t.Errorf("an ordinary run record has %s:\n%s", absent, b)
		}
	}
	if l, _ := s.LatestFull(shaA); l == nil || l.ID != "1" {
		t.Errorf("latest full = %+v, want the ordinary run 1", l)
	}
}

func TestCanAttest(t *testing.T) {
	p := pass(shaA, tree1)
	ok := run("r", now.Add(-time.Hour), ModeContainer, false, true)
	bad := run("r2", now.Add(-time.Minute), ModeContainer, false, false)
	bad.Failed = []string{"audit"}
	stale := run("r3", now.Add(-25*time.Hour), ModeContainer, false, true)
	for name, tc := range map[string]struct {
		latest *Run
		pass   *Pass
		ok     bool
		why    string
	}{
		"fresh pass":                    {&ok, &p, true, ""},
		"no run":                        {nil, &p, false, "no full container run"},
		"later failed audit blocks old": {&bad, &p, false, "failed ([audit])"},
		"no pass record":                {&ok, nil, false, "no pass record"},
		"live checks too old":           {&stale, &p, false, "limit 24h0m0s"},
	} {
		t.Run(name, func(t *testing.T) {
			got, why := CanAttest(tc.latest, tc.pass, now, 24*time.Hour)
			if got != tc.ok || !strings.Contains(why, tc.why) {
				t.Errorf("CanAttest = %v %q; want %v containing %q", got, why, tc.ok, tc.why)
			}
		})
	}
}

func TestPrune(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	s.WritePass(pass(shaA, tree1))
	old := run("old", now.Add(-40*24*time.Hour), ModeContainer, false, true) // latest full: kept
	partial := run("partial", now.Add(-35*24*time.Hour), ModeContainer, true, true)
	oldNative := run("native", now.Add(-31*24*time.Hour), ModeNative, false, true)
	recent := run("recent", now.Add(-time.Hour), ModeNative, false, true)
	for _, r := range []Run{old, partial, oldNative, recent} {
		s.WriteRun(r)
		os.MkdirAll(s.LogsDir(shaA, r.ID), 0o755)
	}
	if err := s.Prune(now, 30*24*time.Hour); err != nil {
		t.Fatal(err)
	}
	var ids []string
	runs, _ := s.Runs(shaA)
	for _, r := range runs {
		ids = append(ids, r.ID)
	}
	if strings.Join(ids, ",") != "old,recent" {
		t.Errorf("kept runs %v, want old (latest full) and recent", ids)
	}
	if _, err := os.Stat(s.LogsDir(shaA, "partial")); !os.IsNotExist(err) {
		t.Error("pruned run's logs kept")
	}
	if s.ReadPass(shaA) == nil {
		t.Error("pass record pruned")
	}
}

func TestPostedPerRepository(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	if s.Posted("o", "r", shaA) {
		t.Fatal("posted before marking")
	}
	s.MarkPosted("o", "r", shaA, now)
	if !s.Posted("o", "r", shaA) || s.Posted("fork", "r", shaA) {
		t.Fatal("markers are per repository")
	}
	s.ClearPosted(shaA)
	if s.Posted("o", "r", shaA) {
		t.Fatal("ClearPosted kept a marker")
	}
	if err := s.MarkPosted("..", "r", shaA, now); err == nil {
		t.Error("path-like owner accepted")
	}
}

func TestUnreadableNewerRunBlocksAttestation(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	s.WriteRun(run("old-pass", now.Add(-time.Hour), ModeContainer, false, true))
	os.WriteFile(filepath.Join(s.runsDir(shaA), "newer-fail.json"), []byte("{corrupt"), 0o644)
	if l, err := s.LatestFull(shaA); err == nil {
		t.Fatalf("latest = %+v with an unreadable newer record; want an error", l)
	}
}

func TestTempFilesAreNotRuns(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	s.WriteRun(run("real", now, ModeContainer, false, true))
	b, _ := os.ReadFile(filepath.Join(s.runsDir(shaA), "real.json"))
	os.WriteFile(filepath.Join(s.runsDir(shaA), ".tmp-123"), b, 0o644)
	runs, err := s.Runs(shaA)
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs %v err %v", runs, err)
	}
	os.WriteFile(filepath.Join(s.runsDir(shaA), "renamed.json"), b, 0o644) // content names "real"
	if _, err := s.Runs(shaA); err == nil {
		t.Error("record whose name doesn't match its id accepted")
	}
}

func TestJobRecCarriesLaneQuotaAndQueue(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	r := Run{ID: NewRunID(now), Sha: shaA, Mode: ModeContainer, OK: true, At: now,
		Jobs: []JobRec{{Name: "e2e", Ms: 5, OK: false, Lane: "heavy", QuotaCPU: 10.2, IdemCPUs: 6, Hung: true, OtherCPU: 3.1, QueueMs: 2500}, {Name: "lint", OK: true}}}
	if err := s.WriteRun(r); err != nil {
		t.Fatal(err)
	}
	runs, err := s.Runs(shaA)
	if err != nil || len(runs) != 1 {
		t.Fatal(runs, err)
	}
	if j := runs[0].Jobs[0]; j.Lane != "heavy" || j.QuotaCPU != 10.2 || j.IdemCPUs != 6 || !j.Hung || j.OtherCPU != 3.1 || j.QueueMs != 2500 {
		t.Errorf("%+v", j)
	}
	raw, _ := os.ReadFile(filepath.Join(s.Dir, "runs", shaA, r.ID+".json"))
	if !strings.Contains(string(raw), `"quotaCpu": 10.2`) || !strings.Contains(string(raw), `"lane": "heavy"`) || !strings.Contains(string(raw), `"hung": true`) {
		t.Errorf("%s", raw)
	}
	if strings.Count(string(raw), "quotaCpu") != 1 || strings.Contains(string(raw), "askCpu") || strings.Contains(string(raw), "grantCpu") {
		t.Errorf("a job with nothing to say must not write the fields, and no job writes the 0.3 ones: %s", raw)
	}
}

// A run record written by 0.3 holds an askCpu and a grantCpu; it still reads, and they are not carried on.
func TestRunRecordFrom03StillReads(t *testing.T) {
	s := Store{Dir: t.TempDir()}
	r := Run{ID: NewRunID(now), Sha: shaA, Mode: ModeContainer, OK: true, At: now, Jobs: []JobRec{{Name: "e2e", Ms: 5, OK: true}}}
	if err := s.WriteRun(r); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(s.Dir, "runs", shaA, r.ID+".json")
	raw, _ := os.ReadFile(path)
	old := strings.Replace(string(raw), `"name": "e2e"`, `"name": "e2e", "askCpu": 9, "grantCpu": 4.2`, 1)
	if old == string(raw) {
		t.Fatalf("no job to edit: %s", raw)
	}
	if err := os.WriteFile(path, []byte(old), 0o644); err != nil {
		t.Fatal(err)
	}
	runs, err := s.Runs(shaA)
	if err != nil || len(runs) != 1 || runs[0].Jobs[0].Name != "e2e" || runs[0].Jobs[0].QuotaCPU != 0 {
		t.Errorf("%+v %v", runs, err)
	}
}
