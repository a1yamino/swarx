package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestRailDisplaysTerminalStatusSectionsOnDemand(t *testing.T) {
	wb := NewWorkbench(nil, "", "")
	tabIdle := protocol.AgentTab{ID: "tab-idle", Title: "Shell", Provider: "shell", Cwd: "/repo"}
	wb.store.agentTabs = []protocol.AgentTab{tabIdle}
	wb.store.ptySessions = []protocol.PTYSession{{ID: "pty-idle", TabID: tabIdle.ID, Status: protocol.PTYRunning}}
	tester := ui.NewTester(func(c *ui.Context) {
		wb.store.bump()
		wb.syncUIState()
		wb.renderLeftRail(c)
	}, 260, 420)
	if !tester.HasText("Idle") || tester.HasText("Working") || tester.HasText("Needs You") {
		t.Fatal("expected only Idle section when all terminals are idle")
	}

	wb.store.ptyActivities["pty-idle"] = protocol.PTYActivity{SessionID: "pty-idle", State: protocol.AgentTabWorking}
	tester.Frame()
	if !tester.HasText("Working") || tester.HasText("Needs You") || tester.HasText("Idle") {
		t.Fatal("expected only Working section when terminal is working")
	}

	wb.store.ptyActivities["pty-idle"] = protocol.PTYActivity{SessionID: "pty-idle", State: protocol.AgentTabWaiting}
	tester.Frame()
	if !tester.HasText("Needs You") || tester.HasText("Working") || tester.HasText("Idle") {
		t.Fatal("expected only Needs You section when terminal needs user attention")
	}
}

func TestSidePanelFiltersMembersAndShowsRoundDividerWhenReopened(t *testing.T) {
	wb := NewWorkbench(nil, "", "")
	wb.uiSnap = &protocol.TaskSnapshot{
		Task: protocol.Task{ID: "task-r2", Title: "Reopened task", Status: protocol.TaskActive, Round: 2, LeadAgent: protocol.AgentCodex},
		Workers: []protocol.Worker{
			{ID: "w1", TaskID: "task-r2", Round: 1, Name: "fixer-r1", Role: protocol.RoleFixer, Driver: protocol.AgentCodex, Status: protocol.WorkerStopped},
			{ID: "w2", TaskID: "task-r2", Round: 2, Name: "fixer-r2", Role: protocol.RoleFixer, Driver: protocol.AgentCodex, Status: protocol.WorkerRunning},
		},
	}
	wb.uiBoard = []protocol.BoardPost{
		{ID: "p1", Seq: 1, AuthorID: "lead", Kind: protocol.PostTaskReopened, Body: "开始第 2 轮协作", Metadata: map[string]any{"round": float64(2)}},
	}
	wb.sideTab = sideTabMembers
	tester := ui.NewTester(func(c *ui.Context) { wb.renderMembersTab(c) }, 420, 320)
	if !tester.HasText("显示历史轮次") || !tester.HasText("@fixer-r2") || tester.HasText("@fixer-r1") {
		t.Fatal("expected round 2 filter bar, round 2 member visible, and round 1 member hidden by default")
	}
	wb.sideTab = sideTabBoard
	boardTester := ui.NewTester(func(c *ui.Context) { wb.renderBoardPosts(c, nil) }, 420, 320)
	if !boardTester.HasText("第 2 轮协作") {
		t.Fatal("expected round 2 divider on board timeline")
	}
}

func TestExternalTaskConfirmationInTrayNotSidebar(t *testing.T) {
	wb := NewWorkbench(nil, "", "")
	extTask := protocol.Task{
		ID: "task-ext", WorkspaceID: "ws-ext", Title: "External CLI Task",
		LeadAgent: protocol.AgentCodex, Status: protocol.TaskWaitingConfirmation,
	}
	wb.store.connected = true
	wb.store.tasks = []protocol.Task{extTask}
	wb.store.snapshots[extTask.ID] = protocol.TaskSnapshot{
		Task: extTask,
		Workers: []protocol.Worker{{
			ID: "w1", TaskID: extTask.ID, Name: "fixer", Role: protocol.RoleFixer, Status: protocol.WorkerWaitingPermission,
		}},
		PendingPermissions: []protocol.PermissionRequest{{
			ID: "perm-ext-1", TaskID: extTask.ID, WorkerID: "w1",
			ToolName: "bash", CommandOrPath: "git push origin main", Decision: protocol.DecisionPending,
		}},
	}
	wb.store.bump()
	wb.syncUIState()

	if len(wb.uiRailTasks) != 0 {
		t.Fatalf("external task must not appear in left sidebar, got %d rows", len(wb.uiRailTasks))
	}
	if len(wb.uiAttentionQueue) != 1 || wb.uiAttentionQueue[0].TaskID != extTask.ID {
		t.Fatalf("external task attention must feed notifications/tray queue, got %+v", wb.uiAttentionQueue)
	}
	tray := wb.collectGlobalTrayTriage()
	if tray.Total != 1 || len(tray.Perms) != 1 || tray.Perms[0].ID != extTask.ID {
		t.Fatalf("expected external task confirmation in menu bar tray, got %+v", tray)
	}
}

func TestChatStyleBoardChronologicalOrderAndNoGraph(t *testing.T) {
	wb := NewWorkbench(nil, "", "")
	wb.uiTaskID = "task-chat"
	wb.uiSnap = &protocol.TaskSnapshot{
		Task: protocol.Task{ID: "task-chat", Title: "Chat Board", Status: protocol.TaskActive, LeadAgent: protocol.AgentCodex},
		Workers: []protocol.Worker{
			{ID: "w1", TaskID: "task-chat", Name: "fixer", Role: protocol.RoleFixer, Driver: protocol.AgentCodex, Status: protocol.WorkerRunning},
		},
	}
	wb.uiBoard = []protocol.BoardPost{
		{ID: "p1", Seq: 1, AuthorID: protocol.MemberLead, Kind: protocol.PostBrief, Recipients: []string{"fixer"}, Body: "第一条派工消息"},
		{ID: "p2", Seq: 2, AuthorID: "fixer", Kind: protocol.PostProgress, Body: "第二条成员进度回复"},
		{ID: "p3", Seq: 3, AuthorID: protocol.MemberUser, Kind: protocol.PostReply, Recipients: []string{"fixer"}, Body: "第三条用户聊天指令"},
		{ID: "p4", Seq: 4, AuthorID: protocol.MemberMonitor, Kind: protocol.PostMonitorPing, Body: "巡检状态正常"},
	}
	wb.sideTab = sideTabBoard
	tester := ui.NewTester(func(c *ui.Context) { wb.renderSidePanel(c) }, 380, 640)
	if tester.HasText("Graph") {
		t.Fatal("Graph tab must be removed")
	}
	r1, ok1 := tester.Find("第一条派工消息")
	r2, ok2 := tester.Find("第二条成员进度回复")
	r3, ok3 := tester.Find("第三条用户聊天指令")
	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("expected all chat bubbles rendered, found=%v,%v,%v texts=%q", ok1, ok2, ok3, tester.Texts())
	}
	if !(r1.Y < r2.Y && r2.Y < r3.Y) {
		t.Fatalf("expected chronological top-to-bottom chat order: y1=%.1f y2=%.1f y3=%.1f", r1.Y, r2.Y, r3.Y)
	}
	if !tester.HasText("你") || !tester.HasText("巡检提醒") {
		t.Fatalf("expected user sender label and system divider in chat view: %q", tester.Texts())
	}
}

func TestOpenHistoricalTaskNoFallbackWithoutSessionBinding(t *testing.T) {
	wb := NewWorkbench(nil, "", "")
	task := protocol.Task{ID: "task-unbound", Title: "无会话旧任务", Status: protocol.TaskCompleted}
	wb.store.tasks = []protocol.Task{task}
	wb.store.bump()
	wb.syncUIState()

	wb.openHistoricalTask(task, true)
	wb.syncUIState()
	if len(wb.uiAgentTabs) != 0 || wb.uiActiveTabID != "" {
		t.Fatalf("unbound historical task must not create a fallback terminal: tabs=%+v active=%q", wb.uiAgentTabs, wb.uiActiveTabID)
	}
	if wb.uiNotice == "" {
		t.Fatal("expected clear notice when historical task has no recorded agent session")
	}
}

func TestLiveSessionIdentityAndAuthoritativeBindings(t *testing.T) {
	w := NewWorkbench(nil, "", "")
	t1 := time.Unix(100, 0)
	t2 := time.Unix(200, 0)
	a := protocol.Task{ID: "task-a", Title: "A"}
	b := protocol.Task{ID: "task-b", Title: "B"}
	sa := protocol.SessionBinding{TaskID: a.ID, Provider: protocol.AgentCodex, ExternalSessionID: "sa", ResumeArgv: []string{"codex", "resume", "sa"}, UpdatedAt: t1}
	sb := protocol.SessionBinding{TaskID: b.ID, Provider: protocol.AgentCodex, ExternalSessionID: "sb", ResumeArgv: []string{"codex", "resume", "sb"}, UpdatedAt: t2}
	w.store.tasks = []protocol.Task{a, b}
	w.store.snapshots[a.ID] = protocol.TaskSnapshot{Task: a, SessionBinding: &sa}
	w.store.setSessionBindings([]protocol.SessionBinding{sa, sb})

	// Exited tab must not match as already open.
	tab := protocol.AgentTab{
		ID: "tab-1", ActiveTaskID: a.ID, ExternalSessionID: "sa", Provider: protocol.AgentCodex,
		PTYSessionID: "pty-1", TerminalStatus: protocol.PTYExited, UpdatedAt: t1,
	}
	w.store.agentTabs = []protocol.AgentTab{tab}
	if got := w.store.openTabForTaskOrSessionLocked(a.ID, &sa); got != nil {
		t.Fatalf("exited tab returned as already open: %+v", got)
	}

	// Running tab with different foreground session must match the live foreground, not stale ActiveTaskID.
	tab.TerminalStatus = protocol.PTYRunning
	w.store.agentTabs[0] = tab
	w.store.updatePTYActivity(protocol.PTYActivity{SessionID: "pty-1", ForegroundProvider: protocol.AgentCodex, ForegroundSessionID: "sb", UpdatedAt: t2})
	if got := w.store.openTabForTaskOrSessionLocked(a.ID, &sa); got != nil {
		t.Fatalf("tab running sb wrongly matched task A: %+v", got)
	}
	if got := w.store.openTabForTaskOrSessionLocked("", &sb); got == nil || got.ID != tab.ID {
		t.Fatalf("native history missed live foreground sb: %+v", got)
	}

	// Hook update newer than launch argv takes precedence on the same process.
	tab.ActiveTaskID = b.ID
	tab.ExternalSessionID = "sb"
	tab.UpdatedAt = t2
	w.store.agentTabs[0] = tab
	w.store.ptyActivities["pty-1"] = protocol.PTYActivity{SessionID: "pty-1", ForegroundProvider: protocol.AgentCodex, ForegroundSessionID: "sa", UpdatedAt: t1}
	if got := w.store.taskIDForTabLocked(tab); got != b.ID {
		t.Fatalf("newer hook updated tab to B, got %q", got)
	}

	// When two tasks share one session, restoring the earlier task preserves explicit ActiveTaskID.
	sbShared := sb
	sbShared.ExternalSessionID = "sa"
	sbShared.UpdatedAt = t2
	w.store.setSessionBindings([]protocol.SessionBinding{sa, sbShared})
	tab.ActiveTaskID = a.ID
	tab.ExternalSessionID = "sa"
	w.store.agentTabs[0] = tab
	w.store.ptyActivities["pty-1"] = protocol.PTYActivity{SessionID: "pty-1", ForegroundProvider: protocol.AgentCodex, ForegroundSessionID: "sa", UpdatedAt: t2}
	if got := w.store.taskIDForTabLocked(tab); got != a.ID {
		t.Fatalf("restored earlier task A showed %q", got)
	}

	// Authoritative setSessionBindings must clear removed bindings instead of resurrecting from stale snapshots.
	w.store.setSessionBindings([]protocol.SessionBinding{sbShared})
	if got := w.store.bindingForTaskLocked(a.ID); got != nil {
		t.Fatalf("cleared binding resurrected from stale snapshot: %+v", got)
	}
}

func TestExternalNotificationAndTrayTargetOpenInspectorWithoutShell(t *testing.T) {
	w := NewWorkbench(nil, "", "")
	task := protocol.Task{ID: "task-ext-review", Title: "External CLI", Status: protocol.TaskWaitingConfirmation}
	req := protocol.PermissionRequest{ID: "perm-1", TaskID: task.ID, Decision: protocol.DecisionPending}
	w.store.tasks = []protocol.Task{task}
	w.store.snapshots[task.ID] = protocol.TaskSnapshot{Task: task, PendingPermissions: []protocol.PermissionRequest{req}}
	w.store.bump()
	w.syncUIState()

	w.HandleNotificationClick("perm:" + task.ID)
	w.syncUIState()
	if w.uiTaskID != task.ID || !w.shouldShowInspector() || len(w.uiRailTasks) != 0 || len(w.uiAgentTabs) != 0 {
		t.Fatalf("notification routing failed: task=%q inspector=%v rail=%d tabs=%d", w.uiTaskID, w.shouldShowInspector(), len(w.uiRailTasks), len(w.uiAgentTabs))
	}

	diffTab := sideTabDiff
	w.focusWorkbenchTarget(trayWorkbenchTarget{TaskID: task.ID, Tab: &diffTab})
	w.syncUIState()
	if w.uiTaskID != task.ID || w.sideTab != sideTabDiff || !w.shouldShowInspector() {
		t.Fatalf("tray diff target failed: task=%q tab=%d inspector=%v", w.uiTaskID, w.sideTab, w.shouldShowInspector())
	}
}

func TestChatBoardAutoScrollsLatestAndKeepsDividerMetadata(t *testing.T) {
	const height = 340
	w := NewWorkbench(nil, "", "")
	w.uiTaskID = "task-long-chat"
	w.uiSnap = &protocol.TaskSnapshot{Task: protocol.Task{ID: "task-long-chat", Status: protocol.TaskActive}}
	for seq := 1; seq <= 35; seq++ {
		w.uiBoard = append(w.uiBoard, protocol.BoardPost{
			Seq: int64(seq), ID: fmt.Sprintf("p%d", seq), AuthorID: protocol.MemberLead, Kind: protocol.PostReply,
			Body: fmt.Sprintf("Chat line %02d", seq),
		})
	}
	w.uiBoard = append(w.uiBoard, protocol.BoardPost{
		Seq: 36, ID: "p36", AuthorID: protocol.MemberMonitor, Kind: protocol.PostMonitorPing,
		Recipients: []string{"verifier"}, RefSHA: "abcdef1234567", Body: "Checkpoint ping",
	})
	tester := ui.NewTester(func(c *ui.Context) { w.renderBoardTab(c, triageBundle{}) }, 410, height)
	tester.Frame()
	last, visible := tester.Find("Checkpoint ping")
	if !visible || last.Y+last.H > height {
		t.Fatalf("latest board message not scrolled into view: y=%v h=%v visible=%v scrollY=%v", last.Y, last.H, visible, w.boardScroll.Y)
	}
	if !tester.HasText("#36") || !tester.HasText("→ @verifier") || !tester.HasText("SHA abcdef1") {
		t.Fatalf("system divider dropped checkpoint metadata: %q", tester.Texts())
	}
}

func TestAGYLiveConversationSwitchResolvesInspectorAndRail(t *testing.T) {
	w := NewWorkbench(nil, "", "")
	task := protocol.Task{ID: "task-a"}
	binding := protocol.SessionBinding{TaskID: task.ID, ExternalSessionID: "a", Provider: "agy"}
	tab := protocol.AgentTab{ID: "tab", PTYSessionID: "pty", ActiveTaskID: task.ID, ExternalSessionID: "a", Provider: "agy", TerminalStatus: protocol.PTYRunning}
	w.store.activeTabID = tab.ID
	w.store.agentTabs = []protocol.AgentTab{tab}
	w.store.tasks = []protocol.Task{task}
	w.store.setSessionBindings([]protocol.SessionBinding{binding})
	w.store.snapshots[task.ID] = protocol.TaskSnapshot{Task: task, Workers: []protocol.Worker{{ID: "worker-a"}}}
	for i, id := range []string{"a", "", "b", "a"} {
		w.store.updatePTYActivity(protocol.PTYActivity{
			SessionID: tab.PTYSessionID, ForegroundProvider: "agy", ForegroundSessionID: id, UpdatedAt: time.Unix(int64(i), 0),
			AGYContext: &protocol.AGYActivityContext{PID: 1, Revision: uint64(i + 1), ConversationID: id},
		})
		w.store.bump()
		w.syncUIState()
		want := ""
		if id == "a" {
			want = task.ID
		}
		if w.uiTaskID != want || w.uiRailTasks[0].Task.ID != want || w.shouldShowInspector() != (want != "") {
			t.Fatalf("conversation %q: task %q, rail %q, inspector %v", id, w.uiTaskID, w.uiRailTasks[0].Task.ID, w.shouldShowInspector())
		}
	}
}

func TestTerminalTitleFollowsNativeSessionUntilRenamed(t *testing.T) {
	w := NewWorkbench(nil, "", "")
	tab := protocol.AgentTab{ID: "tab", Provider: "agy", Title: "旧任务标题", ActiveTaskID: "task-a", ExternalSessionID: "a",
		PTYSessionID: "pty", TerminalStatus: protocol.PTYRunning}
	w.store.agentTabs = []protocol.AgentTab{tab}
	w.store.activeTabID = tab.ID
	w.store.tasks = []protocol.Task{{ID: "task-a", Title: tab.Title}}
	w.store.setSessionBindings([]protocol.SessionBinding{{TaskID: "task-a", Provider: "agy", ExternalSessionID: "a"}})
	w.store.nativeSessionTitles = map[nativeSessionTitleKey]*nativeSessionTitle{
		{provider: "agy", id: "a"}: {fromSession: "会话甲"},
		{provider: "agy", id: "b"}: {fromHistory: "会话乙"},
	}
	tester := ui.NewTester(w.View, 1280, 780)
	for i, tc := range []struct{ session, custom, want string }{
		{"a", "", "会话甲"}, {"", "", "Antigravity"}, {"b", "", "会话乙"},
		{"b", "我的标签", "我的标签"}, {"a", "我的标签", "我的标签"}, {"", "我的标签", "我的标签"},
		{"b", "", "会话乙"}, {"a", "", "会话甲"},
	} {
		w.store.agentTabs[0].CustomTitle = tc.custom
		w.store.setPTYSessions([]protocol.PTYSession{{ID: "pty", TabID: "tab", Status: protocol.PTYRunning, Activity: &protocol.PTYActivity{
			SessionID: "pty", ForegroundProvider: "agy", ForegroundSessionID: tc.session, UpdatedAt: time.Unix(int64(i+1), 0),
			AGYContext: &protocol.AGYActivityContext{ConversationID: tc.session},
		}}})
		w.store.bump()
		tester.Frame()
		if _, ok := tester.AccessByRole(ui.RoleButton, tc.want); !ok {
			t.Fatalf("sidebar missing %q for session %q, custom %q", tc.want, tc.session, tc.custom)
		}
		if _, ok := tester.AccessByRole(ui.RoleText, tc.want); !ok {
			t.Fatalf("header missing %q", tc.want)
		}
		found := false
		for _, e := range w.buildCommandPaletteEntries(tc.want) {
			if e.id == "tab-tab" && e.title == tc.want {
				found = true
			}
		}
		if !found {
			t.Fatalf("terminal palette entry missing %q", tc.want)
		}
	}
}
