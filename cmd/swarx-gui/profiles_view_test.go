package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestProfileEditorScopeThroughDaemon(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	configDir := filepath.Join(root, "config")
	repoConfig := profile.RepoConfigPath(repo)
	if err := profile.SaveFile(repoConfig, profile.FileConfig{
		AllowProfiles: []string{"visible"},
		Profiles: map[string]profile.Profile{
			"hidden":  {Agent: protocol.AgentAntigravity, Fallback: "visible"},
			"visible": {Agent: protocol.AgentCodex},
		},
	}); err != nil {
		t.Fatal(err)
	}
	sockDir, err := os.MkdirTemp("/tmp", "swarx-profiles-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	srv, err := daemon.NewServer(daemon.Config{
		SocketPath:      filepath.Join(sockDir, "swarxd.sock"),
		ConfigDir:       configDir,
		StateDir:        filepath.Join(root, "state"),
		MonitorInterval: -1,
		LookPath: func(name string) (string, error) {
			if name == "codex-acp" {
				return "/test/codex-acp", nil
			}
			return "", exec.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	if err := srv.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	cli := NewDaemonClient(srv.SocketPath())

	wb := NewWorkbench(cli, repo, "/bin/sh")
	tt := ui.NewTester(wb.View, 1100, 840)
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	click("成员配置")
	waitUI(t, tt, "unlisted project profile", func() bool { return tt.HasText("hidden") })
	click("编辑预设 hidden")
	waitUI(t, tt, "profile fallback and unavailable driver", func() bool {
		return tt.HasText("回退预设：visible") && tt.HasText("hidden · 驱动不可用 · 未找到驱动") &&
			tt.HasText("本项目不允许派工 · 未列入项目白名单")
	})
	click("选择成员驱动")
	click(protocol.AgentCodex)
	click("填写预设用途")
	tt.Type("Independent verification")
	click("保存并校验")
	waitUI(t, tt, "saved available project profile", func() bool {
		return tt.HasText("已保存预设 hidden") && tt.HasText("hidden · 驱动可用 · 已找到驱动") &&
			tt.HasText("本项目不允许派工 · 未列入项目白名单")
	})
	saved, err := profile.LoadFile(repoConfig)
	if err != nil || !slices.Equal(saved.AllowProfiles, []string{"visible"}) {
		t.Fatalf("saving the profile must preserve the project allowlist, got %+v, %v", saved, err)
	}
	roster, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: repo})
	if err != nil || len(roster.Profiles) != 1 || roster.Profiles[0].ID != "visible" {
		t.Fatalf("saving the profile must not authorize it, got %+v, %v", roster, err)
	}
	created, err := srv.Coordinator().CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo, Title: "Restricted task", LeadAgent: protocol.AgentCodex, AllowedProfiles: []string{"visible"},
	})
	if err != nil {
		t.Fatal(err)
	}
	click("加入项目派工白名单")
	waitUI(t, tt, "explicitly authorized project profile", func() bool {
		return tt.HasText("项目已允许派工 hidden") && tt.HasText("本项目允许派工 · 仍受任务白名单限制")
	})
	roster, err = cli.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: repo, TaskID: created.Task.ID})
	if err != nil || len(roster.Profiles) != 1 || roster.Profiles[0].ID != "visible" {
		t.Fatalf("project authorization must preserve the task allowlist, got %+v, %v", roster, err)
	}

	click("全局")
	waitUI(t, tt, "global profile form", func() bool { return tt.HasText("新增预设") })
	click("填写预设 ID")
	tt.Type("global-review")
	click("选择成员驱动")
	click(protocol.AgentCodex)
	click("保存并校验")
	waitUI(t, tt, "saved global profile", func() bool { return tt.HasText("已保存预设 global-review") })

	global, err := profile.LoadFile(filepath.Join(configDir, "profiles.yaml"))
	if err != nil || len(global.Profiles) != 1 || global.Profiles["global-review"].Agent != protocol.AgentCodex {
		t.Fatalf("expected only global-review in global profiles, got %+v, %v", global, err)
	}
	saved, err = profile.LoadFile(repoConfig)
	if err != nil || !slices.Equal(saved.AllowProfiles, []string{"visible", "hidden"}) {
		t.Fatalf("explicit authorization must add the profile while preserving existing IDs, got %+v, %v", saved, err)
	}
	hidden := saved.Profiles["hidden"]
	if hidden.Agent != protocol.AgentCodex || hidden.BestFor != "Independent verification" || hidden.Fallback != "visible" || hidden.Model != "" || hidden.Thinking != "" {
		t.Fatalf("expected saved edit with defaults and fallback preserved, got %+v", hidden)
	}
	roster, err = cli.ListProfiles(ctx, protocol.ListProfilesRequest{WorkspacePath: repo})
	if err != nil || len(roster.Profiles) != 2 || !slices.ContainsFunc(roster.Profiles, func(p protocol.ProfileView) bool { return p.ID == "hidden" }) {
		t.Fatalf("explicit authorization must add the profile to the project dispatch roster, got %+v, %v", roster, err)
	}
}

func TestProfileEditorQuickAuthorizeDetectedDrivers(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	configDir := filepath.Join(root, "config")
	sockDir, err := os.MkdirTemp("/tmp", "swarx-prof-rec-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })

	srv, err := daemon.NewServer(daemon.Config{
		SocketPath:      filepath.Join(sockDir, "swarxd.sock"),
		ConfigDir:       configDir,
		StateDir:        filepath.Join(root, "state"),
		MonitorInterval: -1,
		LookPath: func(name string) (string, error) {
			if name == "codex-acp" || name == "agy" {
				return "/test/" + name, nil
			}
			return "", exec.ErrNotFound
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	if err := srv.Start(ctx); err != nil {
		t.Fatal(err)
	}

	cli := NewDaemonClient(srv.SocketPath())
	wb := NewWorkbench(cli, "", "")
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1100, 840)

	if err := tt.Click("成员配置"); err != nil {
		t.Fatalf("click 成员配置: %v", err)
	}
	waitUI(t, tt, "detected driver recommendation cards rendered", func() bool {
		return tt.HasText("本机已探测可用驱动（需显式授权添加）") &&
			tt.HasText("授权添加 codex-verify") &&
			tt.HasText("授权添加 agy-worker")
	})

	// Explicit-authorization policy: no global preset is created until user clicks.
	if _, err := os.Stat(filepath.Join(configDir, "profiles.yaml")); err == nil {
		globalBefore, loadErr := profile.LoadFile(filepath.Join(configDir, "profiles.yaml"))
		if loadErr == nil && len(globalBefore.Profiles) > 0 {
			t.Fatalf("expected 0 presets before explicit authorization click, got %+v", globalBefore.Profiles)
		}
	}

	if err := tt.Click("授权添加 codex-verify"); err != nil {
		t.Fatalf("click 授权添加 codex-verify: %v", err)
	}
	waitUI(t, tt, "codex-verify explicitly authorized and saved", func() bool {
		return tt.HasText("已授权添加预设 codex-verify") && tt.HasText("编辑预设 codex-verify")
	})

	globalAfter, err := profile.LoadFile(filepath.Join(configDir, "profiles.yaml"))
	if err != nil {
		t.Fatalf("load global profiles.yaml: %v", err)
	}
	if p, ok := globalAfter.Profiles["codex-verify"]; !ok || p.Agent != protocol.AgentCodex {
		t.Fatalf("expected explicitly authorized codex-verify preset in global config, got %+v", globalAfter.Profiles)
	}
}
