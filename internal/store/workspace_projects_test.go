package store

import (
	"context"
	"database/sql"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestWorkspaceProjectPathSharesMainCheckoutAndKeepsSubdirectories(t *testing.T) {
	ctx := context.Background()
	s := openTestStore(t)
	base := canonicalTestDirectory(t)
	main := filepath.Join(base, "main", "project")
	linked := filepath.Join(base, "another checkout")
	clone := filepath.Join(base, "clone", "project")
	plain := filepath.Join(base, "plain")
	subdir := filepath.Join("packages", "web client")
	seedWorkspaceProject(t, main)
	runWorkspaceProjectGit(t, main, "worktree", "add", "--detach", linked)
	runWorkspaceProjectGit(t, base, "clone", main, clone)
	for _, dir := range []string{filepath.Join(main, subdir), filepath.Join(linked, subdir), plain} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	alias := filepath.Join(base, "linked alias")
	if err := os.Symlink(linked, alias); err != nil {
		t.Fatal(err)
	}

	// The Git context of the daemon process must not redirect checkout discovery.
	t.Setenv("GIT_DIR", filepath.Join(clone, ".git"))
	t.Setenv("GIT_WORK_TREE", clone)
	t.Setenv("GIT_COMMON_DIR", filepath.Join(clone, ".git"))

	expected := map[string]string{
		main:                          main,
		linked:                        main,
		filepath.Join(main, subdir):   filepath.Join(main, subdir),
		filepath.Join(linked, subdir): filepath.Join(main, subdir),
		filepath.Join(alias, subdir):  filepath.Join(main, subdir),
		clone:                         clone,
		plain:                         plain,
	}
	workspaceIDs := make(map[string]struct{})
	for path, want := range expected {
		ws, err := s.EnsureWorkspace(ctx, path)
		if err != nil {
			t.Fatalf("ensure %q: %v", path, err)
		}
		if ws.RootPath != path || ws.ProjectPath != want || ws.ID == "" {
			t.Fatalf("workspace %q = %+v, want distinct workspace at original path with project %q", path, ws, want)
		}
		if _, duplicate := workspaceIDs[ws.ID]; duplicate {
			t.Fatalf("workspace %q reuses ID %q", path, ws.ID)
		}
		workspaceIDs[ws.ID] = struct{}{}
	}
	_, workspaces, err := s.ListTasksAndWorkspaces(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(workspaces) != len(expected) {
		t.Fatalf("got %d workspaces, want %d", len(workspaces), len(expected))
	}
	for _, ws := range workspaces {
		if ws.ProjectPath != expected[ws.RootPath] {
			t.Fatalf("listed workspace = %+v, want project %q", ws, expected[ws.RootPath])
		}
	}
}

func TestWorkspaceProjectPathMigrationSurvivesWorktreeRemoval(t *testing.T) {
	ctx := context.Background()
	base := canonicalTestDirectory(t)
	main := filepath.Join(base, "project")
	linked := filepath.Join(base, "worktree")
	missing := filepath.Join(base, "previously removed")
	seedWorkspaceProject(t, main)
	runWorkspaceProjectGit(t, main, "worktree", "add", "--detach", linked)

	dbPath := filepath.Join(base, "state.db")
	raw, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	if _, err := raw.ExecContext(ctx, `CREATE TABLE schema_migrations (version INTEGER PRIMARY KEY, name TEXT NOT NULL, applied_at TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	for _, m := range migrations {
		if m.version >= 14 {
			break
		}
		if _, err := raw.ExecContext(ctx, m.sql); err != nil {
			t.Fatalf("apply previous migration %d: %v", m.version, err)
		}
		if _, err := raw.ExecContext(ctx, `INSERT INTO schema_migrations VALUES (?, ?, ?)`, m.version, m.name, formatTime(created)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := raw.ExecContext(ctx, `INSERT OR IGNORE INTO schema_migrations VALUES (13, 'worker_worktree_selection', ?)`, formatTime(created)); err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, `INSERT INTO workspaces(id, root_path, created_at) VALUES ('legacy-linked', ?, ?), ('legacy-missing', ?, ?)`, linked, formatTime(created), missing, formatTime(created)); err != nil {
		t.Fatal(err)
	}
	if err := raw.Close(); err != nil {
		t.Fatal(err)
	}

	open := func() *Store {
		t.Helper()
		s, err := Open(ctx, dbPath)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.Close() })
		return s
	}
	check := func(ws protocol.Workspace, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if ws.ID != "legacy-linked" || ws.RootPath != linked || ws.ProjectPath != main || !ws.CreatedAt.Equal(created) {
			t.Fatalf("migrated workspace = %+v, want previous workspace with project %q", ws, main)
		}
	}
	s := open()
	check(s.GetWorkspace(ctx, "legacy-linked"))
	ws, err := s.GetWorkspace(ctx, "legacy-missing")
	if err != nil || ws.RootPath != missing || ws.ProjectPath != missing {
		t.Fatalf("unavailable legacy workspace = %+v, err = %v", ws, err)
	}
	var migrationName string
	if err := s.db.QueryRowContext(ctx, "SELECT name FROM schema_migrations WHERE version = 13").Scan(&migrationName); err != nil || migrationName != "worker_worktree_selection" {
		t.Fatalf("previous migration = %q, err = %v", migrationName, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	runWorkspaceProjectGit(t, main, "worktree", "remove", linked)
	t.Setenv("PATH", t.TempDir())
	s = open()
	check(s.GetWorkspaceByPath(ctx, linked))
	check(s.EnsureWorkspace(ctx, linked))
	_, workspaces, err := s.ListTasksAndWorkspaces(ctx)
	if err != nil || len(workspaces) != 2 {
		t.Fatalf("list workspaces after removal: %v, err = %v", workspaces, err)
	}
	for _, ws := range workspaces {
		if ws.ID == "legacy-linked" {
			check(ws, nil)
			return
		}
	}
	t.Fatal("linked workspace missing from the persisted sidebar snapshot")
}

func canonicalTestDirectory(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func seedWorkspaceProject(t *testing.T, path string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git unavailable")
	}
	if err := os.MkdirAll(path, 0755); err != nil {
		t.Fatal(err)
	}
	runWorkspaceProjectGit(t, path, "init")
	runWorkspaceProjectGit(t, path, "-c", "user.name=Swarx Test", "-c", "user.email=test@example.com", "-c", "commit.gpgSign=false", "commit", "--allow-empty", "-m", "seed")
}

func runWorkspaceProjectGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v, %s", args, err, output)
	}
}
