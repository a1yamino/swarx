//go:build linux

package main

import "golang.org/x/sys/unix"

const (
	termGetAttr = unix.TCGETS
	termSetAttr = unix.TCSETS
)
