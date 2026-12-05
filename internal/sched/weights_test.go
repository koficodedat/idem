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
