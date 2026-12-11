package worktree

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
)

type framedHasher struct {
	h   hash.Hash
	buf [8]byte
}

func newFramedHasher() *framedHasher {
	return &framedHasher{h: sha256.New()}
}

func (f *framedHasher) writeUint64(n uint64) {
	binary.BigEndian.PutUint64(f.buf[:], n)
	f.h.Write(f.buf[:])
}

func (f *framedHasher) writeBytes(b []byte) {
	f.writeUint64(uint64(len(b)))
	f.h.Write(b)
}

func (f *framedHasher) writeString(s string) {
	f.writeUint64(uint64(len(s)))
	io.WriteString(f.h, s)
}

func (f *framedHasher) sumHex() string {
	return hex.EncodeToString(f.h.Sum(nil))
}

// SharedInputAnchor hashes the declared working-tree inputs directly. HEAD, Git staging, ignore rules,
// and unrelated commits do not change the bytes consumed by verification.
func SharedInputAnchor(ctx context.Context, dir string, paths []string) (string, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer root.Close()
	hasher := newFramedHasher()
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
		hasher.writeString(name)
		info, err := root.Lstat(name)
		if errors.Is(err, fs.ErrNotExist) {
			hasher.writeString("absent")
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
			hasher.writeString("symlink")
			hasher.writeString(target)
			if filepath.IsAbs(target) {
				rel, err := filepath.Rel(dir, target)
				if err != nil || !filepath.IsLocal(rel) {
					return protocol.Errorf(protocol.ErrInvalidArgument, "verification input %q points outside the project", name)
				}
				return visit(rel)
			}
			return visit(filepath.Join(filepath.Dir(name), target))
		case info.IsDir():
			hasher.writeString("directory")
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
			hasher.writeString("file")
			if info.Mode().Perm()&0111 != 0 {
				hasher.writeString("executable")
			} else {
				hasher.writeString("regular")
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
			hasher.writeBytes(digest.Sum(nil))
		default:
			return protocol.Errorf(protocol.ErrInvalidArgument, "unsupported verification input %q (%s)", name, info.Mode().Type())
		}
		return nil
	}
	for _, path := range paths {
		hasher.writeString("input")
		hasher.writeString(path)
		if err := visit(path); err != nil {
			return "", err
		}
	}
	return "scope:" + hasher.sumHex(), nil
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
