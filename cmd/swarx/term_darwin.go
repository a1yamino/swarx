//go:build darwin

package main

import "golang.org/x/sys/unix"

const (
	termGetAttr = unix.TIOCGETA
	termSetAttr = unix.TIOCSETA
)
