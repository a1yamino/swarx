package main

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/a1yamino/swarx/internal/protocol"
)

type diffLineKind uint8

const (
	diffLineContext diffLineKind = iota
	diffLineAdded
	diffLineDeleted
	diffLineHunk
	diffLineMeta
)

type diffRenderLine struct {
	Kind    diffLineKind
	OldNum  string
	NewNum  string
	Content string
}

type parsedFileDiff struct {
	Path      string
	Added     int
	Deleted   int
	LineCount int
	RawPatch  string
	Lines     []diffRenderLine
	Markdown  string
}

type cachedParsedDiff struct {
	Patch        string
	ChangedFiles []string
	Files        []parsedFileDiff
}

func diffCacheKey(taskID string, d protocol.BranchDiff) string {
	return fmt.Sprintf("%s|%s|%s|%s|%d", taskID, d.WorkerID, d.BranchName, d.HeadSHA, len(d.Patch))
}

func (w *Workbench) parsedFilesForDiff(taskID string, d protocol.BranchDiff) []parsedFileDiff {
	key := diffCacheKey(taskID, d)
	if w.diffCache != nil {
		if cached, ok := w.diffCache[key]; ok && cached.Patch == d.Patch && slices.Equal(cached.ChangedFiles, d.ChangedFiles) {
			return cached.Files
		}
	}
	files := parseUnifiedPatchByFile(d)
	if w.diffCache == nil {
		w.diffCache = make(map[string]cachedParsedDiff)
	}
	if len(w.diffCache) > 64 {
		clear(w.diffCache)
	}
	w.diffCache[key] = cachedParsedDiff{Patch: d.Patch, ChangedFiles: slices.Clone(d.ChangedFiles), Files: files}
	return files
}

func parseUnifiedPatchByFile(d protocol.BranchDiff) []parsedFileDiff {
	patch := strings.ReplaceAll(d.Patch, "\r\n", "\n")
	if strings.TrimSpace(patch) == "" {
		files := make([]parsedFileDiff, 0, len(d.ChangedFiles))
		for _, path := range d.ChangedFiles {
			files = append(files, parsedFileDiff{Path: path})
		}
		return files
	}

	lines := strings.Split(strings.TrimSuffix(patch, "\n"), "\n")
	var chunks [][]string
	var cur []string
	sawGitHeader := false
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			sawGitHeader = true
			if len(cur) > 0 {
				chunks = append(chunks, cur)
			}
			cur = []string{line}
			continue
		}
		cur = append(cur, line)
	}
	if len(cur) > 0 {
		chunks = append(chunks, cur)
	}

	if !sawGitHeader {
		chunks = [][]string{lines}
	}

	out := make([]parsedFileDiff, 0, len(chunks))
	for i, chunk := range chunks {
		path := extractDiffFilePath(chunk)
		if path == "" {
			if i < len(d.ChangedFiles) && d.ChangedFiles[i] != "" {
				path = d.ChangedFiles[i]
			} else if len(d.ChangedFiles) == 1 && d.ChangedFiles[0] != "" {
				path = d.ChangedFiles[0]
			} else if d.BranchName != "" {
				path = d.BranchName
			} else {
				path = "工作区变更"
			}
		}
		added, deleted := countPatchLines(chunk)
		raw := strings.TrimRight(strings.Join(chunk, "\n"), "\n")
		if raw == "" {
			continue
		}
		out = append(out, parsedFileDiff{
			Path:      path,
			Added:     added,
			Deleted:   deleted,
			LineCount: len(chunk),
			RawPatch:  raw,
			Lines:     parseDiffRenderLines(chunk),
			Markdown:  diffMarkdown(raw),
		})
	}
	for _, path := range d.ChangedFiles {
		if !slices.ContainsFunc(out, func(f parsedFileDiff) bool { return f.Path == path }) {
			out = append(out, parsedFileDiff{Path: path})
		}
	}
	return out
}

func parseDiffRenderLines(chunk []string) []diffRenderLine {
	var out []diffRenderLine
	oldLine := 0
	newLine := 0
	inHunk := false
	for _, line := range chunk {
		switch {
		case strings.HasPrefix(line, "diff --git "),
			strings.HasPrefix(line, "index "),
			strings.HasPrefix(line, "--- "),
			strings.HasPrefix(line, "+++ "):
			continue
		case strings.HasPrefix(line, "@@"):
			inHunk = true
			if o, n, ok := parseHunkHeaderNums(line); ok {
				oldLine, newLine = o, n
			}
			out = append(out, diffRenderLine{Kind: diffLineHunk, Content: line})
		case !inHunk:
			out = append(out, diffRenderLine{Kind: diffLineMeta, Content: line})
		case strings.HasPrefix(line, "+"):
			out = append(out, diffRenderLine{
				Kind:    diffLineAdded,
				NewNum:  strconv.Itoa(newLine),
				Content: line,
			})
			newLine++
		case strings.HasPrefix(line, "-"):
			out = append(out, diffRenderLine{
				Kind:    diffLineDeleted,
				OldNum:  strconv.Itoa(oldLine),
				Content: line,
			})
			oldLine++
		case strings.HasPrefix(line, `\`):
			out = append(out, diffRenderLine{Kind: diffLineMeta, Content: line})
		default:
			out = append(out, diffRenderLine{
				Kind:    diffLineContext,
				OldNum:  strconv.Itoa(oldLine),
				NewNum:  strconv.Itoa(newLine),
				Content: line,
			})
			oldLine++
			newLine++
		}
	}
	return out
}

func parseHunkHeaderNums(hdr string) (oldStart, newStart int, ok bool) {
	// Format: @@ -oldStart[,oldCount] +newStart[,newCount] @@
	rest, found := strings.CutPrefix(hdr, "@@ ")
	if !found {
		return 0, 0, false
	}
	end := strings.Index(rest, " @@")
	if end >= 0 {
		rest = rest[:end]
	}
	parts := strings.Fields(rest)
	if len(parts) < 2 {
		return 0, 0, false
	}
	parseRange := func(tok string, prefix string) (int, bool) {
		tok = strings.TrimPrefix(tok, prefix)
		if comma := strings.IndexByte(tok, ','); comma >= 0 {
			tok = tok[:comma]
		}
		v, err := strconv.Atoi(tok)
		return v, err == nil
	}
	o, ok1 := parseRange(parts[0], "-")
	n, ok2 := parseRange(parts[1], "+")
	return o, n, ok1 && ok2
}

func diffMarkdown(patch string) string {
	fence := "```"
	for strings.Contains(patch, fence) {
		fence += "`"
	}
	return fence + "diff\n" + patch + "\n" + fence
}

func extractDiffFilePath(lines []string) string {
	for _, line := range lines {
		if strings.HasPrefix(line, "+++ b/") {
			return strings.TrimSpace(strings.TrimPrefix(line, "+++ b/"))
		}
		if strings.HasPrefix(line, "+++ ") && !strings.HasPrefix(line, "+++ /dev/null") {
			p := strings.TrimSpace(strings.TrimPrefix(line, "+++ "))
			p = strings.TrimPrefix(p, "b/")
			p = strings.TrimPrefix(p, "a/")
			if p != "" {
				return p
			}
		}
	}
	for _, line := range lines {
		if strings.HasPrefix(line, "diff --git ") {
			parts := strings.Fields(line)
			if len(parts) >= 4 {
				return strings.TrimPrefix(parts[3], "b/")
			}
		}
		if strings.HasPrefix(line, "--- a/") {
			return strings.TrimSpace(strings.TrimPrefix(line, "--- a/"))
		}
	}
	return ""
}

func countPatchLines(lines []string) (added, deleted int) {
	for _, line := range lines {
		if line == "" ||
			strings.HasPrefix(line, "+++") ||
			strings.HasPrefix(line, "---") ||
			strings.HasPrefix(line, "diff --git ") ||
			strings.HasPrefix(line, "index ") ||
			strings.HasPrefix(line, "@@") {
			continue
		}
		switch line[0] {
		case '+':
			added++
		case '-':
			deleted++
		}
	}
	return added, deleted
}

func (w *Workbench) diffFileOpenPtr(key string, idx int, lineCount int) *bool {
	if w.diffFileOpen == nil {
		w.diffFileOpen = make(map[string]*bool)
	}
	if ptr := w.diffFileOpen[key]; ptr != nil {
		return ptr
	}
	open := idx < 5 && lineCount <= 200
	ptr := &open
	w.diffFileOpen[key] = ptr
	return ptr
}

func (w *Workbench) renderDiffTab(c *ui.Context) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	preview := w.review.branchDiff
	selectedBranch := preview != nil && preview.taskID == w.uiTaskID

	diffs := w.uiDiffs
	title := "Worktree 分支与 Diff 预览"
	if selectedBranch {
		title = preview.branch
		diffs = preview.diffs
	} else if w.uiSnap != nil && len(w.uiSnap.Workers) == 0 {
		title = "工作区改动"
	}

	var matchedMerge *protocol.MergeConflictInfo
	var targetWorker, branchName, headSHA string
	isSingleScope := (selectedBranch || len(diffs) == 1) && len(diffs) > 0 && !(selectedBranch && (preview.loading || preview.problem != ""))
	if isSingleScope {
		d := diffs[0]
		for i := range w.uiInbox.WaitingMerge {
			wm := w.uiInbox.WaitingMerge[i]
			if (wm.WorkerID != "" && wm.WorkerID == d.WorkerID) ||
				(wm.WorkerName != "" && wm.WorkerName == d.WorkerName) ||
				(wm.BranchName != "" && wm.BranchName == d.BranchName) {
				matchedMerge = &wm
				break
			}
		}
		for _, wk := range activeRoundWorkers(w.uiSnap) {
			if wk.ID == d.WorkerID || (d.WorkerID == "" && wk.Name == d.WorkerName) {
				targetWorker = wk.Name
				break
			}
		}
		branchName = d.BranchName
		if branchName == "" {
			branchName = title
		}
		headSHA = d.HeadSHA
	}

	ui.Column(c).Fill().Children(func() {
		// Compact sticky review header.
		ui.Column(c.Key("diff-sticky-hdr")).Padding(6, 10).Gap(5).FillWidth().
			BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(c, title).FontSize(11.5).FontWeight(600).SingleLine().TruncateMiddle().Grow(1)
				stats := ComputeDiffStats(diffs)
				if !stats.Empty() {
					if stats.Added > 0 || stats.Deleted == 0 {
						swarxPill(c, fmt.Sprintf("+%d", stats.Added), p.AddedColor, p.SuccessTint)
					}
					if stats.Deleted > 0 || stats.Added == 0 {
						swarxPill(c, fmt.Sprintf("-%d", stats.Deleted), p.DeletedColor, p.DangerTint)
					}
				}
			})
			ui.Row(c.Key("diff-actions")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
				if selectedBranch && swarxGhostButton(c.Key("diff-all"), p, "查看全部分支", false).Padding(2, 7).Clicked() {
					w.review.branchDiff = nil
					w.refreshOpenDiff(w.uiTaskID)
				}
				if !selectedBranch && swarxIconButton(c.Key("diff-refresh"), p, iconRefresh, 22, "刷新 Diff", false).Clicked() {
					w.refreshOpenDiff(w.uiTaskID)
				}
				if len(diffs) == 1 {
					w.renderFullDiffButton(c, p, diffs[0].Patch)
				}
				if len(w.uiInbox.WaitingMerge) > 0 {
					if swarxGhostButton(c.Key("goto-merge"), p, "前往合入操作", false).Padding(2, 7).Clicked() {
						w.openBoardTriage()
					}
				}
			})

			// Quick branch switcher pills across available diffs.
			if len(w.uiDiffs) > 1 && !(selectedBranch && preview.loading) {
				ui.Row(c.Key("diff-branch-pills")).Gap(5).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
					for i, d := range w.uiDiffs {
						diff := d
						label := diff.BranchName
						if label == "" && diff.WorkerName != "" {
							label = "@" + diff.WorkerName
						}
						if label == "" {
							continue
						}
						if diff.WorkerName != "" && diff.BranchName != "" {
							label = "@" + diff.WorkerName + " · " + diff.BranchName
						}
						active := selectedBranch && preview.branch == diff.BranchName
						btn, fg := swarxInteractiveChip(c.Key(fmt.Sprintf("pill-%d-%s", i, diff.BranchName)), p, "切换分支 Diff "+diff.BranchName, active)
						btn.Padding(2, 8).Children(func() {
							ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
								ui.Icon(c, agentIconFor(w.workerDriverByIDOrName(diff.WorkerID, diff.WorkerName))).FontSize(11).TextColor(fg)
								ui.Text(c, label).FontSize(10.5).FontWeight(500).SingleLine().TextColor(fg)
							})
						})
						if btn.Clicked() {
							w.review.branchDiff = &mergeDiffPreview{
								taskID:     w.uiTaskID,
								workerID:   diff.WorkerID,
								workerName: diff.WorkerName,
								branch:     diff.BranchName,
								diffs:      []protocol.BranchDiff{diff},
							}
							w.requestRedraw()
						}
					}
				})
			}

			if selectedBranch && preview.loading {
				ui.Row(c).Gap(6).AlignItems(ui.Center).Children(func() {
					ui.Spinner(c)
					ui.Text(c, "正在读取分支 Diff…").TextColor(t.TextMuted).FontSize(11.5)
				})
				return
			}
			if selectedBranch && preview.problem != "" {
				ui.Text(c, preview.problem).TextColor(t.Danger).FontSize(11.5).Wrap()
				return
			}
			if len(diffs) == 0 {
				return
			}
			if isSingleScope {
				w.renderBranchVerification(c, diffs[0], w.uiBoard)
			}
		})

		if selectedBranch && (preview.loading || preview.problem != "") {
			return
		}

		if len(diffs) == 0 {
			swarxEmptyState(c, p, iconGitBranch, "暂无文件改动", "当前工作区或成员分支还没有产生代码差异。", nil)
			return
		}

		w.renderDiffFileList(c, w.uiTaskID, diffs)

		// Bottom docked Merge & Reject bar.
		if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() && isSingleScope && (matchedMerge != nil || targetWorker != "") {
			ui.Column(c.Key("diff-bottom-dock")).Padding(8, 10).Gap(6).FillWidth().
				BorderWidth(1, 0, 0, 0).BorderColor(p.Hairline).
				Transition(swarxDockSlideUpTransition()).Children(func() {
				if matchedMerge != nil {
					m := *matchedMerge
					mergeKey := w.uiTaskID + "|" + m.WorkerID + "|" + m.BranchName
					merging := w.review.mergesPending[mergeKey]
					ui.Row(c.Key("diff-merge-row")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
						mergeBtn := swarxPrimaryButton(c.Key("diff-merge-once"), p, "", merging).
							Label("Diff 仅本次合入 " + m.BranchName)
						mergeBtn.Children(func() {
							ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
								ui.Icon(c, iconGitMerge).FontSize(12).TextColor(p.PrimaryBtnFg)
								ui.Text(c, "仅本次合入").FontSize(11).FontWeight(600).SingleLine().TextColor(p.PrimaryBtnFg)
								ui.Text(c, "⌘↩").Font("monospace").FontSize(10).TextColor(p.PrimaryBtnFg.Alpha(0.68)).SingleLine()
							})
						})
						if mergeBtn.Clicked() {
							w.mergeBranch(w.uiTaskID, m, false)
						}
						if !w.uiSnap.Task.AllowLeadMerge {
							allowBtn := swarxSecondaryButton(c.Key("diff-merge-allow"), p, "合入并开启持续代合入", merging).
								Label("Diff 合入并开启持续代合入 " + m.BranchName)
							if allowBtn.Clicked() {
								w.mergeBranch(w.uiTaskID, m, true)
							}
						}
					})
				}
				if targetWorker != "" {
					ui.Row(c.Key("diff-reject-row")).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
						in := ui.TextInput(c.Key("diff-reject-input"), &w.diffRejectDraft).
							Placeholder("发现问题？输入意见直接打回给 @" + targetWorker).
							Label("填写打回意见").
							Radius(7).
							Disabled(w.diffRejectPending).
							Grow(1)
						rejectDisabled := w.diffRejectPending || strings.TrimSpace(w.diffRejectDraft) == ""
						rejectBtn := ui.ButtonBase(c.Key("diff-reject-send")).
							Label("发送打回意见").
							Padding(5, 9).Radius(7).
							Disabled(rejectDisabled)
						rejBg := p.DangerTint
						rejBorder := t.Danger.Alpha(0.28)
						rejFg := t.Danger
						switch {
						case rejectDisabled:
							rejBg = p.SurfaceSubtle
							rejBorder = p.Hairline
							rejFg = t.TextMuted
						case rejectBtn.Pressed():
							rejBg = t.Danger.Alpha(0.28)
						case rejectBtn.Hovered():
							rejBg = t.Danger.Alpha(0.22)
						}
						rejBg = swarxAnimateColor(c, rejectBtn, "rej-bg", rejBg)
						rejBorder = swarxAnimateColor(c, rejectBtn, "rej-bd", rejBorder)
						rejFg = swarxAnimateColor(c, rejectBtn, "rej-fg", rejFg)
						rejectBtn.Background(rejBg).Border(1, rejBorder)
						swarxApplyPressScale(c, rejectBtn)
						rejectBtn.Children(func() {
							ui.Text(c, "打回修改").FontSize(11).FontWeight(500).SingleLine().TextColor(rejFg)
						})
						if rejectBtn.Clicked() || in.Submitted() {
							w.sendDiffRejection(w.uiTaskID, targetWorker, branchName, headSHA, w.diffRejectDraft)
						}
					})
				}
			})
		}
	})
	w.renderFullDiff(c)
}

func (w *Workbench) renderDiffFileList(c *ui.Context, scope string, diffs []protocol.BranchDiff) {
	t := c.Theme()
	p := swarxPaletteOf(c)
	// Scrollable per-file high-density unified Diff list with bottom scroll edge fade.
	ui.Box(c).Grow(1).FillWidth().Clip().Children(func() {
		ui.Scroll(c.Key("diff-scroll")).Fill().Padding(10, 12).Children(func() {
			ui.Column(c).Gap(10).FillWidth().Children(func() {
				for di, d := range diffs {
					dc := c.Key(fmt.Sprintf("diff-branch-%d-%s", di, d.BranchName))
					branchTitle := d.BranchName
					if branchTitle == "" {
						branchTitle = "工作区改动"
					}
					if d.WorkerName != "" {
						branchTitle = fmt.Sprintf("@%s · %s", d.WorkerName, branchTitle)
					}
					files := w.parsedFilesForDiff(scope, d)

					ui.Column(dc).Gap(6).FillWidth().Children(func() {
						ui.Row(dc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
							ui.Icon(dc, iconGitBranch).FontSize(11.5).TextColor(t.TextMuted)
							ui.Text(dc, branchTitle).FontSize(11).FontWeight(600)
							if d.BaseSHA != "" && d.HeadSHA != "" {
								swarxPill(dc, fmt.Sprintf("%s → %s", shortSHA(d.BaseSHA), shortSHA(d.HeadSHA)), t.TextMuted, p.SurfaceSubtle)
							}
							if len(files) > 0 {
								swarxPill(dc, fmt.Sprintf("%d 个文件", len(files)), t.TextMuted, p.SurfaceSubtle)
							}
							if len(diffs) > 1 {
								w.renderFullDiffButton(dc, p, d.Patch)
							}
						})

						revealFile := -1
						if len(files) > 1 {
							ui.Row(dc.Key("file-chips")).Gap(5).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
								for fi, f := range files {
									file := f
									chipLabel := file.Path
									if file.Markdown != "" {
										chipLabel = fmt.Sprintf("%s (+%d/-%d)", file.Path, file.Added, file.Deleted)
									}
									chip := ui.ButtonBase(dc.Key(fmt.Sprintf("chip-%d", fi))).
										Label(chipLabel).
										Padding(2, 7).Radius(5)
									chipBg := p.SurfaceSubtle
									chipBorder := p.Hairline
									if chip.Pressed() {
										chipBg = t.SurfacePressed
										chipBorder = p.BorderStrong
									} else if chip.Hovered() {
										chipBg = t.SurfaceHover
										chipBorder = p.BorderStrong
									}
									chip.Background(swarxAnimateColor(dc, chip, "chip-bg", chipBg)).
										Border(1, swarxAnimateColor(dc, chip, "chip-bd", chipBorder))
									swarxApplyPressScale(dc, chip)
									chip.Children(func() {
										ui.Text(dc, chipLabel).Font("monospace").FontSize(10.5).SingleLine().TextColor(t.Text)
									})
									if chip.Clicked() {
										revealFile = fi
									}
								}
							})
						}

						if len(files) == 0 {
							if strings.TrimSpace(d.Stat) != "" {
								markdown.View(dc.Key("stat"), fmt.Sprintf("```text\n%s\n```", strings.TrimSpace(d.Stat)), &w.mdOpts)
							} else {
								ui.Text(dc, "暂无文件改动。").FontSize(11).TextColor(t.TextMuted)
							}
							return
						}

						for fi, f := range files {
							file := f
							fc := dc.Key(fmt.Sprintf("file-%d-%s", fi, file.Path))
							card := ui.Column(fc).FillWidth().Radius(8).Background(p.CardBg).Padding(6, 8).Gap(4)
							cardBorder := p.Hairline
							if card.Hovered() {
								cardBorder = p.BorderStrong
							}
							card.Border(1, swarxAnimateColor(fc, card, "file-bd", cardBorder))
							if revealFile == fi {
								card.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollStart})
							}
							card.Children(func() {
								if file.Markdown == "" {
									ui.Text(fc, file.Path).Font("monospace").FontSize(11).FontWeight(600).Wrap()
									ui.Text(fc, "无文本差异可预览").FontSize(10.5).TextColor(t.TextMuted)
									return
								}
								fkey := fmt.Sprintf("%s|%s|%d|%s", scope, d.BranchName, fi, file.Path)
								openPtr := w.diffFileOpenPtr(fkey, fi, file.LineCount)
								if revealFile == fi {
									*openPtr = true
								}
								label := fmt.Sprintf("%s  (+%d / -%d · %d 行)", file.Path, file.Added, file.Deleted, file.LineCount)
								ui.Collapsible(fc.Key("col"), label, openPtr, func() {
									ui.Column(fc.Key("diff-body")).Gap(4).FillWidth().Children(func() {
										ui.Row(fc.Key("file-bar")).AlignItems(ui.Center).FillWidth().Children(func() {
											ui.Text(fc, file.Path).Font("monospace").FontSize(10.5).TextColor(t.TextMuted).SingleLine().TruncateMiddle().Grow(1)
											if swarxGhostButton(fc.Key("copy-file"), p, "Copy", false).Padding(1, 6).Clicked() {
												w.copyText(file.RawPatch, "文件 Diff")
											}
										})
										renderUnifiedDiffLines(fc.Key("lines"), p, t, file.Lines)
									})
								})
							})
						}
					})
				}
			})
		})
		ui.Box(c).Absolute().Bottom(0).Left(0).Right(0).Height(12).PassThrough().
			Material(glass.ScrollEdge{Bottom: true, Background: p.InspectorBg})
	})
}

func renderUnifiedDiffLines(c *ui.Context, p swarxPalette, t *ui.Theme, lines []diffRenderLine) {
	codeBg := t.Background
	if c != nil && c.Vibrancy() && !c.Preferences().ReduceTransparency {
		if p.Dark {
			codeBg = ui.RGBA(10, 12, 16, 0.55)
		} else {
			codeBg = ui.RGBA(255, 255, 255, 0.72)
		}
	}
	ui.Column(c).FillWidth().Radius(6).Background(codeBg).Border(1, p.Hairline).Clip().Children(func() {
		for idx, ln := range lines {
			lc := c.Key(fmt.Sprintf("l-%d", idx))
			row := ui.Row(lc).FillWidth().Padding(1, 6).Gap(6).AlignItems(ui.Start)
			fg := t.Text
			switch ln.Kind {
			case diffLineHunk:
				row.Background(p.SurfaceSubtle)
				fg = p.GraphActive
			case diffLineAdded:
				row.Background(p.DiffAddedBg).BorderWidth(0, 0, 0, 2).BorderColor(p.AddedColor)
				fg = p.AddedColor
			case diffLineDeleted:
				row.Background(p.DiffDeletedBg).BorderWidth(0, 0, 0, 2).BorderColor(p.DeletedColor)
				fg = p.DeletedColor
			case diffLineMeta:
				fg = t.TextMuted
			}
			row.Children(func() {
				if ln.Kind == diffLineHunk || ln.Kind == diffLineMeta {
					ui.Text(lc.Key("txt"), ln.Content).Font("monospace").FontSize(10.5).TextColor(fg).Wrap().Selectable().Grow(1)
					return
				}
				ui.Text(lc.Key("old"), ln.OldNum).Font("monospace").FontSize(10).TextColor(t.TextMuted.Alpha(0.75)).Width(26).SingleLine().Shrink(0)
				ui.Text(lc.Key("new"), ln.NewNum).Font("monospace").FontSize(10).TextColor(t.TextMuted.Alpha(0.75)).Width(26).SingleLine().Shrink(0)
				ui.Text(lc.Key("code"), ln.Content).Font("monospace").FontSize(11).TextColor(fg).Wrap().Selectable().Grow(1)
			})
		}
	})
}

func (w *Workbench) renderFullDiffButton(c *ui.Context, p swarxPalette, patch string) {
	if strings.TrimSpace(patch) != "" && swarxGhostButton(c.Key("show-full"), p, "查看完整 Diff", false).Padding(2, 7).Clicked() {
		w.diffRawPatch = patch
	}
}

func (w *Workbench) renderFullDiff(c *ui.Context) {
	if w.diffRawPatch == "" {
		return
	}
	p := swarxPaletteOf(c)
	open := true
	swarxGlassModal(c, "full-diff", p, &open, 840, func() {
		ui.Column(c.Key("full-diff-body")).FillWidth().MaxHeight(640).Children(func() {
			swarxHeaderBar(c, p, func() {
				ui.Text(c, "完整 Diff").FontSize(12.5).FontWeight(600).Grow(1)
				if swarxGhostButton(c.Key("copy-full"), p, "复制完整 Diff", false).Clicked() {
					c.WriteClipboard(w.diffRawPatch)
					w.setNotice("已复制完整 Diff")
				}
				if swarxIconButton(c.Key("close-full"), p, iconClose, 22, "关闭", false).Clicked() {
					open = false
				}
			})
			ui.Scroll(c.Key("full-diff-scroll")).Grow(1).FillWidth().Padding(10, 14).Children(func() {
				markdown.View(c.Key("full-diff-patch"), diffMarkdown(strings.TrimRight(w.diffRawPatch, "\n")), &w.mdOpts)
			})
		})
	})
	if !open {
		w.diffRawPatch = ""
		w.requestRedraw()
	}
}
