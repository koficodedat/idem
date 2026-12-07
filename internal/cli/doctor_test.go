package cli

import (
	"testing"

	"github.com/koficodedat/idem/internal/config"
)

func TestWeightCPUNote(t *testing.T) {
	none := &config.Config{Jobs: map[string]*config.Job{"a": {Name: "a"}}, JobOrder: []string{"a"}}
	if n := weightCPUNote(none); n != "" {
		t.Errorf("no weight: note %q", n)
	}
	some := &config.Config{Jobs: map[string]*config.Job{"a": {Name: "a"}, "b": {Name: "b", Weight: &config.Weight{CPU: 4, Mem: 1 << 30}}}, JobOrder: []string{"a", "b"}}
	want := "weight.cpu is ignored since idem 0.4; use heavy: true for a heavy job"
	if n := weightCPUNote(some); n != want {
		t.Errorf("note %q, want %q", n, want)
	}
}
