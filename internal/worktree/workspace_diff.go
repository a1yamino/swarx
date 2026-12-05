package worktree

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

// WorkspaceDiff reads the registered directory's current Git changes. It includes
// staged and unstaged changes in the patch and untracked files in ChangedFiles.
func WorkspaceDiff(ctx context.Context, dir string) (protocol.WorkspaceDiffResponse, error) {
	git := func(args ...string) (string, error) {
		opts := []string{"--no-optional-locks", "-c", "core.fsmonitor=false", "-c", "status.showUntrackedFiles=normal"}
		if i := slices.Index(args, "diff") + 1; i > 0 {
			opts = append(opts, args[:i]...)
			opts = append(opts, "--no-ext-diff", "--no-textconv", "--no-color", "--no-relative")
			args = args[i:]
		}
		cmd := exec.CommandContext(ctx, "git", append(opts, args...)...)
		cmd.Dir = dir
		// Use the directory's own repository and index even when the daemon was
		// started from an environment with an explicit checkout override.
		cmd.Env = slices.DeleteFunc(cmd.Environ(), func(entry string) bool {
			name, _, _ := strings.Cut(entry, "=")
			switch name {
			case "GIT_DIR", "GIT_COMMON_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE",
				"GIT_PREFIX", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
				"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE":
				return true
			}
			return false
		})
		cmd.Env = append(cmd.Env, "LC_ALL=C", "GIT_TERMINAL_PROMPT=0")
		out, err := runGitCommand(cmd)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return string(out), err
	}

	inside, err := git("rev-parse", "--is-inside-work-tree")
	if err != nil {
		if gitExited(err, 128) && strings.Contains(err.Error(), "fatal: not a git repository (or any of the parent directories):") {
			// Git reports the same discovery error when local metadata is
			// damaged (for example when .git/HEAD is malformed).
			if _, statErr := os.Lstat(filepath.Join(dir, ".git")); errors.Is(statErr, os.ErrNotExist) {
				return protocol.WorkspaceDiffResponse{}, nil
			}
		}
		return protocol.WorkspaceDiffResponse{}, err
	}
	if strings.TrimSpace(inside) != "true" {
		return protocol.WorkspaceDiffResponse{}, nil
	}

	head, err := git("rev-parse", "--verify", "--quiet", "HEAD")
	revision := strings.TrimSpace(head)
	if gitExited(err, 1) {
		// In an unborn repository HEAD still points to a branch. An empty
		// tree shows staged additions and their unstaged edits in one patch.
		if _, refErr := git("symbolic-ref", "--quiet", "HEAD"); refErr != nil {
			return protocol.WorkspaceDiffResponse{}, refErr
		}
		emptyTree, treeErr := git("hash-object", "-t", "tree", "--stdin")
		if treeErr != nil {
			return protocol.WorkspaceDiffResponse{}, treeErr
		}
		revision = strings.TrimSpace(emptyTree)
	} else if err != nil {
		return protocol.WorkspaceDiffResponse{}, err
	}

	diff, err := readSharedDiff(git, Handle{VerifyPaths: []string{"."}}, strings.TrimSpace(head), revision)
	if err != nil {
		return protocol.WorkspaceDiffResponse{}, err
	}
	return protocol.WorkspaceDiffResponse{IsGit: true, Diff: diff}, nil
}

func gitExited(err error, code int) bool {
	var exitErr *exec.ExitError
	return errors.As(err, &exitErr) && exitErr.ExitCode() == code
}

func readSharedDiff(git func(...string) (string, error), handle Handle, headSHA, revision string) (protocol.BranchDiff, error) {
	stat, err := git(verificationGitArgs([]string{"diff", "--stat", revision}, handle.VerifyPaths)...)
	if err != nil {
		return protocol.BranchDiff{}, err
	}
	patch, err := git(verificationGitArgs([]string{"diff", revision}, handle.VerifyPaths)...)
	if err != nil {
		return protocol.BranchDiff{}, err
	}
	_, dirtyFiles, err := readDirtyFiles(git, handle.VerifyPaths)
	if err != nil {
		return protocol.BranchDiff{}, err
	}
	return protocol.BranchDiff{
		WorkerID:     handle.WorkerID,
		WorkerName:   handle.WorkerName,
		BaseSHA:      handle.BaseSHA,
		HeadSHA:      headSHA,
		Stat:         strings.TrimSpace(stat),
		Patch:        patch,
		ChangedFiles: dirtyFiles,
	}, nil
}
