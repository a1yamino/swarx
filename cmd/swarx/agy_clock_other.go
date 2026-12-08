//go:build !darwin && !linux

package main

// Foreground process identity is available on the Darwin and Linux PTY hosts.
func agyObservationRevision() uint64 { return 0 }
