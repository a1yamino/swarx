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
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/terminal"

	"github.com/a1yamino/swarx/internal/protocol"
)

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
// the lookup and start so they reuse the same hosted session.
func (w *Workbench) connectTaskTerminal(ctx context.Context, taskID string, action terminalAction) error {
	w.ptyMu.Lock()
	defer w.ptyMu.Unlock()

	w.mu.Lock()
	active := w.store.activeTaskID == taskID && !w.store.windowClosed
	other := w.store.attachedSessionID != "" && w.store.attachedTaskID != taskID
	snap, hasTask := w.store.snapshots[taskID]
	current := w.store.attachedSessionID
	w.mu.Unlock()
	if !active {
		return nil
	}
	if other {
		w.DetachPTY()
	}
	sessions, err := w.client.ListPTYSessions(ctx)
	if err != nil {
		return err
	}
	target := ""
	for _, session := range sessions {
		if session.Status != protocol.PTYRunning || session.TaskID != taskID {
			continue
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
		w.DetachPTY()
		if action != startTerminal && action != resumeTerminal {
			return nil
		}
		if !hasTask {
			return fmt.Errorf("请先选择协作任务")
		}
		req, err := w.leadTerminalRequest(snap, action == resumeTerminal)
		if err != nil {
			return err
		}
		session, err := w.client.CreatePTYSession(ctx, req)
		if err != nil {
			return err
		}
		target = session.ID
	} else if target == current && action != reconnectTerminal {
		return nil
	}

	sessionID := target
	term, conn, err := attachRemoteTerminal(ctx, w.client, sessionID, func(code int) {
		// Avoid closing a connection from within its own reader.
		go w.terminalExited(sessionID, code)
	})
	if err != nil {
		return err
	}
	w.mu.Lock()
	if w.store.activeTaskID != taskID || w.store.windowClosed {
		w.mu.Unlock()
		closeTerminalView(term, conn)
		return nil
	}
	oldTerm, oldConn := w.store.attachedTerm, w.store.attachedConn
	w.store.attachedTerm, w.store.attachedConn = term, conn
	w.store.attachedTaskID, w.store.attachedSessionID = taskID, sessionID
	w.mu.Unlock()
	closeTerminalView(oldTerm, oldConn)
	w.requestRedraw()
	return nil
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
	w.mu.Lock()
	matches := w.store.attachedSessionID == id
	w.mu.Unlock()
	if matches {
		w.DetachPTY()
		w.setNotice(fmt.Sprintf("负责人会话已退出（退出码 %d）。可重新打开。", code))
	}
}

// Detaching releases only the local window view. The daemon owns the process.
func (w *Workbench) DetachPTY() {
	w.mu.Lock()
	oldTerm, oldConn := w.store.attachedTerm, w.store.attachedConn
	w.store.attachedTerm, w.store.attachedConn = nil, nil
	w.store.attachedSessionID, w.store.attachedTaskID = "", ""
	w.mu.Unlock()
	if oldTerm != nil || oldConn != nil {
		closeTerminalView(oldTerm, oldConn)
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
