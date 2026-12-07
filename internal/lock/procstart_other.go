//go:build !darwin && !linux

package lock

import "time"

// procStart is unknown here: OwnsGroup then relies on its other checks.
func procStart(int) (time.Time, bool) { return time.Time{}, false }
