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
	cli := newDaemonClient(srv.SocketPath())

	wb := NewWorkbench(cli, repo, "/bin/sh")
	tt := ui.NewTester(wb.View, 1100, 840)
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
	}
	tt.Key(ui.Cmd, ui.KeyComma)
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
		return tt.HasText("项目已允许派工 hidden") && tt.HasText("本项目允许派工 · 仍需此对话授权")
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
			if name == "codex-acp" || name == "agy" || name == "pi" {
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

	cli := newDaemonClient(srv.SocketPath())
	wb := NewWorkbench(cli, "", "")
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1100, 840)

	tt.Key(ui.Cmd, ui.KeyComma)
	waitUI(t, tt, "detected driver recommendation cards rendered", func() bool {
		return tt.HasText("本机已探测可用驱动（需显式授权添加）") &&
			tt.HasText("授权添加 codex-verify") &&
			tt.HasText("授权添加 agy-worker") &&
			tt.HasText("授权添加 pi-worker")
	})

	if err := tt.Click("驱动 Pi"); err != nil || wb.profileEditor.draft.Agent != protocol.AgentPi {
		t.Fatalf("select Pi driver tile: agent=%q, err=%v", wb.profileEditor.draft.Agent, err)
	}
	if global, err := profile.LoadFile(filepath.Join(configDir, "profiles.yaml")); err != nil || len(global.Profiles) != 0 {
		t.Fatalf("choosing a driver tile must not save a preset: %+v, %v", global.Profiles, err)
	}

	if err := tt.Click("授权添加 pi-worker"); err != nil {
		t.Fatalf("click 授权添加 pi-worker: %v", err)
	}
	waitUI(t, tt, "pi-worker explicitly authorized and saved", func() bool {
		return tt.HasText("已授权添加预设 pi-worker") && tt.HasText("编辑预设 pi-worker")
	})

	globalAfter, err := profile.LoadFile(filepath.Join(configDir, "profiles.yaml"))
	if err != nil {
		t.Fatalf("load global profiles.yaml: %v", err)
	}
	if p := globalAfter.Profiles["pi-worker"]; len(globalAfter.Profiles) != 1 || p.Agent != protocol.AgentPi || p.Model != "" || p.Thinking != "" {
		t.Fatalf("expected only the explicitly authorized Pi preset with driver defaults, got %+v", globalAfter.Profiles)
	}
	if tt.HasText("授权添加 pi-worker") || !tt.HasText("授权添加 codex-verify") {
		t.Fatalf("saving the Pi preset must remove only its recommendation: %q", tt.Texts())
	}
	if err := tt.Click("授权添加 codex-verify"); err != nil {
		t.Fatalf("click 授权添加 codex-verify: %v", err)
	}
	waitUI(t, tt, "codex-verify explicitly authorized and saved", func() bool {
		return tt.HasText("已授权添加预设 codex-verify") && tt.HasText("编辑预设 codex-verify")
	})
	globalAfter, err = profile.LoadFile(filepath.Join(configDir, "profiles.yaml"))
	if err != nil || len(globalAfter.Profiles) != 2 || globalAfter.Profiles["codex-verify"].Agent != protocol.AgentCodex || globalAfter.Profiles["pi-worker"].Agent != protocol.AgentPi {
		t.Fatalf("expected both explicitly authorized presets, got %+v, %v", globalAfter.Profiles, err)
	}
}

func TestPiAgentIcon(t *testing.T) {
	for _, name := range []string{"pi", "pi-acp", "/opt/bin/pi --mode rpc"} {
		if agentIconFor(name) != iconAgentPi {
			t.Errorf("agentIconFor(%q) did not select the Pi icon", name)
		}
	}
	if agentIconFor("pip") == iconAgentPi {
		t.Error("an unrelated command selected the Pi icon")
	}
}

func TestMacOSStartupPathFindsUserPi(t *testing.T) {
	home := t.TempDir()
	userBin := filepath.Join(home, ".local", "bin")
	if err := os.MkdirAll(userBin, 0o755); err != nil {
		t.Fatal(err)
	}
	pi := filepath.Join(userBin, "pi")
	if err := os.WriteFile(pi, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cli := "/Applications/Swarx.app/Contents/MacOS/swarx"
	path := macOSStartupPath("/usr/bin", cli, home)
	t.Setenv("PATH", path)
	if got, err := exec.LookPath("pi"); err != nil || got != pi {
		t.Fatalf("Finder-style PATH must discover the user Pi binary: path=%q, got=%q, err=%v", path, got, err)
	}
	want := []string{filepath.Dir(cli), "/usr/bin", "/opt/homebrew/bin", "/usr/local/bin", userBin}
	if got := filepath.SplitList(path); !slices.Equal(got, want) {
		t.Fatalf("unexpected PATH order: got %q, want %q", got, want)
	}
	if repeated := macOSStartupPath(path, cli, home); repeated != path {
		t.Fatalf("startup PATH should not duplicate entries: %q", repeated)
	}
	if got := filepath.SplitList(macOSStartupPath("/usr/bin", cli, "")); !slices.Equal(got, want[:len(want)-1]) {
		t.Fatalf("unavailable home should add no user bin directory: %q", got)
	}
}
