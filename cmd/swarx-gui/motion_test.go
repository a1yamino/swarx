package main

import (
	"context"
	"image/color"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func openWorkbenchMotionTester(t *testing.T, opts ...ui.TesterOptions) (*Workbench, *ui.Tester) {
	t.Helper()
	wb := loadWorkbenchFixture(t, startTestDaemonServer(t), "", "")
	var tt *ui.Tester
	if len(opts) > 0 {
		tt = ui.NewTesterWith(wb.View, 1380, 820, opts[0])
	} else {
		tt = ui.NewTester(wb.View, 1380, 820)
	}
	waitUI(t, tt, "workbench loaded", func() bool { return wb.uiTaskID == "task_csv" && tt.HasText("Board") })
	return wb, tt
}

func assertAnimatesAndSettles(t *testing.T, tt *ui.Tester, desc string, midMs, settleMs time.Duration) {
	t.Helper()
	tt.Advance(midMs)
	if !tt.FramePending() {
		t.Fatalf("expected active animation frames for %s at %v", desc, midMs)
	}
	tt.Advance(settleMs)
	if tt.FramePending() {
		t.Fatalf("expected animation for %s to settle after %v", desc, settleMs)
	}
}

func countRectPixels(tt *ui.Tester, r ui.Rect, inset int, match func(color.RGBA) bool) int {
	img := tt.Image()
	n := 0
	for y := int(r.Y) + inset; y < int(r.Y+r.H)-inset; y++ {
		for x := int(r.X) + inset; x < int(r.X+r.W)-inset; x++ {
			if match(img.RGBAAt(x, y)) {
				n++
			}
		}
	}
	return n
}

func assertScrimUniform(t *testing.T, tt *ui.Tester, x1, y1, x2, y2 int, label string) {
	t.Helper()
	img := tt.Image()
	c1, c2 := img.RGBAAt(x1, y1), img.RGBAAt(x2, y2)
	if diff := int(c1.R) - int(c2.R); diff > 2 || diff < -2 {
		t.Fatalf("%s backdrop shrank during exit: (%d,%d)=%v vs (%d,%d)=%v", label, x1, y1, c1, x2, y2, c2)
	}
}

func TestSwarxGlassModalLifecycleBackdropAndStacking(t *testing.T) {
	open := false
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Fill().Background(ui.Hex("#FFFFFF")).Children(func() {
			if swarxPrimaryButton(c.Key("open-btn"), p, "打开弹窗").Clicked() {
				open = true
			}
		})
		if open {
			swarxGlassModal(c, "test-modal", p, &open, 360, func() {
				ui.Column(c).Padding(16).Gap(8).Children(func() {
					ui.Text(c, "测试玻璃弹窗")
					if swarxSecondaryButton(c.Key("close-btn"), p, "关闭").Clicked() {
						open = false
					}
				})
			})
		}
	}

	tt := ui.NewTester(view, 800, 600)
	if tt.HasText("测试玻璃弹窗") {
		t.Fatal("modal should start closed")
	}
	clickUI(t, tt, "打开弹窗")
	if !open || !tt.HasText("测试玻璃弹窗") {
		t.Fatal("modal should open immediately after click")
	}
	assertAnimatesAndSettles(t, tt, "modal enter", 30*time.Millisecond, 900*time.Millisecond)

	// Escape closes cleanly, scrim covers full window without shrinking, and mid-exit reopen works.
	tt.Key(0, ui.KeyEscape)
	if open || tt.HasText("测试玻璃弹窗") {
		t.Fatal("Escape should close modal immediately")
	}
	tt.Advance(50 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected active exit transition frames at 50ms")
	}
	assertScrimUniform(t, tt, 797, 597, 740, 540, "modal")
	clickUI(t, tt, "打开弹窗")
	if !open || !tt.HasText("测试玻璃弹窗") {
		t.Fatal("modal should reopen cleanly mid-exit")
	}
	tt.Advance(900 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected reopened modal spring to settle")
	}
	tt.Key(0, ui.KeyEscape)
	assertAnimatesAndSettles(t, tt, "modal exit", 30*time.Millisecond, 500*time.Millisecond)

	// ReduceMotion open/close settles quickly.
	open = false
	ttReduced := ui.NewTesterWith(view, 800, 600, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
	testutil.NoError(t, ttReduced.Click("打开弹窗"))
	if !open || !ttReduced.HasText("测试玻璃弹窗") {
		t.Fatal("modal should open under ReduceMotion")
	}
	ttReduced.Advance(300 * time.Millisecond)
	if ttReduced.FramePending() {
		t.Fatal("expected ReduceMotion modal enter fade to settle")
	}
	testutil.NoError(t, ttReduced.Click("关闭"))
	if open || ttReduced.HasText("测试玻璃弹窗") {
		t.Fatal("modal should close under ReduceMotion")
	}

	// Stacked modals have distinct scrim keys and independent exit.
	openBase, openTop := true, true
	stackView := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Box(c).Fill().Background(ui.Hex("#FFFFFF"))
		if openBase {
			swarxGlassModal(c, "base-modal", p, &openBase, 420, func() { ui.Text(c, "底层弹窗内容") })
		}
		if openTop {
			swarxGlassModal(c, "top-modal", p, &openTop, 320, func() {
				ui.Column(c).Padding(16).Children(func() {
					ui.Text(c, "顶层弹窗内容")
					if swarxSecondaryButton(c.Key("close-top"), p, "关闭顶层").Clicked() {
						openTop = false
					}
				})
			})
		}
	}
	ttStack := ui.NewTester(stackView, 800, 600)
	if !ttStack.HasText("底层弹窗内容") || !ttStack.HasText("顶层弹窗内容") {
		t.Fatal("expected both stacked glass modals to render")
	}
	ttStack.Advance(600 * time.Millisecond)
	clickUI(t, ttStack, "关闭顶层")
	if openTop || !openBase || !ttStack.HasText("底层弹窗内容") {
		t.Fatalf("expected only top modal to close: openTop=%v openBase=%v", openTop, openBase)
	}
	ttStack.Advance(500 * time.Millisecond)
	if ttStack.FramePending() || ttStack.Image().RGBAAt(4, 4).R >= 250 {
		t.Fatalf("bottom modal scrim disappeared or failed to settle")
	}
}

func TestSwarxGlassAlertDialogControlsAndMotion(t *testing.T) {
	open, lastChosen := false, -99
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Fill().Background(ui.Hex("#FFFFFF")).Children(func() {
			if swarxPrimaryButton(c.Key("open-alert"), p, "打开警告框").Clicked() {
				open = true
			}
		})
		if open {
			lastChosen = swarxGlassAlertDialog(c, "test-alert", p, &open, "确认删除？", "此操作不可恢复。", "取消", "确认删除", true)
		}
	}

	tt := ui.NewTester(view, 800, 600)
	clickUI(t, tt, "打开警告框")
	assertAnimatesAndSettles(t, tt, "alert enter", 30*time.Millisecond, 900*time.Millisecond)
	// Outside click must not dismiss destructive alert dialog.
	tt.ClickAt(12, 12)
	if !open || lastChosen != -1 {
		t.Fatalf("outside click dismissed alert: open=%v chosen=%d", open, lastChosen)
	}
	clickUI(t, tt, "取消")
	if open || lastChosen != 0 {
		t.Fatalf("cancel: open=%v chosen=%d", open, lastChosen)
	}
	open, lastChosen = true, -99
	tt.Frame()
	clickUI(t, tt, "确认删除")
	if open || lastChosen != 1 {
		t.Fatalf("confirm: open=%v chosen=%d", open, lastChosen)
	}
	open, lastChosen = true, -99
	tt.Frame()
	tt.Advance(400 * time.Millisecond)
	tt.Key(0, ui.KeyEscape)
	if open || lastChosen != ui.AlertDismissed {
		t.Fatalf("Escape: open=%v chosen=%d", open, lastChosen)
	}
	tt.Advance(50 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected alert exit animation at 50ms")
	}
	assertScrimUniform(t, tt, 797, 597, 740, 540, "alert")
	tt.Advance(500 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected alert exit animation to settle")
	}
}

func TestSwarxSegmentedPopoverAccordionAndDisabledButtons(t *testing.T) {
	// 1. Segmented gliding indicator + mid-flight reversal + active text legibility in Light & Dark.
	type segMatch struct{}
	selected := 0
	segView := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Padding(20).Fill().Background(c.Theme().Background).Children(func() {
			swarxSegmented(c.Key("seg"), p, &selected, segMatch{}, "手动把关", "委托负责人", "持续同意").FillEqually().Label("审批模式")
		})
	}
	ttSeg := ui.NewTester(segView, 500, 120)
	r, ok := ttSeg.Find("手动把关")
	if !ok {
		t.Fatal("missing active segment")
	}
	if n := countRectPixels(ttSeg, r, 4, func(px color.RGBA) bool { return px.R > 160 && px.G > 160 && px.B > 160 }); n < 20 {
		t.Fatalf("light active segment occluded: %d bright pixels", n)
	}
	ttSeg.SetDark(true)
	ttSeg.Frame()
	if n := countRectPixels(ttSeg, r, 4, func(px color.RGBA) bool { return px.R < 90 && px.G < 90 && px.B < 90 }); n < 20 {
		t.Fatalf("dark active segment occluded: %d dark pixels", n)
	}
	clickUI(t, ttSeg, "持续同意")
	ttSeg.Advance(40 * time.Millisecond)
	if selected != 2 || !ttSeg.FramePending() {
		t.Fatalf("expected active glide to 2, selected=%d pending=%v", selected, ttSeg.FramePending())
	}
	clickUI(t, ttSeg, "手动把关")
	if selected != 0 {
		t.Fatalf("reversal selected=%d, want 0", selected)
	}
	assertAnimatesAndSettles(t, ttSeg, "segmented reversal", 40*time.Millisecond, 900*time.Millisecond)

	// 2. Popover open/close motion.
	popOpen := false
	ttPop := ui.NewTester(func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Padding(20).Fill().Children(func() {
			anchor := swarxSecondaryButton(c.Key("pop-anchor"), p, "打开浮层")
			if anchor.Clicked() {
				popOpen = !popOpen
			}
			swarxGlassPopover(c.Key("test-popover"), p, anchor, &popOpen, func() { ui.Text(c, "浮层内容") })
		})
	}, 600, 400)
	clickUI(t, ttPop, "打开浮层")
	if !popOpen || !ttPop.HasText("浮层内容") {
		t.Fatal("popover should open")
	}
	assertAnimatesAndSettles(t, ttPop, "popover enter", 30*time.Millisecond, 800*time.Millisecond)
	ttPop.Key(0, ui.KeyEscape)
	if popOpen || ttPop.HasText("浮层内容") {
		t.Fatal("popover should close on Escape")
	}
	assertAnimatesAndSettles(t, ttPop, "popover exit", 30*time.Millisecond, 400*time.Millisecond)

	// 3. Accordion enter/exit + immediate frame-0 clickability.
	accOpen, clickedInner := false, false
	ttAcc := ui.NewTester(func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Padding(16).Fill().Children(func() {
			if swarxSecondaryButton(c.Key("acc-toggle"), p, "切换折叠").Clicked() {
				accOpen = !accOpen
			}
			if accOpen {
				ui.Column(c.Key("acc-body")).FillWidth().Transition(swarxAccordionTransition()).Children(func() {
					if swarxPrimaryButton(c.Key("acc-inner"), p, "立即操作").Clicked() {
						clickedInner = true
					}
				})
			}
		})
	}, 400, 300)
	clickUI(t, ttAcc, "切换折叠")
	clickUI(t, ttAcc, "立即操作")
	if !clickedInner {
		t.Fatal("inner button should click immediately on expand")
	}
	assertAnimatesAndSettles(t, ttAcc, "accordion enter", 30*time.Millisecond, 900*time.Millisecond)
	clickUI(t, ttAcc, "切换折叠")
	assertAnimatesAndSettles(t, ttAcc, "accordion exit", 30*time.Millisecond, 500*time.Millisecond)

	// 4. Disabled buttons do not trigger hover/press animations.
	ttDis := ui.NewTester(func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Row(c).Padding(20).Gap(10).Background(ui.Hex("#FFFFFF")).Children(func() {
			swarxPrimaryButton(c.Key("dis-prim"), p, "禁用主按钮", true)
			swarxDangerButton(c.Key("dis-dang"), p, "禁用危险按钮", true)
			swarxSecondaryButton(c.Key("dis-sec"), p, "禁用次按钮", true)
		})
	}, 500, 120)
	ttDis.Advance(500 * time.Millisecond)
	dr, ok := ttDis.Find("禁用主按钮")
	if !ok {
		t.Fatal("missing disabled button")
	}
	cx, cy := dr.X+dr.W/2, dr.Y+dr.H/2
	ttDis.Move(cx, cy)
	ttDis.Advance(30 * time.Millisecond)
	if ttDis.FramePending() {
		t.Fatal("hovering disabled button triggered frames")
	}
	ttDis.ClickAt(cx, cy)
	ttDis.Advance(30 * time.Millisecond)
	if ttDis.FramePending() {
		t.Fatal("pressing disabled button triggered frames")
	}
}

func TestSwarxTabLEDPulsePaintOnlyAndReduceMotion(t *testing.T) {
	status, builds := protocol.AgentTabWorking, 0
	view := func(c *ui.Context) {
		builds++
		p := applySwarxTheme(c)
		ui.Row(c).Padding(10).Children(func() { swarxTabLED(c.Key("led"), p, status, false) })
	}
	tt := ui.NewTester(view, 120, 40)
	initialBuilds := builds
	for range 10 {
		tt.Advance(50 * time.Millisecond)
	}
	if !tt.FramePending() || builds != initialBuilds {
		t.Fatalf("expected paint-only pulse: pending=%v extraBuilds=%d", tt.FramePending(), builds-initialBuilds)
	}
	status = protocol.AgentTabIdle
	tt.Frame()
	tt.Advance(500 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("idle LED should settle")
	}
	status = protocol.AgentTabWorking
	ttReduced := ui.NewTesterWith(view, 120, 40, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
	ttReduced.Advance(300 * time.Millisecond)
	if ttReduced.FramePending() {
		t.Fatal("working LED must not pulse under ReduceMotion")
	}
}

func TestWorkbenchMotionTabsGraphPaletteAndRail(t *testing.T) {
	wb, tt := openWorkbenchMotionTester(t)
	tt.Advance(600 * time.Millisecond)

	// 1. Directional tab switch (Board -> Graph -> Board), zoom spring, active icon visibility & native menu.
	clickUI(t, tt, "Graph")
	if wb.sideTab != sideTabGraph || wb.sideTabDir != 1 {
		t.Fatalf("sideTab=%d dir=%v, want Graph/+1", wb.sideTab, wb.sideTabDir)
	}
	tt.Advance(16 * time.Millisecond)
	midFwd, ok1 := tt.Find("全部成员")
	tt.Advance(500 * time.Millisecond)
	restFwd, ok2 := tt.Find("全部成员")
	if !ok1 || !ok2 || midFwd.X <= restFwd.X+0.5 {
		t.Fatalf("forward switch did not enter from right: ok=%v,%v mid=%.2f rest=%.2f", ok1, ok2, midFwd.X, restFwd.X)
	}
	clickUI(t, tt, "缩小拓扑")
	tt.Advance(40 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected smooth zoom spring animation")
	}
	tt.Advance(900 * time.Millisecond)

	// Graph node hover lifts under normal motion, stays still under ReduceMotion.
	restNode, ok := tt.Find("拓扑节点 @lead")
	if !ok {
		t.Fatal("missing graph node @lead")
	}
	tt.Move(restNode.X+restNode.W/2, restNode.Y+restNode.H/2)
	tt.Advance(180 * time.Millisecond)
	liftedNode, _ := tt.Find("拓扑节点 @lead")
	if liftedNode.Y >= restNode.Y-0.2 {
		t.Fatalf("expected graph node hover lift: restY=%.2f liftedY=%.2f", restNode.Y, liftedNode.Y)
	}

	clickUI(t, tt, "Board")
	if wb.sideTab != sideTabBoard || wb.sideTabDir != -1 {
		t.Fatalf("sideTab=%d dir=%v, want Board/-1", wb.sideTab, wb.sideTabDir)
	}
	tt.Advance(16 * time.Millisecond)
	midBack, ok3 := tt.Find("填写消息板指令")
	tt.Advance(500 * time.Millisecond)
	restBack, ok4 := tt.Find("填写消息板指令")
	if !ok3 || !ok4 || midBack.X >= restBack.X-0.5 {
		t.Fatalf("backward switch did not enter from left: mid=%.2f rest=%.2f", midBack.X, restBack.X)
	}
	if boardRect, ok := tt.Find("Board"); !ok || countRectPixels(tt, boardRect, 2, func(px color.RGBA) bool { return px.R > 160 && px.G > 160 && px.B > 160 }) < 10 {
		t.Fatalf("active inspector tab icon 'Board' occluded")
	}

	// Native View menu opens graph.
	opened := false
	for _, section := range buildAppMenu(wb, func() { opened = true }, func() {}).Items() {
		for _, item := range section.Submenu {
			if item.Label == "查看协作拓扑图" {
				if item.Accelerator != "CmdOrCtrl+Shift+G" {
					t.Fatalf("accelerator=%q", item.Accelerator)
				}
				item.Click(item, nil)
				tt.Frame()
				if !opened || wb.sideTab != sideTabGraph || !tt.HasText("全部成员") {
					t.Fatal("native graph menu did not open graph")
				}
			}
		}
	}
	if !opened {
		t.Fatal("native View menu lacks graph action")
	}

	// 2. Rail selection accent visible + glides on row switch.
	var activeTitle, otherTitle string
	for _, vm := range wb.uiRailTasks {
		if vm.isSelected(wb) {
			activeTitle = vm.displayTitle()
		} else if otherTitle == "" {
			otherTitle = vm.displayTitle()
		}
	}
	rowRect, ok := tt.Find(activeTitle)
	if !ok {
		t.Fatalf("missing active rail row %q", activeTitle)
	}
	accentStrip := ui.Rect{X: rowRect.X + 1, Y: rowRect.Y + 5, W: 6, H: rowRect.H - 10}
	if n := countRectPixels(tt, accentStrip, 0, func(px color.RGBA) bool { return int(px.B)-int(px.R) > 80 }); n < 10 {
		t.Fatalf("selected rail Accent bar not visible: %d pixels", n)
	}
	testutil.NoError(t, tt.Click(otherTitle))
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected gliding rail selection animation")
	}

	// 3. Command palette selected text visibility + scrolling through 24 history entries.
	wb.nativeHistLoaded, wb.nativeHistAt = true, time.Now()
	wb.nativeHistory = make([]nativeSessionEntry, 0, 24)
	for i := range 24 {
		wb.nativeHistory = append(wb.nativeHistory, nativeSessionEntry{
			Source: "codex", SessionID: "sess-" + string(rune('a'+i)), WorkspacePath: "/tmp/proj",
			Title: "历史会话条目 " + string(rune('A'+i)), UpdatedAt: time.Now().Add(-time.Duration(i) * time.Minute),
		})
	}
	tt.Key(ui.Cmd, ui.KeyK)
	waitUI(t, tt, "palette open", func() bool { return tt.HasText("快速跳转与命令") && tt.HasText("项") })
	tt.Advance(500 * time.Millisecond)
	entries := wb.buildCommandPaletteEntries("")
	firstRect, ok := tt.Find("执行 " + entries[0].title)
	if !ok || countRectPixels(tt, firstRect, 3, func(px color.RGBA) bool { return px.R < 150 || px.G < 160 }) < 30 {
		t.Fatalf("selected command palette row occluded")
	}
	for range 18 {
		tt.Key(0, ui.KeyDown)
		tt.Advance(20 * time.Millisecond)
	}
	if wb.cmdPalette.selected != 18 {
		t.Fatalf("selected=%d, want 18", wb.cmdPalette.selected)
	}
	tt.Key(0, ui.KeyUp)
	if wb.cmdPalette.selected != 17 {
		t.Fatalf("selected=%d, want 17", wb.cmdPalette.selected)
	}
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "palette closed", func() bool { return !wb.cmdPalette.open })
}

func TestSwarxInspectorPanelSlideCloseAndReduceMotion(t *testing.T) {
	wb, tt := openWorkbenchMotionTester(t)
	wb.focusedWorkerID = wb.uiSnap.Workers[0].ID
	tt.Frame()
	tt.Advance(900 * time.Millisecond)
	beforeBack, ok := tt.Find("回到主终端")
	if !ok {
		t.Fatal("missing worker console")
	}

	// Collapsing animates out without reparenting worker console; reopening slides in from right.
	clickUI(t, tt, "协作")
	if wb.shouldShowInspector() || tt.HasText("Board") {
		t.Fatal("inspector should collapse immediately")
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected inspector close exit frames")
	}
	if afterBack, ok := tt.Find("回到主终端"); !ok || afterBack.X-beforeBack.X > 0.5 || afterBack.X-beforeBack.X < -0.5 {
		t.Fatalf("collapsing inspector shifted worker console: before=%.2f after=%.2f", beforeBack.X, afterBack.X)
	}
	tt.Advance(400 * time.Millisecond)

	clickUI(t, tt, "协作")
	tt.Advance(24 * time.Millisecond)
	midRect, ok1 := tt.Find("Board")
	if !ok1 || !tt.FramePending() {
		t.Fatal("expected inspector slide-in spring at 24ms")
	}
	tt.Advance(900 * time.Millisecond)
	restRect, ok2 := tt.Find("Board")
	if !ok2 || midRect.X <= restRect.X+0.5 {
		t.Fatalf("inspector did not slide in from right: mid=%.2f rest=%.2f", midRect.X, restRect.X)
	}

	// Under ReduceMotion, inspector reopen and graph node hover do not shift spatially.
	wb.focusedWorkerID = ""
	ttR := ui.NewTesterWith(wb.View, 1380, 820, ui.TesterOptions{Preferences: ui.Preferences{ReduceMotion: true}})
	waitUI(t, ttR, "reduced loaded", func() bool { return wb.shouldShowInspector() })
	testutil.NoError(t, ttR.Click("协作"))
	waitUI(t, ttR, "reduced collapsed", func() bool { return !wb.shouldShowInspector() })
	testutil.NoError(t, ttR.Click("协作"))
	midR, _ := ttR.Find("Board")
	ttR.Advance(500 * time.Millisecond)
	restR, _ := ttR.Find("Board")
	if diff := midR.X - restR.X; diff > 0.1 || diff < -0.1 {
		t.Fatalf("inspector shifted under ReduceMotion: mid=%.2f rest=%.2f", midR.X, restR.X)
	}
	clickUI(t, ttR, "Graph")
	ttR.Frame()
	ttR.Frame()
	restNode, ok := ttR.Find("拓扑节点 @lead")
	if !ok {
		t.Fatal("missing graph node under ReduceMotion")
	}
	ttR.Move(restNode.X+restNode.W/2, restNode.Y+restNode.H/2)
	ttR.Advance(180 * time.Millisecond)
	hovNode, _ := ttR.Find("拓扑节点 @lead")
	if dy := hovNode.Y - restNode.Y; dy > 0.05 || dy < -0.05 {
		t.Fatalf("graph node jumped under ReduceMotion: rest=%.2f hov=%.2f", restNode.Y, hovNode.Y)
	}
}

func TestSwarxWorkspaceSplitDividerDragAndDoubleClickReset(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newTestDaemonClient(t, daemon.sockPath)
	wb := newTestWorkbench(t, cli, "", "")
	prefsPath := filepath.Join(t.TempDir(), "gui-prefs.json")
	wb.EnablePrefs(prefsPath)
	refreshWorkbenchUI(t, context.Background(), wb)

	windowWidth := 1380
	tt := ui.NewTester(wb.View, windowWidth, 820)
	waitUI(t, tt, "workbench loaded", func() bool { return wb.uiTaskID == "task_csv" && wb.shouldShowInspector() && tt.HasText("Board") })
	tt.Advance(600 * time.Millisecond)

	divider := func() ui.Rect {
		t.Helper()
		rect, ok := tt.Find("调整侧栏宽度")
		if !ok {
			t.Fatal("could not locate workspace split divider")
		}
		return rect
	}
	visibleWidth := func() float32 { rect := divider(); return float32(windowWidth) - rect.X - rect.W - 8 }
	assertWidth := func(want float32) {
		t.Helper()
		if w := visibleWidth(); w < want-1 || w > want+1 {
			t.Fatalf("width at %d = %.1f, want %.1f", windowWidth, w, want)
		}
	}
	drag := func(dx float32) {
		r := divider()
		x, y := r.X+r.W/2, r.Y+r.H/2
		tt.Press(x, y)
		tt.Move(x+dx, y)
		tt.Release(x+dx, y)
	}
	resize := func(width int) { windowWidth = width; tt.SetSize(width, 820) }

	assertWidth(300)
	resize(1180)
	assertWidth(300)
	drag(-80)
	assertWidth(380)
	reopened := NewWorkbench(cli, "", "")
	reopened.EnablePrefs(prefsPath)
	if reopened.inspectorWidth != 380 {
		t.Fatalf("reopened width=%.1f, want 380", reopened.inspectorWidth)
	}
	resize(1380)
	drag(-420)
	assertWidth(800)
	resize(980)
	if visibleWidth() >= 800 || wb.inspectorWidth != 800 {
		t.Fatalf("narrow squeeze failed: visible=%.1f retained=%.1f", visibleWidth(), wb.inspectorWidth)
	}
	resize(1380)
	assertWidth(800)
	r := divider()
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	tt.ClickAt(r.X+r.W/2, r.Y+r.H/2)
	assertWidth(300)
	reopened.EnablePrefs(prefsPath)
	if reopened.inspectorWidth != 300 {
		t.Fatalf("reset width=%.1f, want 300", reopened.inspectorWidth)
	}
}
