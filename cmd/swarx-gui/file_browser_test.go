package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestFileBrowserNavigation(t *testing.T) {
	root := t.TempDir()
	path := filepath.Join("src", "main.go")
	if err := os.Mkdir(filepath.Join(root, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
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
	click := func(label string) {
		t.Helper()
		if err := tt.Click(label); err != nil {
			t.Fatal(err)
		}
	}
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
	click("展开目录 src")
	waitUI(t, tt, "expanded directory", func() bool { return available("预览文件 " + path) })
	if folder, ok := tt.AccessByRole(ui.RoleDisclosure, "折叠目录 src"); !ok || !folder.Expanded {
		t.Fatalf("expanded directory state is missing from accessibility: %+v", folder)
	}
	click("预览文件 " + path)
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
	click("刷新文件预览")
	waitUI(t, tt, "updated contents", func() bool { return showContent("package refreshed\n") })
	click("返回文件树")
	waitUI(t, tt, "restored expanded directory shows a new file", func() bool {
		return available("预览文件 "+path) && available("预览文件 "+filepath.Join("src", "new.go"))
	})
	click("折叠目录 src")
	if available("预览文件 " + path) {
		t.Fatal("a file in a collapsed directory remained visible")
	}

	for _, fixture := range []struct{ name, message string }{
		{"binary.bin", errWorkspaceFileText.Error()},
		{"empty.txt", "空文件"},
	} {
		click("预览文件 " + fixture.name)
		waitUI(t, tt, fixture.name, func() bool { return tt.HasText(fixture.message) })
		click("返回文件树")
	}
	click("预览文件 large.txt")
	waitUI(t, tt, "bounded preview of a large text file", func() bool {
		preview, ok := tt.Access("文件内容 large.txt")
		return ok && preview.Value == large[:maxWorkspacePreviewBytes] &&
			tt.HasText(fmt.Sprintf("仅显示文件开头（最多 %d KiB）", maxWorkspacePreviewBytes/1024))
	})
	click("返回文件树")
	writeBrowserFixture(t, root, "new.txt", "new file")
	click("刷新文件树")
	waitUI(t, tt, "new file after refreshing the tree", func() bool { return available("预览文件 new.txt") })
}

func TestFileBrowserKeepsLargeDirectoriesNavigable(t *testing.T) {
	root := t.TempDir()
	for i := range workspaceDirectoryPageSize + 1 {
		writeBrowserFixture(t, root, fmt.Sprintf("file-%04d.txt", i), fmt.Sprint(i))
	}
	w := NewWorkbench(nil, "", "")
	workspace := protocol.Workspace{ID: "project", RootPath: root}
	tt := ui.NewTester(func(c *ui.Context) {
		w.applyUIActions()
		w.syncFileBrowser(true, workspace)
		w.renderFileBrowser(c, swarxPaletteOf(c))
	}, 440, 360)
	last := fmt.Sprintf("file-%04d.txt", workspaceDirectoryPageSize)
	waitUI(t, tt, "the first page of directory entries", func() bool {
		return tt.HasText("file-0000.txt")
	})
	if count := len(tt.AccessAll()); count >= workspaceDirectoryPageSize {
		t.Fatalf("a %d-entry directory created %d accessible elements in one viewport", workspaceDirectoryPageSize, count)
	}
	w.fileBrowser.tree.ScrollTo(workspaceDirectoryPageSize, ui.End)
	tt.Frame()
	if err := tt.Click("显示更多条目 ."); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "file past the first page", func() bool { return tt.HasText(last) })
	if err := tt.Click("预览文件 " + last); err != nil {
		t.Fatal(err)
	}
	waitUI(t, tt, "preview of a file past the first page", func() bool {
		preview, ok := tt.Access("文件内容 " + last)
		return ok && preview.Value == fmt.Sprint(workspaceDirectoryPageSize)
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
	if err := os.WriteFile(filepath.Join(root, path), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
}
