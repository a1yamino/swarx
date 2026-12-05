package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestTerminalNativeRecoveryFollowsBoundInstance(t *testing.T) {
	srv, cli, cwd := startTestDaemon(t, nil)
	ctx := t.Context()
	fake := filepath.Join(t.TempDir(), "codex")
	testutil.NoError(t, os.WriteFile(fake, []byte("#!/bin/sh\nif [ $# -eq 0 ]; then touch hook-ready; fi\nread -r reply\n"), 0700))
	argv := []string{fake, "resume", "conversation-7"}
	makeTab := func() protocol.AgentTab {
		t.Helper()
		tab, err := cli.CreateAgentTab(ctx, protocol.CreateAgentTabRequest{WorkspacePath: cwd, ExternalSessionID: "conversation-7", ResumeArgv: argv, Provider: "codex", KeepAfterLoss: true})
		testutil.NoError(t, err)
		return *tab
	}
	start := func(tab protocol.AgentTab, args []string) string {
		t.Helper()
		result, err := cli.CreatePTYSession(ctx, protocol.CreatePTYRequest{TabID: tab.ID, Cwd: cwd, WorkspacePath: cwd, Argv: args})
		testutil.NoError(t, err)
		return result.Session.ID
	}
	recoverArgv := func(id string, want []string) {
		t.Helper()
		tab, err := srv.store.GetAgentTab(ctx, id)
		testutil.NoError(t, err)
		got, err := nativeRecoveryArgv(tab)
		if err != nil || !slices.Equal(got, want) {
			t.Fatalf("terminal %s: auto resume %q, want %q (%v)", id, got, want, err)
		}
		if tab.ExternalSessionID != "conversation-7" || len(tab.ResumeArgv) == 0 {
			t.Fatalf("lost manual history: %+v", tab)
		}
	}
	a, b := makeTab(), makeTab()
	recoverArgv(a.ID, nil)
	aID := start(a, argv)
	bID := start(b, argv)
	recoverArgv(a.ID, argv)
	recoverArgv(b.ID, argv)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{TabID: a.ID, WorkspacePath: cwd, Title: "bound terminal", Goal: "test session binding", LeadAgent: "codex"})
	testutil.NoError(t, err)
	if _, err := cli.BindTaskSession(ctx, task.Task.ID, protocol.BindSessionRequest{PTYSessionID: aID, ExternalSessionID: "conversation-7", Provider: "codex", ResumeArgv: argv}); err != nil {
		t.Fatal(err)
	}
	testutil.NoError(t, cli.ClearTaskSessionBinding(ctx, task.Task.ID))
	recoverArgv(a.ID, nil)
	recoverArgv(b.ID, argv)
	if _, err := cli.EndAgentTab(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	bNew := start(b, []string{"/bin/sh", "-i"})
	recoverArgv(b.ID, nil)
	hook := protocol.BindTabSessionRequest{PTYSessionID: bID, ExternalSessionID: "conversation-7", ResumeArgv: argv, Provider: "codex"}
	if _, err := cli.BindAgentTabSession(ctx, b.ID, hook); !protocol.IsCode(err, protocol.ErrConflict) {
		t.Fatalf("stale hook returned %v", err)
	}
	tab, err := cli.GetAgentTab(ctx, b.ID)
	if err != nil || tab.PTYSessionID != bNew {
		t.Fatalf("stale hook moved tab: %+v, %v", tab, err)
	}
	recoverArgv(b.ID, nil)
	shell, ok := srv.PTYManager().Get(bNew)
	if !ok {
		t.Fatal("new shell is missing")
	}
	if _, err := shell.WriteInput([]byte(fmt.Sprintf("exec %q\n", fake))); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(3 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(filepath.Join(cwd, "hook-ready")); err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("foreground CLI did not start")
		}
	}
	hook.PTYSessionID = bNew
	if _, err := cli.BindAgentTabSession(ctx, b.ID, hook); err != nil {
		t.Fatal(err)
	}
	recoverArgv(b.ID, argv)
}
