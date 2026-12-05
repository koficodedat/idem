package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/koficodedat/idem/internal/metrics"
)

func TestReportReadsTheMetricsLog(t *testing.T) {
	state := t.TempDir()
	t.Setenv("XDG_STATE_HOME", state)
	dir := filepath.Join(state, "idem", "metrics")
	now := time.Now()
	for i := 0; i < 3; i++ {
		_ = metrics.Append(dir, metrics.Line{Kind: metrics.KindJob, Repo: "gamma", Job: "e2e", Run: "r", Mode: "observe", Outcome: "pass", DurMs: 500000, At: now.Add(-time.Hour)}, now)
	}
	var out, errOut bytes.Buffer
	if code := Execute([]string{"report", "--since", "2d", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var r struct {
		Version int `json:"version"`
		Repos   []struct {
			Name string `json:"name"`
			Jobs []struct {
				Name string  `json:"name"`
				Runs int     `json:"runs"`
				P50  float64 `json:"durationP50S"`
			} `json:"jobs"`
		} `json:"repos"`
	}
	if err := json.Unmarshal(out.Bytes(), &r); err != nil || r.Version != 1 || len(r.Repos) != 1 || r.Repos[0].Jobs[0].Runs != 3 || r.Repos[0].Jobs[0].P50 != 500 {
		t.Fatalf("%v: %s", err, out.String())
	}
	out.Reset()
	if code := Execute([]string{"report"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "gamma") || !strings.Contains(out.String(), "e2e") {
		t.Errorf("exit %d: %s", code, out.String())
	}
}

func TestReportEmptyAndBadSince(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"report"}, &out, &errOut); code != 0 || !strings.Contains(out.String(), "no measurements") {
		t.Errorf("exit %d: %s", code, out.String())
	}
	if code := Execute([]string{"report", "--since", "soon"}, &out, &errOut); code != ExitUsage {
		t.Errorf("bad --since exit %d", code)
	}
}

func TestLoadJSONHasTheSnapshotShape(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	var out, errOut bytes.Buffer
	if code := Execute([]string{"load", "--json"}, &out, &errOut); code != 0 {
		t.Fatalf("exit %d: %s", code, errOut.String())
	}
	var s map[string]any
	if err := json.Unmarshal(out.Bytes(), &s); err != nil {
		t.Fatalf("%v: %s", err, out.String())
	}
	for _, k := range []string{"version", "mode", "ceilingPercent", "host", "vm", "leases", "queue"} {
		if _, ok := s[k]; !ok {
			t.Errorf("missing %q: %s", k, out.String())
		}
	}
	if s["mode"] != "observe" || s["ceilingPercent"] != 85.0 {
		t.Errorf("%v %v", s["mode"], s["ceilingPercent"])
	}
}

func TestWritableChecksRealCreation(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "metrics")
	if err := writable(dir); err != nil {
		t.Fatal(err)
	}
	if es, _ := os.ReadDir(dir); len(es) != 0 {
		t.Errorf("probe file left behind: %v", es)
	}
	file := filepath.Join(t.TempDir(), "f")
	_ = os.WriteFile(file, nil, 0o644)
	if err := writable(filepath.Join(file, "sub")); err == nil {
		t.Error("a path under a file is not writable")
	}
}

func TestQueuedWhyEndsTheStatusLine(t *testing.T) {
	if got := queuedWhy("host cpu: 1.4 cores free, needs at least 2.3 (asks 9.0)"); got != ": host cpu: 1.4 cores free, needs at least 2.3 (asks 9.0)" {
		t.Errorf("%q", got)
	}
	if queuedWhy("") != "" {
		t.Error("a ticket from an older idem has no reason")
	}
}
