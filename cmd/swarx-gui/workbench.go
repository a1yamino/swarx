package main

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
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
	sideTabFiles

	defaultRailWidth      = 244
	defaultInspectorWidth = 300
	minInspectorWidth     = 200
	maxInspectorWidth     = 900

	maxActivityEntries = 200
)

// NotifyFunc delivers a desktop notification when supported (injected by main
// inside App.WhenReady so tests and unbundled binaries never hit needsApp).
type NotifyFunc func(id, title, subtitle, body string)

type railTaskVM struct {
	Tab                *protocol.AgentTab
	Task               protocol.Task
	WorkspacePath      string
	ProjectPath        string
	Branch             string
	Attention          *AttentionItem
	Visual             AgentTabVisualState
	ForegroundProvider string
	SessionProvider    string
	SessionTitle       string
}

func (vm railTaskVM) railID() string {
	if vm.Tab != nil && vm.Tab.ID != "" {
		return "tab-" + vm.Tab.ID
	}
	return "task-" + vm.Task.ID
}

func (vm railTaskVM) displayTitle() string {
	if vm.Tab == nil {
		return vm.Task.Title
	}
	if vm.Tab.CustomTitle != "" {
		return vm.Tab.CustomTitle
	}
	if vm.SessionTitle != "" {
		return vm.SessionTitle
	}
	if vm.SessionProvider != "" && vm.Tab.PTYSessionID != "" {
		return cmp.Or(vm.Task.Title, formatAgentName(vm.SessionProvider))
	}
	if title := vm.foregroundCodexTitle(); title != "" {
		return title
	}
	if strings.TrimSpace(vm.Tab.Title) != "" {
		return vm.Tab.Title
	}
	return vm.Task.Title
}

func (vm railTaskVM) foregroundCodexTitle() string {
	if vm.ForegroundProvider != protocol.AgentCodex || vm.Tab == nil || vm.Tab.ActiveTaskID != "" ||
		!strings.EqualFold(strings.TrimSpace(vm.Tab.Provider), "shell") {
		return ""
	}
	title := strings.TrimSpace(vm.Tab.Title)
	label := formatAgentName(protocol.AgentCodex)
	shell := formatAgentName("shell")
	if title == "" || strings.EqualFold(title, shell) {
		return label
	}
	if strings.EqualFold(title, label) {
		return title
	}
	if suffix, ok := strings.CutPrefix(title, shell+" "); ok {
		if number, err := strconv.Atoi(suffix); err == nil && number >= 2 && strconv.Itoa(number) == suffix {
			return label + " " + suffix
		}
	}
	return title + " · " + label
}

func canonicalSessionProvider(provider string) string {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "antigravity":
		return protocol.AgentAntigravity
	default:
		return strings.ToLower(strings.TrimSpace(provider))
	}
}

func (vm railTaskVM) isArchived() bool {
	if vm.Tab != nil {
		return vm.Tab.Archived
	}
	return vm.Task.Archived
}

func (vm railTaskVM) isSelected(w *Workbench) bool {
	return vm.Tab != nil && vm.Tab.ID != "" && vm.Tab.ID == w.uiActiveTabID
}

type taskProfileList struct {
	items []protocol.ProfileView
	err   string
}

type workbenchStore struct {
	listRevision    uint64
	version         uint64
	connected       bool
	connError       string
	daemonInfo      protocol.HealthResponse
	workspaces                   []protocol.Workspace
	tasks                        []protocol.Task
	sessionBindings              map[string]protocol.SessionBinding
	sessionBindingsAuthoritative bool
	agentTabs                    []protocol.AgentTab
	activeTabID                  string
	activeTaskID                 string
	reviewTaskID                 string
	snapshots       map[string]protocol.TaskSnapshot
	boards          map[string][]protocol.BoardPost
	inboxes         map[string]protocol.InboxResponse
	diffs           map[string][]protocol.BranchDiff
	profiles        map[string]taskProfileList
	baseProfiles    []protocol.ProfileView
	candidates      []protocol.DetectedCLI
	activities      map[string][]protocol.WorkerActivityEvent
	ptyActivities   map[string]protocol.PTYActivity
	nativeSessionTitles          map[nativeSessionTitleKey]*nativeSessionTitle
	escalations     map[string]int64 // taskID -> board seq of live SSE escalation (0 if seq unknown)
	ptySessions     []protocol.PTYSession
	prevMode        map[string]protocol.ApprovalMode
	termPool        map[string]*cachedTerminal
	resumeAttempts  map[string]terminalResumeAttempt

	attachedSessionID string
	attachedTabID     string
	attachedTaskID    string
	windowClosed      bool
	attachedTerm      *terminal.Terminal
	attachedConn      *remotePTYConn

	lastNotice    string
	pendingToasts []ui.Toast
}

func (s *workbenchStore) setSessionBindings(bindings []protocol.SessionBinding) {
	if s.sessionBindings == nil {
		s.sessionBindings = make(map[string]protocol.SessionBinding, len(bindings))
	} else {
		clear(s.sessionBindings)
	}
	for _, b := range bindings {
		if b.TaskID != "" {
			s.sessionBindings[b.TaskID] = b
		}
	}
	s.sessionBindingsAuthoritative = true
	for taskID, snap := range s.snapshots {
		if b, ok := s.sessionBindings[taskID]; ok {
			bCopy := b
			snap.SessionBinding = &bCopy
		} else {
			snap.SessionBinding = nil
		}
		s.snapshots[taskID] = snap
	}
}

func (s *workbenchStore) bindingForTaskLocked(taskID string) *protocol.SessionBinding {
	if taskID == "" {
		return nil
	}
	if b, ok := s.sessionBindings[taskID]; ok {
		bCopy := b
		return &bCopy
	}
	if s.sessionBindingsAuthoritative {
		return nil
	}
	if snap, ok := s.snapshots[taskID]; ok && snap.SessionBinding != nil {
		b := *snap.SessionBinding
		return &b
	}
	return nil
}

func (s *workbenchStore) taskExistsLocked(taskID string) bool {
	if taskID == "" {
		return false
	}
	return slices.ContainsFunc(s.tasks, func(t protocol.Task) bool { return t.ID == taskID })
}

func (s *workbenchStore) taskMatchesSessionLocked(taskID, provider, externalSessionID string) bool {
	extID := strings.TrimSpace(externalSessionID)
	if taskID == "" || extID == "" {
		return false
	}
	b := s.bindingForTaskLocked(taskID)
	if b == nil || strings.TrimSpace(b.ExternalSessionID) != extID {
		return false
	}
	wantProv := canonicalSessionProvider(provider)
	if wantProv != "" && wantProv != "shell" && canonicalSessionProvider(b.Provider) != wantProv {
		return false
	}
	return true
}

func (s *workbenchStore) taskIDForSessionLocked(provider, externalSessionID string) string {
	extID := strings.TrimSpace(externalSessionID)
	if extID == "" {
		return ""
	}
	wantProv := canonicalSessionProvider(provider)
	var (
		bestID string
		bestAt time.Time
	)
	check := func(b protocol.SessionBinding) {
		if b.TaskID == "" || strings.TrimSpace(b.ExternalSessionID) != extID {
			return
		}
		if wantProv != "" && wantProv != "shell" && canonicalSessionProvider(b.Provider) != wantProv {
			return
		}
		if !s.taskExistsLocked(b.TaskID) {
			return
		}
		if bestID == "" || b.UpdatedAt.After(bestAt) || (b.UpdatedAt.Equal(bestAt) && b.TaskID > bestID) {
			bestID = b.TaskID
			bestAt = b.UpdatedAt
		}
	}
	for _, b := range s.sessionBindings {
		check(b)
	}
	if !s.sessionBindingsAuthoritative {
		for _, snap := range s.snapshots {
			if snap.SessionBinding != nil {
				check(*snap.SessionBinding)
			}
		}
	}
	return bestID
}

func (s *workbenchStore) ptyForTabLocked(tab protocol.AgentTab) (*protocol.PTYSession, *protocol.PTYActivity) {
	var ptyPtr *protocol.PTYSession
	if tab.PTYSessionID != "" {
		for i := range s.ptySessions {
			if s.ptySessions[i].ID == tab.PTYSessionID {
				p := s.ptySessions[i]
				ptyPtr = &p
				break
			}
		}
		if act, ok := s.ptyActivities[tab.PTYSessionID]; ok {
			actCopy := act
			return ptyPtr, &actCopy
		}
	}
	if ptyPtr == nil && tab.ID != "" {
		for i := range s.ptySessions {
			if s.ptySessions[i].TabID == tab.ID {
				p := s.ptySessions[i]
				if ptyPtr == nil || (ptyPtr.Status != protocol.PTYRunning && p.Status == protocol.PTYRunning) {
					ptyPtr = &p
				}
			}
		}
	}
	if ptyPtr == nil && tab.ActiveTaskID != "" {
		for i := range s.ptySessions {
			if s.ptySessions[i].TaskID == tab.ActiveTaskID && legacyTaskTerminalForTab(&tab, s.ptySessions[i]) {
				p := s.ptySessions[i]
				if ptyPtr == nil || (ptyPtr.Status != protocol.PTYRunning && p.Status == protocol.PTYRunning) {
					ptyPtr = &p
				}
			}
		}
	}
	if ptyPtr != nil {
		if act, ok := s.ptyActivities[ptyPtr.ID]; ok {
			actCopy := act
			return ptyPtr, &actCopy
		}
		if ptyPtr.Activity != nil {
			actCopy := *ptyPtr.Activity
			return ptyPtr, &actCopy
		}
	}
	return ptyPtr, nil
}

func (s *workbenchStore) liveTabSessionLocked(tab protocol.AgentTab) (provider, sessionID string, live, observed bool) {
	pty, act := s.ptyForTabLocked(tab)
	if pty != nil {
		live = pty.Status == protocol.PTYRunning
	} else {
		live = tab.TerminalStatus == protocol.PTYRunning
	}
	if live && act != nil && act.AGYContext != nil {
		return protocol.AgentAntigravity, act.AGYContext.ConversationID, true, true
	}
	if act != nil {
		if strings.EqualFold(strings.TrimSpace(act.ForegroundProvider), "shell") &&
			(strings.EqualFold(strings.TrimSpace(tab.Provider), "shell") || act.Source == "foreground_change") {
			return "shell", "", live, false
		}
		if fgID := strings.TrimSpace(act.ForegroundSessionID); fgID != "" {
			if tabExt := strings.TrimSpace(tab.ExternalSessionID); tabExt != "" && tab.UpdatedAt.After(act.UpdatedAt) {
				return tab.Provider, tabExt, live, false
			}
			return act.ForegroundProvider, fgID, live, false
		}
	}
	if tabExt := strings.TrimSpace(tab.ExternalSessionID); tabExt != "" {
		return tab.Provider, tabExt, live, false
	}
	return tab.Provider, "", live, false
}

func (s *workbenchStore) taskIDForTabLocked(tab protocol.AgentTab) string {
	prov, extID, _, observed := s.liveTabSessionLocked(tab)
	if extID != "" {
		if tab.ActiveTaskID != "" && s.taskExistsLocked(tab.ActiveTaskID) &&
			s.taskMatchesSessionLocked(tab.ActiveTaskID, prov, extID) {
			return tab.ActiveTaskID
		}
		return s.taskIDForSessionLocked(prov, extID)
	}
	if !observed && tab.ActiveTaskID != "" && s.taskExistsLocked(tab.ActiveTaskID) {
		return tab.ActiveTaskID
	}
	return ""
}

func (s *workbenchStore) tabForCreatedTaskLocked(taskID string) *protocol.AgentTab {
	if taskID == "" {
		return nil
	}
	for _, tab := range s.agentTabs {
		if !tab.Archived && tab.ActiveTaskID == taskID {
			tCopy := tab
			return &tCopy
		}
	}
	return nil
}

func (s *workbenchStore) openTabForTaskOrSessionLocked(taskID string, binding *protocol.SessionBinding) *protocol.AgentTab {
	wantExt := ""
	wantProv := ""
	if binding != nil {
		wantExt = strings.TrimSpace(binding.ExternalSessionID)
		wantProv = canonicalSessionProvider(binding.Provider)
	}
	if wantExt != "" {
		var fallback *protocol.AgentTab
		for _, tab := range s.agentTabs {
			if tab.Archived {
				continue
			}
			prov, extID, live, _ := s.liveTabSessionLocked(tab)
			if !live || extID != wantExt {
				continue
			}
			if wantProv != "" && canonicalSessionProvider(prov) != wantProv {
				continue
			}
			tCopy := tab
			if taskID != "" && (tab.ActiveTaskID == taskID || s.taskIDForTabLocked(tab) == taskID) {
				return &tCopy
			}
			if fallback == nil {
				fallback = &tCopy
			}
		}
		return fallback
	}
	if taskID != "" {
		for _, tab := range s.agentTabs {
			if tab.Archived {
				continue
			}
			_, _, live, _ := s.liveTabSessionLocked(tab)
			if !live {
				continue
			}
			if s.taskIDForTabLocked(tab) == taskID {
				tCopy := tab
				return &tCopy
			}
		}
	}
	return nil
}

func (s *workbenchStore) upsertAgentTab(tab protocol.AgentTab) {
	if tab.ID == "" {
		return
	}
	for i, existing := range s.agentTabs {
		if existing.ID == tab.ID {
			s.agentTabs[i] = tab
			return
		}
	}
	s.agentTabs = append([]protocol.AgentTab{tab}, s.agentTabs...)
}

func (s *workbenchStore) removeAgentTab(tabID string) {
	if tabID == "" {
		return
	}
	s.agentTabs = slices.DeleteFunc(s.agentTabs, func(t protocol.AgentTab) bool { return t.ID == tabID })
}

func (s *workbenchStore) bump() {
	s.version++
}

// Workbench holds the state and MyGo UI rendering tree for the Swarx
// native desktop workbench.
type Workbench struct {
	fileBrowser          *fileBrowserState
	fileBrowserLocations map[fileBrowserWorkspace]fileBrowserLocation
	projectDiff           *projectDiffState
	visibleDiffTask       string
	client                *client.Client
	workspaceDir          string
	defaultCmd            string

	pendingPlainTerminalDirs []string // queued terminal launches, protected by mu

	mu                  sync.Mutex
	listMu              sync.Mutex
	ptyMu               sync.Mutex // Serialize creation, reconnect and detach of this window's PTY view.
	uiActions           []func()
	store               workbenchStore
	invalidate          func()
	notifyFn            NotifyFunc
	osChromeFn          func(attnCount int, topTitle string, topItems []AttentionItem)
	openPathFn          func(string) error
	revealPathFn        func(string)
	openURLFn           func(string) error
	copyTextFn          func(string)
	trayDismissFn       func()
	trayOpenWorkbenchFn func(trayWorkbenchTarget)

	// UI-thread-only state (accessed exclusively inside View).
	page                 workbenchPage
	projectPickerOpen    bool
	profileBack          workbenchPage
	profileEditor        profileEditor
	taskComposer         taskComposer
	selectedWorkspace string
	focusTerminal     bool
	railW                float32
	inspectorWidth       float32
	inspectorResizing    bool
	sideTab              int
	prevSideTab          int
	sideTabDir           float32
	focusedWorkerID      string

	showHistoryRounds bool
	nativeHistory     []nativeSessionEntry
	nativeHistLoaded  bool
	nativeHistLoading bool
	nativeHistAt      time.Time
	nativeHistHome    string
	nativeSessionTitlesLoading bool // guarded by mu
	trayReplyDrafts   map[string]string
	trayFocusTaskID   string
	notifiedKeys      map[string]bool
	updates           desktopUpdates

	boardScroll         ui.ScrollState
	boardScrollTaskID   string
	boardScrollCount    int
	highlightedBoardSeq int64
	jumpBoardSeq        int64
	inspectorOverride   map[string]bool   // taskID -> explicit user show/hide override
	workerConsoleDraft  map[string]string // workerID -> direct console command draft
	mdOpts              markdown.Options
	boardMDOpts         markdown.Options
	switchChoice        map[string]string // workerID -> selected profile ID
	replyDrafts         map[string]string // postID -> draft reply text
	retryDrafts         map[string]string // workerID -> retry guidance draft
	boardRecipient      string
	boardDrafts         map[string]string
	boardSending        bool
	diffRejectDraft     string
	diffRejectPending   bool
	diffRawPatch        string
	permRawOpen         map[string]*bool
	policyPopoverOpen   bool
	confirmDialog       confirmDialogState
	renameDialog        renameDialogState
	cmdPalette          cmdPaletteState
	termFindOpen        bool
	termFindQuery       string
	termSearchStatus    terminal.SearchStatus
	termSearchCurrent   int
	termLastQuery       string
	diffCache           map[string]cachedParsedDiff
	diffFileOpen        map[string]*bool
	workerDetailsOpen   map[string]*bool
	review              reviewActions

	prefsPath               string
	prefsSaveAt             time.Time
	lastSavedRailW          float32
	lastSavedInspectorWidth float32

	autoHooksEnabled bool
	autoHooksBinary  string
	autoHooksOpts    *sessionhook.Options
	autoHooksOnce    sync.Once

	lastOSBadge  int
	lastOSTitle  string
	lastOSTopKey string

	uiRailCacheVer               uint64
	uiRailCacheReady             bool
	railBuildCount               uint64
	uiConnected                  bool
	uiTerminalRetentionSupported bool
	uiConnError                  string
	uiWorkspaces                 []protocol.Workspace
	uiTasks                      []protocol.Task
	uiSessionBindings            map[string]protocol.SessionBinding
	uiOpenTabByTask              map[string]string
	uiOpenTabBySession           map[string]string
	uiAgentTabs                  []protocol.AgentTab
	uiRailTasks                  []railTaskVM
	uiAttentionQueue             []AttentionItem
	uiRecentWorkspaces           []string
	uiActiveTabID string
	uiTaskID      string
	uiSnap                       *protocol.TaskSnapshot
	uiBoard                      []protocol.BoardPost
	uiInbox                      protocol.InboxResponse
	uiDiffs                      []protocol.BranchDiff
	uiProfiles                   []protocol.ProfileView
	uiCandidates                 []protocol.DetectedCLI
	uiProfilesLoaded             bool
	uiProfilesError              string
	uiActivities                 []protocol.WorkerActivityEvent
	uiSessions                   []protocol.PTYSession
	uiTerm                       *terminal.Terminal
	styledTerm                   *terminal.Terminal
	uiConn                       *remotePTYConn
	uiSessionID                  string
	uiResumeIssue                string
	uiResumeForeignSource        string
	uiResumeForeignConvID        string
	uiResumeAttempted            bool
	uiNotice                     string
	uiPendingToasts              []ui.Toast
}

func NewWorkbench(cli *client.Client, workspaceDir, defaultCmd string) *Workbench {
	w := &Workbench{
		client:               cli,
		workspaceDir:         workspaceDir,
		defaultCmd:           defaultCmd,
		railW:                defaultRailWidth,
		inspectorWidth:       defaultInspectorWidth,
		mdOpts:            markdown.Options{WrapCode: true},
		inspectorOverride:  make(map[string]bool),
		uiSessionBindings:  make(map[string]protocol.SessionBinding),
		uiOpenTabByTask:    make(map[string]string),
		uiOpenTabBySession: make(map[string]string),
		workerConsoleDraft:   make(map[string]string),
		boardDrafts:          make(map[string]string),
		switchChoice:         make(map[string]string),
		replyDrafts:          make(map[string]string),
		retryDrafts:          make(map[string]string),
		permRawOpen:          make(map[string]*bool),
		diffCache:            make(map[string]cachedParsedDiff),
		diffFileOpen:         make(map[string]*bool),
		workerDetailsOpen:    make(map[string]*bool),
		trayReplyDrafts:      make(map[string]string),
		review: reviewActions{
			repliesPending:       make(map[string]bool),
			mergeAuthPending:     make(map[string]bool),
			mergesPending:        make(map[string]bool),
			taskLifecyclePending: make(map[string]bool),
			permsPending:         make(map[string]bool),
			workerOpsPending:     make(map[string]bool),
		},
		store: workbenchStore{
			sessionBindings: make(map[string]protocol.SessionBinding),
			snapshots:       make(map[string]protocol.TaskSnapshot),
			boards:         make(map[string][]protocol.BoardPost),
			inboxes:        make(map[string]protocol.InboxResponse),
			diffs:          make(map[string][]protocol.BranchDiff),
			profiles:       make(map[string]taskProfileList),
			activities:     make(map[string][]protocol.WorkerActivityEvent),
			ptyActivities:  make(map[string]protocol.PTYActivity),
			escalations:    make(map[string]int64),
			prevMode:       make(map[string]protocol.ApprovalMode),
			termPool:       make(map[string]*cachedTerminal),
			resumeAttempts: make(map[string]terminalResumeAttempt),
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

func (w *Workbench) SetTrayHooks(dismiss func(), openWorkbench func(trayWorkbenchTarget)) {
	w.mu.Lock()
	w.trayDismissFn = dismiss
	w.trayOpenWorkbenchFn = openWorkbench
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

func (w *Workbench) sendNotificationDedup(id, dedupKey, title, subtitle, body string) {
	w.mu.Lock()
	if dedupKey != "" {
		if w.notifiedKeys == nil {
			w.notifiedKeys = make(map[string]bool)
		}
		if w.notifiedKeys[dedupKey] {
			w.mu.Unlock()
			return
		}
		w.notifiedKeys[dedupKey] = true
		if len(w.notifiedKeys) > 512 {
			clear(w.notifiedKeys)
			w.notifiedKeys[dedupKey] = true
		}
	}
	fn := w.notifyFn
	w.mu.Unlock()
	if fn != nil {
		fn(id, title, subtitle, body)
	}
}

func (w *Workbench) FocusTrayTask(taskID string) {
	w.mu.Lock()
	w.trayFocusTaskID = strings.TrimSpace(taskID)
	w.store.bump()
	w.mu.Unlock()
	w.requestRedraw()
}

func (w *Workbench) pushToast(msg string, toast ui.Toast) {
	w.mu.Lock()
	w.store.lastNotice = msg
	if strings.TrimSpace(toast.Title) != "" {
		w.store.pendingToasts = append(w.store.pendingToasts, toast)
	}
	w.mu.Unlock()
	w.requestRedraw()
}

func (w *Workbench) setNotice(msg string) {
	w.pushToast(msg, ui.Toast{ID: msg, Title: msg})
}

func (w *Workbench) setToastAction(msg, actionLabel string, action func()) {
	w.pushToast(msg, ui.Toast{ID: msg, Title: msg, Timeout: 8 * time.Second, Action: actionLabel, OnAction: action})
}

// SelectTaskByID focuses taskID when launched or activated via CLI `swarx open`.
func (w *Workbench) SelectTaskByID(taskID string) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" {
		return
	}
	w.focusWorkbenchTarget(trayWorkbenchTarget{TaskID: taskID})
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

	tasks, activeID, _, err := w.refreshTaskList(ctx)
	if err != nil {
		w.setNotice(fmt.Sprintf("读取对话列表失败: %v", err))
		return err
	}

	var agentTabs []protocol.AgentTab
	var activeTabID string
	if tabsResp, tabsErr := w.client.ListAgentTabs(ctx, "", false); tabsErr == nil && tabsResp != nil {
		agentTabs = tabsResp.Tabs
	} else if tabsErr != nil && !protocol.IsCode(tabsErr, protocol.ErrNotFound) {
		w.setNotice(fmt.Sprintf("读取 Agent 标签失败: %v", tabsErr))
	}

	var ptySessions []protocol.PTYSession
	var ptyLoaded bool
	if ptyResp, pErr := w.client.ListPTYSessions(ctx, client.ListPTYFilter{}); pErr == nil && ptyResp != nil {
		ptySessions = ptyResp.Sessions
		ptyLoaded = true
	}

	w.mu.Lock()
	w.store.connected = true
	w.store.connError = ""
	if health != nil {
		w.store.daemonInfo = *health
	}
	w.store.agentTabs = slices.Clone(agentTabs)
	activeID = w.store.activeTaskID
	w.store.adoptAttachedTaskTab()
	if w.store.activeTabID != "" {
		foundTab := false
		for _, tab := range w.store.agentTabs {
			if tab.ID == w.store.activeTabID {
				foundTab = true
				activeID = w.store.taskIDForTabLocked(tab)
				w.store.activeTaskID = activeID
				break
			}
		}
		if !foundTab {
			w.store.activeTabID = ""
		}
	}
	if w.store.activeTabID == "" && w.store.reviewTaskID == "" && len(w.store.agentTabs) > 0 {
		for _, tab := range w.store.agentTabs {
			if !tab.Archived {
				w.store.activeTabID = tab.ID
				activeID = w.store.taskIDForTabLocked(tab)
				w.store.activeTaskID = activeID
				break
			}
		}
	}
	if w.store.activeTabID == "" {
		if w.store.reviewTaskID != "" && w.store.taskExistsLocked(w.store.reviewTaskID) {
			activeID = w.store.reviewTaskID
			w.store.activeTaskID = activeID
		} else {
			w.store.reviewTaskID = ""
			activeID = ""
			w.store.activeTaskID = ""
		}
	}
	activeTabID = w.store.activeTabID
	if ptyLoaded {
		w.store.setPTYSessions(ptySessions)
	}
	w.refreshNativeSessionTitlesLocked()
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
				fetchDiff := !t.Status.Closed() || t.ID == activeID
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
	if activeTabID != "" {
		_ = w.EnsureTabPTYAttached(ctx, activeTabID)
	} else if activeID != "" {
		_ = w.EnsurePTYAttached(ctx, activeID)
	}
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
	w.mu.Lock()
	listRevision := w.store.listRevision
	w.mu.Unlock()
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
	// A list refresh can archive or remove this task while its board and diff load.
	index := slices.IndexFunc(w.store.tasks, func(t protocol.Task) bool { return t.ID == taskID })
	if index >= 0 {
		snap.Task.Archived = w.store.tasks[index].Archived
	} else if listRevision != w.store.listRevision {
		w.mu.Unlock()
		return nil
	}
	previous := w.store.snapshots[taskID]
	bindingChanged := !sameResumeBinding(previous.SessionBinding, snap.SessionBinding)
	if bindingChanged {
		delete(w.store.resumeAttempts, taskID)
	}
	w.store.snapshots[taskID] = snap
	if snap.SessionBinding != nil {
		w.store.sessionBindings[taskID] = *snap.SessionBinding
	} else {
		delete(w.store.sessionBindings, taskID)
	}
	w.store.boards[taskID] = boardPosts
	w.store.inboxes[taskID] = inbox
	if fetchDiff && diffErr == nil && diffResp != nil {
		w.store.diffs[taskID] = visibleDiffs(diffResp.Diffs)
	}
	if len(snap.RecentActivities) > 0 {
		w.store.activities[taskID] = mergeWorkerActivities(w.store.activities[taskID], snap.RecentActivities)
	}
	w.store.rememberTask(snap.Task)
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
	restoreNewBinding := bindingChanged && canAutoResumeTask(snap) && w.store.activeTaskID == taskID && !w.store.windowClosed
	w.store.bump()
	w.mu.Unlock()
	w.requestRedraw()
	if restoreNewBinding {
		return w.EnsurePTYAttached(ctx, taskID)
	}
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
	go w.runNativeSessionTitleRefresh(ctx)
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
	case protocol.StreamTaskListUpdated:
		w.runAction(func(ctx context.Context) {
			if err := w.refreshSidebar(ctx); err != nil {
				w.setNotice(fmt.Sprintf("刷新对话列表失败：%v", err))
			}
		})
	case protocol.StreamPTYUpdated:
		go func() {
			rctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			w.ptyMu.Lock()
			defer w.ptyMu.Unlock()
			_, _ = w.refreshPTYSessionsLocked(rctx)
		}()
	case protocol.StreamPTYActivity:
		var act protocol.PTYActivity
		if json.Unmarshal(ev.Payload, &act) == nil && act.SessionID != "" {
			var refreshTaskID string
			w.mu.Lock()
			if !w.store.updatePTYActivity(act) {
				w.mu.Unlock()
				return
			}
			for i := range w.store.ptySessions {
				if w.store.ptySessions[i].ID == act.SessionID {
					actCopy := act
					w.store.ptySessions[i].Activity = &actCopy
				}
			}
			if act.AGYContext != nil {
				for _, tab := range w.store.agentTabs {
					if tab.ID == w.store.activeTabID && tab.PTYSessionID == act.SessionID {
						w.store.activeTaskID = w.store.taskIDForTabLocked(tab)
						break
					}
				}
			}
			if act.ForegroundSessionID != "" {
				if tid := w.store.taskIDForSessionLocked(act.ForegroundProvider, act.ForegroundSessionID); tid != "" {
					if _, loaded := w.store.snapshots[tid]; !loaded {
						refreshTaskID = tid
					}
				}
			}
			w.refreshNativeSessionTitlesLocked()
			w.store.bump()
			w.mu.Unlock()
			if refreshTaskID != "" {
				w.refreshStreamTask(ctx, refreshTaskID)
			}
			w.requestRedraw()
		}
	case protocol.StreamTabUpdated:
		var tab protocol.AgentTab
		if json.Unmarshal(ev.Payload, &tab) == nil && tab.ID != "" {
			w.mu.Lock()
			w.store.upsertAgentTab(tab)
			w.store.adoptAttachedTaskTab()
			active := w.store.activeTabID == tab.ID
			resolvedTaskID := w.store.taskIDForTabLocked(tab)
			needsAttach := active && tab.TerminalStatus == protocol.PTYRunning &&
				(w.store.attachedSessionID != tab.PTYSessionID || !w.store.attachedConn.isOpen())
			if active {
				w.store.activeTaskID = resolvedTaskID
			}
			w.refreshNativeSessionTitlesLocked()
			w.store.bump()
			w.mu.Unlock()
			if resolvedTaskID != "" {
				w.refreshStreamTask(ctx, resolvedTaskID)
			}
			if needsAttach {
				w.runAction(func(ctx context.Context) {
					_ = w.EnsureTabPTYAttached(ctx, tab.ID)
				})
			}
			w.requestRedraw()
		}
	case protocol.StreamTabDeleted:
		var payload struct {
			ID    string `json:"id"`
			TabID string `json:"tab_id"`
		}
		if json.Unmarshal(ev.Payload, &payload) == nil {
			if payload.TabID == "" {
				payload.TabID = payload.ID
			}
			if payload.TabID == "" {
				return
			}
			w.mu.Lock()
			w.store.removeAgentTab(payload.TabID)
			if w.store.activeTabID == payload.TabID {
				w.store.activeTabID = ""
				if len(w.store.agentTabs) > 0 {
					w.store.activeTabID = w.store.agentTabs[0].ID
					w.store.activeTaskID = w.store.agentTabs[0].ActiveTaskID
				}
			}
			w.refreshNativeSessionTitlesLocked()
			w.store.bump()
			w.mu.Unlock()
			w.requestRedraw()
		}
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
			w.refreshStreamTask(ctx, ev.TaskID)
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
		w.runTimeout(ctx, 5*time.Second, func(rctx context.Context) {
			if targetTaskID != "" {
				_ = w.refreshSidebar(rctx)
				_ = w.RefreshTask(rctx, targetTaskID)
			} else {
				_ = w.RefreshAll(rctx)
			}
		})
	case protocol.StreamPermissionUpdated:
		var perm protocol.PermissionRequest
		if json.Unmarshal(ev.Payload, &perm) == nil && perm.Decision == protocol.DecisionPending {
			nid, dedup := "perm:"+perm.TaskID, "perm:"+perm.TaskID+":"+perm.ID
			if perm.TaskID == "" {
				nid, dedup = "perm-"+perm.ID, "perm-"+perm.ID
			}
			w.sendNotificationDedup(nid, dedup, "Swarx 权限待确认", perm.ToolName, perm.CommandOrPath)
		}
		if ev.TaskID != "" {
			w.refreshStreamTask(ctx, ev.TaskID)
		}
	default:
		w.runTimeout(ctx, 5*time.Second, func(rctx context.Context) {
			if ev.TaskID != "" {
				_ = w.RefreshTask(rctx, ev.TaskID)
			} else {
				_ = w.RefreshAll(rctx)
			}
		})
	}
}

func (w *Workbench) runTimeout(ctx context.Context, d time.Duration, fn func(context.Context)) {
	go func() {
		rctx, cancel := context.WithTimeout(ctx, d)
		defer cancel()
		fn(rctx)
	}()
}

func (w *Workbench) refreshStreamTask(ctx context.Context, taskID string) {
	w.runTimeout(ctx, 5*time.Second, func(rctx context.Context) { _ = w.RefreshTask(rctx, taskID) })
}

var waitEventNotifications = map[protocol.WaitEventType]struct{ prefix, title string }{
	protocol.EventClarificationRequested: {"clarify:", "Swarx 设计问题待答复"},
	protocol.EventReworkEscalated:        {"rework:", "Swarx 返工熔断升级"},
	protocol.EventMergeConflict:          {"merge:", "Swarx 合并暂停"},
	protocol.EventReadyForLead:           {"ready:", "Swarx 验证通过待终审"},
	protocol.EventMonitorPing:            {"monitor:", "Swarx 任务静默提醒"},
}

func (w *Workbench) notifyWaitEvent(we protocol.WaitEvent) {
	seqKey := fmt.Sprintf("%s:%s:%d", we.Type, we.TaskID, we.Seq)
	if we.Type == protocol.EventPermissionRequested {
		body, dedup := we.Summary, seqKey
		if we.Permission != nil {
			body = fmt.Sprintf("%s: %s", we.Permission.ToolName, we.Permission.CommandOrPath)
			if we.Permission.ID != "" {
				dedup = "perm:" + we.TaskID + ":" + we.Permission.ID
			}
		}
		w.sendNotificationDedup("perm:"+we.TaskID, dedup, "Swarx 权限审批", we.WorkerName, body)
		return
	}
	if spec, ok := waitEventNotifications[we.Type]; ok {
		sub := we.WorkerName
		if we.Type == protocol.EventMonitorPing {
			sub = protocol.MemberMonitor
		}
		w.sendNotificationDedup(spec.prefix+we.TaskID, seqKey, spec.title, sub, we.Summary)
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
	w.uiTerminalRetentionSupported = w.store.daemonInfo.TerminalRetentionSupported
	w.uiConnError = w.store.connError
	w.uiNotice = w.store.lastNotice

	ver := w.store.version
	activeTabID := w.store.activeTabID
	activeID := ""
	var activeTab *protocol.AgentTab
	if activeTabID != "" {
		for _, tab := range w.store.agentTabs {
			if tab.ID == activeTabID {
				tabCopy := tab
				activeTab = &tabCopy
				activeID = w.store.taskIDForTabLocked(tab)
				break
			}
		}
		if activeTab == nil {
			activeTabID = ""
		}
	}
	if activeTab == nil && w.store.reviewTaskID != "" && w.store.taskExistsLocked(w.store.reviewTaskID) {
		activeID = w.store.reviewTaskID
	}

	w.uiTerm, w.uiConn, w.uiSessionID = nil, nil, ""
	if w.store.attachedConn.isOpen() && activeTabID != "" && w.store.attachedTabID == activeTabID {
		w.uiTerm = w.store.attachedTerm
		w.uiConn = w.store.attachedConn
		w.uiSessionID = w.store.attachedSessionID
	}
	w.uiResumeIssue = ""
	w.uiResumeForeignSource = ""
	w.uiResumeForeignConvID = ""
	w.uiResumeAttempted = false
	if activeID != "" {
		if issue, ok := w.store.resumeAttempts[activeID]; ok {
			if sameResumeBinding(w.store.snapshots[activeID].SessionBinding, issue.binding) {
				w.uiResumeIssue = issue.message
				w.uiResumeForeignSource = issue.foreignAppSource
				w.uiResumeForeignConvID = issue.foreignConvID
				w.uiResumeAttempted = true
			}
		}
	}

	railDirty := !w.uiRailCacheReady || w.uiRailCacheVer != ver
	if railDirty {
		matchesSelection := func(ws protocol.Workspace) bool {
			return ws.RootPath == w.selectedWorkspace || ws.ProjectPath == w.selectedWorkspace
		}
		if w.selectedWorkspace != "" && slices.ContainsFunc(w.uiWorkspaces, matchesSelection) &&
			!slices.ContainsFunc(w.store.workspaces, matchesSelection) {
			w.selectedWorkspace = ""
		}
		w.uiWorkspaces = slices.Clone(w.store.workspaces)
		w.uiTasks = slices.Clone(w.store.tasks)
		w.uiSessionBindings = make(map[string]protocol.SessionBinding, len(w.store.sessionBindings))
		for k, v := range w.store.sessionBindings {
			w.uiSessionBindings[k] = v
		}
		if !w.store.sessionBindingsAuthoritative {
			for id, snap := range w.store.snapshots {
				if snap.SessionBinding != nil {
					if _, exists := w.uiSessionBindings[id]; !exists {
						w.uiSessionBindings[id] = *snap.SessionBinding
					}
				}
			}
		}
		w.uiAgentTabs = slices.Clone(w.store.agentTabs)
		w.uiCandidates = slices.Clone(w.store.candidates)
		w.uiSessions = slices.Clone(w.store.ptySessions)

		workspacesByID := make(map[string]protocol.Workspace, len(w.uiWorkspaces))
		for _, ws := range w.uiWorkspaces {
			workspacesByID[ws.ID] = ws
		}
		tasksByID := make(map[string]protocol.Task, len(w.uiTasks))
		for _, task := range w.uiTasks {
			tasksByID[task.ID] = task
		}
		ptyBySessionID := make(map[string]protocol.PTYSession, len(w.uiSessions))
		ptyByTabID := make(map[string]protocol.PTYSession, len(w.uiSessions))
		ptyByTaskID := make(map[string]protocol.PTYSession, len(w.uiSessions))
		for _, s := range w.uiSessions {
			ptyBySessionID[s.ID] = s
			if s.TabID != "" {
				if prev, ok := ptyByTabID[s.TabID]; !ok || (prev.Status != protocol.PTYRunning && s.Status == protocol.PTYRunning) {
					ptyByTabID[s.TabID] = s
				}
			}
			if s.TaskID != "" {
				if prev, ok := ptyByTaskID[s.TaskID]; !ok || (prev.Status != protocol.PTYRunning && s.Status == protocol.PTYRunning) {
					ptyByTaskID[s.TaskID] = s
				}
			}
		}

		var attnQueue []AttentionItem
		seenTaskAttn := make(map[string]bool, len(w.uiTasks))
		recentDirs := make([]string, 0, 3)
		recordRecentDir := func(dir string) {
			root := strings.TrimSpace(dir)
			if root != "" && len(recentDirs) < 3 && !slices.Contains(recentDirs, root) {
				recentDirs = append(recentDirs, root)
			}
		}

		buildTaskMeta := func(task protocol.Task) (snapPtr *protocol.TaskSnapshot, inbox protocol.InboxResponse, branch string, attn *AttentionItem, ws protocol.Workspace) {
			if s, ok := w.store.snapshots[task.ID]; ok {
				snapPtr = &s
				recordRecentDir(s.Workspace.RootPath)
			}
			inbox = w.store.inboxes[task.ID]
			board := w.store.boards[task.ID]
			diffs := w.store.diffs[task.ID]
			branch = taskBranch(snapPtr, diffs)
			escSeq, escFlagged := w.store.escalations[task.ID]
			attn = EvaluateTaskAttention(task, snapPtr, inbox, board, escFlagged, escSeq)
			if attn != nil && !seenTaskAttn[task.ID] {
				seenTaskAttn[task.ID] = true
				attnQueue = append(attnQueue, *attn)
			}
			ws = workspacesByID[task.WorkspaceID]
			if ws.RootPath == "" && snapPtr != nil {
				ws = snapPtr.Workspace
			}
			return snapPtr, inbox, branch, attn, ws
		}

		resolvePTYAndActivity := func(tab *protocol.AgentTab, taskID string) (*protocol.PTYSession, *protocol.PTYActivity) {
			var ptyPtr *protocol.PTYSession
			if tab != nil {
				session, ok := ptyByTabID[tab.ID]
				if tab.PTYSessionID != "" {
					session, ok = ptyBySessionID[tab.PTYSessionID]
				}
				if ok {
					ptyPtr = &session
				}
			}
			if ptyPtr == nil && taskID != "" {
				if session, ok := ptyByTaskID[taskID]; ok && (tab == nil || legacyTaskTerminalForTab(tab, session)) {
					ptyPtr = &session
				}
			}
			if ptyPtr == nil {
				return nil, nil
			}
			if act, ok := w.store.ptyActivities[ptyPtr.ID]; ok {
				return ptyPtr, &act
			}
			return ptyPtr, ptyPtr.Activity
		}

		buildRailRow := func(tab *protocol.AgentTab, task protocol.Task) railTaskVM {
			var ws protocol.Workspace
			var wsPath, branch string
			var snap *protocol.TaskSnapshot
			var inbox *protocol.InboxResponse
			var attention *AttentionItem
			if tab != nil {
				ws = workspacesByID[tab.WorkspaceID]
				wsPath = ws.RootPath
				if wsPath == "" {
					wsPath = strings.TrimSpace(tab.Cwd)
				}
				recordRecentDir(wsPath)
			}
			if task.ID != "" {
				taskSnap, taskInbox, taskBranch, taskAttention, taskWS := buildTaskMeta(task)
				snap, inbox, branch, attention = taskSnap, &taskInbox, taskBranch, taskAttention
				if tab == nil || (ws.RootPath == "" && (tab.WorkspaceID == "" || tab.WorkspaceID == task.WorkspaceID)) {
					ws.ProjectPath = taskWS.ProjectPath
				}
				if wsPath == "" {
					wsPath = taskWS.RootPath
				}
			}
			pty, activity := resolvePTYAndActivity(tab, task.ID)
			foreground := liveForegroundProvider(pty, activity)
			var sessionProvider, sessionTitle string
			if tab != nil && tab.CustomTitle == "" {
				provider, id, _, observed := w.store.liveTabSessionLocked(*tab)
				provider = canonicalSessionProvider(provider)
				if (id != "" || observed) && (foreground == "" || foreground == provider) {
					sessionProvider = provider
					sessionTitle = w.store.nativeSessionTitleLocked(provider, id)
				}
			}
			return railTaskVM{
				Tab:                tab,
				Task:               task,
				WorkspacePath:      wsPath,
				ProjectPath:        ws.ProjectPath,
				Branch:             branch,
				Attention:          attention,
				Visual:             EvaluateAgentTabStatus(pty, activity, snap, inbox),
				ForegroundProvider: foreground,
				SessionProvider:    sessionProvider,
				SessionTitle:       sessionTitle,
			}
		}

		// Left sidebar holds only workbench terminals; externally started tasks
		// never appear as sidebar entries, though their attention items still
		// feed the menu bar tray and native notifications.
		rail := make([]railTaskVM, 0, len(w.uiAgentTabs))
		openByTask := make(map[string]string, len(w.uiAgentTabs))
		openBySession := make(map[string]string, len(w.uiAgentTabs))
		for i := range w.uiAgentTabs {
			tab := w.uiAgentTabs[i]
			if tab.Archived {
				continue
			}
			linkedTaskID := w.store.taskIDForTabLocked(tab)
			if prov, extID, live, _ := w.store.liveTabSessionLocked(tab); live {
				if extID != "" {
					key := canonicalSessionProvider(prov) + ":" + extID
					if _, exists := openBySession[key]; !exists {
						openBySession[key] = tab.ID
					}
					if _, exists := openBySession[":"+extID]; !exists {
						openBySession[":"+extID] = tab.ID
					}
				}
				if linkedTaskID != "" {
					if _, exists := openByTask[linkedTaskID]; !exists {
						openByTask[linkedTaskID] = tab.ID
					}
				}
			}
			task := tasksByID[linkedTaskID]
			tabCopy := tab
			rail = append(rail, buildRailRow(&tabCopy, task))
		}
		for _, task := range w.uiTasks {
			if !task.Archived && !seenTaskAttn[task.ID] {
				_, _, _, _, _ = buildTaskMeta(task)
			}
		}

		slices.SortStableFunc(attnQueue, compareAttentionItems)
		w.uiRailTasks = rail
		w.uiOpenTabByTask = openByTask
		w.uiOpenTabBySession = openBySession
		w.uiAttentionQueue = attnQueue
		w.uiRecentWorkspaces = recentDirs
		w.uiRailCacheVer = ver
		w.uiRailCacheReady = true
		w.railBuildCount++
	}

	selectionChanged := w.uiTaskID != activeID || w.uiActiveTabID != activeTabID
		if w.uiTaskID != "" && w.uiTaskID != activeID &&
		(w.uiActiveTabID == activeTabID || !slices.ContainsFunc(w.uiTasks, func(t protocol.Task) bool { return t.ID == w.uiTaskID && !t.Archived })) {
			w.resetTaskView()
	}
	if railDirty || selectionChanged {
		w.uiActiveTabID = activeTabID
		w.uiTaskID = activeID
		profiles, loaded := w.store.profiles[w.uiTaskID]
		if loaded {
			w.uiProfiles = slices.Clone(profiles.items)
		} else {
			w.uiProfiles = slices.Clone(w.store.baseProfiles)
		}
		w.uiProfilesLoaded, w.uiProfilesError = loaded, profiles.err

		w.uiSnap = nil
		if activeID == "" {
			w.uiBoard, w.uiDiffs, w.uiActivities = nil, nil, nil
			w.uiInbox = protocol.InboxResponse{}
			return
		}
		if snap, ok := w.store.snapshots[activeID]; ok {
			snap.Workers = slices.Clone(snap.Workers)
			snap.MemberCursors = slices.Clone(snap.MemberCursors)
			snap.WorkerStates = slices.Clone(snap.WorkerStates)
			snap.PendingPermissions = slices.Clone(snap.PendingPermissions)
			w.uiSnap = &snap
		}
		w.uiBoard = slices.Clone(w.store.boards[activeID])
		inbox := w.store.inboxes[activeID]
		inbox.UnreadPosts = slices.Clone(inbox.UnreadPosts)
		inbox.PendingPermissions = slices.Clone(inbox.PendingPermissions)
		inbox.WaitingMerge = slices.Clone(inbox.WaitingMerge)
		w.uiInbox = inbox
		w.uiDiffs = slices.Clone(w.store.diffs[activeID])
		w.uiActivities = slices.Clone(w.store.activities[activeID])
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

func (w *Workbench) selectRailEntry(vm railTaskVM) {
	w.focusedWorkerID = ""
	w.boardRecipient = ""
	// Selecting a different collaboration from the rail opens its overview.
	if vm.Task.ID != "" && vm.Task.ID != w.uiTaskID {
		w.sideTab = sideTabBoard
	}
	if vm.Tab != nil && vm.Tab.ID != "" {
		w.selectTab(vm.Tab.ID)
		return
	}
	w.selectTask(vm.Task.ID)
}

// selectTab focuses an AgentTab, clears or updates the active Swarm task binding,
// and attaches its hosted PTY if running.
func (w *Workbench) selectTab(tabID string) {
	if tabID == "" {
		return
	}
	w.mu.Lock()
	var found *protocol.AgentTab
	for _, t := range w.store.agentTabs {
		if t.ID == tabID {
			tCopy := t
			found = &tCopy
			break
		}
	}
	changed := w.store.activeTabID != tabID || w.store.reviewTaskID != ""
	w.store.reviewTaskID = ""
	w.store.activeTabID = tabID
	nextTaskID := ""
	if found != nil {
		nextTaskID = w.store.taskIDForTabLocked(*found)
	}
	w.store.activeTaskID = nextTaskID
	w.store.bump()
	w.mu.Unlock()
	if changed {
		w.resetTaskView()
	}
	w.requestRedraw()
	if w.client == nil {
		return
	}
	w.runAction(func(ctx context.Context) {
		if nextTaskID != "" {
			_ = w.RefreshTask(ctx, nextTaskID)
		}
		_ = w.EnsureTabPTYAttached(ctx, tabID)
	})
}

// selectTask switches the active task and triggers async refresh + PTY attach.
func (w *Workbench) selectTask(taskID string) {
	if taskID == "" {
		return
	}
	w.mu.Lock()
	matchedTabID := ""
	for _, tab := range w.store.agentTabs {
		if tab.ActiveTaskID == taskID && tab.ID == w.store.activeTabID {
			matchedTabID = tab.ID
			break
		}
	}
	if matchedTabID == "" {
		matchedTabID = w.store.onlyTabForTask(taskID)
	}
	changed := w.store.activeTaskID != taskID || w.store.activeTabID != matchedTabID
	if changed && w.store.resumeAttempts[taskID].message == "" {
		delete(w.store.resumeAttempts, taskID)
	}
	w.store.activeTabID = matchedTabID
	w.store.activeTaskID = taskID
	w.store.bump()
	w.mu.Unlock()
	if changed {
		w.resetTaskView()
		w.requestRedraw()
		w.runAction(func(ctx context.Context) {
			_ = w.RefreshTask(ctx, taskID)
			_ = w.EnsurePTYAttached(ctx, taskID)
		})
	}
}

func (w *Workbench) resetTaskView() {
	w.focusedWorkerID = ""
	w.boardRecipient = ""
	w.boardScroll.Y = 0
	w.boardScrollTaskID = ""
	w.boardScrollCount = 0
	w.highlightedBoardSeq = 0
	w.jumpBoardSeq = 0
	w.diffRejectDraft = ""
	w.diffRawPatch = ""
	w.termFindOpen = false
	w.termLastQuery = ""
}

// openHistoricalTask switches directly to an open workbench terminal already
// running this task's agent session, or opens a new terminal resuming that
// recorded agent session and links the task for the right inspector.
func (w *Workbench) openHistoricalTask(task protocol.Task, openInspector bool) {
	if task.ID == "" {
		return
	}
	w.cmdPalette.open = false
	w.policyPopoverOpen = false
	w.page = pageWorkbench

	w.mu.Lock()
	binding := w.store.bindingForTaskLocked(task.ID)
	existing := w.store.openTabForTaskOrSessionLocked(task.ID, binding)
	wsPath := w.resolveTaskWorkspacePathLocked(task, binding)
	w.mu.Unlock()

	if existing != nil {
		w.selectTab(existing.ID)
		if openInspector {
			w.sideTab = sideTabBoard
			w.inspectorOverride[task.ID] = true
		}
		w.focusTerminal = true
		w.requestRedraw()
		return
	}
	if binding == nil || len(binding.ResumeArgv) == 0 {
		w.setNotice("该历史任务未记录 Agent 会话，无法恢复")
		w.requestRedraw()
		return
	}
	w.resumeTaskInNewTab(task, *binding, wsPath, openInspector, nil)
}

func (w *Workbench) resolveTaskWorkspacePathLocked(task protocol.Task, binding *protocol.SessionBinding) string {
	if binding != nil && strings.TrimSpace(binding.Cwd) != "" {
		return strings.TrimSpace(binding.Cwd)
	}
	for _, ws := range w.store.workspaces {
		if ws.ID == task.WorkspaceID && strings.TrimSpace(ws.RootPath) != "" {
			return strings.TrimSpace(ws.RootPath)
		}
	}
	if snap, ok := w.store.snapshots[task.ID]; ok && strings.TrimSpace(snap.Workspace.RootPath) != "" {
		return strings.TrimSpace(snap.Workspace.RootPath)
	}
	return ""
}

func (w *Workbench) resumeTaskInNewTab(task protocol.Task, binding protocol.SessionBinding, wsPath string, openInspector bool, target *trayWorkbenchTarget) {
	if wsPath == "" {
		wsPath = w.activeWorkspacePath()
	}
	title := strings.TrimSpace(task.Title)
	if title == "" {
		title = formatAgentName(binding.Provider)
	}
	argv := slices.Clone(binding.ResumeArgv)
	req := protocol.CreateAgentTabRequest{
		WorkspacePath:     wsPath,
		Title:             title,
		Provider:          binding.Provider,
		Cwd:               wsPath,
		ExternalSessionID: binding.ExternalSessionID,
		ResumeArgv:        argv,
		ActiveTaskID:      task.ID,
	}
	if openInspector {
		if target != nil && target.Tab != nil && *target.Tab >= sideTabBoard && *target.Tab <= sideTabDiff {
			w.sideTab = *target.Tab
		} else {
			w.sideTab = sideTabBoard
		}
		w.inspectorOverride[task.ID] = true
	}
	if w.client == nil {
		return
	}
	w.runAction(func(ctx context.Context) {
		tab, err := w.createAndOpenAgentTab(ctx, req, argv)
		if tab == nil {
			if attempt, ok := resumeAttemptForError(&binding, err); ok {
				_ = w.RefreshTask(ctx, task.ID)
				w.mutateStore(func() {
					if snap, exists := w.store.snapshots[task.ID]; exists && snap.SessionBinding != nil {
						attempt.binding = snap.SessionBinding
					}
					w.store.resumeAttempts[task.ID] = attempt
					w.store.activeTabID = ""
					w.store.activeTaskID = task.ID
					w.store.reviewTaskID = task.ID
				})
				w.postUI(func() {
					w.selectedWorkspace = wsPath
					w.focusedWorkerID = ""
					if openInspector {
						if target != nil && target.Tab != nil && *target.Tab >= sideTabBoard && *target.Tab <= sideTabDiff {
							w.sideTab = *target.Tab
						} else {
							w.sideTab = sideTabBoard
						}
						w.inspectorOverride[task.ID] = true
					}
					w.requestRedraw()
				})
				return
			}
			w.postUI(func() {
				w.setNotice(fmt.Sprintf("恢复历史任务会话失败：%v", err))
			})
			return
		}
		_ = w.RefreshTask(ctx, task.ID)
		w.postUI(func() {
			w.selectedWorkspace = wsPath
			w.focusedWorkerID = ""
			if target != nil {
				if target.Tab != nil && *target.Tab >= sideTabBoard && *target.Tab <= sideTabDiff {
					w.sideTab = *target.Tab
				}
				w.inspectorOverride[task.ID] = true
				w.focusedWorkerID = target.WorkerID
				if target.Merge != nil {
					w.showMergeDiff(task.ID, *target.Merge)
				}
			}
			w.focusTerminal = true
			if err != nil {
				w.setNotice(fmt.Sprintf("已创建终端，%v", err))
			} else {
				w.setNotice("已恢复历史会话：" + title)
			}
		})
	})
}

func (w *Workbench) openAGYForManualImport(taskID string, binding protocol.SessionBinding, foreignConvID string) {
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(foreignConvID) == "" || w.client == nil {
		return
	}
	w.mu.Lock()
	var task protocol.Task
	var wsPath string
	if snap, ok := w.store.snapshots[taskID]; ok {
		task = snap.Task
		wsPath = w.resolveTaskWorkspacePathLocked(task, &binding)
	}
	if wsPath == "" {
		wsPath = strings.TrimSpace(binding.Cwd)
	}
	w.mu.Unlock()
	if wsPath == "" {
		wsPath = w.activeWorkspacePath()
	}
	title := strings.TrimSpace(task.Title)
	if title == "" {
		title = formatAgentName(protocol.AgentAntigravity)
	}
	argv := []string{protocol.AgentAntigravity}
	if slices.Contains(binding.ResumeArgv, "--dangerously-skip-permissions") {
		argv = append(argv, "--dangerously-skip-permissions")
	}
	req := protocol.CreateAgentTabRequest{
		WorkspacePath: wsPath,
		Title:         title,
		Provider:      protocol.AgentAntigravity,
		Cwd:           wsPath,
		ActiveTaskID:  taskID,
	}
	w.runAction(func(ctx context.Context) {
		tab, err := w.createAndOpenAgentTabWithImport(ctx, req, argv, foreignConvID)
		if tab == nil {
			w.postUI(func() {
				w.setNotice(fmt.Sprintf("打开 AGY 失败：%v", err))
			})
			return
		}
		_ = w.RefreshTask(ctx, taskID)
		w.postUI(func() {
			w.selectedWorkspace = wsPath
			w.focusedWorkerID = ""
			w.focusTerminal = true
			if err != nil {
				w.setNotice(fmt.Sprintf("已创建终端，%v", err))
			}
		})
	})
}

// jumpToAttention switches to the blocked task's terminal (or opens its
// inspector/resumes its recorded session) and focuses the exact action tab.
func (w *Workbench) jumpToAttention(item AttentionItem) {
	tab := item.TargetTab
	w.focusWorkbenchTarget(trayWorkbenchTarget{TaskID: item.TaskID, Tab: &tab})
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
	return len(w.uiAgentTabs) > 0 || len(w.uiTasks) > 0 || len(w.uiWorkspaces) > 0 || w.uiTerm != nil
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
	if tab := w.activeAgentTab(); tab != nil {
		topTitle = "Swarx · " + w.visibleTabTitle(*tab)
	} else if w.uiSnap != nil && w.uiSnap.Task.Title != "" {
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

func (w *Workbench) railRowForTab(id string) *railTaskVM {
	for i := range w.uiRailTasks {
		row := &w.uiRailTasks[i]
		if row.Tab != nil && row.Tab.ID == id {
			return row
		}
	}
	return nil
}

func (w *Workbench) visibleTabTitle(tab protocol.AgentTab) string {
	if row := w.railRowForTab(tab.ID); row != nil {
		return row.displayTitle()
	}
	return cmp.Or(tab.CustomTitle, tab.Title)
}

func (w *Workbench) activeAgentTab() *protocol.AgentTab {
	if w.uiActiveTabID == "" {
		return nil
	}
	for i := range w.uiAgentTabs {
		if w.uiAgentTabs[i].ID == w.uiActiveTabID {
			t := w.uiAgentTabs[i]
			return &t
		}
	}
	return nil
}

func (w *Workbench) inspectorKey() string {
	if w.uiTaskID != "" {
		return w.uiTaskID
	}
	if tab := w.activeAgentTab(); tab != nil {
		return "tab:" + tab.ID
	}
	return "workbench"
}

func (w *Workbench) shouldShowInspector() bool {
	if shown, ok := w.inspectorOverride[w.inspectorKey()]; ok {
		return shown
	}
	if w.uiTaskID == "" {
		return false
	}
	if w.uiSnap != nil && len(w.uiSnap.Workers) > 0 {
		return true
	}
	return w.collectTriageData(nil).total > 0
}

// View renders project conversations, the selected terminal, and its optional Swarm panel.
func (w *Workbench) View(c *ui.Context) {
	w.applyUIActions()
	w.syncUIState()
	inspecting := w.page == pageWorkbench && w.shouldShowInspector()
	w.syncFileBrowser(inspecting && w.sideTab == sideTabFiles, w.inspectorWorkspace())
	w.syncProjectDiff(inspecting && w.sideTab != sideTabFiles && w.uiTaskID == "")
	if inspecting && w.uiSnap != nil && w.sideTab == sideTabDiff {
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

	p := applySwarxTheme(c)
	t := c.Theme()
	mdTheme := swarxMarkdownTheme(t, p)
	w.mdOpts.Theme = mdTheme
	w.boardMDOpts.Theme = mdTheme
	if w.uiTerm != nil && w.styledTerm != w.uiTerm {
		w.uiTerm.SetTheme(swarxLightTerminal, swarxDarkTerminal)
		w.styledTerm = w.uiTerm
	}

	rootCol := ui.Column(c).Fill()
	if !c.Vibrancy() {
		rootCol.Background(t.Background)
	}
	rootCol.Children(func() {
		var toastInset float32

		if !w.uiConnected {
			w.renderReconnectBanner(c)
		}

		if !w.hasWorkspaceView() && w.page != pageWorkbench {
			switch w.page {
			case pageNewTask:
				w.renderConversationComposer(c)
			case pageMember:
				w.renderMemberComposer(c)
			case pageProfiles:
				w.renderProfileEditor(c)
			}
		} else {
			ui.Split(c, &w.railW, func() {
				w.renderLeftRail(c)
			}, func() {
				ui.Column(c.Key("workspace-main")).Fill().Background(t.Background).Children(func() {
					w.renderWorkspaceBar(c, p)
					ui.Box(c.Key("workspace-content")).Grow(1).MinHeight(0).FillWidth().Children(func() {
						toastInset = w.renderWorkspaceSplit(c, p, func() {
							if w.uiTaskID == "" && w.uiActiveTabID == "" {
								ui.Box(c.Key("empty-workbench")).Fill().DragWindow()
							} else if focused := w.focusedWorker(); focused != nil && w.page == pageWorkbench {
								w.renderWorkerConsolePane(c, *focused)
							} else {
								w.renderTerminalPane(c)
							}
						})
					})
				})
			}).SplitReset(defaultRailWidth).Grow(1).FillWidth()

			if w.page != pageWorkbench {
				pageOpen := true
				modalW := float32(620)
				if w.page == pageProfiles {
					modalW = 660
				}
				swarxGlassModal(c, "page-modal", p, &pageOpen, modalW, func() {
					ui.Column(c.Key(fmt.Sprintf("page-modal-box-%d", w.page))).FillWidth().MaxHeight(680).Children(func() {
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
		w.renderCompletionDialog(c)
		w.renderConfirmDialog(c)
		w.renderUpdateDialog(c)
		w.renderToastViewport(c, toastInset)
	})
}

func (w *Workbench) renderWorkspaceSplit(c *ui.Context, p swarxPalette, renderCenter func()) float32 {
	t := c.Theme()
	const (
		minCenterWidth = 40
		splitInset     = 6
		splitGap       = 2
		dividerWidth   = 1
	)

	wasResizing := w.inspectorResizing
	w.inspectorResizing = false
	previousWidth := w.inspectorWidth
	splitRow := ui.Row(c.Key("workspace-split")).Fill().AlignItems(ui.Stretch).
		Padding(splitInset).Gap(splitGap).Clip()
	var toastInset float32
	splitRow.Children(func() {
		center := ui.Column(c.Key("center-pane")).FillHeight().Basis(0).Grow(1).MinWidth(minCenterWidth).
			Background(t.Background).Radius(8).Border(1, p.Hairline).Clip()
		if center.FocusWithin() {
			center.BorderColor(t.Accent.Alpha(0.55))
		}
		center.Children(renderCenter)

		if !w.shouldShowInspector() {
			return
		}

		div := ui.Box(c.Key("workspace-split-div")).
			Width(dividerWidth).FillHeight().Shrink(0).
			Focusable().Role(ui.RoleSplitter).Label("调整侧栏宽度").
			ZIndex(2)
		var handleHovered, reset bool
		var resize float32
		div.Children(func() {
			handle := ui.Box(c.Key("workspace-split-handle")).
				Absolute().Top(0).Bottom(0).Left(-3).Width(7).
				Cursor(ui.CursorResizeEW)
			dx, _, held := handle.Dragged()
			w.inspectorResizing = held
			handleHovered = handle.Hovered()
			reset = handle.DoubleClicked()
			if held {
				resize = -dx
			}
		})
		if div.Focused() {
			if div.Shortcut(0, ui.KeyLeft) {
				resize += 10
			}
			if div.Shortcut(0, ui.KeyRight) {
				resize -= 10
			}
		}

		totalWidth := splitRow.LayoutBounds().W
		if reset {
			w.inspectorWidth = defaultInspectorWidth
		} else if resize != 0 {
			maxWidth := float32(maxInspectorWidth)
			if totalWidth > 0 {
				maxWidth = min(maxWidth, totalWidth-2*splitInset-2*splitGap-dividerWidth-minCenterWidth)
			}
			if maxWidth >= minInspectorWidth {
				shownWidth := min(w.inspectorWidth, maxWidth)
				newWidth := max(minInspectorWidth, min(maxWidth, shownWidth+resize))
				if newWidth != shownWidth {
					w.inspectorWidth = newWidth
				}
			}
		}

		divCol := ui.Transparent
		if w.inspectorResizing || handleHovered || div.Focused() {
			divCol = t.Accent
		}
		div.Background(swarxAnimateColor(c, div, "split-div-col", divCol))

		// Keep notifications over the terminal so the inspector's dock stays interactive.
		toastInset = splitInset + 2*splitGap + dividerWidth + w.inspectorWidth
		if totalWidth > 0 {
			toastInset = min(toastInset, totalWidth-splitInset-minCenterWidth)
		}
		ui.Column(c.Key("side-panel-slot")).
			Width(w.inspectorWidth).Shrink(1).FillHeight().Radius(8).Border(1, p.Hairline).Clip().
			ZIndex(1).Transition(swarxInspectorSlideTransition()).
			Children(func() {
				w.renderSidePanel(c)
			})
	})
	if previousWidth != w.inspectorWidth || wasResizing && !w.inspectorResizing {
		w.maybeSavePrefs()
		w.requestRedraw()
	}
	return toastInset
}

func (w *Workbench) renderToastViewport(c *ui.Context, rightInset float32) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	shadowAlpha := float32(0.14)
	if p.Dark {
		shadowAlpha = 0.28
	}
	ui.ToastViewportBase(c, func(viewport ui.Element, toasts []ui.Toast) {
		viewport.Right(max(0, rightInset)).Padding(12, 16, 36, 16).AlignItems(ui.End).Gap(8)
		for _, ts := range toasts {
			tp := ui.ToastBase(c, ts)
			box := tp.Root.Row().AlignItems(ui.Center).Gap(10).Padding(10, 14).Radius(10).
				MaxWidth(420).Background(p.CardBg)
			swarxSpecularBorder(box, p)
			box.Shadow(0, 10, 28, 0, ui.RGBA(0, 0, 0, shadowAlpha))
			box.Transition(swarxToastTransition())
			box.Children(func() {
				if ts.Description == "" {
					ui.Text(c, ts.Title).FontSize(12).TextColor(t.Text).Wrap()
				} else {
					ui.Column(c).Gap(2).Grow(1).Children(func() {
						ui.Text(c, ts.Title).FontWeight(600).FontSize(12).TextColor(t.Text)
						ui.Text(c, ts.Description).FontSize(11).TextColor(t.TextMuted).Wrap()
					})
				}
				if ts.Action != "" {
					actBtn := tp.ActionButton().Padding(4, 10).Radius(6)
					actBg := p.AccentTint
					if actBtn.Pressed() {
						actBg = t.Accent.Alpha(0.26)
					} else if actBtn.Hovered() {
						actBg = t.Accent.Alpha(0.20)
					}
					actBtn.Background(swarxAnimateColor(c, actBtn, "toast-act-bg", actBg))
					swarxApplyPressScale(c, actBtn)
					actBtn.Children(func() {
						ui.Text(c, ts.Action).FontSize(11).FontWeight(500).TextColor(t.Accent).SingleLine()
					})
				}
				closeBtn := tp.CloseButton().Label("关闭提示").Size(24, 24).Justify(ui.Center).AlignItems(ui.Center).Radius(6)
				closeFg := swarxGhostButtonColors(c, p, closeBtn, false)
				closeBtn.Children(func() { ui.Icon(c, iconClose).FontSize(13).TextColor(closeFg) })
			})
		}
	})
}

func (w *Workbench) renderReconnectBanner(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	msg := "尚未连接到 swarxd 守护进程"
	if strings.TrimSpace(w.uiConnError) != "" {
		msg += "：" + w.uiConnError
	}
	leftPad := float32(12)
	if bar := c.TitleBar(); bar.Left > leftPad {
		leftPad = bar.Left
	}
	ui.Row(c.Key("reconnect-banner")).Padding(7, 12, 7, leftPad).Gap(8).AlignItems(ui.Center).
		Background(p.DangerTint).BorderWidth(0, 0, 1, 0).BorderColor(t.Danger.Alpha(0.25)).FillWidth().
		Transition(swarxBannerTransition()).Children(func() {
		ui.Icon(c, iconAlert).FontSize(14).TextColor(t.Danger).Shrink(0)
		ui.Text(c, msg).FontSize(12).TextColor(t.Text).SingleLine().Grow(1)
		if swarxIconLabel(c, swarxSecondaryButton(c.Key("reconnect-btn"), p, "").Padding(3, 10).Radius(6).Border(1, p.Hairline), iconRefresh, 12, "立即重连", t.Danger, 500).Clicked() {
			w.runAction(func(ctx context.Context) { _ = w.RefreshAll(ctx) })
		}
	})
}

type railStatusSection struct {
	Key   string
	Title string
	LED   swarxLEDState
	Items []railTaskVM
}

func groupRailTerminals(rows []railTaskVM) []railStatusSection {
	var needsYou, working, idle []railTaskVM
	needsYouDanger := false
	for _, vm := range rows {
		switch {
		case vm.Visual.Status == protocol.AgentTabError || vm.Visual.Status == protocol.AgentTabWaiting || vm.Attention != nil:
			if vm.Visual.Status == protocol.AgentTabError || (vm.Attention != nil && vm.Attention.Severity == SeverityDanger) {
				needsYouDanger = true
			}
			needsYou = append(needsYou, vm)
		case vm.Visual.Status == protocol.AgentTabWorking:
			working = append(working, vm)
		default:
			idle = append(idle, vm)
		}
	}
	sortStable := func(list []railTaskVM) {
		slices.SortStableFunc(list, func(a, b railTaskVM) int {
			if a.Tab != nil && b.Tab != nil {
				if order := a.Tab.CreatedAt.Compare(b.Tab.CreatedAt); order != 0 {
					return order
				}
				return strings.Compare(a.Tab.ID, b.Tab.ID)
			}
			return strings.Compare(a.railID(), b.railID())
		})
	}
	slices.SortStableFunc(needsYou, func(a, b railTaskVM) int {
		aErr := a.Visual.Status == protocol.AgentTabError || (a.Attention != nil && a.Attention.Severity == SeverityDanger)
		bErr := b.Visual.Status == protocol.AgentTabError || (b.Attention != nil && b.Attention.Severity == SeverityDanger)
		if aErr != bErr {
			if aErr {
				return -1
			}
			return 1
		}
		if a.Attention != nil && b.Attention != nil {
			if c := compareAttentionItems(*a.Attention, *b.Attention); c != 0 {
				return c
			}
		}
		if a.Tab != nil && b.Tab != nil {
			if order := a.Tab.CreatedAt.Compare(b.Tab.CreatedAt); order != 0 {
				return order
			}
			return strings.Compare(a.Tab.ID, b.Tab.ID)
		}
		return strings.Compare(a.railID(), b.railID())
	})
	sortStable(working)
	sortStable(idle)

	var sections []railStatusSection
	if len(needsYou) > 0 {
		led := ledAttention
		if needsYouDanger {
			led = ledRedline
		}
		sections = append(sections, railStatusSection{
			Key:   "needs-you",
			Title: "Needs You",
			LED:   led,
			Items: needsYou,
		})
	}
	if len(working) > 0 {
		sections = append(sections, railStatusSection{
			Key:   "working",
			Title: "Working",
			LED:   ledRunning,
			Items: working,
		})
	}
	if len(idle) > 0 {
		sections = append(sections, railStatusSection{
			Key:   "idle",
			Title: "Idle",
			LED:   ledHollow,
			Items: idle,
		})
	}
	return sections
}

func liveForegroundProvider(pty *protocol.PTYSession, activity *protocol.PTYActivity) string {
	if pty == nil || pty.Status != protocol.PTYRunning || activity == nil || activity.ExitCode != nil {
		return ""
	}
	return activity.ForegroundProvider
}

func (w *Workbench) railEntryIcon(vm railTaskVM) *ui.SVG {
	if vm.ForegroundProvider != "" {
		return agentIconFor(vm.ForegroundProvider)
	}
	if vm.Tab != nil {
		if p := strings.TrimSpace(vm.Tab.Provider); p != "" {
			return agentIconFor(p)
		}
	}
	agent := vm.Task.LeadAgent
	w.mu.Lock()
	snap, hasSnap := w.store.snapshots[vm.Task.ID]
	w.mu.Unlock()
	if hasSnap && snap.SessionBinding != nil && (strings.TrimSpace(agent) == "" || strings.EqualFold(strings.TrimSpace(agent), "shell")) {
		provider := strings.TrimSpace(snap.SessionBinding.Provider)
		// A resume binding can still name AGY while another shell job is
		// running. Live AGY is reported by the PTY above.
		isAGY := strings.EqualFold(provider, protocol.AgentAntigravity) || strings.EqualFold(provider, "antigravity")
		if provider != "" && (vm.Visual.Offline || !isAGY) {
			agent = provider
		}
	}
	return agentIconFor(agent)
}

func (w *Workbench) renderLeftRail(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	sections := groupRailTerminals(w.uiRailTasks)
	ui.Column(c).Fill().Background(t.Background).BorderWidth(0, 1, 0, 0).BorderColor(p.Hairline).Children(func() {
		hdr := swarxHeaderBar(c, p, func() {
			ui.Text(c, "终端").FontSize(11.5).FontWeight(600).TextColor(t.TextMuted).SingleLine()
			ui.Spacer(c)
			if swarxIconButton(c.Key("palette"), p, iconSearch, 22, "打开命令面板", w.cmdPalette.open).Clicked() {
				w.toggleCommandPalette()
			}
			if swarxIconButton(c.Key("new-terminal"), p, iconPlus, 22, "新建终端", false).Clicked() {
				w.openPlainTerminal("")
			}
		})
		if bar := c.TitleBar(); bar.Left > 10 {
			hdr.Padding(0, 10, 0, bar.Left)
		}

		ui.Scroll(c).Grow(1).FillWidth().Padding(6, 6).Children(func() {
			if len(sections) == 0 {
				swarxEmptyState(c, p, iconTerminal, "暂无终端", "点击 + 新建终端，或按 ⌘K 恢复历史任务会话。", func() {
					ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
						if swarxPrimaryButton(c.Key("empty-new-terminal"), p, "新建终端").Clicked() {
							w.openPlainTerminal("")
						}
						if swarxSecondaryButton(c.Key("empty-pick-dir"), p, "选择目录").Clicked() {
							w.openTerminalInPickedDirectory()
						}
					})
				})
				return
			}
			ui.Column(c).FillWidth().Gap(10).Children(func() {
				for _, sec := range sections {
					section := sec
					ui.Column(c.Key("rail-section-" + section.Key)).FillWidth().Gap(2).
						Transition(swarxAccordionTransition()).Children(func() {
						ui.Row(c.Key("hdr")).FillWidth().Padding(2, 8).Gap(6).AlignItems(ui.Center).Children(func() {
							swarxLED(c, p, section.LED)
							labelCol := t.TextMuted
							if section.Key == "needs-you" {
								labelCol = pickColor(section.LED == ledRedline, t.Danger, t.Warning)
							} else if section.Key == "working" {
								labelCol = p.TabWorking
							}
							ui.Text(c, section.Title).FontSize(10.5).FontWeight(600).TextColor(labelCol).SingleLine().Grow(1)
							ui.Text(c, fmt.Sprintf("%d", len(section.Items))).
								Font("monospace").FontSize(10).TextColor(t.TextMuted).SingleLine().
								ContentTransition(swarxNumericTransition())
						})
						for _, vm := range section.Items {
							w.renderTerminalRow(c, p, vm)
						}
					})
				}
			})
		})

		ui.Row(c.Key("rail-footer")).
			Height(28).
			Padding(0, 10).
			Gap(6).
			AlignItems(ui.Center).
			FillWidth().
			BorderWidth(1, 0, 0, 0).
			BorderColor(p.Hairline).
			Children(func() {
				connLED := ledRunning
				connLabel := "已连接"
				connTextCol := t.TextMuted
				if !w.uiConnected {
					connLED = ledRedline
					connLabel = "未连接"
					connTextCol = t.Danger
				}
				ui.Row(c.Key("rail-status")).Gap(6).AlignItems(ui.Center).Grow(1).Children(func() {
					swarxLED(c, p, connLED)
					ui.Text(c, connLabel).FontSize(10.5).TextColor(connTextCol).SingleLine()
				})
				if swarxIconButton(c.Key("rail-settings"), p, iconSettings, 22, "设置", false).Clicked() {
					w.openWorkspaceProfiles()
				}
			})
	})
}

func (w *Workbench) renderTerminalRow(c *ui.Context, p swarxPalette, vm railTaskVM) {
	t := c.Theme()
	rowKey := vm.railID()
	title := vm.displayTitle()
	selected := vm.isSelected(w)
	agentIcon := w.railEntryIcon(vm)
	vis := vm.Visual
	offlineIdle := vis.Status == protocol.AgentTabIdle && vis.Offline
	wsBase := ""
	if path := strings.TrimSpace(vm.ProjectPath); path != "" {
		wsBase = filepath.Base(path)
	} else if path := strings.TrimSpace(vm.WorkspacePath); path != "" {
		wsBase = filepath.Base(path)
	}

	ui.Row(c.Key("terminal-" + rowKey)).FillWidth().Gap(4).AlignItems(ui.Center).
		Transition(ui.ElementTransition{
			Colors:       true,
			Animation:    &swarxSpringSmooth,
			ExitDuration: 130 * time.Millisecond,
			ExitEase:     ui.EaseOut,
			Enter:        &ui.Motion{Opacity: 0, X: -6},
			Exit:         &ui.Motion{Opacity: 0, X: -6},
		}).Children(func() {
		row := ui.ButtonBase(c.Key("select")).
			Grow(1).
			Justify(ui.Start).
			AlignItems(ui.Center).
			Padding(6, 8, 6, 10).
			Gap(7).
			Radius(6).
			Label(title)
		fg := t.Text
		fw := 500
		bg := ui.Transparent
		switch {
		case selected:
			bg = p.SelectionBg
			fw = 600
		case row.Pressed():
			bg = t.SurfacePressed
		case row.Hovered():
			bg = t.SurfaceHover
		case offlineIdle:
			fg = t.TextMuted.Alpha(0.70)
			fw = 400
		default:
			fg = t.TextMuted
			fw = 400
		}
		bg = swarxAnimateColor(c, row, "rail-bg", bg)
		fg = swarxAnimateColor(c, row, "rail-fg", fg)
		row.Background(bg)
		swarxApplyRowPress(c, row)
		row.Children(func() {
			if selected {
				ui.Box(c.Key("rail-accent-" + rowKey)).
					Absolute().Left(2).Top(6).Bottom(6).Width(2.5).
					Radius(999).
					Background(t.Accent).
					PassThrough().
					Transition(ui.ElementTransition{
						Animation: &swarxSpringSnap,
						Match:     railSelectionMatch{},
					})
			}
			iconCol := t.TextMuted
			if selected {
				iconCol = t.Text
			} else if offlineIdle {
				iconCol = t.TextMuted.Alpha(0.60)
			}
			iconCol = swarxAnimateColor(c, row, "rail-ico", iconCol)
			ui.Icon(c, agentIcon).FontSize(13).TextColor(iconCol).Shrink(0)
			swarxTabLED(c, p, vis.Status, vis.Offline)
			ui.Column(c.Key("meta")).Gap(1).Grow(1).MinWidth(0).Children(func() {
				ui.Row(c.Key("title-row")).Gap(5).AlignItems(ui.Center).FillWidth().Children(func() {
					ui.Text(c, title).SingleLine().Ellipsis("…").FontSize(11.5).FontWeight(fw).TextColor(fg).Grow(1)
					if vm.Task.ID != "" {
						swarxPill(c.Key("tab-swarm-pill"), "Swarm", p.TabWorking, p.SurfaceSubtle)
					}
				})
				if wsBase != "" && !strings.EqualFold(wsBase, title) {
					ui.Text(c, wsBase).SingleLine().Ellipsis("…").FontSize(10).TextColor(t.TextMuted.Alpha(0.80))
				}
			})
		})
		if row.Clicked() {
			w.selectRailEntry(vm)
			w.focusTerminal = true
		}
		row.ContextMenu(func(m *ui.Menu) {
			if m.Item("在 Finder 中打开目录").Disabled(vm.WorkspacePath == "").Chosen() {
				w.revealLocalPath(vm.WorkspacePath)
			}
			if vm.Tab != nil {
				if m.Item("重命名终端标签").Chosen() {
					w.openTabRenameDialog(vm.Tab.ID, title)
				}
				if vm.Tab.CustomTitle != "" && m.Item("恢复自动命名").Chosen() {
					w.resetTabTitle(vm.Tab.ID)
				}
				if m.Item("复制终端连接命令").Chosen() {
					w.copyText("swarx term attach "+vm.Tab.ID, "连接命令")
				}
				w.renderTerminalLifecycleMenu(m, vm.Tab)
				m.Separator()
				if m.Item("移除终端").Chosen() {
					w.requestDeleteAgentTab(*vm.Tab)
				}
			}
		})
		if a := vm.Attention; a != nil {
			danger := a.Severity == SeverityDanger
			attnFg, attnBg := pickColor(danger, t.Danger, t.Warning), pickColor(danger, p.DangerTint, p.WarningTint)
			if swarxTintedButton(c.Key("attention"), a.ActionLabel, attnFg, attnBg, 999, 2, 7).Label("跳转处理 "+vm.Task.ID).Border(0, ui.Transparent).Clicked() {
				w.jumpToAttention(*a)
			}
		}
	})
}

// The workspace bar remains in place when the inspector opens or closes.
func (w *Workbench) renderWorkspaceBar(c *ui.Context, p swarxPalette) {
	t := c.Theme()
	swarxHeaderBar(c.Key("workspace-bar"), p, func() {
		if ws := w.inspectorWorkspace(); strings.TrimSpace(ws.RootPath) != "" {
			dirLabel := shortenHomePath(ws.RootPath)
			ui.Row(c.Key("workspace-crumb")).Gap(5).AlignItems(ui.Center).Shrink(1).MinWidth(0).Children(func() {
				ui.Icon(c, iconFolder).FontSize(11.5).TextColor(t.TextMuted).Shrink(0)
				ui.Text(c, dirLabel).FontSize(11).TextColor(t.TextMuted).SingleLine().TruncateMiddle().Tooltip(ws.RootPath)
			})
		}
		ui.Spacer(c)
		button := func(tab int, label string, icon *ui.SVG) {
			active := w.shouldShowInspector() && w.toolbarPanel() == tab
			btn := ui.ButtonBase(c.Key(label)).Label(label).Expanded(active).Shrink(0).Padding(3, 8).Gap(4).Radius(6).AlignItems(ui.Center)
			fg := t.TextMuted
			switch {
			case active:
				btn.Background(p.SelectionBg)
				fg = t.Text
			case btn.Hovered():
				btn.Background(t.SurfaceHover)
				fg = t.Text
			}
			btn.Children(func() {
				ui.Icon(c, icon).FontSize(12).TextColor(fg)
				ui.Text(c, label).FontSize(11.5).FontWeight(500).TextColor(fg).SingleLine()
			})
			if btn.Clicked() {
				w.toggleToolbarPanel(tab)
			}
		}
		if w.uiTaskID != "" {
			button(sideTabBoard, "协作", iconTabBoard)
		}
		button(sideTabFiles, "文件", iconBrowserFile)
		button(sideTabDiff, "改动", iconTabDiff)
	}).BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline)
}

func (w *Workbench) toolbarPanel() int {
	if w.sideTab == sideTabFiles {
		return sideTabFiles
	}
	if w.sideTab == sideTabDiff || w.uiTaskID == "" {
		return sideTabDiff
	}
	return sideTabBoard
}

func (w *Workbench) toggleToolbarPanel(tab int) {
	key := w.inspectorKey()
	if w.shouldShowInspector() && w.toolbarPanel() == tab {
		w.inspectorOverride[key] = false
	} else {
		w.sideTab = tab
		w.inspectorOverride[key] = true
	}
	w.requestRedraw()
}

func (w *Workbench) workerDetailsOpenPtr(wk protocol.Worker) *bool {
	if w.workerDetailsOpen == nil {
		w.workerDetailsOpen = make(map[string]*bool)
	}
	if ptr, ok := w.workerDetailsOpen[wk.ID]; ok {
		return ptr
	}
	open := wk.LastError != "" || wk.Status == protocol.WorkerFailed || wk.Status == protocol.WorkerQuotaExhausted
	w.workerDetailsOpen[wk.ID] = &open
	return &open
}

func (w *Workbench) renderTerminalPane(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	taskID := w.uiTaskID
	activeTab := w.activeAgentTab()
	terminalStatus, exitCode := terminalTabState(activeTab, taskID, w.uiSessions)
	leadAction, leadLabel := w.leadLaunchAction()
	var launchLead func()
	if w.uiSnap != nil && leadLabel != "" && (activeTab == nil || activeTab.ActiveTaskID == taskID) {
		owner := w.uiSnap.Task.LeadOwner
		launchLead = func() { w.requestLeadLaunch(taskID, owner, leadAction, leadLabel) }
	}
	ui.Column(c.Key("term-pane-root")).Fill().
		Transition(swarxPanelSlideInTransition(-10)).Children(func() {
		swarxHeaderBar(c, p, func() {
			title := "终端"
			agentLabel := ""
			wsName := ""
			leadIcon := iconAgentShell
			if activeTab != nil {
				title = cmp.Or(activeTab.CustomTitle, activeTab.Title)
				agentLabel = formatAgentName(activeTab.Provider)
				leadIcon = agentIconFor(activeTab.Provider)
				if w.uiSnap != nil && activeTab.ActiveTaskID == taskID && w.uiSnap.SessionBinding != nil {
					provider := strings.TrimSpace(w.uiSnap.SessionBinding.Provider)
					if provider != "" && !strings.EqualFold(provider, activeTab.Provider) {
						agentLabel += " · " + formatAgentName(provider)
						if strings.EqualFold(activeTab.Provider, "shell") {
							leadIcon = agentIconFor(provider)
						}
					}
				}
				for _, ws := range w.uiWorkspaces {
					if ws.ID == activeTab.WorkspaceID && strings.TrimSpace(ws.RootPath) != "" {
						wsName = filepath.Base(ws.RootPath)
						break
					}
				}
				if wsName == "" && strings.TrimSpace(activeTab.Cwd) != "" {
					wsName = filepath.Base(activeTab.Cwd)
				}
				if row := w.railRowForTab(activeTab.ID); row != nil {
					title = row.displayTitle()
					leadIcon = w.railEntryIcon(*row)
					if row.ForegroundProvider != "" {
						agentLabel = formatAgentName(row.ForegroundProvider)
					}
				}
				if title == "" {
					title = agentLabel
				}
				if strings.EqualFold(title, agentLabel) {
					agentLabel = ""
				}
			} else if w.uiSnap != nil {
				title = strings.TrimSpace(w.uiSnap.Task.Title)
				agentID := w.uiSnap.Task.LeadAgent
				agentLabel = formatAgentName(agentID)
				if b := w.uiSnap.SessionBinding; b != nil && strings.TrimSpace(b.Provider) != "" {
					if strings.TrimSpace(agentID) == "" || strings.EqualFold(strings.TrimSpace(agentID), "shell") {
						leadIcon = agentIconFor(b.Provider)
					} else {
						leadIcon = agentIconFor(agentID)
					}
					providerLabel := formatAgentName(b.Provider)
					if !strings.EqualFold(agentLabel, providerLabel) {
						agentLabel = agentLabel + " · " + providerLabel
					}
				} else {
					leadIcon = agentIconFor(agentID)
				}
				if root := strings.TrimSpace(w.uiSnap.Workspace.RootPath); root != "" {
					wsName = filepath.Base(root)
				}
				if title == "" {
					title = agentLabel
					agentLabel = ""
				} else if strings.EqualFold(title, agentLabel) {
					agentLabel = ""
				}
			}
			ui.Row(c.Key("term-hdr-title")).Gap(5).AlignItems(ui.Center).MinWidth(0).Shrink(1).Children(func() {
				ui.Icon(c.Key("term-hdr-ico"), leadIcon).FontSize(12.5).TextColor(t.TextMuted).Shrink(0).
					ContentTransition(ui.ContentTransition{Animation: &swarxSpringSnap})
				if wsName != "" {
					ui.Text(c.Key("term-hdr-ws"), wsName+" /").FontSize(11).TextColor(t.TextMuted).SingleLine()
				}
				ui.Text(c.Key("term-hdr-name"), title).FontSize(11).FontWeight(600).TextColor(t.Text).SingleLine().Ellipsis("…").MinWidth(0).Shrink(1).
					ContentTransition(ui.ContentTransition{Animation: &swarxSpringSnap})
				if agentLabel != "" {
					swarxPill(c.Key("term-hdr-agent"), agentLabel, t.TextMuted, p.SurfaceSubtle)
				}
			})
			ui.Spacer(c)
			if activeTab == nil && taskID == "" {
				return
			}
			moreBtn := swarxIconButton(c.Key("terminal-tools"), p, iconMore, 22, "终端操作", false)
			moreBtn.PopoverMenuButton(func(m *ui.Menu) {
				if detail, warn := w.terminalRecoveryNotice(); detail != "" && !warn {
					m.Item(detail).Disabled(true)
				}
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
				if m.Item("重连终端").Disabled(w.uiSessionID == "" && terminalStatus != protocol.PTYRunning).Chosen() {
					sessionID := w.uiSessionID
					w.runAction(func(ctx context.Context) {
						var err error
						if activeTab != nil && sessionID != "" {
							err = w.attachResolvedSessionLockedForTab(ctx, *activeTab, sessionID)
						} else if activeTab != nil {
							err = w.EnsureTabPTYAttached(ctx, activeTab.ID)
						} else if taskID != "" {
							err = w.connectTaskTerminal(ctx, taskID, reconnectTerminal, nil)
						}
						if err != nil {
							w.setNotice(fmt.Sprintf("重连终端失败：%v", err))
						}
					})
				}
				if w.uiTerm != nil && launchLead != nil && m.Item(leadLabel).Chosen() {
					launchLead()
				}
				if w.uiSnap != nil && w.uiSnap.SessionBinding != nil && m.Item("清除会话绑定").Chosen() {
					w.clearSessionBinding(taskID)
				}
			}, ui.PopoverMenuButtonOptions{
				At:   ui.AnchorBottomEnd,
				Self: ui.AnchorTopEnd,
			})
		})

		if notice, warn := w.terminalRecoveryNotice(); warn {
			ui.Column(c.Key("term-recovery-notice")).FillWidth().Padding(8, 12).Background(p.WarningTint).
				Transition(swarxBannerTransition()).Children(func() {
				ui.Text(c, notice).FontSize(12).TextColor(t.Text).FillWidth().Wrap().Selectable()
			})
		}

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

			termTheme := swarxTerminalTheme(t, p)
			ui.Column(c.Key("term-view-wrap")).Grow(1).FillWidth().Background(termTheme.Background).Padding(4, 6).Children(func() {
				view := terminal.View(c, w.uiTerm).Grow(1).FillWidth().AutoFocus()
				if w.focusTerminal {
					view.Focus()
					w.focusTerminal = false
				}
			})
		} else if w.uiSnap != nil && (activeTab == nil || activeTab.ActiveTaskID == taskID) {
			subtitle := shortenHomePath(w.uiSnap.Workspace.RootPath)
			var hint string
			var providerLabel string
			status := w.uiSnap.Task.Status
			canOpen := !status.Terminal() && terminalStatus != protocol.PTYRunning
			binding := w.uiSnap.SessionBinding
			canResume := canResumeTask(*w.uiSnap)
			canResumeDirect := canAutoResumeTask(*w.uiSnap)
			canAutoResume := canResumeDirect && !hasHostedTerminalHistory(activeTab, taskID, w.uiSessions)
			if canResume {
				providerLabel = formatAgentName(binding.Provider)
				hint = fmt.Sprintf("已记录 %s 会话", providerLabel)
				if sid := strings.TrimSpace(binding.ExternalSessionID); sid != "" {
					if len(sid) > 12 {
						sid = sid[:12] + "…"
					}
					hint += " (" + sid + ")"
				}
			}
			if hint != "" {
				if subtitle != "" {
					subtitle += "\n" + hint
				} else {
					subtitle = hint
				}
			}
			if activeTab != nil && activeTab.RecoveryError != "" {
				subtitle += "\n" + activeTab.RecoveryError
			}
			var actions func()
			title := terminalUnavailableTitle(terminalStatus, exitCode, "终端未连接")
			if canAutoResume && !w.uiResumeAttempted {
				title = "正在恢复终端…"
			} else if terminalStatus != protocol.PTYRunning && (canResume || canOpen) {
				actions = func() {
					if w.uiResumeForeignConvID != "" && binding != nil {
						bindingCopy := *binding
						foreignID := w.uiResumeForeignConvID
						if swarxPrimaryButton(c.Key("center-import-agy"), p, "打开 AGY（通过 /resume 导入）").Padding(6, 16).Clicked() {
							w.openAGYForManualImport(taskID, bindingCopy, foreignID)
						}
						if canOpen && swarxSecondaryButton(c.Key("center-open-shell"), p, "打开空 Shell").Padding(6, 14).Clicked() {
							w.openTerminal(taskID, openShellTerminal)
						}
					} else if canResumeDirect {
						label := fmt.Sprintf("恢复 %s 会话", providerLabel)
						if w.uiResumeIssue != "" {
							label = "重试恢复"
						}
						if swarxPrimaryButton(c.Key("center-resume-bound"), p, label).Padding(6, 16).Clicked() {
							w.resumeBoundSession(taskID)
						}
						if canOpen && swarxSecondaryButton(c.Key("center-open-shell"), p, "打开空 Shell").Padding(6, 14).Clicked() {
							w.openTerminal(taskID, openShellTerminal)
						}
					} else if canOpen && swarxPrimaryButton(c.Key("center-open-shell"), p, "打开终端").Padding(6, 16).Clicked() {
						w.openTerminal(taskID, startTerminal)
					}
					if launchLead != nil && swarxSecondaryButton(c.Key("center-launch-lead"), p, leadLabel).Padding(6, 14).Clicked() {
						launchLead()
					}
				}
			}
			swarxEmptyState(c, p, iconTerminal, title, subtitle, actions)
		} else if activeTab != nil {
			tabCopy := *activeTab
			subtitle := shortenHomePath(tabCopy.Cwd)
			if tabCopy.ExternalSessionID != "" {
				hint := fmt.Sprintf("原生会话 %s (%s)", formatAgentName(tabCopy.Provider), firstLineClipped(tabCopy.ExternalSessionID, 12))
				if subtitle != "" {
					subtitle += "\n" + hint
				} else {
					subtitle = hint
				}
			}
			if tabCopy.RecoveryError != "" {
				subtitle += "\n" + tabCopy.RecoveryError
			}
			title := terminalUnavailableTitle(terminalStatus, exitCode, "标签未启动终端")
			var actions func()
			if terminalStatus != protocol.PTYRunning {
				actions = func() {
					label := "打开终端"
					if len(tabCopy.ResumeArgv) > 0 {
						label = "恢复会话"
					} else if terminalStatus == protocol.PTYExited || terminalStatus == protocol.PTYLost {
						label = "打开新 Shell"
					}
					if swarxPrimaryButton(c.Key("center-start-tab-pty"), p, label).Padding(6, 16).Clicked() {
						w.runAction(func(ctx context.Context) {
							if _, err := w.startTabPTY(ctx, tabCopy, nil); err != nil {
								w.setNotice(fmt.Sprintf("启动终端失败：%v", err))
							}
						})
					}
				}
			}
			swarxEmptyState(c, p, iconTerminal, title, subtitle, actions)
		} else {
			ui.Box(c).Grow(1).FillWidth()
		}
	})
}

func (w *Workbench) renderTerminalLifecycleMenu(m *ui.Menu, tab *protocol.AgentTab) {
	status, _ := terminalTabState(tab, tab.ActiveTaskID, w.uiSessions)
	if status == protocol.PTYLost && tab.RecoveryError != "" &&
		m.Item("重试终端恢复").Disabled(!w.uiTerminalRetentionSupported).Chosen() {
		w.retryTerminalRecovery(tab.ID)
	}
	canEnd := status == protocol.PTYRunning || status == protocol.PTYLost
	if m.Item("结束终端").Disabled(!canEnd || !w.uiTerminalRetentionSupported).Chosen() {
		w.requestEndTerminal(*tab)
	}
}

func (w *Workbench) attachResolvedSessionLockedForTab(ctx context.Context, tab protocol.AgentTab, sessionID string) error {
	w.ptyMu.Lock()
	defer w.ptyMu.Unlock()
	return w.attachResolvedSessionLocked(ctx, tab.ID, tab.ActiveTaskID, sessionID, true)
}

func (w *Workbench) renderWorkerConsolePane(c *ui.Context, wk protocol.Worker) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	taskID := w.uiSnap.Task.ID
	stats := WorkerDiffStats(wk, w.uiDiffs)
	stFg, stBg := memberStatusPillColors(t, p, wk.Status)
	driverIcon := agentIconFor(wk.Driver)

	consoleRoot := ui.Column(c.Key("worker-console-" + wk.ID)).Fill().
		ZIndex(1).
		Transition(swarxWorkerConsoleTransition())
	consoleRoot.Children(func() {
		swarxHeaderBar(c.Key("console-hdr"), p, func() {
			backBtn := swarxGhostButton(c.Key("console-back"), p, "", false).Label("回到主终端").Padding(3, 6)
			backFg := t.TextMuted
			if backBtn.Pressed() || backBtn.Hovered() {
				backFg = t.Text
			}
			backFg = swarxAnimateColor(c, backBtn, "back-fg", backFg)
			backBtn.Children(func() {
				arr := ui.Icon(c.Key("back-arr"), iconArrowLeft).FontSize(13).TextColor(backFg)
				if !c.Preferences().ReduceMotion {
					nudge := float32(0)
					if backBtn.Hovered() {
						nudge = -2
					}
					arr.AnimatePose(ui.Pose{X: nudge}, swarxSpringPress)
				}
				ui.Text(c, "回到主终端").FontSize(11).FontWeight(500).SingleLine().TextColor(backFg)
			})
			if backBtn.Clicked() {
				w.focusedWorkerID = ""
				w.boardRecipient = ""
				w.focusTerminal = true
				w.requestRedraw()
			}

			ui.Row(c.Key("console-title-wrap")).Gap(6).AlignItems(ui.Center).Shrink(0).Children(func() {
				ui.Icon(c, driverIcon).FontSize(13).TextColor(t.Text).Shrink(0)
				ui.Text(c.Key("console-title"), "@"+wk.Name).FontSize(11.5).FontWeight(600).TextColor(t.Text).SingleLine()
				swarxLED(c, p, workerPresentation[wk.Status].led)
				swarxPill(c.Key("console-role"), workerRoleLabel(wk.Role), t.TextMuted, p.SurfaceSubtle)
				if selection := wk.SelectionLabel(); selection != "" {
					ui.Text(c.Key("console-profile"), selection).FontSize(10.5).TextColor(t.TextMuted).SingleLine()
				}
			})

			ui.Spacer(c)

			if wk.Status == protocol.WorkerRunning || wk.Status == protocol.WorkerStarting {
				ui.Spinner(c.Key("console-spin")).FontSize(10.5).Label("成员运行中")
			}
			swarxPill(c.Key("console-status"), workerStatusLabel(wk.Status), stFg, stBg)
			if !stats.Empty() {
				swarxDiffStatsRow(c.Key("console-diffstat"), p, stats.Added, stats.Deleted, 10.5).Padding(2, 7).Radius(999).Background(p.SurfaceSubtle).Gap(4)
			}
		})

		// Full chronological execution transcript for this worker.
		ui.Scroll(c.Key("console-scroll")).Grow(1).FillWidth().Padding(10, 14).Children(func() {
			ui.Column(c.Key("console-body")).Gap(10).FillWidth().Children(func() {
				rtState := w.workerRuntimeState(wk)

				// Compact metadata capsule + collapsible runtime diagnostics.
				ui.Column(c.Key("console-meta")).Padding(8, 10).Radius(8).Gap(6).FillWidth().
					Background(p.SurfaceSubtle).Border(1, p.Hairline).Children(func() {
					ui.Row(c.Key("console-meta-summary")).Gap(8).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						ui.Row(c.Key("console-state-dot")).Gap(5).AlignItems(ui.Center).Children(func() {
							swarxLED(c, p, workerPresentation[wk.Status].led)
							ui.Text(c, workerStatusLabel(wk.Status)).FontSize(11).FontWeight(500).TextColor(t.Text).SingleLine()
						})
						if scope := workerWorkspaceLabel(wk); scope != "" {
							ui.Text(c.Key("console-workspace-scope"), scope).FontSize(10.5).TextColor(t.TextMuted).SingleLine()
						}
						if wk.BranchName != "" {
							ui.Text(c.Key("console-wt-short"), wk.BranchName).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine()
						}
						if wk.HeadSHA != "" {
							ui.Text(c.Key("console-sha-short"), "sha "+shortSHA(wk.HeadSHA)).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine()
						}
						if rtState != nil {
							ui.Text(c.Key("console-cursor-short"), fmt.Sprintf("cursor %d/%d", rtState.Cursor.LastReadSeq, rtState.Cursor.LastProcessedSeq)).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine()
						}
						if rtState != nil && rtState.WaitingOn != "" {
							swarxPill(c.Key("console-waiting"), "等待 @"+rtState.WaitingOn, t.Warning, p.WarningTint)
						}
						if rtState != nil && rtState.UnverifiedSubmitSeq > 0 {
							if swarxTintedButton(c.Key("console-unverified-submit"), fmt.Sprintf("待验收送验 #%d", rtState.UnverifiedSubmitSeq), t.Accent, p.AccentTint, 999, 2, 7).Border(0, ui.Transparent).Clicked() {
								w.jumpToBoardPost(rtState.UnverifiedSubmitSeq)
							}
						}
					})
					if decision := workerWorkspaceDecisionLabel(wk); decision != "" {
						ui.Text(c.Key("console-workspace-decision"), decision).FontSize(10.5).TextColor(t.TextMuted).Wrap()
					}
					if taskRoot := workerTaskRootLabel(wk); taskRoot != "" {
						ui.Text(c.Key("console-task-root"), taskRoot).FontSize(10.5).TextColor(t.TextMuted).Wrap()
					}
					if wk.LastError != "" {
						swarxInlineBanner(c.Key("console-err-box"), "最近错误: "+wk.LastError, t.Danger, p.DangerTint).Padding(6, 9).Radius(6)
					}
					openPtr := w.workerDetailsOpenPtr(wk)
					ui.Collapsible(c.Key("console-details-"+wk.ID), "运行详情", openPtr, func() {
						ui.Column(c.Key("console-details-body")).Gap(5).Padding(4, 0, 0, 0).FillWidth().Children(func() {
							ui.Row(c.Key("console-meta-row")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
								swarxPill(c.Key("console-driver"), "驱动: "+wk.Driver, t.TextMuted, p.CardBg)
								if wk.BranchName != "" {
									swarxPill(c.Key("console-branch"), "分支: "+wk.BranchName, t.TextMuted, p.CardBg)
								}
								if wk.HeadSHA != "" {
									swarxPill(c.Key("console-sha"), "SHA "+shortSHA(wk.HeadSHA), t.TextMuted, p.CardBg)
								}
								if rtState != nil {
									swarxPill(c.Key("console-cursor"), fmt.Sprintf("游标 %d/%d", rtState.Cursor.LastReadSeq, rtState.Cursor.LastProcessedSeq), t.TextMuted, p.CardBg)
									if rtState.AssignedVerifierName != "" {
										swarxPill(c.Key("console-verifier"), "验证: @"+rtState.AssignedVerifierName, t.TextMuted, p.CardBg)
									}
								}
							})
							if rtState != nil && rtState.LastActivityAt != nil && !rtState.LastActivityAt.IsZero() {
								ui.Text(c.Key("console-last-act"), "最近活动: "+rtState.LastActivityAt.Local().Format("15:04:05")).FontSize(10.5).TextColor(t.TextMuted)
							}
							if wk.WorktreePath != "" {
								ui.Text(c.Key("console-wt"), "工作目录: "+shortenHomePath(wk.WorktreePath)).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).Wrap()
							}
						})
					})
				})

				// Section 1: Chronological board messages involving this worker (borderless timeline).
				var posts []protocol.BoardPost
				for _, bp := range w.uiBoard {
					if boardPostMatchesWorker(bp, wk) {
						posts = append(posts, bp)
					}
				}
				swarxSectionLabel(c.Key("console-board-hdr"), fmt.Sprintf("派工与消息板往来（%d 条）", len(posts)))
				if len(posts) == 0 {
					ui.Text(c.Key("console-board-empty"), "暂无涉及此成员的消息板记录。").FontSize(11).TextColor(t.TextMuted)
				} else {
					ui.Column(c.Key("console-board-thread")).Padding(0, 0, 0, 10).Gap(8).FillWidth().
						BorderWidth(0, 0, 0, 1).BorderColor(p.Hairline).Children(func() {
						for _, post := range posts {
							pc := c.Key(fmt.Sprintf("console-post-%d-%s", post.Seq, post.ID))
							ui.Column(pc).Gap(4).FillWidth().Children(func() {
								ui.Row(pc.Key("row")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
									ui.Text(pc.Key("seq"), fmt.Sprintf("#%d", post.Seq)).Font("monospace").FontWeight(600).FontSize(10.5).TextColor(t.TextMuted)
									fg, bg := boardPostKindStyle(t, p, post.Kind)
									swarxPill(pc.Key("kind"), boardPostKindLabel(post.Kind), fg, bg)
									ui.Text(pc.Key("author"), "@"+post.AuthorID).FontWeight(600).FontSize(11).TextColor(t.Text)
									if len(post.Recipients) > 0 {
										ui.Text(pc.Key("to"), "→ @"+strings.Join(post.Recipients, ", @")).FontSize(10.5).TextColor(t.TextMuted)
									}
									if post.RefSHA != "" {
										swarxPill(pc.Key("sha"), "SHA "+shortSHA(post.RefSHA), t.TextMuted, p.SurfaceSubtle)
									}
								})
								markdown.View(pc.Key("md"), post.Body, &w.boardMDOpts)
							})
						}
					})
				}

				// Section 2: Borderless structured ACP execution & tool stream.
				var acts []protocol.WorkerActivityEvent
				for _, act := range w.uiActivities {
					if (act.WorkerID != "" && act.WorkerID == wk.ID) ||
						(act.WorkerName != "" && act.WorkerName == wk.Name) {
						acts = append(acts, act)
					}
				}
				swarxSectionLabel(c.Key("console-act-hdr"), fmt.Sprintf("完整执行流与工具调用（%d 条）", len(acts)))
				if len(acts) == 0 {
					ui.Text(c.Key("console-act-empty"), "等待此成员输出工具调用或执行事件…").FontSize(11).TextColor(t.TextMuted)
				} else {
					ui.Column(c.Key("console-act-stream")).Padding(0, 0, 0, 10).Gap(6).FillWidth().
						BorderWidth(0, 0, 0, 1).BorderColor(p.Hairline).Children(func() {
						for i, act := range acts {
							ac := c.Key(fmt.Sprintf("console-act-%d-%s", i, act.Timestamp.Format("150405.000")))
							ui.Column(ac).Gap(2).FillWidth().Children(func() {
								ui.Row(ac.Key("hdr")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
									ui.Text(ac.Key("ts"), "["+act.Timestamp.Format("15:04:05")+"]").
										Font("monospace").FontSize(10.5).TextColor(t.TextMuted).Shrink(0)
									toolLabel := act.Kind
									if act.ToolName != "" {
										toolLabel = act.ToolName
									}
									ui.Text(ac.Key("tool"), toolLabel).
										Font("monospace").FontSize(11).FontWeight(500).TextColor(t.Accent).SingleLine()
									if act.ToolName != "" && act.Kind != "" && act.Kind != "tool_call" {
										ui.Text(ac.Key("kind"), act.Kind).FontSize(10.5).TextColor(t.TextMuted).SingleLine()
									}
								})
								if act.Text != "" {
									ui.Row(ac.Key("out")).Padding(0, 0, 0, 12).Gap(5).FillWidth().Children(func() {
										ui.Text(ac.Key("arrow"), "↳").Font("monospace").FontSize(10.5).TextColor(t.TextMuted).Shrink(0)
										ui.Text(ac.Key("txt"), act.Text).FontSize(11).TextColor(t.Text).Wrap().Grow(1)
									})
								}
							})
						}
					})
				}
			})
		})

		// Bottom direct command bar for this worker.
		if !w.uiSnap.Task.Status.Closed() && (wk.Round == 0 || w.uiSnap.Task.Round == 0 || wk.Round == w.uiSnap.Task.Round) {
			ui.Row(c.Key("console-compose")).Padding(8, 12).Gap(8).AlignItems(ui.Center).
				BorderWidth(1, 0, 0, 0).BorderColor(p.Hairline).FillWidth().Children(func() {
				ui.Icon(c, iconTerminal).FontSize(13).TextColor(t.TextMuted).Shrink(0)
				draft := w.workerConsoleDraft[wk.ID]
				in := ui.TextInput(c.Key("console-input"), &draft).
					Placeholder("直接对 @" + wk.Name + " 下达指令（回车发送并唤醒）").
					Label("向成员发指令 " + wk.Name).
					Radius(8).
					Disabled(w.boardSending).
					Grow(1)
				w.workerConsoleDraft[wk.ID] = draft
				sendBtn := swarxPrimaryButton(c.Key("console-send"), p, "发送").
					Label("发送控制台指令 " + wk.Name).
					Disabled(w.boardSending || strings.TrimSpace(draft) == "")
				if sendBtn.Clicked() || in.Submitted() {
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
	notMatch := func(p protocol.PermissionRequest) bool { return p.ID == permID }
	w.mutateStore(func() {
		if snap, ok := w.store.snapshots[taskID]; ok {
			snap.PendingPermissions = slices.DeleteFunc(slices.Clone(snap.PendingPermissions), notMatch)
			w.store.snapshots[taskID] = snap
		}
		if inbox, ok := w.store.inboxes[taskID]; ok {
			inbox.PendingPermissions = slices.DeleteFunc(slices.Clone(inbox.PendingPermissions), notMatch)
			w.store.inboxes[taskID] = inbox
		}
	})
}

func (w *Workbench) pendingPermissions() []protocol.PermissionRequest {
	return collectPendingPerms(w.uiSnap, w.uiInbox)
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}

var taskStatusLabels = map[protocol.TaskStatus]string{
	protocol.TaskActive:              "进行中",
	protocol.TaskWaitingConfirmation: "待确认",
	protocol.TaskWaitingMerge:        "待合入",
	protocol.TaskCompleted:           "已完工",
	protocol.TaskFailed:              "失败",
	protocol.TaskCancelled:           "已取消",
}

func taskStatusLabel(s protocol.TaskStatus) string {
	return cmp.Or(taskStatusLabels[s], string(s))
}
