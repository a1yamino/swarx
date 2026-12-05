package main

import (
	"bytes"
	"context"
	"encoding/json"
	"image"
	"image/draw"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func intPtr(v int) *int { return &v }

func TestEvaluateAgentTabStatusPriorityAndRedlineMapping(t *testing.T) {
	tab := &protocol.AgentTab{ID: "tab_1", Provider: "codex"}

	tests := []struct {
		name     string
		pty      *protocol.PTYSession
		activity *protocol.PTYActivity
		snap     *protocol.TaskSnapshot
		inbox    *protocol.InboxResponse
		want     AgentTabVisualState
	}{
		{
			name: "nil pty is offline idle",
			want: AgentTabVisualState{Status: protocol.AgentTabIdle, Offline: true},
		},
		{
			name: "clean exit 0 is offline idle",
			pty:  &protocol.PTYSession{ID: "p1", Status: protocol.PTYExited, Activity: &protocol.PTYActivity{State: protocol.AgentTabIdle, ExitCode: intPtr(0)}},
			want: AgentTabVisualState{Status: protocol.AgentTabIdle, Offline: true},
		},
		{
			name: "running idle pty is online idle",
			pty:  &protocol.PTYSession{ID: "p1", Status: protocol.PTYRunning},
			want: AgentTabVisualState{Status: protocol.AgentTabIdle, Offline: false},
		},
		{
			name:     "running pty with working activity is working",
			pty:      &protocol.PTYSession{ID: "p1", Status: protocol.PTYRunning},
			activity: &protocol.PTYActivity{State: protocol.AgentTabWorking},
			want:     AgentTabVisualState{Status: protocol.AgentTabWorking, Offline: false},
		},
		{
			name: "non-delegable redline permission stays yellow waiting",
			pty:  &protocol.PTYSession{ID: "p1", Status: protocol.PTYRunning},
			activity: &protocol.PTYActivity{
				State: protocol.AgentTabWorking,
			},
			snap: &protocol.TaskSnapshot{
				Task: protocol.Task{ID: "t1", Status: protocol.TaskActive},
				Workers: []protocol.Worker{
					{ID: "w1", Status: protocol.WorkerRunning},
				},
				PendingPermissions: []protocol.PermissionRequest{
					{ID: "perm1", Decision: protocol.DecisionPending, NonDelegable: true, ToolName: "bash", CommandOrPath: "git push --force"},
				},
			},
			want: AgentTabVisualState{Status: protocol.AgentTabWaiting, Offline: false},
		},
		{
			name: "waiting overrides working activity and running workers",
			pty:  &protocol.PTYSession{ID: "p1", Status: protocol.PTYRunning},
			activity: &protocol.PTYActivity{
				State: protocol.AgentTabWorking,
			},
			inbox: &protocol.InboxResponse{
				PendingClarifications: []protocol.BoardPost{{ID: "b1"}},
			},
			want: AgentTabVisualState{Status: protocol.AgentTabWaiting, Offline: false},
		},
		{
			name: "error overrides pending waiting permission",
			pty:  &protocol.PTYSession{ID: "p1", Status: protocol.PTYRunning},
			snap: &protocol.TaskSnapshot{
				Task: protocol.Task{ID: "t1", Status: protocol.TaskActive, Round: 1, ReworkLimit: 3},
				Workers: []protocol.Worker{
					{ID: "w1", Round: 1, Status: protocol.WorkerFailed},
				},
				PendingPermissions: []protocol.PermissionRequest{
					{ID: "perm1", Decision: protocol.DecisionPending},
				},
			},
			want: AgentTabVisualState{Status: protocol.AgentTabError, Offline: false},
		},
		{
			name: "merge conflict in inbox surfaces as error",
			pty:  &protocol.PTYSession{ID: "p1", Status: protocol.PTYRunning},
			inbox: &protocol.InboxResponse{
				WaitingMerge: []protocol.MergeConflictInfo{{WorkerID: "w1", Reason: "merge_conflict"}},
			},
			want: AgentTabVisualState{Status: protocol.AgentTabError, Offline: false},
		},
		{
			name: "non-zero pty exit is offline error",
			pty:  &protocol.PTYSession{ID: "p1", Status: protocol.PTYExited, Activity: &protocol.PTYActivity{State: protocol.AgentTabError, ExitCode: intPtr(1)}},
			want: AgentTabVisualState{Status: protocol.AgentTabError, Offline: true},
		},
		{
			name: "completed task ignores round-1 historical failed worker once closed",
			pty:  &protocol.PTYSession{ID: "p1", Status: protocol.PTYRunning},
			snap: &protocol.TaskSnapshot{
				Task: protocol.Task{ID: "t1", Status: protocol.TaskCompleted, Round: 1},
				Workers: []protocol.Worker{
					{ID: "w1", Round: 1, Status: protocol.WorkerFailed},
				},
			},
			want: AgentTabVisualState{Status: protocol.AgentTabIdle, Offline: false},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := EvaluateAgentTabStatus(tab, tc.pty, tc.activity, tc.snap, tc.inbox)
			if got != tc.want {
				t.Fatalf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestAgentTabFourStateRoundTripV4Rendering(t *testing.T) {
	wb := NewWorkbench(nil, "", "")
	tab := protocol.AgentTab{
		ID:          "tab_v4",
		WorkspaceID: "ws_1",
		Title:       "AGY Session",
		Provider:    protocol.AgentAntigravity,
	}
	task := protocol.Task{
		ID:          "task_v4",
		WorkspaceID: "ws_1",
		Title:       "AGY Session",
		Status:      protocol.TaskActive,
		Round:       1,
		ReworkLimit: 3,
	}
	tab.ActiveTaskID = task.ID

	wb.mu.Lock()
	wb.store.workspaces = []protocol.Workspace{{ID: "ws_1", RootPath: "/tmp/ws-v4"}}
	wb.store.agentTabs = []protocol.AgentTab{tab}
	wb.store.tasks = []protocol.Task{task}
	wb.store.ptySessions = []protocol.PTYSession{{ID: "pty_v4", TabID: tab.ID, TaskID: task.ID, Status: protocol.PTYRunning}}
	wb.store.snapshots[task.ID] = protocol.TaskSnapshot{Task: task}
	wb.store.bump()
	wb.mu.Unlock()

	tt := ui.NewTester(wb.View, 1280, 780)
	checkTooltip := func(want string) {
		t.Helper()
		waitUI(t, tt, "indicator "+want, func() bool {
			_, ok := tt.Find("状态:" + want)
			return ok
		})
	}

	// 1. Live Idle (Blue)
	checkTooltip("空闲")

	// 2. Working (Green) via PTY activity burst
	wb.mu.Lock()
	wb.store.ptyActivities["pty_v4"] = protocol.PTYActivity{SessionID: "pty_v4", TabID: tab.ID, State: protocol.AgentTabWorking}
	wb.store.bump()
	wb.mu.Unlock()
	checkTooltip("执行中")

	// 3. Waiting (Yellow) via NonDelegable permission
	wb.mu.Lock()
	snap := wb.store.snapshots[task.ID]
	snap.PendingPermissions = []protocol.PermissionRequest{{ID: "perm_1", Decision: protocol.DecisionPending, NonDelegable: true}}
	wb.store.snapshots[task.ID] = snap
	wb.store.bump()
	wb.mu.Unlock()
	checkTooltip("待确认")

	// 4. Resolve approval -> returns to Working (Green)
	wb.mu.Lock()
	snap.PendingPermissions = nil
	wb.store.snapshots[task.ID] = snap
	wb.store.bump()
	wb.mu.Unlock()
	checkTooltip("执行中")

	// 5. Worker failure / non-zero exit -> Error (Red)
	wb.mu.Lock()
	snap.Workers = []protocol.Worker{{ID: "w1", Round: 1, Status: protocol.WorkerFailed}}
	wb.store.snapshots[task.ID] = snap
	wb.store.bump()
	wb.mu.Unlock()
	checkTooltip("异常")

	// 6. Restart clean session -> back to Idle (Blue)
	wb.mu.Lock()
	snap.Workers = nil
	wb.store.snapshots[task.ID] = snap
	wb.store.ptyActivities["pty_v4"] = protocol.PTYActivity{SessionID: "pty_v4", TabID: tab.ID, State: protocol.AgentTabIdle}
	wb.store.bump()
	wb.mu.Unlock()
	checkTooltip("空闲")
}

func TestShellRailFollowsForegroundActivity(t *testing.T) {
	for _, tabRow := range []bool{false, true} {
		name := "conversation"
		if tabRow {
			name = "tab"
		}
		t.Run(name, func(t *testing.T) {
			w := NewWorkbench(nil, "", "")
			task := protocol.Task{ID: "task", WorkspaceID: "ws", Title: "我的终端", LeadAgent: "shell"}
			session := protocol.PTYSession{ID: "pty", TaskID: task.ID, Status: protocol.PTYRunning}
			w.store.tasks = []protocol.Task{task}
			// A saved resume binding may outlive the foreground process.
			w.store.snapshots[task.ID] = protocol.TaskSnapshot{
				Task: task, SessionBinding: &protocol.SessionBinding{Provider: protocol.AgentAntigravity},
			}
			if tabRow {
				session.TabID = "tab"
				w.store.agentTabs = []protocol.AgentTab{{
					ID: session.TabID, ActiveTaskID: task.ID, PTYSessionID: session.ID,
					Provider: "shell", Title: task.Title, WorkspaceID: task.WorkspaceID,
				}}
			}
			activity := protocol.PTYActivity{SessionID: session.ID, State: protocol.AgentTabIdle,
				ForegroundProvider: "shell", UpdatedAt: time.Unix(1, 0)}
			session.Activity = &activity
			w.store.setPTYSessions([]protocol.PTYSession{session})
			check := func(icon *ui.SVG, state protocol.AgentTabStatus) {
				t.Helper()
				w.syncUIState()
				if len(w.uiRailTasks) != 1 {
					t.Fatalf("sidebar has %d rows", len(w.uiRailTasks))
				}
				row := w.uiRailTasks[0]
				if w.railEntryIcon(row) != icon || w.railEntryVisual(row).Status != state || row.displayTitle() != task.Title {
					t.Fatalf("unexpected sidebar row: %+v", row)
				}
			}
			send := func(act protocol.PTYActivity) {
				t.Helper()
				payload, err := json.Marshal(act)
				if err != nil {
					t.Fatal(err)
				}
				w.HandleStreamEvent(context.Background(), protocol.StreamEvent{Type: protocol.StreamPTYActivity, Payload: payload})
			}
			check(iconAgentShell, protocol.AgentTabIdle)
			agy := activity
			agy.ForegroundProvider, agy.State, agy.UpdatedAt = protocol.AgentAntigravity, protocol.AgentTabWorking, time.Unix(2, 0)
			send(agy)
			check(iconAgentAGY, protocol.AgentTabWorking)
			back := activity
			back.UpdatedAt = time.Unix(3, 0)
			send(back)
			check(iconAgentShell, protocol.AgentTabIdle)
			// Replaying a delayed refresh or event must not reverse the switch.
			session.Activity = &agy
			w.store.setPTYSessions([]protocol.PTYSession{session})
			w.store.bump()
			send(agy)
			check(iconAgentShell, protocol.AgentTabIdle)
			other := back
			other.ForegroundProvider = ""
			other.State = protocol.AgentTabWorking
			other.UpdatedAt = time.Unix(4, 0)
			send(other)
			check(iconAgentShell, protocol.AgentTabWorking)
		})
	}
}

func TestStandaloneShellShowsLiveCodexInRailAndHeader(t *testing.T) {
	for _, test := range []struct{ shell, codex string }{
		{"Shell", "Codex"},
		{"Shell 2", "Codex 2"},
		{"发布日志", "发布日志 · Codex"},
		{"Codex", "Codex"},
	} {
		t.Run(test.shell, func(t *testing.T) {
			w := NewWorkbench(nil, "", "")
			workspace := protocol.Workspace{ID: "ws", RootPath: t.TempDir()}
			tab := protocol.AgentTab{ID: "tab", WorkspaceID: workspace.ID, Title: test.shell, Provider: "shell", PTYSessionID: "pty"}
			shell := protocol.PTYActivity{SessionID: tab.PTYSessionID, TabID: tab.ID, State: protocol.AgentTabIdle,
				ForegroundProvider: "shell", UpdatedAt: time.Unix(1, 0)}
			codex := shell
			codex.ForegroundProvider, codex.UpdatedAt = protocol.AgentCodex, time.Unix(2, 0)
			session := protocol.PTYSession{ID: tab.PTYSessionID, TabID: tab.ID, Status: protocol.PTYRunning}
			w.store.workspaces = []protocol.Workspace{workspace}
			w.store.agentTabs = []protocol.AgentTab{tab}
			w.store.activeTabID = tab.ID
			refresh := func(activity protocol.PTYActivity) {
				session.Activity = &activity
				w.store.setPTYSessions([]protocol.PTYSession{session})
				w.store.bump()
			}
			send := func(eventType protocol.StreamEventType, value any) {
				t.Helper()
				payload, err := json.Marshal(value)
				if err != nil {
					t.Fatal(err)
				}
				w.HandleStreamEvent(context.Background(), protocol.StreamEvent{Type: eventType, Payload: payload})
			}
			refresh(shell)
			tt := ui.NewTester(w.View, 1280, 780)
			var shellGlyph []byte
			check := func(title, gone string, icon *ui.SVG) {
				t.Helper()
				tt.Frame()
				topTab, ok := tt.AccessByRole(ui.RoleTab, test.shell)
				if !ok || topTab.Offscreen || !topTab.Selected {
					t.Fatalf("top tab should retain the selected terminal's persisted title %q: %+v", test.shell, topTab)
				}
				// Sample only the leading glyph: a stable tab name can otherwise hide a stale icon.
				r := topTab.Bounds
				point := image.Pt(int(r.X)+8, int(r.Y+r.H/2)-7)
				glyph := image.NewRGBA(image.Rect(0, 0, 12, 14))
				draw.Draw(glyph, glyph.Bounds(), tt.Image(), point, draw.Src)
				if shellGlyph == nil {
					shellGlyph = glyph.Pix
				}
				if bytes.Equal(shellGlyph, glyph.Pix) != (icon == iconAgentShell) {
					t.Fatalf("top tab glyph did not follow foreground change to %q", title)
				}

				rail, ok := tt.AccessByRole(ui.RoleButton, title)
				if !ok || rail.Offscreen {
					t.Fatalf("sidebar should show the foreground title %q: %+v", title, rail)
				}
				header, ok := tt.AccessByRole(ui.RoleText, title)
				if !ok || header.Offscreen || header.Bounds.Y < topTab.Bounds.Y+topTab.Bounds.H {
					t.Fatalf("terminal pane header below the top tab should show the foreground title %q: %+v", title, header)
				}
				if gone != title {
					if _, ok := tt.AccessByRole(ui.RoleButton, gone); ok {
						t.Fatalf("outdated foreground title %q remains in the sidebar", gone)
					}
					if _, ok := tt.AccessByRole(ui.RoleText, gone); ok {
						t.Fatalf("outdated foreground title %q remains in the terminal pane", gone)
					}
				}
				if len(w.uiRailTasks) != 1 || w.railEntryIcon(w.uiRailTasks[0]) != icon {
					t.Fatalf("wrong rail icon for %q: %+v", title, w.uiRailTasks)
				}
				if active := w.activeAgentTab(); active == nil || active.Title != test.shell || active.Provider != "shell" ||
					active.ActiveTaskID != "" || active.ExternalSessionID != "" || len(active.ResumeArgv) != 0 {
					t.Fatalf("live presentation changed the underlying tab: %+v", active)
				}
			}
			check(test.shell, test.codex, iconAgentShell)
			send(protocol.StreamPTYActivity, codex)
			check(test.codex, test.shell, iconAgentCodex)
			shell.UpdatedAt = time.Unix(3, 0)
			send(protocol.StreamPTYActivity, shell)
			check(test.shell, test.codex, iconAgentShell)
			refresh(codex)
			send(protocol.StreamPTYActivity, codex)
			check(test.shell, test.codex, iconAgentShell)
			codex.UpdatedAt = time.Unix(4, 0)
			refresh(codex)
			check(test.codex, test.shell, iconAgentCodex)
			tab.PTYSessionID = "replacement"
			send(protocol.StreamTabUpdated, tab)
			codex.UpdatedAt = time.Unix(5, 0)
			send(protocol.StreamPTYActivity, codex)
			check(test.shell, test.codex, iconAgentShell)
			session.ID, codex.SessionID, codex.UpdatedAt = tab.PTYSessionID, tab.PTYSessionID, time.Unix(6, 0)
			refresh(codex)
			check(test.codex, test.shell, iconAgentCodex)
			// The exit activity can arrive before the inventory refresh.
			exit := codex
			exit.ExitCode, exit.UpdatedAt = intPtr(0), time.Unix(7, 0)
			send(protocol.StreamPTYActivity, exit)
			check(test.shell, test.codex, iconAgentShell)
			refresh(codex)
			check(test.shell, test.codex, iconAgentShell)
		})
	}
}
