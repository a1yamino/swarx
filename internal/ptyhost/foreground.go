package ptyhost

import (
	"path/filepath"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

const foregroundPollInterval = 250 * time.Millisecond

func (s *Session) foregroundProgram() (int, []string) {
	conn, err := s.ptmx.SyscallConn()
	if err != nil {
		return 0, nil
	}
	var pid int
	if err := conn.Control(func(fd uintptr) { pid = foregroundPgrpPID(int(fd)) }); err != nil || pid <= 0 {
		return 0, nil
	}
	return pid, processArgv(pid)
}

func isShellCommand(command string) bool {
	switch strings.ToLower(strings.TrimPrefix(filepath.Base(command), "-")) {
	case "sh", "zsh", "bash", "fish", "dash":
		return true
	default:
		return false
	}
}

func isAGYName(name string) bool {
	return name == "agy" || name == "antigravity"
}

func isAGYProgram(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	if isAGYName(filepath.Base(argv[0])) {
		return true
	}
	// A shell-script launcher appears with the interpreter as argv[0] and
	// the script as argv[1]. Arguments elsewhere can merely mention "agy".
	return len(argv) > 1 && isShellCommand(argv[0]) &&
		!strings.HasPrefix(argv[1], "-") && isAGYName(filepath.Base(argv[1]))
}

// watchForeground detects job-control changes even when the new foreground
// process produces no output or a previous hook has disabled the silence timer.
func (s *Session) watchForeground() {
	ticker := time.NewTicker(foregroundPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.waitDone:
			return
		case <-ticker.C:
		}
		s.mu.Lock()
		if s.exited || s.closed {
			s.mu.Unlock()
			return
		}
		var act protocol.PTYActivity
		activityChanged := s.refreshForegroundLocked() && s.onActivity != nil
		if activityChanged {
			act = s.activitySnapshotLocked()
		}
		cwdChanged := s.refreshLocalCwdLocked()
		s.mu.Unlock()
		if activityChanged {
			s.onActivity(act)
		}
		if cwdChanged && s.onChange != nil {
			s.onChange(s.Metadata())
		}
	}
}

func (s *Session) refreshLocalCwdLocked() bool {
	if s.foregroundProvider != "shell" {
		return false
	}
	// A foreground SSH client can emit OSC 7 for a remote path. Read only the
	// local shell that owns this session when it is back in the foreground.
	cwd := processCwd(s.cmd.Process.Pid)
	if !filepath.IsAbs(cwd) || cwd == s.lastLocalCwd {
		return false
	}
	s.lastLocalCwd = cwd
	return true
}

func (s *Session) refreshForegroundLocked() bool {
	pid, argv := s.foregroundProgram()
	if pid == 0 || (pid == s.foregroundGroup && (len(argv) == 0 || argv[0] == "")) {
		return false
	}
	var provider string
	switch {
	case isAGYProgram(argv):
		provider = protocol.AgentAntigravity
	case pid == s.cmd.Process.Pid && len(argv) > 0 && isShellCommand(argv[0]):
		provider = "shell"
	}

	changed := s.foregroundProvider != provider
	if s.hookDriven && (changed || s.foregroundGroup != pid) &&
		(s.foregroundProvider == protocol.AgentAntigravity || provider == protocol.AgentAntigravity) {
		// A new AGY job and the job that follows it each start with output
		// tracking until their own hooks arrive.
		s.hookDriven = false
		s.activityState = protocol.AgentTabIdle
		s.activitySource = "foreground_change"
		changed = true
	}
	s.foregroundGroup = pid
	s.foregroundProvider = provider
	if changed {
		s.activityAt = time.Now().UTC()
	}
	return changed
}
