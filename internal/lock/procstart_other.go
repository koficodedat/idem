//go:build !darwin && !linux

package lock

import "time"

// startMargin is how far after a record a process may have started and still count as the one that wrote it.
const startMargin = time.Second

// startKnown: no start time can be read here, so OwnsGroup relies on its other checks.
const startKnown = false

// procStart is unknown here.
func procStart(int) (time.Time, bool) { return time.Time{}, false }
