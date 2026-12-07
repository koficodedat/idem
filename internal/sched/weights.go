package sched

import (
	"slices"
)

// historyLen is how many recent runs the learned asks look at (design §4.8.4).
const historyLen = 10

// Proposed (design §4.8.4): a run is throttled when its p90 CPU is above ThrottleAt of its grant, mostly throttled
// when more than MostlyShare of its samples are, and a mostly throttled run asks for AskStep times its grant.
const (
	ThrottleAt  = 0.9
	MostlyShare = 0.5
	AskStep     = 1.25
)

// RunCPU is what one finished run says about its CPU.
type RunCPU struct {
	P90 float64 // p90 of the run's CPU samples, in cores
	// Grant is the container's CPU limit; 0 means no limit.
	Grant float64
	// OverShare is the share of samples above ThrottleAt of the grant.
	OverShare float64
	// Cap is the ceiling of the smaller pool, in cores; 0 means unknown.
	Cap float64
}

// AskRow is the row of the learned-ask table (design §4.8.4) a run falls in.
type AskRow int

const (
	// RowUncapped is a run with no CPU limit, or one that was not throttled.
	RowUncapped AskRow = iota
	RowThrottled
	RowMostly
)

// ClassifyRun says which row a run is in. Mostly throttled is checked first.
func ClassifyRun(r RunCPU) AskRow {
	if r.Grant <= 0 {
		return RowUncapped
	}
	if r.OverShare > MostlyShare {
		return RowMostly
	}
	if r.P90 > ThrottleAt*r.Grant {
		return RowThrottled
	}
	return RowUncapped
}

// value is what one run contributes to the ask.
func (r RunCPU) value() float64 {
	switch ClassifyRun(r) {
	case RowThrottled:
		return r.Grant
	case RowMostly:
		v := AskStep * r.Grant
		if r.Cap > 0 && r.Cap < v {
			v = r.Cap
		}
		return v
	}
	return r.P90
}

// P90 is the nearest-rank 90th percentile of xs (0 for none). It does not reorder xs.
func P90(xs []float64) float64 {
	if len(xs) == 0 {
		return 0
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	return s[(9*len(s)+9)/10-1] // ceil(0.9 n)
}

// LearnCPUAsk is the p90 (nearest rank) over the last ten runs, oldest first, of one value per run (design §4.8.4).
// With no runs it is fallback. The caller applies the 0.5-core minimum.
func LearnCPUAsk(runs []RunCPU, fallback float64) float64 {
	if len(runs) == 0 {
		return fallback
	}
	if len(runs) > historyLen {
		runs = runs[len(runs)-historyLen:]
	}
	vals := make([]float64, len(runs))
	for i, r := range runs {
		vals[i] = r.value()
	}
	return P90(vals)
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
