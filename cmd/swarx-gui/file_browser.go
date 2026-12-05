package main

import (
	"fmt"
	"path/filepath"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"

	"github.com/a1yamino/swarx/internal/protocol"
)

const fileBrowserRoot = "."

var iconBrowserFile = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M14 2H6a2 2 0 0 0-2 2v16a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V8Z"/><path d="M14 2v6h6"/></svg>`))

type fileBrowserWorkspace struct {
	id   string
	root string
}

type fileBrowserLocation struct {
	expanded    map[string]bool
	limits      map[string]int
	previewPath string
	lastFile    string
}

type fileBrowserState struct {
	workspace   fileBrowserWorkspace
	location    fileBrowserLocation
	directories map[string]*fileBrowserDirectory
	preview     *fileBrowserPreview
	tree        ui.ListState
	rows        []fileBrowserRow
}

type fileBrowserDirectory struct {
	loading bool
	listing workspaceFileListing
	err     error
}

type fileBrowserPreview struct {
	path      string
	loading   bool
	truncated bool
	err       error
	editor    *editor.State
}

type fileBrowserRow struct {
	entry workspaceFileEntry
	depth int
	note  string
	more  bool
}

func (w *Workbench) syncFileBrowser(visible bool, workspace protocol.Workspace) {
	key := fileBrowserWorkspace{id: workspace.ID, root: workspace.RootPath}
	if state := w.fileBrowser; state != nil && (state.workspace != key || !visible) {
		if w.fileBrowserLocations == nil {
			w.fileBrowserLocations = make(map[fileBrowserWorkspace]fileBrowserLocation)
		}
		w.fileBrowserLocations[state.workspace] = state.location
		w.fileBrowser = nil
	}
	if visible && key.root != "" && w.fileBrowser == nil {
		w.startFileBrowser(key, w.fileBrowserLocations[key])
	}
}

func (w *Workbench) startFileBrowser(workspace fileBrowserWorkspace, location fileBrowserLocation) {
	if location.expanded == nil {
		location.expanded = make(map[string]bool)
	}
	if location.limits == nil {
		location.limits = make(map[string]int)
	}
	state := &fileBrowserState{
		workspace:   workspace,
		location:    location,
		directories: make(map[string]*fileBrowserDirectory),
	}
	w.fileBrowser = state
	w.loadFileBrowserDirectory(state, fileBrowserRoot)
	if location.previewPath != "" {
		w.openFileBrowserPreview(state, location.previewPath)
	}
}

func (w *Workbench) loadFileBrowserDirectory(state *fileBrowserState, path string) {
	if cached := state.directories[path]; cached != nil && cached.err == nil {
		if !cached.loading {
			w.loadExpandedFileBrowserDirectories(state, cached.listing.Entries)
		}
		return
	}
	w.readFileBrowserDirectory(state, path)
}

func (w *Workbench) readFileBrowserDirectory(state *fileBrowserState, path string) {
	request := &fileBrowserDirectory{loading: true}
	if previous := state.directories[path]; previous != nil {
		request.listing = previous.listing
	}
	limit := state.location.limits[path]
	state.directories[path] = request
	state.rows = nil
	go func() {
		listing, err := listWorkspaceFiles(state.workspace.root, path, limit)
		w.postUI(func() {
			if w.fileBrowser != state || state.directories[path] != request {
				return
			}
			request.loading, request.err = false, err
			state.rows = nil
			if err != nil {
				return
			}
			request.listing = listing
			if path == fileBrowserRoot || state.location.expanded[path] {
				w.loadExpandedFileBrowserDirectories(state, listing.Entries)
			}
		})
	}()
}

func (w *Workbench) loadExpandedFileBrowserDirectories(state *fileBrowserState, entries []workspaceFileEntry) {
	for _, entry := range entries {
		if entry.IsDir && state.location.expanded[entry.Path] {
			w.loadFileBrowserDirectory(state, entry.Path)
		}
	}
}

func (w *Workbench) toggleFileBrowserDirectory(state *fileBrowserState, path string) {
	if state.location.expanded[path] {
		delete(state.location.expanded, path)
	} else {
		state.location.expanded[path] = true
		w.loadFileBrowserDirectory(state, path)
	}
	state.rows = nil
	w.requestRedraw()
}

func (w *Workbench) openFileBrowserPreview(state *fileBrowserState, path string) {
	request := &fileBrowserPreview{path: path, loading: true}
	state.preview = request
	state.location.previewPath = path
	state.location.lastFile = path
	go func() {
		content, truncated, err := previewWorkspaceFile(state.workspace.root, path)
		var buffer *editor.Buffer
		if err == nil && content != "" {
			buffer = editor.NewBuffer(content)
			buffer.SetLanguage(editor.LanguageForText(path, content))
		}
		w.postUI(func() {
			if w.fileBrowser != state || state.preview != request {
				return
			}
			request.loading, request.truncated, request.err = false, truncated, err
			if buffer != nil {
				request.editor = &editor.State{
					Buffer:          buffer,
					Label:           "文件内容 " + path,
					ReadOnly:        true,
					NoActiveLine:    true,
					NoFolding:       true,
					NoIndentGuides:  true,
					NoScrollPastEnd: true,
				}
			}
		})
	}()
	w.requestRedraw()
}

func (state *fileBrowserState) treeRows() []fileBrowserRow {
	if state.rows != nil {
		return state.rows
	}
	var visit func(string, int)
	visit = func(path string, depth int) {
		dir := state.directories[path]
		if dir == nil {
			return
		}
		appendNote := func(note string) {
			state.rows = append(state.rows, fileBrowserRow{entry: workspaceFileEntry{Path: path}, depth: depth, note: note})
		}
		switch {
		case dir.loading && len(dir.listing.Entries) == 0:
			appendNote("正在读取目录…")
		case dir.err != nil:
			appendNote("读取目录失败：" + dir.err.Error())
		case len(dir.listing.Entries) == 0:
			appendNote("此目录为空")
		}
		for _, entry := range dir.listing.Entries {
			state.rows = append(state.rows, fileBrowserRow{entry: entry, depth: depth})
			if entry.IsDir && state.location.expanded[entry.Path] {
				visit(entry.Path, depth+1)
			}
		}
		if dir.listing.Truncated {
			state.rows = append(state.rows, fileBrowserRow{entry: workspaceFileEntry{Path: path}, depth: depth, more: true})
		}
	}
	visit(fileBrowserRoot, 0)
	return state.rows
}

func (w *Workbench) renderFileBrowser(c *ui.Context, p swarxPalette) {
	state := w.fileBrowser
	if state == nil {
		swarxEmptyState(c, p, iconFolder, "未选择项目", "选择一个项目目录，或打开该项目的终端。", nil)
		return
	}
	ui.Column(c.Key("file-browser")).Fill().Clip().Children(func() {
		if state.preview == nil {
			w.renderFileBrowserTree(c, p, state)
		} else {
			w.renderFileBrowserPreview(c, p, state)
		}
	})
}

func (w *Workbench) renderFileBrowserTree(c *ui.Context, p swarxPalette, state *fileBrowserState) {
	t := c.Theme()
	root := state.workspace.root
	swarxHeaderBar(c.Key("file-tree-header"), p, func() {
		ui.Text(c, "文件").FontSize(12).FontWeight(600)
		ui.Spacer(c)
		ui.Text(c, filepath.Base(root)).FontSize(11).TextColor(t.TextMuted).SingleLine().TruncateMiddle().Tooltip(root)
		if swarxIconButton(c.Key("file-tree-refresh"), p, iconRefresh, 22, "刷新文件树", false, state.directories[fileBrowserRoot].loading).Clicked() {
			w.startFileBrowser(state.workspace, state.location)
			w.requestRedraw()
		}
	}).BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline)
	rows := state.treeRows()
	ui.List(c.Key("file-tree"), &state.tree, len(rows)).Label("项目文件").Fill().Padding(4, 6).ItemKey(func(i int) any {
		return struct {
			path string
			note bool
			more bool
		}{rows[i].entry.Path, rows[i].note != "", rows[i].more}
	}).Rows(func(row ui.ListRow) {
		w.renderFileBrowserRow(row.Context, p, state, rows[row.Index])
	})
}

func (w *Workbench) renderFileBrowserRow(c *ui.Context, p swarxPalette, state *fileBrowserState, row fileBrowserRow) {
	t := c.Theme()
	entry := row.entry
	indent := float32(6 + 12*min(row.depth, 10))
	if row.more {
		w.renderFileBrowserMore(c, p, state, entry.Path, indent)
		return
	}
	if row.note != "" {
		ui.Row(c).Height(23).FillWidth().PaddingStart(indent + 14).AlignItems(ui.Center).Children(func() {
			ui.Text(c, row.note).FontSize(11).TextColor(t.TextMuted).SingleLine().Tooltip(row.note)
		})
		return
	}
	label, tip := "预览文件 "+entry.Path, entry.Path
	icon := iconBrowserFile
	var chevron *ui.SVG
	enabled := entry.IsDir || entry.IsRegular
	expanded := state.location.expanded[entry.Path]
	if entry.IsDir {
		icon, chevron = iconFolder, iconChevronRight
		label = "展开目录 " + entry.Path
		if expanded {
			chevron = iconChevronDown
			label = "折叠目录 " + entry.Path
		}
	} else if !enabled {
		label = "无法预览 " + entry.Path
		tip = "此条目无法在项目内打开"
	}
	button := ui.ButtonBase(c).Label(label).Tooltip(tip).Disabled(!enabled).
		Height(23).FillWidth().Padding(0, 8, 0, indent).Radius(5).Gap(5).Justify(ui.Start).AlignItems(ui.Center)
	if entry.IsDir {
		button.Role(ui.RoleDisclosure).Expanded(expanded)
	}
	fg := t.Text
	switch {
	case entry.Path == state.location.lastFile:
		button.Background(p.SelectionBg)
	case button.Pressed():
		button.Background(t.SurfacePressed)
	case button.Hovered():
		button.Background(t.SurfaceHover)
	case !enabled:
		fg = t.TextMuted
	}
	button.Children(func() {
		if chevron != nil {
			ui.Icon(c, chevron).Width(11).FontSize(11).TextColor(t.TextMuted).Shrink(0)
		} else {
			ui.Box(c).Width(11).Shrink(0)
		}
		ui.Icon(c, icon).FontSize(13).TextColor(t.TextMuted).Shrink(0)
		ui.Text(c, entry.Name).FontSize(11.5).TextColor(fg).SingleLine().TruncateMiddle()
	})
	if button.Clicked() {
		if entry.IsDir {
			w.toggleFileBrowserDirectory(state, entry.Path)
		} else {
			w.openFileBrowserPreview(state, entry.Path)
		}
	}
}

func (w *Workbench) renderFileBrowserMore(c *ui.Context, p swarxPalette, state *fileBrowserState, path string, indent float32) {
	dir := state.directories[path]
	ui.Row(c).Height(23).PaddingStart(indent + 14).FillWidth().AlignItems(ui.Center).Children(func() {
		label := "显示更多"
		if dir.loading {
			label = "正在读取更多…"
		}
		button := swarxGhostButton(c, p, label, false, dir.loading).Padding(2, 7).Label("显示更多条目 " + path)
		if button.Clicked() {
			state.location.limits[path] = len(dir.listing.Entries) + workspaceDirectoryPageSize
			w.readFileBrowserDirectory(state, path)
			w.requestRedraw()
		}
	})
}

func (w *Workbench) renderFileBrowserPreview(c *ui.Context, p swarxPalette, state *fileBrowserState) {
	t := c.Theme()
	preview := state.preview
	swarxHeaderBar(c.Key("file-preview-header"), p, func() {
		if swarxIconButton(c.Key("file-preview-back"), p, iconArrowLeft, 22, "返回文件树", false).Clicked() {
			state.preview = nil
			state.location.previewPath = ""
			w.requestRedraw()
		}
		ui.Text(c, preview.path).Grow(1).FontSize(11.5).FontWeight(600).SingleLine().TruncateMiddle().Tooltip(preview.path)
		if swarxIconButton(c.Key("file-preview-refresh"), p, iconRefresh, 22, "刷新文件预览", false, preview.loading).Clicked() {
			w.openFileBrowserPreview(state, preview.path)
		}
	})
	switch {
	case preview.loading:
		ui.Row(c).Padding(10, 12).Gap(6).AlignItems(ui.Center).Children(func() {
			ui.Spinner(c)
			ui.Text(c, "正在读取文件…").FontSize(11.5).TextColor(t.TextMuted)
		})
	case preview.err != nil:
		swarxEmptyState(c, p, iconBrowserFile, "无法预览文件", preview.err.Error(), nil)
	case preview.editor == nil:
		swarxEmptyState(c, p, iconBrowserFile, "空文件", "", nil)
	default:
		if preview.truncated {
			ui.Text(c, fmt.Sprintf("仅显示文件开头（最多 %d KiB）", maxWorkspacePreviewBytes/1024)).
				Padding(6, 12).FontSize(11).TextColor(t.TextMuted).FillWidth().Wrap()
		}
		editor.View(c.Key(preview.path), preview.editor).Fill()
	}
}
