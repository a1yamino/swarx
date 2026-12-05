package ptyhost

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/agysession"
	"github.com/a1yamino/swarx/internal/protocol"
)

type agyResume struct {
	observation *agysession.ResumeObservation
	historical  bool
}

type agyArgs struct {
	conversationID  string
	logFile         string
	skipPermissions bool
}

// parseAGYArgs parses native interactive `agy` argv once for both resume
// detection and --dangerously-skip-permissions inference.
func parseAGYArgs(argv []string) agyArgs {
	if len(argv) == 0 || filepath.Base(argv[0]) != "agy" {
		return agyArgs{}
	}
	var out agyArgs
	resumeOK, skipOK := true, true
	for i := 1; i < len(argv); i++ {
		key, value, inline := strings.Cut(argv[i], "=")
		switch key {
		case "--dangerously-skip-permissions":
			out.skipPermissions = !inline || value == "true"
		case "--conversation", "--resume", "-r", "--log-file", "--project", "--model", "--agent", "--mode", "--effort", "--settings", "--add-dir":
			if !inline {
				i++
				if i >= len(argv) {
					resumeOK = false
					break
				}
				value = argv[i]
			}
			switch key {
			case "--conversation", "--resume", "-r":
				out.conversationID = value
			case "--log-file":
				out.logFile = value
			}
		case "--prompt-interactive", "-i":
			if !inline {
				resumeOK = false
				i++
			}
		case "--sandbox":
			skipOK = false
			if !inline {
				resumeOK = false
			}
		case "--print", "-p", "--prompt", "--remote-agent":
			return agyArgs{}
		case "--":
			if !skipOK {
				return agyArgs{}
			}
			return agyArgs{skipPermissions: out.skipPermissions}
		case "-c", "--continue", "--new-project":
		default:
			// Unknown options can consume a value. Never mistake that value for authorization.
			skipOK = false
			if !strings.HasPrefix(key, "-") {
				resumeOK = false
			}
		}
	}
	if !resumeOK {
		out.conversationID, out.logFile = "", ""
	}
	if !skipOK {
		out.skipPermissions = false
	}
	return out
}

// AGYSkipsPermissions reads the current foreground job, including agy launched
// inside an interactive shell. The PTY display command loses argv boundaries.
func (s *Session) AGYSkipsPermissions(taskID string) bool {
	if taskID == "" || s.TaskID() != taskID {
		return false
	}
	_, argv := s.foregroundProgram()
	return parseAGYArgs(argv).skipPermissions
}

func (m *Manager) prepareAGYResume(argv []string, cwd string, env map[string]string) (*agyResume, error) {
	parsed := parseAGYArgs(argv)
	id, logFile := parsed.conversationID, parsed.logFile
	if id == "" {
		return nil, nil
	}
	dir := m.agyDataDir
	if home, ok := env["HOME"]; ok {
		if !filepath.IsAbs(home) {
			return &agyResume{}, nil
		}
		dir = filepath.Join(home, ".gemini", "antigravity-cli")
	}
	if dir == "" {
		return &agyResume{}, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	preflight := agysession.InspectResume(ctx, dir, id)
	if preflight.Status == agysession.ResumeShadowed {
		return nil, protocol.NewError(protocol.ErrConflict, "AGY 的 SQLite 会话库为 0 步，同一会话仍有原生存档和历史消息。已暂停恢复，避免打开空对话。请先备份该会话文件，在副本上验证 .pb 可加载，再移开空库并重试。").WithDetails(map[string]any{"reason": "agy_history_shadowed", "conversation_id": id})
	}
	if logFile != "" && !filepath.IsAbs(logFile) {
		logFile = filepath.Join(cwd, logFile)
	}
	obs, err := agysession.BeginResumeObservation(dir, id, logFile)
	if err != nil {
		return &agyResume{}, nil
	}
	return &agyResume{observation: obs, historical: preflight.Status == agysession.ResumeHistory}, nil
}

func (s *Session) observeAGYResume(resume *agyResume, startupWindow, recheckInterval time.Duration) {
	// Native startup can redraw an empty frame before loading the history.
	ctx, cancel := context.WithTimeout(context.Background(), startupWindow)
	defer cancel()
	go func() {
		select {
		case <-s.waitDone:
			cancel()
		case <-ctx.Done():
		}
	}()
	n, observed := resume.observation.Wait(ctx, s.cmd.Process.Pid)
	s.publishAGYRecovery(resume.historical, n, observed)
	if !resume.historical || (observed && n > 1) {
		return
	}

	// AGY may first name the conversation in a later redraw, e.g. when
	// resizing the window. Keep the launch cursor until this process exits.
	ticker := time.NewTicker(recheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.waitDone:
			return
		case <-ticker.C:
			n, observed = resume.observation.Read(s.cmd.Process.Pid)
			s.publishAGYRecovery(true, n, observed)
			if observed && n > 1 {
				return
			}
		}
	}
}

func (s *Session) publishAGYRecovery(historical bool, n int, observed bool) {
	result := protocol.PTYRecovery{State: "unconfirmed"}
	if observed {
		result.Items = n
		if historical {
			if n > 1 {
				result.State = "rendered"
			} else {
				result.State = "empty"
			}
		}
	}
	s.mu.Lock()
	if s.exited || s.closed || (s.recovery != nil && *s.recovery == result) {
		s.mu.Unlock()
		return
	}
	s.recovery = &result
	s.mu.Unlock()
	if s.onChange != nil {
		s.onChange(s.Metadata())
	}
}
