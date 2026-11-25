package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/sessionhook"
)

const maxCachedTerminals = 4

type cachedTerminal struct {
	taskID    string
	sessionID string
	term      *terminal.Terminal
	conn      *remotePTYConn
	lastUsed  time.Time
}

type terminalResumeAttempt struct {
	binding *protocol.SessionBinding
	message string
}

func canResumeTask(snap protocol.TaskSnapshot) bool {
	return snap.SessionBinding != nil && len(snap.SessionBinding.ResumeArgv) > 0 &&
		(!snap.Task.Status.Terminal() || snap.Task.Status == protocol.TaskCompleted)
}

func canAutoResumeTask(snap protocol.TaskSnapshot) bool {
	return !snap.Task.Archived && canResumeTask(snap) && (snap.Task.LeadOwner == "" || snap.Task.Status.Terminal())
}

func canStartAutomaticLead(task protocol.Task) bool {
	lead := strings.ToLower(strings.TrimSpace(task.LeadAgent))
	return !task.Status.Terminal() && strings.TrimSpace(task.Goal) != "" && lead != "" && lead != "shell" && lead != "终端"
}

func sameResumeBinding(a, b *protocol.SessionBinding) bool {
	return a == b || (a != nil && b != nil && a.Provider == b.Provider &&
		a.ExternalSessionID == b.ExternalSessionID && a.UpdatedAt.Equal(b.UpdatedAt) &&
		a.Cwd == b.Cwd && slices.Equal(a.ResumeArgv, b.ResumeArgv))
}

func agyHistoryConflict(err error) *protocol.Error {
	var problem *protocol.Error
	if errors.As(err, &problem) && problem.Code == protocol.ErrConflict && problem.Details["reason"] == "agy_history_shadowed" {
		return problem
	}
	return nil
}

type terminalAction int

const (
	findTerminal terminalAction = iota
	startTerminal
	resumeTerminal
	openShellTerminal
	reconnectTerminal
	startLeadTerminal
)

func (w *Workbench) EnsurePTYAttached(ctx context.Context, taskID string) error {
	if taskID == "" {
		return nil
	}
	return w.connectTaskTerminal(ctx, taskID, findTerminal, nil)
}

func (w *Workbench) StartAndAttachPTY(ctx context.Context, taskID string) error {
	return w.connectTaskTerminal(ctx, taskID, startTerminal, nil)
}

func (w *Workbench) ResumeAndAttachPTY(ctx context.Context, taskID string) error {
	return w.connectTaskTerminal(ctx, taskID, resumeTerminal, nil)
}

// EnableAutoSessionHooks lazily registers Swarx's SessionStart hook once per
// desktop session when the first interactive terminal is started, touching only
// supported CLIs that are already installed and have an existing config dir.
// Set SWARX_NO_AUTO_HOOKS=1 to opt out.
func (w *Workbench) EnableAutoSessionHooks(swarxBinary string) {
	w.mu.Lock()
	w.autoHooksEnabled = true
	w.autoHooksBinary = strings.TrimSpace(swarxBinary)
	w.mu.Unlock()
}

func (w *Workbench) ensureAutoSessionHooksOnce() {
	w.mu.Lock()
	enabled := w.autoHooksEnabled
	bin := w.autoHooksBinary
	customOpts := w.autoHooksOpts
	w.mu.Unlock()
	if !enabled || strings.TrimSpace(os.Getenv("SWARX_NO_AUTO_HOOKS")) != "" {
		return
	}
	w.autoHooksOnce.Do(func() {
		opts := sessionhook.Options{BinaryPath: bin}
		if customOpts != nil {
			opts = *customOpts
			if opts.BinaryPath == "" {
				opts.BinaryPath = bin
			}
		}
		if opts.BinaryPath == "" {
			if found, err := exec.LookPath("swarx"); err == nil {
				opts.BinaryPath = found
			}
		}
		if opts.BinaryPath == "" {
			return
		}
		_, _ = sessionhook.EnsureDetectedOnce(opts)
	})
}

// A task switch and an SSE refresh can both request a connection. Serialize
// the lookup and start so they reuse the same hosted session and LRU view pool.
func (w *Workbench) connectTaskTerminal(ctx context.Context, taskID string, action terminalAction, expectedLeadOwner *string) (err error) {
	if action == startLeadTerminal && expectedLeadOwner == nil {
		return fmt.Errorf("启动自动接续需要确认任务的负责人归属")
	}
	w.ptyMu.Lock()
	defer w.ptyMu.Unlock()

	w.mu.Lock()
	active := w.store.activeTaskID == taskID && !w.store.windowClosed
	snap, hasTask := w.store.snapshots[taskID]
	current := ""
	if w.store.attachedTaskID == taskID {
		current = w.store.attachedSessionID
	}
	var cachedEntry *cachedTerminal
	if w.store.termPool != nil {
		cachedEntry = w.store.termPool[taskID]
	}
	w.mu.Unlock()
	if !active {
		return nil
	}

	// Keep automatic failures visible until a retry or a new binding. This
	// also covers list and attach errors before a terminal view is available.
	defer func() {
		if err == nil || expectedLeadOwner != nil || (action != findTerminal && action != resumeTerminal) || !canResumeTask(snap) {
			return
		}
		message := fmt.Sprintf("恢复会话失败：%v", err)
		if problem := agyHistoryConflict(err); problem != nil {
			message = problem.Message
		}
		w.mu.Lock()
		w.store.resumeAttempts[taskID] = terminalResumeAttempt{binding: snap.SessionBinding, message: message}
		w.store.bump()
		w.mu.Unlock()
		w.requestRedraw()
	}()

	sessions, err := w.refreshPTYSessionsLocked(ctx)
	if err != nil {
		return err
	}
	target := ""
	ownerTerminal := ""
	for _, session := range sessions {
		if session.Status != protocol.PTYRunning || session.TaskID != taskID {
			continue
		}
		if snap.Task.LeadOwner == "pty:"+session.ID {
			ownerTerminal = session.ID
		}
		if target == "" || session.ID == current || (cachedEntry != nil && session.ID == cachedEntry.sessionID) {
			target = session.ID
		}
	}
	if ownerTerminal != "" && target != current && (cachedEntry == nil || target != cachedEntry.sessionID) {
		target = ownerTerminal
	}
	// A deliberate Lead launch must reach the daemon's ownership check even
	// when an ordinary shell is running. Never start a second copy of a bound
	// conversation while its current hosted owner is alive.
	if expectedLeadOwner != nil {
		if action == resumeTerminal && ownerTerminal != "" {
			return fmt.Errorf("负责人终端仍在运行，请连接原终端")
		}
		target = ""
	}

	w.mu.Lock()
	if w.store.activeTaskID != taskID || w.store.windowClosed {
		w.mu.Unlock()
		return nil
	}
	snap, hasTask = w.store.snapshots[taskID]
	if action == findTerminal && canAutoResumeTask(snap) {
		attempt := w.store.resumeAttempts[taskID]
		if target != "" {
			w.store.resumeAttempts[taskID] = terminalResumeAttempt{binding: snap.SessionBinding}
		} else if !sameResumeBinding(attempt.binding, snap.SessionBinding) {
			action = resumeTerminal
		}
	}
	var stale *cachedTerminal
	if target == "" && expectedLeadOwner == nil {
		// Drop the stale view for this task; keep other tasks' cached views.
		if w.store.attachedTaskID != "" {
			w.store.attachedTerm, w.store.attachedConn = nil, nil
			w.store.attachedTaskID, w.store.attachedSessionID = "", ""
		}
		if w.store.termPool != nil {
			if c, ok := w.store.termPool[taskID]; ok {
				stale = c
				delete(w.store.termPool, taskID)
			}
		}
	}
	w.mu.Unlock()
	if stale != nil {
		closeTerminalView(stale.term, stale.conn)
	}

	if target == "" {
		if action != startTerminal && action != resumeTerminal && action != openShellTerminal && action != startLeadTerminal {
			w.requestRedraw()
			return nil
		}
		if !hasTask {
			return fmt.Errorf("请先选择对话")
		}
		if expectedLeadOwner != nil && action == resumeTerminal && (snap.Task.Status.Terminal() || !canResumeTask(snap)) {
			return fmt.Errorf("该对话已结束或会话绑定已失效，请刷新后重试")
		}
		w.ensureAutoSessionHooksOnce()
		req, err := w.leadTerminalRequest(snap, action)
		if err != nil {
			return err
		}
		req.ExpectedLeadOwner = expectedLeadOwner
		created, err := w.client.CreatePTYSession(ctx, req)
		if err != nil {
			return err
		}
		w.mu.Lock()
		if action == resumeTerminal && snap.SessionBinding != nil {
			w.store.resumeAttempts[taskID] = terminalResumeAttempt{binding: snap.SessionBinding}
		}
		w.store.ptySessions = append(w.store.ptySessions, created.Session)
		w.store.bump()
		w.mu.Unlock()
		target = created.Session.ID
	} else if action != reconnectTerminal && cachedEntry != nil && cachedEntry.sessionID == target {
		// Fast 0ms LRU cache hit!
		w.mu.Lock()
		if w.store.activeTaskID != taskID || w.store.windowClosed {
			w.mu.Unlock()
			return nil
		}
		cachedEntry.lastUsed = time.Now()
		w.store.attachedTerm = cachedEntry.term
		w.store.attachedConn = cachedEntry.conn
		w.store.attachedTaskID = taskID
		w.store.attachedSessionID = cachedEntry.sessionID
		w.mu.Unlock()
		w.requestRedraw()
		return nil
	} else if target == current && action != reconnectTerminal {
		return nil
	}

	sessionID := target
	term, conn, err := attachRemoteTerminal(ctx, w.client, sessionID, w.terminalHooks(taskID, sessionID))
	if err != nil {
		return err
	}
	term.SetTheme(swarxLightTerminal, swarxDarkTerminal)

	var toClose []*cachedTerminal
	w.mu.Lock()
	if w.store.activeTaskID != taskID || w.store.windowClosed {
		w.mu.Unlock()
		closeTerminalView(term, conn)
		return nil
	}
	if w.store.termPool == nil {
		w.store.termPool = make(map[string]*cachedTerminal)
	}
	if prev, ok := w.store.termPool[taskID]; ok {
		toClose = append(toClose, prev)
		delete(w.store.termPool, taskID)
	}
	// Evict least-recently-used cached terminal view if pool exceeds cap.
	for len(w.store.termPool) >= maxCachedTerminals {
		var oldestKey string
		var oldestTime time.Time
		for k, entry := range w.store.termPool {
			if oldestKey == "" || entry.lastUsed.Before(oldestTime) {
				oldestKey = k
				oldestTime = entry.lastUsed
			}
		}
		if oldestKey == "" {
			break
		}
		toClose = append(toClose, w.store.termPool[oldestKey])
		delete(w.store.termPool, oldestKey)
	}
	entry := &cachedTerminal{
		taskID:    taskID,
		sessionID: sessionID,
		term:      term,
		conn:      conn,
		lastUsed:  time.Now(),
	}
	w.store.termPool[taskID] = entry
	w.store.attachedTerm, w.store.attachedConn = term, conn
	w.store.attachedTaskID, w.store.attachedSessionID = taskID, sessionID
	w.mu.Unlock()

	for _, stale := range toClose {
		closeTerminalView(stale.term, stale.conn)
	}
	w.requestRedraw()
	return nil
}

// Serialize list refreshes with creation and attachment. Stream events invalidate
// the list, so replayed events cannot overwrite a newer daemon snapshot.
func (w *Workbench) refreshPTYSessionsLocked(ctx context.Context) ([]protocol.PTYSession, error) {
	resp, err := w.client.ListPTYSessions(ctx, client.ListPTYFilter{})
	if err != nil {
		return nil, err
	}
	w.mu.Lock()
	w.store.ptySessions = resp.Sessions
	w.store.bump()
	w.mu.Unlock()
	w.requestRedraw()
	return resp.Sessions, nil
}

func (w *Workbench) terminalRecoveryNotice() (message string, warn bool) {
	if w.uiSessionID == "" {
		return w.uiResumeIssue, w.uiResumeIssue != ""
	}
	for _, session := range w.uiSessions {
		if session.ID != w.uiSessionID || session.TaskID != w.uiTaskID || session.Recovery == nil {
			continue
		}
		switch session.Recovery.State {
		case "checking":
			return "正在核对 AGY 会话历史…", false
		case "rendered":
			return fmt.Sprintf("AGY 报告已渲染 %d 项会话内容。", session.Recovery.Items), false
		case "empty":
			return fmt.Sprintf("已发现旧会话历史。AGY 在核对期间仅报告渲染 %d 项，当前终端可能是空对话。", session.Recovery.Items), true
		case "unconfirmed":
			return "暂时无法确认 AGY 是否已显示会话历史。", false
		}
	}
	return "", false
}

var reLineColSuffix = regexp.MustCompile(`:\d+(?::\d+)?$`)

func (w *Workbench) terminalHooks(taskID, sessionID string) terminalAttachHooks {
	return terminalAttachHooks{
		OnExit: func(code int) {
			// Avoid closing a connection from within its own reader.
			go w.terminalExited(sessionID, code)
		},
		OnKey: func(mods ui.Modifiers, key ui.Key) bool {
			return w.handleAppShortcut(mods, key)
		},
		OnCopy: func(text string, _ terminal.CopySource) {
			if strings.TrimSpace(text) != "" {
				w.setNotice("已复制终端文本")
			}
		},
		OnSearch: func(s terminal.SearchStatus) {
			w.termSearchStatus = s
			if s.Selected > 0 {
				w.termSearchCurrent = s.Selected - 1
			} else {
				w.termSearchCurrent = 0
			}
			w.requestRedraw()
		},
		OpenLink: func(link string) bool {
			return w.handleTerminalLink(taskID, link)
		},
	}
}

func (w *Workbench) handleTerminalLink(taskID, link string) bool {
	trimmed := strings.TrimSpace(link)
	if trimmed == "" {
		return false
	}
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:") {
		if w.openURLFn != nil {
			_ = w.openURLFn(trimmed)
			return true
		}
		return false
	}

	cleaned := reLineColSuffix.ReplaceAllString(trimmed, "")
	if rest, ok := strings.CutPrefix(cleaned, "~/"); ok {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			cleaned = filepath.Join(home, rest)
		}
	} else if !filepath.IsAbs(cleaned) {
		base := w.workspaceDir
		w.mu.Lock()
		if snap, ok := w.store.snapshots[taskID]; ok && strings.TrimSpace(snap.Workspace.RootPath) != "" {
			base = snap.Workspace.RootPath
		}
		w.mu.Unlock()
		if base != "" {
			cleaned = filepath.Join(base, cleaned)
		}
	}
	cleaned = filepath.Clean(cleaned)
	if _, err := os.Stat(cleaned); err != nil {
		return false
	}
	if err := w.openLocalPath(cleaned); err != nil {
		w.setNotice(fmt.Sprintf("打开文件失败: %v", err))
		return false
	}
	return true
}

func (w *Workbench) leadTerminalRequest(snap protocol.TaskSnapshot, action terminalAction) (protocol.CreatePTYRequest, error) {
	task := snap.Task
	req := protocol.CreatePTYRequest{
		TaskID: task.ID, WorkspacePath: snap.Workspace.RootPath, Cwd: snap.Workspace.RootPath,
		Cols: 100, Rows: 30,
		Env: map[string]string{"SWARX_SOCKET": w.client.SocketPath(), "SWARX_TASK_ID": task.ID, "PATH": os.Getenv("PATH")},
	}
	// Generic resume path: when an external CLI bound a resumable command for
	// this task (via `swarx session bind` or a CLI hook), execute it directly
	// without hardcoding any specific agent CLI.
	if action == resumeTerminal && snap.SessionBinding != nil && len(snap.SessionBinding.ResumeArgv) > 0 {
		argv := snap.SessionBinding.ResumeArgv
		bin, err := exec.LookPath(argv[0])
		if err != nil {
			return req, fmt.Errorf("未找到恢复命令程序 %s，请安装后重试", argv[0])
		}
		absBin, err := filepath.Abs(bin)
		if err != nil {
			return req, err
		}
		req.Command = absBin
		if len(argv) > 1 {
			req.Args = append([]string(nil), argv[1:]...)
		}
		req.Cwd = pickExistingDir(snap.SessionBinding.Cwd, req.Cwd, w.workspaceDir)
		return req, nil
	}

	if action != startLeadTerminal && w.defaultCmd != "" {
		req.Command = w.defaultCmd
		return req, nil
	}

	if action == startLeadTerminal && !canStartAutomaticLead(task) {
		return req, fmt.Errorf("此对话没有可自动接续的任务和负责人程序")
	}
	if action == openShellTerminal || (action == startTerminal && (task.LeadOwner != "" || strings.TrimSpace(task.Goal) != "")) {
		return w.loginShellRequest(req, snap.Workspace.RootPath)
	}

	rawLead := strings.TrimSpace(task.LeadAgent)
	agent := strings.ToLower(rawLead)
	if rawLead == "" || agent == "shell" || agent == "终端" {
		return w.loginShellRequest(req, snap.Workspace.RootPath)
	}

	// Only an explicit Lead launch may inject instructions. Reopening the
	// workspace or reconnecting simply attaches or starts an ordinary CLI.
	var prompt string
	if action == startLeadTerminal {
		prompt = fmt.Sprintf(
			"请作为负责人接续 Swarx 任务 %s。先运行 swarx --json status --task %s 读取任务目标、成员和进展，并从现有进度继续。在处理审批或合入前重新执行此命令，按 data.task.lead_approval_mode 和 data.task.allow_lead_merge 判断当前授权。",
			task.ID, task.ID,
		)
	}

	switch agent {
	case protocol.AgentCodex, "codex-acp":
		agent = protocol.AgentCodex
		if prompt != "" {
			req.Args = []string{prompt}
		}
	case "antigravity", protocol.AgentAntigravity:
		agent = protocol.AgentAntigravity
		if prompt != "" {
			req.Args = []string{"--prompt-interactive", prompt}
		}
	default:
		fields := strings.Fields(rawLead)
		if len(fields) == 0 {
			return w.loginShellRequest(req, snap.Workspace.RootPath)
		}
		bin, err := exec.LookPath(fields[0])
		if err != nil {
			return req, fmt.Errorf("未找到启动程序 %s，请安装后重试", fields[0])
		}
		req.Command, err = filepath.Abs(bin)
		if err != nil {
			return req, err
		}
		if len(fields) > 1 {
			req.Args = append(req.Args, fields[1:]...)
		}
		if prompt != "" {
			req.Args = append(req.Args, prompt)
		}
		req.Cwd = pickExistingDir(req.Cwd, w.workspaceDir)
		return req, nil
	}
	bin, err := exec.LookPath(agent)
	if err != nil {
		return req, fmt.Errorf("未找到负责人程序 %s，请安装后重试", agent)
	}
	req.Command, err = filepath.Abs(bin)
	if err == nil {
		req.Cwd = pickExistingDir(req.Cwd, w.workspaceDir)
	}
	return req, err
}

func (w *Workbench) loginShellRequest(req protocol.CreatePTYRequest, workspacePath string) (protocol.CreatePTYRequest, error) {
	shellBin := strings.TrimSpace(os.Getenv("SHELL"))
	if shellBin == "" {
		shellBin = "/bin/zsh"
	}
	bin, err := exec.LookPath(shellBin)
	if err != nil {
		return req, fmt.Errorf("未找到终端程序 %s，请安装后重试", shellBin)
	}
	req.Command, err = filepath.Abs(bin)
	if err == nil {
		req.Args = []string{"-l"}
	}
	req.Cwd = pickExistingDir(workspacePath, req.Cwd, w.workspaceDir)
	return req, err
}

func pickExistingDir(candidates ...string) string {
	for _, dir := range candidates {
		dir = strings.TrimSpace(dir)
		if dir == "" {
			continue
		}
		if info, err := os.Stat(dir); err == nil && info.IsDir() {
			return dir
		}
	}
	if home, err := os.UserHomeDir(); err == nil {
		return home
	}
	return "/"
}

func (w *Workbench) terminalExited(id string, code int) {
	w.ptyMu.Lock()
	defer w.ptyMu.Unlock()

	var toClose []*cachedTerminal
	w.mu.Lock()
	matchesActive := w.store.attachedSessionID == id
	if matchesActive {
		w.store.attachedTerm, w.store.attachedConn = nil, nil
		w.store.attachedSessionID, w.store.attachedTaskID = "", ""
	}
	for k, entry := range w.store.termPool {
		if entry.sessionID == id {
			toClose = append(toClose, entry)
			delete(w.store.termPool, k)
		}
	}
	w.mu.Unlock()

	for _, entry := range toClose {
		closeTerminalView(entry.term, entry.conn)
	}
	if matchesActive {
		w.requestRedraw()
		w.setNotice(fmt.Sprintf("终端已退出（退出码 %d）。可重新打开。", code))
	}
}

// Detaching releases all local window views and cached attachments. The daemon owns the processes.
func (w *Workbench) DetachPTY() {
	w.mu.Lock()
	clear(w.store.resumeAttempts)
	oldTerm, oldConn := w.store.attachedTerm, w.store.attachedConn
	w.store.attachedTerm, w.store.attachedConn = nil, nil
	w.store.attachedSessionID, w.store.attachedTaskID = "", ""
	var pooled []*cachedTerminal
	for k, entry := range w.store.termPool {
		pooled = append(pooled, entry)
		delete(w.store.termPool, k)
	}
	w.mu.Unlock()

	closed := make(map[*terminal.Terminal]bool)
	for _, entry := range pooled {
		if entry.term != nil {
			closed[entry.term] = true
		}
		closeTerminalView(entry.term, entry.conn)
	}
	if (oldTerm != nil && !closed[oldTerm]) || oldConn != nil {
		if oldTerm != nil && closed[oldTerm] {
			oldTerm = nil
		}
		closeTerminalView(oldTerm, oldConn)
	}
	if len(pooled) > 0 || oldTerm != nil || oldConn != nil {
		w.requestRedraw()
	}
}

func closeTerminalView(term *terminal.Terminal, conn *remotePTYConn) {
	if term != nil {
		_ = term.Close()
	}
	if conn != nil {
		_ = conn.Close()
	}
}
