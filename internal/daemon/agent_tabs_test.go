package daemon

import (
	"context"
	"testing"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestAgentTabsCRUDAutoBindAndNewSessionReset(t *testing.T) {
	_, cli, repoDir := startTestDaemon(t, nil)
	ctx := context.Background()

	// 1. Create an independent AgentTab.
	created, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: repoDir,
		Title:         "Codex Main",
		Provider:      "codex",
		Cwd:           repoDir,
	})
	if err != nil {
		t.Fatalf("CreateAgentTab: %v", err)
	}
	if created.ID == "" || created.ActiveTaskID != "" {
		t.Fatalf("unexpected initial tab: %+v", created)
	}

	// 2. Rename & pin via UpdateAgentTab, then ListAgentTabs.
	pinned := true
	newTitle := "Codex Feature"
	updated, err := cli.UpdateAgentTab(ctx, created.ID, protocol.UpdateAgentTabRequest{
		Title:  &newTitle,
		Pinned: &pinned,
	})
	if err != nil {
		t.Fatalf("UpdateAgentTab: %v", err)
	}
	if updated.Title != "Codex Feature" || !updated.Pinned {
		t.Fatalf("unexpected updated tab: %+v", updated)
	}

	listResp, err := cli.ListAgentTabs(ctx, updated.WorkspaceID, false)
	if err != nil || len(listResp.Tabs) != 1 || listResp.Tabs[0].ID != created.ID {
		t.Fatalf("ListAgentTabs = %+v (%v)", listResp, err)
	}

	// 3. Launching a Swarm task from inside this tab (SWARX_TAB_ID) auto-binds ActiveTaskID.
	t.Setenv("SWARX_TAB_ID", created.ID)
	taskResp, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir,
		Title:         "Swarm Collaboration 1",
		Goal:          "Refactor billing",
		LeadAgent:     protocol.AgentCodex,
		LeadProfile:   "self",
	})
	if err != nil {
		t.Fatalf("CreateTask with SWARX_TAB_ID: %v", err)
	}
	afterBind, err := cli.ListAgentTabs(ctx, updated.WorkspaceID, false)
	if err != nil || len(afterBind.Tabs) != 1 || afterBind.Tabs[0].ActiveTaskID != taskResp.Task.ID {
		t.Fatalf("expected tab ActiveTaskID bound to %s, got %+v (%v)", taskResp.Task.ID, afterBind, err)
	}

	// 4. First BindAgentTabSession records external session without dropping ActiveTaskID.
	afterFirstSess, err := cli.BindAgentTabSession(ctx, created.ID, protocol.BindTabSessionRequest{
		Provider:          "codex",
		ExternalSessionID: "sess-aaa",
	})
	if err != nil {
		t.Fatalf("BindAgentTabSession #1: %v", err)
	}
	if afterFirstSess.ActiveTaskID != taskResp.Task.ID || afterFirstSess.ExternalSessionID != "sess-aaa" {
		t.Fatalf("expected active_task_id preserved on initial bind, got %+v", afterFirstSess)
	}

	// 5. Running /new inside the terminal reports a NEW external_session_id -> clears ActiveTaskID
	// while keeping the underlying Swarm Task intact.
	afterNew, err := cli.BindAgentTabSession(ctx, created.ID, protocol.BindTabSessionRequest{
		Provider:          "codex",
		ExternalSessionID: "sess-bbb",
	})
	if err != nil {
		t.Fatalf("BindAgentTabSession /new: %v", err)
	}
	if afterNew.ActiveTaskID != "" || afterNew.ExternalSessionID != "sess-bbb" {
		t.Fatalf("expected /new session change to clear ActiveTaskID, got %+v", afterNew)
	}
	if _, err := cli.GetTask(ctx, taskResp.Task.ID); err != nil {
		t.Fatalf("original task must remain intact after /new reset: %v", err)
	}

	// 6. Deleting the tab removes only the tab and keeps Swarm history intact.
	if err := cli.DeleteAgentTab(ctx, created.ID); err != nil {
		t.Fatalf("DeleteAgentTab: %v", err)
	}
	afterDelete, err := cli.ListAgentTabs(ctx, updated.WorkspaceID, true)
	if err != nil || len(afterDelete.Tabs) != 0 {
		t.Fatalf("expected 0 tabs after delete, got %+v (%v)", afterDelete, err)
	}
	if _, err := cli.GetTask(ctx, taskResp.Task.ID); err != nil {
		t.Fatalf("task must remain intact after DeleteAgentTab: %v", err)
	}
	_ = client.ListTasksFilter{}
}
