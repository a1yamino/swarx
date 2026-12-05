package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestWorkbenchConversationAndDispatchForms(t *testing.T) {
	ctx := context.Background()
	state := testutil.ShortTempDir(t, "swarx-forms-")

	// Never run a real foreground CLI in this test. Force SHELL to a missing binary
	// so foreground shell launch deterministically fails and exercises error feedback.
	t.Setenv("PATH", t.TempDir())
	t.Setenv("SHELL", "/nonexistent-swarx-test-shell")
	cli := startStoredWorkbenchDaemon(t, ctx, state, func(bin string) (string, error) {
		if bin == "codex-acp" || bin == "pi" {
			return filepath.Join(state, bin), nil
		}
		return "", exec.ErrNotFound
	})

	project := t.TempDir()
	testutil.NoError(t, profile.SaveFile(profile.RepoConfigPath(project), profile.FileConfig{
		AllowProfiles: []string{"review", "verify", "unavailable"},
		Profiles: map[string]profile.Profile{
			"review":      {Agent: protocol.AgentCodex, BestFor: "审查改动"},
			"verify":      {Agent: protocol.AgentCodex, BestFor: "独立检查 CSV 转义"},
			"unavailable": {Agent: protocol.AgentAntigravity},
			"excluded":    {Agent: protocol.AgentCodex},
		},
	}))

	wb := loadTestWorkbench(t, ctx, cli, "", "")
	tester := ui.NewTester(wb.View, 1380, 800)
	openComposer := func() {
		wb.openConversationComposer("")
		tester.Frame()
	}
	openComposer()
	clickUI(t, tester, "开始对话")
	if !tester.HasText("请选择项目目录或输入绝对路径") {
		t.Fatalf("empty workspace was not rejected: %q", tester.Texts())
	}
	clickUI(t, tester, "项目目录路径")
	tester.Type(project)
	if tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{}); err != nil || len(tasks.Tasks) != 0 {
		t.Fatalf("editing draft created tasks: %+v (%v)", tasks, err)
	}
	clickUI(t, tester, "开始对话")
	waitUI(t, tester, "created shell conversation selected after foreground launch failure", func() bool {
		return wb.page == pageWorkbench && wb.uiSnap != nil && wb.uiSnap.Task.Title == "Shell"
	})
	if !tester.HasText("对话已创建，终端未能打开") {
		t.Fatalf("missing foreground failure feedback: %q", tester.Texts())
	}
	snap, err := cli.GetTask(ctx, wb.uiSnap.Task.ID)
	testutil.NoError(t, err)
	if snap.Workspace.RootPath != project || snap.Task.Goal != "" || len(snap.Workers) != 0 ||
		snap.Task.LeadAgent != "shell" || snap.Task.LeadApprovalMode != protocol.ApprovalManual || snap.Task.AllowLeadMerge {
		t.Fatalf("unexpected conversation defaults: %+v", snap)
	}

	clickUI(t, tester, "协作")
	clickUI(t, tester, "Members")
	clickUI(t, tester, "派出成员")
	waitUI(t, tester, "authorized profile dropdown", func() bool {
		return tester.HasText("选择授权预设")
	})
	clickUI(t, tester, "选择成员预设")
	if !tester.HasText("review · Codex") || !tester.HasText("verify · Codex") ||
		tester.HasText("unavailable") || tester.HasText("excluded") || tester.HasText("self ·") {
		t.Fatalf("unavailable or unauthorized profiles visible in picker: %q", tester.Texts())
	}
	clickUI(t, tester, "verify · Codex")
	if !tester.HasText("独立检查 CSV 转义") {
		t.Fatalf("selected profile purpose missing: %q", tester.Texts())
	}
	clickUI(t, tester, "填写成员名")
	tester.Type("导出验证")
	clickUI(t, tester, "验证")
	clickUI(t, tester, "填写具体分工")
	brief := "检查逗号、双引号和换行的转义"
	tester.Type(brief)
	clickUI(t, tester, "管理预设")
	if wb.page != pageProfiles {
		t.Fatalf("member composer did not open profile settings: %q", tester.Texts())
	}
	clickUI(t, tester, "返回")
	if wb.page != pageMember || !tester.HasText("独立检查 CSV 转义") {
		t.Fatalf("draft was not restored after profile settings: %q", tester.Texts())
	}
	if before, err := cli.GetTask(ctx, snap.Task.ID); err != nil || len(before.Workers) != 0 {
		t.Fatalf("editing dispatch draft spawned workers: %+v (%v)", before.Workers, err)
	}
	clickUI(t, tester, "确认派出")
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
	testutil.NoError(t, os.MkdirAll(filepath.Join(project, ".swarx"), 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(project, ".swarx", "policy.yaml"), []byte("default_approval_mode: lead_delegated\n"), 0o644))
	openComposer()
	if wb.page != pageNewTask || wb.taskComposer.workspace != project {
		t.Fatalf("new conversation did not prefill active project: %+v", wb.taskComposer)
	}
	clickUI(t, tester, "开始对话")
	waitUI(t, tester, "second shell conversation distinguished in the same project", func() bool {
		return wb.page == pageWorkbench && wb.uiSnap != nil && wb.uiSnap.Task.Title == "Shell 2"
	})
	if wb.uiSnap.Task.LeadApprovalMode != protocol.ApprovalLeadDelegated {
		t.Fatalf("expected GUI conversation to inherit repo policy lead_delegated, got %q", wb.uiSnap.Task.LeadApprovalMode)
	}
	// Optional startup command works without preset dropdowns.
	openComposer()
	clickUI(t, tester, "自定义启动命令")
	tester.Type("mycli --fast")
	clickUI(t, tester, "开始对话")
	waitUI(t, tester, "custom startup command conversation created", func() bool {
		return wb.page == pageWorkbench && wb.uiSnap != nil && wb.uiSnap.Task.LeadAgent == "mycli --fast" && wb.uiSnap.Task.Title == "mycli"
	})
	if tasks, err := cli.ListTasks(ctx, client.ListTasksFilter{}); err != nil || len(tasks.Tasks) != 3 {
		t.Fatalf("expected 3 created tasks, got %+v (%v)", tasks, err)
	}
}
