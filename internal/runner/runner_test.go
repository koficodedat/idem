package runner

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/koficodedat/idem/internal/config"
)

func TestJobEnvLayersAndIdemVars(t *testing.T) {
	c := &config.Config{Env: map[string]string{"A": "config", "B": "config"}}
	j := &config.Job{Env: map[string]string{"B": "job", "C": "job"}}
	s := config.Step{Env: map[string]string{"C": "step", "IDEM_TREE": "spoofed"}}
	got := jobEnv(c, nil, j, s, "tree123")
	want := map[string]string{"A": "config", "B": "job", "C": "step", "IDEM": "1", "IDEM_TREE": "tree123"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestFailedInConfigOrder(t *testing.T) {
	one := 1 // a failure is the job's own exit (sched.Judge)
	r := &Result{
		Jobs: []JobResult{{Name: "unit", OK: true}, {Name: "e2e", Exit: &one}, {Name: "build", Skipped: true}},
		Live: []JobResult{{Name: "audit", Exit: &one}},
	}
	if got := r.Failed([]string{"audit", "unit", "build", "e2e"}); !reflect.DeepEqual(got, []string{"audit", "e2e"}) {
		t.Errorf("Failed = %v", got)
	}
}

func TestOutputsScriptQuotesPaths(t *testing.T) {
	s := OutputsScript([]string{"dist/", "it's here"})
	if !strings.Contains(s, "find 'dist'") || !strings.Contains(s, `'it'\''s here'`) {
		t.Errorf("script:\n%s", s)
	}
}

func TestParseOutputs(t *testing.T) {
	got, err := ParseOutputs("dist/ sha256:abc\nout file missing\n", []string{"dist/", "out file"})
	if err != nil || got["dist/"] != "sha256:abc" || got["out file"] != "missing" {
		t.Fatalf("%v %v", got, err)
	}
	if _, err := ParseOutputs("dist/ sha256:abc\n", []string{"dist/", "other"}); err == nil {
		t.Error("missing output accepted")
	}
}

func TestNativeOutputsStableAndSensitive(t *testing.T) {
	dir := t.TempDir()
	write := func(p, data string, mode os.FileMode) {
		full := filepath.Join(dir, p)
		os.MkdirAll(filepath.Dir(full), 0o755)
		os.WriteFile(full, []byte(data), mode)
		os.Chmod(full, mode)
	}
	write("dist/a.js", "a", 0o644)
	write("dist/sub/b.js", "b", 0o755)
	os.Symlink("a.js", filepath.Join(dir, "dist/link"))
	h1, err := hashOutputsNative(dir, []string{"dist/", "nothing"})
	if err != nil {
		t.Fatal(err)
	}
	if h1["nothing"] != "missing" || !strings.HasPrefix(h1["dist/"], "sha256:") {
		t.Fatalf("%v", h1)
	}
	if h2, _ := hashOutputsNative(dir, []string{"dist/"}); h2["dist/"] != h1["dist/"] {
		t.Error("same tree, different checksum")
	}
	os.Chmod(filepath.Join(dir, "dist/a.js"), 0o755)
	if h3, _ := hashOutputsNative(dir, []string{"dist/"}); h3["dist/"] == h1["dist/"] {
		t.Error("mode change not reflected")
	}
}

func TestUnixModeKeepsSpecialBits(t *testing.T) {
	for m, want := range map[os.FileMode]uint32{
		0o644: 0o644, 0o755 | os.ModeSetuid: 0o4755, 0o755 | os.ModeSetgid: 0o2755, 0o777 | os.ModeSticky: 0o1777,
	} {
		if got := unixMode(m); got != want {
			t.Errorf("unixMode(%v) = %o, want %o", m, got, want)
		}
	}
}

func TestNativeOutputsRefuseNewlineNames(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "out"), 0o755)
	os.WriteFile(filepath.Join(dir, "out", "a\nb"), []byte("x"), 0o644)
	if _, err := hashOutputsNative(dir, []string{"out/"}); err == nil || !strings.Contains(err.Error(), "newline") {
		t.Errorf("err = %v", err)
	}
}
