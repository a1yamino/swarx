package ptyhost

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/agysession"
	"github.com/a1yamino/swarx/internal/protocol"
)

type agyResume struct {
	observation    *agysession.ResumeObservation
	historical     bool
	awaitingImport bool
	importSourceID string
	sourceApp      string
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

func formatAGYForeignAppMessage(sourceApp, conversationID string) string {
	appLabel := "另一个 Antigravity 客户端"
	switch sourceApp {
	case "antigravity":
		appLabel = "Antigravity 桌面端"
	case "antigravity-ide":
		appLabel = "Antigravity IDE"
	}
	shortID := conversationID
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	return fmt.Sprintf(
		"该会话保存在 %s（~/.gemini/%s），而 `agy --conversation` 仅读取 ~/.gemini/antigravity-cli，直接恢复会打开空对话。请打开 AGY 并运行 /resume 选择原会话（%s）导入，Swarx 会自动更新绑定。",
		appLabel, sourceApp, shortID,
	)
}

func (m *Manager) prepareAGYResume(argv []string, cwd string, env map[string]string, importSourceID string) (*agyResume, error) {
	parsed := parseAGYArgs(argv)
	id, logFile := parsed.conversationID, parsed.logFile
	importSourceID = strings.TrimSpace(importSourceID)
	if id == "" && (importSourceID == "" || len(argv) == 0 || !isAGYName(filepath.Base(argv[0]))) {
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
	if logFile != "" && !filepath.IsAbs(logFile) {
		logFile = filepath.Join(cwd, logFile)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if id != "" {
		preflight := agysession.InspectResume(ctx, dir, id)
		switch preflight.Status {
		case agysession.ResumeShadowed:
			return nil, protocol.NewError(protocol.ErrConflict, "AGY 的 SQLite 会话库为 0 步，同一会话仍有原生存档和历史消息。已暂停恢复，避免打开空对话。请先备份该会话文件，在副本上验证 .pb 可加载，再移开空库并重试。").WithDetails(map[string]any{"reason": "agy_history_shadowed", "conversation_id": id})
		case agysession.ResumeForeignApp:
			return nil, protocol.NewError(protocol.ErrConflict, formatAGYForeignAppMessage(preflight.SourceApp, id)).WithDetails(map[string]any{
				"reason":          "agy_foreign_app_session",
				"conversation_id": id,
				"source_app":      preflight.SourceApp,
			})
		}
		obs, err := agysession.BeginResumeObservation(dir, id, logFile)
		if err != nil {
			return &agyResume{}, nil
		}
		return &agyResume{observation: obs, historical: preflight.Status == agysession.ResumeHistory}, nil
	}

	preflight := agysession.InspectResume(ctx, dir, importSourceID)
	obs, err := agysession.BeginResumeObservation(dir, importSourceID, logFile)
	if err != nil {
		return &agyResume{}, nil
	}
	return &agyResume{
		observation:    obs,
		awaitingImport: true,
		importSourceID: importSourceID,
		sourceApp:      preflight.SourceApp,
	}, nil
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
	pid := s.cmd.Process.Pid
	res := resume.observation.WaitObservation(ctx, pid)
	if res.ForkedTo != "" {
		fromID := res.ForkedFrom
		if fromID == "" {
			fromID = resume.importSourceID
		}
		s.publishAGYImport(fromID, res.ForkedTo, resume.sourceApp)
		return
	}
	if !resume.awaitingImport {
		s.publishAGYRecovery(resume.historical, res.Items, res.Observed)
		if !resume.historical || (res.Observed && res.Items > 1) {
			return
		}
	}

	// AGY may first name the conversation (or fork/import it via /resume) in a
	// later redraw. Keep the launch cursor until this process exits.
	ticker := time.NewTicker(recheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.waitDone:
			return
		case <-ticker.C:
			res = resume.observation.ReadObservation(pid)
			if res.ForkedTo != "" {
				fromID := res.ForkedFrom
				if fromID == "" {
					fromID = resume.importSourceID
				}
				s.publishAGYImport(fromID, res.ForkedTo, resume.sourceApp)
				return
			}
			if !resume.awaitingImport {
				s.publishAGYRecovery(true, res.Items, res.Observed)
				if res.Observed && res.Items > 1 {
					return
				}
			}
		}
	}
}

func (s *Session) publishAGYImport(fromID, toID, sourceApp string) {
	now := time.Now().UTC()
	s.mu.Lock()
	if s.exited || s.closed {
		s.mu.Unlock()
		return
	}
	if s.recovery != nil && s.recovery.State == "imported" && s.recovery.ConversationID == toID {
		s.mu.Unlock()
		return
	}
	changedAct := s.agyContext == nil && s.foregroundSessionID != toID
	if changedAct {
		s.foregroundSessionID = toID
		s.activityAt = now
	}
	s.recovery = &protocol.PTYRecovery{
		State:                "imported",
		ConversationID:       toID,
		SourceConversationID: fromID,
		SourceApp:            sourceApp,
		SourceTaskID:         s.launchTaskID,
	}
	act := s.activitySnapshotLocked()
	actCb := s.onActivity
	changeCb := s.onChange
	s.mu.Unlock()

	s.emitActivity(changedAct, actCb, act)
	if changeCb != nil {
		changeCb(s.Metadata())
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
