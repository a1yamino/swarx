//go:build darwin || linux

package main

import "golang.org/x/sys/unix"

// CLOCK_MONOTONIC has the same origin across the short-lived title commands.
func agyObservationRevision() uint64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0
	}
	return uint64(ts.Nano())
}
