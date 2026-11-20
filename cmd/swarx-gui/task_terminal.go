package main

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/plugins/terminal"

	"github.com/a1yamino/swarx/internal/protocol"
)

type terminalAction int

const (
	findTerminal terminalAction = iota
	startTerminal
	reconnectTerminal
)

func (w *Workbench) EnsurePTYAttached(ctx context.Context, taskID string) error {
	return w.connectTaskTerminal(ctx, taskID, findTerminal)
}

func (w *Workbench) StartAndAttachPTY(ctx context.Context, taskID string) error {
	return w.connectTaskTerminal(ctx, taskID, startTerminal)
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
		if action != startTerminal {
			return nil
		}
		if !hasTask {
			return fmt.Errorf("请先选择协作任务")
		}
		req, err := w.leadTerminalRequest(snap)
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

func (w *Workbench) leadTerminalRequest(snap protocol.TaskSnapshot) (protocol.CreatePTYRequest, error) {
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
	rawLead := strings.TrimSpace(task.LeadAgent)
	agent := strings.ToLower(rawLead)
	switch agent {
	case protocol.AgentCodex, "codex-acp":
		agent = protocol.AgentCodex
		if goal != "" {
			req.Args = []string{prompt}
		}
	case "antigravity", protocol.AgentAntigravity:
		agent = protocol.AgentAntigravity
		if goal != "" {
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
		return req, nil
	}
	bin, err := exec.LookPath(agent)
	if err != nil {
		return req, fmt.Errorf("未找到负责人程序 %s，请安装后重试", agent)
	}
	req.Command, err = filepath.Abs(bin)
	return req, err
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
