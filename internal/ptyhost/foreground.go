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

func isCodexProgram(argv []string) bool {
	// The npm launcher can remain the process group leader. A shebang
	// invocation through the npm symlink may pass "codex" instead of
	// "codex.js"; only use the symlink form for live activity.
	if len(argv) > 1 && filepath.Base(argv[0]) == "node" {
		if strings.HasPrefix(argv[1], "-") {
			return false
		}
		if filepath.Base(argv[1]) == "codex" {
			return true
		}
	}
	_, ok := codexProgramArgs(argv)
	return ok
}

func foregroundAgent(argv []string) string {
	switch {
	case isAGYProgram(argv):
		return protocol.AgentAntigravity
	case isCodexProgram(argv):
		return protocol.AgentCodex
	case len(argv) > 0 && strings.EqualFold(filepath.Base(argv[0]), "claude"):
		return protocol.AgentClaude
	default:
		return ""
	}
}

func foregroundSessionID(argv []string) string {
	if id := protocol.NativeResumeID(argv); id != "" {
		return id
	}
	if len(argv) == 0 {
		return ""
	}
	if isAGYProgram(argv) {
		return parseAGYArgs(argv).conversationID
	}
	if args, ok := codexProgramArgs(argv); ok && len(args) >= 2 && args[0] == "resume" {
		return strings.TrimSpace(args[1])
	}
	return ""
}

func isForegroundAgent(provider string) bool {
	return provider == protocol.AgentAntigravity || provider == protocol.AgentCodex || provider == protocol.AgentClaude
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
	return s.updateForegroundLocked(pid, argv)
}

func (s *Session) updateForegroundLocked(pid int, argv []string) bool {
	if pid == 0 || (pid == s.foregroundGroup && (len(argv) == 0 || argv[0] == "")) {
		return false
	}
	provider := foregroundAgent(argv)
	if provider == "" && pid == s.cmd.Process.Pid && len(argv) > 0 && isShellCommand(argv[0]) {
		provider = "shell"
	}

	contextChanged := s.agyContext != nil && (provider != protocol.AgentAntigravity || s.agyContext.PID != pid)
	if contextChanged {
		s.agyContext = nil
		s.hookSessionGroup = 0
	}
	sessionID := ""
	if isForegroundAgent(provider) {
		if s.agyContext != nil {
			sessionID = s.agyContext.ConversationID
		} else if s.hookSessionGroup != 0 && s.hookSessionGroup == pid && s.foregroundSessionID != "" {
			sessionID = s.foregroundSessionID
		} else {
			s.hookSessionGroup = 0
			sessionID = foregroundSessionID(argv)
		}
	} else {
		s.hookSessionGroup = 0
	}
	changed := contextChanged || s.foregroundProvider != provider || s.foregroundSessionID != sessionID
	if s.hookDriven && (changed || s.foregroundGroup != pid) &&
		(isForegroundAgent(s.foregroundProvider) || isForegroundAgent(provider)) {
		// A new agent job and the job that follows it each start with output
		// tracking until their own hooks arrive.
		s.hookDriven = false
		s.activityState = protocol.AgentTabIdle
		s.activitySource = "foreground_change"
		changed = true
	}
	s.foregroundGroup = pid
	s.foregroundProvider = provider
	s.foregroundSessionID = sessionID
	if changed {
		s.activityAt = time.Now().UTC()
	}
	return changed
}
