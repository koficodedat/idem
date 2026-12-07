//go:build !darwin && !linux

package lock

import "time"

// startKnown: no start time can be read here, so OwnsGroup relies on its other checks.
const startKnown = false

// procStart is unknown here.
func procStart(int) (time.Time, bool) { return time.Time{}, false }
