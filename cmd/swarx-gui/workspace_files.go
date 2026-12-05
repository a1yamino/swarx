package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"unicode"
	"unicode/utf8"
)

const (
	workspaceDirectoryPageSize = 500
	maxWorkspacePreviewBytes   = 128 * 1024
)

var (
	errWorkspaceFileType = errors.New("仅支持预览普通文件")
	errWorkspaceFileText = errors.New("此文件不是 UTF-8 纯文本，无法预览")
)

type workspaceFileEntry struct {
	Name      string
	Path      string
	IsDir     bool
	IsRegular bool
}

type workspaceFileListing struct {
	Entries   []workspaceFileEntry
	Truncated bool
}

// listWorkspaceFiles reads only the selected directory in a registered workspace.
func listWorkspaceFiles(rootPath, relativeDir string, limit int) (workspaceFileListing, error) {
	if limit <= 0 {
		limit = workspaceDirectoryPageSize
	}
	if relativeDir == "" {
		relativeDir = "."
	}
	root, err := openWorkspaceFileRoot(rootPath, relativeDir)
	if err != nil {
		return workspaceFileListing{}, err
	}
	defer root.Close()

	relativeDir = filepath.Clean(relativeDir)
	dir, err := root.OpenFile(relativeDir, os.O_RDONLY|syscall.O_DIRECTORY, 0)
	if err != nil {
		return workspaceFileListing{}, fmt.Errorf("无法打开目录：%w", err)
	}
	defer dir.Close()

	children, err := dir.ReadDir(limit + 1)
	if err != nil && !errors.Is(err, io.EOF) {
		return workspaceFileListing{}, fmt.Errorf("无法读取目录：%w", err)
	}
	truncated := len(children) > limit
	if truncated {
		children = children[:limit]
	}

	entries := make([]workspaceFileEntry, 0, len(children))
	for _, child := range children {
		name := child.Name()
		path := filepath.Join(relativeDir, name)
		mode := child.Type()
		if mode&os.ModeSymlink != 0 {
			// Root follows relative links only when their targets stay in the workspace.
			if info, err := root.Stat(path); err == nil {
				mode = info.Mode()
			}
		}
		entries = append(entries, workspaceFileEntry{
			Name:      name,
			Path:      path,
			IsDir:     mode.IsDir(),
			IsRegular: mode.IsRegular(),
		})
	}
	slices.SortFunc(entries, func(a, b workspaceFileEntry) int {
		switch {
		case a.IsDir && !b.IsDir:
			return -1
		case !a.IsDir && b.IsDir:
			return 1
		default:
			return cmp.Compare(a.Name, b.Name)
		}
	})
	return workspaceFileListing{Entries: entries, Truncated: truncated}, nil
}

func previewWorkspaceFile(rootPath, relativePath string) (string, bool, error) {
	root, err := openWorkspaceFileRoot(rootPath, relativePath)
	if err != nil {
		return "", false, err
	}
	defer root.Close()

	relativePath = filepath.Clean(relativePath)
	info, err := root.Stat(relativePath)
	if err != nil {
		return "", false, fmt.Errorf("无法访问文件：%w", err)
	}
	if !info.Mode().IsRegular() {
		return "", false, errWorkspaceFileType
	}

	// A file replaced by a pipe between Stat and OpenFile cannot block opening.
	file, err := root.OpenFile(relativePath, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOCTTY, 0)
	if err != nil {
		return "", false, fmt.Errorf("无法打开文件：%w", err)
	}
	defer file.Close()

	info, err = file.Stat()
	if err != nil {
		return "", false, fmt.Errorf("无法获取文件信息：%w", err)
	}
	if !info.Mode().IsRegular() {
		return "", false, errWorkspaceFileType
	}

	// Read enough to validate a UTF-8 rune that starts before the preview limit.
	data, err := io.ReadAll(io.LimitReader(file, maxWorkspacePreviewBytes+utf8.UTFMax-1))
	if err != nil {
		return "", false, fmt.Errorf("无法读取文件：%w", err)
	}

	end := 0
	for end < min(len(data), maxWorkspacePreviewBytes) {
		r, size := utf8.DecodeRune(data[end:])
		if (r == utf8.RuneError && size == 1) || (unicode.IsControl(r) && !unicode.IsSpace(r)) {
			return "", false, errWorkspaceFileText
		}
		if end+size > maxWorkspacePreviewBytes {
			break
		}
		end += size
	}
	return string(data[:end]), len(data) > maxWorkspacePreviewBytes, nil
}

func openWorkspaceFileRoot(rootPath, relativePath string) (*os.Root, error) {
	if !filepath.IsAbs(rootPath) {
		return nil, errors.New("项目目录需要使用绝对路径")
	}
	if !filepath.IsLocal(relativePath) {
		return nil, errors.New("请选择项目目录内的路径")
	}
	root, err := os.OpenRoot(rootPath)
	if err != nil {
		return nil, fmt.Errorf("无法打开项目目录：%w", err)
	}
	return root, nil
}
