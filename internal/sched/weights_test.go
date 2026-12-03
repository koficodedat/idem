package sched

import "testing"

func TestLearnWeight(t *testing.T) {
	fallback := Pool{CPU: 2, Mem: 2 * gib}
	seq := func(cpus ...float64) []Pool {
		var h []Pool
		for _, c := range cpus {
			h = append(h, Pool{CPU: c, Mem: int64(c) * gib})
		}
		return h
	}
	for _, tc := range []struct {
		name string
		hist []Pool
		want Pool
	}{
		{"no history is the fallback", nil, fallback},
		{"one run is that run", seq(3), Pool{3, 3 * gib}},
		{"three runs: p90 is the largest", seq(1, 3, 2), Pool{3, 3 * gib}},
		{"ten runs: p90 is the ninth smallest", seq(10, 1, 2, 3, 4, 5, 6, 7, 8, 9), Pool{9, 9 * gib}},
		{"only the last ten count", append(seq(100, 100), seq(1, 2, 3, 4, 5, 6, 7, 8, 9, 10)...), Pool{9, 9 * gib}},
		{"cpu and memory are taken independently",
			[]Pool{{CPU: 8, Mem: gib}, {CPU: 1, Mem: 8 * gib}}, Pool{CPU: 8, Mem: 8 * gib}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LearnWeight(tc.hist, fallback); got != tc.want {
				t.Errorf("LearnWeight = %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestLearnWeightDoesNotReorderItsInput(t *testing.T) {
	h := []Pool{{CPU: 3, Mem: 3}, {CPU: 1, Mem: 1}, {CPU: 2, Mem: 2}}
	LearnWeight(h, Pool{})
	if h[0].CPU != 3 || h[1].CPU != 1 || h[2].CPU != 2 {
		t.Errorf("history reordered: %+v", h)
	}
}
