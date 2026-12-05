package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/daemon"
	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/store"
	"github.com/a1yamino/swarx/internal/swarm"
	"github.com/a1yamino/swarx/internal/testutil"
)

func initTestGitWorktrees(t *testing.T, root string, initialFile map[string]string, linkedPaths ...string) {
	t.Helper()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = root
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	git("init", "--quiet")
	if len(initialFile) > 0 {
		for name, content := range initialFile {
			testutil.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(content), 0o644))
			git("add", name)
		}
		git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "-m", "initial")
	} else {
		git("-c", "user.name=Test", "-c", "user.email=test@example.invalid", "-c", "commit.gpgsign=false", "commit", "--quiet", "--allow-empty", "-m", "initial")
	}
	for _, p := range linkedPaths {
		git("worktree", "add", "--quiet", "--detach", p)
	}
}

func newTestDaemonClient(t *testing.T, socket string) *client.Client {
	t.Helper()
	cli := newDaemonClient(socket)
	t.Cleanup(func() { _ = cli.Close() })
	return cli
}

func newTestWorkbench(t *testing.T, cli *client.Client, workspace, command string) *Workbench {
	t.Helper()
	wb := NewWorkbench(cli, workspace, command)
	t.Cleanup(wb.DetachPTY)
	return wb
}

func loadTestWorkbench(t *testing.T, ctx context.Context, cli *client.Client, workspace, command string) *Workbench {
	t.Helper()
	wb := newTestWorkbench(t, cli, workspace, command)
	refreshWorkbenchUI(t, ctx, wb)
	return wb
}

func startTestWorkbenchEvents(t *testing.T, parent context.Context, wb *Workbench) func() {
	t.Helper()
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		wb.RunEventLoop(ctx)
	}()
	stop := func() {
		cancel()
		<-done
	}
	t.Cleanup(stop)
	return stop
}

func startTestWorkbenchDaemon(t *testing.T, ctx context.Context, cfg daemon.Config) *daemon.Server {
	t.Helper()
	srv, err := daemon.NewServer(cfg)
	testutil.NoError(t, err)
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	testutil.NoError(t, srv.Start(ctx))
	return srv
}

func startStoredWorkbenchDaemon(t *testing.T, ctx context.Context, state string, lookPath profile.LookPathFunc) *client.Client {
	t.Helper()
	st, err := store.Open(ctx, filepath.Join(state, "db.sqlite"))
	testutil.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	coord, err := swarm.New(swarm.Config{
		Store: st, MonitorInterval: -1, DisableGlobalConfig: true, LookPath: lookPath,
	})
	testutil.NoError(t, err)
	t.Cleanup(func() { _ = coord.Close() })
	srv := startTestWorkbenchDaemon(t, ctx, daemon.Config{
		SocketPath: filepath.Join(state, "d.sock"), StateDir: state, Coordinator: coord,
	})
	return newTestDaemonClient(t, srv.SocketPath())
}
