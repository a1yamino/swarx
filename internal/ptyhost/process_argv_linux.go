package ptyhost

import (
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

const getTermios = unix.TCGETS

func processArgv(pid int) []string {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil
	}
	return strings.Split(strings.TrimSuffix(string(raw), "\x00"), "\x00")
}

func processCwd(pid int) string {
	link := "/proc/" + strconv.Itoa(pid) + "/cwd"
	cwd, err := os.Readlink(link)
	if err != nil {
		return ""
	}
	if strings.HasSuffix(cwd, " (deleted)") {
		// Linux appends this suffix to unlinked targets. An existing directory
		// with that literal suffix is valid only if it is the same inode.
		target, targetErr := os.Stat(link)
		path, pathErr := os.Stat(cwd)
		if targetErr != nil || pathErr != nil || !os.SameFile(target, path) {
			return ""
		}
	}
	return cwd
}
