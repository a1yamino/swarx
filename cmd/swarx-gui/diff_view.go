package main

import (
	"fmt"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/a1yamino/swarx/internal/protocol"
)

type parsedFileDiff struct {
	Path      string
	Added     int
	Deleted   int
	LineCount int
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

	lines := strings.Split(patch, "\n")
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

	ui.Column(c).Fill().Children(func() {
		// Sticky Diff review header outside Scroll so merge / reject / branch switchers stay reachable.
		ui.Column(c.Key("diff-sticky-hdr")).Padding(8, 12).Gap(6).FillWidth().
			BorderWidth(0, 0, 1, 0).BorderColor(p.Hairline).Children(func() {
			ui.Row(c).Gap(6).AlignItems(ui.Center).FillWidth().Children(func() {
				ui.Text(c, title).FontSize(13).FontWeight(600).SingleLine().TruncateMiddle().Grow(1)
				stats := ComputeDiffStats(diffs)
				if !stats.Empty() {
					if stats.Added > 0 || stats.Deleted == 0 {
						swarxPill(c, fmt.Sprintf("+%d", stats.Added), p.AddedColor, p.SuccessTint)
					}
					if stats.Deleted > 0 || stats.Added == 0 {
						swarxPill(c, fmt.Sprintf("-%d", stats.Deleted), p.DeletedColor, p.DangerTint)
					}
				}
				if selectedBranch && swarxGhostButton(c.Key("diff-all"), p, "查看全部分支", false).Padding(3, 8).Clicked() {
					w.review.branchDiff = nil
					w.refreshOpenDiff(w.uiTaskID)
				}
				if !selectedBranch && swarxIconButton(c.Key("diff-refresh"), p, iconRefresh, 26, "刷新 Diff", false).Clicked() {
					w.refreshOpenDiff(w.uiTaskID)
				}
				if len(diffs) == 1 {
					w.renderFullDiffButton(c, p, diffs[0].Patch)
				}
				if len(w.uiInbox.WaitingMerge) > 0 {
					if swarxGhostButton(c.Key("goto-merge"), p, "前往合入操作", false).Padding(3, 8).Clicked() {
						w.openBoardTriage()
					}
				}
			})

			// Quick branch switcher pills across available diffs.
			if len(w.uiDiffs) > 1 && !(selectedBranch && preview.loading) {
				ui.Row(c.Key("diff-branch-pills")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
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
						btn := ui.ButtonBase(c.Key(fmt.Sprintf("pill-%d-%s", i, diff.BranchName))).
							Label("切换分支 Diff "+diff.BranchName).Padding(3, 9).Radius(999)
						bg := p.SurfaceSubtle
						fg := t.TextMuted
						border := p.Hairline
						switch {
						case active:
							bg = p.SelectionBg
							fg = t.Accent
							border = t.Accent
						case btn.Pressed():
							bg = t.SurfacePressed
							fg = t.Text
						case btn.Hovered():
							bg = t.SurfaceHover
							fg = t.Text
						}
						btn.Background(bg).Border(1, border).TextColor(fg)
						btn.Children(func() {
							ui.Row(c).Gap(4).AlignItems(ui.Center).Children(func() {
								ui.Icon(c, iconGitBranch).FontSize(11).TextColor(fg)
								ui.Text(c, label).FontSize(11).FontWeight(500).SingleLine().TextColor(fg)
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
					ui.Text(c, "正在读取分支 Diff…").TextColor(t.TextMuted).FontSize(12)
				})
				return
			}
			if selectedBranch && preview.problem != "" {
				ui.Text(c, preview.problem).TextColor(t.Danger).FontSize(12).Wrap()
				return
			}
			if len(diffs) == 0 {
				return
			}

			isSingleScope := selectedBranch || len(diffs) == 1
			if isSingleScope {
				d := diffs[0]
				w.renderBranchVerification(c, d, w.uiBoard)

				var matchedMerge *protocol.MergeConflictInfo
				for i := range w.uiInbox.WaitingMerge {
					wm := w.uiInbox.WaitingMerge[i]
					if (wm.WorkerID != "" && wm.WorkerID == d.WorkerID) ||
						(wm.WorkerName != "" && wm.WorkerName == d.WorkerName) ||
						(wm.BranchName != "" && wm.BranchName == d.BranchName) {
						matchedMerge = &wm
						break
					}
				}

				targetWorker := d.WorkerName
				if targetWorker == "" && d.WorkerID != "" {
					targetWorker = w.workerNameByID(d.WorkerID)
				}
				branchName := d.BranchName
				if branchName == "" {
					branchName = title
				}

				if w.uiSnap != nil && !w.uiSnap.Task.Status.Terminal() && (matchedMerge != nil || targetWorker != "") {
					ui.Column(c.Key("diff-inline-actions")).Padding(8, 10).Radius(8).Background(p.SurfaceSubtle).Gap(6).FillWidth().Children(func() {
						if matchedMerge != nil {
							m := *matchedMerge
							mergeKey := w.uiTaskID + "|" + m.WorkerID + "|" + m.BranchName
							merging := w.review.mergesPending[mergeKey]
							ui.Row(c.Key("diff-merge-row")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
								if ui.PrimaryButton(c.Key("diff-merge-once"), "仅本次合入").Label("Diff 仅本次合入 "+m.BranchName).Padding(4, 10).FontSize(11).Disabled(merging).Clicked() {
									w.mergeBranch(w.uiTaskID, m, false)
								}
								if !w.uiSnap.Task.AllowLeadMerge {
									allowBtn := ui.ButtonBase(c.Key("diff-merge-allow")).
										Label("Diff 合入并开启持续代合入 "+m.BranchName).
										Padding(4, 10).Radius(6).
										Background(p.CardBg).Border(1, p.Hairline).
										Disabled(merging)
									fg := t.Text
									if allowBtn.Hovered() && !merging {
										allowBtn.Background(t.SurfaceHover)
									}
									allowBtn.Children(func() {
										ui.Text(c, "合入并开启持续代合入").FontSize(11).FontWeight(500).SingleLine().TextColor(fg)
									})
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
									Disabled(w.diffRejectPending).
									Grow(1)
								rejectDisabled := w.diffRejectPending || strings.TrimSpace(w.diffRejectDraft) == ""
								rejectBtn := ui.ButtonBase(c.Key("diff-reject-send")).
									Label("发送打回意见").
									Padding(5, 10).Radius(6).
									Disabled(rejectDisabled)
								if rejectDisabled {
									rejectBtn.Background(p.CardBg).Border(1, p.Hairline)
									rejectBtn.Children(func() {
										ui.Text(c, "打回修改").FontSize(11).FontWeight(500).SingleLine().TextColor(t.TextMuted)
									})
								} else {
									bg := p.DangerTint
									if rejectBtn.Hovered() {
										bg = t.Danger.Alpha(0.20)
									}
									rejectBtn.Background(bg).Border(1, t.Danger.Alpha(0.25))
									rejectBtn.Children(func() {
										ui.Text(c, "打回修改").FontSize(11).FontWeight(500).SingleLine().TextColor(t.Danger)
									})
								}
								if rejectBtn.Clicked() || in.Submitted() {
									w.sendDiffRejection(w.uiTaskID, targetWorker, branchName, d.HeadSHA, w.diffRejectDraft)
								}
							})
						}
					})
				}
			}
		})

		if selectedBranch && (preview.loading || preview.problem != "") {
			return
		}

		// Scrollable per-file collapsible Diff list.
		if len(diffs) == 0 {
			swarxEmptyState(c, p, iconGitBranch, "暂无文件改动", "当前工作区或成员分支还没有产生代码差异。", nil)
			return
		}

		ui.Scroll(c.Key("diff-scroll")).Grow(1).FillWidth().Padding(12).Children(func() {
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
					files := w.parsedFilesForDiff(w.uiTaskID, d)

					ui.Column(dc).Gap(8).FillWidth().Children(func() {
						ui.Row(dc.Key("hdr")).Gap(6).Wrap().AlignItems(ui.Center).Children(func() {
							ui.Icon(dc, iconGitBranch).FontSize(12).TextColor(t.TextMuted)
							ui.Text(dc, branchTitle).FontSize(12).FontWeight(600)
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
							ui.Row(dc.Key("file-chips")).Gap(6).Wrap().AlignItems(ui.Center).FillWidth().Children(func() {
								for fi, f := range files {
									file := f
									chipLabel := file.Path
									if file.Markdown != "" {
										chipLabel = fmt.Sprintf("%s (+%d/-%d)", file.Path, file.Added, file.Deleted)
									}
									chip := ui.ButtonBase(dc.Key(fmt.Sprintf("chip-%d", fi))).
										Label(chipLabel).
										Padding(3, 8).Radius(6).
										Background(p.SurfaceSubtle).Border(1, p.Hairline)
									if chip.Hovered() {
										chip.Background(t.SurfaceHover)
									}
									chip.Children(func() {
										ui.Text(dc, chipLabel).FontSize(11).SingleLine().TextColor(t.Text)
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
							card := swarxCard(fc, p).Padding(8, 10).Gap(4)
							if revealFile == fi {
								card.ScrollIntoView(ui.ScrollIntoViewOptions{Block: ui.ScrollStart})
							}
							card.Children(func() {
								if file.Markdown == "" {
									ui.Text(fc, file.Path).FontSize(12).FontWeight(600).Wrap()
									ui.Text(fc, "无文本差异可预览").FontSize(11).TextColor(t.TextMuted)
									return
								}
								fkey := fmt.Sprintf("%s|%s|%d|%s", w.uiTaskID, d.BranchName, fi, file.Path)
								openPtr := w.diffFileOpenPtr(fkey, fi, file.LineCount)
								if revealFile == fi {
									*openPtr = true
								}
								label := fmt.Sprintf("%s  (+%d / -%d · %d 行)", file.Path, file.Added, file.Deleted, file.LineCount)
								ui.Collapsible(fc.Key("col"), label, openPtr, func() {
									markdown.View(fc.Key("md"), file.Markdown, &w.mdOpts)
								})
							})
						}
					})
				}
			})
		})
	})
	w.renderFullDiff(c)
}

func (w *Workbench) renderFullDiffButton(c *ui.Context, p swarxPalette, patch string) {
	if strings.TrimSpace(patch) != "" && swarxGhostButton(c.Key("show-full"), p, "查看完整 Diff", false).Padding(3, 8).Clicked() {
		w.diffRawPatch = patch
	}
}

func (w *Workbench) renderFullDiff(c *ui.Context) {
	if w.diffRawPatch == "" {
		return
	}
	p := swarxPaletteOf(c)
	open := true
	ui.Modal(c.Key("full-diff"), &open, func() {
		ui.Column(c.Key("full-diff-body")).Width(860).MaxHeight(640).Children(func() {
			swarxHeaderBar(c, p, func() {
				ui.Text(c, "完整 Diff").FontSize(14).FontWeight(600).Grow(1)
				if swarxGhostButton(c.Key("copy-full"), p, "复制完整 Diff", false).Clicked() {
					c.WriteClipboard(w.diffRawPatch)
					w.setNotice("已复制完整 Diff")
				}
				if swarxIconButton(c.Key("close-full"), p, iconClose, 28, "关闭", false).Clicked() {
					open = false
				}
			})
			ui.Scroll(c.Key("full-diff-scroll")).Grow(1).FillWidth().Padding(12).Children(func() {
				markdown.View(c.Key("full-diff-patch"), diffMarkdown(strings.TrimRight(w.diffRawPatch, "\n")), &w.mdOpts)
			})
		})
	})
	if !open {
		w.diffRawPatch = ""
		w.requestRedraw()
	}
}
