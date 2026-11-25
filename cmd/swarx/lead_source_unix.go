//go:build darwin || linux

package main

import (
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

func terminalLeadSource() string {
	if id, err := unix.Getsid(0); err == nil && id > 0 {
		return fmt.Sprintf("shell:%d", id)
	}
	return fmt.Sprintf("parent:%d", os.Getppid())
}
