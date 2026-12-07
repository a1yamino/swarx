package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestAgentTabsCRUDAutoBindAndNewSessionReset(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)

	created, err := h.lead.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: h.repo, Title: "Codex Main", Provider: "codex", Cwd: h.repo,
	})
	if err != nil || created.ID == "" || created.ActiveTaskID != "" {
		t.Fatalf("CreateAgentTab: %+v (%v)", created, err)
	}
	pinned, newTitle := true, "Codex Feature"
	updated, err := h.lead.UpdateAgentTab(ctx, created.ID, protocol.UpdateAgentTabRequest{Title: &newTitle, Pinned: &pinned})
	if err != nil || updated.Title != "Codex Feature" || !updated.Pinned {
		t.Fatalf("UpdateAgentTab: %+v (%v)", updated, err)
	}
	if list, err := h.lead.ListAgentTabs(ctx, updated.WorkspaceID, false); err != nil || len(list.Tabs) != 1 || list.Tabs[0].ID != created.ID {
		t.Fatalf("ListAgentTabs: %+v (%v)", list, err)
	}

	// Launching a Swarm task from inside this tab (SWARX_TAB_ID) auto-binds ActiveTaskID.
	t.Setenv("SWARX_TAB_ID", created.ID)
	task := h.createTask(protocol.CreateTaskRequest{Title: "Swarm 1", Goal: "Refactor billing", LeadAgent: protocol.AgentCodex, LeadProfile: "self"})
	if list, err := h.lead.ListAgentTabs(ctx, updated.WorkspaceID, false); err != nil || len(list.Tabs) != 1 || list.Tabs[0].ActiveTaskID != task.ID {
		t.Fatalf("expected ActiveTaskID=%s, got %+v (%v)", task.ID, list, err)
	}

	// First session bind keeps ActiveTaskID; /new session change clears ActiveTaskID while preserving Task.
	if s1, err := h.lead.BindAgentTabSession(ctx, created.ID, protocol.BindTabSessionRequest{Provider: "codex", ExternalSessionID: "sess-aaa"}); err != nil || s1.ActiveTaskID != task.ID || s1.ExternalSessionID != "sess-aaa" {
		t.Fatalf("BindAgentTabSession #1: %+v (%v)", s1, err)
	}
	if s2, err := h.lead.BindAgentTabSession(ctx, created.ID, protocol.BindTabSessionRequest{Provider: "codex", ExternalSessionID: "sess-bbb"}); err != nil || s2.ActiveTaskID != "" || s2.ExternalSessionID != "sess-bbb" {
		t.Fatalf("BindAgentTabSession /new: %+v (%v)", s2, err)
	}
	_, err = h.lead.GetTask(ctx, task.ID)
	testutil.NoError(t, err, "task preserved after /new")

	testutil.NoError(t, h.lead.DeleteAgentTab(ctx, created.ID))
	if list, err := h.lead.ListAgentTabs(ctx, updated.WorkspaceID, true); err != nil || len(list.Tabs) != 0 {
		t.Fatalf("expected 0 tabs after delete, got %+v (%v)", list, err)
	}
	_, err = h.lead.GetTask(ctx, task.ID)
	testutil.NoError(t, err, "task preserved after DeleteAgentTab")
}

func TestShellTabTaskCreationSyncsPTYPreventsDuplicateAndBindsSession(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)

	binDir := t.TempDir()
	fakeAGYSrc, fakeAGY := filepath.Join(binDir, "agy.go"), filepath.Join(binDir, "agy")
	testutil.NoError(t, os.WriteFile(fakeAGYSrc, []byte("package main\nimport \"time\"\nfunc main(){ time.Sleep(30 * time.Second) }\n"), 0o600))
	if out, err := exec.Command("go", "build", "-o", fakeAGY, fakeAGYSrc).CombinedOutput(); err != nil {
		t.Fatalf("build fake agy: %v\n%s", err, out)
	}

	tab, err := h.lead.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{WorkspacePath: h.repo, Title: "Shell", Provider: "shell", Cwd: h.repo})
	testutil.NoError(t, err)
	ptyResp, err := h.lead.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		TabID: tab.ID, WorkspacePath: h.repo, Command: fakeAGY, Args: []string{"--conversation", "conv-shell-1"}, Cwd: h.repo, Cols: 80, Rows: 24,
	})
	testutil.NoError(t, err)
	t.Cleanup(func() {
		if h.srv.PTYManager() != nil {
			_ = h.srv.PTYManager().CloseSession(ptyResp.Session.ID)
		}
	})
	if ptyResp.Session.WorkspaceID != tab.WorkspaceID {
		t.Fatalf("canonical workspace_id = %q, want %q", ptyResp.Session.WorkspaceID, tab.WorkspaceID)
	}
	time.Sleep(100 * time.Millisecond)

	t.Setenv("SWARX_TAB_ID", tab.ID)
	ptyCli := h.client(client.Options{
		LeadSource: "pty:" + ptyResp.Session.ID,
		ManagedSession: &protocol.ManagedSession{
			TabID: tab.ID, PTYID: ptyResp.Session.ID, AGYID: "conv-shell-1", HasAGYContext: true,
		},
	})
	created, err := ptyCli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: h.repo, Title: "Shell Tab Task", Goal: "Sync PTY and session binding", LeadAgent: protocol.AgentAntigravity, LeadProfile: "self",
	})
	testutil.NoError(t, err)
	taskID := created.Task.ID

	if sessions, err := h.lead.ListPTYSessions(ctx, client.ListPTYFilter{}); err != nil || len(sessions.Sessions) != 1 || sessions.Sessions[0].TaskID != taskID {
		t.Fatalf("live PTY not bound to task %q: %+v (%v)", taskID, sessions, err)
	}
	if _, err := h.lead.CreatePTYSession(ctx, protocol.CreatePTYRequest{TabID: tab.ID, WorkspacePath: h.repo, Command: "/bin/sh", Cwd: h.repo}); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("expected ErrConflict for duplicate PTY on tab, got %v", err)
	}
	if snap, err := h.lead.GetTask(ctx, taskID); err != nil || snap.SessionBinding == nil || snap.SessionBinding.Provider != protocol.AgentAntigravity || snap.SessionBinding.ExternalSessionID != "conv-shell-1" {
		t.Fatalf("expected task_session_bindings populated, got %+v (%v)", snap, err)
	}
	if tabs, err := h.lead.ListAgentTabs(ctx, tab.WorkspaceID, false); err != nil || len(tabs.Tabs) != 1 || tabs.Tabs[0].ActiveTaskID != taskID || tabs.Tabs[0].ExternalSessionID != "conv-shell-1" || tabs.Tabs[0].Provider != protocol.AgentAntigravity {
		t.Fatalf("expected agent_tab synced, got %+v (%v)", tabs, err)
	}

	// Reverse path (L3): switching external session clears active_task_id and live PTY task_id.
	if afterNew, err := h.lead.BindAgentTabSession(ctx, tab.ID, protocol.BindTabSessionRequest{Provider: protocol.AgentAntigravity, ExternalSessionID: "conv-shell-2"}); err != nil || afterNew.ActiveTaskID != "" {
		t.Fatalf("expected active_task_id cleared, got %+v (%v)", afterNew, err)
	}
	if sessionsAfter, err := h.lead.ListPTYSessions(ctx, client.ListPTYFilter{}); err != nil || len(sessionsAfter.Sessions) != 1 || sessionsAfter.Sessions[0].TaskID != "" {
		t.Fatalf("expected live PTY task_id cleared, got %+v (%v)", sessionsAfter, err)
	}
}

func TestTerminalRetentionLegacyParameterRetryAndBusyRemoval(t *testing.T) {
	t.Run("legacy-keep-after-loss-and-retry", func(t *testing.T) {
		ctx := t.Context()
		dir := testSocketDir(t)
		srv, err := NewServer(Config{
			StateDir: dir, SocketPath: filepath.Join(dir, "d.sock"), HolderExecutable: "/unused",
			Runtime: noopRuntime{}, MonitorInterval: -1, DisableGlobalConfig: true,
		})
		testutil.NoError(t, err)
		t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
		call := func(method, path, body string, status int) protocol.AgentTab {
			t.Helper()
			resp := httptest.NewRecorder()
			srv.Handler().ServeHTTP(resp, httptest.NewRequestWithContext(ctx, method, path, strings.NewReader(body)))
			if resp.Code != status {
				t.Fatalf("%s %s returned %d: %s", method, path, resp.Code, resp.Body.String())
			}
			var tab protocol.AgentTab
			if status < 300 {
				testutil.NoError(t, json.Unmarshal(resp.Body.Bytes(), &tab))
			}
			return tab
		}
		tab := call(http.MethodPost, protocol.PathAgentTabs, `{"workspace_path":"`+dir+`","keep_after_loss":false}`, http.StatusCreated)
		if !tab.KeepAfterLoss {
			t.Fatalf("legacy creation disabled recovery: %+v", tab)
		}
		path := protocol.PathAgentTabs + "/" + tab.ID
		call(http.MethodPost, path+"/retry", "", http.StatusConflict)
		instance, err := srv.store.CreatePTYSession(ctx, protocol.PTYSession{
			WorkspaceID: tab.WorkspaceID, TabID: tab.ID, Command: "/bin/sh", Cwd: dir, Status: protocol.PTYLost,
		})
		testutil.NoError(t, err)
		_, err = srv.store.SetStartedTabPTY(ctx, tab.ID, instance)
		testutil.NoError(t, err)
		srv.recoveryErrors.Store(tab.ID, "directory is unavailable")

		tab = call(http.MethodPatch, path, `{"keep_after_loss":false,"pinned":true}`, http.StatusOK)
		if !tab.KeepAfterLoss || !tab.Pinned || tab.RecoveryError == "" || len(srv.terminalWake) != 0 {
			t.Fatalf("legacy false changed recovery or dropped metadata: %+v", tab)
		}
		tab = call(http.MethodPatch, path, `{"keep_after_loss":true}`, http.StatusOK)
		if tab.RecoveryError != "" || len(srv.terminalWake) != 1 {
			t.Fatalf("legacy true did not request retry: %+v", tab)
		}
		<-srv.terminalWake
		srv.recoveryErrors.Store(tab.ID, "directory is unavailable")
		tab = call(http.MethodPost, path+"/retry", "", http.StatusOK)
		if tab.RecoveryError != "" || tab.PTYSessionID != instance.ID || len(srv.terminalWake) != 1 {
			t.Fatalf("retry did not schedule lost instance: %+v", tab)
		}
		tab = call(http.MethodPost, path+"/end", "", http.StatusOK)
		if tab.TerminalStatus != protocol.PTYExited {
			t.Fatalf("ended terminal did not stay exited: %+v", tab)
		}
		call(http.MethodPost, path+"/retry", "", http.StatusConflict)
	})

	t.Run("direct-pty-stable-tab-and-competing-daemon", func(t *testing.T) {
		ctx := t.Context()
		h := newHarness(t, nil)
		started, err := h.lead.CreatePTYSession(ctx, protocol.CreatePTYRequest{Cwd: h.repo, Command: "/bin/sh", Args: []string{"-c", "read answer"}})
		testutil.NoError(t, err)
		id, tabID := started.Session.ID, started.Session.TabID
		if tabID == "" {
			t.Fatal("direct PTY creation returned no stable tab ID")
		}
		if list, err := h.lead.ListAgentTabs(ctx, "", false); err != nil || len(list.Tabs) != 1 || list.Tabs[0].PTYSessionID != id || list.Tabs[0].ID != tabID {
			t.Fatalf("terminal listing: %+v (%v)", list, err)
		}
		if err := h.lead.DeleteAgentTab(ctx, tabID); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("removing tab with busy command: %v", err)
		}
		if live, err := h.lead.GetPTYSession(ctx, id); err != nil || live.Status != protocol.PTYRunning {
			t.Fatalf("active command lost: %+v (%v)", live, err)
		}
		if ended, err := h.lead.EndAgentTab(ctx, tabID); err != nil || ended.TerminalStatus != protocol.PTYExited {
			t.Fatalf("explicit end: %+v (%v)", ended, err)
		}
		testutil.NoError(t, h.lead.DeleteAgentTab(ctx, tabID))

		// Competing daemon cannot open or migrate database while active daemon holds lease.
		db := filepath.Join(t.TempDir(), "must-not-exist.db")
		if err := Run(context.Background(), Config{SocketPath: h.srv.SocketPath(), DBPath: db}); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("competing daemon: %v", err)
		}
		if _, err := os.Stat(db); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("competing daemon opened database: %v", err)
		}
	})

	t.Run("external-session-binding-and-tab-auto-resolution", func(t *testing.T) {
		ctx := t.Context()
		h := newHarness(t, nil)

		codexCli := client.New(client.Options{
			SocketPath:       h.srv.SocketPath(),
			DisableAutoStart: true,
			LeadSource:       "codex:sess-ext-codex",
		})
		defer codexCli.Close()
		claudeCli := client.New(client.Options{
			SocketPath:       h.srv.SocketPath(),
			DisableAutoStart: true,
			LeadSource:       "claude:sess-ext-claude",
		})
		defer claudeCli.Close()

		codexTask, err := codexCli.CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: h.repo, Title: "External Codex Task", Goal: "Verify external session mapping", LeadAgent: protocol.AgentCodex,
		})
		testutil.NoError(t, err)
		claudeTask, err := claudeCli.CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: h.repo, Title: "External Claude Task", Goal: "Verify claude session mapping", LeadAgent: protocol.AgentClaude,
		})
		testutil.NoError(t, err)

		// Both external tasks must record task_session_bindings and appear in ListTasks(include_workspaces=true).
		codexSnap, err := h.lead.GetTask(ctx, codexTask.Task.ID)
		testutil.NoError(t, err)
		if codexSnap.SessionBinding == nil || codexSnap.SessionBinding.Provider != protocol.AgentCodex ||
			codexSnap.SessionBinding.ExternalSessionID != "sess-ext-codex" ||
			!slices.Equal(codexSnap.SessionBinding.ResumeArgv, []string{"codex", "resume", "sess-ext-codex"}) {
			t.Fatalf("unexpected codex external binding: %+v", codexSnap.SessionBinding)
		}
		listed, err := h.lead.ListTasks(ctx, client.ListTasksFilter{IncludeWorkspaces: true})
		testutil.NoError(t, err)
		if len(listed.SessionBindings) < 2 {
			t.Fatalf("expected session bindings in ListTasksResponse, got %+v", listed.SessionBindings)
		}

		// Opening a workbench tab for that external session automatically links its task.
		resumedTab, err := h.lead.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
			WorkspacePath:     h.repo,
			Title:             "Codex",
			Provider:          protocol.AgentCodex,
			Cwd:               h.repo,
			ExternalSessionID: "sess-ext-codex",
			ResumeArgv:        []string{"codex", "resume", "sess-ext-codex"},
		})
		testutil.NoError(t, err)
		if resumedTab.ActiveTaskID != codexTask.Task.ID {
			t.Fatalf("CreateAgentTab ActiveTaskID = %q, want %q", resumedTab.ActiveTaskID, codexTask.Task.ID)
		}

		// A plain shell tab that later reports a known agent session via hook auto-links to that task,
		// and switching to a fresh unrelated session clears the old task link (L3).
		shellTab, err := h.lead.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
			WorkspacePath: h.repo, Title: "Shell", Provider: "shell", Cwd: h.repo,
		})
		testutil.NoError(t, err)
		ptyResp, err := h.lead.CreatePTYSession(ctx, protocol.CreatePTYRequest{
			WorkspacePath: h.repo, Cwd: h.repo, TabID: shellTab.ID, Command: "/bin/sh", Args: []string{"-c", "read answer"},
		})
		testutil.NoError(t, err)
		defer func() { _ = h.lead.DeletePTYSession(ctx, ptyResp.Session.ID) }()

		linked, err := h.lead.BindAgentTabSession(ctx, shellTab.ID, protocol.BindTabSessionRequest{
			Provider:          protocol.AgentClaude,
			PTYSessionID:      ptyResp.Session.ID,
			ExternalSessionID: "sess-ext-claude",
			Cwd:               h.repo,
			ResumeArgv:        []string{"claude", "--resume", "sess-ext-claude"},
		})
		testutil.NoError(t, err)
		if linked.ActiveTaskID != claudeTask.Task.ID {
			t.Fatalf("BindAgentTabSession ActiveTaskID = %q, want %q", linked.ActiveTaskID, claudeTask.Task.ID)
		}

		fresh, err := h.lead.BindAgentTabSession(ctx, shellTab.ID, protocol.BindTabSessionRequest{
			Provider:          protocol.AgentClaude,
			PTYSessionID:      ptyResp.Session.ID,
			ExternalSessionID: "sess-fresh-unrelated",
			Cwd:               h.repo,
			ResumeArgv:        []string{"claude", "--resume", "sess-fresh-unrelated"},
		})
		testutil.NoError(t, err)
		if fresh.ActiveTaskID != "" {
			t.Fatalf("switching to an unrelated session leaked old ActiveTaskID %q", fresh.ActiveTaskID)
		}

		// Late stale hook for superseded session on the same PTY must be rejected (L3).
		if _, err := h.lead.BindAgentTabSession(ctx, shellTab.ID, protocol.BindTabSessionRequest{
			Provider:          protocol.AgentClaude,
			PTYSessionID:      ptyResp.Session.ID,
			ExternalSessionID: "sess-ext-claude",
			Cwd:               h.repo,
			ResumeArgv:        []string{"claude", "--resume", "sess-ext-claude"},
		}); !protocol.IsCode(err, protocol.ErrConflict) {
			t.Fatalf("expected ErrConflict for superseded same-PTY late hook, got %v", err)
		}
		afterLate, err := h.lead.GetAgentTab(ctx, shellTab.ID)
		testutil.NoError(t, err)
		if afterLate.ActiveTaskID != "" || afterLate.ExternalSessionID != "sess-fresh-unrelated" {
			t.Fatalf("late hook mutated tab: %+v", afterLate)
		}
	})

	t.Run("read-does-not-rebind-and-shell-does-not-copy-stale-agent", func(t *testing.T) {
		ctx := t.Context()
		h := newHarness(t, nil)

		// 1. Clearing an external session binding must stay cleared across GetTask reads.
		extCli := h.leadClient("codex:ext-clear-1")
		created, err := extCli.CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: h.repo, Title: "Clearable", Goal: "Clearable", LeadAgent: protocol.AgentCodex,
		})
		testutil.NoError(t, err)
		testutil.NoError(t, extCli.ClearTaskSessionBinding(ctx, created.Task.ID))
		snap, err := extCli.GetTask(ctx, created.Task.ID)
		testutil.NoError(t, err)
		if snap.SessionBinding != nil {
			t.Fatalf("GetTask resurrected cleared binding: %+v", snap.SessionBinding)
		}

		// 2. Reading an ownerless task from an external session must not hijack its binding.
		ownerless, err := h.userClient().CreateTask(ctx, protocol.CreateTaskRequest{
			WorkspacePath: h.repo, Title: "Ownerless GUI", Goal: "Ownerless GUI", LeadAgent: protocol.AgentCodex,
		})
		testutil.NoError(t, err)
		otherSnap, err := h.leadClient("codex:unrelated-reader").GetTask(ctx, ownerless.Task.ID)
		testutil.NoError(t, err)
		if otherSnap.SessionBinding != nil {
			t.Fatalf("GetTask bound unrelated external reader: %+v", otherSnap.SessionBinding)
		}

		// 3. Creating a task from a foreground plain Shell must not copy a previous agent hook's session.
		shellTab, err := h.lead.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
			WorkspacePath: h.repo, Title: "Shell", Provider: "shell", Cwd: h.repo,
		})
		testutil.NoError(t, err)
		ps, err := h.lead.CreatePTYSession(ctx, protocol.CreatePTYRequest{
			TabID: shellTab.ID, WorkspacePath: h.repo, Cwd: h.repo, Command: "/bin/sh", Args: []string{"-c", "read input"},
		})
		testutil.NoError(t, err)
		defer func() { _ = h.lead.DeletePTYSession(ctx, ps.Session.ID) }()
		_, err = h.lead.BindAgentTabSession(ctx, shellTab.ID, protocol.BindTabSessionRequest{
			Provider:          protocol.AgentCodex,
			ExternalSessionID: "old-agent-sess",
			PTYSessionID:      ps.Session.ID,
			ResumeArgv:        []string{"codex", "resume", "old-agent-sess"},
		})
		testutil.NoError(t, err)
		shellTask, err := h.leadClient("pty:"+ps.Session.ID).CreateTask(ctx, protocol.CreateTaskRequest{
			TabID: shellTab.ID, WorkspacePath: h.repo, Title: "Shell Task", Goal: "Shell Task", LeadAgent: protocol.AgentCodex,
		})
		testutil.NoError(t, err)
		shellSnap, err := h.lead.GetTask(ctx, shellTask.Task.ID)
		testutil.NoError(t, err)
		if shellSnap.SessionBinding != nil {
			t.Fatalf("task created from foreground shell inherited stale agent session: %+v", shellSnap.SessionBinding)
		}
	})
}
