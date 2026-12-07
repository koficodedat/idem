package sched

import "testing"

func TestLearnCPUAsk(t *testing.T) {
	rs := func(p ...float64) []RunCPU {
		var out []RunCPU
		for _, v := range p {
			out = append(out, RunCPU{P90: v})
		}
		return out
	}
	twelve := append(rs(100, 100), rs(1, 2, 3, 4, 5, 6, 7, 8, 9, 10)...)
	for _, tc := range []struct {
		name string
		runs []RunCPU
		want float64
	}{
		{"empty is the fallback", nil, 2},
		{"uncapped run: its p90", rs(3.0), 3.0},
		{"grant 4, p90 exactly 90%: not throttled", []RunCPU{{P90: 3.6, Grant: 4}}, 3.6},
		{"grant 4, p90 3.7, 40% over: throttled", []RunCPU{{P90: 3.7, Grant: 4, OverShare: 0.4}}, 4.0},
		{"over share exactly half: throttled, not mostly", []RunCPU{{P90: 3.9, Grant: 4, OverShare: 0.5}}, 4.0},
		{"over share 0.6: mostly, 1.25 x grant", []RunCPU{{P90: 3.9, Grant: 4, OverShare: 0.6}}, 5.0},
		{"mostly, held at the cap", []RunCPU{{P90: 8.9, Grant: 9, OverShare: 0.8, Cap: 10.2}}, 10.2},
		{"mostly, cap unknown", []RunCPU{{P90: 8.9, Grant: 9, OverShare: 0.8}}, 11.25},
		{"old line: peak is the p90", rs(9.0), 9.0},
		{"twelve runs use the last ten", twelve, 9},
		{"ten runs: ninth smallest", rs(10, 1, 2, 3, 4, 5, 6, 7, 8, 9), 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LearnCPUAsk(tc.runs, 2); got != tc.want {
				t.Errorf("LearnCPUAsk = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestLearnCPUAskDoesNotReorderItsInput(t *testing.T) {
	h := []RunCPU{{P90: 3}, {P90: 1}, {P90: 2}}
	LearnCPUAsk(h, 0)
	if h[0].P90 != 3 || h[1].P90 != 1 || h[2].P90 != 2 {
		t.Errorf("history reordered: %+v", h)
	}
}

// Design §4.8.4: heavy when the median CPU work of the last 10 passed runs is at least 600 core-seconds. The callers
// pick the runs (load.laneFor); this is the median over the last ten, oldest first.
func TestHeavyByWork(t *testing.T) {
	n := func(k int, v float64) []float64 {
		out := make([]float64, k)
		for i := range out {
			out[i] = v
		}
		return out
	}
	for _, tc := range []struct {
		name  string
		works []float64
		want  bool
	}{
		{"no runs: light", nil, false},
		{"10 at 700: heavy", n(10, 700), true},
		{"6 at 700, 4 at 100: median 700", append(n(4, 100), n(6, 700)...), true},
		{"5 and 5: median 400", append(n(5, 700), n(5, 100)...), false},
		{"exactly 600: heavy", n(3, 600), true},
		{"one run at 599: light", []float64{599}, false},
		{"a 0.3.1 line read as 800", []float64{800}, true},
		{"only the last ten count", append(n(5, 5000), n(10, 100)...), false},
		{"odd count: the middle one", []float64{100, 700, 900}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := HeavyByWork(tc.works); got != tc.want {
				t.Errorf("HeavyByWork(%v) = %v, want %v", tc.works, got, tc.want)
			}
		})
	}
	in := []float64{900, 100, 700}
	HeavyByWork(in)
	if in[0] != 900 || in[1] != 100 || in[2] != 700 {
		t.Errorf("input reordered: %v", in)
	}
}

func TestLearnMem(t *testing.T) {
	for _, tc := range []struct {
		name  string
		peaks []int64
		want  int64
	}{
		{"none is the fallback", nil, 7},
		{"three runs: the largest", []int64{1, 3, 2}, 3},
		{"ten runs: ninth smallest", []int64{10, 1, 2, 3, 4, 5, 6, 7, 8, 9}, 9},
		{"only the last ten count", []int64{100, 100, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := LearnMem(tc.peaks, 7); got != tc.want {
				t.Errorf("LearnMem = %v, want %v", got, tc.want)
			}
		})
	}
}
