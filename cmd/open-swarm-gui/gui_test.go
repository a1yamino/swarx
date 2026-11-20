package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/open-swarm/internal/protocol"
	"github.com/a1yamino/open-swarm/internal/ptyhost"
)

func TestDefaultSocketPathEnvOverride(t *testing.T) {
	custom := "/tmp/custom-open-swarmd.sock"
	t.Setenv("OPEN_SWARM_SOCKET", custom)
	if got := DefaultSocketPath(); got != custom {
		t.Fatalf("DefaultSocketPath() = %q, want %q", got, custom)
	}

	t.Setenv("OPEN_SWARM_SOCKET", "")
	got := DefaultSocketPath()
	if !strings.HasSuffix(got, filepath.Join(".local", "state", "open-swarm", "open-swarmd.sock")) {
		t.Fatalf("unexpected default socket path: %q", got)
	}
}

func TestBuildAppBundle(t *testing.T) {
	if err := terminal.Load(); err != nil {
		t.Fatalf("terminal.Load failed: %v", err)
	}
	libPath, err := terminal.LibraryPath()
	if err != nil {
		t.Fatalf("terminal.LibraryPath failed: %v", err)
	}

	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "open-swarm-gui-bin")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}

	outDir := filepath.Join(tmp, "OpenSwarm")
	appDir, err := BuildAppBundle(BundleOptions{
		OutputDir:      outDir,
		BinaryPath:     fakeBin,
		GhosttyLibPath: libPath,
		BundleID:       "io.openswarm.test.workbench",
		AppName:        "Open Swarm Test",
		Version:        "0.2.0",
	})
	if err != nil {
		t.Fatalf("BuildAppBundle failed: %v", err)
	}
	if !strings.HasSuffix(appDir, ".app") {
		t.Fatalf("expected .app suffix, got %q", appDir)
	}

	plistBytes, err := os.ReadFile(filepath.Join(appDir, "Contents", "Info.plist"))
	if err != nil {
		t.Fatalf("read Info.plist: %v", err)
	}
	plist := string(plistBytes)
	for _, want := range []string{
		"<key>CFBundleIdentifier</key>",
		"<string>io.openswarm.test.workbench</string>",
		"<key>CFBundleExecutable</key>",
		"<string>open-swarm-gui</string>",
		"<key>LSMinimumSystemVersion</key>",
		"<string>13.0</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("Info.plist missing %q", want)
		}
	}

	execInfo, err := os.Stat(filepath.Join(appDir, "Contents", "MacOS", "open-swarm-gui"))
	if err != nil {
		t.Fatalf("stat bundled executable: %v", err)
	}
	if execInfo.Mode()&0o111 == 0 {
		t.Fatalf("bundled executable mode %v is not executable", execInfo.Mode())
	}

	libInfo, err := os.Stat(filepath.Join(appDir, "Contents", "Resources", "libghostty-vt.dylib"))
	if err != nil {
		t.Fatalf("stat bundled libghostty-vt.dylib: %v", err)
	}
	if libInfo.Size() == 0 {
		t.Fatal("bundled libghostty-vt.dylib is empty")
	}
}

// testDaemonServer is a real Unix-socket HTTP + SSE + live ptyhost server
// exercising the exact internal/protocol wire contract.
type testDaemonServer struct {
	sockPath string
	ptyMgr   *ptyhost.Manager
	srv      *http.Server
	ln       net.Listener

	mu         sync.Mutex
	tasks      []protocol.Task
	snapshots  map[string]protocol.TaskSnapshot
	boards     map[string][]protocol.BoardPost
	inboxes    map[string]protocol.InboxResponse
	diffs      map[string][]protocol.BranchDiff
	profiles   []protocol.ProfileView
	sseClients map[chan protocol.StreamEvent]struct{}

	stoppedWorkers  []string
	retriedWorkers  []string
	switchedWorkers map[string]string
	approvedPerms   map[string]protocol.ApprovePermissionRequest
	modeHistory     []protocol.ApprovalMode
	replies         []protocol.ReplyRequest
	merges          []protocol.MergeRequest
}

func startTestDaemonServer(t *testing.T) *testDaemonServer {
	t.Helper()
	sockDir, err := os.MkdirTemp("/tmp", "osw-gui-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "d.sock")

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}

	now := time.Now().UTC()
	wsDir := t.TempDir()
	task1 := protocol.Task{
		ID:               "task_csv",
		WorkspaceID:      "ws_1",
		Title:            "修复 CSV 导出",
		Goal:             "修复空订单额外空行与 RFC 4180 转义 Bug",
		LeadAgent:        protocol.AgentAntigravity,
		LeadProfile:      "self",
		LeadApprovalMode: protocol.ApprovalManual,
		AllowLeadMerge:   false,
		Status:           protocol.TaskWaitingConfirmation,
		ReworkLimit:      3,
		CreatedAt:        now,
		UpdatedAt:        now,
	}
	task2 := protocol.Task{
		ID:               "task_bench",
		WorkspaceID:      "ws_1",
		Title:            "性能基准回归",
		Goal:             "核查导出耗时与内存分配",
		LeadAgent:        protocol.AgentAntigravity,
		LeadProfile:      "self",
		LeadApprovalMode: protocol.ApprovalLeadDelegated,
		AllowLeadMerge:   true,
		Status:           protocol.TaskActive,
		ReworkLimit:      3,
		CreatedAt:        now,
		UpdatedAt:        now,
	}

	d := &testDaemonServer{
		sockPath: sockPath,
		ptyMgr:   ptyhost.NewManager(),
		ln:       ln,
		tasks:    []protocol.Task{task1, task2},
		snapshots: map[string]protocol.TaskSnapshot{
			"task_csv": {
				Task:      task1,
				Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir, CreatedAt: now},
				Workers: []protocol.Worker{
					{
						ID:          "w_fixer",
						TaskID:      "task_csv",
						Name:        "fixer",
						Role:        protocol.RoleFixer,
						ProfileID:   "self",
						Driver:      "agy",
						BranchName:  "swarm/task_csv/fixer",
						BaseSHA:     "1111111aaaaaaa",
						HeadSHA:     "9f1c2ab0000001",
						Status:      protocol.WorkerRunning,
						ReworkCount: 1,
						UpdatedAt:   now,
					},
					{
						ID:        "w_verifier",
						TaskID:    "task_csv",
						Name:      "verifier",
						Role:      protocol.RoleVerifier,
						ProfileID: "codex-verify",
						Driver:    "codex",
						Status:    protocol.WorkerIdle,
						UpdatedAt: now,
					},
				},
				PendingPermissions: []protocol.PermissionRequest{
					{
						ID:            "perm_1",
						TaskID:        "task_csv",
						WorkerID:      "w_fixer",
						ToolName:      "bash",
						CommandOrPath: "go test ./...",
						MatchedRule:   "ask_external_cmd",
						Decision:      protocol.DecisionPending,
						Reason:        "确认执行外部命令",
						CreatedAt:     now,
					},
					{
						ID:            "perm_2",
						TaskID:        "task_csv",
						WorkerID:      "w_fixer",
						ToolName:      "bash",
						CommandOrPath: "git push origin main",
						MatchedRule:   "non_delegable_git_push",
						Decision:      protocol.DecisionPending,
						NonDelegable:  true,
						Reason:        "禁止自动推送远端",
						CreatedAt:     now,
					},
				},
				LatestBoardSeq: 2,
			},
			"task_bench": {
				Task:      task2,
				Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir, CreatedAt: now},
				Workers:   []protocol.Worker{},
			},
		},
		boards: map[string][]protocol.BoardPost{
			"task_csv": {
				{
					ID:         "post_1",
					TaskID:     "task_csv",
					Seq:        1,
					AuthorID:   protocol.MemberLead,
					Kind:       protocol.PostBrief,
					Recipients: []string{"fixer"},
					Body:       "请修复空订单空行和 CSV 引号转义。",
					CreatedAt:  now,
				},
				{
					ID:         "post_2",
					TaskID:     "task_csv",
					Seq:        2,
					AuthorID:   "fixer",
					Kind:       protocol.PostSubmitVerify,
					Recipients: []string{"verifier"},
					RefSHA:     "9f1c2ab0000001",
					Body:       "已提交修复分支，请复验。",
					CreatedAt:  now,
				},
			},
		},
		inboxes: map[string]protocol.InboxResponse{
			"task_csv": {
				TaskID:   "task_csv",
				MemberID: protocol.MemberLead,
				UnreadPosts: []protocol.BoardPost{
					{
						ID:         "post_clarify_1",
						TaskID:     "task_csv",
						Seq:        3,
						AuthorID:   "fixer",
						Kind:       protocol.PostClarification,
						Recipients: []string{protocol.MemberLead},
						Body:       "金额列是否保留两位小数？",
						CreatedAt:  now,
					},
				},
				WaitingMerge: []protocol.MergeConflictInfo{
					{
						WorkerID:   "w_fixer",
						WorkerName: "fixer",
						BranchName: "swarm/task_csv/fixer",
						BaseSHA:    "1111111aaaaaaa",
						HeadSHA:    "9f1c2ab0000001",
						Reason:     "unauthorized",
						Message:    "验证通过，等待用户授权合入主分支。",
					},
				},
			},
		},
		diffs: map[string][]protocol.BranchDiff{
			"task_csv": {
				{
					WorkerID:     "w_fixer",
					WorkerName:   "fixer",
					BranchName:   "swarm/task_csv/fixer",
					BaseSHA:      "1111111aaaaaaa",
					HeadSHA:      "9f1c2ab0000001",
					ChangedFiles: []string{"exporter.go"},
					Stat:         " exporter.go | 6 ++++--",
					Patch:        "--- a/exporter.go\n+++ b/exporter.go\n@@ -10,2 +10,4 @@\n+if len(orders) == 0 { return header }\n",
				},
			},
		},
		profiles: []protocol.ProfileView{
			{ID: "self", Agent: protocol.AgentAntigravity, Available: true},
			{ID: "codex-verify", Agent: protocol.AgentCodex, Available: true},
		},
		sseClients:      make(map[chan protocol.StreamEvent]struct{}),
		switchedWorkers: make(map[string]string),
		approvedPerms:   make(map[string]protocol.ApprovePermissionRequest),
	}

	d.srv = &http.Server{Handler: http.HandlerFunc(d.serveHTTP)}
	go func() { _ = d.srv.Serve(ln) }()
	t.Cleanup(func() {
		d.ptyMgr.Shutdown()
		_ = d.srv.Close()
		_ = ln.Close()
	})
	return d
}

func (d *testDaemonServer) broadcastSSE(ev protocol.StreamEvent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	for ch := range d.sseClients {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (d *testDaemonServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == protocol.PathHealth:
		writeTestJSON(w, http.StatusOK, protocol.HealthResponse{
			Status:     "ok",
			PID:        os.Getpid(),
			StartedAt:  time.Now().UTC(),
			SocketPath: d.sockPath,
		})
	case path == protocol.PathEvents:
		d.serveSSE(w, r)
	case path == protocol.PathProfiles:
		d.mu.Lock()
		profs := append([]protocol.ProfileView(nil), d.profiles...)
		d.mu.Unlock()
		writeTestJSON(w, http.StatusOK, protocol.ListProfilesResponse{Profiles: profs})
	case path == protocol.PathPTYSessions || strings.HasPrefix(path, protocol.PathPTYSessions+"/"):
		d.ptyMgr.ServeHTTP(w, r)
	case path == protocol.PathTasks:
		d.mu.Lock()
		tasks := append([]protocol.Task(nil), d.tasks...)
		d.mu.Unlock()
		writeTestJSON(w, http.StatusOK, protocol.ListTasksResponse{Tasks: tasks})
	case strings.HasPrefix(path, protocol.PathTasks+"/"):
		d.serveTaskSubroute(w, r, strings.TrimPrefix(path, protocol.PathTasks+"/"))
	default:
		http.NotFound(w, r)
	}
}

func (d *testDaemonServer) serveSSE(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "no flusher", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()

	ch := make(chan protocol.StreamEvent, 32)
	d.mu.Lock()
	d.sseClients[ch] = struct{}{}
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.sseClients, ch)
		d.mu.Unlock()
	}()

	for {
		select {
		case <-r.Context().Done():
			return
		case ev := <-ch:
			b, _ := json.Marshal(ev)
			_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
			flusher.Flush()
		}
	}
}

func (d *testDaemonServer) serveTaskSubroute(w http.ResponseWriter, r *http.Request, rest string) {
	parts := strings.Split(rest, "/")
	taskID := parts[0]

	d.mu.Lock()
	defer d.mu.Unlock()

	if len(parts) == 1 && r.Method == http.MethodGet {
		snap, ok := d.snapshots[taskID]
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeTestJSON(w, http.StatusOK, snap)
		return
	}

	if len(parts) == 2 {
		switch parts[1] {
		case "board":
			writeTestJSON(w, http.StatusOK, protocol.ListBoardResponse{
				TaskID: taskID,
				Posts:  d.boards[taskID],
			})
			return
		case "inbox":
			writeTestJSON(w, http.StatusOK, d.inboxes[taskID])
			return
		case "diff":
			writeTestJSON(w, http.StatusOK, protocol.DiffResponse{
				TaskID: taskID,
				Diffs:  d.diffs[taskID],
			})
			return
		case "approval-mode":
			var req protocol.SetApprovalModeRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			snap := d.snapshots[taskID]
			snap.Task.LeadApprovalMode = req.Mode
			d.snapshots[taskID] = snap
			d.modeHistory = append(d.modeHistory, req.Mode)
			writeTestJSON(w, http.StatusOK, protocol.SetApprovalModeResponse{Task: snap.Task})
			return
		case "reply":
			var req protocol.ReplyRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			d.replies = append(d.replies, req)
			inbox := d.inboxes[taskID]
			inbox.UnreadPosts = nil
			d.inboxes[taskID] = inbox
			post := protocol.BoardPost{
				ID:       "post_reply_1",
				TaskID:   taskID,
				Seq:      4,
				AuthorID: req.AuthorID,
				Kind:     protocol.PostReply,
				Body:     req.Body,
			}
			d.boards[taskID] = append(d.boards[taskID], post)
			writeTestJSON(w, http.StatusOK, protocol.PostMessageResponse{Post: post})
			return
		case "merge":
			var req protocol.MergeRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			d.merges = append(d.merges, req)
			inbox := d.inboxes[taskID]
			inbox.WaitingMerge = nil
			d.inboxes[taskID] = inbox
			snap := d.snapshots[taskID]
			snap.Task.Status = protocol.TaskActive
			d.snapshots[taskID] = snap
			writeTestJSON(w, http.StatusOK, protocol.MergeResponse{
				Merged:     true,
				TaskStatus: protocol.TaskActive,
				BranchName: "swarm/task_csv/fixer",
				MergedSHA:  "9f1c2ab0000001",
			})
			return
		}
	}

	if len(parts) == 4 && parts[1] == "workers" {
		wid, action := parts[2], parts[3]
		snap := d.snapshots[taskID]
		for i := range snap.Workers {
			if snap.Workers[i].ID != wid {
				continue
			}
			switch action {
			case "stop":
				d.stoppedWorkers = append(d.stoppedWorkers, wid)
				snap.Workers[i].Status = protocol.WorkerStopped
				d.snapshots[taskID] = snap
				writeTestJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: snap.Workers[i]})
				return
			case "retry":
				d.retriedWorkers = append(d.retriedWorkers, wid)
				snap.Workers[i].Status = protocol.WorkerRunning
				d.snapshots[taskID] = snap
				writeTestJSON(w, http.StatusOK, protocol.WorkerActionResponse{Worker: snap.Workers[i], Resumed: true})
				return
			case "switch-profile":
				var req protocol.SwitchProfileRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				d.switchedWorkers[wid] = req.ProfileID
				snap.Workers[i].ProfileID = req.ProfileID
				snap.Workers[i].Status = protocol.WorkerRunning
				d.snapshots[taskID] = snap
				writeTestJSON(w, http.StatusOK, protocol.WorkerActionResponse{
					Worker:  snap.Workers[i],
					Resumed: true,
					Handoff: "context_injection",
				})
				return
			}
		}
	}

	if len(parts) == 4 && parts[1] == "permissions" && parts[3] == "approve" {
		pid := parts[2]
		var req protocol.ApprovePermissionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		d.approvedPerms[pid] = req
		snap := d.snapshots[taskID]
		var resolved protocol.PermissionRequest
		remaining := snap.PendingPermissions[:0]
		for _, p := range snap.PendingPermissions {
			if p.ID == pid {
				p.Decision = req.Decision
				p.DecidedBy = req.DecidedBy
				resolved = p
			} else {
				remaining = append(remaining, p)
			}
		}
		snap.PendingPermissions = remaining
		d.snapshots[taskID] = snap
		writeTestJSON(w, http.StatusOK, protocol.ApprovePermissionResponse{Permission: resolved})
		return
	}

	http.NotFound(w, r)
}

func writeTestJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func waitUI(t *testing.T, tt *ui.Tester, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s (visible texts: %q)", desc, tt.Texts())
		}
		time.Sleep(15 * time.Millisecond)
		tt.Frame()
	}
}

func TestWorkbenchEndToEndUIAndPTYFlow(t *testing.T) {
	daemon := startTestDaemonServer(t)

	// Start a persistent foreground PTY hosted inside the daemon's ptyhost.Manager.
	hostedPTY, err := daemon.ptyMgr.Start(ptyhost.StartOptions{
		ID:          "pty_task_csv",
		WorkspaceID: "ws_1",
		TaskID:      "task_csv",
		Command:     "/bin/sh",
		Env:         map[string]string{"PS1": "GUI$ ", "ENV": ""},
		Cols:        80,
		Rows:        24,
	})
	if err != nil {
		t.Fatalf("start hosted PTY: %v", err)
	}

	client := NewDaemonClient(daemon.sockPath)
	wb := NewWorkbench(client, t.TempDir(), "/bin/sh")

	var (
		notifyMu sync.Mutex
		notified []string
	)
	wb.SetCallbacks(nil, func(id, title, subtitle, body string) {
		notifyMu.Lock()
		notified = append(notified, id+":"+title+":"+body)
		notifyMu.Unlock()
	})
	wb.SetRuntimeInfo("/tmp/libghostty-vt.dylib", false)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	defer wb.DetachPTY()

	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll failed: %v", err)
	}

	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		wb.RunEventLoop(ctx)
	}()

	tt := ui.NewTester(wb.View, 1280, 760)

	// 1. Verify initial multi-task tabs, daemon badge, and attached Ghostty terminal prompt.
	waitUI(t, tt, "initial task tabs & terminal prompt", func() bool {
		return tt.HasText("修复 CSV 导出") &&
			tt.HasText("性能基准回归") &&
			tt.HasText("open-swarmd 已连接") &&
			wb.uiTerm != nil &&
			strings.Contains(wb.uiTerm.Text(), "GUI$")
	})

	// 2. Type UTF-8 Chinese command into the embedded Ghostty terminal via ui.NewTester.
	tt.Type(`printf '工作台内嵌终端_OK\n'`)
	tt.Key(0, ui.KeyEnter)
	waitUI(t, tt, "chinese command output in embedded Ghostty", func() bool {
		return wb.uiTerm != nil && strings.Contains(wb.uiTerm.Text(), "工作台内嵌终端_OK")
	})

	// 3. Resize window -> ResizePixels must propagate to daemon hosted PTY.
	origCols, origRows := hostedPTY.Size()
	tt.SetSize(1480, 860)
	waitUI(t, tt, "hosted PTY resize via ResizeByConn/ResizePixels", func() bool {
		c, r := hostedPTY.Size()
		return c != origCols || r != origRows
	})

	// 4. ClearScreen button forwards clear to server VT and clears old text.
	if err := tt.Click("清屏"); err != nil {
		t.Fatalf("click 清屏: %v", err)
	}
	waitUI(t, tt, "terminal cleared via daemon ClearScreen", func() bool {
		return wb.uiTerm != nil && !strings.Contains(wb.uiTerm.Text(), "工作台内嵌终端_OK")
	})

	// 5. Close window (DetachPTY) keeps daemon PTY alive; reopen reattaches seamlessly.
	wb.DetachPTY()
	tt.Frame()
	if !hostedPTY.IsAlive() {
		t.Fatal("DetachPTY killed daemon-hosted PTY process")
	}
	if err := wb.EnsurePTYAttached(ctx, "task_csv"); err != nil {
		t.Fatalf("reattach failed: %v", err)
	}
	waitUI(t, tt, "reattached terminal prompt", func() bool {
		return wb.uiTerm != nil && strings.Contains(wb.uiTerm.Text(), "GUI$")
	})

	// 6. Test live SSE worker activity stream & Stop / Retry / Switch-Profile-Resume actions.
	actPayload, _ := json.Marshal(protocol.WorkerActivityEvent{
		TaskID:     "task_csv",
		WorkerID:   "w_fixer",
		WorkerName: "fixer",
		Kind:       "tool_call",
		ToolName:   "go_test",
		Text:       "正在运行单元测试验证空行修复",
		Timestamp:  time.Now().UTC(),
	})
	waitUI(t, tt, "SSE subscriber connected", func() bool {
		daemon.mu.Lock()
		n := len(daemon.sseClients)
		daemon.mu.Unlock()
		return n > 0
	})
	daemon.broadcastSSE(protocol.StreamEvent{
		Type:      protocol.StreamWorkerActivity,
		TaskID:    "task_csv",
		Timestamp: time.Now().UTC(),
		Payload:   actPayload,
	})
	waitUI(t, tt, "SSE worker activity rendered", func() bool {
		return tt.HasText("正在运行单元测试验证空行修复")
	})

	if err := tt.Click("停止 fixer"); err != nil {
		t.Fatalf("click stop fixer: %v", err)
	}
	waitUI(t, tt, "stop worker API called", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.stoppedWorkers) == 1 && daemon.stoppedWorkers[0] == "w_fixer"
	})

	if err := tt.Click("重试 fixer"); err != nil {
		t.Fatalf("click retry fixer: %v", err)
	}
	waitUI(t, tt, "retry worker API called", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.retriedWorkers) == 1 && daemon.retriedWorkers[0] == "w_fixer"
	})

	if err := tt.Click("换预设续跑 fixer"); err != nil {
		t.Fatalf("click switch-profile fixer: %v", err)
	}
	waitUI(t, tt, "switch-profile API called", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return daemon.switchedWorkers["w_fixer"] == "codex-verify"
	})

	// 7. Message board timeline tab.
	if err := tt.Click("消息板"); err != nil {
		t.Fatalf("click 消息板 tab: %v", err)
	}
	waitUI(t, tt, "board posts visible", func() bool {
		return tt.HasText("请修复空订单空行和 CSV 引号转义。") && tt.HasText("已提交修复分支，请复验。")
	})

	// 8. Diff preview tab rendered via ui/markdown.
	if err := tt.Click("Diff"); err != nil {
		t.Fatalf("click Diff tab: %v", err)
	}
	waitUI(t, tt, "markdown diff preview visible", func() bool {
		return tt.HasText("Worktree 分支与 Diff 预览") && tt.HasText("Copy")
	})

	// 9. Permissions tab: Allow once, Reject, and always_allow switch.
	if err := tt.Click("审批(2)"); err != nil {
		t.Fatalf("click 审批 tab: %v", err)
	}
	waitUI(t, tt, "permission cards rendered", func() bool {
		return tt.HasText("go test ./...") && tt.HasText("git push origin main")
	})

	if err := tt.Click("允许一次 perm_1"); err != nil {
		t.Fatalf("click allow perm_1: %v", err)
	}
	waitUI(t, tt, "perm_1 allowed by user and dismissed", func() bool {
		daemon.mu.Lock()
		req, ok := daemon.approvedPerms["perm_1"]
		daemon.mu.Unlock()
		return ok && req.Decision == protocol.DecisionAllow && req.DecidedBy == protocol.DecidedByUser && !tt.HasText("go test ./...")
	})

	if err := tt.Click("拒绝 perm_2"); err != nil {
		t.Fatalf("click deny perm_2: %v", err)
	}
	waitUI(t, tt, "perm_2 denied by user and dismissed", func() bool {
		daemon.mu.Lock()
		req, ok := daemon.approvedPerms["perm_2"]
		daemon.mu.Unlock()
		return ok && req.Decision == protocol.DecisionDeny && req.DecidedBy == protocol.DecidedByUser && !tt.HasText("git push origin main")
	})

	if err := tt.Click("开启本任务持续同意"); err != nil {
		t.Fatalf("toggle always_allow on: %v", err)
	}
	waitUI(t, tt, "approval mode switched to always_allow", func() bool {
		daemon.mu.Lock()
		n := len(daemon.modeHistory)
		var last protocol.ApprovalMode
		if n > 0 {
			last = daemon.modeHistory[n-1]
		}
		daemon.mu.Unlock()
		return n >= 1 && last == protocol.ApprovalAlwaysAllow && tt.HasText("当前模式: always_allow")
	})

	if err := tt.Click("开启本任务持续同意"); err != nil {
		t.Fatalf("toggle always_allow off: %v", err)
	}
	waitUI(t, tt, "approval mode restored to manual", func() bool {
		daemon.mu.Lock()
		n := len(daemon.modeHistory)
		var last protocol.ApprovalMode
		if n > 0 {
			last = daemon.modeHistory[n-1]
		}
		daemon.mu.Unlock()
		return n >= 2 && last == protocol.ApprovalManual && tt.HasText("当前模式: manual")
	})

	// 10. Inbox tab: clarification reply & authorized branch merge.
	if err := tt.Click("收件箱(2)"); err != nil {
		t.Fatalf("click 收件箱 tab: %v", err)
	}
	waitUI(t, tt, "inbox clarification & waiting merge visible", func() bool {
		return tt.HasText("金额列是否保留两位小数？") && tt.HasText("swarm/task_csv/fixer")
	})

	if err := tt.Click("回复 fixer"); err != nil {
		t.Fatalf("focus clarification input: %v", err)
	}
	tt.Type("保留两位小数即可")
	if err := tt.Click("发送答复 post_clarify_1"); err != nil {
		t.Fatalf("click send reply: %v", err)
	}
	waitUI(t, tt, "clarification reply submitted and dismissed", func() bool {
		daemon.mu.Lock()
		ok := len(daemon.replies) == 1 && daemon.replies[0].Body == "保留两位小数即可" && daemon.replies[0].AuthorID == protocol.MemberUser
		daemon.mu.Unlock()
		return ok && !tt.HasText("金额列是否保留两位小数？")
	})

	if err := tt.Click("授权并合入 swarm/task_csv/fixer"); err != nil {
		t.Fatalf("click authorized merge: %v", err)
	}
	waitUI(t, tt, "authorized merge submitted", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.merges) == 1 &&
			daemon.merges[0].Actor == protocol.MemberUser &&
			daemon.merges[0].ExpectedSHA == "9f1c2ab0000001" &&
			daemon.merges[0].AllowLeadFlag != nil && *daemon.merges[0].AllowLeadFlag
	})

	// 11. SSE WaitEvent triggers desktop notification callback.
	waitPayload, _ := json.Marshal(protocol.WaitEvent{
		Type:       protocol.EventReworkEscalated,
		TaskID:     "task_csv",
		WorkerName: "fixer",
		Summary:    "连续 3 轮验证失败，已升级负责人",
		Timestamp:  time.Now().UTC(),
	})
	daemon.broadcastSSE(protocol.StreamEvent{
		Type:      protocol.StreamWaitEvent,
		TaskID:    "task_csv",
		Timestamp: time.Now().UTC(),
		Payload:   waitPayload,
	})
	waitUI(t, tt, "desktop notification callback fired", func() bool {
		notifyMu.Lock()
		defer notifyMu.Unlock()
		for _, n := range notified {
			if strings.Contains(n, "返工熔断升级") && strings.Contains(n, "连续 3 轮验证失败") {
				return true
			}
		}
		return false
	})

	// 12. Switch to second task tab in top bar.
	if err := tt.Click("性能基准回归"); err != nil {
		t.Fatalf("click second task tab: %v", err)
	}
	waitUI(t, tt, "switched active task to task_bench", func() bool {
		wb.mu.Lock()
		defer wb.mu.Unlock()
		return wb.store.activeTaskID == "task_bench"
	})

	cancel()
	<-sseDone
}
