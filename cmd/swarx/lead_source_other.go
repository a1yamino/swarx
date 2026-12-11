//go:build !darwin && !linux

package main

import (
	"fmt"
	"os"
)

func terminalLeadSource() string {
	return fmt.Sprintf("parent:%d", os.Getppid())
}
