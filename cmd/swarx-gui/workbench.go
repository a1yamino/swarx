package main

import (
	"bytes"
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

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/sessionhook"
)

const (
	sideTabBoard = iota
	sideTabMembers
	sideTabDiff

	defaultRailWidth  = 264
	defaultSplitWidth = 520

	maxActivityEntries = 200
)

// NotifyFunc delivers a desktop notification when supported (injected by main
// inside App.WhenReady so tests and unbundled binaries never hit needsApp).
type NotifyFunc func(id, title, subtitle, body string)

type railTaskVM struct {
	Task          protocol.Task
	WorkspacePath string
	Branch        string
	Attention     *AttentionItem
}

type taskProfileList struct {
	items []protocol.ProfileView
	err   string
}

type workbenchStore struct {
	version      uint64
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
	termPool     map[string]*cachedTerminal

	attachedSessionID string
	attachedTaskID    string
	windowClosed      bool
	attachedTerm      *terminal.Terminal
	attachedConn      *remotePTYConn

	lastNotice    string
	pendingToasts []ui.Toast
}

func (s *workbenchStore) bump() {
	s.version++
}

// Workbench holds the state and MyGo UI rendering tree for the Swarx
// native desktop workbench.
type Workbench struct {
	visibleDiffTask string
	client          *client.Client
	workspaceDir    string
	defaultCmd      string

	mu           sync.Mutex
	ptyMu        sync.Mutex // Serialize creation, reconnect and detach of this window's PTY view.
	uiActions    []func()
	store        workbenchStore
	invalidate   func()
	notifyFn     NotifyFunc
	osChromeFn   func(attnCount int, topTitle string, topItems []AttentionItem)
	openPathFn   func(string) error
	revealPathFn func(string)
	openURLFn    func(string) error
	copyTextFn   func(string)

	// UI-thread-only state (accessed exclusively inside View).
	page              workbenchPage
	profileBack       workbenchPage
	profileEditor     profileEditor
	taskComposer      taskComposer
	selectedWorkspace string
	collapsedProjects map[string]bool
	focusTerminal        bool
	railW                float32
	splitW               float32
	sideTab              int
	alwaysAllow          bool
	focusedWorkerID      string

	boardScroll         ui.ScrollState
	highlightedBoardSeq int64
	jumpBoardSeq        int64
	inspectorOverride   map[string]bool   // taskID -> explicit user show/hide override
	workerConsoleDraft map[string]string // workerID -> direct console command draft
	mdOpts             markdown.Options
	boardMDOpts        markdown.Options
	switchChoice       map[string]string // workerID -> selected profile ID
	replyDrafts        map[string]string // postID -> draft reply text
	retryDrafts        map[string]string // workerID -> retry guidance draft
	boardRecipient     string
	boardDrafts        map[string]string
	boardSending       bool
	diffRejectDraft    string
	diffRejectPending  bool
	diffRawPatch       string
	permRawOpen        map[string]*bool
	policyPopoverOpen  bool
	confirmDialog      confirmDialogState
	renameDialog       renameDialogState
	cmdPalette         cmdPaletteState
	termFindOpen       bool
	termFindQuery      string
	termSearchStatus   terminal.SearchStatus
	termSearchCurrent  int
	termLastQuery      string
	diffCache          map[string]cachedParsedDiff
	diffFileOpen       map[string]*bool
	review             reviewActions

	prefsPath       string
	prefsLoaded     bool
	prefsSaveAt     time.Time
	lastSavedRailW  float32
	lastSavedSplitW float32

	autoHooksEnabled bool
	autoHooksBinary  string
	autoHooksOpts    *sessionhook.Options
	autoHooksOnce    sync.Once

	lastOSBadge     int
	lastOSTitle     string
	lastOSTopKey    string

	uiRailCacheVer     uint64
	uiRailCacheReady   bool
	uiSyncedVer        uint64
	railBuildCount     uint64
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
	uiPendingToasts    []ui.Toast
}

func NewWorkbench(cli *client.Client, workspaceDir, defaultCmd string) *Workbench {
	w := &Workbench{
		client:             cli,
		workspaceDir:       workspaceDir,
		defaultCmd:         defaultCmd,
		railW:              defaultRailWidth,
		splitW:             defaultSplitWidth,
		mdOpts:             markdown.Options{WrapCode: true},
		inspectorOverride:  make(map[string]bool),
		collapsedProjects:  make(map[string]bool),
		workerConsoleDraft: make(map[string]string),
		boardDrafts:        make(map[string]string),
		switchChoice:       make(map[string]string),
		replyDrafts:        make(map[string]string),
		retryDrafts:        make(map[string]string),
		permRawOpen:        make(map[string]*bool),
		diffCache:          make(map[string]cachedParsedDiff),
		diffFileOpen:       make(map[string]*bool),
		review: reviewActions{
			repliesPending:       make(map[string]bool),
			mergeAuthPending:     make(map[string]bool),
			mergesPending:        make(map[string]bool),
			taskLifecyclePending: make(map[string]bool),
			permsPending:         make(map[string]bool),
			workerOpsPending:     make(map[string]bool),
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
			termPool:    make(map[string]*cachedTerminal),
		},
	}
	w.boardMDOpts = markdown.Options{
		WrapCode: true,
		OnLink: func(dest string) {
			trimmed := strings.TrimSpace(dest)
			if trimmed == "" {
				return
			}
			lower := strings.ToLower(trimmed)
			if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") || strings.HasPrefix(lower, "mailto:") {
				if w.openURLFn != nil {
					_ = w.openURLFn(trimmed)
				}
				return
			}
			_ = w.openLocalPath(trimmed)
		},
	}
	return w
}

func (w *Workbench) SetCallbacks(invalidate func(), notify NotifyFunc) {
	w.mu.Lock()
	w.invalidate = invalidate
	w.notifyFn = notify
	w.mu.Unlock()
}

func (w *Workbench) SetOSChrome(fn func(attnCount int, topTitle string, topItems []AttentionItem)) {
	w.mu.Lock()
	w.osChromeFn = fn
	w.mu.Unlock()
}

func (w *Workbench) SetShellHooks(openPath func(string) error, revealPath func(string), openURL func(string) error, copyText func(string)) {
	w.mu.Lock()
	w.openPathFn = openPath
	w.revealPathFn = revealPath
	w.openURLFn = openURL
	w.copyTextFn = copyText
	w.mu.Unlock()
}

func (w *Workbench) copyText(text, desc string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	w.mu.Lock()
	fn := w.copyTextFn
	w.mu.Unlock()
	if fn != nil {
		fn(text)
		w.setNotice("已复制" + desc)
		return
	}
	w.setNotice(desc + ": " + text)
}

func (w *Workbench) openLocalPath(path string) error {
	w.mu.Lock()
	fn := w.openPathFn
	w.mu.Unlock()
	if fn == nil {
		w.setNotice("打开路径: " + path)
		return nil
	}
	return fn(path)
}

func (w *Workbench) revealLocalPath(path string) {
	if strings.TrimSpace(path) == "" {
		return
	}
	w.mu.Lock()
	fn := w.revealPathFn
	w.mu.Unlock()
	if fn == nil {
		w.setNotice("目录位置: " + path)
		return
	}
	fn(path)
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
	if strings.TrimSpace(msg) != "" {
		w.store.pendingToasts = append(w.store.pendingToasts, ui.Toast{
			ID:    msg,
			Title: msg,
		})
	}
	w.mu.Unlock()
	w.requestRedraw()
}

func (w *Workbench) setToastAction(msg, actionLabel string, action func()) {
	w.mu.Lock()
	w.store.lastNotice = msg
	w.store.pendingToasts = append(w.store.pendingToasts, ui.Toast{
		ID:       msg,
		Title:    msg,
		Timeout:  8 * time.Second,
		Action:   actionLabel,
		OnAction: action,
	})
	w.mu.Unlock()
	w.requestRedraw()
}

// SelectTaskByID focuses taskID when launched or activated via CLI `swarx open`.
func (w *Workbench) SelectTaskByID(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	w.selectTask(taskID)
}

// RefreshAll synchronizes health, tasks, profiles, PTY sessions, and live rail
// snapshots/diffs/inboxes across all tasks from swarxd.
func (w *Workbench) RefreshAll(ctx context.Context) error {
	health, err := w.client.Health(ctx)
	if err != nil {
		w.mu.Lock()
		w.store.connected = false
		w.store.connError = err.Error()
		w.store.bump()
		w.mu.Unlock()
		w.requestRedraw()
		return err
	}

	tasksResp, err := w.client.ListTasks(ctx, client.ListTasksFilter{})
	if err != nil {
		w.setNotice(fmt.Sprintf("读取对话列表失败: %v", err))
		return err
	}
	var tasks []protocol.Task
	if tasksResp != nil {
		tasks = tasksResp.Tasks
	}
	sessionsResp, _ := w.client.ListPTYSessions(ctx, client.ListPTYFilter{})
	var sessions []protocol.PTYSession
	if sessionsResp != nil {
		sessions = sessionsResp.Sessions
	}

	w.mu.Lock()
	w.store.connected = true
	w.store.connError = ""
	if health != nil {
		w.store.daemonInfo = *health
	}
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
	w.store.bump()
	w.mu.Unlock()

	// Refresh tasks concurrently (bounded to 4 workers) and skip expensive
	// GetDiff calls on historical terminal tasks unless actively selected.
	if len(tasks) > 0 {
		sem := make(chan struct{}, 4)
		var wg sync.WaitGroup
		for _, task := range tasks {
			t := task
			wg.Add(1)
			go func() {
				defer wg.Done()
				select {
				case sem <- struct{}{}:
					defer func() { <-sem }()
				case <-ctx.Done():
					return
				}
				fetchDiff := !t.Status.Terminal() || t.ID == activeID
				_ = w.refreshTaskDetails(ctx, t.ID, t.ID == activeID, fetchDiff)
			}()
		}
		wg.Wait()
	} else {
		if profResp, pErr := w.client.ListProfiles(ctx, protocol.ListProfilesRequest{
			WorkspacePath: strings.TrimSpace(w.workspaceDir),
			IncludeDetect: true,
		}); pErr == nil && profResp != nil {
			w.mu.Lock()
			w.store.baseProfiles = profResp.Profiles
			w.store.candidates = profResp.Candidates
			w.store.bump()
			w.mu.Unlock()
		}
	}
	_ = w.EnsurePTYAttached(ctx, activeID)
	w.requestRedraw()
	return nil
}

// RefreshTask reloads snapshot, board, inbox, diff, and authorized profiles for taskID.
func (w *Workbench) RefreshTask(ctx context.Context, taskID string) error {
	return w.refreshTaskDetails(ctx, taskID, true, true)
}

func (w *Workbench) refreshTaskDetails(ctx context.Context, taskID string, loadProfiles, fetchDiff bool) error {
	if taskID == "" {
		return nil
	}
	snapPtr, err := w.client.GetTask(ctx, taskID)
	if err != nil || snapPtr == nil {
		if loadProfiles {
			errMsg := ""
			if err != nil {
				errMsg = err.Error()
			}
			w.mu.Lock()
			w.store.profiles[taskID] = taskProfileList{err: errMsg}
			w.store.bump()
			w.mu.Unlock()
		}
		w.setNotice(fmt.Sprintf("读取对话 %s 失败: %v", taskID, err))
		return err
	}
	snap := *snapPtr
	boardResp, _ := w.client.ListBoard(ctx, taskID, client.ListBoardOptions{})
	var boardPosts []protocol.BoardPost
	if boardResp != nil {
		boardPosts = boardResp.Posts
	}
	inboxResp, _ := w.client.Inbox(ctx, taskID, protocol.MemberLead)
	var inbox protocol.InboxResponse
	if inboxResp != nil {
		inbox = *inboxResp
	}
	var diffResp *protocol.DiffResponse
	var diffErr error
	if fetchDiff {
		diffResp, diffErr = w.client.Diff(ctx, taskID, client.DiffOptions{})
	}

	var profResp *protocol.ListProfilesResponse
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
	w.store.boards[taskID] = boardPosts
	w.store.inboxes[taskID] = inbox
	if fetchDiff && diffErr == nil && diffResp != nil {
		w.store.diffs[taskID] = visibleDiffs(diffResp.Diffs)
	}
	if len(snap.RecentActivities) > 0 {
		w.store.activities[taskID] = mergeWorkerActivities(w.store.activities[taskID], snap.RecentActivities)
	}
	w.store.rememberTask(snap.Task)
	if w.store.activeTaskID == "" {
		w.store.activeTaskID = taskID
	}
	if snap.Task.Status.Terminal() {
		delete(w.store.escalations, taskID)
	} else {
		boardEsc, escSeq, _, boardResolved, resolvedSeq := boardEscalationState(boardPosts)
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
		var list taskProfileList
		if profErr != nil {
			list.err = profErr.Error()
		} else if profResp != nil {
			list.items = profResp.Profiles
			if len(profResp.Candidates) > 0 {
				w.store.candidates = profResp.Candidates
			}
		}
		w.store.profiles[taskID] = list
	}
	if snap.Task.LeadApprovalMode != protocol.ApprovalAlwaysAllow && snap.Task.LeadApprovalMode.Valid() {
		w.store.prevMode[taskID] = snap.Task.LeadApprovalMode
	}
	w.store.bump()
	w.mu.Unlock()
	w.requestRedraw()
	return nil
}

func mergeWorkerActivities(existing, incoming []protocol.WorkerActivityEvent) []protocol.WorkerActivityEvent {
	if len(incoming) == 0 {
		return existing
	}
	if len(existing) == 0 {
		if len(incoming) > maxActivityEntries {
			incoming = incoming[len(incoming)-maxActivityEntries:]
		}
		return slices.Clone(incoming)
	}
	keyOf := func(a protocol.WorkerActivityEvent) string {
		return fmt.Sprintf("%d|%s|%s|%s|%s", a.Timestamp.UnixNano(), a.WorkerID, a.Kind, a.ToolName, a.Text)
	}
	seen := make(map[string]bool, len(existing)+len(incoming))
	merged := make([]protocol.WorkerActivityEvent, 0, len(existing)+len(incoming))
	for _, a := range existing {
		k := keyOf(a)
		if !seen[k] {
			seen[k] = true
			merged = append(merged, a)
		}
	}
	for _, a := range incoming {
		k := keyOf(a)
		if !seen[k] {
			seen[k] = true
			merged = append(merged, a)
		}
	}
	if len(merged) > maxActivityEntries {
		merged = append([]protocol.WorkerActivityEvent(nil), merged[len(merged)-maxActivityEntries:]...)
	}
	return merged
}

// RunEventLoop subscribes to daemon SSE events with automatic backoff reconnect.
func (w *Workbench) RunEventLoop(ctx context.Context) {
	var lastEventID string
	for {
		if ctx.Err() != nil {
			return
		}
		stream, err := w.client.SubscribeEvents(ctx, client.SubscribeOptions{
			LastEventID: lastEventID,
		})
		if err == nil {
			for ev := range stream.Events() {
				if ev.ID != "" {
					lastEventID = ev.ID
				}
				w.HandleStreamEvent(ctx, ev)
			}
			if ctx.Err() != nil {
				return
			}
			err = stream.Err()
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			w.mu.Lock()
			w.store.connected = false
			w.store.connError = err.Error()
			w.store.bump()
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
			w.store.bump()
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
			w.store.bump()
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
		targetTaskID := ev.TaskID
		if json.Unmarshal(ev.Payload, &we) == nil {
			if we.TaskID != "" {
				targetTaskID = we.TaskID
			}
			if we.Type == protocol.EventReworkEscalated && we.TaskID != "" {
				escSeq := we.Seq
				if we.Rework != nil && we.Rework.EscalationPost > 0 {
					escSeq = we.Rework.EscalationPost
				}
				w.mu.Lock()
				if cur, ok := w.store.escalations[we.TaskID]; !ok || escSeq >= cur {
					w.store.escalations[we.TaskID] = escSeq
				}
				w.store.bump()
				w.mu.Unlock()
			}
			w.notifyWaitEvent(we)
		}
		go func() {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if targetTaskID != "" {
				if tasksResp, err := w.client.ListTasks(rctx, client.ListTasksFilter{}); err == nil && tasksResp != nil {
					w.mu.Lock()
					w.store.tasks = tasksResp.Tasks
					w.store.bump()
					w.mu.Unlock()
				}
				_ = w.RefreshTask(rctx, targetTaskID)
			} else {
				_ = w.RefreshAll(rctx)
			}
		}()
	case protocol.StreamPermissionUpdated:
		var perm protocol.PermissionRequest
		if json.Unmarshal(ev.Payload, &perm) == nil && perm.Decision == protocol.DecisionPending {
			nid := "perm:" + perm.TaskID
			if perm.TaskID == "" {
				nid = "perm-" + perm.ID
			}
			w.sendNotification(
				nid,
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
		w.sendNotification("perm:"+we.TaskID, "Swarx 权限审批", we.WorkerName, body)
	case protocol.EventClarificationRequested:
		w.sendNotification("clarify:"+we.TaskID, "Swarx 设计问题待答复", we.WorkerName, we.Summary)
	case protocol.EventReworkEscalated:
		w.sendNotification("rework:"+we.TaskID, "Swarx 返工熔断升级", we.WorkerName, we.Summary)
	case protocol.EventMergeConflict:
		w.sendNotification("merge:"+we.TaskID, "Swarx 合并暂停", we.WorkerName, we.Summary)
	case protocol.EventReadyForLead:
		w.sendNotification("ready:"+we.TaskID, "Swarx 验证通过待终审", we.WorkerName, we.Summary)
	case protocol.EventMonitorPing:
		w.sendNotification("monitor:"+we.TaskID, "Swarx 任务静默提醒", protocol.MemberMonitor, we.Summary)
	}
}

// syncUIState copies thread-safe snapshots from w.store into UI-thread fields
// and rebuilds the left vertical rail & global attention jump queue only when
// store.version changes.
func (w *Workbench) syncUIState() {
	w.mu.Lock()
	defer w.mu.Unlock()

	if len(w.store.pendingToasts) > 0 {
		w.uiPendingToasts = append(w.uiPendingToasts, w.store.pendingToasts...)
		w.store.pendingToasts = nil
	}
	w.uiConnected = w.store.connected
	w.uiConnError = w.store.connError
	w.uiNotice = w.store.lastNotice

	ver := w.store.version
	activeID := w.store.activeTaskID
	w.uiTerm, w.uiConn, w.uiSessionID = nil, nil, ""
	if w.store.attachedTaskID == activeID {
		w.uiTerm = w.store.attachedTerm
		w.uiConn = w.store.attachedConn
		w.uiSessionID = w.store.attachedSessionID
	}

	railDirty := !w.uiRailCacheReady || w.uiRailCacheVer != ver
	if railDirty {
		w.uiTasks = slices.Clone(w.store.tasks)
		w.uiCandidates = slices.Clone(w.store.candidates)
		w.uiSessions = slices.Clone(w.store.ptySessions)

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
			diffs := w.store.diffs[task.ID]
			_, branch := TaskWorkspaceEnv(task, snapPtr, diffs)
			escSeq, escFlagged := w.store.escalations[task.ID]
			taskAttn := EvaluateTaskAttention(task, snapPtr, inbox, board, escFlagged, escSeq)
			if taskAttn != nil {
				attnQueue = append(attnQueue, *taskAttn)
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
				Branch:        branch,
				Attention:     taskAttn,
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
		w.uiRailCacheVer = ver
		w.uiRailCacheReady = true
		w.railBuildCount++
	}

	if w.uiTaskID != activeID {
		if snap, ok := w.store.snapshots[activeID]; ok {
			key := snap.Task.WorkspaceID
			if key == "" {
				key = snap.Workspace.RootPath
			}
			delete(w.collapsedProjects, key)
		}
	}
	if railDirty || w.uiSyncedVer != ver || w.uiTaskID != activeID {
		w.uiTaskID = activeID
		profiles, loaded := w.store.profiles[w.uiTaskID]
		if loaded {
			w.uiProfiles = slices.Clone(profiles.items)
		} else {
			w.uiProfiles = slices.Clone(w.store.baseProfiles)
		}
		w.uiProfilesLoaded, w.uiProfilesError = loaded, profiles.err

		if snap, ok := w.store.snapshots[w.uiTaskID]; ok {
			snapCopy := snap
			snapCopy.Workers = slices.Clone(snap.Workers)
			snapCopy.MemberCursors = slices.Clone(snap.MemberCursors)
			snapCopy.WorkerStates = slices.Clone(snap.WorkerStates)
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
		w.uiSyncedVer = ver
	}
}

func (w *Workbench) refreshOpenDiff(taskID string) {
	if taskID == "" {
		return
	}
	w.runAction(func(ctx context.Context) {
		resp, err := w.client.Diff(ctx, taskID, client.DiffOptions{})
		if err != nil {
			w.setNotice(fmt.Sprintf("读取 Diff 失败：%v", err))
			return
		}
		if resp == nil {
			return
		}
		w.mu.Lock()
		w.store.diffs[taskID] = visibleDiffs(resp.Diffs)
		w.store.bump()
		w.mu.Unlock()
		w.requestRedraw()
	})
}

func visibleDiffs(diffs []protocol.BranchDiff) []protocol.BranchDiff {
	return slices.DeleteFunc(diffs, func(d protocol.BranchDiff) bool {
		return d.WorkerID == "" && d.WorkerName == "" && d.BranchName == "" && d.Patch == "" && d.Stat == "" && len(d.ChangedFiles) == 0
	})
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
		w.boardScroll.Y = 0
		w.highlightedBoardSeq = 0
		w.jumpBoardSeq = 0
		w.diffRejectDraft = ""
		w.diffRawPatch = ""
		w.termFindOpen = false
		w.termLastQuery = ""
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
	w.page = pageWorkbench
	w.sideTab = item.TargetTab
	w.boardScroll.Y = 0
	w.highlightedBoardSeq = 0
	w.jumpBoardSeq = 0
	w.selectTask(item.TaskID)
	w.focusedWorkerID = ""
	if item.TaskID != "" {
		w.inspectorOverride[item.TaskID] = true
	}
	w.setNotice(fmt.Sprintf("已跳至阻塞项: %s · %s", item.TaskTitle, item.Badge))
}

// jumpToBoardPost switches the inspector to Board, highlights seq, and scrolls
// that post into view on the next frame.
func (w *Workbench) jumpToBoardPost(seq int64) {
	if seq <= 0 {
		return
	}
	w.page = pageWorkbench
	w.sideTab = sideTabBoard
	if w.uiTaskID != "" {
		w.inspectorOverride[w.uiTaskID] = true
	}
	w.highlightedBoardSeq = seq
	w.jumpBoardSeq = seq
	w.requestRedraw()
}

func (w *Workbench) hasWorkspaceView() bool {
	return len(w.uiTasks) > 0 || w.uiTerm != nil
}

func (w *Workbench) pushOSChrome() {
	w.mu.Lock()
	fn := w.osChromeFn
	w.mu.Unlock()
	if fn == nil {
		return
	}
	attnCount := len(w.uiAttentionQueue)
	topTitle := "Swarx 工作台"
	if w.uiSnap != nil && w.uiSnap.Task.Title != "" {
		topTitle = "Swarx · " + w.uiSnap.Task.Title
	}
	if attnCount > 0 {
		topTitle = fmt.Sprintf("(%d 阻塞) %s", attnCount, topTitle)
	}
	var topKeySb strings.Builder
	maxItems := min(attnCount, 3)
	for i := 0; i < maxItems; i++ {
		it := w.uiAttentionQueue[i]
		fmt.Fprintf(&topKeySb, "%s:%s:%s|", it.TaskID, it.Kind, it.Badge)
	}
	topKey := topKeySb.String()
	if attnCount == w.lastOSBadge && topTitle == w.lastOSTitle && topKey == w.lastOSTopKey {
		return
	}
	w.lastOSBadge = attnCount
	w.lastOSTitle = topTitle
	w.lastOSTopKey = topKey
	var topItems []AttentionItem
	if maxItems > 0 {
		topItems = slices.Clone(w.uiAttentionQueue[:maxItems])
	}
	fn(attnCount, topTitle, topItems)
}

func (w *Workbench) activeWorkspacePath() string {
	if w.uiSnap != nil {
		if p := strings.TrimSpace(w.uiSnap.Workspace.RootPath); p != "" {
			return p
		}
	}
	if p := strings.TrimSpace(w.selectedWorkspace); p != "" {
		if _, err := projectDirectory(p); err == nil {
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
	if w.uiTaskID != "" {
		if ov, ok := w.inspectorOverride[w.uiTaskID]; ok {
			return ov
		}
	}
	if w.uiSnap != nil && len(w.uiSnap.Workers) > 0 {
		return true
	}
	return w.collectTriageData(nil).total > 0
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

// View renders project conversations, the selected terminal, and its optional Swarm panel.
func (w *Workbench) View(c *ui.Context) {
	w.applyUIActions()
	w.syncUIState()
	if w.page == pageWorkbench && w.shouldShowInspector() && w.sideTab == sideTabDiff {
		if w.visibleDiffTask != w.uiTaskID {
			w.visibleDiffTask = w.uiTaskID
			w.refreshOpenDiff(w.uiTaskID)
		}
	} else {
		w.visibleDiffTask = ""
	}
	if len(w.uiPendingToasts) > 0 {
		for _, toast := range w.uiPendingToasts {
			c.AddToast(toast)
		}
		w.uiPendingToasts = nil
	}
	w.registerWindowShortcuts(c)
	w.pushOSChrome()
	w.maybeSavePrefs()

	t := c.Theme()

	ui.Column(c).Fill().Background(t.Background).Children(func() {

		if !w.uiConnected {
			w.renderReconnectBanner(c)
		}

		if !w.hasWorkspaceView() {
			switch w.page {
			case pageNewTask:
				w.renderConversationComposer(c)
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
						w.renderSidePanel(c)
					}).SplitReset(defaultSplitWidth).Fill()
				} else {
					ui.Column(c).Fill().Children(renderCenter)
				}
			}).SplitReset(defaultRailWidth).Grow(1).FillWidth()

			if w.page != pageWorkbench {
				pageOpen := true
				ui.Modal(c.Key("page-modal"), &pageOpen, func() {
					ui.Column(c.Key(fmt.Sprintf("page-modal-box-%d", w.page))).MaxWidth(680).MinWidth(460).MaxHeight(720).Children(func() {
						switch w.page {
						case pageNewTask:
							w.renderConversationComposer(c.Key("page-new-task"))
						case pageMember:
							w.renderMemberComposer(c.Key("page-member"))
						case pageProfiles:
							w.renderProfileEditor(c.Key("page-profiles"))
						}
					})
				})
				if !pageOpen && !w.taskComposer.busy && !w.profileEditor.busy {
					w.closePage()
				}
			}
		}

		w.renderCommandPalette(c)
		w.renderRenameDialog(c)
		w.renderConfirmDialog(c)
		w.renderToastViewport(c)
	})
}

func (w *Workbench) renderToastViewport(c *ui.Context) {
	t := c.Theme()
	ui.ToastViewportBase(c, func(viewport ui.Element, toasts []ui.Toast) {
		viewport.Padding(12, 16, 36, 16).AlignItems(ui.End).Gap(6)
		for _, ts := range toasts {
			tp := ui.ToastBase(c, ts)
			box := tp.Root.Row().AlignItems(ui.Center).Gap(10).Padding(8, 12).Radius(8).
				MaxWidth(420).Background(t.Surface).Border(1, t.Border)
			box.Shadow(0, 4, 16, 0, ui.RGBA(0, 0, 0, 0.2))
			box.Children(func() {
				if ts.Description == "" {
					ui.Text(c, ts.Title).FontSize(12).TextColor(t.Text).Wrap()
				} else {
					ui.Column(c).Gap(2).Grow(1).Children(func() {
						ui.Text(c, ts.Title).Bold().FontSize(12).TextColor(t.Text)
						ui.Text(c, ts.Description).FontSize(11).TextColor(t.TextMuted).Wrap()
					})
				}
				if ts.Action != "" {
					actBtn := tp.ActionButton().Padding(2, 8).Radius(4).Background(t.Accent)
					actBtn.Children(func() {
						ui.Text(c, ts.Action).FontSize(11).TextColor(t.AccentText).Bold()
					})
				}
				closeBtn := tp.CloseButton().Label("关闭提示").Padding(2, 6).Radius(4)
				closeBtn.Children(func() {
					ui.Text(c, "×").FontSize(12).TextColor(t.TextMuted)
				})
			})
		}
	})
}

func (w *Workbench) renderReconnectBanner(c *ui.Context) {
	t := c.Theme()
	msg := "尚未连接到 swarxd 守护进程"
	if strings.TrimSpace(w.uiConnError) != "" {
		msg += "：" + w.uiConnError
	}
	ui.Row(c.Key("reconnect-banner")).Padding(6, 12).Gap(10).AlignItems(ui.Center).
		Background(t.Surface).BorderWidth(0, 0, 1, 0).BorderColor(t.Danger).FillWidth().Children(func() {
		ui.Badge(c, "连接断开").Background(t.Danger).TextColor(t.AccentText)
		ui.Text(c, msg).FontSize(11).TextColor(t.TextMuted).SingleLine().Grow(1)
		if ui.Button(c.Key("reconnect-btn"), "立即重连").Padding(2, 10).FontSize(11).Clicked() {
			w.runAction(func(ctx context.Context) {
				_ = w.RefreshAll(ctx)
			})
		}
	})
}

type railWorkspaceGroup struct {
	WorkspacePath string
	Label         string
	Tasks         []railTaskVM
}

func (w *Workbench) renderLeftRail(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Fill().BorderWidth(0, 1, 0, 0).BorderColor(t.Border).Children(func() {
		ui.Row(c).Padding(8, 10).Gap(4).AlignItems(ui.Center).FillWidth().Children(func() {
			ui.Text(c, "项目").Bold().Grow(1)
			if ui.Button(c.Key("palette"), "搜索").Label("打开命令面板").Clicked() {
				w.toggleCommandPalette()
			}
			if ui.Button(c.Key("new"), "新对话").Clicked() {
				w.openConversationComposer(w.activeWorkspacePath())
			}
		})
		if len(w.uiAttentionQueue) > 0 {
			if ui.Button(c.Key("global-jump"), fmt.Sprintf("%d 个对话待处理", len(w.uiAttentionQueue))).Label("跳至下一个阻塞项").FillWidth().Clicked() {
				w.jumpToAttention(w.uiAttentionQueue[0])
			}
		}
		groups := make([]railWorkspaceGroup, 0)
		indices := make(map[string]int)
		for _, vm := range w.uiRailTasks {
			path := vm.WorkspacePath
			key := vm.Task.WorkspaceID
			if key == "" {
				key = path
			}
			i, ok := indices[key]
			if !ok {
				i = len(groups)
				indices[key] = i
				label := filepath.Base(path)
				if path == "" {
					label = "项目"
				}
				groups = append(groups, railWorkspaceGroup{WorkspacePath: path, Label: label})
			}
			groups[i].Tasks = append(groups[i].Tasks, vm)
		}
		ui.Scroll(c).Grow(1).FillWidth().Padding(8).Children(func() {
			ui.Column(c).FillWidth().Gap(5).Children(func() {
				for _, g := range groups {
					path := g.WorkspacePath
					groupKey := g.Tasks[0].Task.WorkspaceID
					if groupKey == "" {
						groupKey = path
					}
					gc := c.Key("project-" + groupKey)
					ui.Row(gc).FillWidth().Gap(4).AlignItems(ui.Center).Children(func() {
						arrow, action := "▾  ", "折叠项目 "
						if w.collapsedProjects[groupKey] {
							arrow, action = "▸  ", "展开项目 "
						}
						folder := ui.ButtonBase(gc.Key("fold")).Grow(1).Justify(ui.Start).Padding(4, 3).Label(action + path)
						folder.Children(func() { ui.Text(gc, arrow+g.Label).SingleLine().Bold().FontSize(12) })
						if folder.Clicked() {
							w.collapsedProjects[groupKey] = !w.collapsedProjects[groupKey]
						}
						if path != "" && ui.Button(gc.Key("add"), "＋").Label("在项目新建对话 "+path).Padding(2, 6).Clicked() {
							w.openConversationComposer(path)
						}
					})
					if !w.collapsedProjects[groupKey] {
						for _, vm := range g.Tasks {
							w.renderConversationRow(gc, vm)
						}
					}
				}
			})
		})
	})
}

func (w *Workbench) renderConversationRow(c *ui.Context, vm railTaskVM) {
	t := c.Theme()
	id := vm.Task.ID
	c = c.Key("conversation-" + id)
	ui.Row(c).FillWidth().Gap(4).AlignItems(ui.Center).Children(func() {
		row := ui.ButtonBase(c.Key("select")).Grow(1).Justify(ui.Start).Padding(6, 14).Radius(5).Label(vm.Task.Title)
		if id == w.uiTaskID {
			row.Background(t.Surface).Border(1, t.Accent)
		}
		row.Children(func() { ui.Text(c, vm.Task.Title).SingleLine().FontSize(12) })
		if row.Clicked() {
			w.focusedWorkerID = ""
			w.boardRecipient = ""
			w.selectTask(id)
			w.focusTerminal = true
		}
		row.ContextMenu(func(m *ui.Menu) {
			if m.Item("重命名对话").Chosen() {
				w.openRenameDialog(id, vm.Task.Title)
			}
			if m.Item("在 Finder 中打开目录").Disabled(vm.WorkspacePath == "").Chosen() {
				w.revealLocalPath(vm.WorkspacePath)
			}
			if m.Item("复制终端连接命令").Chosen() {
				w.copyText("swarx attach --task "+id, "连接命令")
			}
		})
		if a := vm.Attention; a != nil {
			if ui.Button(c.Key("attention"), a.ActionLabel).Label("跳转处理 "+id).Padding(2, 5).FontSize(11).Clicked() {
				w.jumpToAttention(*a)
			}
		}
	})
}

func (w *Workbench) renderTerminalPane(c *ui.Context) {
	t := c.Theme()
	ui.Column(c).Fill().Children(func() {
		ui.Row(c).Padding(6, 10).Gap(6).Wrap().AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			label := "终端"
			if w.uiSnap != nil {
				label = formatAgentName(w.uiSnap.Task.LeadAgent)
				if b := w.uiSnap.SessionBinding; b != nil && strings.TrimSpace(b.Provider) != "" {
					providerLabel := formatAgentName(b.Provider)
					if !strings.EqualFold(label, providerLabel) {
						label = label + " · " + providerLabel
					}
				}
			}
			ui.Text(c, label).Bold().FontSize(12).SingleLine().Grow(1)
			taskID := w.uiTaskID
			if w.uiSnap != nil {
				toggleLabel := "展开侧栏"
				shown := w.shouldShowInspector()
				if shown {
					toggleLabel = "收起侧栏"
				}
				if ui.Button(c.Key("toggle-inspector"), "Swarm").Label(toggleLabel).Padding(3, 8).Clicked() {
					w.inspectorOverride[taskID] = !shown
					w.requestRedraw()
				}
			}
			ui.PopoverMenuButton(c.Key("terminal-tools"), "⋯", func(m *ui.Menu) {
				if m.Item("搜索终端").Disabled(w.uiTerm == nil).Chosen() {
					w.toggleTerminalFind()
				}
				if m.Item("清屏").Disabled(w.uiConn == nil).Chosen() {
					conn := w.uiConn
					w.runAction(func(_ context.Context) {
						if err := conn.ClearScreen(); err != nil {
							w.setNotice(fmt.Sprintf("清屏失败：%v", err))
						}
					})
				}
				if m.Item("重连终端").Disabled(w.uiSessionID == "").Chosen() {
					w.runAction(func(ctx context.Context) {
						if err := w.connectTaskTerminal(ctx, taskID, reconnectTerminal); err != nil {
							w.setNotice(fmt.Sprintf("重连终端失败：%v", err))
						}
					})
				}
				if m.Item("清除会话绑定").Disabled(w.uiSnap == nil || w.uiSnap.SessionBinding == nil).Chosen() {
					w.clearSessionBinding(taskID)
				}
				if m.Item("查看 Diff").Disabled(taskID == "").Chosen() {
					w.inspectorOverride[taskID] = true
					w.sideTab = sideTabDiff
					w.requestRedraw()
				}
				if m.Item("成员配置").Chosen() {
					w.openWorkspaceProfiles()
				}
			}).Label("终端操作").Padding(3, 6)
		})

		if w.uiTerm != nil {
			prevOpen := w.termFindOpen
			prevQuery := w.termFindQuery
			prevCur := w.termSearchCurrent
			fb := ui.FindBar(c.Key("term-find-bar"), &w.termFindOpen, &w.termFindQuery, w.termSearchStatus.Total, &w.termSearchCurrent)
			if prevOpen && !w.termFindOpen {
				w.uiTerm.EndSearch()
				w.termLastQuery = ""
				w.termSearchStatus = terminal.SearchStatus{}
				w.focusTerminal = true
			} else if w.termFindOpen {
				if w.termFindQuery != prevQuery || w.termFindQuery != w.termLastQuery {
					w.termLastQuery = w.termFindQuery
					w.uiTerm.Search(w.termFindQuery)
				} else if fb.Changed() && w.termSearchStatus.Total > 0 && w.termSearchCurrent != prevCur {
					total := w.termSearchStatus.Total
					if w.termSearchCurrent == (prevCur+1)%total {
						w.uiTerm.SearchNext()
					} else {
						w.uiTerm.SearchPrevious()
					}
				}
			}

			view := terminal.View(c, w.uiTerm).Grow(1).FillWidth().AutoFocus()
			if w.focusTerminal {
				view.Focus()
				w.focusTerminal = false
			}
		} else {
			ui.Column(c).Grow(1).FillWidth().Padding(24).Gap(10).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				if w.uiSnap != nil {
					ui.Text(c, "终端未连接").Bold().FontSize(14)
					ui.Text(c, w.uiSnap.Workspace.RootPath).TextColor(t.TextMuted).FontSize(12)
					if !w.uiSnap.Task.Status.Terminal() {
						if b := w.uiSnap.SessionBinding; b != nil && len(b.ResumeArgv) > 0 {
							providerLabel := formatAgentName(b.Provider)
							hint := fmt.Sprintf("已记录 %s 会话", providerLabel)
							if sid := strings.TrimSpace(b.ExternalSessionID); sid != "" {
								if len(sid) > 12 {
									sid = sid[:12] + "…"
								}
								hint += " (" + sid + ")"
							}
							ui.Text(c, hint).TextColor(t.TextMuted).FontSize(12)
							ui.Row(c).Gap(8).AlignItems(ui.Center).Children(func() {
								if ui.PrimaryButton(c.Key("center-resume-bound"), fmt.Sprintf("恢复 %s 会话", providerLabel)).Padding(6, 16).Clicked() {
									w.resumeBoundSession(w.uiSnap.Task.ID)
								}
								if ui.Button(c.Key("center-open-shell"), "打开空 Shell").Padding(6, 14).Clicked() {
									w.openShell(w.uiSnap.Task.ID)
								}
							})
						} else {
							if ui.PrimaryButton(c.Key("center-open-lead"), "打开终端").Padding(6, 16).Clicked() {
								w.openLead(w.uiSnap.Task.ID)
							}
						}
					}
				}
			})
		}
	})
}

func (w *Workbench) renderWorkerConsolePane(c *ui.Context, wk protocol.Worker) {
	t := c.Theme()
	taskID := w.uiSnap.Task.ID
	stats := WorkerDiffStats(wk, w.uiDiffs)

	ui.Column(c.Key("worker-console-" + wk.ID)).Fill().Children(func() {
		// Console header bar with prominent return-to-lead-terminal CTA.
		ui.Row(c.Key("console-hdr")).Padding(6, 10).Gap(6).Wrap().AlignItems(ui.Center).
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			if ui.Button(c.Key("console-back"), "⬅ 回到主终端").Label("回到主终端").Padding(3, 8).FontSize(11).Clicked() {
				w.focusedWorkerID = ""
				w.boardRecipient = ""
				w.focusTerminal = true
				w.requestRedraw()
			}
			ui.Text(c.Key("console-title"), fmt.Sprintf("🤖 @%s · %s · %s", wk.Name, workerRoleLabel(wk.Role), wk.ProfileID)).
				Bold().FontSize(12).SingleLine().Grow(1)

			if wk.Status == protocol.WorkerRunning || wk.Status == protocol.WorkerStarting {
				ui.Spinner(c.Key("console-spin")).FontSize(11).Label("成员运行中")
			}
			stBadge := ui.Badge(c.Key("console-status"), workerStatusLabel(wk.Status))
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
						if st := w.workerRuntimeState(wk); st != nil {
							if st.WaitingOn != "" {
								ui.Badge(c.Key("console-waiting"), "等待 @"+st.WaitingOn).Background(t.Warning).TextColor(t.Background)
							}
							ui.Badge(c.Key("console-cursor"), fmt.Sprintf("游标 %d/%d", st.Cursor.LastReadSeq, st.Cursor.LastProcessedSeq))
							if st.AssignedVerifierName != "" {
								ui.Badge(c.Key("console-verifier"), "验证: @"+st.AssignedVerifierName)
							}
						}
					})
					if st := w.workerRuntimeState(wk); st != nil {
						if st.LastActivityAt != nil && !st.LastActivityAt.IsZero() {
							ui.Text(c.Key("console-last-act"), "最近活动: "+st.LastActivityAt.Local().Format("15:04:05")).FontSize(11).TextColor(t.TextMuted)
						}
						if st.UnverifiedSubmitSeq > 0 {
							if ui.Button(c.Key("console-unverified-submit"), fmt.Sprintf("待验收送验 #%d", st.UnverifiedSubmitSeq)).
								Padding(1, 6).FontSize(11).Clicked() {
								w.jumpToBoardPost(st.UnverifiedSubmitSeq)
							}
						}
					}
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
								ui.Badge(pc.Key("kind"), boardPostKindLabel(post.Kind))
								ui.Text(pc.Key("author"), "@"+post.AuthorID).Bold().FontSize(11)
								if len(post.Recipients) > 0 {
									ui.Text(pc.Key("to"), "→ @"+strings.Join(post.Recipients, ", @")).FontSize(11).TextColor(t.TextMuted)
								}
								if post.RefSHA != "" {
									ui.Badge(pc.Key("sha"), "SHA "+shortSHA(post.RefSHA))
								}
							})
							markdown.View(pc.Key("md"), post.Body, &w.boardMDOpts)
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
					Placeholder("直接对 @" + wk.Name + " 下达指令（回车发送并唤醒）").
					Label("向成员发指令 " + wk.Name).
					Disabled(w.boardSending).
					Grow(1)
				w.workerConsoleDraft[wk.ID] = draft
				if ui.PrimaryButton(c.Key("console-send"), "发送").
					Label("发送控制台指令 "+wk.Name).
					Disabled(w.boardSending || strings.TrimSpace(draft) == "").
					Clicked() || in.Submitted() {
					w.sendBoardInstruction(taskID, wk.Name, draft, func() { delete(w.workerConsoleDraft, wk.ID) })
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
		ui.Row(c.Key("side-tabs")).Padding(8, 10).Gap(8).Wrap().AlignItems(ui.Center).FillWidth().
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			ui.Segmented(c.Key("side-tab-picker"), &w.sideTab, "Board", "Members", "Diff").
				FillEqually().Label("侧栏视图").Grow(1)
			if triage.total > 0 && w.sideTab != sideTabBoard {
				if ui.Button(c.Key("side-tasks"), fmt.Sprintf("待办 %d", triage.total)).
					Padding(2, 6).FontSize(11).TextColor(t.Warning).Clicked() {
					w.openBoardTriage()
				}
			}
			if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() {
				w.renderPolicyControl(c, w.uiSnap)
			}
		})

		ui.Column(c).Grow(1).FillWidth().Children(func() {
			switch w.sideTab {
			case sideTabMembers:
				w.renderMembersTab(c)
			case sideTabDiff:
				w.renderDiffTab(c)
			default:
				w.renderBoardTab(c, triage)
			}
		})
	})
}

func (w *Workbench) openBoardTriage() {
	w.sideTab = sideTabBoard
	w.boardScroll.Y = 0
	w.highlightedBoardSeq = 0
	w.jumpBoardSeq = 0
	w.requestRedraw()
}

func (w *Workbench) renderBoardTab(c *ui.Context, triage triageBundle) {
	t := c.Theme()
	if w.uiSnap == nil {
		ui.Text(c, "正在读取对话…").Padding(12).TextColor(t.TextMuted)
		return
	}
	taskID := w.uiSnap.Task.ID
	if !w.uiSnap.Task.Status.Terminal() {
		w.renderBoardComposer(c.Key("board-compose"), taskID)
	}
	ui.Scroll(c.Key("board-scroll-" + taskID)).TrackScroll(&w.boardScroll).Grow(1).FillWidth().Padding(12).Children(func() {
		ui.Column(c.Key("board-content")).Gap(12).FillWidth().Children(func() {
			w.renderTriageSection(c, taskID, triage)
			w.renderBoardPosts(c, triage.clarifications)
		})
	})
}

func (w *Workbench) renderTriageSection(c *ui.Context, taskID string, triage triageBundle) {
	t := c.Theme()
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
		ui.Text(c, fmt.Sprintf("待处理（%d）", triage.total)).Bold().FontSize(12)

		// 1a. Pending permissions.
		if len(triage.perms) > 0 {
			ui.Text(c, fmt.Sprintf("待确认权限请求（%d）", len(triage.perms))).Bold().FontSize(11)
			if w.review.permsPending == nil {
				w.review.permsPending = make(map[string]bool)
			}
			for _, perm := range triage.perms {
				pr := perm
				pc := c.Key("triage-perm-" + pr.ID)
				borderCol := t.Border
				if pr.NonDelegable {
					borderCol = t.Danger
				}
				permBusy := w.review.permsPending[pr.ID]
				ui.Column(pc).Padding(6).Radius(6).Background(t.Background).Border(1, borderCol).Gap(5).FillWidth().Children(func() {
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
					})
					if strings.TrimSpace(pr.CommandOrPath) != "" {
						ui.Column(pc.Key("cmd-box")).Padding(5, 7).Radius(4).Background(t.Surface).Border(1, t.Border).FillWidth().Children(func() {
							ui.Text(pc.Key("cmd"), pr.CommandOrPath).Font("monospace").FontSize(11).Wrap().Selectable()
						})
					}
					if pr.Reason != "" {
						ui.Text(pc.Key("reason"), pr.Reason).FontSize(11).TextColor(t.TextMuted).Wrap()
					}
					if len(pr.RawParams) > 0 {
						if w.permRawOpen == nil {
							w.permRawOpen = make(map[string]*bool)
						}
						openPtr := w.permRawOpen[pr.ID]
						if openPtr == nil {
							v := false
							openPtr = &v
							w.permRawOpen[pr.ID] = openPtr
						}
						ui.Collapsible(pc.Key("raw-params"), "查看原始参数", openPtr, func() {
							rawText := string(pr.RawParams)
							var indented bytes.Buffer
							if json.Indent(&indented, pr.RawParams, "", "  ") == nil {
								rawText = indented.String()
							}
							ui.Column(pc.Key("raw-box")).Padding(5, 7).Radius(4).Background(t.Surface).FillWidth().Children(func() {
								ui.Text(pc.Key("raw-json"), rawText).Font("monospace").FontSize(10).Wrap().Selectable()
							})
						})
					}
					ui.Row(pc).Gap(6).Wrap().Children(func() {
						if ui.PrimaryButton(pc.Key("allow"), "允许一次").Label("允许一次 "+pr.ID).Padding(2, 8).FontSize(11).Disabled(permBusy).Clicked() {
							w.review.permsPending[pr.ID] = true
							w.removePendingPermissionLocal(taskID, pr.ID)
							w.runAction(func(ctx context.Context) {
								_, err := w.client.ApprovePermission(ctx, taskID, pr.ID, protocol.ApprovePermissionRequest{
									Decision:  protocol.DecisionAllow,
									DecidedBy: protocol.DecidedByUser,
									Reason:    "approved once in desktop workbench",
								})
								w.postUI(func() {
									delete(w.review.permsPending, pr.ID)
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
							if ui.Button(pc.Key("allow-always"), "允许并持续同意").Label("允许并持续同意 "+pr.ID).Padding(2, 8).FontSize(11).Disabled(permBusy).Clicked() {
								w.review.permsPending[pr.ID] = true
								w.removePendingPermissionLocal(taskID, pr.ID)
								w.runAction(func(ctx context.Context) {
									_, err := w.client.ApprovePermission(ctx, taskID, pr.ID, protocol.ApprovePermissionRequest{
										Decision:  protocol.DecisionAllow,
										DecidedBy: protocol.DecidedByUser,
										Reason:    "approved and switched to always_allow in desktop workbench",
									})
									if err != nil {
										w.postUI(func() {
											delete(w.review.permsPending, pr.ID)
										})
										w.setNotice(fmt.Sprintf("放行权限失败: %v", err))
										_ = w.RefreshTask(ctx, taskID)
										return
									}
									_, modeErr := w.client.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
										Mode:      protocol.ApprovalAlwaysAllow,
										UpdatedBy: protocol.MemberUser,
									})
									w.postUI(func() {
										delete(w.review.permsPending, pr.ID)
									})
									if modeErr != nil {
										w.setNotice(fmt.Sprintf("已允许 %s，但开启持续同意失败: %v", pr.ToolName, modeErr))
									} else {
										w.setNotice(fmt.Sprintf("已允许 %s 并开启本次协作持续同意", pr.ToolName))
									}
									_ = w.RefreshTask(ctx, taskID)
								})
							}
						}
						if ui.Button(pc.Key("deny"), "拒绝").Label("拒绝 "+pr.ID).Padding(2, 8).FontSize(11).Disabled(permBusy).Clicked() {
							w.review.permsPending[pr.ID] = true
							w.removePendingPermissionLocal(taskID, pr.ID)
							w.runAction(func(ctx context.Context) {
								_, err := w.client.ApprovePermission(ctx, taskID, pr.ID, protocol.ApprovePermissionRequest{
									Decision:  protocol.DecisionDeny,
									DecidedBy: protocol.DecidedByUser,
									Reason:    "rejected in desktop workbench",
								})
								w.postUI(func() {
									delete(w.review.permsPending, pr.ID)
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
						ui.Badge(mc, mergeReasonLabel(m.Reason)).Background(t.Warning).TextColor(t.Background)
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
						if ui.PrimaryButton(mc.Key("merge"), "仅本次合入").Label("仅本次合入 "+m.BranchName).Padding(2, 8).FontSize(11).Disabled(merging).Clicked() {
							w.mergeBranch(taskID, m, false)
						}
						if !w.uiSnap.Task.AllowLeadMerge {
							if ui.Button(mc.Key("merge-allow"), "合入并开启持续代合入").Label("合入并开启持续代合入 "+m.BranchName).Padding(2, 8).FontSize(11).Disabled(merging).Clicked() {
								w.mergeBranch(taskID, m, true)
							}
						}
						if ui.Button(mc.Key("viewdiff"), "查看分支 Diff").Label("查看分支 Diff "+m.BranchName).Padding(2, 8).FontSize(11).Clicked() {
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
							ui.Badge(ic, fmt.Sprintf("返工 %d/%d", witem.ReworkCount, limit)).Background(t.Danger).TextColor(t.AccentText)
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
						if ui.PrimaryButton(ic.Key("retry"), "附言重试").Label("干预重试 "+witem.Name).Clicked() || in.Submitted() {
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

func (w *Workbench) changeApprovalMode(taskID string, targetMode protocol.ApprovalMode) {
	// Apply optimistically so rapid toggles reflect the latest intent immediately;
	// daemon response + RefreshTask reconcile authoritative state.
	w.mu.Lock()
	if snap, ok := w.store.snapshots[taskID]; ok {
		snap.Task.LeadApprovalMode = targetMode
		w.store.snapshots[taskID] = snap
		w.store.bump()
	}
	w.mu.Unlock()
	w.requestRedraw()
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
		msg := fmt.Sprintf("审批模式已切换为 %s（自动处理 %d 项）", approvalModeLabel(resp.Task.LeadApprovalMode), len(resp.AutoResolved))
		w.store.lastNotice = msg
		w.store.pendingToasts = append(w.store.pendingToasts, ui.Toast{ID: msg, Title: msg})
		w.store.bump()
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
	if w.review.workerOpsPending[wk.ID] {
		return
	}
	w.review.workerOpsPending[wk.ID] = true
	w.runAction(func(ctx context.Context) {
		defer w.postUI(func() {
			delete(w.review.workerOpsPending, wk.ID)
		})
		if _, err := w.client.RetryWorker(ctx, taskID, wk.ID, protocol.RetryWorkerRequest{Prompt: prompt}); err != nil {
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
	if w.review.workerOpsPending[wk.ID] {
		return
	}
	w.review.workerOpsPending[wk.ID] = true
	w.runAction(func(ctx context.Context) {
		defer w.postUI(func() {
			delete(w.review.workerOpsPending, wk.ID)
		})
		resp, err := w.client.SwitchProfile(ctx, taskID, wk.ID, protocol.SwitchProfileRequest{
			ProfileID: targetProfile,
			Reason:    "switched from workbench",
		})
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

func (w *Workbench) renderMembersTab(c *ui.Context) {
	t := c.Theme()
	if w.uiSnap == nil {
		ui.Text(c, "正在读取对话…").Padding(12).TextColor(t.TextMuted)
		return
	}

	task := w.uiSnap.Task
	if !task.Status.Terminal() {
		ui.Row(c.Key("members-tools")).Padding(8, 12).FillWidth().
			BorderWidth(0, 0, 1, 0).BorderColor(t.Border).Children(func() {
			if ui.Button(c.Key("add-member"), "派出成员").Padding(2, 8).FontSize(11).Clicked() {
				w.openMemberComposer()
			}
		})
	}
	ui.Scroll(c.Key("members-scroll-" + task.ID)).Grow(1).FillWidth().Padding(12).Children(func() {
		ui.Column(c.Key("members-list")).Gap(6).FillWidth().Children(func() {
			if len(w.uiSnap.Workers) == 0 {
				ui.Text(c, "尚未派出成员。").TextColor(t.TextMuted).FontSize(12)
			}
			for _, wk := range w.uiSnap.Workers {
				w.renderMemberRow(c.Key("member-"+wk.ID), task, wk)
			}
		})
	})
}

func (w *Workbench) workerRuntimeState(wk protocol.Worker) *protocol.WorkerRuntimeState {
	if w.uiSnap == nil {
		return nil
	}
	for i := range w.uiSnap.WorkerStates {
		st := &w.uiSnap.WorkerStates[i]
		if st.WorkerID != "" && wk.ID != "" {
			if st.WorkerID == wk.ID {
				return st
			}
			continue
		}
		if wk.Name != "" && st.WorkerName == wk.Name {
			return st
		}
	}
	return nil
}

func (w *Workbench) renderMemberRow(c *ui.Context, task protocol.Task, wk protocol.Worker) {
	t := c.Theme()
	selected := w.focusedWorkerID == wk.ID
	rtState := w.workerRuntimeState(wk)
	row := ui.ButtonBase(c).Label("成员 @"+wk.Name+" "+task.ID).
		Padding(6, 8).Radius(6).FillWidth()
	if selected {
		row.Background(t.Surface).Border(1, t.Accent)
	} else {
		row.Background(t.Background).Border(1, t.Border)
	}
	row.Children(func() {
		ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
			if wk.Status == protocol.WorkerStarting || wk.Status == protocol.WorkerRunning {
				ui.Spinner(c.Key("running")).FontSize(10).Label("成员运行中")
			}
			ui.Column(c.Key("identity")).Gap(2).Grow(1).Children(func() {
				ui.Text(c, "@"+wk.Name).Bold().FontSize(12).SingleLine()
				if wk.ProfileID != "" {
					ui.Text(c, wk.ProfileID).FontSize(10).TextColor(t.TextMuted).SingleLine()
				}
				if rtState != nil {
					parts := []string{fmt.Sprintf("游标 %d/%d", rtState.Cursor.LastReadSeq, rtState.Cursor.LastProcessedSeq)}
					if rtState.LastActivityAt != nil && !rtState.LastActivityAt.IsZero() {
						parts = append(parts, "活动 "+rtState.LastActivityAt.Local().Format("15:04:05"))
					}
					ui.Text(c.Key("runtime-meta"), strings.Join(parts, " · ")).FontSize(10).TextColor(t.TextMuted).SingleLine()
				}
			})
			if rtState != nil && rtState.WaitingOn != "" {
				ui.Badge(c.Key("waiting"), "等待 @"+rtState.WaitingOn).Background(t.Warning).TextColor(t.Background)
			}
			status := ui.Badge(c.Key("status"), workerStatusLabel(wk.Status))
			switch wk.Status {
			case protocol.WorkerWaitingPermission, protocol.WorkerWaitingClarification:
				status.Background(t.Warning).TextColor(t.Background)
			case protocol.WorkerFailed, protocol.WorkerQuotaExhausted:
				status.Background(t.Danger).TextColor(t.AccentText)
			}
		})
	})
	if row.Clicked() {
		w.focusedWorkerID = wk.ID
		w.boardRecipient = wk.Name
		w.requestRedraw()
	}
	if selected {
		w.renderMemberActions(c, task, wk)
	}
}

func (w *Workbench) renderMemberActions(c *ui.Context, task protocol.Task, wk protocol.Worker) {
	active := !task.Status.Terminal()
	hasDiff := wk.BranchName != "" || !WorkerDiffStats(wk, w.uiDiffs).Empty()
	hasTriage := w.collectTriageData(&wk).total > 0
	if !active && !hasDiff && !hasTriage {
		return
	}
	busy := w.review.workerOpsPending[wk.ID]
	ui.Row(c.Key("actions")).Padding(4, 8).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
		if hasTriage && ui.Button(c.Key("triage"), "处理待办").Padding(2, 8).FontSize(11).Clicked() {
			w.openBoardTriage()
		}
		if hasDiff && ui.Button(c.Key("diff"), "查看 Diff").Label("查看成员 Diff "+wk.Name).
			Padding(2, 8).FontSize(11).Clicked() {
			w.showWorkerDiff(task.ID, wk)
		}
		if !active {
			return
		}
		if ui.Button(c.Key("stop"), "停止").Label("停止 "+wk.Name).Padding(2, 8).FontSize(11).Disabled(busy).Clicked() {
			w.requestStopWorker(task.ID, wk)
		}
		if ui.Button(c.Key("retry"), "重试").Label("重试 "+wk.Name).Padding(2, 8).FontSize(11).Disabled(busy).Clicked() {
			prompt := strings.TrimSpace(w.retryDrafts[wk.ID])
			w.retryDrafts[wk.ID] = ""
			w.triggerWorkerRetry(task.ID, wk, prompt)
		}
		var profileIDs []string
		for _, p := range availableMemberProfiles(w.uiProfiles) {
			profileIDs = append(profileIDs, p.ID)
		}
		if len(profileIDs) > 0 {
			chosen := w.selectSwitchTarget(wk, profileIDs)
			ui.Select(c.Key("profile"), &chosen, profileIDs).Label("目标预设 " + wk.Name)
			w.switchChoice[wk.ID] = chosen
			if ui.Button(c.Key("switch"), "换预设续跑").Label("换预设续跑 "+wk.Name).
				Padding(2, 8).FontSize(11).Disabled(busy).Clicked() {
				w.triggerSwitchProfile(task.ID, wk, chosen)
			}
		}
	})
}

func (w *Workbench) renderBoardComposer(c *ui.Context, taskID string) {
	recipients := []string{protocol.MemberLead, protocol.MemberAll}
	for _, wk := range w.uiSnap.Workers {
		if wk.Name != "" && !slices.Contains(recipients, wk.Name) {
			recipients = append(recipients, wk.Name)
		}
	}
	if !slices.Contains(recipients, w.boardRecipient) {
		w.boardRecipient = protocol.MemberLead
	}
	ui.Row(c.Key("board-composer")).Padding(8, 12).Gap(6).AlignItems(ui.Center).FillWidth().
		BorderWidth(0, 0, 1, 0).BorderColor(c.Theme().Border).Children(func() {
		ui.Select(c.Key("board-to"), &w.boardRecipient, recipients).Label("消息板收件人")
		draft := w.boardDrafts[taskID]
		in := ui.TextInput(c.Key("board-input-"+taskID), &draft).
			Placeholder("写一条消息…").
			Label("填写消息板指令").
			Disabled(w.boardSending).
			Grow(1)
		w.boardDrafts[taskID] = draft
		if ui.PrimaryButton(c.Key("board-send"), "发送").
			Label("发送消息板指令").
			Disabled(w.boardSending || strings.TrimSpace(draft) == "").
			Clicked() || in.Submitted() {
			w.sendBoardInstruction(taskID, w.boardRecipient, draft, func() { delete(w.boardDrafts, taskID) })
		}
	})
}

func (w *Workbench) renderBoardPosts(c *ui.Context, pending []protocol.BoardPost) {
	t := c.Theme()
	if len(w.uiBoard) == 0 {
		ui.Text(c, "暂无消息。").TextColor(t.TextMuted).FontSize(12)
		return
	}
	for i := len(w.uiBoard) - 1; i >= 0; i-- {
		post := w.uiBoard[i]
		if slices.ContainsFunc(pending, func(p protocol.BoardPost) bool { return p.ID == post.ID }) {
			continue
		}
		pc := c.Key(fmt.Sprintf("post-%d-%s", post.Seq, post.ID))
		card := ui.Column(pc).Padding(8).Radius(6).Background(t.Surface).Gap(4).FillWidth()
		if post.Seq > 0 && post.Seq == w.highlightedBoardSeq {
			card.Border(1.5, t.Accent)
		} else {
			card.Border(1, t.Border)
		}
		if post.Seq > 0 && post.Seq == w.jumpBoardSeq {
			card.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollStart})
			w.jumpBoardSeq = 0
		}
		card.Children(func() {
			ui.Row(pc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
				if post.Seq > 0 {
					ui.Text(pc.Key("seq"), fmt.Sprintf("#%d", post.Seq)).Bold().FontSize(11)
				}
				ui.Text(pc, "@"+post.AuthorID).Bold().FontSize(12)
				ui.Badge(pc, boardPostKindLabel(post.Kind))
				if len(post.Recipients) > 0 {
					ui.Text(pc, "→ @"+strings.Join(post.Recipients, ", @")).FontSize(11).TextColor(t.TextMuted)
				}
				if post.RefSHA != "" {
					ui.Badge(pc, "SHA "+shortSHA(post.RefSHA))
				}
				if post.Kind == protocol.PostVerifyPass || post.Kind == protocol.PostVerifyFail {
					if submitSeq := boardMetaInt64(post.Metadata, "submit_post_seq"); submitSeq > 0 {
						if ui.Button(pc.Key("jump-submit"), fmt.Sprintf("原送验 #%d", submitSeq)).
							Padding(1, 6).FontSize(11).Clicked() {
							w.jumpToBoardPost(submitSeq)
						}
					}
				}
			})
			if post.Kind == protocol.PostSubmitVerify {
				w.renderSubmitVerifyMeta(pc, post.Metadata)
			}
			markdown.View(pc.Key("md"), post.Body, &w.boardMDOpts)
		})
	}
}

func (w *Workbench) renderSubmitVerifyMeta(c *ui.Context, meta map[string]any) {
	wtPath := boardMetaString(meta, "worktree_path")
	samples := boardMetaStringSlice(meta, "sample_paths")
	cmds := boardMetaStringSlice(meta, "verify_commands")
	if wtPath == "" && len(samples) == 0 && len(cmds) == 0 {
		return
	}
	t := c.Theme()
	ui.Column(c.Key("submit-meta")).Padding(4, 6).Radius(4).Background(t.Background).Border(1, t.Border).Gap(2).FillWidth().Children(func() {
		if wtPath != "" {
			ui.Text(c.Key("wt"), "工作副本: "+wtPath).FontSize(11).TextColor(t.TextMuted).Wrap()
		}
		if len(samples) > 0 {
			ui.Text(c.Key("samples"), "样本: "+strings.Join(samples, ", ")).FontSize(11).TextColor(t.TextMuted).Wrap()
		}
		if len(cmds) > 0 {
			ui.Text(c.Key("cmds"), "复验命令: "+strings.Join(cmds, " ; ")).Font("monospace").FontSize(11).TextColor(t.TextMuted).Wrap()
		}
	})
}

func boardMetaInt64(meta map[string]any, key string) int64 {
	if len(meta) == 0 {
		return 0
	}
	switch v := meta[key].(type) {
	case int64:
		return v
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return n
		}
		return 0
	default:
		return 0
	}
}

func boardMetaString(meta map[string]any, key string) string {
	if len(meta) == 0 {
		return ""
	}
	v, _ := meta[key].(string)
	return strings.TrimSpace(v)
}

func boardMetaStringSlice(meta map[string]any, key string) []string {
	if len(meta) == 0 {
		return nil
	}
	switch raw := meta[key].(type) {
	case []string:
		var out []string
		for _, item := range raw {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(raw))
		for _, item := range raw {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
		return out
	default:
		return nil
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

func (w *Workbench) removeClarificationLocal(taskID, postID string) {
	w.mu.Lock()
	if inbox, ok := w.store.inboxes[taskID]; ok {
		posts := &inbox.PendingClarifications
		if inbox.PendingClarifications == nil {
			posts = &inbox.UnreadPosts
		}
		*posts = slices.DeleteFunc(slices.Clone(*posts), func(p protocol.BoardPost) bool { return p.ID == postID })
		w.store.inboxes[taskID] = inbox
		w.store.bump()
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
	w.store.bump()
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
