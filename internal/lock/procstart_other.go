//go:build !darwin && !linux

package lock

import "time"

// leaderMargin allows for the clocks a start time and a record's time are read from.
const leaderMargin = time.Second

// startKnown: no start time can be read here, so OwnsGroup relies on its other checks.
const startKnown = false

// procStart is unknown here.
func procStart(int) (time.Time, bool) { return time.Time{}, false }
