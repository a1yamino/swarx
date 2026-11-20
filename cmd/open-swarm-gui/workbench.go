package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/a1yamino/open-swarm/internal/protocol"
)

const (
	sideTabActivity    = 0
	sideTabBoard       = 1
	sideTabDiff        = 2
	sideTabPermissions = 3
	sideTabInbox       = 4

	defaultRailWidth  = 272
	defaultSplitWidth = 540

	maxActivityEntries = 200
)

// NotifyFunc delivers a desktop notification when supported (injected by main
// inside App.WhenReady so tests and unbundled binaries never hit needsApp).
type NotifyFunc func(id, title, subtitle, body string)

type railWorkerVM struct {
	Worker     protocol.Worker
	EnvBadge   string
	Branch     string
	DiffStats  DiffLineStats
	ToolAction string
	Attention  *AttentionItem
}

type railTaskVM struct {
	Task       protocol.Task
	EnvBadge   string
	Branch     string
	DiffStats  DiffLineStats
	ToolAction string
	Attention  *AttentionItem
	Workers    []railWorkerVM
}

type workbenchStore struct {
	connected    bool
	connError    string
	daemonInfo   protocol.HealthResponse
	tasks        []protocol.Task
	activeTaskID string
	snapshots    map[string]protocol.TaskSnapshot
	boards       map[string][]protocol.BoardPost
	inboxes      map[string]protocol.InboxResponse
	diffs        map[string][]protocol.BranchDiff
	profiles     []protocol.ProfileView
	activities   map[string][]protocol.WorkerActivityEvent
	escalations  map[string]int64 // taskID -> board seq of live SSE escalation (0 if seq unknown)
	ptySessions  []protocol.PTYSession
	prevMode     map[string]protocol.ApprovalMode

	attachedSessionID string
	attachedTerm      *terminal.Terminal
	attachedConn      *remotePTYConn

	lastNotice string
	libPath    string
	notifyCap  bool
}

// Workbench holds the state and MyGo UI rendering tree for the Open Swarm
// native desktop workbench.
type Workbench struct {
	client       *DaemonClient
	workspaceDir string
	defaultCmd   string

	mu         sync.Mutex
	store      workbenchStore
	invalidate func()
	notifyFn   NotifyFunc

	// UI-thread-only state (accessed exclusively inside View).
	railW        float32
	splitW       float32
	sideTab      int
	alwaysAllow  bool
	mdOpts       markdown.Options
	switchChoice map[string]string // workerID -> selected profile ID
	replyDrafts  map[string]string // postID -> draft reply text

	uiConnected      bool
	uiConnError      string
	uiTasks          []protocol.Task
	uiRailTasks      []railTaskVM
	uiAttentionQueue []AttentionItem
	uiTaskID         string
	uiSnap           *protocol.TaskSnapshot
	uiBoard          []protocol.BoardPost
	uiInbox          protocol.InboxResponse
	uiDiffs          []protocol.BranchDiff
	uiProfiles       []protocol.ProfileView
	uiActivities     []protocol.WorkerActivityEvent
	uiSessions       []protocol.PTYSession
	uiTerm           *terminal.Terminal
	uiConn           *remotePTYConn
	uiSessionID      string
	uiNotice         string
	uiLibPath        string
	uiNotifyCap      bool
}

func NewWorkbench(client *DaemonClient, workspaceDir, defaultCmd string) *Workbench {
	return &Workbench{
		client:       client,
		workspaceDir: workspaceDir,
		defaultCmd:   defaultCmd,
		railW:        defaultRailWidth,
		splitW:       defaultSplitWidth,
		mdOpts:       markdown.Options{WrapCode: true},
		switchChoice: make(map[string]string),
		replyDrafts:  make(map[string]string),
		store: workbenchStore{
			snapshots:   make(map[string]protocol.TaskSnapshot),
			boards:      make(map[string][]protocol.BoardPost),
			inboxes:     make(map[string]protocol.InboxResponse),
			diffs:       make(map[string][]protocol.BranchDiff),
			activities:  make(map[string][]protocol.WorkerActivityEvent),
			escalations: make(map[string]int64),
			prevMode:    make(map[string]protocol.ApprovalMode),
		},
	}
}

func (w *Workbench) SetCallbacks(invalidate func(), notify NotifyFunc) {
	w.mu.Lock()
	w.invalidate = invalidate
	w.notifyFn = notify
	w.mu.Unlock()
}

func (w *Workbench) SetRuntimeInfo(libPath string, notificationsSupported bool) {
	w.mu.Lock()
	w.store.libPath = libPath
	w.store.notifyCap = notificationsSupported
	w.mu.Unlock()
	w.requestRedraw()
}

func (w *Workbench) requestRedraw() {
	w.mu.Lock()
	fn := w.invalidate
	w.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (w *Workbench) sendNotification(id, title, subtitle, body string) {
	w.mu.Lock()
	fn := w.notifyFn
	w.mu.Unlock()
	if fn != nil {
		fn(id, title, subtitle, body)
	}
}

func (w *Workbench) setNotice(msg string) {
	w.mu.Lock()
	w.store.lastNotice = msg
	w.mu.Unlock()
	w.requestRedraw()
}

// RefreshAll synchronizes health, tasks, profiles, PTY sessions, and live rail
// snapshots/diffs/inboxes across all tasks from open-swarmd.
func (w *Workbench) RefreshAll(ctx context.Context) error {
	health, err := w.client.Health(ctx)
	if err != nil {
		w.mu.Lock()
		w.store.connected = false
		w.store.connError = err.Error()
		w.mu.Unlock()
		w.requestRedraw()
		return err
	}

	tasks, err := w.client.ListTasks(ctx)
	if err != nil {
		w.setNotice(fmt.Sprintf("拉取任务列表失败: %v", err))
		return err
	}
	sessions, _ := w.client.ListPTYSessions(ctx)

	w.mu.Lock()
	w.store.connected = true
	w.store.connError = ""
	w.store.daemonInfo = health
	w.store.tasks = tasks
	w.store.ptySessions = sessions
	activeID := w.store.activeTaskID
	if activeID == "" && len(tasks) > 0 {
		activeID = tasks[0].ID
		w.store.activeTaskID = activeID
	} else if activeID != "" {
		found := false
		for _, t := range tasks {
			if t.ID == activeID {
				found = true
				break
			}
		}
		if !found {
			if len(tasks) > 0 {
				activeID = tasks[0].ID
			} else {
				activeID = ""
			}
			w.store.activeTaskID = activeID
		}
	}
	w.mu.Unlock()

	// Refresh every task so the left vertical rail always shows live branch,
	// worktree/shared badges, +N/-M diff stats, tool actions, and Attention Rings
	// for background tasks as well as the active task.
	for _, task := range tasks {
		_ = w.refreshTaskDetails(ctx, task.ID, task.ID == activeID)
	}
	_ = w.EnsurePTYAttached(ctx, activeID)
	w.requestRedraw()
	return nil
}

// RefreshTask reloads snapshot, board, inbox, diff, and authorized profiles for taskID.
func (w *Workbench) RefreshTask(ctx context.Context, taskID string) error {
	return w.refreshTaskDetails(ctx, taskID, true)
}

func (w *Workbench) refreshTaskDetails(ctx context.Context, taskID string, loadProfiles bool) error {
	if taskID == "" {
		return nil
	}
	snap, err := w.client.GetTaskSnapshot(ctx, taskID)
	if err != nil {
		w.setNotice(fmt.Sprintf("拉取任务 %s 失败: %v", taskID, err))
		return err
	}
	boardResp, _ := w.client.ListBoard(ctx, taskID, 0)
	inboxResp, _ := w.client.GetInbox(ctx, taskID, protocol.MemberLead)
	diffResp, _ := w.client.GetDiff(ctx, taskID)

	var profResp protocol.ListProfilesResponse
	if loadProfiles {
		profResp, _ = w.client.ListProfiles(ctx, protocol.ListProfilesRequest{
			WorkspacePath: snap.Workspace.RootPath,
			TaskID:        taskID,
			LeadAgent:     snap.Task.LeadAgent,
		})
	}

	w.mu.Lock()
	w.store.snapshots[taskID] = snap
	w.store.boards[taskID] = boardResp.Posts
	w.store.inboxes[taskID] = inboxResp
	w.store.diffs[taskID] = diffResp.Diffs
	for i := range w.store.tasks {
		if w.store.tasks[i].ID == taskID {
			w.store.tasks[i] = snap.Task
			break
		}
	}
	if snap.Task.Status.Terminal() {
		delete(w.store.escalations, taskID)
	} else {
		boardEsc, escSeq, _, boardResolved, resolvedSeq := boardEscalationState(boardResp.Posts)
		if boardEsc {
			if cur, ok := w.store.escalations[taskID]; !ok || escSeq > cur {
				w.store.escalations[taskID] = escSeq
			}
		} else if boardResolved {
			if cur, ok := w.store.escalations[taskID]; ok && (cur <= 0 || resolvedSeq == 0 || resolvedSeq >= cur) {
				delete(w.store.escalations, taskID)
			}
		}
	}
	if len(profResp.Profiles) > 0 {
		w.store.profiles = profResp.Profiles
	}
	if snap.Task.LeadApprovalMode != protocol.ApprovalAlwaysAllow && snap.Task.LeadApprovalMode.Valid() {
		w.store.prevMode[taskID] = snap.Task.LeadApprovalMode
	}
	w.mu.Unlock()
	w.requestRedraw()
	return nil
}

// EnsurePTYAttached connects the embedded Ghostty view to an existing running
// daemon PTY session for taskID (or any running session if none is bound to taskID).
func (w *Workbench) EnsurePTYAttached(ctx context.Context, taskID string) error {
	sessions, err := w.client.ListPTYSessions(ctx)
	if err != nil {
		return err
	}

	var targetID string
	for _, s := range sessions {
		if s.Status == protocol.PTYRunning && taskID != "" && s.TaskID == taskID {
			targetID = s.ID
			break
		}
	}
	if targetID == "" {
		for _, s := range sessions {
			if s.Status == protocol.PTYRunning {
				targetID = s.ID
				break
			}
		}
	}

	w.mu.Lock()
	w.store.ptySessions = sessions
	alreadyAttached := targetID != "" && w.store.attachedSessionID == targetID && w.store.attachedTerm != nil
	w.mu.Unlock()

	if alreadyAttached || targetID == "" {
		return nil
	}
	return w.AttachPTYSession(ctx, targetID)
}

// StartAndAttachPTY requests open-swarmd to spawn a hosted foreground PTY
// session and attaches the local Ghostty terminal to it via Mirror.
func (w *Workbench) StartAndAttachPTY(ctx context.Context, taskID string) error {
	wsPath := w.workspaceDir
	w.mu.Lock()
	if snap, ok := w.store.snapshots[taskID]; ok && snap.Workspace.RootPath != "" {
		wsPath = snap.Workspace.RootPath
	}
	w.mu.Unlock()

	sess, err := w.client.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		WorkspacePath: wsPath,
		TaskID:        taskID,
		Command:       w.defaultCmd,
		Cwd:           wsPath,
		Cols:          100,
		Rows:          30,
	})
	if err != nil {
		w.setNotice(fmt.Sprintf("创建前台终端失败: %v", err))
		return err
	}
	return w.AttachPTYSession(ctx, sess.ID)
}

// AttachPTYSession detaches any previous client view and attaches to sessionID.
func (w *Workbench) AttachPTYSession(ctx context.Context, sessionID string) error {
	term, conn, err := attachRemoteTerminal(ctx, w.client, sessionID, func(code int) {
		w.setNotice(fmt.Sprintf("前台终端 %s 已退出 (code=%d)", sessionID, code))
	})
	if err != nil {
		w.setNotice(fmt.Sprintf("附着终端 %s 失败: %v", sessionID, err))
		return err
	}

	w.mu.Lock()
	oldTerm := w.store.attachedTerm
	oldConn := w.store.attachedConn
	w.store.attachedSessionID = sessionID
	w.store.attachedTerm = term
	w.store.attachedConn = conn
	w.store.lastNotice = fmt.Sprintf("已通过 Mirror 附着托管终端 %s", sessionID)
	w.mu.Unlock()

	if oldTerm != nil {
		_ = oldTerm.Close()
	}
	if oldConn != nil {
		_ = oldConn.Close()
	}
	w.requestRedraw()
	return nil
}

// DetachPTY closes ONLY this window's terminal view & socket connection; the
// daemon-hosted PTY process keeps running uninterrupted.
func (w *Workbench) DetachPTY() {
	w.mu.Lock()
	oldTerm := w.store.attachedTerm
	oldConn := w.store.attachedConn
	w.store.attachedTerm = nil
	w.store.attachedConn = nil
	w.store.attachedSessionID = ""
	w.mu.Unlock()

	if oldTerm != nil {
		_ = oldTerm.Close()
	}
	if oldConn != nil {
		_ = oldConn.Close()
	}
	w.requestRedraw()
}

// RunEventLoop subscribes to daemon SSE events with automatic backoff reconnect.
func (w *Workbench) RunEventLoop(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		err := w.client.SubscribeEvents(ctx, "", func(ev protocol.StreamEvent) {
			w.HandleStreamEvent(ctx, ev)
		})
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			w.mu.Lock()
			w.store.connected = false
			w.store.connError = err.Error()
			w.mu.Unlock()
			w.requestRedraw()
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(1500 * time.Millisecond):
			_ = w.RefreshAll(ctx)
		}
	}
}

// HandleStreamEvent applies an incoming SSE event to local state and triggers
// desktop notifications for high-attention events.
func (w *Workbench) HandleStreamEvent(ctx context.Context, ev protocol.StreamEvent) {
	switch ev.Type {
	case protocol.StreamKeepalive:
		return
	case protocol.StreamWorkerActivity:
		var act protocol.WorkerActivityEvent
		if json.Unmarshal(ev.Payload, &act) == nil {
			taskID := act.TaskID
			if taskID == "" {
				taskID = ev.TaskID
			}
			w.mu.Lock()
			list := append(w.store.activities[taskID], act)
			if len(list) > maxActivityEntries {
				list = append([]protocol.WorkerActivityEvent(nil), list[len(list)-maxActivityEntries:]...)
			}
			w.store.activities[taskID] = list
			w.mu.Unlock()
			w.requestRedraw()
		}
	case protocol.StreamBoardPosted:
		var post protocol.BoardPost
		if json.Unmarshal(ev.Payload, &post) == nil {
			taskID := post.TaskID
			if taskID == "" {
				taskID = ev.TaskID
			}
			w.mu.Lock()
			posts := w.store.boards[taskID]
			dup := false
			for _, existing := range posts {
				if existing.ID == post.ID && post.ID != "" {
					dup = true
					break
				}
			}
			if !dup {
				w.store.boards[taskID] = append(posts, post)
			}
			switch post.Kind {
			case protocol.PostEscalation:
				if cur, ok := w.store.escalations[taskID]; !ok || post.Seq >= cur {
					w.store.escalations[taskID] = post.Seq
				}
			case protocol.PostReply, protocol.PostVerifyPass:
				if cur, ok := w.store.escalations[taskID]; ok && (cur <= 0 || post.Seq == 0 || post.Seq >= cur) {
					delete(w.store.escalations, taskID)
				}
			}
			w.mu.Unlock()
			w.requestRedraw()
		}
		if ev.TaskID != "" {
			go func() {
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				_ = w.RefreshTask(rctx, ev.TaskID)
			}()
		}
	case protocol.StreamWaitEvent:
		var we protocol.WaitEvent
		if json.Unmarshal(ev.Payload, &we) == nil {
			if we.Type == protocol.EventReworkEscalated && we.TaskID != "" {
				escSeq := we.Seq
				if we.Rework != nil && we.Rework.EscalationPost > 0 {
					escSeq = we.Rework.EscalationPost
				}
				w.mu.Lock()
				if cur, ok := w.store.escalations[we.TaskID]; !ok || escSeq >= cur {
					w.store.escalations[we.TaskID] = escSeq
				}
				w.mu.Unlock()
			}
			w.notifyWaitEvent(we)
		}
		go func() {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			_ = w.RefreshAll(rctx)
		}()
	case protocol.StreamPermissionUpdated:
		var perm protocol.PermissionRequest
		if json.Unmarshal(ev.Payload, &perm) == nil && perm.Decision == protocol.DecisionPending {
			w.sendNotification(
				"perm-"+perm.ID,
				"Open Swarm 权限待确认",
				perm.ToolName,
				perm.CommandOrPath,
			)
		}
		if ev.TaskID != "" {
			go func() {
				rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				_ = w.RefreshTask(rctx, ev.TaskID)
			}()
		}
	default:
		go func() {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if ev.TaskID != "" {
				_ = w.RefreshTask(rctx, ev.TaskID)
			} else {
				_ = w.RefreshAll(rctx)
			}
		}()
	}
}

func (w *Workbench) notifyWaitEvent(we protocol.WaitEvent) {
	switch we.Type {
	case protocol.EventPermissionRequested:
		body := we.Summary
		if we.Permission != nil {
			body = fmt.Sprintf("%s: %s", we.Permission.ToolName, we.Permission.CommandOrPath)
		}
		w.sendNotification("wait-perm-"+we.TaskID, "Open Swarm 权限审批", we.WorkerName, body)
	case protocol.EventClarificationRequested:
		w.sendNotification("wait-clarify-"+we.TaskID, "Open Swarm 设计问题待答复", we.WorkerName, we.Summary)
	case protocol.EventReworkEscalated:
		w.sendNotification("wait-rework-"+we.TaskID, "Open Swarm 返工熔断升级", we.WorkerName, we.Summary)
	case protocol.EventMergeConflict:
		w.sendNotification("wait-merge-"+we.TaskID, "Open Swarm 合并暂停", we.WorkerName, we.Summary)
	case protocol.EventReadyForLead:
		w.sendNotification("wait-ready-"+we.TaskID, "Open Swarm 验证通过待终审", we.WorkerName, we.Summary)
	}
}

// syncUIState copies thread-safe snapshots from w.store into UI-thread fields
// and builds the left vertical rail + global attention jump queue for this frame.
func (w *Workbench) syncUIState() {
	w.mu.Lock()
	defer w.mu.Unlock()

	w.uiConnected = w.store.connected
	w.uiConnError = w.store.connError
	w.uiTasks = slices.Clone(w.store.tasks)
	w.uiTaskID = w.store.activeTaskID
	w.uiProfiles = slices.Clone(w.store.profiles)
	w.uiSessions = slices.Clone(w.store.ptySessions)
	w.uiTerm = w.store.attachedTerm
	w.uiConn = w.store.attachedConn
	w.uiSessionID = w.store.attachedSessionID
	w.uiNotice = w.store.lastNotice
	w.uiLibPath = w.store.libPath
	w.uiNotifyCap = w.store.notifyCap

	rail := make([]railTaskVM, 0, len(w.uiTasks))
	var attnQueue []AttentionItem

	for _, task := range w.uiTasks {
		var snapPtr *protocol.TaskSnapshot
		if s, ok := w.store.snapshots[task.ID]; ok {
			sCopy := s
			sCopy.Workers = slices.Clone(s.Workers)
			sCopy.PendingPermissions = slices.Clone(s.PendingPermissions)
			snapPtr = &sCopy
		}
		inbox := w.store.inboxes[task.ID]
		board := w.store.boards[task.ID]
		diffs := w.store.diffs[task.ID]
		acts := w.store.activities[task.ID]
		pendingPerms := collectPendingPerms(snapPtr, inbox)

		envBadge, branch := TaskWorkspaceEnv(task, snapPtr, diffs)
		diffStats := ComputeDiffStats(diffs)
		toolAction := ActiveTaskToolSummary(snapPtr, acts, pendingPerms)
		escSeq, escFlagged := w.store.escalations[task.ID]
		taskAttn := EvaluateTaskAttention(task, snapPtr, inbox, board, escFlagged, escSeq)
		if taskAttn != nil {
			attnQueue = append(attnQueue, *taskAttn)
		}

		var workerVMs []railWorkerVM
		if snapPtr != nil {
			workerVMs = make([]railWorkerVM, 0, len(snapPtr.Workers))
			for _, wk := range snapPtr.Workers {
				wEnv := "shared"
				if IsWorktreeWorker(wk) {
					wEnv = "worktree"
				}
				workerVMs = append(workerVMs, railWorkerVM{
					Worker:     wk,
					EnvBadge:   wEnv,
					Branch:     wk.BranchName,
					DiffStats:  WorkerDiffStats(wk, diffs),
					ToolAction: ActiveWorkerToolSummary(wk, acts, pendingPerms),
					Attention:  EvaluateWorkerAttention(task, wk, pendingPerms, inbox),
				})
			}
		}

		rail = append(rail, railTaskVM{
			Task:       task,
			EnvBadge:   envBadge,
			Branch:     branch,
			DiffStats:  diffStats,
			ToolAction: toolAction,
			Attention:  taskAttn,
			Workers:    workerVMs,
		})
	}

	slices.SortStableFunc(attnQueue, func(a, b AttentionItem) int {
		if a.Priority != b.Priority {
			if a.Priority < b.Priority {
				return -1
			}
			return 1
		}
		return strings.Compare(a.TaskID, b.TaskID)
	})
	w.uiRailTasks = rail
	w.uiAttentionQueue = attnQueue

	if snap, ok := w.store.snapshots[w.uiTaskID]; ok {
		snapCopy := snap
		snapCopy.Workers = slices.Clone(snap.Workers)
		snapCopy.PendingPermissions = slices.Clone(snap.PendingPermissions)
		w.uiSnap = &snapCopy
		w.alwaysAllow = snapCopy.Task.LeadApprovalMode == protocol.ApprovalAlwaysAllow
	} else {
		w.uiSnap = nil
		w.alwaysAllow = false
	}

	w.uiBoard = slices.Clone(w.store.boards[w.uiTaskID])
	inbox := w.store.inboxes[w.uiTaskID]
	inbox.UnreadPosts = slices.Clone(inbox.UnreadPosts)
	inbox.PendingPermissions = slices.Clone(inbox.PendingPermissions)
	inbox.WaitingMerge = slices.Clone(inbox.WaitingMerge)
	w.uiInbox = inbox
	w.uiDiffs = slices.Clone(w.store.diffs[w.uiTaskID])
	w.uiActivities = slices.Clone(w.store.activities[w.uiTaskID])
}

func (w *Workbench) runAction(fn func(ctx context.Context)) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		fn(ctx)
	}()
}

// selectTask switches the active task and triggers async refresh + PTY attach.
func (w *Workbench) selectTask(taskID string) {
	if taskID == "" {
		return
	}
	w.mu.Lock()
	changed := w.store.activeTaskID != taskID
	w.store.activeTaskID = taskID
	w.mu.Unlock()
	if changed {
		w.runAction(func(ctx context.Context) {
			_ = w.RefreshTask(ctx, taskID)
			_ = w.EnsurePTYAttached(ctx, taskID)
		})
	}
}

// jumpToAttention switches directly to the blocked task AND focuses the exact
// right-side action tab that resolves the blocking state.
func (w *Workbench) jumpToAttention(item AttentionItem) {
	w.sideTab = item.TargetTab
	w.selectTask(item.TaskID)
	w.setNotice(fmt.Sprintf("已跳至阻塞项: %s · %s", item.TaskTitle, item.Badge))
}

func attentionColor(t *ui.Theme, sev AttentionSeverity) ui.Color {
	if sev == SeverityDanger {
		return t.Danger
	}
	return t.Warning
}

func attentionTextColor(t *ui.Theme, sev AttentionSeverity) ui.Color {
	if sev == SeverityDanger {
		return t.AccentText
	}
	return t.Background
}

// View renders the full native MyGo desktop workbench with a cmux-inspired
// left vertical task & member rail, center embedded Ghostty terminal, and
// right-side inspector panel.
func (w *Workbench) View(c *ui.Context) {
	w.syncUIState()
	t := c.Theme()

	ui.Column(c).Fill().Background(t.Background).Children(func() {
		w.renderTopBar(c)

		ui.Split(c, &w.railW, func() {
			w.renderLeftRail(c)
		}, func() {
			ui.Split(c, &w.splitW, func() {
				w.renderTerminalPane(c)
			}, func() {
				w.renderSidePanel(c)
			}).SplitReset(defaultSplitWidth).Fill()
		}).SplitReset(defaultRailWidth).Grow(1).FillWidth()

		w.renderStatusBar(c)
	})
}

func (w *Workbench) renderTopBar(c *ui.Context) {
	t := c.Theme()
	ui.Row(c).Padding(8, 12).Gap(10).AlignItems(ui.Center).
		BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
		ui.Text(c, "Open Swarm").Bold().FontSize(14)

		if w.uiSnap != nil {
			ui.Text(c, "· "+w.uiSnap.Task.Title).FontSize(13).TextColor(t.TextMuted).SingleLine().Grow(1)
		} else {
			ui.Text(c, "多智能体原生工作台").FontSize(12).TextColor(t.TextMuted).SingleLine().Grow(1)
		}

		// Global one-click jump pill to the highest-priority blocking attention item.
		if len(w.uiAttentionQueue) > 0 {
			top := w.uiAttentionQueue[0]
			ringCol := attentionColor(t, top.Severity)
			txtCol := attentionTextColor(t, top.Severity)
			cta := fmt.Sprintf("阻塞(%d) · %s: %s", len(w.uiAttentionQueue), top.TaskTitle, top.ActionLabel)
			if ui.Button(c.Key("global-jump"), cta).
				Label("跳至下一个阻塞项").
				Background(ringCol).
				TextColor(txtCol).
				Border(1, ringCol).
				Clicked() {
				w.jumpToAttention(top)
			}
		}

		if w.uiConnected {
			ui.Badge(c, "open-swarmd 已连接").Background(t.Success).TextColor(t.Background)
		} else {
			ui.Badge(c, "未连接 daemon").Background(t.Danger).TextColor(t.AccentText)
		}
		if ui.Button(c, "刷新").Clicked() {
			w.runAction(func(ctx context.Context) {
				_ = w.RefreshAll(ctx)
			})
		}
	})
}

// renderLeftRail renders the cmux-inspired left vertical task & worker rail
// with live Git branch, worktree/shared mode, +N/-M diff stats, active tool
// action summary, high-contrast Attention Ring, and one-click jump controls.
func (w *Workbench) renderLeftRail(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Fill().Background(t.Background).
		BorderWidth(0, 1, 0, 0).BorderColor(t.Border).Children(func() {
		// Rail header.
		ui.Row(c).Padding(8, 10).Gap(6).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			ui.Text(c, "任务与成员").Bold().FontSize(12).Grow(1)
			ui.Badge(c, fmt.Sprintf("%d", len(w.uiRailTasks)))
			if len(w.uiAttentionQueue) > 0 {
				top := w.uiAttentionQueue[0]
				ui.Badge(c, fmt.Sprintf("阻塞 %d", len(w.uiAttentionQueue))).
					Background(attentionColor(t, top.Severity)).
					TextColor(attentionTextColor(t, top.Severity))
			}
		})

		ui.Scroll(c).Grow(1).FillWidth().Padding(8).Children(func() {
			ui.Column(c).Gap(8).FillWidth().Children(func() {
				if len(w.uiRailTasks) == 0 {
					ui.Text(c, "暂无进行中任务").FontSize(12).TextColor(t.TextMuted)
					return
				}
				for _, vm := range w.uiRailTasks {
					w.renderRailTaskCard(c, vm)
				}
			})
		})
	})
}

func (w *Workbench) renderRailTaskCard(c *ui.Context, vm railTaskVM) {
	t := c.Theme()
	tc := c.Key("rail-task-" + vm.Task.ID)
	isActive := vm.Task.ID == w.uiTaskID

	card := ui.Column(tc).Padding(8).Radius(8).Gap(6).FillWidth()
	if isActive {
		card.Background(t.Surface)
	}
	// High-contrast Attention Ring when task or any worker is blocked.
	if vm.Attention != nil {
		ringCol := attentionColor(t, vm.Attention.Severity)
		card.Border(2, ringCol)
		if !isActive {
			card.Background(t.Surface)
		}
	} else if isActive {
		card.Border(1.5, t.Accent)
	} else {
		card.Border(1, t.Border)
	}

	card.Children(func() {
		// High-contrast Attention Ring banner + one-click jump CTA.
		if vm.Attention != nil {
			attn := *vm.Attention
			ringCol := attentionColor(t, attn.Severity)
			txtCol := attentionTextColor(t, attn.Severity)
			ui.Row(tc.Key("ring-bar")).Label("注意力环 "+vm.Task.ID).Padding(4, 6).Radius(5).Gap(6).AlignItems(ui.Center).
				Background(ringCol).FillWidth().Children(func() {
				ui.Text(tc.Key("ring-label"), "● "+attn.Badge).
					Bold().FontSize(11).TextColor(txtCol).SingleLine().Grow(1)
				if ui.Button(tc.Key("jump-btn"), attn.ActionLabel).
					Label("跳转处理 " + vm.Task.ID).
					Padding(2, 6).FontSize(11).Clicked() {
					w.jumpToAttention(attn)
				}
			})
		}

		// Clickable task title header (selects task without stealing clicks from sibling buttons).
		header := ui.ButtonBase(tc.Key("select")).Label(vm.Task.Title).
			Padding(2, 2).Radius(4).Gap(6).AlignItems(ui.Center).FillWidth()
		header.Children(func() {
			ui.Text(tc.Key("title"), vm.Task.Title).Bold().FontSize(12).SingleLine().Grow(1)
			stBadge := ui.Badge(tc.Key("status"), taskStatusLabel(vm.Task.Status))
			switch vm.Task.Status {
			case protocol.TaskWaitingConfirmation, protocol.TaskWaitingMerge:
				stBadge.Background(t.Warning).TextColor(t.Background)
			case protocol.TaskCompleted:
				stBadge.Background(t.Success).TextColor(t.Background)
			case protocol.TaskFailed:
				stBadge.Background(t.Danger).TextColor(t.AccentText)
			}
		})
		if header.Clicked() {
			w.selectTask(vm.Task.ID)
		}

		// Environment badges: worktree vs shared, Git branch, and +N / -M diff line stats.
		ui.Row(tc.Key("env-row")).Gap(4).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
			envBadge := ui.Badge(tc.Key("env"), vm.EnvBadge)
			if vm.EnvBadge == "worktree" {
				envBadge.Background(t.Accent).TextColor(t.AccentText)
			}
			if vm.Branch != "" {
				ui.Badge(tc.Key("branch"), truncateRunes(vm.Branch, 22))
			}
			if !vm.DiffStats.Empty() {
				ui.Badge(tc.Key("diffstat"), vm.DiffStats.Format())
			}
		})

		// Live active tool action summary.
		ui.Text(tc.Key("tool"), "动作: "+vm.ToolAction).FontSize(11).TextColor(t.TextMuted).SingleLine()

		// Nested worker rows inside the vertical rail.
		if len(vm.Workers) > 0 {
			ui.Column(tc.Key("workers")).Gap(4).Padding(4, 0, 0, 0).
				BorderWidth(1, 0, 0, 0).BorderColor(t.Border).FillWidth().Children(func() {
				for _, wvm := range vm.Workers {
					w.renderRailWorkerRow(tc, vm.Task, wvm)
				}
			})
		}
	})
}

func (w *Workbench) renderRailWorkerRow(c *ui.Context, task protocol.Task, wvm railWorkerVM) {
	t := c.Theme()
	wk := wvm.Worker
	wc := c.Key("rail-worker-" + wk.ID)

	row := ui.ButtonBase(wc).
		Label("成员 @" + wk.Name + " " + task.ID).
		Padding(5, 6).Radius(6).FillWidth()
	if wvm.Attention != nil {
		row.Border(2, attentionColor(t, wvm.Attention.Severity)).Background(t.Background)
	} else {
		row.Border(1, t.Border).Background(t.Background)
	}

	row.Children(func() {
		ui.Column(wc.Key("col")).Gap(3).FillWidth().Children(func() {
			ui.Row(wc.Key("top")).Gap(4).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(wc.Key("name"), "@"+wk.Name).Bold().FontSize(11).SingleLine().Grow(1)
				ui.Badge(wc.Key("wenv"), wvm.EnvBadge)
				if wvm.Attention != nil {
					ui.Badge(wc.Key("wattn"), wvm.Attention.Badge).
						Background(attentionColor(t, wvm.Attention.Severity)).
						TextColor(attentionTextColor(t, wvm.Attention.Severity))
				} else {
					ui.Badge(wc.Key("wst"), string(wk.Status))
				}
			})
			ui.Row(wc.Key("meta")).Gap(4).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
				if wvm.Branch != "" {
					ui.Text(wc.Key("wbr"), truncateRunes(wvm.Branch, 20)).FontSize(10).TextColor(t.TextMuted).SingleLine()
				}
				if !wvm.DiffStats.Empty() {
					ui.Badge(wc.Key("wdiff"), wvm.DiffStats.Format())
				}
			})
			ui.Text(wc.Key("wtool"), wvm.ToolAction).FontSize(10).TextColor(t.TextMuted).SingleLine()
		})
	})

	if row.Clicked() {
		if wvm.Attention != nil {
			w.jumpToAttention(*wvm.Attention)
		} else {
			w.sideTab = sideTabActivity
			w.selectTask(task.ID)
		}
	}
}

func (w *Workbench) renderTerminalPane(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Fill().Children(func() {
		ui.Row(c).Padding(6, 10).Gap(8).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			label := "前台终端（Ghostty Mirror）"
			if w.uiSessionID != "" {
				label = fmt.Sprintf("前台终端 · %s", w.uiSessionID)
			}
			ui.Text(c, label).Bold().FontSize(12).Grow(1)

			if w.uiConn != nil {
				if ui.Button(c, "清屏").Clicked() {
					conn := w.uiConn
					w.runAction(func(_ context.Context) {
						if err := conn.ClearScreen(); err != nil {
							w.setNotice(fmt.Sprintf("清屏失败: %v", err))
						}
					})
				}
			}
			taskID := w.uiTaskID
			if w.uiSessionID != "" {
				sid := w.uiSessionID
				if ui.Button(c, "重连终端").Clicked() {
					w.runAction(func(ctx context.Context) {
						_ = w.AttachPTYSession(ctx, sid)
					})
				}
			} else {
				if ui.PrimaryButton(c, "启动前台终端").Clicked() {
					w.runAction(func(ctx context.Context) {
						_ = w.StartAndAttachPTY(ctx, taskID)
					})
				}
			}
		})

		if w.uiTerm != nil {
			terminal.View(c, w.uiTerm).Grow(1).FillWidth().AutoFocus()
		} else {
			ui.Column(c).Grow(1).FillWidth().Padding(24).Gap(10).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				ui.Text(c, "未附着到前台 CLI 终端").Bold()
				ui.Text(c, "点击右上角「启动前台终端」由 open-swarmd 托管常驻 PTY（关窗不中断）。").
					TextColor(t.TextMuted).FontSize(12)
			})
		}
	})
}

func (w *Workbench) renderSidePanel(c *ui.Context) {
	t := c.Theme()
	permCount := w.pendingPermissionCount()
	inboxCount := len(w.clarificationPosts()) + len(w.uiInbox.WaitingMerge)

	permLabel := "审批"
	if permCount > 0 {
		permLabel = fmt.Sprintf("审批(%d)", permCount)
	}
	inboxLabel := "收件箱"
	if inboxCount > 0 {
		inboxLabel = fmt.Sprintf("收件箱(%d)", inboxCount)
	}

	ui.Column(c).Fill().Children(func() {
		ui.Row(c).Padding(8, 10).BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			ui.Segmented(c, &w.sideTab, "活动", "消息板", "Diff", permLabel, inboxLabel).
				FillEqually().Label("侧栏视图")
		})

		ui.Scroll(c).Grow(1).FillWidth().Padding(12).Children(func() {
			switch w.sideTab {
			case sideTabActivity:
				w.renderActivityTab(c)
			case sideTabBoard:
				w.renderBoardTab(c)
			case sideTabDiff:
				w.renderDiffTab(c)
			case sideTabPermissions:
				w.renderPermissionsTab(c)
			case sideTabInbox:
				w.renderInboxTab(c)
			}
		})
	})
}

func (w *Workbench) renderActivityTab(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(12).FillWidth().Children(func() {
		if w.uiSnap == nil {
			ui.Text(c, "请在左侧任务栏选择一个协作任务以查看后台成员活动。").TextColor(t.TextMuted)
			return
		}

		// Task summary card.
		ui.Column(c).Padding(10).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(4).FillWidth().Children(func() {
			ui.Text(c, w.uiSnap.Task.Title).Bold()
			ui.Text(c, w.uiSnap.Task.Goal).FontSize(12).TextColor(t.TextMuted)
			ui.Row(c).Gap(8).Wrap().Children(func() {
				ui.Badge(c, "负责人: "+w.uiSnap.Task.LeadAgent)
				ui.Badge(c, "审批模式: "+string(w.uiSnap.Task.LeadApprovalMode))
				if w.uiSnap.Task.AllowLeadMerge {
					ui.Badge(c, "已授权代合入").Background(t.Success).TextColor(t.Background)
				}
			})
		})

		// Profile choices for switch-profile-resume.
		profileIDs := make([]string, 0, len(w.uiProfiles))
		for _, p := range w.uiProfiles {
			if p.ID != "" {
				profileIDs = append(profileIDs, p.ID)
			}
		}

		ui.Text(c, fmt.Sprintf("后台成员（%d，只读视图 + 运维操作）", len(w.uiSnap.Workers))).Bold().FontSize(13)
		if len(w.uiSnap.Workers) == 0 {
			ui.Text(c, "尚未派出后台成员。").TextColor(t.TextMuted).FontSize(12)
		}

		taskID := w.uiSnap.Task.ID
		for _, worker := range w.uiSnap.Workers {
			wk := worker
			wc := c.Key("worker-" + wk.ID)
			ui.Column(wc).Padding(10).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(6).FillWidth().Children(func() {
				ui.Row(wc).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
					ui.Text(wc, "@"+wk.Name).Bold()
					ui.Badge(wc, string(wk.Role))
					ui.Badge(wc, wk.ProfileID)
					stBadge := ui.Badge(wc, string(wk.Status))
					switch wk.Status {
					case protocol.WorkerRunning:
						stBadge.Background(t.Accent).TextColor(t.AccentText)
					case protocol.WorkerWaitingPermission, protocol.WorkerWaitingClarification:
						stBadge.Background(t.Warning).TextColor(t.Background)
					case protocol.WorkerFailed, protocol.WorkerQuotaExhausted:
						stBadge.Background(t.Danger).TextColor(t.AccentText)
					}
					if wk.ReworkCount > 0 {
						rw := ui.Badge(wc, fmt.Sprintf("返工 %d/%d", wk.ReworkCount, w.uiSnap.Task.ReworkLimit))
						if w.uiSnap.Task.ReworkLimit > 0 && wk.ReworkCount >= w.uiSnap.Task.ReworkLimit {
							rw.Background(t.Danger).TextColor(t.AccentText)
						}
					}
				})

				if wk.BranchName != "" {
					meta := "分支: " + wk.BranchName
					if wk.HeadSHA != "" {
						meta += " · SHA " + shortSHA(wk.HeadSHA)
					}
					ui.Text(wc, meta).FontSize(11).TextColor(t.TextMuted)
				}
				if wk.LastError != "" {
					ui.Text(wc, "最近错误: "+wk.LastError).FontSize(11).TextColor(t.Danger)
				}

				// Operational actions: Stop / Retry / Switch-Profile-Resume.
				ui.Row(wc).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
					if ui.Button(wc.Key("stop"), "停止").Label("停止 "+wk.Name).Clicked() {
						w.runAction(func(ctx context.Context) {
							if _, err := w.client.StopWorker(ctx, taskID, wk.ID, "stopped from workbench"); err != nil {
								w.setNotice(fmt.Sprintf("停止 @%s 失败: %v", wk.Name, err))
								return
							}
							w.setNotice(fmt.Sprintf("已停止 @%s", wk.Name))
							_ = w.RefreshTask(ctx, taskID)
						})
					}
					if ui.Button(wc.Key("retry"), "重试").Label("重试 "+wk.Name).Clicked() {
						w.runAction(func(ctx context.Context) {
							if _, err := w.client.RetryWorker(ctx, taskID, wk.ID, ""); err != nil {
								w.setNotice(fmt.Sprintf("重试 @%s 失败: %v", wk.Name, err))
								return
							}
							w.mu.Lock()
							delete(w.store.escalations, taskID)
							w.mu.Unlock()
							w.setNotice(fmt.Sprintf("已触发 @%s 重试", wk.Name))
							_ = w.RefreshTask(ctx, taskID)
						})
					}

					if len(profileIDs) > 0 {
						chosen := w.switchChoice[wk.ID]
						if chosen == "" || !slices.Contains(profileIDs, chosen) {
							chosen = profileIDs[0]
							for _, pid := range profileIDs {
								if pid != wk.ProfileID {
									chosen = pid
									break
								}
							}
							w.switchChoice[wk.ID] = chosen
						}
						ui.Select(wc.Key("sel"), &chosen, profileIDs).Label("目标预设 " + wk.Name)
						w.switchChoice[wk.ID] = chosen

						targetProfile := chosen
						if ui.PrimaryButton(wc.Key("switch"), "换预设续跑").Label("换预设续跑 "+wk.Name).Clicked() {
							w.runAction(func(ctx context.Context) {
								resp, err := w.client.SwitchProfile(ctx, taskID, wk.ID, targetProfile, "switched from workbench")
								if err != nil {
									w.setNotice(fmt.Sprintf("切换 @%s 预设失败: %v", wk.Name, err))
									return
								}
								w.mu.Lock()
								delete(w.store.escalations, taskID)
								w.mu.Unlock()
								w.setNotice(fmt.Sprintf("@%s 已切换至 %s (%s)", wk.Name, targetProfile, resp.Handoff))
								_ = w.RefreshTask(ctx, taskID)
							})
						}
					}
				})
			})
		}

		// Live read-only worker activity stream.
		ui.Text(c, "实时活动流（只读）").Bold().FontSize(13)
		if len(w.uiActivities) == 0 {
			ui.Text(c, "等待后台成员活动事件...").TextColor(t.TextMuted).FontSize(12)
		} else {
			start := max(0, len(w.uiActivities)-30)
			for i := len(w.uiActivities) - 1; i >= start; i-- {
				act := w.uiActivities[i]
				ac := c.Key(fmt.Sprintf("act-%d", i))
				ui.Column(ac).Padding(8).Radius(6).Border(1, t.Border).Gap(2).FillWidth().Children(func() {
					header := fmt.Sprintf("[%s] @%s · %s", act.Timestamp.Format("15:04:05"), act.WorkerName, act.Kind)
					if act.ToolName != "" {
						header += " (" + act.ToolName + ")"
					}
					ui.Text(ac, header).FontSize(11).TextColor(t.TextMuted)
					if act.Text != "" {
						ui.Text(ac, act.Text).FontSize(12)
					}
				})
			}
		}
	})
}

func (w *Workbench) renderBoardTab(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(8).FillWidth().Children(func() {
		ui.Text(c, fmt.Sprintf("消息板时间线（%d 条）", len(w.uiBoard))).Bold().FontSize(13)
		if len(w.uiBoard) == 0 {
			ui.Text(c, "暂无消息板记录。").TextColor(t.TextMuted).FontSize(12)
			return
		}
		for _, post := range w.uiBoard {
			pc := c.Key(fmt.Sprintf("post-%d-%s", post.Seq, post.ID))
			ui.Column(pc).Padding(10).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(4).FillWidth().Children(func() {
				ui.Row(pc).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
					ui.Text(pc, fmt.Sprintf("#%d", post.Seq)).Bold().FontSize(12)
					ui.Badge(pc, string(post.Kind))
					ui.Text(pc, "@"+post.AuthorID).Bold().FontSize(12)
					if len(post.Recipients) > 0 {
						ui.Text(pc, "→ @"+strings.Join(post.Recipients, ", @")).FontSize(11).TextColor(t.TextMuted)
					}
					if post.RefSHA != "" {
						ui.Badge(pc, "SHA "+shortSHA(post.RefSHA))
					}
				})
				ui.Text(pc, post.Body).FontSize(12)
			})
		}
	})
}

func (w *Workbench) renderDiffTab(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(10).FillWidth().Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Text(c, "Worktree 分支与 Diff 预览").Bold().FontSize(13).Grow(1)
			stats := ComputeDiffStats(w.uiDiffs)
			if !stats.Empty() {
				ui.Badge(c, stats.Format())
			}
			if len(w.uiInbox.WaitingMerge) > 0 {
				if ui.Button(c.Key("goto-merge"), "前往合入操作").Clicked() {
					w.sideTab = sideTabInbox
				}
			}
		})
		if len(w.uiDiffs) == 0 {
			ui.Text(c, "当前任务暂无代码变更 Diff。").TextColor(t.TextMuted).FontSize(12)
			return
		}
		markdown.View(c, formatDiffsMarkdown(w.uiDiffs), &w.mdOpts)
	})
}

func (w *Workbench) renderPermissionsTab(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(12).FillWidth().Children(func() {
		if w.uiSnap == nil {
			ui.Text(c, "暂无选中任务。").TextColor(t.TextMuted)
			return
		}
		taskID := w.uiSnap.Task.ID
		curMode := w.uiSnap.Task.LeadApprovalMode

		// Task-level always_allow toggle card.
		ui.Column(c).Padding(10).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(6).FillWidth().Children(func() {
			ui.Row(c).Gap(10).AlignItems(ui.Center).Children(func() {
				ui.Column(c).Grow(1).Gap(2).Children(func() {
					ui.Text(c, "本任务持续同意模式 (always_allow)").Bold().FontSize(13)
					ui.Text(c, "当前模式: "+string(curMode)+" · 硬 deny 红线永不绕过").FontSize(11).TextColor(t.TextMuted)
				})
				sw := ui.Switch(c, &w.alwaysAllow).Label("开启本任务持续同意")
				if sw.Changed() {
					targetMode := protocol.ApprovalAlwaysAllow
					if !w.alwaysAllow {
						w.mu.Lock()
						prev := w.store.prevMode[taskID]
						w.mu.Unlock()
						if prev.Valid() && prev != protocol.ApprovalAlwaysAllow {
							targetMode = prev
						} else {
							targetMode = protocol.ApprovalManual
						}
					}
					// Apply optimistically so rapid toggles reflect the latest intent immediately;
					// daemon response + RefreshTask reconcile authoritative state.
					w.mu.Lock()
					if snap, ok := w.store.snapshots[taskID]; ok {
						snap.Task.LeadApprovalMode = targetMode
						w.store.snapshots[taskID] = snap
					}
					w.mu.Unlock()
					w.runAction(func(ctx context.Context) {
						resp, err := w.client.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
							Mode:      targetMode,
							UpdatedBy: protocol.MemberUser,
						})
						if err != nil {
							w.setNotice(fmt.Sprintf("切换审批模式失败: %v", err))
							_ = w.RefreshTask(ctx, taskID)
							return
						}
						w.mu.Lock()
						if snap, ok := w.store.snapshots[taskID]; ok {
							snap.Task = resp.Task
							w.store.snapshots[taskID] = snap
						}
						w.store.lastNotice = fmt.Sprintf("审批模式已切换为 %s（自动处理 %d 项）", resp.Task.LeadApprovalMode, len(resp.AutoResolved))
						w.mu.Unlock()
						w.requestRedraw()
						_ = w.RefreshTask(ctx, taskID)
					})
				}
			})
		})

		pending := w.pendingPermissions()
		ui.Text(c, fmt.Sprintf("待确认权限请求（%d）", len(pending))).Bold().FontSize(13)
		if len(pending) == 0 {
			ui.Text(c, "当前没有待处理的权限审批卡片。").TextColor(t.TextMuted).FontSize(12)
			return
		}

		for _, perm := range pending {
			pr := perm
			pc := c.Key("perm-" + pr.ID)
			ui.Column(pc).Padding(10).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(6).FillWidth().Children(func() {
				ui.Row(pc).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
					ui.Text(pc, pr.ToolName).Bold()
					if pr.MatchedRule != "" {
						ui.Badge(pc, pr.MatchedRule)
					}
					if pr.NonDelegable {
						ui.Badge(pc, "不可委托红线").Background(t.Danger).TextColor(t.AccentText)
					}
				})
				ui.Text(pc, pr.CommandOrPath).FontSize(12)
				if pr.Reason != "" {
					ui.Text(pc, pr.Reason).FontSize(11).TextColor(t.TextMuted)
				}
				ui.Row(pc).Gap(8).Children(func() {
					if ui.PrimaryButton(pc.Key("allow"), "允许一次").Label("允许一次 "+pr.ID).Clicked() {
						w.removePendingPermissionLocal(taskID, pr.ID)
						w.runAction(func(ctx context.Context) {
							_, err := w.client.ApprovePermission(ctx, taskID, pr.ID, protocol.ApprovePermissionRequest{
								Decision:  protocol.DecisionAllow,
								DecidedBy: protocol.DecidedByUser,
								Reason:    "approved once in desktop workbench",
							})
							if err != nil {
								w.setNotice(fmt.Sprintf("放行权限失败: %v", err))
								_ = w.RefreshTask(ctx, taskID)
								return
							}
							w.setNotice(fmt.Sprintf("已允许一次: %s", pr.ToolName))
							_ = w.RefreshTask(ctx, taskID)
						})
					}
					if ui.Button(pc.Key("deny"), "拒绝").Label("拒绝 "+pr.ID).Clicked() {
						w.removePendingPermissionLocal(taskID, pr.ID)
						w.runAction(func(ctx context.Context) {
							_, err := w.client.ApprovePermission(ctx, taskID, pr.ID, protocol.ApprovePermissionRequest{
								Decision:  protocol.DecisionDeny,
								DecidedBy: protocol.DecidedByUser,
								Reason:    "rejected in desktop workbench",
							})
							if err != nil {
								w.setNotice(fmt.Sprintf("拒绝权限失败: %v", err))
								_ = w.RefreshTask(ctx, taskID)
								return
							}
							w.setNotice(fmt.Sprintf("已拒绝: %s", pr.ToolName))
							_ = w.RefreshTask(ctx, taskID)
						})
					}
				})
			})
		}
	})
}

func (w *Workbench) renderInboxTab(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(12).FillWidth().Children(func() {
		if w.uiSnap == nil {
			ui.Text(c, "暂无选中任务。").TextColor(t.TextMuted)
			return
		}
		taskID := w.uiSnap.Task.ID

		// Section 1: Clarifications awaiting reply.
		clarifications := w.clarificationPosts()
		ui.Text(c, fmt.Sprintf("设计/业务澄清问题（%d）", len(clarifications))).Bold().FontSize(13)
		if len(clarifications) == 0 {
			ui.Text(c, "暂无待答复的澄清问题。").TextColor(t.TextMuted).FontSize(12)
		}
		for _, post := range clarifications {
			p := post
			pc := c.Key("clarify-" + p.ID)
			draft := w.replyDrafts[p.ID]
			ui.Column(pc).Padding(10).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(6).FillWidth().Children(func() {
				ui.Row(pc).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Text(pc, fmt.Sprintf("#%d @%s 提问", p.Seq, p.AuthorID)).Bold().FontSize(12)
					ui.Badge(pc, "待澄清").Background(t.Warning).TextColor(t.Background)
				})
				ui.Text(pc, p.Body).FontSize(12)
				in := ui.TextInput(pc.Key("input"), &draft).Placeholder("输入答复内容并发送...").Label("回复 " + p.AuthorID)
				w.replyDrafts[p.ID] = draft
				submitted := in.Submitted()
				if ui.PrimaryButton(pc.Key("send"), "发送答复").Label("发送答复 "+p.ID).Clicked() || submitted {
					body := strings.TrimSpace(draft)
					if body != "" {
						w.replyDrafts[p.ID] = ""
						w.removeClarificationLocal(taskID, p.ID)
						w.runAction(func(ctx context.Context) {
							_, err := w.client.ReplyClarification(ctx, taskID, protocol.ReplyRequest{
								AuthorID:   protocol.MemberUser,
								WorkerName: p.AuthorID,
								ReplyToSeq: p.Seq,
								Body:       body,
							})
							if err != nil {
								w.setNotice(fmt.Sprintf("发送答复失败: %v", err))
								_ = w.RefreshTask(ctx, taskID)
								return
							}
							w.setNotice(fmt.Sprintf("已答复 @%s (#%d)", p.AuthorID, p.Seq))
							_ = w.RefreshTask(ctx, taskID)
						})
					}
				}
			})
		}

		// Section 2: Pending worktree merges.
		merges := w.uiInbox.WaitingMerge
		ui.Text(c, fmt.Sprintf("Worktree 分支待合入（%d）", len(merges))).Bold().FontSize(13)
		if len(merges) == 0 {
			ui.Text(c, "暂无等待合入或冲突暂停的分支。").TextColor(t.TextMuted).FontSize(12)
		}
		for _, item := range merges {
			m := item
			mc := c.Key("merge-" + m.WorkerID + "-" + m.BranchName)
			ui.Column(mc).Padding(10).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(6).FillWidth().Children(func() {
				ui.Row(mc).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
					ui.Text(mc, m.BranchName).Bold().FontSize(12)
					ui.Badge(mc, m.Reason).Background(t.Warning).TextColor(t.Background)
					if m.HeadSHA != "" {
						ui.Badge(mc, "SHA "+shortSHA(m.HeadSHA))
					}
				})
				if m.Message != "" {
					ui.Text(mc, m.Message).FontSize(12)
				}
				if len(m.ConflictedFiles) > 0 {
					ui.Text(mc, "冲突文件: "+strings.Join(m.ConflictedFiles, ", ")).FontSize(11).TextColor(t.Danger)
				}
				ui.Row(mc).Gap(8).Children(func() {
					if ui.PrimaryButton(mc.Key("merge"), "授权并合入分支").Label("授权并合入 "+m.BranchName).Clicked() {
						allowFlag := true
						w.runAction(func(ctx context.Context) {
							resp, err := w.client.MergeWorker(ctx, taskID, protocol.MergeRequest{
								WorkerID:      m.WorkerID,
								WorkerName:    m.WorkerName,
								ExpectedSHA:   m.HeadSHA,
								Actor:         protocol.MemberUser,
								CleanupAfter:  true,
								AllowLeadFlag: &allowFlag,
							})
							if err != nil {
								w.setNotice(fmt.Sprintf("合入 %s 失败: %v", m.BranchName, err))
								return
							}
							if resp.Merged {
								w.setNotice(fmt.Sprintf("已成功合入分支 %s (%s)", resp.BranchName, shortSHA(resp.MergedSHA)))
							} else {
								w.setNotice(fmt.Sprintf("合入暂停 (%s): %s", resp.WaitingReason, resp.Message))
							}
							_ = w.RefreshTask(ctx, taskID)
						})
					}
					if ui.Button(mc.Key("viewdiff"), "查看 Diff").Label("查看 Diff "+m.BranchName).Clicked() {
						w.sideTab = sideTabDiff
					}
				})
			})
		}
	})
}

func (w *Workbench) renderStatusBar(c *ui.Context) {
	t := c.Theme()
	ui.Row(c).Padding(6, 12).Gap(12).AlignItems(ui.Center).
		BorderWidth(1, 0, 0, 0).BorderColor(t.Border).Children(func() {
		status := w.uiNotice
		if status == "" {
			if w.uiConnError != "" {
				status = "连接异常: " + w.uiConnError
			} else {
				status = fmt.Sprintf("Socket: %s", w.client.SocketPath())
			}
		}
		ui.Text(c, status).FontSize(11).TextColor(t.TextMuted).SingleLine().Grow(1)
		notifyText := "系统通知: 需 .app 打包"
		if w.uiNotifyCap {
			notifyText = "系统通知: 已启用"
		}
		ui.Text(c, notifyText).FontSize(11).TextColor(t.TextMuted)
	})
}

func (w *Workbench) removeClarificationLocal(taskID, postID string) {
	w.mu.Lock()
	if inbox, ok := w.store.inboxes[taskID]; ok {
		filtered := make([]protocol.BoardPost, 0, len(inbox.UnreadPosts))
		for _, p := range inbox.UnreadPosts {
			if p.ID != postID {
				filtered = append(filtered, p)
			}
		}
		inbox.UnreadPosts = filtered
		w.store.inboxes[taskID] = inbox
	}
	w.mu.Unlock()
}

func (w *Workbench) removePendingPermissionLocal(taskID, permID string) {
	w.mu.Lock()
	if snap, ok := w.store.snapshots[taskID]; ok {
		filtered := make([]protocol.PermissionRequest, 0, len(snap.PendingPermissions))
		for _, p := range snap.PendingPermissions {
			if p.ID != permID {
				filtered = append(filtered, p)
			}
		}
		snap.PendingPermissions = filtered
		w.store.snapshots[taskID] = snap
	}
	if inbox, ok := w.store.inboxes[taskID]; ok {
		filtered := make([]protocol.PermissionRequest, 0, len(inbox.PendingPermissions))
		for _, p := range inbox.PendingPermissions {
			if p.ID != permID {
				filtered = append(filtered, p)
			}
		}
		inbox.PendingPermissions = filtered
		w.store.inboxes[taskID] = inbox
	}
	w.mu.Unlock()
}

func (w *Workbench) pendingPermissions() []protocol.PermissionRequest {
	return collectPendingPerms(w.uiSnap, w.uiInbox)
}

func (w *Workbench) pendingPermissionCount() int {
	return len(w.pendingPermissions())
}

func (w *Workbench) clarificationPosts() []protocol.BoardPost {
	var out []protocol.BoardPost
	for _, p := range w.uiInbox.UnreadPosts {
		if p.Kind == protocol.PostClarification {
			out = append(out, p)
		}
	}
	return out
}

func formatDiffsMarkdown(diffs []protocol.BranchDiff) string {
	var b strings.Builder
	for i, d := range diffs {
		if i > 0 {
			b.WriteString("\n---\n\n")
		}
		title := d.BranchName
		if title == "" {
			title = "工作区改动"
		}
		if d.WorkerName != "" {
			title = fmt.Sprintf("@%s · `%s`", d.WorkerName, title)
		}
		fmt.Fprintf(&b, "### %s\n\n", title)
		if d.BaseSHA != "" || d.HeadSHA != "" {
			fmt.Fprintf(&b, "- **锚点**: `%s` → `%s`\n", shortSHA(d.BaseSHA), shortSHA(d.HeadSHA))
		}
		if len(d.ChangedFiles) > 0 {
			fmt.Fprintf(&b, "- **变更文件 (%d)**: %s\n", len(d.ChangedFiles), strings.Join(d.ChangedFiles, ", "))
		}
		if d.Stat != "" {
			fmt.Fprintf(&b, "\n```text\n%s\n```\n", strings.TrimSpace(d.Stat))
		}
		if d.Patch != "" {
			fmt.Fprintf(&b, "\n```diff\n%s\n```\n", strings.TrimRight(d.Patch, "\n"))
		}
	}
	return b.String()
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

func taskStatusLabel(s protocol.TaskStatus) string {
	switch s {
	case protocol.TaskActive:
		return "进行中"
	case protocol.TaskWaitingConfirmation:
		return "待确认"
	case protocol.TaskWaitingMerge:
		return "待合入"
	case protocol.TaskCompleted:
		return "已完工"
	case protocol.TaskFailed:
		return "失败"
	case protocol.TaskCancelled:
		return "已取消"
	default:
		return string(s)
	}
}
