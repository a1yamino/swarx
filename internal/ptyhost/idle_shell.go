//go:build darwin || linux

package ptyhost

import (
	"context"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// IdleInteractiveShell checks the live foreground program at deletion time.
// Output silence also occurs during builds and while a program waits for input.
func (s *Session) IdleInteractiveShell(ctx context.Context) bool {
	pid, argv := s.foregroundProgram()
	if pid != s.cmd.Process.Pid || len(argv) == 0 || !isShellCommand(filepath.Base(argv[0])) {
		return false
	}
	for _, arg := range argv[1:] {
		switch arg {
		case "-l", "-i", "-il", "-li", "--login", "--interactive":
		default:
			return false // includes scripts and shell -c commands
		}
	}

	// A line editor puts the terminal in noncanonical mode while it accepts
	// command lines. A builtin such as "read answer" normally restores cooked
	// mode and still owns the same foreground process group.
	conn, err := s.ptmx.SyscallConn()
	if err != nil {
		return false
	}
	var editing bool
	if err := conn.Control(func(fd uintptr) {
		mode, err := unix.IoctlGetTermios(int(fd), getTermios)
		editing = err == nil && mode.Lflag&unix.ICANON == 0
	}); err != nil || !editing {
		return false
	}

	// The shell regains the foreground even when a background or suspended
	// job still owns this terminal. Inspect only the target tty, including
	// jobs in other process groups. A zombie has already finished.
	pidText := strconv.Itoa(pid)
	out, err := exec.CommandContext(ctx, "/bin/ps", "-p", pidText, "-o", "tty=").Output()
	tty := strings.TrimSpace(string(out))
	if err != nil || tty == "" || strings.Contains(tty, "?") {
		return false
	}
	out, err = exec.CommandContext(ctx, "/bin/ps", "-t", tty, "-o", "pid=,stat=").Output()
	if err != nil {
		return false
	}
	sleepingShell := false
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return false
		}
		if fields[0] == pidText {
			sleepingShell = strings.HasPrefix(fields[1], "S") || strings.HasPrefix(fields[1], "I")
		} else if !strings.HasPrefix(fields[1], "Z") {
			return false
		}
	}
	return sleepingShell
}
