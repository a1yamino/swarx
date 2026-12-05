package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
	"github.com/a1yamino/swarx/internal/swarm"
)

func TestWorkbenchConversationAndDispatchForms(t *testing.T) {
	ctx := context.Background()
	state, err := os.MkdirTemp("/tmp", "swarx-forms-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })

	// Never run a real foreground CLI in this test. Force SHELL to a missing binary
	// so foreground shell launch deterministically fails and exercises error feedback.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("SHELL", "/nonexistent-swarx-test-shell")
	st, err := store.Open(ctx, filepath.Join(state, "db.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	coord, err := swarm.New(swarm.Config{
		Store: st, MonitorInterval: -1, DisableGlobalConfig: true,
		LookPath: func(bin string) (string, error) {
			if bin == "codex-acp" || bin == "pi" {
				return filepath.Join(state, bin), nil
			}
			return "", exec.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = coord.Close() })
	sock := filepath.Join(state, "d.sock")
	srv, err := daemon.NewServer(daemon.Config{SocketPath: sock, StateDir: state, Coordinator: coord})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(ctx) })

	project := t.TempDir()
	if err := profile.SaveFile(profile.RepoConfigPath(project), profile.FileConfig{
		AllowProfiles: []string{"review", "verify", "unavailable"},
		Profiles: map[string]profile.Profile{
			"review":      {Agent: protocol.AgentCodex, BestFor: "审查改动"},
			"verify":      {Agent: protocol.AgentCodex, BestFor: "独立检查 CSV 转义"},
			"unavailable": {Agent: protocol.AgentAntigravity},
			"excluded":    {Agent: protocol.AgentCodex},
		},
	}); err != nil {
		t.Fatal(err)
	}

	cli := newDaemonClient(sock)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tester := ui.NewTester(wb.View, 1380, 800)
	click := func(label string) {
		t.Helper()
		if err := tester.Click(label); err != nil {
			t.Fatalf("click %q: %v (visible %q)", label, err, tester.Texts())
		}
	}
	openComposer := func() {
		wb.openConversationComposer("")
		tester.Frame()
	}
	openComposer()
	click("开始对话")
	if !tester.HasText("请选择项目目录或输入绝对路径") {
		t.Fatalf("empty workspace was not rejected: %q", tester.Texts())
	}
	click("项目目录路径")
	tester.Type(project)
	if tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{}); err != nil || len(tasks.Tasks) != 0 {
		t.Fatalf("editing draft created tasks: %+v (%v)", tasks, err)
	}
	click("开始对话")
	waitUI(t, tester, "created shell conversation selected after foreground launch failure", func() bool {
		return wb.page == pageWorkbench && wb.uiSnap != nil && wb.uiSnap.Task.Title == "Shell"
	})
	if !tester.HasText("对话已创建，终端未能打开") {
		t.Fatalf("missing foreground failure feedback: %q", tester.Texts())
	}
	snap, err := cli.GetTask(ctx, wb.uiSnap.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Workspace.RootPath != project || snap.Task.Goal != "" || len(snap.Workers) != 0 ||
		snap.Task.LeadAgent != "shell" || snap.Task.LeadApprovalMode != protocol.ApprovalManual || snap.Task.AllowLeadMerge {
		t.Fatalf("unexpected conversation defaults: %+v", snap)
	}

	click("协作")
	click("Members")
	click("派出成员")
	waitUI(t, tester, "authorized profile dropdown", func() bool {
		return tester.HasText("选择授权预设")
	})
	click("选择成员预设")
	if !tester.HasText("review · Codex") || !tester.HasText("verify · Codex") ||
		tester.HasText("unavailable") || tester.HasText("excluded") || tester.HasText("self ·") {
		t.Fatalf("unavailable or unauthorized profiles visible in picker: %q", tester.Texts())
	}
	click("verify · Codex")
	if !tester.HasText("独立检查 CSV 转义") {
		t.Fatalf("selected profile purpose missing: %q", tester.Texts())
	}
	click("填写成员名")
	tester.Type("导出验证")
	click("验证")
	click("填写具体分工")
	brief := "检查逗号、双引号和换行的转义"
	tester.Type(brief)
	click("管理预设")
	if wb.page != pageProfiles {
		t.Fatalf("member composer did not open profile settings: %q", tester.Texts())
	}
	click("返回")
	if wb.page != pageMember || !tester.HasText("独立检查 CSV 转义") {
		t.Fatalf("draft was not restored after profile settings: %q", tester.Texts())
	}
	if before, err := cli.GetTask(ctx, snap.Task.ID); err != nil || len(before.Workers) != 0 {
		t.Fatalf("editing dispatch draft spawned workers: %+v (%v)", before.Workers, err)
	}
	click("确认派出")
	waitUI(t, tester, "worker created and visible in the current task", func() bool {
		return wb.page == pageWorkbench && wb.uiSnap != nil && len(wb.uiSnap.Workers) == 1
	})
	worker := wb.uiSnap.Workers[0]
	if worker.TaskID != snap.Task.ID || worker.Name != "导出验证" || worker.Role != protocol.RoleVerifier || worker.ProfileID != "verify" {
		t.Fatalf("unexpected worker: %+v", worker)
	}
	board, err := cli.ListBoard(ctx, snap.Task.ID, client.ListBoardOptions{})
	if err != nil || len(board.Posts) != 1 || board.Posts[0].Kind != protocol.PostBrief || board.Posts[0].Body != brief {
		t.Fatalf("expected the assignment on the task board, got %+v (%v)", board.Posts, err)
	}
	// Write repo policy default_approval_mode: lead_delegated and verify the next GUI-created
	// conversation inherits it without any hardcoded GUI override.
	if err := os.MkdirAll(filepath.Join(project, ".swarx"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, ".swarx", "policy.yaml"), []byte("default_approval_mode: lead_delegated\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	openComposer()
	if wb.page != pageNewTask || wb.taskComposer.workspace != project {
		t.Fatalf("new conversation did not prefill active project: %+v", wb.taskComposer)
	}
	click("开始对话")
	waitUI(t, tester, "second shell conversation distinguished in the same project", func() bool {
		return wb.page == pageWorkbench && wb.uiSnap != nil && wb.uiSnap.Task.Title == "Shell 2"
	})
	if wb.uiSnap.Task.LeadApprovalMode != protocol.ApprovalLeadDelegated {
		t.Fatalf("expected GUI conversation to inherit repo policy lead_delegated, got %q", wb.uiSnap.Task.LeadApprovalMode)
	}
	// Optional startup command works without preset dropdowns.
	openComposer()
	click("自定义启动命令")
	tester.Type("mycli --fast")
	click("开始对话")
	waitUI(t, tester, "custom startup command conversation created", func() bool {
		return wb.page == pageWorkbench && wb.uiSnap != nil && wb.uiSnap.Task.LeadAgent == "mycli --fast" && wb.uiSnap.Task.Title == "mycli"
	})
	if tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{}); err != nil || len(tasks.Tasks) != 3 {
		t.Fatalf("expected 3 created tasks, got %+v (%v)", tasks, err)
	}
}
