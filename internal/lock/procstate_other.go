//go:build !darwin && !linux

package lock

// zombieKnown: no process state can be read here, so a zombie counts as alive.
const zombieKnown = false

func isZombie(int) bool { return false }
