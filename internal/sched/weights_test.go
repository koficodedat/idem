package sched

import "testing"

// The nearest-rank 90th percentile of a job's CPU samples, which the job line records as cpuP90.
func TestP90(t *testing.T) {
	for _, tc := range []struct {
		name string
		xs   []float64
		want float64
	}{
		{"none is 0", nil, 0},
		{"one sample", []float64{3}, 3},
		{"four samples: the largest", []float64{4, 1, 3, 2}, 4},
		{"ten samples: ninth smallest", []float64{10, 1, 2, 3, 4, 5, 6, 7, 8, 9}, 9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := P90(tc.xs); got != tc.want {
				t.Errorf("P90(%v) = %v, want %v", tc.xs, got, tc.want)
			}
		})
	}
	in := []float64{3, 1, 2}
	P90(in)
	if in[0] != 3 || in[1] != 1 || in[2] != 2 {
		t.Errorf("input reordered: %v", in)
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
