package policy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

const maxSymlinkHops = 40

// ErrSymlinkLoop indicates symlink resolution exceeded maxSymlinkHops.
var ErrSymlinkLoop = errors.New("symlink resolution exceeded hop limit")

// ResolvePath canonicalizes target relative to baseDir (expanding leading `~`
// and `$HOME` with homeDir) and resolves symlinks via filepath.EvalSymlinks
// even when trailing leaf files or directories do not exist yet, including
// dangling symlinks.
func ResolvePath(target, baseDir, homeDir string) (string, error) {
	target = strings.TrimSpace(target)
	if target == "" {
		return "", errors.New("empty path")
	}
	expanded := expandHome(target, homeDir)
	if !filepath.IsAbs(expanded) {
		if strings.TrimSpace(baseDir) == "" {
			var err error
			baseDir, err = os.Getwd()
			if err != nil {
				return "", err
			}
		}
		expanded = filepath.Join(expandHome(baseDir, homeDir), expanded)
	}
	cleaned := filepath.Clean(expanded)
	return resolveWithMissingLeaf(cleaned, 0)
}

func resolveWithMissingLeaf(p string, hops int) (string, error) {
	if hops > maxSymlinkHops {
		return "", fmt.Errorf("%w: %s", ErrSymlinkLoop, p)
	}
	// Fast path: entire path exists and resolves directly.
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return filepath.Clean(resolved), nil
	} else if isSymlinkLoopErr(err) {
		return "", fmt.Errorf("%w: %s", ErrSymlinkLoop, p)
	}

	// Walk upward collecting non-existent trailing path segments until we hit an
	// existing file, directory, or symlink (including a dangling symlink).
	cur := filepath.Clean(p)
	var missing []string
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			// Found deepest existing path component.
			if info.Mode()&os.ModeSymlink != 0 {
				// First try EvalSymlinks; if the target exists it handles chains.
				if resolved, evalErr := filepath.EvalSymlinks(cur); evalErr == nil {
					return joinMissing(resolved, missing), nil
				} else if isSymlinkLoopErr(evalErr) {
					return "", fmt.Errorf("%w: %s", ErrSymlinkLoop, cur)
				}
				// Dangling symlink: read link target and continue resolving so
				// symlinks to non-existent files outside workspace (e.g.
				// ~/.ssh/new_key) are still accurately caught!
				linkTarget, rerr := os.Readlink(cur)
				if rerr != nil {
					return "", rerr
				}
				if !filepath.IsAbs(linkTarget) {
					parentDir := filepath.Dir(cur)
					resolvedParent, perr := filepath.EvalSymlinks(parentDir)
					if perr != nil {
						if isSymlinkLoopErr(perr) {
							return "", fmt.Errorf("%w: %s", ErrSymlinkLoop, parentDir)
						}
						resolvedParent, perr = resolveWithMissingLeaf(parentDir, hops+1)
						if perr != nil {
							return "", perr
						}
					}
					linkTarget = filepath.Join(resolvedParent, linkTarget)
				}
				next := joinMissing(linkTarget, missing)
				return resolveWithMissingLeaf(next, hops+1)
			}

			resolvedAnc, evalErr := filepath.EvalSymlinks(cur)
			if evalErr != nil {
				// Ancestor directory itself might contain a dangling symlink;
				// fall back to cur if it's already root.
				if cur == filepath.Dir(cur) {
					return joinMissing(cur, missing), nil
				}
				return "", evalErr
			}
			return joinMissing(resolvedAnc, missing), nil
		}

		parent := filepath.Dir(cur)
		if parent == cur {
			// Reached filesystem root without finding an existing component.
			return joinMissing(cur, missing), nil
		}
		missing = append(missing, filepath.Base(cur))
		cur = parent
	}
}

func joinMissing(base string, reversedMissing []string) string {
	out := base
	for i := len(reversedMissing) - 1; i >= 0; i-- {
		out = filepath.Join(out, reversedMissing[i])
	}
	return filepath.Clean(out)
}

func isSymlinkLoopErr(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, syscall.ELOOP) || strings.Contains(strings.ToLower(err.Error()), "too many links")
}

func expandHome(p, homeDir string) string {
	if homeDir == "" {
		if h, err := os.UserHomeDir(); err == nil {
			homeDir = h
		}
	}
	if homeDir == "" {
		return p
	}
	switch {
	case p == "~":
		return homeDir
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(homeDir, p[2:])
	case p == "$HOME" || p == "${HOME}":
		return homeDir
	case strings.HasPrefix(p, "$HOME/"):
		return filepath.Join(homeDir, p[len("$HOME/"):])
	case strings.HasPrefix(p, "${HOME}/"):
		return filepath.Join(homeDir, p[len("${HOME}/"):])
	default:
		return p
	}
}

// isWithinPath reports whether target is equal to or inside root (both already
// canonicalized via ResolvePath).
func isWithinPath(target, root string) bool {
	if target == "" || root == "" {
		return false
	}
	rel, err := filepath.Rel(root, target)
	if err != nil {
		return false
	}
	if rel == "." {
		return true
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	return true
}

// isStrictlyInside reports whether target is strictly below root (not equal to
// root itself and not outside root).
func isStrictlyInside(target, root string) bool {
	if !isWithinPath(target, root) {
		return false
	}
	rel, err := filepath.Rel(root, target)
	return err == nil && rel != "."
}

var homeCredentialSubpaths = []string{
	".ssh",
	".aws",
	".gnupg",
	".kube",
	".netrc",
	".npmrc",
	".pypirc",
	".git-credentials",
	filepath.Join(".docker", "config.json"),
	filepath.Join(".config", "gh"),
	filepath.Join(".config", "gcloud"),
	filepath.Join(".config", "op"),
}

var systemCredentialPaths = []string{
	"/etc/shadow",
	"/etc/sudoers",
	"/etc/sudoers.d",
	"/etc/master.passwd",
	"/private/etc/shadow",
	"/private/etc/sudoers",
	"/private/etc/sudoers.d",
	"/private/etc/master.passwd",
}

// isCredentialPath checks whether a resolved path falls inside a sensitive
// credential directory or file (~/.ssh, ~/.aws, ~/.gnupg, etc.).
func isCredentialPath(resolvedTarget, homeDir string) (bool, string) {
	if resolvedTarget == "" {
		return false, ""
	}
	resolvedHome := ""
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	if homeDir != "" {
		if rh, err := ResolvePath(homeDir, "/", homeDir); err == nil {
			resolvedHome = rh
		} else {
			resolvedHome = filepath.Clean(homeDir)
		}
	}

	if resolvedHome != "" {
		for _, sub := range homeCredentialSubpaths {
			credRoot := filepath.Join(resolvedHome, sub)
			if r, err := ResolvePath(credRoot, resolvedHome, resolvedHome); err == nil {
				credRoot = r
			}
			if isWithinPath(resolvedTarget, credRoot) {
				return true, "~/" + filepath.ToSlash(sub)
			}
		}
	}

	for _, sysPath := range systemCredentialPaths {
		if isWithinPath(resolvedTarget, sysPath) {
			return true, sysPath
		}
	}
	return false, ""
}
