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
	taskID = strings.TrimSpace(taskID)
	if taskID == "" || s.TaskID() != taskID || s.id != evidence.PTYID || !s.IsAlive() {
		return nil
	}
	pid, argv := s.foregroundProgram()
	if len(argv) == 0 {
		return nil
	}
	binding := protocol.SessionBinding{TaskID: taskID, PTYSessionID: s.id, Cwd: s.cwd}
	switch filepath.Base(argv[0]) {
	case "agy", "antigravity":
		id := evidence.AGYID
		if !evidence.HasAGYContext && id == "" {
			id, _ = agyResumeTarget(argv)
		}
		binding.Provider = protocol.AgentAntigravity
		binding.ExternalSessionID = id
		binding.ResumeArgv = []string{"agy", "--conversation", id}
		if agySkipFlag(argv) {
			binding.ResumeArgv = append(binding.ResumeArgv, "--dangerously-skip-permissions")
		}
	case "codex":
		setCodexBinding(&binding, evidence.CodexID, argv[1:])
	case "node":
		// The official npm launcher can remain the foreground group leader.
		if len(argv) > 1 && filepath.Base(argv[1]) == "codex.js" {
			setCodexBinding(&binding, evidence.CodexID, argv[2:])
		}
	}
	if !validManagedSessionID(binding.ExternalSessionID) {
		return nil
	}
	s.managedBindingMu.Lock()
	defer s.managedBindingMu.Unlock()
	if s.lastManagedPID == pid && s.lastManagedID == binding.ExternalSessionID {
		return nil
	}
	stored, err := record(binding)
	if stored {
		s.lastManagedPID = pid
		s.lastManagedID = binding.ExternalSessionID
	}
	return err
}

func setCodexBinding(binding *protocol.SessionBinding, id string, args []string) {
	if id == "" && len(args) == 2 && args[0] == "resume" {
		id = args[1]
	}
	binding.Provider = protocol.AgentCodex
	binding.ExternalSessionID = id
	binding.ResumeArgv = []string{"codex", "resume", id}
}

func validManagedSessionID(id string) bool {
	if id == "" || len(id) > 128 || strings.HasPrefix(id, "-") || id == "." || id == ".." {
		return false
	}
	for _, ch := range id {
		if !strings.ContainsRune("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_-.", ch) {
			return false
		}
	}
	return true
}
