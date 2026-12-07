package sched

import (
	"slices"
)

// historyLen is how many recent runs the learned asks look at (design §4.8.4).
const historyLen = 10

// P90 is the nearest-rank 90th percentile of xs (0 for none). It does not reorder xs.
func P90(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	return s[(9*len(s)+9)/10-1] // ceil(0.9 n)
}

// HeavyWork is the CPU work, in core-seconds, at which a job is heavy: the median of its last 10 passed container
// runs at or above it. Proposed (design §4.8.4).
const HeavyWork = 600.0

// HeavyByWork reports whether a job whose passed runs did works (core-seconds each, oldest first) is heavy: the median
// of the last ten is at least HeavyWork (design §4.8.4). With an even count the median is the mean of the middle two.
// No runs is light. It does not reorder works.
func HeavyByWork(works []float64) bool {
	if len(works) == 0 {
		return false
	}
	if len(works) > historyLen {
		works = works[len(works)-historyLen:]
	}
	s := slices.Clone(works)
	slices.Sort(s)
	mid := len(s) / 2
	median := s[mid]
	if len(s)%2 == 0 {
		median = (s[mid-1] + s[mid]) / 2
	}
	return median >= HeavyWork
}

// LearnMem is the p90 of the peak memory of the last ten runs, oldest first (nearest rank). With none it is fallback.
func LearnMem(peaks []int64, fallback int64) int64 {
	if len(peaks) == 0 {
		return fallback
	}
	if len(peaks) > historyLen {
		peaks = peaks[len(peaks)-historyLen:]
	}
	s := slices.Clone(peaks)
	slices.Sort(s)
	return s[(9*len(s)+9)/10-1]
}
