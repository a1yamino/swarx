package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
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

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
)

func TestDefaultSocketPathEnvOverride(t *testing.T) {
	custom := "/tmp/custom-swarxd.sock"
	t.Setenv("SWARX_SOCKET", custom)
	if got := client.DefaultSocketPath(); got != custom {
		t.Fatalf("client.DefaultSocketPath() = %q, want %q", got, custom)
	}

	t.Setenv("SWARX_SOCKET", "")
	got := client.DefaultSocketPath()
	if !strings.HasSuffix(got, filepath.Join(".local", "state", "swarx", "swarxd.sock")) {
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
	fakeBin := filepath.Join(tmp, "swarx-gui-bin")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}

	outDir := filepath.Join(tmp, "Swarx")
	appDir, err := BuildAppBundle(BundleOptions{
		OutputDir:      outDir,
		BinaryPath:     fakeBin,
		GhosttyLibPath: libPath,
		BundleID:       "io.swarx.test.workbench",
		AppName:        "Swarx Test",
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
		"<string>io.swarx.test.workbench</string>",
		"<key>CFBundleExecutable</key>",
		"<string>swarx-gui</string>",
		"<key>CFBundleIconFile</key>",
		"<string>AppIcon.icns</string>",
		"<key>LSMinimumSystemVersion</key>",
		"<string>13.0</string>",
	} {
		if !strings.Contains(plist, want) {
			t.Errorf("Info.plist missing %q", want)
		}
	}
	if strings.Contains(plist, "<key>LSUIElement</key>") {
		t.Error("workbench bundle must appear in the Dock")
	}

	execInfo, err := os.Stat(filepath.Join(appDir, "Contents", "MacOS", "swarx-gui"))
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

	iconBytes, err := os.ReadFile(filepath.Join(appDir, "Contents", "Resources", "AppIcon.icns"))
	if err != nil {
		t.Fatalf("read bundled AppIcon.icns: %v", err)
	}
	if !bytes.HasPrefix(iconBytes, []byte("icns")) {
		t.Fatalf("bundled AppIcon.icns missing icns header: %x", iconBytes[:min(4, len(iconBytes))])
	}
	if !bytes.Equal(iconBytes, embeddedAppIconICNS) {
		t.Fatalf("bundled AppIcon.icns bytes (%d) do not match embedded icon (%d)", len(iconBytes), len(embeddedAppIconICNS))
	}

	trayContents := filepath.Join(appDir, "Contents", "Helpers", "Swarx Tray.app", "Contents")
	trayPlist, err := os.ReadFile(filepath.Join(trayContents, "Info.plist"))
	if err != nil {
		t.Fatalf("read tray Info.plist: %v", err)
	}
	for _, want := range []string{
		"<key>CFBundleDisplayName</key>\n\t<string>Swarx Tray</string>",
		"<key>CFBundleName</key>\n\t<string>Swarx Tray</string>",
		"<key>CFBundleIdentifier</key>\n\t<string>io.swarx.test.workbench.tray</string>",
		"<key>CFBundleExecutable</key>\n\t<string>swarx-gui</string>",
		"<key>CFBundleIconFile</key>\n\t<string>AppIcon.icns</string>",
		"<key>LSUIElement</key>\n\t<true/>",
	} {
		if !strings.Contains(string(trayPlist), want) {
			t.Errorf("tray Info.plist missing %q", want)
		}
	}
	trayIconBytes, err := os.ReadFile(filepath.Join(trayContents, "Resources", "AppIcon.icns"))
	if err != nil {
		t.Fatalf("read tray bundled AppIcon.icns: %v", err)
	}
	if !bytes.Equal(trayIconBytes, embeddedAppIconICNS) {
		t.Fatalf("tray bundled AppIcon.icns bytes (%d) do not match embedded icon (%d)", len(trayIconBytes), len(embeddedAppIconICNS))
	}
	trayExec := filepath.Join(trayContents, "MacOS", "swarx-gui")
	trayExecInfo, err := os.Stat(trayExec)
	if err != nil {
		t.Fatalf("stat tray executable: %v", err)
	}
	if trayExecInfo.Mode()&0o111 == 0 {
		t.Errorf("tray executable mode %v is not executable", trayExecInfo.Mode())
	}
	trayBytes, err := os.ReadFile(trayExec)
	if err != nil {
		t.Fatalf("read tray executable: %v", err)
	}
	if string(trayBytes) != "#!/bin/sh\necho ok\n" {
		t.Error("tray executable does not match the supplied GUI binary")
	}
}

func TestBuildAppBundleCustomIconPath(t *testing.T) {
	if err := terminal.Load(); err != nil {
		t.Fatalf("terminal.Load failed: %v", err)
	}
	libPath, err := terminal.LibraryPath()
	if err != nil {
		t.Fatalf("terminal.LibraryPath failed: %v", err)
	}

	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "swarx-gui-bin")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\necho ok\n"), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}

	customIcon := filepath.Join(tmp, "CustomSwarx.icns")
	customContent := []byte("icns\x00\x00\x00\x08")
	if err := os.WriteFile(customIcon, customContent, 0o644); err != nil {
		t.Fatalf("write custom icon: %v", err)
	}

	appDir, err := BuildAppBundle(BundleOptions{
		OutputDir:      filepath.Join(tmp, "Custom"),
		BinaryPath:     fakeBin,
		GhosttyLibPath: libPath,
		IconPath:       customIcon,
	})
	if err != nil {
		t.Fatalf("BuildAppBundle with custom icon failed: %v", err)
	}

	plistBytes, err := os.ReadFile(filepath.Join(appDir, "Contents", "Info.plist"))
	if err != nil {
		t.Fatalf("read Info.plist: %v", err)
	}
	if !strings.Contains(string(plistBytes), "<string>CustomSwarx.icns</string>") {
		t.Fatalf("Info.plist did not reference custom icon: %s", string(plistBytes))
	}
	gotIcon, err := os.ReadFile(filepath.Join(appDir, "Contents", "Resources", "CustomSwarx.icns"))
	if err != nil {
		t.Fatalf("read bundled custom icon: %v", err)
	}
	if !bytes.Equal(gotIcon, customContent) {
		t.Fatalf("bundled custom icon mismatch: got %x want %x", gotIcon, customContent)
	}
	trayCustomPlist, err := os.ReadFile(filepath.Join(appDir, "Contents", "Helpers", "Swarx Tray.app", "Contents", "Info.plist"))
	if err != nil {
		t.Fatalf("read tray custom Info.plist: %v", err)
	}
	if !strings.Contains(string(trayCustomPlist), "<string>CustomSwarx.icns</string>") {
		t.Fatalf("tray Info.plist did not reference custom icon: %s", string(trayCustomPlist))
	}
	trayCustomIcon, err := os.ReadFile(filepath.Join(appDir, "Contents", "Helpers", "Swarx Tray.app", "Contents", "Resources", "CustomSwarx.icns"))
	if err != nil {
		t.Fatalf("read tray custom icon: %v", err)
	}
	if !bytes.Equal(trayCustomIcon, customContent) {
		t.Fatalf("tray bundled custom icon mismatch: got %x want %x", trayCustomIcon, customContent)
	}

	// Missing explicit IconPath must fail instead of silently falling back to embedded icon.
	if _, err := BuildAppBundle(BundleOptions{
		OutputDir:      filepath.Join(tmp, "MissingIcon"),
		BinaryPath:     fakeBin,
		GhosttyLibPath: libPath,
		IconPath:       filepath.Join(tmp, "does-not-exist.icns"),
	}); err == nil {
		t.Fatal("expected error when explicit IconPath does not exist, got nil")
	}
}

func TestEmbeddedAppIconGeometry(t *testing.T) {
	img, err := png.Decode(bytes.NewReader(embeddedAppIconPNG))
	if err != nil {
		t.Fatalf("decode embedded AppIcon.png: %v", err)
	}
	b := img.Bounds()
	w, h := b.Dx(), b.Dy()
	if w != h || w < 256 {
		t.Fatalf("unexpected embedded AppIcon.png dimensions: %dx%d", w, h)
	}
	for _, pt := range [][2]int{{b.Min.X, b.Min.Y}, {b.Max.X - 1, b.Min.Y}, {b.Min.X, b.Max.Y - 1}, {b.Max.X - 1, b.Max.Y - 1}} {
		_, _, _, a := img.At(pt[0], pt[1]).RGBA()
		if a != 0 {
			t.Fatalf("expected transparent corner at (%d,%d), got alpha=%d", pt[0], pt[1], a>>8)
		}
	}

	minX, minY, maxX, maxY := b.Max.X, b.Max.Y, b.Min.X, b.Min.Y
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a>>8 >= 128 {
				if x < minX {
					minX = x
				}
				if y < minY {
					minY = y
				}
				if x+1 > maxX {
					maxX = x + 1
				}
				if y+1 > maxY {
					maxY = y + 1
				}
			}
		}
	}
	contentW, contentH := maxX-minX, maxY-minY
	diff := contentW - contentH
	if diff < 0 {
		diff = -diff
	}
	if diff > 2 {
		t.Fatalf("icon opaque bounds must be square to avoid OS container framing, got %dx%d", contentW, contentH)
	}
	fillRatio := float64(contentW) / float64(w)
	if fillRatio < 0.79 || fillRatio > 0.83 {
		t.Fatalf("icon opaque fill ratio %.4f outside macOS HIG squircle grid [0.79, 0.83] (bbox %d..%d x %d..%d in %dx%d)",
			fillRatio, minX, maxX, minY, maxY, w, h)
	}
}

func TestRenderTrayTemplatePNG(t *testing.T) {
	data := renderTrayTemplatePNG()
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode tray template PNG: %v", err)
	}
	b := img.Bounds()
	if b.Dx() != 36 || b.Dy() != 36 {
		t.Fatalf("expected 36x36 (@2x 18pt) tray template PNG, got %dx%d", b.Dx(), b.Dy())
	}
	for _, pt := range [][2]int{{0, 0}, {35, 0}, {0, 35}, {35, 35}} {
		_, _, _, a := img.At(pt[0], pt[1]).RGBA()
		if a != 0 {
			t.Fatalf("expected transparent corner at (%d,%d), got alpha=%d", pt[0], pt[1], a>>8)
		}
	}
	var ink int
	for y := b.Min.Y; y < b.Max.Y; y++ {
		for x := b.Min.X; x < b.Max.X; x++ {
			_, _, _, a := img.At(x, y).RGBA()
			if a>>8 >= 128 {
				ink++
			}
		}
	}
	if ink < 80 || ink > 600 {
		t.Fatalf("unexpected tray template ink pixel count %d in 36x36 icon", ink)
	}
}

// testDaemonServer is a real Unix-socket HTTP + SSE + live ptyhost server
// exercising the exact internal/protocol wire contract.
type testDaemonServer struct {
	sockPath string
	ptyMgr   *ptyhost.Manager
	srv      *http.Server
	ln       net.Listener

	mu              sync.Mutex
	tasks           []protocol.Task
	agentTabs       []protocol.AgentTab
	snapshots       map[string]protocol.TaskSnapshot
	boards          map[string][]protocol.BoardPost
	inboxes         map[string]protocol.InboxResponse
	diffs           map[string][]protocol.BranchDiff
	profiles        []protocol.ProfileView
	candidates      []protocol.DetectedCLI
	sseClients      map[chan protocol.StreamEvent]chan struct{}
	sseHistory      []protocol.StreamEvent
	sseLastEventIDs []string
	healthCalls     int

	stoppedWorkers  []string
	retriedWorkers  []string
	retryPrompts    map[string][]string
	switchedWorkers map[string]string
	approvedPerms   map[string]protocol.ApprovePermissionRequest
	modeHistory     []protocol.ApprovalMode
	replies         []protocol.ReplyRequest
	boardPosts      []protocol.PostMessageRequest
	merges          []protocol.MergeRequest
	completedTasks  []string
	completionReqs  []protocol.CompleteTaskRequest
	cancelledTasks  []string
	diffWorkerIDs   []string
	failNextReply   bool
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
		candidates: []protocol.DetectedCLI{
			{Agent: protocol.AgentAntigravity, Binary: "agy", Installed: true},
			{Agent: protocol.AgentCodex, Binary: "codex", Installed: true},
			{Agent: "claude", Binary: "claude", Installed: true},
		},
		sseClients:      make(map[chan protocol.StreamEvent]chan struct{}),
		retryPrompts:    make(map[string][]string),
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
	if ev.ID != "" {
		d.sseHistory = append(d.sseHistory, ev)
	}
	for ch := range d.sseClients {
		select {
		case ch <- ev:
		default:
		}
	}
}

func (d *testDaemonServer) appendSSEHistory(ev protocol.StreamEvent) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if ev.ID != "" {
		d.sseHistory = append(d.sseHistory, ev)
	}
}

func (d *testDaemonServer) dropSSEClients() {
	d.mu.Lock()
	defer d.mu.Unlock()
	for ch, dropCh := range d.sseClients {
		close(dropCh)
		delete(d.sseClients, ch)
	}
}

func (d *testDaemonServer) serveHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	switch {
	case path == protocol.PathHealth:
		d.mu.Lock()
		d.healthCalls++
		d.mu.Unlock()
		writeTestJSON(w, http.StatusOK, protocol.HealthResponse{
			Status:     "ok",
			PID:        os.Getpid(),
			StartedAt:  time.Now().UTC(),
			SocketPath: d.sockPath,
		})
	case path == protocol.PathEvents:
		d.serveSSE(w, r)
	case path == protocol.PathProfiles:
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req protocol.ListProfilesRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		d.mu.Lock()
		profs := append([]protocol.ProfileView(nil), d.profiles...)
		var cands []protocol.DetectedCLI
		if req.IncludeDetect {
			cands = append([]protocol.DetectedCLI(nil), d.candidates...)
		}
		d.mu.Unlock()
		writeTestJSON(w, http.StatusOK, protocol.ListProfilesResponse{Profiles: profs, Candidates: cands})
	case path == protocol.PathPTYSessions || strings.HasPrefix(path, protocol.PathPTYSessions+"/"):
		d.ptyMgr.ServeHTTP(w, r)
	case path == protocol.PathTasks:
		if r.Method == http.MethodPost {
			var req protocol.CreateTaskRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			now := time.Now().UTC()
			d.mu.Lock()
			id := fmt.Sprintf("task_created_%d", len(d.tasks)+1)
			mode := req.LeadApprovalMode
			if !mode.Valid() {
				mode = protocol.ApprovalLeadDelegated
			}
			leadProfile := strings.TrimSpace(req.LeadProfile)
			if leadProfile == "" {
				leadProfile = "self"
			}
			task := protocol.Task{
				ID:               id,
				WorkspaceID:      "ws_created",
				Title:            req.Title,
				Goal:             req.Goal,
				LeadAgent:        req.LeadAgent,
				LeadProfile:      leadProfile,
				LeadApprovalMode: mode,
				AllowLeadMerge:   req.AllowLeadMerge,
				Status:           protocol.TaskActive,
				ReworkLimit:      3,
				CreatedAt:        now,
				UpdatedAt:        now,
			}
			d.tasks = append([]protocol.Task{task}, d.tasks...)
			d.snapshots[id] = protocol.TaskSnapshot{
				Task:      task,
				Workspace: protocol.Workspace{ID: "ws_created", RootPath: req.WorkspacePath, CreatedAt: now},
			}
			d.mu.Unlock()
			writeTestJSON(w, http.StatusCreated, protocol.CreateTaskResponse{Task: task})
			return
		}
		d.mu.Lock()
		tasks := append([]protocol.Task(nil), d.tasks...)
		d.mu.Unlock()
		writeTestJSON(w, http.StatusOK, protocol.ListTasksResponse{Tasks: tasks})
	case path == protocol.PathAgentTabs || strings.HasPrefix(path, protocol.PathAgentTabs+"/"):
		d.serveAgentTabs(w, r)
	case strings.HasPrefix(path, protocol.PathTasks+"/"):
		d.serveTaskSubroute(w, r, strings.TrimPrefix(path, protocol.PathTasks+"/"))
	default:
		http.NotFound(w, r)
	}
}

func (d *testDaemonServer) serveAgentTabs(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path == protocol.PathAgentTabs {
		switch r.Method {
		case http.MethodGet:
			d.mu.Lock()
			tabs := append([]protocol.AgentTab(nil), d.agentTabs...)
			d.mu.Unlock()
			writeTestJSON(w, http.StatusOK, protocol.ListAgentTabsResponse{Tabs: tabs})
		case http.MethodPost:
			var req protocol.CreateAgentTabRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			now := time.Now().UTC()
			d.mu.Lock()
			tab := protocol.AgentTab{
				ID:                fmt.Sprintf("tab_created_%d", len(d.agentTabs)+1),
				WorkspaceID:       "ws_1",
				Title:             req.Title,
				Provider:          req.Provider,
				Cwd:               req.Cwd,
				ExternalSessionID: req.ExternalSessionID,
				ResumeArgv:        req.ResumeArgv,
				ActiveTaskID:      req.ActiveTaskID,
				CreatedAt:         now,
				UpdatedAt:         now,
			}
			d.agentTabs = append([]protocol.AgentTab{tab}, d.agentTabs...)
			d.mu.Unlock()
			writeTestJSON(w, http.StatusCreated, tab)
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
		return
	}
	sub := strings.TrimPrefix(r.URL.Path, protocol.PathAgentTabs+"/")
	id, rest, hasSlash := strings.Cut(sub, "/")
	if hasSlash && rest == "session" && r.Method == http.MethodPost {
		var req protocol.BindTabSessionRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		d.mu.Lock()
		for i := range d.agentTabs {
			if d.agentTabs[i].ID == id {
				if req.ExternalSessionID != "" && d.agentTabs[i].ExternalSessionID != "" && req.ExternalSessionID != d.agentTabs[i].ExternalSessionID {
					d.agentTabs[i].ActiveTaskID = ""
				}
				if req.Provider != "" {
					d.agentTabs[i].Provider = req.Provider
				}
				if req.ExternalSessionID != "" {
					d.agentTabs[i].ExternalSessionID = req.ExternalSessionID
				}
				tab := d.agentTabs[i]
				d.mu.Unlock()
				writeTestJSON(w, http.StatusOK, tab)
				return
			}
		}
		d.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	if !hasSlash && r.Method == http.MethodDelete {
		d.mu.Lock()
		for i := range d.agentTabs {
			if d.agentTabs[i].ID == id {
				d.agentTabs = append(d.agentTabs[:i], d.agentTabs[i+1:]...)
				d.mu.Unlock()
				writeTestJSON(w, http.StatusOK, map[string]bool{"deleted": true})
				return
			}
		}
		d.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	http.NotFound(w, r)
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

	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(r.URL.Query().Get("last_event_id"))
	}

	ch := make(chan protocol.StreamEvent, 32)
	dropCh := make(chan struct{})
	d.mu.Lock()
	d.sseLastEventIDs = append(d.sseLastEventIDs, lastEventID)
	d.sseClients[ch] = dropCh
	var replay []protocol.StreamEvent
	if lastEventID != "" {
		for idx, item := range d.sseHistory {
			if item.ID == lastEventID {
				replay = append(replay, d.sseHistory[idx+1:]...)
				break
			}
		}
	}
	d.mu.Unlock()
	defer func() {
		d.mu.Lock()
		delete(d.sseClients, ch)
		d.mu.Unlock()
	}()

	writeEvent := func(ev protocol.StreamEvent) bool {
		b, _ := json.Marshal(ev)
		if ev.ID != "" {
			if _, err := fmt.Fprintf(w, "id: %s\n", ev.ID); err != nil {
				return false
			}
		}
		if _, err := fmt.Fprintf(w, "data: %s\n\n", b); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	for _, ev := range replay {
		if !writeEvent(ev) {
			return
		}
	}

	for {
		select {
		case <-r.Context().Done():
			return
		case <-dropCh:
			return
		case ev := <-ch:
			if !writeEvent(ev) {
				return
			}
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
	if len(parts) == 1 && r.Method == http.MethodPatch {
		snap, ok := d.snapshots[taskID]
		if !ok {
			http.NotFound(w, r)
			return
		}
		var req protocol.UpdateTaskRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		title := strings.TrimSpace(req.Title)
		if title == "" {
			http.Error(w, "title required", http.StatusBadRequest)
			return
		}
		snap.Task.Title = title
		snap.Task.UpdatedAt = time.Now().UTC()
		d.snapshots[taskID] = snap
		for i := range d.tasks {
			if d.tasks[i].ID == taskID {
				d.tasks[i].Title = title
				d.tasks[i].UpdatedAt = snap.Task.UpdatedAt
			}
		}
		writeTestJSON(w, http.StatusOK, snap.Task)
		return
	}

	if len(parts) == 2 {
		switch parts[1] {
		case "board":
			if r.Method == http.MethodPost {
				var req protocol.PostMessageRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				d.boardPosts = append(d.boardPosts, req)
				posts := d.boards[taskID]
				seq := int64(len(posts) + 1)
				if seq <= 4 {
					seq = int64(len(posts) + 10)
				}
				post := protocol.BoardPost{
					ID:         fmt.Sprintf("post_user_%d", seq),
					TaskID:     taskID,
					Seq:        seq,
					AuthorID:   req.AuthorID,
					Kind:       req.Kind,
					Recipients: req.Recipients,
					RefSHA:     req.RefSHA,
					Body:       req.Body,
					CreatedAt:  time.Now().UTC(),
				}
				d.boards[taskID] = append(posts, post)
				writeTestJSON(w, http.StatusCreated, protocol.PostMessageResponse{Post: post})
				return
			}
			writeTestJSON(w, http.StatusOK, protocol.ListBoardResponse{
				TaskID: taskID,
				Posts:  d.boards[taskID],
			})
			return
		case "session-binding":
			snap, ok := d.snapshots[taskID]
			if !ok {
				http.NotFound(w, r)
				return
			}
			switch r.Method {
			case http.MethodPut:
				var req protocol.BindSessionRequest
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					http.Error(w, err.Error(), http.StatusBadRequest)
					return
				}
				b := protocol.SessionBinding{
					TaskID:            taskID,
					PTYSessionID:      req.PTYSessionID,
					Provider:          strings.TrimSpace(req.Provider),
					ExternalSessionID: strings.TrimSpace(req.ExternalSessionID),
					Cwd:               strings.TrimSpace(req.Cwd),
					ResumeArgv:        append([]string(nil), req.ResumeArgv...),
					UpdatedAt:         time.Now().UTC(),
				}
				snap.SessionBinding = &b
				d.snapshots[taskID] = snap
				writeTestJSON(w, http.StatusOK, protocol.BindSessionResponse{Binding: b})
			case http.MethodDelete:
				snap.SessionBinding = nil
				d.snapshots[taskID] = snap
				writeTestJSON(w, http.StatusOK, map[string]any{"cleared": true, "task_id": taskID})
			default:
				http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			}
			return
		case "complete":
			var req protocol.CompleteTaskRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			if taskID == "task_csv" && !req.Interrupt {
				writeTestJSON(w, http.StatusConflict, protocol.NewError(protocol.ErrConflict, "unresolved submission").
					WithDetails(map[string]any{
						"pending_submissions": []protocol.CompletionSubmit{{Seq: 2, Author: "fixer", Verifier: "verifier", Failed: true}},
					}))
				return
			}
			d.completionReqs = append(d.completionReqs, req)
			d.completedTasks = append(d.completedTasks, taskID)
			snap := d.snapshots[taskID]
			snap.Task.Status = protocol.TaskCompleted
			d.snapshots[taskID] = snap
			for i := range d.tasks {
				if d.tasks[i].ID == taskID {
					d.tasks[i].Status = protocol.TaskCompleted
				}
			}
			writeTestJSON(w, http.StatusOK, snap.Task)
			return
		case "cancel":
			d.cancelledTasks = append(d.cancelledTasks, taskID)
			snap := d.snapshots[taskID]
			snap.Task.Status = protocol.TaskCancelled
			d.snapshots[taskID] = snap
			for i := range d.tasks {
				if d.tasks[i].ID == taskID {
					d.tasks[i].Status = protocol.TaskCancelled
				}
			}
			writeTestJSON(w, http.StatusOK, snap.Task)
			return
		case "inbox":
			writeTestJSON(w, http.StatusOK, d.inboxes[taskID])
			return
		case "diff":
			if workerID := r.URL.Query().Get("worker_id"); workerID != "" {
				d.diffWorkerIDs = append(d.diffWorkerIDs, workerID)
			}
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
			if d.failNextReply {
				d.failNextReply = false
				writeTestJSON(w, http.StatusServiceUnavailable, protocol.NewError(protocol.ErrDaemonUnavailable, "fixture reply unavailable"))
				return
			}
			var req protocol.ReplyRequest
			_ = json.NewDecoder(r.Body).Decode(&req)
			d.replies = append(d.replies, req)
			inbox := d.inboxes[taskID]
			if inbox.PendingClarifications != nil {
				inbox.PendingClarifications = make([]protocol.BoardPost, 0)
			} else {
				inbox.UnreadPosts = nil
			}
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
		case "merge-authorization":
			var req struct {
				AllowLeadMerge bool `json:"allow_lead_merge"`
			}
			_ = json.NewDecoder(r.Body).Decode(&req)
			snap := d.snapshots[taskID]
			snap.Task.AllowLeadMerge = req.AllowLeadMerge
			d.snapshots[taskID] = snap
			writeTestJSON(w, http.StatusOK, snap.Task)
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
			if req.AllowLeadFlag != nil {
				snap.Task.AllowLeadMerge = *req.AllowLeadFlag
			}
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
				var req protocol.RetryWorkerRequest
				_ = json.NewDecoder(r.Body).Decode(&req)
				d.retriedWorkers = append(d.retriedWorkers, wid)
				d.retryPrompts[wid] = append(d.retryPrompts[wid], req.Prompt)
				snap.Workers[i].Status = protocol.WorkerRunning
				snap.Workers[i].ReworkCount = 0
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
	daemon.mu.Lock()
	inbox := daemon.inboxes["task_csv"]
	inbox.PendingClarifications = append([]protocol.BoardPost(nil), inbox.UnreadPosts...)
	daemon.inboxes["task_csv"] = inbox
	daemon.diffs["task_csv"] = append(daemon.diffs["task_csv"], protocol.BranchDiff{
		WorkerID: "w_other", WorkerName: "other", BranchName: "swarm/task_csv/other",
		Patch: "--- a/other.go\n+++ b/other.go\n@@ -1 +1 @@\n-old\n+other\n",
	})
	daemon.mu.Unlock()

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

	client := newDaemonClient(daemon.sockPath)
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

	tt := ui.NewTester(wb.View, 1380, 800)

	// 1. Verify the conversation list and the attached Ghostty terminal prompt.
	waitUI(t, tt, "initial conversations and terminal prompt", func() bool {
		return tt.HasText("修复 CSV 导出") &&
			tt.HasText("性能基准回归") &&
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

	// 4. Search the actual terminal output, then clear it through the terminal's menu.
	tt.Key(ui.Cmd, ui.KeyF)
	waitUI(t, tt, "terminal find opened by shortcut", func() bool {
		return wb.termFindOpen
	})
	tt.Type("工作台内嵌终端_OK")
	waitUI(t, tt, "Ghostty terminal found the query", func() bool {
		return wb.termSearchStatus.Total > 0
	})
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "terminal find dismissed", func() bool {
		return !wb.termFindOpen
	})
	if err := tt.Click("终端操作"); err != nil {
		t.Fatalf("open terminal actions: %v", err)
	}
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
	if err := tt.Click("跳转处理 task_csv"); err != nil {
		t.Fatalf("open CSV blocker: %v", err)
	}
	if err := tt.Click("Members"); err != nil {
		t.Fatalf("open Members: %v", err)
	}
	if err := tt.Click("成员 @fixer task_csv"); err != nil {
		t.Fatalf("select @fixer in Members: %v", err)
	}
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
	waitUI(t, tt, "stop worker confirmation dialog opened", func() bool {
		return tt.HasText("确认停止成员？") && tt.HasText("继续运行") && tt.HasText("确认停止")
	})
	if err := tt.Click("确认停止"); err != nil {
		t.Fatalf("click confirm stop fixer: %v", err)
	}
	waitUI(t, tt, "stop worker API called", func() bool {
		daemon.mu.Lock()
		stopped := len(daemon.stoppedWorkers) == 1 && daemon.stoppedWorkers[0] == "w_fixer"
		daemon.mu.Unlock()
		return stopped && !wb.review.workerOpsPending["w_fixer"] &&
			wb.uiSnap != nil && len(wb.uiSnap.Workers) > 0 && wb.uiSnap.Workers[0].Status == protocol.WorkerStopped
	})

	if err := tt.Click("重试 fixer"); err != nil {
		t.Fatalf("click retry fixer: %v", err)
	}
	waitUI(t, tt, "retry worker API called", func() bool {
		daemon.mu.Lock()
		retried := len(daemon.retriedWorkers) == 1 && daemon.retriedWorkers[0] == "w_fixer"
		daemon.mu.Unlock()
		return retried && !wb.review.workerOpsPending["w_fixer"]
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
	if err := tt.Click("回到主终端"); err != nil {
		t.Fatalf("return to lead terminal: %v", err)
	}
	if err := tt.Click("Board"); err != nil {
		t.Fatalf("open Board: %v", err)
	}
	waitUI(t, tt, "board posts visible", func() bool {
		return tt.HasText("请修复空订单空行和 CSV 引号转义。") && tt.HasText("已提交修复分支，请复验。")
	})

	// 8. Diff preview tab rendered via ui/markdown.
	if err := tt.Click("改动"); err != nil {
		t.Fatalf("click Diff tab: %v", err)
	}
	waitUI(t, tt, "markdown diff preview visible", func() bool {
		return tt.HasText("Worktree 分支与 Diff 预览") && tt.HasText("Copy")
	})

	// 9. Board triage: Allow once, Reject, and always_allow switch.
	if err := tt.Click("协作"); err != nil {
		t.Fatalf("return to Board: %v", err)
	}
	waitUI(t, tt, "permission cards rendered", func() bool {
		return tt.HasText("go test ./...") && tt.HasText("git push origin main")
	})
	if r, ok := tt.Find("允许一次 perm_1"); ok && r.Y < 80 {
		tt.Scroll(1100, 400, 0, r.Y-200)
	}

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

	if err := tt.Click("审批与合入策略"); err != nil {
		t.Fatalf("open policy popover: %v", err)
	}
	waitUI(t, tt, "policy popover opened", func() bool {
		return tt.HasText("协作设置") && tt.HasText("持续同意")
	})
	if err := tt.Click("持续同意"); err != nil {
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
		return n >= 1 && last == protocol.ApprovalAlwaysAllow && tt.HasText("策略: 持续同意")
	})

	if err := tt.Click("手动把关"); err != nil {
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
		return n >= 2 && last == protocol.ApprovalManual && tt.HasText("策略: 手动把关")
	})
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "policy popover dismissed", func() bool {
		return !tt.HasText("协作设置")
	})

	// 10. Unified triage queue: failed reply recovery, scoped diff and independent merge controls.
	waitUI(t, tt, "inbox clarification & waiting merge visible", func() bool {
		return tt.HasText("金额列是否保留两位小数？") && tt.HasText("swarm/task_csv/fixer")
	})

	if err := tt.Click("回复 fixer"); err != nil {
		t.Fatalf("focus clarification input: %v", err)
	}
	tt.Type("保留两位小数即可")
	daemon.mu.Lock()
	daemon.failNextReply = true
	daemon.mu.Unlock()
	if err := tt.Click("发送答复 post_clarify_1"); err != nil {
		t.Fatalf("click send reply for failure case: %v", err)
	}
	waitUI(t, tt, "failed reply leaves its card and draft", func() bool {
		return strings.Contains(wb.uiNotice, "发送答复失败") && tt.HasText("金额列是否保留两位小数？") &&
			wb.replyDrafts["post_clarify_1"] == "保留两位小数即可" && !wb.review.repliesPending["post_clarify_1"]
	})
	if err := tt.Click("发送答复 post_clarify_1"); err != nil {
		t.Fatalf("click send reply: %v", err)
	}
	waitUI(t, tt, "clarification reply submitted and dismissed", func() bool {
		daemon.mu.Lock()
		ok := len(daemon.replies) == 1 && daemon.replies[0].Body == "保留两位小数即可" && daemon.replies[0].AuthorID == protocol.MemberUser
		daemon.mu.Unlock()
		return ok && !tt.HasText("金额列是否保留两位小数？")
	})

	if err := wb.RefreshTask(ctx, "task_csv"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if tt.HasText("金额列是否保留两位小数？") {
		t.Fatal("answered clarification reappeared because its unread post was retained")
	}
	if err := tt.Click("查看分支 Diff swarm/task_csv/fixer"); err != nil {
		t.Fatalf("open branch diff: %v", err)
	}
	waitUI(t, tt, "selected branch diff loaded without another worker's changes", func() bool {
		daemon.mu.Lock()
		requested := len(daemon.diffWorkerIDs) == 1 && daemon.diffWorkerIDs[0] == "w_fixer"
		daemon.mu.Unlock()
		return requested && wb.sideTab == sideTabDiff && tt.HasText("查看全部分支") && tt.HasText("exporter.go") && !tt.HasText("other.go") &&
			tt.HasText("提交 SHA 9f1c2ab0000001") && tt.HasText("未找到此提交的验证记录。")
	})
	daemon.mu.Lock()
	daemon.boards["task_csv"] = append(daemon.boards["task_csv"],
		protocol.BoardPost{TaskID: "task_csv", Seq: 5, Kind: protocol.PostVerifyFail, RefSHA: "9f1c2ab0000001",
			AuthorID: "verifier", Body: "此提交的验证未通过", Metadata: map[string]any{"target_worker_id": "w_fixer"}},
		protocol.BoardPost{TaskID: "task_csv", Seq: 6, Kind: protocol.PostVerifyPass, RefSHA: "9f1c2ab0000001",
			AuthorID: "verifier", Body: "此提交的 CSV 回归测试通过", Metadata: map[string]any{"target_worker_id": "w_fixer"}},
		protocol.BoardPost{TaskID: "task_csv", Seq: 7, Kind: protocol.PostVerifyFail, RefSHA: "1111111aaaaaaa",
			AuthorID: "verifier", Body: "旧提交的验证未通过", Metadata: map[string]any{"target_worker_id": "w_fixer"}},
		protocol.BoardPost{TaskID: "task_csv", Seq: 8, Kind: protocol.PostVerifyFail, RefSHA: "9f1c2ab0000001",
			AuthorID: "verifier", Body: "其他成员的验证未通过", Metadata: map[string]any{"target_worker_id": "w_other"}},
		protocol.BoardPost{TaskID: "task_csv", Seq: 9, Kind: protocol.PostProgress,
			AuthorID: "verifier", Body: "验证巡检汇总已更新"},
	)
	daemon.mu.Unlock()
	if err := wb.RefreshTask(ctx, "task_csv"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "latest verification belongs to the selected worker and commit", func() bool {
		return tt.HasText("验证通过 · @verifier") && tt.HasText("此提交的 CSV 回归测试通过") && !tt.HasText("此提交的验证未通过") &&
			!tt.HasText("旧提交的验证未通过") && !tt.HasText("其他成员的验证未通过") && !tt.HasText("未找到此提交的验证记录。")
	})
	if err := tt.Click("前往合入操作"); err != nil {
		t.Fatalf("return to merge actions: %v", err)
	}
	daemon.mu.Lock()
	daemon.diffs["task_csv"][0].HeadSHA = "512edf40000002"
	daemon.mu.Unlock()
	if err := tt.Click("查看分支 Diff swarm/task_csv/fixer"); err != nil {
		t.Fatalf("open changed branch diff: %v", err)
	}
	waitUI(t, tt, "drifted version cannot replace the pending merge preview", func() bool {
		return tt.HasText("分支版本已变化，请刷新后重新查看。") && tt.HasText("512edf40000002") &&
			!tt.HasText("exporter.go") && !tt.HasText("此提交的 CSV 回归测试通过")
	})
	daemon.mu.Lock()
	daemon.diffs["task_csv"][0].HeadSHA = "9f1c2ab0000001"
	daemon.mu.Unlock()
	if err := tt.Click("前往合入操作"); err != nil {
		t.Fatalf("return after version change: %v", err)
	}
	if err := tt.Click("仅本次合入 swarm/task_csv/fixer"); err != nil {
		t.Fatalf("click one-time merge: %v", err)
	}
	waitUI(t, tt, "one-time merge card has closed without enabling task-wide authorization", func() bool {
		daemon.mu.Lock()
		mergedOnce := len(daemon.merges) == 1 &&
			daemon.merges[0].Actor == protocol.MemberUser &&
			daemon.merges[0].ExpectedSHA == "9f1c2ab0000001" &&
			daemon.merges[0].AllowLeadFlag == nil && !daemon.snapshots["task_csv"].Task.AllowLeadMerge
		daemon.mu.Unlock()
		return mergedOnce && len(wb.uiInbox.WaitingMerge) == 0 && tt.HasText("策略: 手动把关 · 手动合入")
	})
	if err := tt.Click("审批与合入策略"); err != nil {
		t.Fatalf("open policy popover for merge switch: %v", err)
	}
	waitUI(t, tt, "merge switch visible in popover", func() bool {
		return tt.HasText("持续代合入开关")
	})
	if err := tt.Click("持续代合入开关"); err != nil {
		t.Fatalf("enable task-wide authorization: %v", err)
	}
	waitUI(t, tt, "task authorization enabled via independent action", func() bool {
		daemon.mu.Lock()
		allowed := daemon.snapshots["task_csv"].Task.AllowLeadMerge
		daemon.mu.Unlock()
		return allowed && wb.uiSnap.Task.AllowLeadMerge && !wb.review.mergeAuthPending["task_csv"] && tt.HasText("策略: 手动把关 · 自动合入")
	})
	if err := tt.Click("持续代合入开关"); err != nil {
		t.Fatalf("disable task-wide authorization: %v", err)
	}
	waitUI(t, tt, "task authorization restored without another merge", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.merges) == 1 && wb.uiSnap != nil && !wb.uiSnap.Task.AllowLeadMerge && !daemon.snapshots["task_csv"].Task.AllowLeadMerge
	})
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "policy popover dismissed after merge toggle", func() bool {
		return !tt.HasText("协作设置")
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

	// 12. Switch to second task in left vertical rail.
	if err := tt.Click("性能基准回归"); err != nil {
		t.Fatalf("click second task in rail: %v", err)
	}
	waitUI(t, tt, "switched active task to task_bench", func() bool {
		return wb.uiTaskID == "task_bench" && wb.uiTerm == nil && tt.HasText("终端未连接")
	})
	if err := wb.EnsurePTYAttached(ctx, "task_bench"); err != nil {
		t.Fatal(err)
	}
	tt.Frame()
	if wb.uiConn != nil || hostedPTY.Metadata().Status != protocol.PTYRunning {
		t.Fatal("switching to a task without a terminal must detach the view and keep the original process running")
	}
	if err := tt.Click("修复 CSV 导出"); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "return to the original task terminal", func() bool {
		return wb.uiSessionID == hostedPTY.Metadata().ID && wb.uiTerm != nil
	})

	cancel()
	<-sseDone
}

func TestDiffLineStatsAndAttentionEvaluation(t *testing.T) {
	// 1. Unified patch parsing excludes --- / +++ / @@ headers.
	diffs := []protocol.BranchDiff{
		{
			WorkerID:   "w1",
			WorkerName: "fixer",
			BranchName: "swarm/t1/fixer",
			Patch: strings.Join([]string{
				"diff --git a/exporter.go b/exporter.go",
				"index 1111111..2222222 100644",
				"--- a/exporter.go",
				"+++ b/exporter.go",
				"@@ -10,3 +10,5 @@ func Export() {",
				" context line",
				"-oldLine1()",
				"+newLine1()",
				"+newLine2()",
				"+newLine3()",
			}, "\n"),
		},
		{
			WorkerID: "w2",
			Stat:     " 2 files changed, 7 insertions(+), 2 deletions(-)",
		},
	}

	total := ComputeDiffStats(diffs)
	if total.Added != 10 || total.Deleted != 3 || total.Format() != "+10 / -3" {
		t.Fatalf("ComputeDiffStats = %+v (%q), want +10 / -3", total, total.Format())
	}
	w1Stats := WorkerDiffStats(protocol.Worker{ID: "w1", Name: "fixer"}, diffs)
	if w1Stats.Added != 3 || w1Stats.Deleted != 1 {
		t.Fatalf("WorkerDiffStats(w1) = %+v, want +3/-1", w1Stats)
	}

	// 2. Attention evaluation across all 5 blocking states and clean/completed tasks.
	baseTask := protocol.Task{ID: "t1", Title: "T1", Status: protocol.TaskActive, ReworkLimit: 3}

	if got := EvaluateTaskAttention(baseTask, &protocol.TaskSnapshot{
		Task:    baseTask,
		Workers: []protocol.Worker{{ID: "w1", Name: "fixer", Status: protocol.WorkerRunning}},
	}, protocol.InboxResponse{}, nil, false); got != nil {
		t.Fatalf("expected nil attention for healthy running task, got %+v", got)
	}

	completed := baseTask
	completed.Status = protocol.TaskCompleted
	if got := EvaluateTaskAttention(completed, nil, protocol.InboxResponse{
		WaitingMerge: []protocol.MergeConflictInfo{{BranchName: "b"}},
	}, nil, true); got != nil {
		t.Fatalf("expected nil attention for terminal completed task, got %+v", got)
	}

	// Permission blocking -> sideTabBoard.
	permAttn := EvaluateTaskAttention(baseTask, &protocol.TaskSnapshot{
		Task:    baseTask,
		Workers: []protocol.Worker{{ID: "w1", Name: "fixer", Status: protocol.WorkerWaitingPermission}},
		PendingPermissions: []protocol.PermissionRequest{{
			ID: "p1", WorkerID: "w1", ToolName: "bash", CommandOrPath: "git push", Decision: protocol.DecisionPending, NonDelegable: true,
		}},
	}, protocol.InboxResponse{}, nil, false)
	if permAttn == nil || permAttn.Kind != AttentionPermission || permAttn.TargetTab != sideTabBoard || permAttn.Severity != SeverityDanger {
		t.Fatalf("unexpected permission attention: %+v", permAttn)
	}

	// Circuit breaker -> sideTabBoard; resolved by newer PostVerifyPass.
	cbAttn := EvaluateTaskAttention(baseTask, &protocol.TaskSnapshot{
		Task:    baseTask,
		Workers: []protocol.Worker{{ID: "w1", Name: "fixer", Status: protocol.WorkerIdle, ReworkCount: 3}},
	}, protocol.InboxResponse{}, nil, false)
	if cbAttn == nil || cbAttn.Kind != AttentionCircuitBroken || cbAttn.TargetTab != sideTabBoard || cbAttn.Severity != SeverityDanger {
		t.Fatalf("unexpected circuit-breaker attention: %+v", cbAttn)
	}
	if resolved := EvaluateTaskAttention(baseTask, &protocol.TaskSnapshot{
		Task:    baseTask,
		Workers: []protocol.Worker{{ID: "w1", Name: "fixer", Status: protocol.WorkerIdle, ReworkCount: 0}},
	}, protocol.InboxResponse{}, []protocol.BoardPost{
		{Seq: 1, Kind: protocol.PostEscalation, Body: "escalated"},
		{Seq: 2, Kind: protocol.PostVerifyPass, Body: "passed after fix"},
	}, true, 1); resolved != nil {
		t.Fatalf("expected newer PostVerifyPass to supersede flagged escalation, got %+v", resolved)
	}
	if reEscalated := EvaluateTaskAttention(baseTask, &protocol.TaskSnapshot{
		Task:    baseTask,
		Workers: []protocol.Worker{{ID: "w1", Name: "fixer", Status: protocol.WorkerIdle, ReworkCount: 0}},
	}, protocol.InboxResponse{}, []protocol.BoardPost{
		{Seq: 1, Kind: protocol.PostEscalation, Body: "escalated"},
		{Seq: 2, Kind: protocol.PostReply, Body: "lead replied"},
	}, true, 5); reEscalated == nil || reEscalated.Kind != AttentionCircuitBroken {
		t.Fatalf("expected newer SSE escalation seq=5 to override older resolved seq=2, got %+v", reEscalated)
	}

	// Quota exhausted -> sideTabBoard.
	qAttn := EvaluateTaskAttention(baseTask, &protocol.TaskSnapshot{
		Task:    baseTask,
		Workers: []protocol.Worker{{ID: "w1", Name: "fixer", Status: protocol.WorkerQuotaExhausted}},
	}, protocol.InboxResponse{}, nil, false)
	if qAttn == nil || qAttn.Kind != AttentionQuota || qAttn.TargetTab != sideTabBoard {
		t.Fatalf("unexpected quota attention: %+v", qAttn)
	}

	// Clarification -> sideTabBoard.
	clAttn := EvaluateTaskAttention(baseTask, &protocol.TaskSnapshot{
		Task:    baseTask,
		Workers: []protocol.Worker{{ID: "w1", Name: "fixer", Status: protocol.WorkerWaitingClarification}},
	}, protocol.InboxResponse{
		UnreadPosts: []protocol.BoardPost{{ID: "c1", AuthorID: "fixer", Kind: protocol.PostClarification, Body: "保留小数?"}},
	}, nil, false)
	if clAttn == nil || clAttn.Kind != AttentionClarification || clAttn.TargetTab != sideTabBoard {
		t.Fatalf("unexpected clarification attention: %+v", clAttn)
	}

	// Waiting merge -> sideTabBoard.
	wmTask := baseTask
	wmTask.Status = protocol.TaskWaitingMerge
	mAttn := EvaluateTaskAttention(wmTask, &protocol.TaskSnapshot{Task: wmTask}, protocol.InboxResponse{
		WaitingMerge: []protocol.MergeConflictInfo{{WorkerID: "w1", BranchName: "swarm/t1/fixer", Reason: "merge_conflict"}},
	}, nil, false)
	if mAttn == nil || mAttn.Kind != AttentionWaitingMerge || mAttn.TargetTab != sideTabBoard || mAttn.Severity != SeverityDanger {
		t.Fatalf("unexpected merge attention: %+v", mAttn)
	}
}

func TestConversationRailBlockerNavigation(t *testing.T) {
	daemon := startTestDaemonServer(t)
	now := time.Now().UTC()
	wsDir := t.TempDir()

	// Include a clean conversation and each blocking state, with worktree and
	// diff metadata that used to clutter the conversation list.
	tClean := protocol.Task{
		ID: "task_clean", WorkspaceID: "ws_1", Title: "常规巡检任务", Goal: "运行基线检查",
		LeadAgent: protocol.AgentAntigravity, LeadProfile: "self", LeadApprovalMode: protocol.ApprovalManual,
		Status: protocol.TaskActive, ActiveWorktreeMode: protocol.WorktreeOff, ReworkLimit: 3, CreatedAt: now, UpdatedAt: now,
	}
	tPerm := protocol.Task{
		ID: "task_perm", WorkspaceID: "ws_1", Title: "修复 CSV 导出", Goal: "修复空行与转义",
		LeadAgent: protocol.AgentAntigravity, LeadProfile: "self", LeadApprovalMode: protocol.ApprovalManual,
		Status: protocol.TaskWaitingConfirmation, ActiveWorktreeMode: protocol.WorktreeOn, ReworkLimit: 3, CreatedAt: now, UpdatedAt: now,
	}
	tQuota := protocol.Task{
		ID: "task_quota", WorkspaceID: "ws_1", Title: "配额续跑任务", Goal: "验证配额切换",
		LeadAgent: protocol.AgentAntigravity, LeadProfile: "self", LeadApprovalMode: protocol.ApprovalManual,
		Status: protocol.TaskActive, ActiveWorktreeMode: protocol.WorktreeOff, ReworkLimit: 3, CreatedAt: now, UpdatedAt: now,
	}
	tCircuit := protocol.Task{
		ID: "task_circuit", WorkspaceID: "ws_1", Title: "熔断升级任务", Goal: "验证 3 轮返工熔断",
		LeadAgent: protocol.AgentAntigravity, LeadProfile: "self", LeadApprovalMode: protocol.ApprovalManual,
		Status: protocol.TaskActive, ActiveWorktreeMode: protocol.WorktreeOn, ReworkLimit: 3, CreatedAt: now, UpdatedAt: now,
	}
	tClarify := protocol.Task{
		ID: "task_clarify", WorkspaceID: "ws_1", Title: "澄清问题任务", Goal: "确认字段格式",
		LeadAgent: protocol.AgentAntigravity, LeadProfile: "self", LeadApprovalMode: protocol.ApprovalManual,
		Status: protocol.TaskActive, ActiveWorktreeMode: protocol.WorktreeOff, ReworkLimit: 3, CreatedAt: now, UpdatedAt: now,
	}
	tMerge := protocol.Task{
		ID: "task_merge", WorkspaceID: "ws_1", Title: "待合入任务", Goal: "等待授权合入",
		LeadAgent: protocol.AgentAntigravity, LeadProfile: "self", LeadApprovalMode: protocol.ApprovalManual,
		Status: protocol.TaskWaitingMerge, ActiveWorktreeMode: protocol.WorktreeOn, ReworkLimit: 3, CreatedAt: now, UpdatedAt: now,
	}

	daemon.mu.Lock()
	daemon.tasks = []protocol.Task{tClean, tPerm, tQuota, tCircuit, tClarify, tMerge}
	daemon.snapshots = map[string]protocol.TaskSnapshot{
		"task_clean": {
			Task: tClean, Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
			Workers: []protocol.Worker{{ID: "w_clean", TaskID: "task_clean", Name: "scout", Role: protocol.RoleGeneral, ProfileID: "self", Status: protocol.WorkerRunning}},
		},
		"task_perm": {
			Task: tPerm, Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
			Workers: []protocol.Worker{{
				ID: "w_perm", TaskID: "task_perm", Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self",
				WorktreePath: "/tmp/wt-perm", BranchName: "swarm/perm/fixer", HeadSHA: "abc1234", Status: protocol.WorkerWaitingPermission,
			}},
			PendingPermissions: []protocol.PermissionRequest{{
				ID: "perm_rail_1", TaskID: "task_perm", WorkerID: "w_perm", ToolName: "bash", CommandOrPath: "go test ./...", Decision: protocol.DecisionPending,
			}},
		},
		"task_quota": {
			Task: tQuota, Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
			Workers: []protocol.Worker{{
				ID: "w_quota", TaskID: "task_quota", Name: "runner", Role: protocol.RoleFixer, ProfileID: "self",
				Status: protocol.WorkerQuotaExhausted, LastError: "429 quota exceeded",
			}},
		},
		"task_circuit": {
			Task: tCircuit, Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
			Workers: []protocol.Worker{{
				ID: "w_circuit", TaskID: "task_circuit", Name: "patcher", Role: protocol.RoleFixer, ProfileID: "self",
				WorktreePath: "/tmp/wt-circuit", BranchName: "swarm/cb/patcher", Status: protocol.WorkerIdle, ReworkCount: 3,
			}},
		},
		"task_clarify": {
			Task: tClarify, Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
			Workers: []protocol.Worker{{
				ID: "w_clarify", TaskID: "task_clarify", Name: "analyst", Role: protocol.RoleGeneral, ProfileID: "self",
				Status: protocol.WorkerWaitingClarification,
			}},
		},
		"task_merge": {
			Task: tMerge, Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
			Workers: []protocol.Worker{{
				ID: "w_merge", TaskID: "task_merge", Name: "merger", Role: protocol.RoleFixer, ProfileID: "self",
				WorktreePath: "/tmp/wt-merge", BranchName: "swarm/m/merger", HeadSHA: "def5678", Status: protocol.WorkerIdle,
			}},
		},
	}
	daemon.diffs = map[string][]protocol.BranchDiff{
		"task_perm": {{
			WorkerID: "w_perm", WorkerName: "fixer", BranchName: "swarm/perm/fixer",
			Patch: "--- a/a.go\n+++ b/a.go\n@@ -1,2 +1,4 @@\n-old\n+new1\n+new2\n+new3\n",
		}},
		"task_circuit": {{
			WorkerID: "w_circuit", WorkerName: "patcher", BranchName: "swarm/cb/patcher",
			Patch: "--- a/b.go\n+++ b/b.go\n@@ -1,2 +1,3 @@\n-x\n+y\n+z\n",
		}},
	}
	daemon.inboxes = map[string]protocol.InboxResponse{
		"task_clarify": {
			TaskID: "task_clarify", MemberID: protocol.MemberLead,
			UnreadPosts: []protocol.BoardPost{{
				ID: "cl_post_1", TaskID: "task_clarify", Seq: 1, AuthorID: "analyst", Kind: protocol.PostClarification, Body: "日期字段是否使用 RFC3339？",
			}},
		},
		"task_merge": {
			TaskID: "task_merge", MemberID: protocol.MemberLead,
			WaitingMerge: []protocol.MergeConflictInfo{{
				WorkerID: "w_merge", WorkerName: "merger", BranchName: "swarm/m/merger", HeadSHA: "def5678", Reason: "unauthorized", Message: "等待授权合入",
			}},
		},
	}
	daemon.mu.Unlock()

	client := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(client, wsDir, "/bin/sh")

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll failed: %v", err)
	}

	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		wb.RunEventLoop(ctx)
	}()

	tt := ui.NewTester(wb.View, 1440, 960)

	waitUI(t, tt, "clean conversation active in the project list", func() bool {
		_, hasClean := tt.AccessByRole(ui.RoleButton, "常规巡检任务")
		_, hasMerge := tt.AccessByRole(ui.RoleButton, "待合入任务")
		return hasClean && hasMerge && wb.uiTaskID == "task_clean"
	})
	if tt.HasText("swarm/perm/fixer") || tt.HasText("+3 / -1") || tt.HasText("@scout") {
		t.Fatal("conversation list exposed member, branch or diff details")
	}

	// Only blocked conversations offer a jump button.
	if _, hasCleanJump := tt.Access("跳转处理 task_clean"); hasCleanJump {
		t.Fatal("unexpected blocker action on clean running conversation")
	}
	for _, blockedID := range []string{"task_perm", "task_quota", "task_circuit", "task_clarify", "task_merge"} {
		if _, ok := tt.AccessByRole(ui.RoleButton, "跳转处理 "+blockedID); !ok {
			t.Fatalf("expected a blocker action for %s", blockedID)
		}
	}

	// A background tool event remains available in that member's console.
	waitUI(t, tt, "SSE subscriber connected", func() bool {
		daemon.mu.Lock()
		n := len(daemon.sseClients)
		daemon.mu.Unlock()
		return n > 0
	})
	actPayload, _ := json.Marshal(protocol.WorkerActivityEvent{
		TaskID: "task_perm", WorkerID: "w_perm", WorkerName: "fixer",
		Kind: "tool_call", ToolName: "go_test", Text: "运行 CSV 回归测试", Timestamp: time.Now().UTC(),
	})
	daemon.broadcastSSE(protocol.StreamEvent{
		Type: protocol.StreamWorkerActivity, TaskID: "task_perm", Timestamp: time.Now().UTC(), Payload: actPayload,
	})
	// Global navigation opens the highest-priority blocker in Board.
	if err := tt.Click("跳至下一个阻塞项"); err != nil {
		t.Fatalf("click global attention jump: %v", err)
	}
	waitUI(t, tt, "global jump opened task_perm permissions in Board", func() bool {
		return wb.uiTaskID == "task_perm" && wb.sideTab == sideTabBoard && tt.HasText("待确认权限请求（1）")
	})
	if tt.HasText("运行 CSV 回归测试") {
		t.Fatal("background member activity appeared outside its member console")
	}
	if err := tt.Click("Members"); err != nil {
		t.Fatalf("open Members: %v", err)
	}
	if err := tt.Click("成员 @fixer task_perm"); err != nil {
		t.Fatalf("select @fixer in Members: %v", err)
	}
	waitUI(t, tt, "background SSE activity available in the member console", func() bool {
		return wb.focusedWorkerID == "w_perm" && tt.HasText("运行 CSV 回归测试")
	})

	// Quota blockers open their switch-profile intervention in Board.
	if err := tt.Click("跳转处理 task_quota"); err != nil {
		t.Fatalf("click jump task_quota: %v", err)
	}
	waitUI(t, tt, "quota jump opened the profile intervention in Board", func() bool {
		_, canSwitch := tt.Access("干预换预设 runner")
		return wb.uiTaskID == "task_quota" && wb.sideTab == sideTabBoard && canSwitch
	})

	// Circuit breaker shows the rework count in Board.
	if err := tt.Click("跳转处理 task_circuit"); err != nil {
		t.Fatalf("click jump task_circuit: %v", err)
	}
	waitUI(t, tt, "circuit breaker jump opened the rework intervention in Board", func() bool {
		return wb.uiTaskID == "task_circuit" && wb.sideTab == sideTabBoard && tt.HasText("返工 3/3")
	})

	// Waiting merge opens the corresponding branch controls in Board.
	if err := tt.Click("跳转处理 task_merge"); err != nil {
		t.Fatalf("click jump task_merge: %v", err)
	}
	waitUI(t, tt, "merge jump opened the branch authorization in Board", func() bool {
		return wb.uiTaskID == "task_merge" && wb.sideTab == sideTabBoard && tt.HasText("仅本次合入 swarm/m/merger")
	})

	// The clarification jump opens the pending question on Board.
	if err := tt.Click("跳转处理 task_clarify"); err != nil {
		t.Fatalf("click jump task_clarify: %v", err)
	}
	waitUI(t, tt, "blocker jump opened task_clarify clarification in Board", func() bool {
		return wb.uiTaskID == "task_clarify" && wb.sideTab == sideTabBoard && tt.HasText("日期字段是否使用 RFC3339？")
	})

	cancel()
	<-sseDone
}

// TestEscalationBlockerRecoveryOnNonTerminalTask verifies that a live SSE
// EventReworkEscalated / PostEscalation flag does not remain stuck once
// superseded by PostVerifyPass (revealing lower-priority waiting_merge) or
// PostReply (returning a non-terminal active task to clean state).
func TestEscalationBlockerRecoveryOnNonTerminalTask(t *testing.T) {
	daemon := startTestDaemonServer(t)
	now := time.Now().UTC()
	wsDir := t.TempDir()

	taskRec := protocol.Task{
		ID: "task_rec", WorkspaceID: "ws_1", Title: "熔断恢复测试", Goal: "验证熔断后恢复不残留脏标记",
		LeadAgent: protocol.AgentAntigravity, LeadProfile: "self", LeadApprovalMode: protocol.ApprovalManual,
		Status: protocol.TaskActive, ActiveWorktreeMode: protocol.WorktreeOn, ReworkLimit: 3, CreatedAt: now, UpdatedAt: now,
	}

	daemon.mu.Lock()
	daemon.tasks = []protocol.Task{taskRec}
	daemon.snapshots = map[string]protocol.TaskSnapshot{
		"task_rec": {
			Task:      taskRec,
			Workspace: protocol.Workspace{ID: "ws_1", RootPath: wsDir},
			Workers: []protocol.Worker{{
				ID: "w_rec", TaskID: "task_rec", Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self",
				WorktreePath: "/tmp/wt-rec", BranchName: "swarm/rec/fixer", HeadSHA: "1234567", Status: protocol.WorkerRunning, ReworkCount: 0,
			}},
		},
	}
	daemon.boards = map[string][]protocol.BoardPost{"task_rec": {}}
	daemon.inboxes = map[string]protocol.InboxResponse{"task_rec": {TaskID: "task_rec", MemberID: protocol.MemberLead}}
	daemon.diffs = map[string][]protocol.BranchDiff{}
	daemon.mu.Unlock()

	client := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(client, wsDir, "/bin/sh")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll failed: %v", err)
	}
	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		wb.RunEventLoop(ctx)
	}()

	tt := ui.NewTester(wb.View, 1380, 800)

	waitUI(t, tt, "SSE connected and clean task_rec rendered", func() bool {
		daemon.mu.Lock()
		n := len(daemon.sseClients)
		daemon.mu.Unlock()
		return n > 0 && tt.HasText("熔断恢复测试")
	})
	if _, hasJump := tt.Access("跳转处理 task_rec"); hasJump {
		t.Fatal("expected no blocker action before escalation")
	}

	// 1. Live SSE EventReworkEscalated + PostEscalation lights up 返工熔断 Attention Ring.
	escPost := protocol.BoardPost{
		ID: "p_esc_3", TaskID: "task_rec", Seq: 3, AuthorID: "verifier",
		Kind: protocol.PostEscalation, Body: "连续 3 轮验证失败，触发熔断", CreatedAt: now,
	}
	daemon.mu.Lock()
	daemon.boards["task_rec"] = append(daemon.boards["task_rec"], escPost)
	daemon.mu.Unlock()

	wePayload, _ := json.Marshal(protocol.WaitEvent{
		Type: protocol.EventReworkEscalated, TaskID: "task_rec", Seq: 3,
		WorkerName: "fixer", Summary: "返工熔断", Timestamp: now,
		Rework: &protocol.ReworkEscalationInfo{WorkerID: "w_rec", WorkerName: "fixer", ReworkCount: 3, ReworkLimit: 3, EscalationPost: 3},
	})
	daemon.broadcastSSE(protocol.StreamEvent{Type: protocol.StreamWaitEvent, TaskID: "task_rec", Timestamp: now, Payload: wePayload})

	escPayload, _ := json.Marshal(escPost)
	daemon.broadcastSSE(protocol.StreamEvent{Type: protocol.StreamBoardPosted, TaskID: "task_rec", Timestamp: now, Payload: escPayload})

	waitUI(t, tt, "circuit-breaker action appeared via SSE", func() bool {
		_, ok := tt.Access("跳转处理 task_rec")
		return ok && tt.HasText("处理熔断")
	})

	// 2. Non-terminal recovery into waiting_merge + SSE PostVerifyPass:
	// stale 返工熔断 (Priority 2) MUST clear so 等待合入 (Priority 5) surfaces cleanly.
	passPost := protocol.BoardPost{
		ID: "p_pass_4", TaskID: "task_rec", Seq: 4, AuthorID: "verifier",
		Kind: protocol.PostVerifyPass, RefSHA: "1234567", Body: "复验通过", CreatedAt: now,
	}
	daemon.mu.Lock()
	snap := daemon.snapshots["task_rec"]
	snap.Task.Status = protocol.TaskWaitingMerge
	snap.Workers[0].Status = protocol.WorkerIdle
	snap.Workers[0].ReworkCount = 0
	daemon.snapshots["task_rec"] = snap
	daemon.tasks[0] = snap.Task
	daemon.boards["task_rec"] = append(daemon.boards["task_rec"], passPost)
	daemon.inboxes["task_rec"] = protocol.InboxResponse{
		TaskID: "task_rec", MemberID: protocol.MemberLead,
		WaitingMerge: []protocol.MergeConflictInfo{{
			WorkerID: "w_rec", WorkerName: "fixer", BranchName: "swarm/rec/fixer",
			HeadSHA: "1234567", Reason: "unauthorized", Message: "等待授权合入",
		}},
	}
	daemon.mu.Unlock()

	passPayload, _ := json.Marshal(passPost)
	daemon.broadcastSSE(protocol.StreamEvent{Type: protocol.StreamBoardPosted, TaskID: "task_rec", Timestamp: now, Payload: passPayload})

	waitUI(t, tt, "PostVerifyPass cleared escalation and revealed waiting_merge", func() bool {
		return tt.HasText("处理合入") && !tt.HasText("处理熔断")
	})

	// The recovered conversation's action now targets the merge panel.
	if err := tt.Click("跳转处理 task_rec"); err != nil {
		t.Fatalf("click jump task_rec after recovery: %v", err)
	}
	waitUI(t, tt, "jump landed on the Board merge panel", func() bool {
		return wb.sideTab == sideTabBoard && tt.HasText("仅本次合入 swarm/rec/fixer")
	})

	// 3. Second SSE EventReworkEscalated (seq=5, no SSE board event for reply) followed by
	// board PostReply (seq=6) observed via RefreshTask on a non-terminal active task ->
	// escalation flag clears completely and Attention Ring disappears.
	wePayload2, _ := json.Marshal(protocol.WaitEvent{
		Type: protocol.EventReworkEscalated, TaskID: "task_rec", Seq: 5,
		WorkerName: "fixer", Summary: "二次熔断", Timestamp: now,
	})
	daemon.broadcastSSE(protocol.StreamEvent{Type: protocol.StreamWaitEvent, TaskID: "task_rec", Timestamp: now, Payload: wePayload2})
	waitUI(t, tt, "second SSE escalation restored its blocker action", func() bool {
		return tt.HasText("处理熔断")
	})

	daemon.mu.Lock()
	snap2 := daemon.snapshots["task_rec"]
	snap2.Task.Status = protocol.TaskActive
	daemon.snapshots["task_rec"] = snap2
	daemon.tasks[0] = snap2.Task
	daemon.inboxes["task_rec"] = protocol.InboxResponse{TaskID: "task_rec", MemberID: protocol.MemberLead}
	daemon.boards["task_rec"] = append(daemon.boards["task_rec"], protocol.BoardPost{
		ID: "p_reply_6", TaskID: "task_rec", Seq: 6, AuthorID: protocol.MemberLead,
		Kind: protocol.PostReply, Body: "已拍板新方案，继续推进", CreatedAt: now,
	})
	daemon.mu.Unlock()

	if err := wb.RefreshTask(ctx, "task_rec"); err != nil {
		t.Fatalf("RefreshTask failed: %v", err)
	}
	waitUI(t, tt, "PostReply via RefreshTask cleared the blocker action on an active task", func() bool {
		_, hasJump := tt.Access("跳转处理 task_rec")
		return !hasJump
	})

	cancel()
	<-sseDone
}

// TestSwarmBoardMemberDiffAndLifecycle exercises member-scoped history,
// Board instructions and interventions, inline Diff review, and task lifecycle.
func TestSwarmBoardMemberDiffAndLifecycle(t *testing.T) {
	daemon := startTestDaemonServer(t)
	now := time.Now().UTC()

	daemon.mu.Lock()
	// Clear pending perms & clarifications so triage focuses cleanly on escalation + merge,
	// while keeping two workers and multiple board posts to test scoped focus & timeline.
	snap := daemon.snapshots["task_csv"]
	snap.Task.Status = protocol.TaskActive
	snap.PendingPermissions = nil
	snap.Workers[0].ReworkCount = 3
	daemon.snapshots["task_csv"] = snap
	daemon.tasks[0] = snap.Task

	inbox := daemon.inboxes["task_csv"]
	inbox.UnreadPosts = nil
	inbox.PendingClarifications = make([]protocol.BoardPost, 0)
	daemon.inboxes["task_csv"] = inbox

	daemon.boards["task_csv"] = append(daemon.boards["task_csv"],
		protocol.BoardPost{
			ID: "post_fail_3", TaskID: "task_csv", Seq: 3, AuthorID: "verifier",
			Kind: protocol.PostVerifyFail, RefSHA: "9f1c2ab0000001",
			Body: "空订单时仍输出多余换行符", Metadata: map[string]any{"target_worker_id": "w_fixer"}, CreatedAt: now,
		},
		protocol.BoardPost{
			ID: "post_verifier_old", TaskID: "task_csv", Seq: 4, AuthorID: "verifier",
			Kind: protocol.PostProgress, Recipients: []string{protocol.MemberLead},
			Body: "历史巡检记录仅发送给lead", CreatedAt: now,
		},
		protocol.BoardPost{
			ID: "post_verifier_only", TaskID: "task_csv", Seq: 5, AuthorID: "verifier",
			Kind: protocol.PostProgress, Recipients: []string{protocol.MemberLead},
			Body: "验证员内部巡检记录", CreatedAt: now,
		},
	)
	daemon.mu.Unlock()

	client := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(client, t.TempDir(), "/bin/sh")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll failed: %v", err)
	}
	tt := ui.NewTester(wb.View, 1440, 960)

	if err := tt.Click("跳转处理 task_csv"); err != nil {
		t.Fatalf("open the CSV blocker in Board: %v", err)
	}
	waitUI(t, tt, "inline escalation reason & waiting merge visible in triage", func() bool {
		return tt.HasText("原因摘要: 空订单时仍输出多余换行符") &&
			tt.HasText("历史巡检记录仅发送给lead") &&
			tt.HasText("验证员内部巡检记录") &&
			tt.HasText("仅本次合入 swarm/task_csv/fixer")
	})

	// 1. The member console scopes history to @fixer while Board shows the task history.
	if err := tt.Click("Members"); err != nil {
		t.Fatalf("open Members: %v", err)
	}
	if err := tt.Click("成员 @fixer task_csv"); err != nil {
		t.Fatalf("select @fixer in Members: %v", err)
	}
	waitUI(t, tt, "member console scoped to @fixer", func() bool {
		return wb.focusedWorkerID == "w_fixer" &&
			tt.HasText("请修复空订单空行和 CSV 引号转义。") &&
			!tt.HasText("历史巡检记录仅发送给lead")
	})
	if err := tt.Click("回到主终端"); err != nil {
		t.Fatalf("return to lead terminal: %v", err)
	}
	if err := tt.Click("Board"); err != nil {
		t.Fatalf("return to Board: %v", err)
	}
	waitUI(t, tt, "Board restored full task history", func() bool {
		return wb.focusedWorkerID == "" && tt.HasText("历史巡检记录仅发送给lead")
	})

	// 2. Direct message board posting from the interactive composer.
	if err := tt.Click("填写消息板指令"); err != nil {
		t.Fatalf("click board input: %v", err)
	}
	tt.Type("请先保留旧版 CSV 导出签名")
	if err := tt.Click("发送消息板指令"); err != nil {
		t.Fatalf("click 发送消息板指令: %v", err)
	}
	waitUI(t, tt, "board instruction posted and rendered", func() bool {
		daemon.mu.Lock()
		n := len(daemon.boardPosts)
		var body string
		if n > 0 {
			body = daemon.boardPosts[n-1].Body
		}
		daemon.mu.Unlock()
		return n == 1 && body == "请先保留旧版 CSV 导出签名" && tt.HasText("请先保留旧版 CSV 导出签名")
	})

	// 3. Guided retry directly from the inline circuit-breaker triage card.
	if err := tt.Click("干预指导 fixer"); err != nil {
		t.Fatalf("click guided retry input: %v", err)
	}
	tt.Type("去掉末尾多余空行")
	if err := tt.Click("干预重试 fixer"); err != nil {
		t.Fatalf("click 干预重试 fixer: %v", err)
	}
	waitUI(t, tt, "guided retry sent prompt to daemon", func() bool {
		daemon.mu.Lock()
		prompts := daemon.retryPrompts["w_fixer"]
		daemon.mu.Unlock()
		return len(prompts) == 1 && prompts[0] == "去掉末尾多余空行"
	})

	// 4. Open branch Diff and perform inline reject + inline merge without bouncing back.
	if err := tt.Click("查看分支 Diff swarm/task_csv/fixer"); err != nil {
		t.Fatalf("open branch diff: %v", err)
	}
	waitUI(t, tt, "inline reject and inline merge controls visible in Diff tab", func() bool {
		return wb.sideTab == sideTabDiff &&
			tt.HasText("发送打回意见") &&
			tt.HasText("Diff 合入并开启持续代合入 swarm/task_csv/fixer")
	})
	if err := tt.Click("填写打回意见"); err != nil {
		t.Fatalf("click diff reject input: %v", err)
	}
	tt.Type("补充空slice边界测试")
	if err := tt.Click("发送打回意见"); err != nil {
		t.Fatalf("click 发送打回意见: %v", err)
	}
	waitUI(t, tt, "diff rejection posted with RefSHA and recipient", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		if len(daemon.boardPosts) < 2 {
			return false
		}
		last := daemon.boardPosts[len(daemon.boardPosts)-1]
		return last.RefSHA == "9f1c2ab0000001" &&
			len(last.Recipients) == 1 && last.Recipients[0] == "fixer" &&
			strings.Contains(last.Body, "补充空slice边界测试") &&
			wb.sideTab == sideTabDiff && tt.HasText("已打回 @fixer 修改")
	})

	if err := tt.Click("Diff 合入并开启持续代合入 swarm/task_csv/fixer"); err != nil {
		t.Fatalf("click inline merge-and-allow in Diff tab: %v", err)
	}
	waitUI(t, tt, "inline merge from Diff tab merged and authorized lead merge", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.merges) == 1 &&
			daemon.merges[0].AllowLeadFlag != nil && *daemon.merges[0].AllowLeadFlag &&
			daemon.snapshots["task_csv"].Task.AllowLeadMerge &&
			len(wb.uiInbox.WaitingMerge) == 0
	})

	// 5. Complete task_csv and verify its history is still accessible, then cancel task_bench.
	if err := tt.Click("协作"); err != nil {
		t.Fatalf("return to Board: %v", err)
	}
	if err := tt.Click("审批与合入策略"); err != nil {
		t.Fatalf("open CSV conversation policy: %v", err)
	}
	if err := tt.Click("标记完工 task_csv"); err != nil {
		t.Fatalf("click 标记完工 task_csv: %v", err)
	}
	waitUI(t, tt, "server blockers shown in completion dialog", func() bool {
		return tt.HasText("还有事项待处理") && tt.HasText("#2 @fixer · 验收退回")
	})
	if err := tt.Click("结单理由"); err != nil {
		t.Fatalf("enter completion reason: %v", err)
	}
	tt.Type("保留空行问题后续处理")
	if err := tt.Click("中断并结单"); err != nil {
		t.Fatalf("explicitly interrupt task_csv: %v", err)
	}
	waitUI(t, tt, "completed conversation remains in the list", func() bool {
		daemon.mu.Lock()
		done := len(daemon.completedTasks) == 1 && daemon.completedTasks[0] == "task_csv" &&
			len(daemon.completionReqs) == 1 && daemon.completionReqs[0].Interrupt &&
			daemon.completionReqs[0].Reason == "保留空行问题后续处理" && !daemon.completionReqs[0].CleanupForced
		daemon.mu.Unlock()
		_, hasConversation := tt.AccessByRole(ui.RoleButton, "修复 CSV 导出")
		return done && wb.uiSnap != nil && wb.uiSnap.Task.Status == protocol.TaskCompleted && hasConversation
	})

	if err := tt.Click("Members"); err != nil {
		t.Fatalf("open completed conversation's Members: %v", err)
	}
	if err := tt.Click("成员 @fixer task_csv"); err != nil {
		t.Fatalf("view completed @fixer history: %v", err)
	}
	waitUI(t, tt, "completed member keeps its history and hides execution actions", func() bool {
		_, hasStop := tt.Access("停止 fixer")
		_, hasRetry := tt.Access("重试 fixer")
		_, hasSwitch := tt.Access("换预设续跑 fixer")
		_, hasSend := tt.Access("发送控制台指令 fixer")
		return wb.focusedWorkerID == "w_fixer" && tt.HasText("请修复空订单空行和 CSV 引号转义。") &&
			!hasStop && !hasRetry && !hasSwitch && !hasSend
	})

	if err := tt.Click("性能基准回归"); err != nil {
		t.Fatalf("select task_bench: %v", err)
	}
	waitUI(t, tt, "task_bench active", func() bool {
		return wb.uiSnap != nil && wb.uiSnap.Task.ID == "task_bench"
	})
	if err := tt.Click("协作"); err != nil {
		t.Fatalf("open Swarm for task_bench: %v", err)
	}
	if err := tt.Click("Board"); err != nil {
		t.Fatalf("open task_bench Board: %v", err)
	}
	if err := tt.Click("审批与合入策略"); err != nil {
		t.Fatalf("open task_bench policy: %v", err)
	}
	if err := tt.Click("取消协作 task_bench"); err != nil {
		t.Fatalf("click 取消协作 task_bench: %v", err)
	}
	waitUI(t, tt, "cancel task confirmation dialog shown", func() bool {
		return tt.HasText("确认取消协作？") && tt.HasText("确认取消")
	})
	if err := tt.Click("确认取消"); err != nil {
		t.Fatalf("confirm cancel task_bench: %v", err)
	}
	waitUI(t, tt, "task_bench cancelled", func() bool {
		daemon.mu.Lock()
		cancelled := len(daemon.cancelledTasks) == 1 && daemon.cancelledTasks[0] == "task_bench"
		daemon.mu.Unlock()
		return cancelled && wb.uiSnap != nil && wb.uiSnap.Task.Status == protocol.TaskCancelled
	})
}

func TestTerminalLaunchProjectGrouping(t *testing.T) {
	workspace := t.TempDir()
	t.Setenv("SHELL", "/bin/sh")
	cli := startLeadTestDaemon(t)
	ctx := context.Background()
	wb := NewWorkbench(cli, workspace, "")
	defer wb.DetachPTY()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	tt := ui.NewTester(wb.View, 1380, 800)
	visible := func(label string) bool {
		_, ok := tt.AccessByRole(ui.RoleButton, label)
		return ok
	}
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %q: %v (visible %q)", label, err, tt.Texts())
		}
	}
	waitUI(t, tt, "the empty workbench shows the terminal sidebar", func() bool {
		return visible("文件") && visible("新建项目") && visible("打开命令面板") && wb.uiActiveTabID == "" && wb.uiTaskID == "" && wb.uiTerm == nil
	})
	if visible("新建终端") || visible("在指定目录打开终端") || tt.HasText("本地多智能体协同工作台") || visible("新对话") || visible("终端操作") || tt.HasText("Swarm") {
		t.Fatalf("unexpected controls on the empty workbench: %q", tt.Texts())
	}

	// Both controls stay at the top right while the panel switches in place.
	openButton, ok := tt.Find("文件")
	if !ok {
		t.Fatal("missing Files toolbar button")
	}
	click("文件")
	tt.Advance(time.Second)
	waitUI(t, tt, "Files opens from the empty toolbar", func() bool {
		fileButton, ok := tt.Find("文件")
		_, split := tt.Find("调整侧栏宽度")
		return ok && split && wb.sideTab == sideTabFiles && wb.shouldShowInspector() &&
			fileButton.X > openButton.X-2 && fileButton.X < openButton.X+2
	})
	click("改动")
	waitUI(t, tt, "directly switch to changes", func() bool { return wb.shouldShowInspector() && wb.sideTab == sideTabDiff })
	click("改动")
	waitUI(t, tt, "clicking the selected control closes its pane", func() bool {
		return visible("文件") && visible("改动") && !wb.shouldShowInspector()
	})

	checkShell := func(previousID string) (protocol.AgentTab, string) {
		t.Helper()
		waitUI(t, tt, "new standalone terminal selected and attached", func() bool {
			active := wb.activeAgentTab()
			return wb.page == pageWorkbench && active != nil && active.ID != previousID &&
				wb.uiTaskID == "" && wb.uiSessionID != "" && wb.uiSessionID == active.PTYSessionID && wb.uiTerm != nil
		})
		if visible("终端操作") || !visible("文件") || tt.HasText("Swarm") || tt.HasText("开始对话") {
			t.Fatalf("standalone shell displayed unexpected controls: %q", tt.Texts())
		}
		sessionID := wb.uiSessionID
		tab, err := cli.GetAgentTab(ctx, wb.uiActiveTabID)
		if err != nil {
			t.Fatal(err)
		}
		session, err := cli.GetPTYSession(ctx, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		if tab.Provider != "shell" || tab.ActiveTaskID != "" || tab.Cwd != workspace || tab.PTYSessionID != sessionID ||
			session.TabID != tab.ID || session.TaskID != "" || session.Cwd != workspace || session.Status != protocol.PTYRunning ||
			!strings.HasPrefix(session.Command, "/bin/sh") {
			t.Fatalf("expected a standalone shell with a persisted PTY in %q, got %+v and %+v", workspace, tab, session)
		}
		return *tab, sessionID
	}

	wb.addProject(workspace)
	waitUI(t, tt, "registered project is visible before any terminal is opened", func() bool {
		return visible("在项目新建终端 " + workspace)
	})
	projectList, err := cli.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true})
	if err != nil || len(projectList.Workspaces) != 1 || len(projectList.Tasks) != 0 {
		t.Fatalf("adding a project should only register its workspace: %+v, %v", projectList, err)
	}
	if tabs, err := cli.ListAgentTabs(ctx, "", true); err != nil || len(tabs.Tabs) != 0 {
		t.Fatalf("adding a project created a terminal tab: %+v, %v", tabs, err)
	}
	if ptys, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{}); err != nil || len(ptys.Sessions) != 0 {
		t.Fatalf("adding a project started a PTY: %+v, %v", ptys, err)
	}
	click("在项目新建终端 " + workspace)
	first, firstSession := checkShell("")
	tt.Type("shell_tab_mark=42; printf 'initial-%s\\n' \"$shell_tab_mark\"")
	tt.Key(0, ui.KeyEnter)
	waitUI(t, tt, "the original shell accepted input before switching", func() bool {
		return wb.uiTerm != nil && strings.Contains(wb.uiTerm.Text(), "initial-42")
	})

	click("在项目新建终端 " + workspace)
	second, secondSession := checkShell(first.ID)
	if second.WorkspaceID != first.WorkspaceID || second.Title == first.Title || secondSession == firstSession {
		t.Fatalf("expected distinct terminals grouped under one project, got %+v and %+v", first, second)
	}
	if tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{}); err != nil || len(tasks.Tasks) != 0 {
		t.Fatalf("opening ordinary terminals created a task: %+v, %v", tasks, err)
	}
	other, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: t.TempDir(), Title: "其他项目的任务", LeadAgent: "shell",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "an unrelated project's task is visible", func() bool { return visible(other.Task.Title) })
	if wb.uiActiveTabID != second.ID || !visible("文件") || tt.HasText("Swarm") {
		t.Fatalf("the unrelated task changed terminal selection or exposed Swarm: %q", tt.Texts())
	}

	click("折叠项目 " + workspace)
	waitUI(t, tt, "collapsing the project hides both terminals and keeps the selected instance", func() bool {
		return visible("展开项目 "+workspace) && !visible(first.Title) && !visible(second.Title) &&
			wb.uiActiveTabID == second.ID && wb.uiSessionID == secondSession
	})
	tabButton, found := tt.AccessByRole(ui.RoleTab, first.Title)
	if !found {
		t.Fatal("collapsed project lost its toolbar terminal tab")
	}
	bounds := tabButton.Bounds
	tt.ClickAt(bounds.X+bounds.W/2, bounds.Y+bounds.H/2)
	waitUI(t, tt, "the first terminal reattaches to its original PTY", func() bool {
		return wb.uiActiveTabID == first.ID && wb.uiTaskID == "" && wb.uiSessionID == firstSession && wb.uiTerm != nil
	})
	tt.Type("printf 'launch-%s\\n' \"$shell_tab_mark\"")
	tt.Key(0, ui.KeyEnter)
	waitUI(t, tt, "new input reaches the original shell and reads its unexported state", func() bool {
		return wb.uiSessionID == firstSession && wb.uiTerm != nil && strings.Contains(wb.uiTerm.Text(), "launch-42")
	})
	if sessions, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{}); err != nil || len(sessions.Sessions) != 2 {
		t.Fatalf("expected one PTY per launch after switching terminals: %+v, %v", sessions, err)
	}
}

func TestConversationInspectorAndWorkerConsole(t *testing.T) {
	daemon := startTestDaemonServer(t)
	wsDir := t.TempDir()
	now := time.Now().UTC()
	soloTask := protocol.Task{
		ID: "task_solo", WorkspaceID: "ws_created", Title: "独立任务",
		LeadAgent: "shell", Status: protocol.TaskActive, CreatedAt: now, UpdatedAt: now,
	}
	daemon.mu.Lock()
	daemon.tasks = []protocol.Task{soloTask}
	daemon.snapshots = map[string]protocol.TaskSnapshot{
		soloTask.ID: {Task: soloTask, Workspace: protocol.Workspace{ID: "ws_created", RootPath: wsDir, CreatedAt: now}},
	}
	daemon.boards = make(map[string][]protocol.BoardPost)
	daemon.inboxes = make(map[string]protocol.InboxResponse)
	daemon.diffs = map[string][]protocol.BranchDiff{
		soloTask.ID: {{
			BranchName: "main",
			Stat:       " dirty.go | 1 +",
			Patch:      "--- a/dirty.go\n+++ b/dirty.go\n@@ -1 +1,2 @@\n existing line\n+dirty line\n",
		}},
	}
	daemon.mu.Unlock()

	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, wsDir, "/bin/sh")
	defer wb.DetachPTY()
	ctx := context.Background()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll failed: %v", err)
	}

	tt := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, tt, "solo task shows the sidebar toggle with the inspector collapsed", func() bool {
		_, canExpand := tt.Access("协作")
		return wb.uiTaskID == soloTask.ID && canExpand &&
			!wb.shouldShowInspector() && !tt.HasText("Members") && !tt.HasText("dirty.go")
	})
	if err := tt.Click("协作"); err != nil {
		t.Fatalf("open collaboration: %v", err)
	}
	waitUI(t, tt, "inspector expanded manually", func() bool {
		_, canCollapse := tt.Access("协作")
		return wb.shouldShowInspector() && tt.HasText("Board") && tt.HasText("Members") && tt.HasText("改动") && canCollapse
	})
	if err := tt.Click("改动"); err != nil {
		t.Fatalf("open the shared workspace Diff: %v", err)
	}
	waitUI(t, tt, "solo task shows the workspace patch on demand", func() bool {
		return tt.HasText("dirty.go") && tt.HasText("+dirty line")
	})
	if err := tt.Click("改动"); err != nil {
		t.Fatalf("close changes: %v", err)
	}
	waitUI(t, tt, "inspector collapsed manually", func() bool {
		_, canExpand := tt.Access("协作")
		return !wb.shouldShowInspector() && !tt.HasText("Members") && canExpand
	})

	// Open the member console from a collaborative conversation's Members tab.
	coopTask := protocol.Task{
		ID: "task_coop", WorkspaceID: "ws_created", Title: "协同重构认证",
		Goal: "拆分模块并验证", LeadAgent: protocol.AgentAntigravity, LeadProfile: "self",
		LeadApprovalMode: protocol.ApprovalLeadDelegated, AllowLeadMerge: true,
		Status: protocol.TaskActive, ReworkLimit: 3, CreatedAt: now, UpdatedAt: now,
	}
	coopWorker := protocol.Worker{
		ID: "w_coop_fixer", TaskID: "task_coop", Name: "fixer", Role: protocol.RoleFixer,
		ProfileID: "self", Driver: protocol.AgentAntigravity, BranchName: "swarm/task_coop/fixer",
		WorktreePath: "/var/swarx/worktrees/fixer", WorktreeScope: protocol.WorktreeIsolated,
		WorktreeMode: protocol.WorktreeOn, WorktreeRequested: protocol.WorktreeOn, WorktreeReason: protocol.WorktreeReasonModeOn,
		HeadSHA: "abc1234", Status: protocol.WorkerRunning, UpdatedAt: now,
	}
	reviewer := protocol.Worker{
		ID: "w_coop_reviewer", TaskID: "task_coop", Name: "reviewer", Role: protocol.RoleVerifier,
		ProfileID: "self", Driver: protocol.AgentAntigravity, Status: protocol.WorkerIdle,
		WorktreePath: wsDir, WorktreeScope: protocol.WorktreeShared, WorktreeMode: protocol.WorktreeAuto,
		WorktreeReason:  protocol.WorktreeReasonAutoVerifier,
		TaskRootGitKind: protocol.TaskRootGitLinkedWorktree, TaskRootBranch: "task-base",
	}
	daemon.mu.Lock()
	daemon.tasks = append([]protocol.Task{coopTask}, daemon.tasks...)
	daemon.snapshots["task_coop"] = protocol.TaskSnapshot{
		Task:      coopTask,
		Workspace: protocol.Workspace{ID: "ws_created", RootPath: wsDir, CreatedAt: now},
		Workers:   []protocol.Worker{coopWorker, reviewer},
	}
	daemon.boards["task_coop"] = []protocol.BoardPost{
		{
			ID: "b1", TaskID: "task_coop", Seq: 1, AuthorID: protocol.MemberLead,
			Kind: protocol.PostBrief, Recipients: []string{"fixer"}, Body: "请重构 token 刷新逻辑", CreatedAt: now,
		},
	}
	daemon.mu.Unlock()

	wb.mu.Lock()
	wb.store.activities["task_coop"] = []protocol.WorkerActivityEvent{
		{TaskID: "task_coop", WorkerID: "w_coop_fixer", WorkerName: "fixer", Kind: "tool_call", ToolName: "read_file", Text: "步骤1：读取 auth.go 源码", Timestamp: now},
		{TaskID: "task_coop", WorkerID: "w_coop_fixer", WorkerName: "fixer", Kind: "tool_call", ToolName: "edit_file", Text: "步骤2：修复并发刷新锁", Timestamp: now},
		{TaskID: "task_coop", WorkerID: "w_coop_fixer", WorkerName: "fixer", Kind: "tool_call", ToolName: "go_test", Text: "步骤3：运行认证包测试", Timestamp: now},
	}
	wb.mu.Unlock()

	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll with coop task failed: %v", err)
	}
	waitUI(t, tt, "task_coop visible in left rail", func() bool {
		return tt.HasText("协同重构认证")
	})
	if err := tt.Click("协同重构认证"); err != nil {
		t.Fatalf("select task_coop: %v", err)
	}
	waitUI(t, tt, "collaborative conversation opens Swarm", func() bool {
		return wb.uiTaskID == "task_coop" && wb.shouldShowInspector() && tt.HasText("Members")
	})

	if err := tt.Click("Members"); err != nil {
		t.Fatalf("open collaborative conversation Members: %v", err)
	}
	if err := tt.Click("成员 @fixer task_coop"); err != nil {
		t.Fatalf("click @fixer row: %v", err)
	}
	waitUI(t, tt, "center pane switched to full @fixer execution console", func() bool {
		return wb.focusedWorkerID == "w_coop_fixer" &&
			tt.HasText("回到主终端") &&
			tt.HasText("成员独立工作树") &&
			tt.HasText("成员指定 on · 设置为独立工作树") &&
			tt.HasText("完整执行流与工具调用（3 条）") &&
			tt.HasText("步骤1：读取 auth.go 源码") &&
			tt.HasText("步骤2：修复并发刷新锁") &&
			tt.HasText("步骤3：运行认证包测试") &&
			tt.HasText("请重构 token 刷新逻辑")
	})

	// Send direct instruction from the Worker Console bottom bar.
	if err := tt.Click("向成员发指令 fixer"); err != nil {
		t.Fatalf("click worker console input: %v", err)
	}
	tt.Type("顺便检查 refresh token 过期边界")
	if err := tt.Click("发送控制台指令 fixer"); err != nil {
		t.Fatalf("click send console command: %v", err)
	}
	waitUI(t, tt, "direct worker console instruction posted", func() bool {
		daemon.mu.Lock()
		n := len(daemon.boardPosts)
		var posted protocol.PostMessageRequest
		if n > 0 {
			posted = daemon.boardPosts[n-1]
		}
		daemon.mu.Unlock()
		return n == 1 && len(posted.Recipients) == 1 && posted.Recipients[0] == "fixer" &&
			posted.Body == "顺便检查 refresh token 过期边界" &&
			tt.HasText("顺便检查 refresh token 过期边界")
	})

	if err := tt.Click("成员 @reviewer task_coop"); err != nil {
		t.Fatalf("click @reviewer row: %v", err)
	}
	waitUI(t, tt, "shared member shows its own directory and decision", func() bool {
		return wb.focusedWorkerID == reviewer.ID && tt.HasText("共享任务目录") &&
			tt.HasText("继承任务的 auto · 验证员需要查看任务目录中的改动") &&
			tt.HasText("派工时的任务根目录 · Git linked worktree · 分支 task-base") &&
			!tt.HasText("成员指定 on · 设置为独立工作树")
	})
	if err := tt.Click("运行详情"); err != nil {
		t.Fatalf("open working directory details: %v", err)
	}
	waitUI(t, tt, "shared worktree path shown in member details", func() bool {
		return tt.HasText("工作目录: " + shortenHomePath(wsDir))
	})

	// Return to foreground lead terminal.
	if err := tt.Click("回到主终端"); err != nil {
		t.Fatalf("click 回到主终端: %v", err)
	}
	waitUI(t, tt, "center pane returned to foreground terminal", func() bool {
		return wb.focusedWorkerID == "" && !tt.HasText("完整执行流与工具调用")
	})
}

func TestSSEReconnectResumesWithLastEventID(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll failed: %v", err)
	}

	sseDone := make(chan struct{})
	go func() {
		defer close(sseDone)
		wb.RunEventLoop(ctx)
	}()

	tt := ui.NewTester(wb.View, 1380, 800)
	waitUI(t, tt, "initial SSE subscription recorded", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.sseLastEventIDs) == 1 && len(daemon.sseClients) == 1
	})
	daemon.mu.Lock()
	if got := daemon.sseLastEventIDs[0]; got != "" {
		daemon.mu.Unlock()
		t.Fatalf("expected empty initial Last-Event-ID, got %q", got)
	}
	healthBefore := daemon.healthCalls
	daemon.mu.Unlock()

	now := time.Now().UTC()
	act1, _ := json.Marshal(protocol.WorkerActivityEvent{
		TaskID:     "task_csv",
		WorkerID:   "w_fixer",
		WorkerName: "fixer",
		Kind:       "tool_call",
		ToolName:   "read_file",
		Text:       "初始SSE事件1",
		Timestamp:  now,
	})
	daemon.broadcastSSE(protocol.StreamEvent{
		ID:        "1",
		Type:      protocol.StreamWorkerActivity,
		TaskID:    "task_csv",
		Timestamp: now,
		Payload:   act1,
	})

	waitUI(t, tt, "event 1 received before disconnect", func() bool {
		wb.mu.Lock()
		defer wb.mu.Unlock()
		for _, a := range wb.store.activities["task_csv"] {
			if a.Text == "初始SSE事件1" {
				return true
			}
		}
		return false
	})

	// Drop active SSE connections and queue a missed event + task update while disconnected.
	daemon.dropSSEClients()
	act2, _ := json.Marshal(protocol.WorkerActivityEvent{
		TaskID:     "task_csv",
		WorkerID:   "w_fixer",
		WorkerName: "fixer",
		Kind:       "tool_call",
		ToolName:   "go_test",
		Text:       "断线重连补发事件2",
		Timestamp:  now.Add(time.Second),
	})
	daemon.appendSSEHistory(protocol.StreamEvent{
		ID:        "2",
		Type:      protocol.StreamWorkerActivity,
		TaskID:    "task_csv",
		Timestamp: now.Add(time.Second),
		Payload:   act2,
	})
	daemon.mu.Lock()
	snap := daemon.snapshots["task_csv"]
	snap.Task.Title = "重连刷新后标题"
	daemon.snapshots["task_csv"] = snap
	daemon.tasks[0] = snap.Task
	daemon.mu.Unlock()

	waitUI(t, tt, "SSE reconnected with Last-Event-ID=1, refreshed state, and replayed event 2", func() bool {
		daemon.mu.Lock()
		nIDs := len(daemon.sseLastEventIDs)
		var secondID string
		if nIDs >= 2 {
			secondID = daemon.sseLastEventIDs[1]
		}
		refreshed := daemon.healthCalls > healthBefore
		daemon.mu.Unlock()

		wb.mu.Lock()
		var gotMissed bool
		for _, a := range wb.store.activities["task_csv"] {
			if a.Text == "断线重连补发事件2" {
				gotMissed = true
				break
			}
		}
		wb.mu.Unlock()

		return nIDs >= 2 && secondID == "1" && refreshed && gotMissed && tt.HasText("重连刷新后标题")
	})

	// Verify Last-Event-ID advances again to the latest replayed/received event ID ("2").
	daemon.dropSSEClients()
	waitUI(t, tt, "third SSE connection carried Last-Event-ID=2", func() bool {
		daemon.mu.Lock()
		defer daemon.mu.Unlock()
		return len(daemon.sseLastEventIDs) >= 3 && daemon.sseLastEventIDs[2] == "2"
	})

	cancel()
	<-sseDone
}

func TestBoardSeqRenderingAndDiffVerificationJump(t *testing.T) {
	daemon := startTestDaemonServer(t)
	now := time.Now().UTC()

	daemon.mu.Lock()
	snap := daemon.snapshots["task_csv"]
	snap.PendingPermissions = nil
	snap.Workers = append(snap.Workers, protocol.Worker{
		ID: "w_other", TaskID: "task_csv", Name: "other", Role: protocol.RoleFixer,
		ProfileID: "self", Driver: "agy", BranchName: "swarm/task_csv/other",
		HeadSHA: "2222222bbbbbbb", Status: protocol.WorkerIdle, UpdatedAt: now,
	})
	daemon.snapshots["task_csv"] = snap

	inbox := daemon.inboxes["task_csv"]
	inbox.UnreadPosts = nil
	inbox.PendingClarifications = make([]protocol.BoardPost, 0)
	daemon.inboxes["task_csv"] = inbox

	daemon.diffs["task_csv"] = append(daemon.diffs["task_csv"], protocol.BranchDiff{
		WorkerID:     "w_other",
		WorkerName:   "other",
		BranchName:   "swarm/task_csv/other",
		BaseSHA:      "1111111aaaaaaa",
		HeadSHA:      "2222222bbbbbbb",
		ChangedFiles: []string{"other.go"},
		Patch:        "--- a/other.go\n+++ b/other.go\n@@ -1 +1 @@\n-old\n+new\n",
	})

	posts := []protocol.BoardPost{
		{
			ID: "p1", TaskID: "task_csv", Seq: 1, AuthorID: protocol.MemberLead,
			Kind: protocol.PostBrief, Recipients: []string{"fixer"}, Body: "初始派工指令", CreatedAt: now,
		},
		{
			ID: "p2", TaskID: "task_csv", Seq: 2, AuthorID: "fixer",
			Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier"}, RefSHA: "9f1c2ab0000001",
			Body: "已完成修复并提交送验",
			Metadata: map[string]any{
				"author_worker_id":   "w_fixer",
				"author_worker_name": "fixer",
				"worktree_path":      "/tmp/wt/fixer-p01",
				"sample_paths":       []any{"testdata/empty.csv", "testdata/quote.csv"},
				"verify_commands":    []any{"CGO_ENABLED=0 go test ./..."},
			},
			CreatedAt: now,
		},
	}
	// Add filler posts so #2 sits below the initial Board viewport fold.
	for seq := int64(3); seq <= 12; seq++ {
		posts = append(posts, protocol.BoardPost{
			ID: fmt.Sprintf("p%d", seq), TaskID: "task_csv", Seq: seq,
			AuthorID: protocol.MemberLead, Kind: protocol.PostProgress,
			Body: fmt.Sprintf("进度同步记录 %d：多行说明以拉长消息板内容\n第二行状态详情 %d", seq, seq), CreatedAt: now,
		})
	}
	posts = append(posts,
		protocol.BoardPost{
			ID: "p13", TaskID: "task_csv", Seq: 13, AuthorID: "verifier",
			Kind: protocol.PostVerifyPass, Recipients: []string{protocol.MemberLead}, RefSHA: "9f1c2ab0000001",
			Body: "全部 CSV 用例验证通过",
			Metadata: map[string]any{
				"target_worker_id":   "w_fixer",
				"target_worker_name": "fixer",
				"submit_post_seq":    float64(2),
			},
			CreatedAt: now,
		},
		protocol.BoardPost{
			ID: "p14", TaskID: "task_csv", Seq: 14, AuthorID: "other",
			Kind: protocol.PostSubmitVerify, Recipients: []string{"verifier"}, RefSHA: "2222222bbbbbbb",
			Body: "other 分支送验", CreatedAt: now,
		},
		protocol.BoardPost{
			ID: "p15", TaskID: "task_csv", Seq: 15, AuthorID: "verifier",
			Kind: protocol.PostVerifyFail, Recipients: []string{"other"}, RefSHA: "2222222bbbbbbb",
			Body: "other 分支边界测试失败",
			Metadata: map[string]any{
				"target_worker_id":   "w_other",
				"target_worker_name": "other",
				// Omit submit_post_seq intentionally to exercise worker_id + ref_sha fallback.
			},
			CreatedAt: now,
		},
	)
	daemon.boards["task_csv"] = posts
	daemon.mu.Unlock()

	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll failed: %v", err)
	}

	tt := ui.NewTester(wb.View, 1380, 680)
	waitUI(t, tt, "board posts with #seq and submit metadata rendered", func() bool {
		return tt.HasText("#15") && tt.HasText("#13") && tt.HasText("原送验 #2") &&
			tt.HasText("工作副本: /tmp/wt/fixer-p01") &&
			tt.HasText("样本: testdata/empty.csv, testdata/quote.csv") &&
			tt.HasText("复验命令: CGO_ENABLED=0 go test ./...")
	})

	// Switch to Diff tab, select fixer branch, and jump to submit post #2.
	if err := tt.Click("改动"); err != nil {
		t.Fatalf("open Diff tab: %v", err)
	}
	if err := tt.Click("切换分支 Diff swarm/task_csv/fixer"); err != nil {
		t.Fatalf("select fixer branch pill: %v", err)
	}
	waitUI(t, tt, "diff verification jump buttons rendered for fixer", func() bool {
		return tt.HasText("验证通过 · @verifier") && tt.HasText("查看验收 #13") && tt.HasText("查看送验 #2")
	})
	if err := tt.Click("查看送验 #2"); err != nil {
		t.Fatalf("click 查看送验 #2: %v", err)
	}
	waitUI(t, tt, "jumped back to Board, highlighted #2, and scrolled it into view", func() bool {
		return wb.sideTab == sideTabBoard && wb.highlightedBoardSeq == 2 && wb.jumpBoardSeq == 0 && wb.boardScroll.Y > 0
	})

	// Jump from Diff tab to verification pass post #13.
	if err := tt.Click("改动"); err != nil {
		t.Fatalf("reopen Diff tab: %v", err)
	}
	if err := tt.Click("查看验收 #13"); err != nil {
		t.Fatalf("click 查看验收 #13: %v", err)
	}
	waitUI(t, tt, "jumped back to Board and highlighted #13", func() bool {
		return wb.sideTab == sideTabBoard && wb.highlightedBoardSeq == 13 && wb.jumpBoardSeq == 0
	})

	// Switch to other branch where submit_post_seq is omitted and verify fallback jump to #14.
	if err := tt.Click("改动"); err != nil {
		t.Fatalf("reopen Diff tab for fallback branch: %v", err)
	}
	if err := tt.Click("切换分支 Diff swarm/task_csv/other"); err != nil {
		t.Fatalf("select other branch pill: %v", err)
	}
	waitUI(t, tt, "fallback verification and submit jump buttons rendered for other", func() bool {
		return tt.HasText("验证失败 · @verifier") && tt.HasText("查看验收 #15") && tt.HasText("查看送验 #14")
	})
	if err := tt.Click("查看送验 #14"); err != nil {
		t.Fatalf("click fallback 查看送验 #14: %v", err)
	}
	waitUI(t, tt, "fallback jump switched to Board and highlighted #14", func() bool {
		return wb.sideTab == sideTabBoard && wb.highlightedBoardSeq == 14 && wb.jumpBoardSeq == 0
	})
}

func TestMemberRuntimeStateDisplay(t *testing.T) {
	daemon := startTestDaemonServer(t)
	actTime := time.Date(2026, 11, 23, 10, 15, 30, 0, time.UTC)

	daemon.mu.Lock()
	snap := daemon.snapshots["task_csv"]
	snap.WorkerStates = []protocol.WorkerRuntimeState{
		{
			WorkerID:             "w_fixer",
			WorkerName:           "fixer",
			LastActivityAt:       &actTime,
			Cursor:               protocol.MemberCursor{TaskID: "task_csv", MemberID: "fixer", LastReadSeq: 5, LastProcessedSeq: 4},
			WaitingOn:            "verifier",
			UnverifiedSubmitSeq:  2,
			UnverifiedSubmitSHA:  "9f1c2ab0000001",
			AssignedVerifierName: "verifier",
		},
	}
	daemon.snapshots["task_csv"] = snap
	daemon.mu.Unlock()

	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatalf("RefreshAll failed: %v", err)
	}

	tt := ui.NewTester(wb.View, 1380, 800)
	if err := tt.Click("Members"); err != nil {
		t.Fatalf("open Members tab: %v", err)
	}
	wantClock := actTime.Local().Format("15:04:05")
	waitUI(t, tt, "member row shows identity, status, and WaitingOn", func() bool {
		return tt.HasText("@fixer") &&
			tt.HasText("等待 @verifier")
	})

	if err := tt.Click("成员 @fixer task_csv"); err != nil {
		t.Fatalf("open fixer worker console: %v", err)
	}
	waitUI(t, tt, "worker console shows runtime summary and collapsible details", func() bool {
		return wb.focusedWorkerID == "w_fixer" &&
			tt.HasText("待验收送验 #2") &&
			tt.HasText("运行详情")
	})
	if tt.HasText("游标 5/4") {
		t.Fatalf("expected 游标 5/4 to be collapsed under 运行详情 initially")
	}
	if err := tt.Click("运行详情"); err != nil {
		t.Fatalf("expand 运行详情 in worker console: %v", err)
	}
	tt.Advance(250 * time.Millisecond)
	waitUI(t, tt, "worker console shows expanded runtime state details", func() bool {
		return tt.HasText("游标 5/4") &&
			tt.HasText("验证: @verifier") &&
			tt.HasText("最近活动: "+wantClock)
	})

	if err := tt.Click("待验收送验 #2"); err != nil {
		t.Fatalf("click 待验收送验 #2: %v", err)
	}
	waitUI(t, tt, "console submit link jumps to #2 on Board", func() bool {
		return wb.sideTab == sideTabBoard && wb.highlightedBoardSeq == 2
	})
}
