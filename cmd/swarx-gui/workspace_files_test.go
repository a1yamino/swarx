package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
)

func writeWorkspaceTestFile(t *testing.T, root, relativePath, content string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(root, relativePath), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceFilesListsOneLevelWithDotfiles(t *testing.T) {
	root := t.TempDir()
	for _, dir := range []string{"pkg", "assets"} {
		if err := os.Mkdir(filepath.Join(root, dir), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeWorkspaceTestFile(t, root, "z.txt", "z")
	writeWorkspaceTestFile(t, root, ".env.example", "KEY=example")
	writeWorkspaceTestFile(t, root, "pkg/readme.md", "# 子目录")

	listing, err := listWorkspaceFiles(root, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []workspaceFileEntry{
		{Name: "assets", Path: "assets", IsDir: true},
		{Name: "pkg", Path: "pkg", IsDir: true},
		{Name: ".env.example", Path: ".env.example", IsRegular: true},
		{Name: "z.txt", Path: "z.txt", IsRegular: true},
	}
	if listing.Truncated || !slices.Equal(listing.Entries, want) {
		t.Fatalf("root listing = %+v, want %+v", listing, want)
	}

	listing, err = listWorkspaceFiles(root, listing.Entries[1].Path, 0)
	if err != nil {
		t.Fatal(err)
	}
	want = []workspaceFileEntry{{Name: "readme.md", Path: filepath.Join("pkg", "readme.md"), IsRegular: true}}
	if listing.Truncated || !slices.Equal(listing.Entries, want) {
		t.Fatalf("nested listing = %+v, want %+v", listing, want)
	}
	got, truncated, err := previewWorkspaceFile(root, listing.Entries[0].Path)
	if err != nil || truncated || got != "# 子目录" {
		t.Fatalf("nested file = (%q, %v, %v)", got, truncated, err)
	}
}

func TestWorkspaceFilesConfinesLinksAndSkipsSpecialFiles(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "project")
	for _, dir := range []string{filepath.Join(root, "pkg"), filepath.Join(parent, "outside")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	writeWorkspaceTestFile(t, root, "pkg/local.txt", "local")
	writeWorkspaceTestFile(t, parent, "outside/private.txt", "outside")
	for name, target := range map[string]string{
		"absolute-link": filepath.Join(parent, "outside", "private.txt"),
		"dir-link":      "pkg",
		"file-link":     "pkg/local.txt",
		"missing-link":  "missing",
		"outside-dir":   "../outside",
		"outside-file":  "../outside/private.txt",
	} {
		if err := os.Symlink(target, filepath.Join(root, name)); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}

	listing, err := listWorkspaceFiles(root, ".", 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []workspaceFileEntry{
		{Name: "dir-link", Path: "dir-link", IsDir: true},
		{Name: "pkg", Path: "pkg", IsDir: true},
		{Name: "absolute-link", Path: "absolute-link"},
		{Name: "file-link", Path: "file-link", IsRegular: true},
		{Name: "missing-link", Path: "missing-link"},
		{Name: "outside-dir", Path: "outside-dir"},
		{Name: "outside-file", Path: "outside-file"},
		{Name: "pipe", Path: "pipe"},
	}
	if !slices.Equal(listing.Entries, want) {
		t.Fatalf("links and special entries = %+v, want %+v", listing.Entries, want)
	}

	listing, err = listWorkspaceFiles(root, "dir-link", 0)
	if err != nil || len(listing.Entries) != 1 || listing.Entries[0].Path != filepath.Join("dir-link", "local.txt") {
		t.Fatalf("directory link = (%+v, %v)", listing, err)
	}
	for _, path := range []string{"file-link", listing.Entries[0].Path} {
		got, truncated, err := previewWorkspaceFile(root, path)
		if err != nil || truncated || got != "local" {
			t.Errorf("preview %q = (%q, %v, %v), want local content", path, got, truncated, err)
		}
	}

	for _, path := range []string{"../outside", filepath.Join(parent, "outside"), "outside-dir", "missing-link", "pipe"} {
		if listing, err := listWorkspaceFiles(root, path, 0); err == nil || len(listing.Entries) != 0 {
			t.Errorf("directory %q = (%+v, %v), want refusal without entries", path, listing, err)
		}
	}
	for _, path := range []string{
		"../outside/private.txt",
		filepath.Join(parent, "outside", "private.txt"),
		"absolute-link",
		"outside-file",
		"outside-dir/private.txt",
		"missing-link",
		"pipe",
	} {
		if got, truncated, err := previewWorkspaceFile(root, path); err == nil || truncated || got != "" {
			t.Errorf("preview %q = (%q, %v, %v), want refusal without content", path, got, truncated, err)
		}
	}
	if _, _, err := previewWorkspaceFile(root, "pipe"); !errors.Is(err, errWorkspaceFileType) {
		t.Errorf("pipe preview error = %v, want unsupported file type", err)
	}
}

func TestWorkspaceFilesCanReadBeyondFirstDirectoryPage(t *testing.T) {
	root := t.TempDir()
	for i := range workspaceDirectoryPageSize + 1 {
		writeWorkspaceTestFile(t, root, fmt.Sprintf("%04d.txt", i), "")
	}
	listing, err := listWorkspaceFiles(root, ".", 0)
	if err != nil {
		t.Fatal(err)
	}
	if !listing.Truncated || len(listing.Entries) != workspaceDirectoryPageSize {
		t.Fatalf("first page entries=%d, truncated=%v", len(listing.Entries), listing.Truncated)
	}

	full, err := listWorkspaceFiles(root, ".", workspaceDirectoryPageSize+1)
	if err != nil {
		t.Fatal(err)
	}
	if full.Truncated || len(full.Entries) != workspaceDirectoryPageSize+1 {
		t.Fatalf("expanded page entries=%d, truncated=%v", len(full.Entries), full.Truncated)
	}
	for i, entry := range full.Entries {
		want := fmt.Sprintf("%04d.txt", i)
		if entry.Path != want {
			t.Fatalf("expanded entry %d = %q, want %q", i, entry.Path, want)
		}
	}
}

func TestWorkspaceFilePreviewBoundsAndClassifiesText(t *testing.T) {
	root := t.TempDir()
	asciiAtLimit := strings.Repeat("a", maxWorkspacePreviewBytes)
	beforeBoundaryRune := strings.Repeat("a", maxWorkspacePreviewBytes-1)
	runeEndingAtLimit := strings.Repeat("a", maxWorkspacePreviewBytes-len("🙂")) + "🙂"
	for _, test := range []struct {
		name          string
		content       string
		wantTruncated bool
		wantPrefix    string
		wantErr       error
	}{
		{name: "empty"},
		{name: "UTF-8 and replacement character", content: "普通文本\t文件\r\n�"},
		{name: "exact limit", content: asciiAtLimit},
		{name: "large ASCII", content: asciiAtLimit + "b", wantTruncated: true, wantPrefix: asciiAtLimit},
		{name: "rune ends at limit", content: runeEndingAtLimit + "b", wantTruncated: true, wantPrefix: runeEndingAtLimit},
		{name: "rune crosses limit", content: beforeBoundaryRune + "🙂b", wantTruncated: true, wantPrefix: beforeBoundaryRune},
		{name: "invalid UTF-8 across limit", content: beforeBoundaryRune + "\xf0abc", wantErr: errWorkspaceFileText},
		{name: "incomplete rune at EOF", content: beforeBoundaryRune + "\xf0\x9f", wantErr: errWorkspaceFileText},
		{name: "invalid UTF-8", content: "\xff", wantErr: errWorkspaceFileText},
		{name: "large binary", content: "PNG\x00" + asciiAtLimit, wantErr: errWorkspaceFileText},
		{name: "control data", content: "\x1b[0m", wantErr: errWorkspaceFileText},
	} {
		t.Run(test.name, func(t *testing.T) {
			writeWorkspaceTestFile(t, root, "file", test.content)
			got, truncated, err := previewWorkspaceFile(root, "file")
			if !errors.Is(err, test.wantErr) {
				t.Fatalf("preview error = %v, want %v", err, test.wantErr)
			}
			if truncated != test.wantTruncated {
				t.Errorf("preview truncated = %v, want %v", truncated, test.wantTruncated)
			}
			want := test.content
			switch {
			case test.wantTruncated:
				want = test.wantPrefix
			case test.wantErr != nil:
				want = ""
			}
			if got != want {
				t.Errorf("preview = %d bytes, want %d matching bytes", len(got), len(want))
			}
		})
	}
	if _, _, err := previewWorkspaceFile(root, "missing"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing file error = %v, want not-exist error", err)
	}
	if _, err := listWorkspaceFiles(filepath.Join(root, "missing-root"), ".", 0); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("missing root error = %v, want not-exist error", err)
	}
}
