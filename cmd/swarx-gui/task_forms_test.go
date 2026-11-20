package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
	"github.com/a1yamino/swarx/internal/swarm"
)

func TestWorkbenchCreateAndDispatchForms(t *testing.T) {
	ctx := context.Background()
	state, err := os.MkdirTemp("/tmp", "swarx-forms-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(state) })

	// Never run a real foreground CLI in this test. The daemon has no ACP
	// runtime and its resolver uses synthetic availability for codex-acp.
	t.Setenv("PATH", t.TempDir())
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

	client := NewDaemonClient(sock)
	wb := NewWorkbench(client, "", "")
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
	click("开始任务")
	click("创建并打开会话")
	if !tester.HasText("请选择项目目录或输入绝对路径") {
		t.Fatalf("empty workspace was not rejected: %q", tester.Texts())
	}
	click("项目目录路径")
	tester.Type(project)
	click("Codex")
	goal := "修复 CSV 导出\n保留 RFC 4180 转义"
	click("填写任务目标")
	tester.Type(goal)
	if tasks, err := client.ListTasks(ctx); err != nil || len(tasks) != 0 {
		t.Fatalf("editing draft created tasks: %+v (%v)", tasks, err)
	}
	click("创建并打开会话")
	waitUI(t, tester, "created task selected after foreground launch failure", func() bool {
		return wb.page == pageWorkbench && wb.uiSnap != nil && wb.uiSnap.Task.Goal == goal
	})
	if !tester.HasText("任务已创建，负责人会话未能打开") {
		t.Fatalf("missing foreground failure feedback: %q", tester.Texts())
	}
	snap, err := client.GetTaskSnapshot(ctx, wb.uiSnap.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if snap.Workspace.RootPath != project || snap.Task.Title != "修复 CSV 导出" ||
		snap.Task.LeadAgent != protocol.AgentCodex || snap.Task.LeadApprovalMode != protocol.ApprovalLeadDelegated || !snap.Task.AllowLeadMerge {
		t.Fatalf("unexpected task or high-fluidity defaults: %+v", snap)
	}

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
	if before, err := client.GetTaskSnapshot(ctx, snap.Task.ID); err != nil || len(before.Workers) != 0 {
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
	board, err := client.ListBoard(ctx, snap.Task.ID, 0)
	if err != nil || len(board.Posts) != 1 || board.Posts[0].Kind != protocol.PostBrief || board.Posts[0].Body != brief {
		t.Fatalf("expected the assignment on the task board, got %+v (%v)", board.Posts, err)
	}
	click("开始任务")
	if wb.page != pageNewTask || wb.taskComposer.workspace != project || wb.taskComposer.goal != "" || wb.taskComposer.automation != "auto" {
		t.Fatalf("new task did not prefill active project and high-fluidity preset: %+v", wb.taskComposer)
	}
	// Verify switching automation preset to manual also persists through CreateTask.
	click("手动把关")
	click("填写任务目标")
	tester.Type("手动模式任务")
	click("创建并打开会话")
	waitUI(t, tester, "manual task created", func() bool {
		return wb.page == pageWorkbench && wb.uiSnap != nil && wb.uiSnap.Task.Title == "手动模式任务"
	})
	manualSnap, err := client.GetTaskSnapshot(ctx, wb.uiSnap.Task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if manualSnap.Task.LeadApprovalMode != protocol.ApprovalManual || manualSnap.Task.AllowLeadMerge {
		t.Fatalf("expected manual approval mode without lead merge, got %+v", manualSnap.Task)
	}
}
