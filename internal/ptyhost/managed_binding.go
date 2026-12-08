package ptyhost

import (
	"path/filepath"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

// ObserveManagedBinding records recovery information only for this task's live
// foreground program. Deduplicate per process and conversation so clearing
// a binding is not undone by another call from the same conversation.
func (s *Session) ObserveManagedBinding(taskID string, evidence protocol.ManagedSession, record func(protocol.SessionBinding) (bool, error)) error {
	binding, pid := s.managedBindingCandidate(taskID, evidence)
	if binding == nil {
		return nil
	}
	s.managedBindingMu.Lock()
	defer s.managedBindingMu.Unlock()
	if s.lastManagedPID == pid && s.lastManagedID == binding.ExternalSessionID {
		return nil
	}
	stored, err := record(*binding)
	if stored {
		s.lastManagedPID = pid
		s.lastManagedID = binding.ExternalSessionID
	}
	return err
}

func (s *Session) managedBindingCandidate(taskID string, evidence protocol.ManagedSession) (*protocol.SessionBinding, int) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || s.TaskID() != taskID || s.id != evidence.PTYID || !s.IsAlive() {
		return nil, 0
	}
	pid, argv := s.foregroundProgram()
	if len(argv) == 0 {
		return nil, 0
	}
	s.mu.Lock()
	reportedAGY := s.agyContext != nil && s.agyContext.PID == pid
	s.mu.Unlock()
	if reportedAGY {
		// Title reports and task creation own AGY's active association once
		// this process has supplied a versioned context.
		return nil, 0
	}
	binding := protocol.SessionBinding{TaskID: taskID, PTYSessionID: s.id, Cwd: s.cwd}
	switch filepath.Base(argv[0]) {
	case "agy", "antigravity":
		parsed := parseAGYArgs(argv)
		id := evidence.AGYID
		if !evidence.HasAGYContext && id == "" {
			id = parsed.conversationID
		}
		binding.Provider = protocol.AgentAntigravity
		binding.ExternalSessionID = id
		binding.ResumeArgv = []string{"agy", "--conversation", id}
		if parsed.skipPermissions {
			binding.ResumeArgv = append(binding.ResumeArgv, "--dangerously-skip-permissions")
		}
	default:
		if args, ok := codexProgramArgs(argv); ok {
			setCodexBinding(&binding, evidence.CodexID, args)
		}
	}
	if binding.ExternalSessionID == "" || protocol.NativeResumeID(binding.ResumeArgv) != binding.ExternalSessionID {
		return nil, 0
	}
	return &binding, pid
}

func codexProgramArgs(argv []string) ([]string, bool) {
	if len(argv) == 0 {
		return nil, false
	}
	switch filepath.Base(argv[0]) {
	case "codex":
		return argv[1:], true
	case "node":
		// The official npm launcher can remain the foreground group leader.
		if len(argv) > 1 && filepath.Base(argv[1]) == "codex.js" {
			return argv[2:], true
		}
	}
	return nil, false
}

func setCodexBinding(binding *protocol.SessionBinding, id string, args []string) {
	if id == "" && len(args) == 2 && args[0] == "resume" {
		id = args[1]
	}
	binding.Provider = protocol.AgentCodex
	binding.ExternalSessionID = id
	binding.ResumeArgv = []string{"codex", "resume", id}
}
