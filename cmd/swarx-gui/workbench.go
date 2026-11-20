package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	sideTabStream = 0
	sideTabDiff   = 1

	// Semantic aliases routing all blocking attention items to the unified
	// "协作与待办" stream & triage panel.
	sideTabActivity    = sideTabStream
	sideTabBoard       = sideTabStream
	sideTabPermissions = sideTabStream
	sideTabInbox       = sideTabStream

	defaultRailWidth  = 264
	defaultSplitWidth = 520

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
	Task          protocol.Task
	WorkspacePath string
	EnvBadge      string
	Branch        string
	DiffStats     DiffLineStats
	ToolAction    string
	Attention     *AttentionItem
	Workers       []railWorkerVM
}

type taskProfileList struct {
	items []protocol.ProfileView
	err   string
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
	profiles     map[string]taskProfileList
	baseProfiles []protocol.ProfileView
	candidates   []protocol.DetectedCLI
	activities   map[string][]protocol.WorkerActivityEvent
	escalations  map[string]int64 // taskID -> board seq of live SSE escalation (0 if seq unknown)
	ptySessions  []protocol.PTYSession
	prevMode     map[string]protocol.ApprovalMode

	attachedSessionID string
	attachedTaskID    string
	windowClosed      bool
	attachedTerm      *terminal.Terminal
	attachedConn      *remotePTYConn

	lastNotice string
	libPath    string
	notifyCap  bool
}

// Workbench holds the state and MyGo UI rendering tree for the Swarx
// native desktop workbench.
type Workbench struct {
	client       *DaemonClient
	workspaceDir string
	defaultCmd   string

	mu         sync.Mutex
	ptyMu      sync.Mutex // Serialize creation, reconnect and detach of this window's PTY view.
	uiActions  []func()
	store      workbenchStore
	invalidate func()
	notifyFn   NotifyFunc

	// UI-thread-only state (accessed exclusively inside View).
	page               workbenchPage
	profileBack        workbenchPage
	profileEditor      profileEditor
	taskComposer       taskComposer
	selectedWorkspace    string
	quickLaunchTarget    string
	quickLaunchCustomCmd string
	quickLaunchBusy      bool
	focusTerminal        bool
	railW              float32
	splitW             float32
	sideTab            int
	alwaysAllow        bool
	focusedWorkerID    string
	hideCompletedTasks bool
	streamFilter       int
	inspectorOverride  map[string]bool   // taskID -> explicit user show/hide override
	workerConsoleDraft map[string]string // workerID -> direct console command draft
	mdOpts             markdown.Options
	switchChoice       map[string]string // workerID -> selected profile ID
	replyDrafts        map[string]string // postID -> draft reply text
	retryDrafts        map[string]string // workerID -> retry guidance draft
	boardRecipient     string
	boardDraft         string
	boardSending       bool
	diffRejectDraft    string
	diffRejectPending  bool
	review             reviewActions

	uiConnected        bool
	uiConnError        string
	uiTasks            []protocol.Task
	uiRailTasks        []railTaskVM
	uiAttentionQueue   []AttentionItem
	uiRecentWorkspaces []string
	uiTaskID           string
	uiSnap             *protocol.TaskSnapshot
	uiBoard            []protocol.BoardPost
	uiInbox            protocol.InboxResponse
	uiDiffs            []protocol.BranchDiff
	uiProfiles         []protocol.ProfileView
	uiCandidates       []protocol.DetectedCLI
	uiProfilesLoaded   bool
	uiProfilesError    string
	uiActivities       []protocol.WorkerActivityEvent
	uiSessions         []protocol.PTYSession
	uiTerm             *terminal.Terminal
	uiConn             *remotePTYConn
	uiSessionID        string
	uiNotice           string
	uiLibPath          string
	uiNotifyCap        bool
}

func NewWorkbench(client *DaemonClient, workspaceDir, defaultCmd string) *Workbench {
	return &Workbench{
		client:       client,
		workspaceDir: workspaceDir,
		defaultCmd:   defaultCmd,
		railW:        defaultRailWidth,
		splitW:       defaultSplitWidth,
		mdOpts:             markdown.Options{WrapCode: true},
		inspectorOverride:  make(map[string]bool),
		workerConsoleDraft: make(map[string]string),
		switchChoice:       make(map[string]string),
		replyDrafts:        make(map[string]string),
		retryDrafts:        make(map[string]string),
		review: reviewActions{
			repliesPending:       make(map[string]bool),
			mergeAuthPending:     make(map[string]bool),
			mergesPending:        make(map[string]bool),
			taskLifecyclePending: make(map[string]bool),
		},
		store: workbenchStore{
			snapshots:   make(map[string]protocol.TaskSnapshot),
			boards:      make(map[string][]protocol.BoardPost),
			inboxes:     make(map[string]protocol.InboxResponse),
			diffs:       make(map[string][]protocol.BranchDiff),
			profiles:    make(map[string]taskProfileList),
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
// snapshots/diffs/inboxes across all tasks from swarxd.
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
	if len(tasks) == 0 {
		if profResp, pErr := w.client.ListProfiles(ctx, protocol.ListProfilesRequest{
			WorkspacePath: strings.TrimSpace(w.workspaceDir),
			IncludeDetect: true,
		}); pErr == nil {
			w.mu.Lock()
			w.store.baseProfiles = profResp.Profiles
			w.store.candidates = profResp.Candidates
			w.mu.Unlock()
		}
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
		if loadProfiles {
			w.mu.Lock()
			w.store.profiles[taskID] = taskProfileList{err: err.Error()}
			w.mu.Unlock()
		}
		w.setNotice(fmt.Sprintf("拉取任务 %s 失败: %v", taskID, err))
		return err
	}
	boardResp, _ := w.client.ListBoard(ctx, taskID, 0)
	inboxResp, _ := w.client.GetInbox(ctx, taskID, protocol.MemberLead)
	diffResp, _ := w.client.GetDiff(ctx, taskID)

	var profResp protocol.ListProfilesResponse
	var profErr error
	if loadProfiles {
		profResp, profErr = w.client.ListProfiles(ctx, protocol.ListProfilesRequest{
			WorkspacePath: snap.Workspace.RootPath,
			TaskID:        taskID,
			LeadAgent:     snap.Task.LeadAgent,
			IncludeDetect: true,
		})
	}

	w.mu.Lock()
	w.store.snapshots[taskID] = snap
	w.store.boards[taskID] = boardResp.Posts
	w.store.inboxes[taskID] = inboxResp
	w.store.diffs[taskID] = diffResp.Diffs
	w.store.rememberTask(snap.Task)
	if w.store.activeTaskID == "" {
		w.store.activeTaskID = taskID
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
	if loadProfiles {
		list := taskProfileList{items: profResp.Profiles}
		if profErr != nil {
			list.err = profErr.Error()
		} else if len(profResp.Candidates) > 0 {
			w.store.candidates = profResp.Candidates
		}
		w.store.profiles[taskID] = list
	}
	if snap.Task.LeadApprovalMode != protocol.ApprovalAlwaysAllow && snap.Task.LeadApprovalMode.Valid() {
		w.store.prevMode[taskID] = snap.Task.LeadApprovalMode
	}
	w.mu.Unlock()
	w.requestRedraw()
	return nil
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
				"Swarx 权限待确认",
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
		w.sendNotification("wait-perm-"+we.TaskID, "Swarx 权限审批", we.WorkerName, body)
	case protocol.EventClarificationRequested:
		w.sendNotification("wait-clarify-"+we.TaskID, "Swarx 设计问题待答复", we.WorkerName, we.Summary)
	case protocol.EventReworkEscalated:
		w.sendNotification("wait-rework-"+we.TaskID, "Swarx 返工熔断升级", we.WorkerName, we.Summary)
	case protocol.EventMergeConflict:
		w.sendNotification("wait-merge-"+we.TaskID, "Swarx 合并暂停", we.WorkerName, we.Summary)
	case protocol.EventReadyForLead:
		w.sendNotification("wait-ready-"+we.TaskID, "Swarx 验证通过待终审", we.WorkerName, we.Summary)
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
	w.uiCandidates = slices.Clone(w.store.candidates)
	profiles, loaded := w.store.profiles[w.uiTaskID]
	if loaded {
		w.uiProfiles = slices.Clone(profiles.items)
	} else {
		w.uiProfiles = slices.Clone(w.store.baseProfiles)
	}
	w.uiProfilesLoaded, w.uiProfilesError = loaded, profiles.err
	w.uiSessions = slices.Clone(w.store.ptySessions)
	w.uiTerm, w.uiConn, w.uiSessionID = nil, nil, ""
	if w.store.attachedTaskID == w.uiTaskID {
		w.uiTerm = w.store.attachedTerm
		w.uiConn = w.store.attachedConn
		w.uiSessionID = w.store.attachedSessionID
	}
	w.uiNotice = w.store.lastNotice
	w.uiLibPath = w.store.libPath
	w.uiNotifyCap = w.store.notifyCap

	rail := make([]railTaskVM, 0, len(w.uiTasks))
	var attnQueue []AttentionItem
	recentDirs := make([]string, 0, 3)
	seenDirs := make(map[string]struct{})

	for _, task := range w.uiTasks {
		var snapPtr *protocol.TaskSnapshot
		if s, ok := w.store.snapshots[task.ID]; ok {
			sCopy := s
			sCopy.Workers = slices.Clone(s.Workers)
			sCopy.PendingPermissions = slices.Clone(s.PendingPermissions)
			snapPtr = &sCopy
			if root := strings.TrimSpace(s.Workspace.RootPath); root != "" && len(recentDirs) < 3 {
				if _, ok := seenDirs[root]; !ok {
					seenDirs[root] = struct{}{}
					recentDirs = append(recentDirs, root)
				}
			}
		}
		inbox := w.store.inboxes[task.ID]
		board := w.store.boards[task.ID]
		diffs := effectiveTaskDiffs(snapPtr, w.store.diffs[task.ID])
		acts := w.store.activities[task.ID]
		pendingPerms := collectPendingPerms(snapPtr, inbox)

		envBadge, branch := TaskWorkspaceEnv(task, snapPtr, diffs)
		diffStats := ComputeDiffStats(diffs)
		toolAction := ActiveTaskToolSummary(snapPtr, acts, pendingPerms)
		if toolAction == "前台待命" || strings.HasSuffix(toolAction, "名成员待命") {
			if reply := LatestTaskBoardSummary(board); reply != "" {
				toolAction = reply
			}
		}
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
				wAction := ActiveWorkerToolSummary(wk, acts, pendingPerms)
				if wAction == "待命" || wAction == "已停止" {
					if reply := LatestWorkerBoardSummary(wk, board); reply != "" {
						wAction = reply
					}
				}
				workerVMs = append(workerVMs, railWorkerVM{
					Worker:     wk,
					EnvBadge:   wEnv,
					Branch:     wk.BranchName,
					DiffStats:  WorkerDiffStats(wk, diffs),
					ToolAction: wAction,
					Attention:  EvaluateWorkerAttention(task, wk, pendingPerms, inbox),
				})
			}
		}

		wsPath := ""
		if snapPtr != nil {
			wsPath = strings.TrimSpace(snapPtr.Workspace.RootPath)
		}
		if wsPath == "" {
			wsPath = strings.TrimSpace(w.workspaceDir)
		}

		rail = append(rail, railTaskVM{
			Task:          task,
			WorkspacePath: wsPath,
			EnvBadge:      envBadge,
			Branch:        branch,
			DiffStats:     diffStats,
			ToolAction:    toolAction,
			Attention:     taskAttn,
			Workers:       workerVMs,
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
	w.uiRecentWorkspaces = recentDirs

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
	w.uiDiffs = slices.Clone(effectiveTaskDiffs(w.uiSnap, w.store.diffs[w.uiTaskID]))
	w.uiActivities = slices.Clone(w.store.activities[w.uiTaskID])
}

func effectiveTaskDiffs(snap *protocol.TaskSnapshot, diffs []protocol.BranchDiff) []protocol.BranchDiff {
	if len(diffs) == 0 {
		return nil
	}
	if snap == nil || len(snap.Workers) == 0 {
		var out []protocol.BranchDiff
		for _, d := range diffs {
			if strings.TrimSpace(d.WorkerID) != "" || strings.TrimSpace(d.WorkerName) != "" {
				out = append(out, d)
			}
		}
		return out
	}
	return diffs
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
		w.focusedWorkerID = ""
		w.boardRecipient = ""
		w.diffRejectDraft = ""
		w.requestRedraw()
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
	w.focusedWorkerID = ""
	if item.TaskID != "" {
		w.inspectorOverride[item.TaskID] = true
	}
	w.setNotice(fmt.Sprintf("已跳至阻塞项: %s · %s", item.TaskTitle, item.Badge))
}

func (w *Workbench) activeWorkspacePath() string {
	if p := strings.TrimSpace(w.selectedWorkspace); p != "" {
		if _, err := projectDirectory(p); err == nil {
			return p
		}
	}
	if w.uiSnap != nil {
		if p := strings.TrimSpace(w.uiSnap.Workspace.RootPath); p != "" {
			return p
		}
	}
	if p := strings.TrimSpace(w.workspaceDir); p != "" {
		return p
	}
	if len(w.uiRecentWorkspaces) > 0 {
		return w.uiRecentWorkspaces[0]
	}
	return ""
}

func (w *Workbench) shouldShowInspector() bool {
	if w.page != pageWorkbench {
		return true
	}
	if w.uiTaskID != "" {
		if ov, ok := w.inspectorOverride[w.uiTaskID]; ok {
			return ov
		}
	}
	if w.focusedWorkerID != "" {
		return true
	}
	if w.uiSnap != nil && len(w.uiSnap.Workers) > 0 {
		return true
	}
	if len(w.uiDiffs) > 0 {
		return true
	}
	if w.collectTriageData(nil).total > 0 {
		return true
	}
	return false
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
// right-side inspector/drawer panel.
func (w *Workbench) View(c *ui.Context) {
	w.applyUIActions()
	w.syncUIState()
	t := c.Theme()

	ui.Column(c).Fill().Background(t.Background).Children(func() {
		w.renderTopBar(c)

		hasWorkspaceView := len(w.uiTasks) > 0 || w.uiTerm != nil
		if !hasWorkspaceView {
			switch w.page {
			case pageNewTask:
				w.renderTaskComposer(c)
			case pageMember:
				w.renderMemberComposer(c)
			case pageProfiles:
				w.renderProfileEditor(c)
			default:
				w.renderWelcome(c)
			}
		} else {
			ui.Split(c, &w.railW, func() {
				w.renderLeftRail(c)
			}, func() {
				renderCenter := func() {
					if focused := w.focusedWorker(); focused != nil && w.page == pageWorkbench {
						w.renderWorkerConsolePane(c, *focused)
					} else {
						w.renderTerminalPane(c)
					}
				}
				if w.shouldShowInspector() {
					ui.Split(c, &w.splitW, renderCenter, func() {
						switch w.page {
						case pageNewTask:
							w.renderTaskComposer(c)
						case pageMember:
							w.renderMemberComposer(c)
						case pageProfiles:
							w.renderProfileEditor(c)
						default:
							w.renderSidePanel(c)
						}
					}).SplitReset(defaultSplitWidth).Fill()
				} else {
					ui.Column(c).Fill().Children(renderCenter)
				}
			}).SplitReset(defaultRailWidth).Grow(1).FillWidth()
		}

		w.renderStatusBar(c)
	})
}

func (w *Workbench) renderTopBar(c *ui.Context) {
	t := c.Theme()
	ui.Row(c).Padding(8, 12).Gap(10).AlignItems(ui.Center).
		BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
		ui.Text(c, "Swarx").Bold().FontSize(14)

		if w.uiSnap != nil {
			ui.Text(c, "· "+w.uiSnap.Task.Title).FontSize(13).TextColor(t.TextMuted).SingleLine().Grow(1)
		} else {
			ui.Text(c, "多智能体原生工作台").FontSize(12).TextColor(t.TextMuted).SingleLine().Grow(1)
		}

		// Global one-click jump pill to the highest-priority blocking attention item.
		if w.page == pageWorkbench && len(w.uiAttentionQueue) > 0 {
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

		if w.page == pageWorkbench && len(w.uiTasks) > 0 {
			if ui.Button(c.Key("new-task"), "开始任务").Clicked() {
				w.openTaskComposer()
			}
			if ui.Button(c.Key("profiles"), "成员配置").Clicked() {
				w.openWorkspaceProfiles()
			}
		}
		if w.uiConnected {
			ui.Badge(c, "swarxd 已连接").Background(t.Success).TextColor(t.Background)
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

const (
	launchTargetShell  = "终端: Shell"
	launchTargetCustom = "自定义命令…"
)

func (w *Workbench) launchTargetOptions() []string {
	opts := make([]string, 0, 8)
	seen := make(map[string]bool)
	add := func(v string) {
		v = strings.TrimSpace(v)
		if v == "" || seen[v] {
			return
		}
		seen[v] = true
		opts = append(opts, v)
	}

	add(protocol.AgentCodex)
	add(protocol.AgentAntigravity)
	for _, cand := range w.uiCandidates {
		if cand.Installed && cand.Agent != "" {
			add(cand.Agent)
		}
	}
	profiles := w.uiProfiles
	if len(profiles) == 0 {
		w.mu.Lock()
		profiles = slices.Clone(w.store.baseProfiles)
		w.mu.Unlock()
	}
	for _, p := range profiles {
		if p.Available && p.ID != "" && p.ID != "self" {
			add(fmt.Sprintf("预设: %s (%s)", p.ID, p.Agent))
		}
	}
	add(launchTargetShell)
	add(launchTargetCustom)

	if w.quickLaunchTarget == "" || !slices.Contains(opts, w.quickLaunchTarget) {
		w.quickLaunchTarget = opts[0]
	}
	return opts
}

func (w *Workbench) resolveLaunchTarget() (leadAgent, leadProfile string, err error) {
	opts := w.launchTargetOptions()
	target := w.quickLaunchTarget
	if target == "" && len(opts) > 0 {
		target = opts[0]
	}
	switch {
	case target == launchTargetCustom:
		cmd := strings.TrimSpace(w.quickLaunchCustomCmd)
		if cmd == "" {
			return "", "", fmt.Errorf("请先输入自定义启动命令")
		}
		return cmd, "", nil
	case target == launchTargetShell:
		return "shell", "", nil
	case strings.HasPrefix(target, "预设: "):
		rest := strings.TrimPrefix(target, "预设: ")
		if idx := strings.LastIndex(rest, " ("); idx > 0 && strings.HasSuffix(rest, ")") {
			profileID := strings.TrimSpace(rest[:idx])
			agent := strings.TrimSpace(strings.TrimSuffix(rest[idx+2:], ")"))
			if agent == "" {
				agent = protocol.AgentCodex
			}
			return agent, profileID, nil
		}
		return rest, "", nil
	default:
		return target, "", nil
	}
}

func (w *Workbench) renderQuickLaunchControls(c *ui.Context, keyPrefix, targetDir string, compact bool) {
	kc := c.Key(keyPrefix + "-launcher")
	opts := w.launchTargetOptions()
	ui.Column(kc).Gap(4).FillWidth().Children(func() {
		ui.Row(kc.Key("row")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Select(kc.Key("target"), &w.quickLaunchTarget, opts).
				Label("选择启动类型").Grow(1)
			btn := ui.PrimaryButton(kc.Key("launch"), "+ 新建会话").
				Label("新建会话").Disabled(w.quickLaunchBusy)
			if compact {
				btn.Padding(3, 8).FontSize(11)
			}
			if btn.Clicked() {
				w.quickLaunchSelected(targetDir)
			}
		})
		if w.quickLaunchTarget == launchTargetCustom {
			in := ui.TextInput(kc.Key("custom"), &w.quickLaunchCustomCmd).
				Placeholder("输入命令或路径，例如 claude、pi、codex -m o3").
				Label("自定义启动命令").Disabled(w.quickLaunchBusy).FillWidth()
			if in.Submitted() {
				w.quickLaunchSelected(targetDir)
			}
		}
	})
}

type railWorkspaceGroup struct {
	WorkspacePath string
	Label         string
	Tasks         []railTaskVM
}

// renderLeftRail renders the workspace-grouped left vertical session & worker
// rail with one-click clean Agent launch buttons, live Git branch / worktree
// badges, +N/-M diff stats, active tool summaries, and high-contrast Attention Rings.
func (w *Workbench) renderLeftRail(c *ui.Context) {
	t := c.Theme()
	activeDir := w.activeWorkspacePath()

	ui.Column(c).Fill().Background(t.Background).
		BorderWidth(0, 1, 0, 0).BorderColor(t.Border).Children(func() {
		// Rail header + one-click Agent launcher.
		ui.Column(c).Padding(8, 10).Gap(6).
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(c, "任务与成员").Bold().FontSize(12).Grow(1)
				ui.Badge(c, fmt.Sprintf("%d", len(w.uiRailTasks)))
				if len(w.uiAttentionQueue) > 0 {
					top := w.uiAttentionQueue[0]
					ui.Badge(c, fmt.Sprintf("阻塞 %d", len(w.uiAttentionQueue))).
						Background(attentionColor(t, top.Severity)).
						TextColor(attentionTextColor(t, top.Severity))
				}
			})

			// Quick clean terminal launcher for daily multi-Agent usage.
			ui.Row(c.Key("quick-launch-dir")).Gap(4).AlignItems(ui.Center).FillWidth().Children(func() {
				dirName := "未选择目录"
				if activeDir != "" {
					dirName = filepath.Base(activeDir)
				}
				ui.Text(c, "项目: "+dirName).FontSize(11).TextColor(t.TextMuted).SingleLine().Grow(1)
				if ui.Button(c.Key("rail-pick-dir"), "切换").Label("切换启动目录").Padding(2, 6).FontSize(10).Disabled(w.quickLaunchBusy).Clicked() {
					if picked, err := w.pickProjectDir(activeDir); err == nil && picked != "" {
						w.selectedWorkspace = picked
						w.requestRedraw()
					}
				}
			})
			w.renderQuickLaunchControls(c, "rail", activeDir, true)

			hiddenCount := 0
			for _, vm := range w.uiRailTasks {
				if vm.Task.Status.Terminal() {
					hiddenCount++
				}
			}
			ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Checkbox(c.Key("hide-terminal"), &w.hideCompletedTasks, "隐藏已完结")
				if w.hideCompletedTasks && hiddenCount > 0 {
					ui.Text(c, fmt.Sprintf("已隐藏 %d", hiddenCount)).FontSize(10).TextColor(t.TextMuted)
				}
			})
		})

		ui.Scroll(c).Grow(1).FillWidth().Padding(8).Children(func() {
			ui.Column(c).Gap(8).FillWidth().Children(func() {
				if len(w.uiRailTasks) == 0 {
					ui.Text(c, "暂无进行中任务").FontSize(12).TextColor(t.TextMuted)
					return
				}

				groups := make([]railWorkspaceGroup, 0)
				groupIdx := make(map[string]int)
				for _, vm := range w.uiRailTasks {
					if w.hideCompletedTasks && vm.Task.Status.Terminal() {
						continue
					}
					wsKey := vm.WorkspacePath
					idx, ok := groupIdx[wsKey]
					if !ok {
						label := filepath.Base(wsKey)
						if wsKey == "" || label == "." || label == string(filepath.Separator) {
							label = "默认项目"
						}
						idx = len(groups)
						groupIdx[wsKey] = idx
						groups = append(groups, railWorkspaceGroup{
							WorkspacePath: wsKey,
							Label:         label,
						})
					}
					groups[idx].Tasks = append(groups[idx].Tasks, vm)
				}

				if len(groups) == 0 {
					ui.Text(c, "当前均为已完结任务，取消勾选「隐藏已完结」可查看。").FontSize(11).TextColor(t.TextMuted).Wrap()
					return
				}

				for gi, grp := range groups {
					gc := c.Key(fmt.Sprintf("ws-group-%d-%s", gi, grp.Label))
					ui.Column(gc).Gap(6).FillWidth().Children(func() {
						ui.Row(gc.Key("hdr")).Gap(4).AlignItems(ui.Center).FillWidth().Children(func() {
							ui.Text(gc.Key("name"), "📁 "+grp.Label).Bold().FontSize(11).TextColor(t.TextMuted).SingleLine().Grow(1)
							if grp.WorkspacePath != "" {
								wsDir := grp.WorkspacePath
								if ui.Button(gc.Key("add-session"), "+ 会话").Label("在项目新建会话 "+wsDir).Padding(1, 6).FontSize(10).Disabled(w.quickLaunchBusy).Clicked() {
									w.quickLaunchSelected(wsDir)
								}
							}
						})
						for _, vm := range grp.Tasks {
							w.renderRailTaskCard(gc, vm)
						}
					})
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
					Label("跳转处理 "+vm.Task.ID).
					Padding(2, 6).FontSize(11).Clicked() {
					w.jumpToAttention(attn)
				}
			})
		}

		// Clickable task title header (selects task and resets worker scope).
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
			w.focusedWorkerID = ""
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
	isFocused := w.uiTaskID == task.ID && w.focusedWorkerID == wk.ID

	row := ui.ButtonBase(wc).
		Label("成员 @"+wk.Name+" "+task.ID).
		Padding(5, 6).Radius(6).FillWidth()
	if wvm.Attention != nil {
		row.Border(2, attentionColor(t, wvm.Attention.Severity)).Background(t.Background)
	} else if isFocused {
		row.Border(2, t.Accent).Background(t.Surface)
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
		w.selectTask(task.ID)
		w.focusedWorkerID = wk.ID
		w.boardRecipient = wk.Name
		w.inspectorOverride[task.ID] = true
		if wvm.Attention != nil {
			w.sideTab = wvm.Attention.TargetTab
			w.setNotice(fmt.Sprintf("已聚焦 @%s · %s", wk.Name, wvm.Attention.Badge))
		} else {
			w.sideTab = sideTabStream
			w.setNotice(fmt.Sprintf("已聚焦成员 @%s", wk.Name))
		}
	}
}

func (w *Workbench) renderTerminalPane(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Fill().Children(func() {
		ui.Row(c).Padding(6, 10).Gap(6).Wrap().AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			label := "前台终端"
			if w.uiSnap != nil {
				label = fmt.Sprintf("%s · %s · %s", w.uiSnap.Task.LeadAgent, filepath.Base(w.uiSnap.Workspace.RootPath), w.uiSnap.Task.Title)
			}
			ui.Text(c, label).Bold().FontSize(12).SingleLine().Grow(1)

			if w.uiSnap != nil && w.uiSnap.UnreadLeadCount > 0 {
				ui.Badge(c, fmt.Sprintf("未读 %d", w.uiSnap.UnreadLeadCount)).
					Background(t.Warning).TextColor(t.Background)
			}
			taskID := w.uiTaskID
			if !w.shouldShowInspector() && w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() {
				if ui.Button(c.Key("term-add-member"), "派出成员").Padding(2, 6).FontSize(11).Clicked() {
					w.openMemberComposer()
				}
				lifecycleBusy := w.review.taskLifecyclePending[taskID]
				if ui.Button(c.Key("term-complete"), "完工").Label("标记完工 " + taskID).Padding(2, 6).FontSize(11).Disabled(lifecycleBusy).Clicked() {
					w.completeTaskAction(taskID)
				}
				if ui.Button(c.Key("term-cancel"), "取消").Label("取消任务 " + taskID).Padding(2, 6).FontSize(11).Disabled(lifecycleBusy).Clicked() {
					w.cancelTaskAction(taskID)
				}
			}
			if w.uiSnap != nil {
				if w.shouldShowInspector() {
					if ui.Button(c.Key("toggle-inspector"), "收起侧栏").Padding(2, 6).FontSize(11).Clicked() {
						if w.page != pageWorkbench {
							w.closePage()
						}
						w.inspectorOverride[taskID] = false
						w.requestRedraw()
					}
				} else {
					if ui.Button(c.Key("toggle-inspector"), "展开侧栏").Padding(2, 6).FontSize(11).Clicked() {
						w.inspectorOverride[taskID] = true
						w.requestRedraw()
					}
				}
			}
			if w.uiConn != nil {
				if ui.Button(c, "清屏").Padding(2, 6).FontSize(11).Clicked() {
					conn := w.uiConn
					w.runAction(func(_ context.Context) {
						if err := conn.ClearScreen(); err != nil {
							w.setNotice(fmt.Sprintf("清屏失败: %v", err))
						}
					})
				}
			}
			if w.uiSessionID != "" {
				if ui.Button(c, "重连终端").Padding(2, 6).FontSize(11).Clicked() {
					w.runAction(func(ctx context.Context) {
						if err := w.connectTaskTerminal(ctx, taskID, reconnectTerminal); err != nil {
							w.setNotice(fmt.Sprintf("重连终端失败：%v", err))
						}
					})
				}
			} else if w.uiSnap != nil {
				if ui.PrimaryButton(c, "打开负责人会话").Padding(2, 8).FontSize(11).Clicked() {
					w.openLead(taskID)
				}
			}
		})

		if w.uiTerm != nil {
			view := terminal.View(c, w.uiTerm).Grow(1).FillWidth().AutoFocus()
			if w.focusTerminal {
				view.Focus()
				w.focusTerminal = false
			}
		} else {
			ui.Column(c).Grow(1).FillWidth().Padding(24).Gap(10).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				if w.uiSnap != nil {
					ui.Text(c, "此任务尚未连接负责人会话").Bold()
					ui.Text(c, w.uiSnap.Workspace.RootPath).TextColor(t.TextMuted).FontSize(12)
				}
			})
		}
	})
}

func (w *Workbench) renderWorkerConsolePane(c *ui.Context, wk protocol.Worker) {
	t := c.Theme()
	taskID := w.uiSnap.Task.ID
	stats := WorkerDiffStats(wk, w.uiDiffs)

	ui.Column(c.Key("worker-console-"+wk.ID)).Fill().Children(func() {
		// Console header bar with prominent return-to-lead-terminal CTA.
		ui.Row(c.Key("console-hdr")).Padding(6, 10).Gap(6).Wrap().AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			if ui.Button(c.Key("console-back"), "⬅ 回到主终端").Label("回到主终端").Padding(3, 8).FontSize(11).Clicked() {
				w.focusedWorkerID = ""
				w.boardRecipient = ""
				w.focusTerminal = true
				w.requestRedraw()
			}
			ui.Text(c.Key("console-title"), fmt.Sprintf("🤖 @%s · %s · %s", wk.Name, wk.Role, wk.ProfileID)).
				Bold().FontSize(12).SingleLine().Grow(1)

			stBadge := ui.Badge(c.Key("console-status"), string(wk.Status))
			switch wk.Status {
			case protocol.WorkerRunning:
				stBadge.Background(t.Accent).TextColor(t.AccentText)
			case protocol.WorkerWaitingPermission, protocol.WorkerWaitingClarification:
				stBadge.Background(t.Warning).TextColor(t.Background)
			case protocol.WorkerFailed, protocol.WorkerQuotaExhausted:
				stBadge.Background(t.Danger).TextColor(t.AccentText)
			}
			if !stats.Empty() {
				ui.Badge(c.Key("console-diffstat"), stats.Format())
			}
			if !w.shouldShowInspector() {
				if ui.Button(c.Key("console-open-insp"), "展开侧栏").Padding(2, 6).FontSize(11).Clicked() {
					w.inspectorOverride[taskID] = true
					w.requestRedraw()
				}
			} else {
				if ui.Button(c.Key("console-close-insp"), "收起侧栏").Padding(2, 6).FontSize(11).Clicked() {
					w.inspectorOverride[taskID] = false
					w.requestRedraw()
				}
			}
		})

		// Full chronological execution transcript for this worker.
		ui.Scroll(c.Key("console-scroll")).Grow(1).FillWidth().Padding(12).Children(func() {
			ui.Column(c.Key("console-body")).Gap(10).FillWidth().Children(func() {
				// Metadata strip.
				ui.Column(c.Key("console-meta")).Padding(8).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(4).FillWidth().Children(func() {
					ui.Row(c.Key("console-meta-row")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
						ui.Badge(c.Key("console-driver"), "驱动: "+wk.Driver)
						if wk.BranchName != "" {
							ui.Badge(c.Key("console-branch"), "分支: "+wk.BranchName)
						} else {
							ui.Badge(c.Key("console-shared"), "共享工作区")
						}
						if wk.HeadSHA != "" {
							ui.Badge(c.Key("console-sha"), "SHA "+shortSHA(wk.HeadSHA))
						}
					})
					if wk.WorktreePath != "" {
						ui.Text(c.Key("console-wt"), "工作目录: "+wk.WorktreePath).FontSize(11).TextColor(t.TextMuted)
					}
					if wk.LastError != "" {
						ui.Text(c.Key("console-err"), "最近错误: "+wk.LastError).FontSize(11).TextColor(t.Danger).Wrap()
					}
				})

				// Section 1: Chronological board messages involving this worker (including brief & verifications).
				var posts []protocol.BoardPost
				for _, p := range w.uiBoard {
					if boardPostMatchesWorker(p, wk) {
						posts = append(posts, p)
					}
				}
				ui.Text(c.Key("console-board-hdr"), fmt.Sprintf("派工与消息板往来（%d 条）", len(posts))).Bold().FontSize(12)
				if len(posts) == 0 {
					ui.Text(c.Key("console-board-empty"), "暂无涉及此成员的消息板记录。").FontSize(11).TextColor(t.TextMuted)
				} else {
					for _, post := range posts {
						pc := c.Key(fmt.Sprintf("console-post-%d-%s", post.Seq, post.ID))
						ui.Column(pc).Padding(8).Radius(6).Background(t.Surface).Border(1, t.Border).Gap(4).FillWidth().Children(func() {
							ui.Row(pc.Key("row")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
								ui.Text(pc.Key("seq"), fmt.Sprintf("#%d", post.Seq)).Bold().FontSize(11)
								ui.Badge(pc.Key("kind"), string(post.Kind))
								ui.Text(pc.Key("author"), "@"+post.AuthorID).Bold().FontSize(11)
								if len(post.Recipients) > 0 {
									ui.Text(pc.Key("to"), "→ @"+strings.Join(post.Recipients, ", @")).FontSize(11).TextColor(t.TextMuted)
								}
								if post.RefSHA != "" {
									ui.Badge(pc.Key("sha"), "SHA "+shortSHA(post.RefSHA))
								}
							})
							ui.Text(pc.Key("body"), post.Body).FontSize(12).Wrap()
						})
					}
				}

				// Section 2: Complete untruncated ACP execution & tool stream for this worker.
				var acts []protocol.WorkerActivityEvent
				for _, act := range w.uiActivities {
					if (act.WorkerID != "" && act.WorkerID == wk.ID) ||
						(act.WorkerName != "" && act.WorkerName == wk.Name) {
						acts = append(acts, act)
					}
				}
				ui.Text(c.Key("console-act-hdr"), fmt.Sprintf("完整执行流与工具调用（%d 条）", len(acts))).Bold().FontSize(12)
				if len(acts) == 0 {
					ui.Text(c.Key("console-act-empty"), "等待此成员输出工具调用或执行事件…").FontSize(11).TextColor(t.TextMuted)
				} else {
					for i, act := range acts {
						ac := c.Key(fmt.Sprintf("console-act-%d-%s", i, act.Timestamp.Format("150405.000")))
						ui.Column(ac).Padding(8).Radius(6).Border(1, t.Border).Gap(3).FillWidth().Children(func() {
							hdr := fmt.Sprintf("[%s] %s", act.Timestamp.Format("15:04:05"), act.Kind)
							if act.ToolName != "" {
								hdr += " · " + act.ToolName
							}
							ui.Text(ac.Key("hdr"), hdr).FontSize(11).TextColor(t.TextMuted)
							if act.Text != "" {
								ui.Text(ac.Key("txt"), act.Text).FontSize(12).Wrap()
							}
						})
					}
				}
			})
		})

		// Bottom direct command bar for this worker.
		if !w.uiSnap.Task.Status.Terminal() {
			ui.Row(c.Key("console-compose")).Padding(8, 10).Gap(8).AlignItems(ui.Center).
				BorderWidth(1, 0, 0, 0).BorderColor(t.Border).FillWidth().Children(func() {
				draft := w.workerConsoleDraft[wk.ID]
				in := ui.TextInput(c.Key("console-input"), &draft).
					Placeholder("直接对 @"+wk.Name+" 下达指令（回车发送并唤醒）").
					Label("向成员发指令 " + wk.Name).
					Disabled(w.boardSending).
					Grow(1)
				w.workerConsoleDraft[wk.ID] = draft
				if ui.PrimaryButton(c.Key("console-send"), "发送").
					Label("发送控制台指令 "+wk.Name).
					Disabled(w.boardSending || strings.TrimSpace(draft) == "").
					Clicked() || in.Submitted() {
					w.workerConsoleDraft[wk.ID] = ""
					w.sendBoardInstruction(taskID, wk.Name, draft)
				}
			})
		}
	})
}

func (w *Workbench) focusedWorker() *protocol.Worker {
	if w.uiSnap == nil || w.focusedWorkerID == "" {
		return nil
	}
	for i := range w.uiSnap.Workers {
		if w.uiSnap.Workers[i].ID == w.focusedWorkerID {
			wk := w.uiSnap.Workers[i]
			return &wk
		}
	}
	return nil
}

type triageBundle struct {
	perms           []protocol.PermissionRequest
	clarifications  []protocol.BoardPost
	merges          []protocol.MergeConflictInfo
	interventions   []protocol.Worker
	escalationAlert string
	total           int
}

func (w *Workbench) collectTriageData(focused *protocol.Worker) triageBundle {
	var b triageBundle
	if w.uiSnap == nil {
		return b
	}
	limit := w.uiSnap.Task.ReworkLimit
	if limit <= 0 {
		limit = protocol.DefaultReworkLimit
	}

	for _, p := range w.pendingPermissions() {
		if focused != nil && p.WorkerID != focused.ID {
			continue
		}
		b.perms = append(b.perms, p)
	}
	for _, post := range w.clarificationPosts() {
		if focused != nil {
			postWorkerID, _ := post.Metadata["worker_id"].(string)
			if post.AuthorID != focused.Name && post.AuthorID != focused.ID && postWorkerID != focused.ID {
				continue
			}
		}
		b.clarifications = append(b.clarifications, post)
	}
	for _, m := range w.uiInbox.WaitingMerge {
		if focused != nil && m.WorkerID != focused.ID && m.WorkerName != focused.Name &&
			(focused.BranchName == "" || m.BranchName != focused.BranchName) {
			continue
		}
		b.merges = append(b.merges, m)
	}
	for _, wk := range w.uiSnap.Workers {
		if focused != nil && wk.ID != focused.ID {
			continue
		}
		if wk.ReworkCount >= limit || wk.Status == protocol.WorkerQuotaExhausted || wk.Status == protocol.WorkerFailed {
			b.interventions = append(b.interventions, wk)
		}
	}

	if !w.uiSnap.Task.Status.Terminal() && len(b.interventions) == 0 && focused == nil {
		w.mu.Lock()
		escSeq, escFlagged := w.store.escalations[w.uiSnap.Task.ID]
		w.mu.Unlock()
		boardEsc, _, escBody, boardResolved, resolvedSeq := boardEscalationState(w.uiBoard)
		if boardEsc || (escFlagged && (!boardResolved || (escSeq > 0 && resolvedSeq > 0 && escSeq > resolvedSeq))) {
			if strings.TrimSpace(escBody) != "" {
				b.escalationAlert = strings.TrimSpace(escBody)
			} else {
				b.escalationAlert = "返工达到熔断上限，等待处理"
			}
		}
	}

	b.total = len(b.perms) + len(b.clarifications) + len(b.merges) + len(b.interventions)
	if b.escalationAlert != "" {
		b.total++
	}
	return b
}

func (w *Workbench) workerNameByID(workerID string) string {
	if w.uiSnap == nil || workerID == "" {
		return workerID
	}
	for _, wk := range w.uiSnap.Workers {
		if wk.ID == workerID {
			return wk.Name
		}
	}
	return workerID
}

func (w *Workbench) renderSidePanel(c *ui.Context) {
	t := c.Theme()
	triage := w.collectTriageData(nil)

	ui.Column(c).Fill().Children(func() {
		ui.Row(c).Padding(8, 10).Gap(8).AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			ui.Segmented(c, &w.sideTab, "协作与待办", "Diff").
				FillEqually().Label("侧栏视图").Grow(1)
			if triage.total > 0 {
				ui.Badge(c, fmt.Sprintf("待办 %d", triage.total)).
					Background(t.Warning).TextColor(t.Background)
			}
		})

		ui.Scroll(c).Grow(1).FillWidth().Padding(12).Children(func() {
			switch w.sideTab {
			case sideTabDiff:
				w.renderDiffTab(c)
			default:
				w.renderStreamTab(c)
			}
		})
	})
}

func (w *Workbench) renderStreamTab(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Gap(12).FillWidth().Children(func() {
		if w.uiSnap == nil {
			ui.Text(c, "请在左侧任务栏选择一个协作任务以查看协作与待办。").TextColor(t.TextMuted)
			return
		}
		taskID := w.uiSnap.Task.ID
		focused := w.focusedWorker()

		if focused != nil {
			ui.Row(c.Key("focus-banner")).Padding(8, 10).Radius(8).Gap(8).Wrap().AlignItems(ui.Center).
				Background(t.Surface).Border(1.5, t.Accent).FillWidth().Children(func() {
				ui.Text(c, "当前聚焦: @"+focused.Name).Bold().FontSize(12).Grow(1)
				ui.Badge(c, string(focused.Role))
				ui.Badge(c, string(focused.Status))
				if focused.BranchName != "" || !WorkerDiffStats(*focused, w.uiDiffs).Empty() {
					if ui.Button(c.Key("focus-diff"), "查看成员 Diff").Padding(2, 8).FontSize(11).Clicked() {
						w.showWorkerDiff(taskID, *focused)
					}
				}
				if ui.Button(c.Key("clear-focus"), "查看全部成员").Padding(2, 8).FontSize(11).Clicked() {
					w.focusedWorkerID = ""
					w.boardRecipient = ""
					w.requestRedraw()
				}
			})
		}

		triage := w.collectTriageData(focused)

		// 1. Unified Triage Queue (permissions, clarifications, merges, circuit-breakers/quota).
		w.renderTriageSection(c, taskID, focused)

		// 2. Task strategy, approval mode, merge auth, and task completion/cancel controls.
		w.renderTaskPolicyCard(c)

		if triage.total == 0 {
			// When nothing blocks triage, elevate the message board conversation above worker cards.
			w.renderTimelineSection(c, focused)
			w.renderWorkersSection(c, focused)
		} else {
			// Keep live worker controls directly accessible beneath triage alerts.
			w.renderWorkersSection(c, focused)
			w.renderTimelineSection(c, focused)
		}
	})
}

func (w *Workbench) renderTriageSection(c *ui.Context, taskID string, focused *protocol.Worker) {
	t := c.Theme()
	triage := w.collectTriageData(focused)
	if triage.total == 0 {
		return
	}

	curMode := w.uiSnap.Task.LeadApprovalMode
	limit := w.uiSnap.Task.ReworkLimit
	if limit <= 0 {
		limit = protocol.DefaultReworkLimit
	}

	profileIDs := make([]string, 0, len(w.uiProfiles))
	for _, p := range availableMemberProfiles(w.uiProfiles) {
		profileIDs = append(profileIDs, p.ID)
	}

	ui.Column(c.Key("triage-section")).Padding(8).Radius(8).Gap(5).
		Background(t.Surface).Border(1.5, t.Warning).FillWidth().Children(func() {
		ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Text(c, fmt.Sprintf("待你拍板（%d）", triage.total)).Bold().FontSize(12).Grow(1)
			ui.Badge(c, "需处理").Background(t.Warning).TextColor(t.Background)
		})

		// 1a. Pending permissions.
		if len(triage.perms) > 0 {
			ui.Text(c, fmt.Sprintf("待确认权限请求（%d）", len(triage.perms))).Bold().FontSize(11)
			for _, perm := range triage.perms {
				pr := perm
				pc := c.Key("triage-perm-" + pr.ID)
				borderCol := t.Border
				if pr.NonDelegable {
					borderCol = t.Danger
				}
				ui.Column(pc).Padding(6).Radius(6).Background(t.Background).Border(1, borderCol).Gap(4).FillWidth().Children(func() {
					ui.Row(pc).Gap(5).Wrap().AlignItems(ui.Center).Children(func() {
						ui.Text(pc, pr.ToolName).Bold().FontSize(11)
						if wname := w.workerNameByID(pr.WorkerID); wname != "" {
							ui.Badge(pc, "@"+wname)
						}
						if pr.MatchedRule != "" {
							ui.Badge(pc, pr.MatchedRule)
						}
						if pr.NonDelegable {
							ui.Badge(pc, "不可委托红线").Background(t.Danger).TextColor(t.AccentText)
						}
						ui.Text(pc, pr.CommandOrPath).FontSize(11).SingleLine().Grow(1)
					})
					if pr.Reason != "" {
						ui.Text(pc, pr.Reason).FontSize(10).TextColor(t.TextMuted).SingleLine()
					}
					ui.Row(pc).Gap(6).Wrap().Children(func() {
						if ui.PrimaryButton(pc.Key("allow"), "允许一次").Label("允许一次 " + pr.ID).Padding(2, 8).FontSize(11).Clicked() {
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
						if !pr.NonDelegable && curMode != protocol.ApprovalAlwaysAllow {
							if ui.Button(pc.Key("allow-always"), "允许并持续同意").Label("允许并持续同意 " + pr.ID).Padding(2, 8).FontSize(11).Clicked() {
								w.removePendingPermissionLocal(taskID, pr.ID)
								w.runAction(func(ctx context.Context) {
									_, err := w.client.ApprovePermission(ctx, taskID, pr.ID, protocol.ApprovePermissionRequest{
										Decision:  protocol.DecisionAllow,
										DecidedBy: protocol.DecidedByUser,
										Reason:    "approved and switched to always_allow in desktop workbench",
									})
									if err != nil {
										w.setNotice(fmt.Sprintf("放行权限失败: %v", err))
										_ = w.RefreshTask(ctx, taskID)
										return
									}
									_, modeErr := w.client.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
										Mode:      protocol.ApprovalAlwaysAllow,
										UpdatedBy: protocol.MemberUser,
									})
									if modeErr != nil {
										w.setNotice(fmt.Sprintf("已允许 %s，但开启持续同意失败: %v", pr.ToolName, modeErr))
									} else {
										w.setNotice(fmt.Sprintf("已允许 %s 并开启本任务持续同意", pr.ToolName))
									}
									_ = w.RefreshTask(ctx, taskID)
								})
							}
						}
						if ui.Button(pc.Key("deny"), "拒绝").Label("拒绝 " + pr.ID).Padding(2, 8).FontSize(11).Clicked() {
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
		}

		// 1b. Pending clarifications.
		if len(triage.clarifications) > 0 {
			ui.Text(c, fmt.Sprintf("设计/业务澄清问题（%d）", len(triage.clarifications))).Bold().FontSize(11)
			for _, post := range triage.clarifications {
				p := post
				pc := c.Key("triage-clarify-" + p.ID)
				draft := w.replyDrafts[p.ID]
				ui.Column(pc).Padding(6).Radius(6).Background(t.Background).Border(1, t.Border).Gap(4).FillWidth().Children(func() {
					ui.Row(pc).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Text(pc, fmt.Sprintf("#%d @%s", p.Seq, p.AuthorID)).Bold().FontSize(11)
						ui.Badge(pc, "待澄清").Background(t.Warning).TextColor(t.Background)
						ui.Text(pc, p.Body).FontSize(11).Wrap().Grow(1)
					})
					sending := w.review.repliesPending[p.ID]
					ui.Row(pc).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
						in := ui.TextInput(pc.Key("input"), &draft).Placeholder("输入答复内容，回车发送").Label("回复 " + p.AuthorID).Disabled(sending).Grow(1)
						w.replyDrafts[p.ID] = draft
						if ui.PrimaryButton(pc.Key("send"), "发送答复").Label("发送答复 "+p.ID).Padding(2, 8).FontSize(11).Disabled(sending || strings.TrimSpace(draft) == "").Clicked() || in.Submitted() {
							w.sendClarificationReply(taskID, p, draft)
						}
					})
				})
			}
		}

		// 1c. Waiting worktree merges.
		if len(triage.merges) > 0 {
			ui.Text(c, fmt.Sprintf("Worktree 分支待合入（%d）", len(triage.merges))).Bold().FontSize(11)
			for _, item := range triage.merges {
				m := item
				mc := c.Key("triage-merge-" + m.WorkerID + "-" + m.BranchName)
				mergeKey := taskID + "|" + m.WorkerID + "|" + m.BranchName
				merging := w.review.mergesPending[mergeKey]
				ui.Column(mc).Padding(6).Radius(6).Background(t.Background).Border(1, t.Border).Gap(4).FillWidth().Children(func() {
					ui.Row(mc).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
						ui.Text(mc, m.BranchName).Bold().FontSize(11)
						ui.Badge(mc, m.Reason).Background(t.Warning).TextColor(t.Background)
						if m.HeadSHA != "" {
							ui.Badge(mc, "SHA "+shortSHA(m.HeadSHA))
						}
					})
					if m.Message != "" {
						ui.Text(mc, m.Message).FontSize(11).SingleLine()
					}
					if len(m.ConflictedFiles) > 0 {
						ui.Text(mc, "冲突文件: "+strings.Join(m.ConflictedFiles, ", ")).FontSize(10).TextColor(t.Danger)
					}
					ui.Row(mc).Gap(6).Wrap().Children(func() {
						if ui.PrimaryButton(mc.Key("merge"), "仅本次合入").Label("仅本次合入 " + m.BranchName).Padding(2, 8).FontSize(11).Disabled(merging).Clicked() {
							w.mergeBranch(taskID, m, false)
						}
						if !w.uiSnap.Task.AllowLeadMerge {
							if ui.Button(mc.Key("merge-allow"), "合入并开启持续代合入").Label("合入并开启持续代合入 " + m.BranchName).Padding(2, 8).FontSize(11).Disabled(merging).Clicked() {
								w.mergeBranch(taskID, m, true)
							}
						}
						if ui.Button(mc.Key("viewdiff"), "查看分支 Diff").Label("查看分支 Diff " + m.BranchName).Padding(2, 8).FontSize(11).Clicked() {
							w.showMergeDiff(taskID, m)
						}
					})
				})
			}
		}

		// 1d. Circuit-broken / quota-exhausted / failed workers with inline reason.
		if len(triage.interventions) > 0 || triage.escalationAlert != "" {
			ui.Text(c, "需干预成员").Bold().FontSize(12)
			for _, wk := range triage.interventions {
				witem := wk
				ic := c.Key("triage-wk-" + witem.ID)
				ui.Column(ic).Padding(8).Radius(6).Background(t.Background).Border(1.5, t.Danger).Gap(6).FillWidth().Children(func() {
					ui.Row(ic).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
						ui.Text(ic, "@"+witem.Name).Bold().FontSize(12)
						if witem.ReworkCount >= limit {
							ui.Badge(ic, fmt.Sprintf("熔断 %d/%d", witem.ReworkCount, limit)).Background(t.Danger).TextColor(t.AccentText)
						}
						if witem.Status == protocol.WorkerQuotaExhausted {
							ui.Badge(ic, "配额耗尽").Background(t.Danger).TextColor(t.AccentText)
						} else if witem.Status == protocol.WorkerFailed {
							ui.Badge(ic, "执行失败").Background(t.Danger).TextColor(t.AccentText)
						}
						ui.Badge(ic, witem.ProfileID)
					})
					if reason := LatestWorkerFailureSummary(witem, w.uiBoard); reason != "" {
						ui.Text(ic, "原因摘要: "+reason).FontSize(11).TextColor(t.Danger).Wrap()
					}
					guide := w.retryDrafts[witem.ID]
					in := ui.TextInput(ic.Key("guide"), &guide).
						Placeholder("附言指导重试（可选，例如：保留导出签名后重试）").
						Label("干预指导 " + witem.Name).FillWidth()
					w.retryDrafts[witem.ID] = guide
					ui.Row(ic).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
						if ui.PrimaryButton(ic.Key("retry"), "附言重试").Label("干预重试 " + witem.Name).Clicked() || in.Submitted() {
							prompt := strings.TrimSpace(guide)
							w.retryDrafts[witem.ID] = ""
							w.triggerWorkerRetry(taskID, witem, prompt)
						}
						if len(profileIDs) > 0 {
							chosen := w.selectSwitchTarget(witem, profileIDs)
							ui.Select(ic.Key("sel"), &chosen, profileIDs).Label("干预目标预设 " + witem.Name)
							w.switchChoice[witem.ID] = chosen
							targetProfile := chosen
							if ui.Button(ic.Key("switch"), "换预设续跑").Label("干预换预设 " + witem.Name).Clicked() {
								w.triggerSwitchProfile(taskID, witem, targetProfile)
							}
						}
						if witem.BranchName != "" || !WorkerDiffStats(witem, w.uiDiffs).Empty() {
							if ui.Button(ic.Key("diff"), "查看分支 Diff").Label("查看干预 Diff " + witem.Name).Clicked() {
								w.showWorkerDiff(taskID, witem)
							}
						}
					})
				})
			}
			if triage.escalationAlert != "" {
				ui.Column(c.Key("triage-esc-alert")).Padding(8).Radius(6).Background(t.Background).Border(1.5, t.Danger).Gap(4).FillWidth().Children(func() {
					ui.Text(c, "返工熔断升级").Bold().FontSize(12).TextColor(t.Danger)
					ui.Text(c, triage.escalationAlert).FontSize(11).Wrap()
				})
			}
		}
	})
}

func (w *Workbench) renderTaskPolicyCard(c *ui.Context) {
	t := c.Theme()
	snap := w.uiSnap
	taskID := snap.Task.ID
	curMode := snap.Task.LeadApprovalMode

	ui.Column(c.Key("task-policy")).Padding(8).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(5).FillWidth().Children(func() {
		ui.Row(c).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Text(c, snap.Task.Title).Bold().FontSize(12).SingleLine().Grow(1)
			stBadge := ui.Badge(c, taskStatusLabel(snap.Task.Status))
			switch snap.Task.Status {
			case protocol.TaskWaitingConfirmation, protocol.TaskWaitingMerge:
				stBadge.Background(t.Warning).TextColor(t.Background)
			case protocol.TaskCompleted:
				stBadge.Background(t.Success).TextColor(t.Background)
			case protocol.TaskFailed:
				stBadge.Background(t.Danger).TextColor(t.AccentText)
			}
			if !snap.Task.Status.Terminal() {
				lifecycleBusy := w.review.taskLifecyclePending[taskID]
				if ui.Button(c.Key("review-lead"), "终端").Label("回到负责人会话").Padding(2, 6).FontSize(11).Clicked() {
					w.openLead(taskID)
				}
				if ui.PrimaryButton(c.Key("complete-task"), "完工").Label("标记完工 " + taskID).Padding(2, 6).FontSize(11).Disabled(lifecycleBusy).Clicked() {
					w.completeTaskAction(taskID)
				}
				if ui.Button(c.Key("cancel-task"), "取消").Label("取消任务 " + taskID).Padding(2, 6).FontSize(11).Disabled(lifecycleBusy).Clicked() {
					w.cancelTaskAction(taskID)
				}
			}
		})
		if strings.TrimSpace(snap.Task.Goal) != "" {
			ui.Text(c, snap.Task.Goal).FontSize(11).TextColor(t.TextMuted).SingleLine()
		}

		// Compact approval mode + merge authorization strip.
		ui.Row(c).Gap(6).AlignItems(ui.Center).Wrap().FillWidth().Children(func() {
			ui.Badge(c, "负责人: "+snap.Task.LeadAgent)
			ui.Text(c, "当前模式: "+string(curMode)).FontSize(11).TextColor(t.TextMuted)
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
				w.changeApprovalMode(taskID, targetMode)
			}
			if !snap.Task.Status.Terminal() {
				if curMode == protocol.ApprovalManual {
					if ui.Button(c.Key("mode-lead"), "切为委托").Label("设为委托负责人").Padding(2, 6).FontSize(11).Clicked() {
						w.changeApprovalMode(taskID, protocol.ApprovalLeadDelegated)
					}
				} else if curMode == protocol.ApprovalLeadDelegated {
					if ui.Button(c.Key("mode-manual"), "切为手动").Label("设为手动审批").Padding(2, 6).FontSize(11).Clicked() {
						w.changeApprovalMode(taskID, protocol.ApprovalManual)
					}
				}
				w.renderMergeAuthorization(c.Key("task-merge-authorization"), snap.Task)
			}
		})
	})
}

func (w *Workbench) changeApprovalMode(taskID string, targetMode protocol.ApprovalMode) {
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

func (w *Workbench) selectSwitchTarget(wk protocol.Worker, profileIDs []string) string {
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
	return chosen
}

func (w *Workbench) triggerWorkerRetry(taskID string, wk protocol.Worker, prompt string) {
	w.runAction(func(ctx context.Context) {
		if _, err := w.client.RetryWorker(ctx, taskID, wk.ID, prompt); err != nil {
			w.setNotice(fmt.Sprintf("重试 @%s 失败: %v", wk.Name, err))
			return
		}
		w.mu.Lock()
		delete(w.store.escalations, taskID)
		w.mu.Unlock()
		if prompt != "" {
			w.setNotice(fmt.Sprintf("已附言触发 @%s 重试", wk.Name))
		} else {
			w.setNotice(fmt.Sprintf("已触发 @%s 重试", wk.Name))
		}
		_ = w.RefreshTask(ctx, taskID)
	})
}

func (w *Workbench) triggerSwitchProfile(taskID string, wk protocol.Worker, targetProfile string) {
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

func (w *Workbench) renderWorkersSection(c *ui.Context, focused *protocol.Worker) {
	t := c.Theme()
	taskID := w.uiSnap.Task.ID
	profileIDs := make([]string, 0, len(w.uiProfiles))
	for _, p := range availableMemberProfiles(w.uiProfiles) {
		profileIDs = append(profileIDs, p.ID)
	}

	ui.Row(c).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
		ui.Text(c, fmt.Sprintf("本任务成员（%d）", len(w.uiSnap.Workers))).Bold().FontSize(13).Grow(1)
		if !w.uiSnap.Task.Status.Terminal() && ui.Button(c.Key("add-member"), "派出成员").Clicked() {
			w.openMemberComposer()
		}
	})
	if len(w.uiSnap.Workers) == 0 {
		ui.Text(c, "尚未派出后台成员（也可直接在左侧终端让负责人自动拆解派工）。").TextColor(t.TextMuted).FontSize(12).Wrap()
		return
	}

	for _, worker := range w.uiSnap.Workers {
		if focused != nil && worker.ID != focused.ID {
			continue
		}
		wk := worker
		wc := c.Key("worker-" + wk.ID)
		isTerminal := w.uiSnap.Task.Status.Terminal()
		cardGap := float32(6)
		cardPad := float32(9)
		if isTerminal {
			cardGap = 4
			cardPad = 7
		}
		ui.Column(wc).Padding(cardPad).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(cardGap).FillWidth().Children(func() {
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

			// Inline recent 2 tool activities for this worker, falling back to latest board reply.
			if recent := RecentWorkerActivities(wk, w.uiActivities, 2); len(recent) > 0 {
				for idx, act := range recent {
					line := fmt.Sprintf("· [%s] %s", act.Timestamp.Format("15:04:05"), formatActivitySummary(act))
					ui.Text(wc.Key(fmt.Sprintf("recent-%d", idx)), line).FontSize(11).TextColor(t.TextMuted)
				}
			} else if reply := LatestWorkerBoardSummary(wk, w.uiBoard); reply != "" {
				ui.Text(wc.Key("board-reply"), reply).FontSize(11).TextColor(t.TextMuted).SingleLine()
			}

			hasDiffBtn := wk.BranchName != "" || !WorkerDiffStats(wk, w.uiDiffs).Empty()
			// Hide dead Stop/Retry/Switch operational controls on terminal tasks.
			if !isTerminal || hasDiffBtn {
				ui.Row(wc).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
					if !isTerminal {
						if ui.Button(wc.Key("stop"), "停止").Label("停止 " + wk.Name).Clicked() {
							w.runAction(func(ctx context.Context) {
								if _, err := w.client.StopWorker(ctx, taskID, wk.ID, "stopped from workbench"); err != nil {
									w.setNotice(fmt.Sprintf("停止 @%s 失败: %v", wk.Name, err))
									return
								}
								w.setNotice(fmt.Sprintf("已停止 @%s", wk.Name))
								_ = w.RefreshTask(ctx, taskID)
							})
						}
						if ui.Button(wc.Key("retry"), "重试").Label("重试 " + wk.Name).Clicked() {
							prompt := strings.TrimSpace(w.retryDrafts[wk.ID])
							w.retryDrafts[wk.ID] = ""
							w.triggerWorkerRetry(taskID, wk, prompt)
						}

						if len(profileIDs) > 0 {
							chosen := w.selectSwitchTarget(wk, profileIDs)
							ui.Select(wc.Key("sel"), &chosen, profileIDs).Label("目标预设 " + wk.Name)
							w.switchChoice[wk.ID] = chosen

							targetProfile := chosen
							if ui.PrimaryButton(wc.Key("switch"), "换预设续跑").Label("换预设续跑 " + wk.Name).Clicked() {
								w.triggerSwitchProfile(taskID, wk, targetProfile)
							}
						}
					}
					if hasDiffBtn {
						if ui.Button(wc.Key("wdiff"), "查看分支 Diff").Label("查看成员 Diff " + wk.Name).Clicked() {
							w.showWorkerDiff(taskID, wk)
						}
					}
				})
			}
		})
	}
}

func (w *Workbench) renderTimelineSection(c *ui.Context, focused *protocol.Worker) {
	t := c.Theme()
	taskID := w.uiSnap.Task.ID

	ui.Row(c).Gap(8).AlignItems(ui.Center).Wrap().FillWidth().Children(func() {
		ui.Text(c, "协作消息板与实时活动").Bold().FontSize(13).Grow(1)
		ui.Segmented(c.Key("stream-filter"), &w.streamFilter, "全部", "消息板", "工具流").Label("动态过滤")
	})

	// Interactive message board composer.
	if !w.uiSnap.Task.Status.Terminal() {
		recipients := []string{protocol.MemberLead, protocol.MemberAll}
		for _, wk := range w.uiSnap.Workers {
			if wk.Name != "" && !slices.Contains(recipients, wk.Name) {
				recipients = append(recipients, wk.Name)
			}
		}
		if w.boardRecipient == "" || !slices.Contains(recipients, w.boardRecipient) {
			if focused != nil && slices.Contains(recipients, focused.Name) {
				w.boardRecipient = focused.Name
			} else {
				w.boardRecipient = protocol.MemberLead
			}
		}
		ui.Row(c.Key("board-composer")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Select(c.Key("board-to"), &w.boardRecipient, recipients).Label("消息板收件人")
			in := ui.TextInput(c.Key("board-input"), &w.boardDraft).
				Placeholder("向消息板发送指令（可唤醒指定成员）").
				Label("填写消息板指令").
				Disabled(w.boardSending).
				Grow(1)
			if ui.PrimaryButton(c.Key("board-send"), "发送指令").
				Label("发送消息板指令").
				Disabled(w.boardSending || strings.TrimSpace(w.boardDraft) == "").
				Clicked() || in.Submitted() {
				w.sendBoardInstruction(taskID, w.boardRecipient, w.boardDraft)
			}
		})
	}

	// Board posts (filtered if a worker is focused).
	if w.streamFilter == 0 || w.streamFilter == 1 {
		var posts []protocol.BoardPost
		for i := len(w.uiBoard) - 1; i >= 0; i-- {
			p := w.uiBoard[i]
			if focused != nil && !boardPostMatchesWorker(p, *focused) {
				continue
			}
			posts = append(posts, p)
		}
		ui.Text(c, fmt.Sprintf("消息板记录（%d 条）", len(posts))).Bold().FontSize(12)
		if len(posts) == 0 {
			ui.Text(c, "暂无消息板记录。").TextColor(t.TextMuted).FontSize(12)
		} else {
			for _, post := range posts {
				pc := c.Key(fmt.Sprintf("post-%d-%s", post.Seq, post.ID))
				ui.Column(pc).Padding(8).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(4).FillWidth().Children(func() {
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
					ui.Text(pc, post.Body).FontSize(12).Wrap()
				})
			}
		}
	}

	// Live worker activity stream (filtered if a worker is focused).
	if w.streamFilter == 0 || w.streamFilter == 2 {
		var acts []protocol.WorkerActivityEvent
		for i := len(w.uiActivities) - 1; i >= 0 && len(acts) < 30; i-- {
			act := w.uiActivities[i]
			if focused != nil && act.WorkerID != focused.ID && act.WorkerName != focused.Name {
				continue
			}
			acts = append(acts, act)
		}
		ui.Text(c, fmt.Sprintf("实时工具流（%d 条）", len(acts))).Bold().FontSize(12)
		if len(acts) == 0 {
			ui.Text(c, "等待后台成员活动事件...").TextColor(t.TextMuted).FontSize(12)
		} else {
			for i, act := range acts {
				ac := c.Key(fmt.Sprintf("act-%d-%s", i, act.Timestamp.Format("150405.000")))
				ui.Column(ac).Padding(8).Radius(6).Border(1, t.Border).Gap(2).FillWidth().Children(func() {
					header := fmt.Sprintf("[%s] @%s · %s", act.Timestamp.Format("15:04:05"), act.WorkerName, act.Kind)
					if act.ToolName != "" {
						header += " (" + act.ToolName + ")"
					}
					ui.Text(ac, header).FontSize(11).TextColor(t.TextMuted)
					if act.Text != "" {
						ui.Text(ac, act.Text).FontSize(12).Wrap()
					}
				})
			}
		}
	}
}

func boardPostMatchesWorker(p protocol.BoardPost, wk protocol.Worker) bool {
	if p.AuthorID == wk.Name || p.AuthorID == wk.ID {
		return true
	}
	for _, r := range p.Recipients {
		if r == wk.Name || r == wk.ID || r == protocol.MemberAll {
			return true
		}
	}
	if targetID, _ := p.Metadata["target_worker_id"].(string); targetID == wk.ID {
		return true
	}
	if workerID, _ := p.Metadata["worker_id"].(string); workerID == wk.ID {
		return true
	}
	return false
}

func (w *Workbench) renderDiffTab(c *ui.Context) {
	t := c.Theme()
	preview := w.review.branchDiff
	selectedBranch := preview != nil && preview.taskID == w.uiTaskID
	focused := w.focusedWorker()

	diffs := w.uiDiffs
	title := "Worktree 分支与 Diff 预览"
	if selectedBranch {
		title = preview.branch
		diffs = preview.diffs
	} else if focused != nil {
		var scoped []protocol.BranchDiff
		for _, d := range w.uiDiffs {
			if d.WorkerID == focused.ID || d.WorkerName == focused.Name || (focused.BranchName != "" && d.BranchName == focused.BranchName) {
				scoped = append(scoped, d)
			}
		}
		diffs = scoped
		if focused.BranchName != "" {
			title = focused.BranchName
		} else {
			title = "@" + focused.Name + " · Diff"
		}
	}

	ui.Column(c).Gap(10).FillWidth().Children(func() {
		ui.Row(c).Gap(8).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Text(c, title).Bold().FontSize(13).Grow(1)
			stats := ComputeDiffStats(diffs)
			if !stats.Empty() {
				ui.Badge(c, stats.Format())
			}
			if (selectedBranch || focused != nil) && ui.Button(c.Key("diff-all"), "查看全部分支").Clicked() {
				w.review.branchDiff = nil
				w.focusedWorkerID = ""
				w.requestRedraw()
			}
			if len(w.uiInbox.WaitingMerge) > 0 {
				if ui.Button(c.Key("goto-merge"), "前往合入操作").Clicked() {
					w.sideTab = sideTabStream
				}
			}
		})

		// Quick branch switcher pills across available diffs.
		if len(w.uiDiffs) > 1 && !(selectedBranch && preview.loading) {
			ui.Row(c.Key("diff-branch-pills")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
				for i, d := range w.uiDiffs {
					diff := d
					label := diff.BranchName
					if label == "" && diff.WorkerName != "" {
						label = "@" + diff.WorkerName
					}
					if label == "" {
						continue
					}
					if diff.WorkerName != "" && diff.BranchName != "" {
						label = "@" + diff.WorkerName + " · " + diff.BranchName
					}
					if ui.Button(c.Key(fmt.Sprintf("pill-%d-%s", i, diff.BranchName)), label).
						Label("切换分支 Diff " + diff.BranchName).Padding(2, 8).FontSize(11).Clicked() {
						w.review.branchDiff = &mergeDiffPreview{
							taskID:     w.uiTaskID,
							workerID:   diff.WorkerID,
							workerName: diff.WorkerName,
							branch:     diff.BranchName,
							diffs:      []protocol.BranchDiff{diff},
						}
						w.requestRedraw()
					}
				}
			})
		}

		if selectedBranch && preview.loading {
			ui.Text(c, "正在读取分支 Diff…").TextColor(t.TextMuted).FontSize(12)
			return
		}
		if selectedBranch && preview.problem != "" {
			ui.Text(c, preview.problem).TextColor(t.Danger).FontSize(12)
			return
		}
		if len(diffs) == 0 {
			ui.Text(c, "当前任务暂无代码变更 Diff。").TextColor(t.TextMuted).FontSize(12)
			return
		}

		// Show verification & inline merge / reject controls when inspecting a single branch or focused worker.
		isSingleScope := selectedBranch || focused != nil || len(diffs) == 1
		if isSingleScope {
			d := diffs[0]
			renderBranchVerification(c, d, w.uiBoard)

			// Match any pending WaitingMerge entry for inline merge directly inside Diff tab.
			var matchedMerge *protocol.MergeConflictInfo
			for i := range w.uiInbox.WaitingMerge {
				wm := w.uiInbox.WaitingMerge[i]
				if (wm.WorkerID != "" && wm.WorkerID == d.WorkerID) ||
					(wm.WorkerName != "" && wm.WorkerName == d.WorkerName) ||
					(wm.BranchName != "" && wm.BranchName == d.BranchName) {
					matchedMerge = &wm
					break
				}
			}

			targetWorker := d.WorkerName
			if targetWorker == "" && d.WorkerID != "" {
				targetWorker = w.workerNameByID(d.WorkerID)
			}
			branchName := d.BranchName
			if branchName == "" {
				branchName = title
			}

			if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() && (matchedMerge != nil || targetWorker != "") {
				ui.Column(c.Key("diff-inline-actions")).Padding(8).Radius(8).Background(t.Surface).Border(1, t.Border).Gap(6).FillWidth().Children(func() {
					if matchedMerge != nil {
						m := *matchedMerge
						mergeKey := w.uiTaskID + "|" + m.WorkerID + "|" + m.BranchName
						merging := w.review.mergesPending[mergeKey]
						ui.Row(c.Key("diff-merge-row")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
							if ui.PrimaryButton(c.Key("diff-merge-once"), "仅本次合入").Label("Diff 仅本次合入 " + m.BranchName).Disabled(merging).Clicked() {
								w.mergeBranch(w.uiTaskID, m, false)
							}
							if !w.uiSnap.Task.AllowLeadMerge {
								if ui.Button(c.Key("diff-merge-allow"), "合入并开启持续代合入").Label("Diff 合入并开启持续代合入 " + m.BranchName).Disabled(merging).Clicked() {
									w.mergeBranch(w.uiTaskID, m, true)
								}
							}
						})
					}
					if targetWorker != "" {
						ui.Row(c.Key("diff-reject-row")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
							in := ui.TextInput(c.Key("diff-reject-input"), &w.diffRejectDraft).
								Placeholder("发现问题？输入意见直接打回给 @" + targetWorker).
								Label("填写打回意见").
								Disabled(w.diffRejectPending).
								Grow(1)
							if ui.Button(c.Key("diff-reject-send"), "打回修改").
								Label("发送打回意见").
								Disabled(w.diffRejectPending || strings.TrimSpace(w.diffRejectDraft) == "").
								Clicked() || in.Submitted() {
								w.sendDiffRejection(w.uiTaskID, targetWorker, branchName, d.HeadSHA, w.diffRejectDraft)
							}
						})
					}
				})
			}
		}

		markdown.View(c, formatDiffsMarkdown(diffs), &w.mdOpts)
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
		posts := &inbox.PendingClarifications
		if inbox.PendingClarifications == nil {
			posts = &inbox.UnreadPosts
		}
		*posts = slices.DeleteFunc(slices.Clone(*posts), func(p protocol.BoardPost) bool { return p.ID == postID })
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
	return inboxClarificationPosts(w.uiInbox)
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
