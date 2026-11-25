//go:build windows

package ptyhost

func foregroundPgrpPID(_ int) int {
	return 0
}
