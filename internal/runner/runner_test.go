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
	got := jobEnv(c, j, s, "tree123")
	want := map[string]string{"A": "config", "B": "job", "C": "step", "IDEM": "1", "IDEM_TREE": "tree123"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
}

func TestFailedInConfigOrder(t *testing.T) {
	r := &Result{
		Jobs: []JobResult{{Name: "unit", OK: true}, {Name: "e2e"}, {Name: "build", Skipped: true}},
		Live: []JobResult{{Name: "audit"}},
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
