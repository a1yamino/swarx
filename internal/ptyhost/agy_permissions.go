package ptyhost

import (
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

// AGYSkipsPermissions reads the current foreground job, including agy launched
// inside an interactive shell. The PTY display command loses argv boundaries.
func (s *Session) AGYSkipsPermissions(taskID string) bool {
	if taskID == "" || s.taskID != taskID {
		return false
	}
	_, argv := s.foregroundProgram()
	return agySkipFlag(argv)
}

func (s *Session) foregroundProgram() (int, []string) {
	conn, err := s.ptmx.SyscallConn()
	if err != nil {
		return 0, nil
	}
	var pid int
	if err := conn.Control(func(fd uintptr) { pid, _ = unix.IoctlGetInt(int(fd), unix.TIOCGPGRP) }); err != nil || pid <= 0 {
		return 0, nil
	}
	return pid, processArgv(pid)
}

func agySkipFlag(argv []string) bool {
	if len(argv) == 0 || filepath.Base(argv[0]) != "agy" {
		return false
	}
	enabled := false
	for i := 1; i < len(argv); i++ {
		key, value, inline := strings.Cut(argv[i], "=")
		switch key {
		case "--dangerously-skip-permissions":
			enabled = !inline || value == "true"
		case "--conversation", "--resume", "-r", "--log-file", "--project", "--model", "--agent", "--mode", "--effort", "--settings", "--add-dir", "--prompt-interactive", "-i":
			if !inline {
				i++
			}
		case "--sandbox", "--remote-agent", "--print", "--prompt", "-p":
			return false
		case "--":
			return enabled
		default:
			// Unknown options can consume a value. Never mistake that value for authorization.
			if key != "-c" && key != "--continue" && key != "--new-project" {
				return false
			}
		}
	}
	return enabled
}
