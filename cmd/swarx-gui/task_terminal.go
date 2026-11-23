package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

const maxCachedTerminals = 4

type cachedTerminal struct {
	taskID    string
	sessionID string
	term      *terminal.Terminal
	conn      *remotePTYConn
	lastUsed  time.Time
}

type terminalAction int

const (
	findTerminal terminalAction = iota
	startTerminal
	resumeTerminal
	reconnectTerminal
)

func (w *Workbench) EnsurePTYAttached(ctx context.Context, taskID string) error {
	return w.connectTaskTerminal(ctx, taskID, findTerminal)
}

func (w *Workbench) StartAndAttachPTY(ctx context.Context, taskID string) error {
	return w.connectTaskTerminal(ctx, taskID, startTerminal)
}

func (w *Workbench) ResumeAndAttachPTY(ctx context.Context, taskID string) error {
	return w.connectTaskTerminal(ctx, taskID, resumeTerminal)
}

// A task switch and an SSE refresh can both request a connection. Serialize
// the lookup and start so they reuse the same hosted session and LRU view pool.
func (w *Workbench) connectTaskTerminal(ctx context.Context, taskID string, action terminalAction) error {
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

	sessionsResp, err := w.client.ListPTYSessions(ctx, client.ListPTYFilter{})
	if err != nil {
		return err
	}
	var sessions []protocol.PTYSession
	if sessionsResp != nil {
		sessions = sessionsResp.Sessions
	}
	target := ""
	for _, session := range sessions {
		if session.Status != protocol.PTYRunning || session.TaskID != taskID {
			continue
		}
		if cachedEntry != nil && session.ID == cachedEntry.sessionID {
			target = cachedEntry.sessionID
			break
		}
		if session.ID == current {
			target = current
			break
		}
		if target == "" {
			target = session.ID
		}
	}

	if target == "" {
		// Clear active view pointer & drop any stale cache for this task without
		// closing unrelated tasks' cached terminal views.
		var stale *cachedTerminal
		w.mu.Lock()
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
		w.mu.Unlock()
		if stale != nil {
			closeTerminalView(stale.term, stale.conn)
		}

		if action != startTerminal && action != resumeTerminal {
			w.requestRedraw()
			return nil
		}
		if !hasTask {
			return fmt.Errorf("请先选择对话")
		}
		req, err := w.leadTerminalRequest(snap, action == resumeTerminal)
		if err != nil {
			return err
		}
		created, err := w.client.CreatePTYSession(ctx, req)
		if err != nil {
			return err
		}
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

func (w *Workbench) leadTerminalRequest(snap protocol.TaskSnapshot, resume bool) (protocol.CreatePTYRequest, error) {
	task := snap.Task
	req := protocol.CreatePTYRequest{
		TaskID: task.ID, WorkspacePath: snap.Workspace.RootPath, Cwd: snap.Workspace.RootPath,
		Cols: 100, Rows: 30,
		Env: map[string]string{"SWARX_SOCKET": w.client.SocketPath(), "SWARX_TASK_ID": task.ID, "PATH": os.Getenv("PATH")},
	}
	if w.defaultCmd != "" {
		req.Command = w.defaultCmd
		return req, nil
	}
	// Agent startup arguments are passed directly as argv. Nothing is typed
	// into a running terminal, including when a window simply reconnects.
	// When Goal is empty (quick-launch clean session), start the interactive CLI
	// cleanly with zero injected prompt while keeping SWARX_SOCKET/SWARX_TASK_ID.
	goal := strings.TrimSpace(task.Goal)
	var prompt string
	if goal != "" {
		mergeAuth := "未授权代合入（验证通过后等待用户确认）"
		if task.AllowLeadMerge {
			mergeAuth = "已授权代合入（验证通过后可自动合入分支）"
		}
		prompt = fmt.Sprintf(
			"请作为负责人接续已有的 Swarx 任务 %s。先用 swarx --json status --task %s 读取目标、已有成员和当前进展，再直接按任务已有授权推进（无需重复向用户询问以下已配置项）：审批模式=%s；分支合入=%s。\n任务目标：%s",
			task.ID, task.ID, task.LeadApprovalMode, mergeAuth, task.Goal,
		)
	}
	var sessionCwd string
	rawLead := strings.TrimSpace(task.LeadAgent)
	agent := strings.ToLower(rawLead)
	switch agent {
	case protocol.AgentCodex, "codex-acp":
		agent = protocol.AgentCodex
		if resume {
			if sid, scwd := findCodexSessionForTask(snap); sid != "" {
				req.Args = []string{"resume", sid}
				sessionCwd = scwd
			} else if goal == "" {
				req.Args = []string{"resume", "--last"}
			} else {
				req.Args = []string{prompt}
			}
		} else if goal != "" {
			req.Args = []string{prompt}
		}
	case "antigravity", protocol.AgentAntigravity:
		agent = protocol.AgentAntigravity
		if resume && goal == "" {
			req.Args = []string{"--continue"}
		} else if goal != "" {
			req.Args = []string{"--prompt-interactive", prompt}
		}
	case "shell", "终端":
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
		req.Cwd = pickExistingDir(req.Cwd, sessionCwd, w.workspaceDir)
		return req, err
	default:
		fields := strings.Fields(rawLead)
		if len(fields) == 0 {
			return req, fmt.Errorf("请指定负责人或启动命令")
		}
		bin, err := exec.LookPath(fields[0])
		if err != nil {
			return req, fmt.Errorf("未找到负责人程序 %s，请安装后重试", fields[0])
		}
		req.Command, err = filepath.Abs(bin)
		if err != nil {
			return req, err
		}
		if len(fields) > 1 {
			req.Args = append(req.Args, fields[1:]...)
		}
		if goal != "" {
			req.Args = append(req.Args, prompt)
		}
		req.Cwd = pickExistingDir(req.Cwd, sessionCwd, w.workspaceDir)
		return req, nil
	}
	bin, err := exec.LookPath(agent)
	if err != nil {
		return req, fmt.Errorf("未找到负责人程序 %s，请安装后重试", agent)
	}
	req.Command, err = filepath.Abs(bin)
	if err == nil {
		req.Cwd = pickExistingDir(req.Cwd, sessionCwd, w.workspaceDir)
	}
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

type codexRolloutMeta struct {
	Timestamp string `json:"timestamp"`
	Type      string `json:"type"`
	Payload   struct {
		ID             string `json:"id"`
		SessionID      string `json:"session_id"`
		ParentThreadID string `json:"parent_thread_id"`
		Timestamp      string `json:"timestamp"`
		Cwd            string `json:"cwd"`
	} `json:"payload"`
}

func findCodexSessionForTask(snap protocol.TaskSnapshot) (sessionID, sessionCwd string) {
	codexHome := strings.TrimSpace(os.Getenv("CODEX_HOME"))
	if codexHome == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return "", ""
		}
		codexHome = filepath.Join(home, ".codex")
	}
	sessionsRoot := filepath.Join(codexHome, "sessions")
	if info, err := os.Stat(sessionsRoot); err != nil || !info.IsDir() {
		return "", ""
	}

	workerSessions := make(map[string]bool, len(snap.Workers))
	for _, wk := range snap.Workers {
		if id := strings.TrimSpace(wk.NativeSessionID); id != "" {
			workerSessions[id] = true
		}
	}

	taskCreated := snap.Task.CreatedAt
	taskRoot := cleanPathForCompare(snap.Workspace.RootPath)

	var (
		bestByTaskID    string
		bestByTaskCwd   string
		bestByTaskDelta = math.MaxFloat64

		bestByCwd    string
		bestByCwdDir string
		bestCwdDelta = math.MaxFloat64
	)

	_ = filepath.WalkDir(sessionsRoot, func(path string, d os.DirEntry, walkErr error) error {
		if walkErr != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if !taskCreated.IsZero() {
			if info, err := d.Info(); err == nil && info.ModTime().Before(taskCreated.Add(-1*time.Minute)) {
				return nil
			}
		}

		meta, mentionsTask, sessTime, ok := readCodexRolloutCandidate(path, snap.Task.ID)
		if !ok {
			return nil
		}
		if meta.Payload.ParentThreadID != "" {
			return nil
		}
		sid := strings.TrimSpace(meta.Payload.ID)
		if sid == "" {
			sid = strings.TrimSpace(meta.Payload.SessionID)
		}
		if sid == "" || workerSessions[sid] {
			return nil
		}

		delta := 0.0
		if !taskCreated.IsZero() && !sessTime.IsZero() {
			delta = math.Abs(sessTime.Sub(taskCreated).Seconds())
		}

		if mentionsTask {
			if bestByTaskID == "" || delta < bestByTaskDelta {
				bestByTaskID = sid
				bestByTaskCwd = meta.Payload.Cwd
				bestByTaskDelta = delta
			}
		}

		if taskRoot != "" && cleanPathForCompare(meta.Payload.Cwd) == taskRoot {
			if taskCreated.IsZero() || sessTime.IsZero() || !sessTime.Before(taskCreated.Add(-15*time.Second)) {
				if bestByCwd == "" || delta < bestCwdDelta {
					bestByCwd = sid
					bestByCwdDir = meta.Payload.Cwd
					bestCwdDelta = delta
				}
			}
		}
		return nil
	})

	if bestByTaskID != "" {
		return bestByTaskID, bestByTaskCwd
	}
	return bestByCwd, bestByCwdDir
}

func readCodexRolloutCandidate(path, taskID string) (meta codexRolloutMeta, mentionsTask bool, sessTime time.Time, ok bool) {
	f, err := os.Open(path)
	if err != nil {
		return meta, false, time.Time{}, false
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 4*1024*1024)
	if !scanner.Scan() {
		return meta, false, time.Time{}, false
	}
	firstLine := scanner.Text()
	if err := json.Unmarshal([]byte(firstLine), &meta); err != nil || meta.Type != "session_meta" {
		return meta, false, time.Time{}, false
	}
	tsRaw := strings.TrimSpace(meta.Payload.Timestamp)
	if tsRaw == "" {
		tsRaw = strings.TrimSpace(meta.Timestamp)
	}
	if tsRaw != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, tsRaw); err == nil {
			sessTime = parsed
		}
	}
	if taskID != "" {
		if strings.Contains(firstLine, taskID) {
			mentionsTask = true
		} else {
			for scanner.Scan() {
				if strings.Contains(scanner.Text(), taskID) {
					mentionsTask = true
					break
				}
			}
		}
	}
	return meta, mentionsTask, sessTime, true
}

func cleanPathForCompare(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(p)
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
		w.setNotice(fmt.Sprintf("负责人会话已退出（退出码 %d）。可重新打开。", code))
	}
}

// Detaching releases all local window views and cached attachments. The daemon owns the processes.
func (w *Workbench) DetachPTY() {
	w.mu.Lock()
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
