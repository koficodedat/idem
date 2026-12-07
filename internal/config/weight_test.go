package config

import (
	"strings"
	"testing"
	"time"
)

func TestWeightAndQueue(t *testing.T) {
	c, err := Parse([]byte(head + `limits: {queue: 20m}
jobs:
  e2e: {weight: {cpu: 4, mem: 4g}, steps: [{run: x}]}
  unit: {weight: {cpu: 0.5, mem: 512m}, steps: [{run: x}]}
  plain: {steps: [{run: x}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Limits.Queue != 20*time.Minute {
		t.Errorf("Limits.Queue = %v, want 20m", c.Limits.Queue)
	}
	if w := c.Jobs["e2e"].Weight; w == nil || w.CPU != 4 || w.Mem != 4<<30 {
		t.Errorf("e2e weight = %+v, want cpu 4 mem 4g", w)
	}
	if w := c.Jobs["unit"].Weight; w == nil || w.CPU != 0.5 || w.Mem != 512<<20 {
		t.Errorf("unit weight = %+v, want cpu 0.5 mem 512m", w)
	}
	if c.Jobs["plain"].Weight != nil {
		t.Errorf("plain weight = %+v, want nil (learned later)", c.Jobs["plain"].Weight)
	}
}

// weight: {mem: 4g} alone is valid since 0.4 (design §4.8.4); the cpu part stays 0, which means "not declared".
func TestWeightMemAlone(t *testing.T) {
	c, err := Parse([]byte(head + "jobs: {a: {weight: {mem: 1g}, steps: [{run: x}]}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if w := c.Jobs["a"].Weight; w == nil || w.CPU != 0 || w.Mem != 1<<30 {
		t.Errorf("weight = %+v, want cpu 0 mem 1g", w)
	}
}

func TestQueueUnsetIsZero(t *testing.T) {
	c, err := Parse([]byte(head + "jobs: {a: {steps: [{run: x}]}}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if c.Limits.Queue != 0 {
		t.Errorf("Limits.Queue = %v, want 0 so the user config's queue applies", c.Limits.Queue)
	}
}

func TestWeightErrors(t *testing.T) {
	for _, tc := range []struct{ name, yaml, want string }{
		{"cpu zero", "jobs: {a: {weight: {cpu: 0, mem: 1g}, steps: [{run: x}]}}\n", "jobs.a.weight.cpu: 0 is not between 0.1 and 256"},
		{"cpu negative", "jobs: {a: {weight: {cpu: -1, mem: 1g}, steps: [{run: x}]}}\n", "jobs.a.weight.cpu"},
		{"cpu too big", "jobs: {a: {weight: {cpu: 1000, mem: 1g}, steps: [{run: x}]}}\n", "jobs.a.weight.cpu"},
		{"mem bad unit", "jobs: {a: {weight: {cpu: 1, mem: lots}, steps: [{run: x}]}}\n", `jobs.a.weight.mem: "lots" is not a size like 4g or 512m`},
		{"mem zero", "jobs: {a: {weight: {cpu: 1, mem: 0}, steps: [{run: x}]}}\n", "jobs.a.weight.mem"},
		{"mem missing", "jobs: {a: {weight: {cpu: 1}, steps: [{run: x}]}}\n", "jobs.a.weight: mem is required"},
		{"weight empty", "jobs: {a: {weight: {}, steps: [{run: x}]}}\n", "jobs.a.weight: mem is required"},
		{"unknown key", "jobs: {a: {weight: {cpu: 1, mem: 1g, gpu: 1}, steps: [{run: x}]}}\n", "field gpu not found"},
		{"bad queue", "limits: {queue: forever}\njobs: {a: {steps: [{run: x}]}}\n", `limits.queue: invalid duration "forever"`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Parse([]byte(head + tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"4g": 4 << 30, "512m": 512 << 20, "2048k": 2048 << 10, "1024": 1024} {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "0", "0g", "-1g", "1.5g", "g", "lots", "4gb", "99999999999999g"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) succeeded", bad)
		}
	}
}
