package daemon

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestAGYActivityContextSwitchesTaskWithoutRebindingHistory(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t, nil)
	dir := t.TempDir()
	agy, pidFile := filepath.Join(dir, "agy"), filepath.Join(dir, "pid")
	testutil.NoError(t, os.WriteFile(agy, []byte("#!/bin/sh\nprintf '%s\\n' \"$$\" > \"$PID_FILE\"\nread -r _\n"), 0700))
	a := h.createTask(protocol.CreateTaskRequest{Title: "A", Goal: "Preserve A", LeadAgent: protocol.AgentAntigravity})
	user := h.userClient()
	_, err := user.BindTaskSession(ctx, a.ID, protocol.BindSessionRequest{
		Provider: protocol.AgentAntigravity, ExternalSessionID: "conversation-a",
	})
	testutil.NoError(t, err)
	argv := []string{agy, "--conversation", "conversation-a"}
	tab, err := user.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{
		WorkspacePath: h.repo, Provider: protocol.AgentAntigravity, ExternalSessionID: "conversation-a", ResumeArgv: argv,
	})
	testutil.NoError(t, err)
	pty, err := user.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		WorkspacePath: h.repo, TabID: tab.ID, TaskID: a.ID, Argv: argv,
		Env: map[string]string{"PID_FILE": pidFile, "HOME": dir},
	})
	testutil.NoError(t, err)
	t.Cleanup(func() { _ = user.DeletePTYSession(t.Context(), pty.Session.ID) })

	waitPID := func(path string) int {
		t.Helper()
		for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); {
			raw, _ := os.ReadFile(path)
			if pid, _ := strconv.Atoi(strings.TrimSpace(string(raw))); pid > 0 {
				return pid
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("foreground AGY never started")
		return 0
	}
	pid := waitPID(pidFile)
	report := func(revision uint64, id string, titles ...string) *protocol.PTYSession {
		t.Helper()
		observation := protocol.AGYActivityContext{
			PID: pid, Revision: revision, ConversationID: id,
		}
		if len(titles) > 0 {
			observation.ConversationTitle = titles[0]
		}
		meta, err := user.ReportAGYActivityContext(ctx, pty.Session.ID, observation)
		testutil.NoError(t, err)
		if meta.Activity == nil || meta.Activity.AGYContext == nil || meta.Activity.ForegroundSessionID != id {
			t.Fatalf("activity does not reflect report %d: %+v", revision, meta.Activity)
		}
		return meta
	}
	customTitle := ""
	assertSelected := func(id, taskID string) {
		t.Helper()
		got, err := user.GetPTYSession(ctx, pty.Session.ID)
		testutil.NoError(t, err)
		if got.Activity.AGYContext == nil || got.Activity.AGYContext.ConversationID != id || got.TaskID != taskID {
			t.Fatalf("PTY selected wrong conversation or task after switch to %q: %+v", id, got)
		}
		current, err := h.srv.store.GetAgentTab(ctx, tab.ID)
		testutil.NoError(t, err)
		if current.ExternalSessionID != id || current.ActiveTaskID != taskID {
			t.Fatalf("tab selected wrong conversation or task after switch to %q: %+v", id, current)
		}
		if current.Title != defaultStr(customTitle, tab.Title) || current.CustomTitle != customTitle {
			t.Fatalf("tab title changed after switch to %q: %+v", id, current)
		}
	}

	report(1, "")
	report(2, "")
	starting, err := h.srv.store.GetAgentTab(ctx, tab.ID)
	testutil.NoError(t, err)
	if starting.ExternalSessionID != "conversation-a" || starting.RecoveryPTYID != pty.Session.ID {
		t.Fatalf("blank startup frame removed recovery evidence: %+v", starting)
	}
	report(3, "conversation-a")
	assertSelected("conversation-a", a.ID)
	customTitle = "Release Review"
	_, err = user.UpdateAgentTab(ctx, tab.ID, protocol.UpdateAgentTabRequest{CustomTitle: &customTitle})
	testutil.NoError(t, err)
	report(4, "")
	assertSelected("", "")
	report(5, "conversation-b")
	assertSelected("conversation-b", "")

	lead := h.client(client.Options{LeadSource: "pty:" + pty.Session.ID})
	create := func(id, title string) (*protocol.CreateTaskResponse, error) {
		return lead.CreateTask(client.WithManagedSession(ctx, protocol.ManagedSession{
			PTYID: pty.Session.ID, TabID: tab.ID, HasAGYContext: true, AGYID: id,
		}, ""), protocol.CreateTaskRequest{WorkspacePath: h.repo, Title: title, Goal: "Work on B",
			LeadAgent: protocol.AgentAntigravity})
	}
	if _, err := create("conversation-a", "Delay"); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("late task creation for A: %v", err)
	}
	b, err := create("conversation-b", "B")
	testutil.NoError(t, err)
	assertSelected("conversation-b", b.Task.ID)
	_, err = user.ReportAGYActivityContext(ctx, pty.Session.ID, protocol.AGYActivityContext{
		PID: pid, Revision: 4, ConversationID: "conversation-a",
	})
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("old report was not rejected: %v", err)
	}
	_, err = user.ReportAGYActivityContext(ctx, pty.Session.ID, protocol.AGYActivityContext{
		PID: pid + 1, Revision: 6, ConversationID: "conversation-a",
	})
	if !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("non-foreground report was not rejected: %v", err)
	}
	assertSelected("conversation-b", b.Task.ID)
	report(7, "conversation-a", "Original native title")
	assertSelected("conversation-a", a.ID)
	report(8, "conversation-a", "Renamed native title")
	renamed, err := user.GetPTYSession(ctx, pty.Session.ID)
	testutil.NoError(t, err)
	if act := renamed.Activity.AGYContext; act == nil || act.Revision != 7 || act.ConversationTitle != "Renamed native title" {
		t.Fatalf("rename did not retain the conversation identity revision: %+v", act)
	}
	assertSelected("conversation-a", a.ID)
	for taskID, id := range map[string]string{a.ID: "conversation-a", b.Task.ID: "conversation-b"} {
		snapshot, err := user.GetTask(ctx, taskID)
		testutil.NoError(t, err)
		if snapshot.SessionBinding == nil || snapshot.SessionBinding.ExternalSessionID != id {
			t.Fatalf("historical binding changed: %+v", snapshot.SessionBinding)
		}
	}
	testutil.NoError(t, user.ClearTaskSessionBinding(ctx, a.ID))
	assertSelected("conversation-a", "")
	afterClear := report(9, "conversation-a", "Title after manual clear")
	if act := afterClear.Activity.AGYContext; act.Revision != 7 || act.ConversationTitle != "Title after manual clear" {
		t.Fatalf("rename after clear did not update presentation alone: %+v", act)
	}
	assertSelected("conversation-a", "")
	cleared, err := h.srv.store.GetAgentTab(ctx, tab.ID)
	testutil.NoError(t, err)
	argvAfterClear, err := nativeRecoveryArgv(cleared)
	testutil.NoError(t, err)
	if len(argvAfterClear) != 0 || cleared.RecoveryPTYID != "" {
		t.Fatal("same-conversation rename reauthorized cleared recovery")
	}
	for _, id := range []string{"conversation-a", "different-chat"} {
		_, err := user.BindTaskSession(ctx, a.ID, protocol.BindSessionRequest{
			Provider: protocol.AgentAntigravity, ExternalSessionID: id,
		})
		testutil.NoError(t, err)
		selected := ""
		if id == "conversation-a" {
			selected = a.ID
		}
		assertSelected("conversation-a", selected)
	}

	otherPIDFile := filepath.Join(dir, "other-pid")
	other, err := user.CreatePTYSession(ctx, protocol.CreatePTYRequest{
		WorkspacePath: h.repo, Cwd: h.repo, Command: agy, Env: map[string]string{"PID_FILE": otherPIDFile, "HOME": dir},
	})
	testutil.NoError(t, err)
	t.Cleanup(func() { _ = user.DeletePTYSession(t.Context(), other.Session.ID) })
	otherMeta, err := user.ReportAGYActivityContext(ctx, other.Session.ID, protocol.AGYActivityContext{
		PID: waitPID(otherPIDFile), Revision: 9, ConversationID: "independent-chat",
	})
	testutil.NoError(t, err)
	if otherMeta.TaskID != "" || otherMeta.Activity.ForegroundSessionID != "independent-chat" {
		t.Fatalf("a separate terminal inherited the workspace's active task: %+v", otherMeta)
	}
	assertSelected("conversation-a", "")
}
