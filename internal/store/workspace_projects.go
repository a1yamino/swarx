package store

import (
	"context"
	"database/sql"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
)

// resolveWorkspaceProjectPath maps a linked checkout to the same subdirectory
// in its main checkout. Persist its result so reads do not need Git or a live
// worktree.
func resolveWorkspaceProjectPath(ctx context.Context, rootPath string) string {
	checkout := gitCheckoutRoot(ctx, rootPath)
	if checkout == "" {
		return rootPath
	}
	resolved, err := filepath.EvalSymlinks(rootPath)
	if err != nil {
		return rootPath
	}
	relative, err := filepath.Rel(checkout, resolved)
	if err != nil || !filepath.IsLocal(relative) {
		return rootPath
	}

	output, err := workspaceGit(ctx, checkout, "worktree", "list", "--porcelain", "-z")
	if err != nil {
		return rootPath
	}
	firstRecord, _, _ := strings.Cut(string(output), "\x00\x00")
	fields := strings.Split(firstRecord, "\x00")
	main, ok := strings.CutPrefix(fields[0], "worktree ")
	if !ok || !filepath.IsAbs(main) || slices.Contains(fields[1:], "bare") {
		return rootPath
	}
	if checkout != main {
		// With separate Git metadata, Git can report a metadata path here.
		// Let Git confirm this path resolves to an actual checkout.
		main = gitCheckoutRoot(ctx, main)
		if main == "" {
			return rootPath
		}
	}
	return filepath.Join(main, relative)
}

func gitCheckoutRoot(ctx context.Context, path string) string {
	output, err := workspaceGit(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		return ""
	}
	root := strings.TrimSuffix(string(output), "\n")
	if !filepath.IsAbs(root) {
		return ""
	}
	return filepath.Clean(root)
}

func workspaceGit(ctx context.Context, path string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = path
	for _, entry := range cmd.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		switch key {
		case "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_PREFIX":
			continue
		}
		cmd.Env = append(cmd.Env, entry)
	}
	return cmd.Output()
}

func backfillWorkspaceProjectPaths(ctx context.Context, conn *sql.Conn) error {
	type workspace struct{ id, rootPath string }
	scanPath := func(row scanner) (workspace, error) {
		var ws workspace
		err := row.Scan(&ws.id, &ws.rootPath)
		return ws, err
	}
	workspaces, err := queryRows(ctx, conn, scanPath, "SELECT id, root_path FROM workspaces")
	if err != nil {
		return err
	}
	for _, ws := range workspaces {
		projectPath := resolveWorkspaceProjectPath(ctx, ws.rootPath)
		if _, err := conn.ExecContext(ctx, "UPDATE workspaces SET project_path = ? WHERE id = ?", projectPath, ws.id); err != nil {
			return err
		}
	}
	return nil
}
