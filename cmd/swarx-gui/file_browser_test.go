package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestFileBrowserNavigation(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join("src", "main.go")
	testutil.NoError(t, os.Mkdir(filepath.Join(root, "src"), 0o755))
	writeBrowserFixture(t, root, path, "package main\n")
	writeBrowserFixture(t, root, "binary.bin", "\x00\x01")
	writeBrowserFixture(t, root, "empty.txt", "")
	large := strings.Repeat("0123456789\n", maxWorkspacePreviewBytes/11+1)
	writeBrowserFixture(t, root, "large.txt", large)

	w := NewWorkbench(nil, "", "")
	visible := true
	workspace := protocol.Workspace{ID: "project", RootPath: root}
	tt := ui.NewTester(func(c *ui.Context) {
		w.applyUIActions()
		w.syncFileBrowser(visible, workspace)
		if visible {
			w.renderFileBrowser(c, swarxPaletteOf(c))
		}
	}, 440, 480)
	available := func(label string) bool {
		_, ok := tt.Access(label)
		return ok
	}
	showContent := func(content string) bool {
		preview, ok := tt.Access("文件内容 " + path)
		return ok && preview.ReadOnly && preview.Value == content
	}

	waitUI(t, tt, "root directory", func() bool { return available("展开目录 src") })
	if _, loaded := w.fileBrowser.directories["src"]; loaded {
		t.Fatal("the collapsed directory was read before it was expanded")
	}
	clickUI(t, tt, "展开目录 src")
	waitUI(t, tt, "expanded directory", func() bool { return available("预览文件 " + path) })
	if folder, ok := tt.AccessByRole(ui.RoleDisclosure, "折叠目录 src"); !ok || !folder.Expanded {
		t.Fatalf("expanded directory state is missing from accessibility: %+v", folder)
	}
	clickUI(t, tt, "预览文件 "+path)
	waitUI(t, tt, "read-only text contents", func() bool { return showContent("package main\n") })
	if lang := w.fileBrowser.preview.editor.Buffer.Language(); lang == nil || lang.Name != "Go" {
		t.Fatalf("selected Go file uses %v for syntax highlighting", lang)
	}
	visible = false
	tt.Frame()
	writeBrowserFixture(t, root, path, "package reopened\n")
	writeBrowserFixture(t, root, filepath.Join("src", "new.go"), "package reopened\n")
	visible = true
	tt.Frame()
	waitUI(t, tt, "reopening Files restores the preview with the latest content", func() bool { return showContent("package reopened\n") })

	writeBrowserFixture(t, root, path, "package refreshed\n")
	clickUI(t, tt, "刷新文件预览")
	waitUI(t, tt, "updated contents", func() bool { return showContent("package refreshed\n") })
	clickUI(t, tt, "返回文件树")
	waitUI(t, tt, "restored expanded directory shows a new file", func() bool {
		return available("预览文件 "+path) && available("预览文件 "+filepath.Join("src", "new.go"))
	})
	clickUI(t, tt, "折叠目录 src")
	if available("预览文件 " + path) {
		t.Fatal("a file in a collapsed directory remained visible")
	}

	for _, fixture := range []struct{ name, message string }{
		{"binary.bin", errWorkspaceFileText.Error()},
		{"empty.txt", "空文件"},
	} {
		clickUI(t, tt, "预览文件 "+fixture.name)
		waitUI(t, tt, fixture.name, func() bool { return tt.HasText(fixture.message) })
		clickUI(t, tt, "返回文件树")
	}
	clickUI(t, tt, "预览文件 large.txt")
	waitUI(t, tt, "bounded preview of a large text file", func() bool {
		preview, ok := tt.Access("文件内容 large.txt")
		return ok && preview.Value == large[:maxWorkspacePreviewBytes] &&
			tt.HasText(fmt.Sprintf("仅显示文件开头（最多 %d KiB）", maxWorkspacePreviewBytes/1024))
	})
	clickUI(t, tt, "返回文件树")
	writeBrowserFixture(t, root, "new.txt", "new file")
	clickUI(t, tt, "刷新文件树")
	waitUI(t, tt, "new file after refreshing the tree", func() bool { return available("预览文件 new.txt") })
}

func TestFileBrowserKeepsLargeDirectoriesNavigable(t *testing.T) {
	root := t.TempDir()
	names := make([]string, workspaceDirectoryPageSize+1)
	for i := range names {
		names[i] = fmt.Sprintf("file-%04d.txt", i)
		writeBrowserFixture(t, root, names[i], fmt.Sprint(i))
	}
	w := NewWorkbench(nil, "", "")
	workspace := protocol.Workspace{ID: "project", RootPath: root}
	tt := ui.NewTester(func(c *ui.Context) {
		w.applyUIActions()
		w.syncFileBrowser(true, workspace)
		w.renderFileBrowser(c, swarxPaletteOf(c))
	}, 440, 360)
	rootDirectory := func() *fileBrowserDirectory { return w.fileBrowser.directories[fileBrowserRoot] }
	waitUI(t, tt, "the first page of directory entries", func() bool {
		dir := rootDirectory()
		return dir != nil && !dir.loading
	})
	first := rootDirectory()
	testutil.NoError(t, first.err)
	if !first.listing.Truncated || len(first.listing.Entries) != workspaceDirectoryPageSize {
		t.Fatalf("expected a truncated first page of %d entries, got %d (truncated=%v)",
			workspaceDirectoryPageSize, len(first.listing.Entries), first.listing.Truncated)
	}
	if name := first.listing.Entries[0].Name; !tt.HasText(name) {
		t.Fatalf("the first directory entry %q is not visible", name)
	}
	if count := len(tt.AccessAll()); count >= workspaceDirectoryPageSize {
		t.Fatalf("a %d-entry directory created %d accessible elements in one viewport", workspaceDirectoryPageSize, count)
	}
	listed := make(map[string]bool, len(first.listing.Entries))
	for _, entry := range first.listing.Entries {
		listed[entry.Name] = true
	}
	missing := slices.IndexFunc(names, func(name string) bool { return !listed[name] })
	if missing < 0 {
		t.Fatal("every fixture file already appeared on the first page")
	}
	target := names[missing]

	w.fileBrowser.tree.ScrollTo(len(first.listing.Entries), ui.End)
	tt.Frame()
	testutil.NoError(t, tt.Click("显示更多条目 ."))
	waitUI(t, tt, "the expanded directory to finish loading", func() bool {
		dir := rootDirectory()
		return dir != nil && !dir.loading && (dir.err != nil || !dir.listing.Truncated)
	})
	expanded := rootDirectory()
	testutil.NoError(t, expanded.err)
	if expanded.listing.Truncated || len(expanded.listing.Entries) != len(names) {
		t.Fatalf("expected all %d entries after expanding, got %d (truncated=%v)",
			len(names), len(expanded.listing.Entries), expanded.listing.Truncated)
	}
	row := slices.IndexFunc(expanded.listing.Entries, func(entry workspaceFileEntry) bool { return entry.Name == target })
	if row < 0 {
		t.Fatalf("expanded directory did not include %q", target)
	}
	w.fileBrowser.tree.ScrollTo(row, ui.Center)
	tt.Frame()
	testutil.NoError(t, tt.Click("预览文件 "+target))
	waitUI(t, tt, "preview of a file past the first page", func() bool {
		preview, ok := tt.Access("文件内容 " + target)
		return ok && preview.Value == fmt.Sprint(missing)
	})
}

func TestFileBrowserDiscardsStaleWorkspacePreview(t *testing.T) {
	firstRoot, secondRoot := t.TempDir(), t.TempDir()
	writeBrowserFixture(t, firstRoot, "same.txt", "first project's old contents")
	writeBrowserFixture(t, secondRoot, "same.txt", "second project's contents")
	w := NewWorkbench(nil, "", "")
	redraw := make(chan struct{}, 1)
	w.SetCallbacks(func() {
		select {
		case redraw <- struct{}{}:
		default:
		}
	}, nil)
	applyWhenReady := func(apply bool) {
		t.Helper()
		deadline := time.After(5 * time.Second)
		for {
			w.mu.Lock()
			hasAction := len(w.uiActions) != 0
			w.mu.Unlock()
			if hasAction {
				if apply {
					w.applyUIActions()
				}
				return
			}
			select {
			case <-redraw:
			case <-deadline:
				t.Fatal("file browser did not return an asynchronous result")
			}
		}
	}
	first := protocol.Workspace{ID: "project", RootPath: firstRoot}
	second := protocol.Workspace{ID: "project", RootPath: secondRoot}
	w.syncFileBrowser(true, first)
	applyWhenReady(true)
	oldState := w.fileBrowser
	w.openFileBrowserPreview(oldState, "same.txt")
	applyWhenReady(false)

	w.syncFileBrowser(true, second)
	w.applyUIActions()
	if oldState.preview.editor != nil || w.fileBrowser.preview != nil {
		t.Fatal("a pending preview was installed after switching project roots")
	}
	writeBrowserFixture(t, firstRoot, "same.txt", "first project's new contents")
	w.syncFileBrowser(true, first)
	if state := w.fileBrowser; state == oldState || state.preview == nil || state.preview.path != "same.txt" {
		t.Fatal("returning to the project did not restore its own preview path")
	}
	for w.fileBrowser.preview.loading {
		applyWhenReady(true)
	}
	if preview := w.fileBrowser.preview; preview.editor == nil || preview.editor.Buffer.String() != "first project's new contents" {
		t.Fatalf("restored preview did not read the current file: %+v", preview)
	}
}

func writeBrowserFixture(t *testing.T, root, path, contents string) {
	t.Helper()
	testutil.NoError(t, os.WriteFile(filepath.Join(root, path), []byte(contents), 0o644))
}
