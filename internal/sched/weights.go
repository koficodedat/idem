package sched

import (
	"slices"
)

// historyLen is how many recent runs LearnWeight looks at (design §4.8.4).
const historyLen = 10

// LearnWeight is the p90 of the peak use of the last ten runs (nearest rank, CPU and memory independently), oldest
// first in history. With no history it is fallback.
func LearnWeight(history []Pool, fallback Pool) Pool {
	if len(history) == 0 {
		return fallback
	}
	if len(history) > historyLen {
		history = history[len(history)-historyLen:]
	}
	cpus := make([]float64, len(history))
	mems := make([]int64, len(history))
	for i, p := range history {
		cpus[i], mems[i] = p.CPU, p.Mem
	}
	slices.Sort(cpus)
	slices.Sort(mems)
	rank := (9*len(history) + 9) / 10 // ceil(0.9 n)
	return Pool{CPU: cpus[rank-1], Mem: mems[rank-1]}
}
