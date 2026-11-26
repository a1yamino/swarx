package daemon

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestShellTabTaskCreationSyncsPTYPreventsDuplicateAndBindsSession(t *testing.T) {
	srv, baseCli, repoDir := startTestDaemon(t, nil)
	ctx := context.Background()

	// Build a tiny fake agy binary so argv[0] is literally "agy" in foregroundProgram().
	binDir := t.TempDir()
	fakeAGYSrc := filepath.Join(binDir, "agy.go")
	fakeAGY := filepath.Join(binDir, "agy")
	if err := os.WriteFile(fakeAGYSrc, []byte("package main\nimport \"time\"\nfunc main(){ time.Sleep(30 * time.Second) }\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command("go", "build", "-o", fakeAGY, fakeAGYSrc).CombinedOutput(); err != nil {
		t.Fatalf("build fake agy: %v\n%s", err, out)
	}

	tab, err := baseCli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: repoDir,
		Title:         "Shell",
		Provider:      "shell",
		Cwd:           repoDir,
	})
	if err != nil {
		t.Fatalf("CreateAgentTab: %v", err)
	}

	ptyResp, err := baseCli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		TabID:         tab.ID,
		WorkspacePath: repoDir,
		Command:       fakeAGY,
		Args:          []string{"--conversation", "conv-shell-1"},
		Cwd:           repoDir,
		Cols:          80,
		Rows:          24,
	})
	if err != nil {
		t.Fatalf("CreatePTYSession: %v", err)
	}
	t.Cleanup(func() {
		if srv.PTYManager() != nil {
			_ = srv.PTYManager().CloseSession(ptyResp.Session.ID)
		}
	})

	// Canonical workspace_id must be used on PTY sessions, not the raw path.
	if ptyResp.Session.WorkspaceID != tab.WorkspaceID {
		t.Fatalf("expected canonical workspace_id %q, got %q", tab.WorkspaceID, ptyResp.Session.WorkspaceID)
	}

	// Wait briefly so foreground process group is visible to ObserveManagedBinding.
	time.Sleep(100 * time.Millisecond)

	// Simulate creating a task from inside the Shell-first PTY: SWARX_TAB_ID and
	// SWARX_PTY_SESSION_ID are present, but SWARX_TASK_ID is empty.
	t.Setenv("SWARX_TAB_ID", tab.ID)
	ptyCli := client.New(client.Options{
		SocketPath:       srv.SocketPath(),
		DisableAutoStart: true,
		LeadSource:       "pty:" + ptyResp.Session.ID,
		ManagedSession: &protocol.ManagedSession{
			TabID:         tab.ID,
			PTYID:         ptyResp.Session.ID,
			AGYID:         "conv-shell-1",
			HasAGYContext: true,
		},
	})
	defer ptyCli.Close()

	created, err := ptyCli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Shell Tab Task",
		Goal:          "Verify PTY task sync and auto session binding",
		LeadAgent:     protocol.AgentAntigravity,
		LeadProfile:   "self",
	})
	if err != nil {
		t.Fatalf("CreateTask from shell tab PTY: %v", err)
	}
	taskID := created.Task.ID

	// 1. Live PTY and persisted row must now carry task_id.
	sessions, err := baseCli.ListPTYSessions(ctx, client.ListPTYFilter{})
	if err != nil || len(sessions.Sessions) != 1 || sessions.Sessions[0].TaskID != taskID {
		t.Fatalf("expected live PTY bound to task %q, got %+v (%v)", taskID, sessions, err)
	}

	// 2. Non-takeover CreatePTYSession for the same tab must be rejected with ErrConflict.
	if _, err := baseCli.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		TabID:         tab.ID,
		WorkspacePath: repoDir,
		Command:       "/bin/sh",
		Cwd:           repoDir,
	}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict creating duplicate PTY on tab, got %v", err)
	}

	// 3. Managed session binding must be recorded on both task_session_bindings and agent_tabs.
	snap, err := baseCli.GetTask(ctx, taskID)
	if err != nil {
		t.Fatalf("GetTask: %v", err)
	}
	if snap.SessionBinding == nil || snap.SessionBinding.Provider != protocol.AgentAntigravity ||
		snap.SessionBinding.ExternalSessionID != "conv-shell-1" {
		t.Fatalf("expected task_session_bindings populated, got %+v", snap.SessionBinding)
	}
	tabs, err := baseCli.ListAgentTabs(ctx, tab.WorkspaceID, false)
	if err != nil || len(tabs.Tabs) != 1 {
		t.Fatalf("ListAgentTabs: %+v (%v)", tabs, err)
	}
	if tabs.Tabs[0].ActiveTaskID != taskID || tabs.Tabs[0].ExternalSessionID != "conv-shell-1" ||
		tabs.Tabs[0].Provider != protocol.AgentAntigravity {
		t.Fatalf("expected agent_tab synced with task and external session, got %+v", tabs.Tabs[0])
	}

	// 4. Reverse path (L3): switching external session on the tab clears active_task_id and live PTY task_id.
	afterNew, err := baseCli.BindAgentTabSession(ctx, tab.ID, protocol.BindTabSessionRequest{
		Provider:          protocol.AgentAntigravity,
		ExternalSessionID: "conv-shell-2",
	})
	if err != nil {
		t.Fatalf("BindAgentTabSession /new: %v", err)
	}
	if afterNew.ActiveTaskID != "" {
		t.Fatalf("expected active_task_id cleared, got %+v", afterNew)
	}
	sessionsAfter, err := baseCli.ListPTYSessions(ctx, client.ListPTYFilter{})
	if err != nil || len(sessionsAfter.Sessions) != 1 || sessionsAfter.Sessions[0].TaskID != "" {
		t.Fatalf("expected live PTY task_id cleared on session unbind, got %+v (%v)", sessionsAfter, err)
	}
}
