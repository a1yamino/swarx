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

// Recognize native interactive resume commands, including the --conversation
// argv recorded by Swarx. A shell or another provider keeps its usual PTY.
func agyResumeTarget(argv []string) (id, logFile string) {
	if len(argv) < 2 || filepath.Base(argv[0]) != "agy" {
		return "", ""
	}
	for i := 1; i < len(argv); i++ {
		key, value, inline := strings.Cut(argv[i], "=")
		switch key {
		case "--conversation", "--resume", "-r", "--log-file", "--project", "--model", "--agent", "--mode", "--effort", "--settings", "--add-dir":
			if !inline {
				i++
				if i >= len(argv) {
					return "", ""
				}
				value = argv[i]
			}
			switch key {
			case "--conversation", "--resume", "-r":
				id = value
			case "--log-file":
				logFile = value
			}
		case "--print", "-p", "--prompt", "--remote-agent", "--":
			return "", ""
		default:
			if !strings.HasPrefix(key, "-") {
				return "", ""
			}
		}
	}
	return id, logFile
}

func (m *Manager) prepareAGYResume(argv []string, cwd string, env map[string]string) (*agyResume, error) {
	id, logFile := agyResumeTarget(argv)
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
