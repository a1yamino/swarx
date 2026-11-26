package worktree

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

// SharedInputAnchor hashes the declared working-tree inputs directly. HEAD, Git staging, ignore rules,
// and unrelated commits do not change the bytes consumed by verification.
func SharedInputAnchor(ctx context.Context, dir string, paths []string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	hash := sha256.New()
	write := func(value string) {
		var size [8]byte
		binary.BigEndian.PutUint64(size[:], uint64(len(value)))
		hash.Write(size[:])
		io.WriteString(hash, value)
	}
	seen := map[string]bool{}
	var visit func(string) error
	visit = func(name string) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !filepath.IsLocal(name) || slices.Contains(strings.Split(filepath.ToSlash(name), "/"), ".git") {
			return protocol.Errorf(protocol.ErrInvalidArgument, "verification input %q leaves the project or points into Git metadata", name)
		}
		if seen[name] {
			return nil
		}
		seen[name] = true
		write(name)
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			write("absent")
			return nil
		}
		if err != nil {
			return fmt.Errorf("read verification input %q: %w", name, err)
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := root.Readlink(name)
			if err != nil {
				return err
			}
			write("symlink")
			write(target)
			if filepath.IsAbs(target) {
				rel, err := filepath.Rel(dir, target)
				if err != nil || !filepath.IsLocal(rel) {
					return protocol.Errorf(protocol.ErrInvalidArgument, "verification input %q points outside the project", name)
				}
				return visit(rel)
			}
			return visit(filepath.Join(filepath.Dir(name), target))
		case info.IsDir():
			write("directory")
			children, err := fs.ReadDir(root.FS(), name)
			if err != nil {
				return err
			}
			for _, child := range children {
				if child.Name() == ".git" || strings.HasPrefix(child.Name(), ".swarx-verify-") {
					continue
				}
				if err := visit(filepath.Join(name, child.Name())); err != nil {
					return err
				}
			}
		case info.Mode().IsRegular():
			write("file")
			if info.Mode().Perm()&0111 != 0 {
				write("executable")
			} else {
				write("regular")
			}
			file, err := root.Open(name)
			if err != nil {
				return err
			}
			defer file.Close()
			digest := sha256.New()
			if _, err := io.Copy(digest, file); err != nil {
				return err
			}
			write(string(digest.Sum(nil)))
		default:
			return protocol.Errorf(protocol.ErrInvalidArgument, "unsupported verification input %q (%s)", name, info.Mode().Type())
		}
		return nil
	}
	for _, path := range paths {
		write("input")
		write(path)
		if err := visit(path); err != nil {
			return "", err
		}
	}
	return "scope:" + hex.EncodeToString(hash.Sum(nil)), nil
}

func sharedHandleAnchor(ctx context.Context, h Handle) (string, error) {
	if len(h.VerifyPaths) != 0 {
		return SharedInputAnchor(ctx, h.Path, h.VerifyPaths)
	}
	anchor, _, err := sharedWorkspaceAnchor(ctx, h.Path)
	return anchor, err
}

// VerifySharedAnchor compares the same input snapshot used at submission.
func VerifySharedAnchor(ctx context.Context, handle Handle, expectedSHA string) error {
	actual, err := sharedHandleAnchor(ctx, handle)
	if err != nil {
		return err
	}
	if actual != expectedSHA {
		return protocol.Errorf(protocol.ErrSHADrift, "shared workspace drifted from %s to %s", expectedSHA, actual).
			WithDetails(map[string]any{"expected_sha": expectedSHA, "actual_sha": actual})
	}
	return nil
}

// SharedIntegrationAnchor covers the entire Git workspace and any additional
// declared inputs, including files ignored by Git.
func SharedIntegrationAnchor(ctx context.Context, dir string, paths []string) (string, error) {
	workspace, _, err := sharedWorkspaceAnchor(ctx, dir)
	if err != nil {
		return "", err
	}
	if len(paths) == 0 {
		return workspace, nil
	}
	inputs, err := SharedInputAnchor(ctx, dir, paths)
	if err != nil {
		return "", err
	}
	return workspace + "+" + inputs, nil
}
