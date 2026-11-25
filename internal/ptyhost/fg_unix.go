//go:build !windows

package ptyhost

import "golang.org/x/sys/unix"

func foregroundPgrpPID(fd int) int {
	if fd <= 0 {
		return 0
	}
	pgrp, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	if err != nil || pgrp <= 0 {
		return 0
	}
	return pgrp
}
