package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestSwarxGlassModalAnimatesEnterExitAndRespectsReduceMotion(t *testing.T) {
	open := false
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Fill().Children(func() {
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

	if err := tt.Click("打开弹窗"); err != nil {
		t.Fatalf("click open: %v", err)
	}
	if !open || !tt.HasText("测试玻璃弹窗") {
		t.Fatal("modal should open immediately after click")
	}
	// Mid-flight spring enter should still be animating frames.
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected active enter animation frames at 30ms")
	}
	// After sufficient time, the enter spring should settle cleanly.
	tt.Advance(900 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected enter animation to settle after 900ms")
	}

	// Dismiss via Escape and verify smooth exit transition runs before settling.
	tt.Key(0, ui.KeyEscape)
	if open || tt.HasText("测试玻璃弹窗") {
		t.Fatal("Escape should close modal and remove it from active accessibility labels")
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected active exit transition frames at 30ms after closing modal")
	}
	tt.Advance(500 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected exit transition to settle after 500ms")
	}

	// Under ReduceMotion, modal open/close still works reliably without spatial spring motion.
	open = false
	ttReduced := ui.NewTesterWith(view, 800, 600, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
	if err := ttReduced.Click("打开弹窗"); err != nil {
		t.Fatalf("reduce-motion click open: %v", err)
	}
	if !open || !ttReduced.HasText("测试玻璃弹窗") {
		t.Fatal("modal should open under ReduceMotion")
	}
	ttReduced.Advance(300 * time.Millisecond)
	if ttReduced.FramePending() {
		t.Fatal("expected ReduceMotion modal enter fade to settle quickly")
	}
	if err := ttReduced.Click("关闭"); err != nil {
		t.Fatalf("reduce-motion click close: %v", err)
	}
	if open || ttReduced.HasText("测试玻璃弹窗") {
		t.Fatal("modal should close under ReduceMotion")
	}
}

func TestSwarxGlassAlertDialogCancelConfirmAndEscape(t *testing.T) {
	open := true
	lastChosen := -99
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Box(c).Fill()
		if open {
			lastChosen = swarxGlassAlertDialog(c, "test-alert", p, &open, "确认删除？", "此操作不可恢复。", "取消", "确认删除", true)
		}
	}

	// 1. Cancel returns 0.
	tt := ui.NewTester(view, 800, 600)
	if !tt.HasText("确认删除？") {
		t.Fatal("expected alert dialog title")
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("click cancel: %v", err)
	}
	if open || lastChosen != 0 {
		t.Fatalf("after cancel: open=%v chosen=%d, want false, 0", open, lastChosen)
	}

	// 2. Confirm returns 1.
	open, lastChosen = true, -99
	tt.Frame()
	if err := tt.Click("确认删除"); err != nil {
		t.Fatalf("click confirm: %v", err)
	}
	if open || lastChosen != 1 {
		t.Fatalf("after confirm: open=%v chosen=%d, want false, 1", open, lastChosen)
	}

	// 3. Escape returns AlertDismissed.
	open, lastChosen = true, -99
	tt.Frame()
	tt.Key(0, ui.KeyEscape)
	if open || lastChosen != ui.AlertDismissed {
		t.Fatalf("after Escape: open=%v chosen=%d, want false, %d", open, lastChosen, ui.AlertDismissed)
	}
}

func TestSwarxSegmentedGlidingIndicatorAndMidFlightReversal(t *testing.T) {
	type testSegMatch struct{}
	selected := 0
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Padding(20).Fill().Children(func() {
			swarxSegmented(c.Key("seg"), p, &selected, testSegMatch{}, "手动把关", "委托负责人", "持续同意").
				FillEqually().Label("审批模式")
		})
	}

	tt := ui.NewTester(view, 500, 120)
	if err := tt.Click("持续同意"); err != nil {
		t.Fatalf("click third segment: %v", err)
	}
	if selected != 2 {
		t.Fatalf("selected = %d, want 2", selected)
	}
	tt.Advance(40 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected shared-element Match indicator to animate mid-flight at 40ms")
	}
	// Interrupt mid-flight and reverse back to first segment.
	if err := tt.Click("手动把关"); err != nil {
		t.Fatalf("click first segment mid-flight: %v", err)
	}
	if selected != 0 {
		t.Fatalf("selected after reversal = %d, want 0", selected)
	}
	tt.Advance(40 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected spring reversal to continue animating smoothly")
	}
	tt.Advance(900 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected segmented spring to settle cleanly after 900ms")
	}
}

func TestSwarxGlassPopoverAnimatesOpenAndClose(t *testing.T) {
	open := false
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Padding(20).Fill().Children(func() {
			anchor := swarxSecondaryButton(c.Key("pop-anchor"), p, "打开浮层")
			if anchor.Clicked() {
				open = !open
			}
			swarxGlassPopover(c.Key("test-popover"), p, anchor, &open, func() {
				ui.Column(c).Padding(12).Children(func() {
					ui.Text(c, "浮层内容")
				})
			})
		})
	}

	tt := ui.NewTester(view, 600, 400)
	if err := tt.Click("打开浮层"); err != nil {
		t.Fatalf("click popover anchor: %v", err)
	}
	if !open || !tt.HasText("浮层内容") {
		t.Fatal("popover should open on anchor click")
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected popover spring enter animation at 30ms")
	}
	tt.Advance(800 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected popover enter animation to settle")
	}

	tt.Key(0, ui.KeyEscape)
	if open || tt.HasText("浮层内容") {
		t.Fatal("popover should close on Escape")
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected popover exit transition at 30ms")
	}
	tt.Advance(400 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected popover exit transition to settle")
	}
}

func TestSwarxTabLEDPulseStopsUnderReduceMotionAndIdle(t *testing.T) {
	status := protocol.AgentTabWorking
	offline := false
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Row(c).Padding(10).Children(func() {
			swarxTabLED(c.Key("led"), p, status, offline)
		})
	}

	// Active working tab pulses gently under normal motion.
	tt := ui.NewTester(view, 120, 40)
	tt.Advance(50 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected working tab LED to keep subtle breathing pulse active")
	}

	// Switching to idle stops the pulse so idle windows consume zero redraw frames.
	status = protocol.AgentTabIdle
	tt.Frame()
	tt.Advance(500 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected idle tab LED to stop pulsing and settle")
	}

	// Under ReduceMotion, even working tabs do not emit continuous pulse frames.
	status = protocol.AgentTabWorking
	ttReduced := ui.NewTesterWith(view, 120, 40, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
	ttReduced.Advance(300 * time.Millisecond)
	if ttReduced.FramePending() {
		t.Fatal("expected working tab LED not to pulse under ReduceMotion")
	}
}

func TestWorkbenchMotionDirectionalTabsPaletteAndGraphZoom(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "workbench loaded", func() bool {
		return wb.uiTaskID == "task_csv" && tt.HasText("Graph")
	})

	// Directional inspector tab switch: Board(0) -> Graph(1) -> Diff(3) -> Board(0).
	if err := tt.Click("Graph"); err != nil {
		t.Fatalf("click Graph: %v", err)
	}
	if wb.sideTab != sideTabGraph || wb.sideTabDir != 1 {
		t.Fatalf("expected sideTab=Graph, dir=+1, got tab=%d dir=%v", wb.sideTab, wb.sideTabDir)
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected active tab transition after switching to Graph")
	}

	// Smooth graph zoom animation.
	if err := tt.Click("缩小拓扑"); err != nil {
		t.Fatalf("click zoom out: %v", err)
	}
	tt.Advance(40 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected smooth zoom spring animation in Graph canvas")
	}
	tt.Advance(900 * time.Millisecond)

	// Switch backwards Graph(1) -> Board(0) updates direction to -1.
	if err := tt.Click("Board"); err != nil {
		t.Fatalf("click Board: %v", err)
	}
	if wb.sideTab != sideTabBoard || wb.sideTabDir != -1 {
		t.Fatalf("expected sideTab=Board, dir=-1, got tab=%d dir=%v", wb.sideTab, wb.sideTabDir)
	}

	// Command palette opens with match count and arrow navigation updates scrollToSel.
	tt.Key(ui.Cmd, ui.KeyK)
	waitUI(t, tt, "command palette open with item count", func() bool {
		return tt.HasText("快速跳转与命令") && tt.HasText("项")
	})
	tt.Key(0, ui.KeyDown)
	if wb.cmdPalette.selected != 1 {
		t.Fatalf("expected command palette selection to advance to 1, got %d", wb.cmdPalette.selected)
	}
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "command palette closed", func() bool {
		return !wb.cmdPalette.open && !tt.HasText("快速跳转与命令")
	})
}

func TestSwarxSegmentedActiveTextVisibleAndNotOccluded(t *testing.T) {
	type segVisMatch struct{}
	selected := 0
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Padding(20).Fill().Background(c.Theme().Background).Children(func() {
			swarxSegmented(c.Key("seg"), p, &selected, segVisMatch{}, "手动把关", "委托负责人", "持续同意").
				FillEqually().Label("审批模式")
		})
	}
	tt := ui.NewTester(view, 500, 120)
	r, ok := tt.Find("手动把关")
	if !ok {
		t.Fatal("could not find active segment '手动把关'")
	}
	img := tt.Image()
	// In Light mode, ActiveSegmentBg is #14161A (R~20,G~22,B~26) and ActiveSegmentFg is #FFFFFF (R~255).
	// Count bright foreground pixels inside the active segment's interior; if the opaque pill paints
	// over the text, brightPixels will be 0.
	brightPixels := 0
	x0, y0 := int(r.X)+4, int(r.Y)+4
	x1, y1 := int(r.X+r.W)-4, int(r.Y+r.H)-4
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			px := img.RGBAAt(x, y)
			if px.R > 160 && px.G > 160 && px.B > 160 {
				brightPixels++
			}
		}
	}
	if brightPixels < 20 {
		t.Fatalf("active segment label '手动把关' is occluded by pill: only %d bright foreground pixels in rect %+v (want >= 20)", brightPixels, r)
	}

	// Verify Dark mode as well: ActiveSegmentBg is bright silver (#D4D6DA), ActiveSegmentFg is #0D0F12 (dark).
	tt.SetDark(true)
	tt.Frame()
	imgDark := tt.Image()
	darkPixels := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			px := imgDark.RGBAAt(x, y)
			if px.R < 90 && px.G < 90 && px.B < 90 {
				darkPixels++
			}
		}
	}
	if darkPixels < 20 {
		t.Fatalf("dark mode active segment label '手动把关' is occluded by pill: only %d dark foreground pixels in rect %+v (want >= 20)", darkPixels, r)
	}
}

func TestSwarxGlassModalBackdropDoesNotShrinkOnExit(t *testing.T) {
	open := true
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Box(c).Fill().Background(ui.Hex("#FFFFFF"))
		if open {
			swarxGlassModal(c, "test-modal-bg", p, &open, 300, func() {
				ui.Column(c).Padding(20).Children(func() {
					ui.Text(c, "弹窗正文")
				})
			})
		}
	}
	tt := ui.NewTester(view, 800, 600)
	tt.Advance(500 * time.Millisecond)

	// Dismiss via Escape and advance partway into the exit transition.
	tt.Key(0, ui.KeyEscape)
	tt.Advance(50 * time.Millisecond)
	img := tt.Image()
	corner := img.RGBAAt(2, 2)
	inner := img.RGBAAt(60, 60)
	// Corner (2,2) and inner scrim (60,60) must have identical dimmed color;
	// if backdrop scales down on exit, (2,2) exposes pure white (255,255,255) while (60,60) is still dimmed.
	diff := int(corner.R) - int(inner.R)
	if diff < 0 {
		diff = -diff
	}
	if diff > 2 {
		t.Fatalf("modal backdrop shrank away from window edges during exit: corner(2,2)=%v vs inner(60,60)=%v", corner, inner)
	}
}

func TestSwarxGlassAlertDialogOutsideClickDoesNotDismiss(t *testing.T) {
	open := true
	lastChosen := -99
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Box(c).Fill()
		if open {
			lastChosen = swarxGlassAlertDialog(c, "test-alert-outside", p, &open, "确认删除？", "此操作不可恢复。", "取消", "确认删除", true)
		}
	}
	tt := ui.NewTester(view, 800, 600)
	tt.Advance(400 * time.Millisecond)

	// Clicking the dimmed scrim outside a destructive alert dialog must NOT dismiss it.
	tt.ClickAt(12, 12)
	if !open || lastChosen != -1 {
		t.Fatalf("outside click dismissed destructive alert dialog: open=%v chosen=%d, want true, -1", open, lastChosen)
	}
}

func TestSwarxTabLEDPulseIsPaintOnlyWithoutViewRebuilds(t *testing.T) {
	builds := 0
	view := func(c *ui.Context) {
		builds++
		p := applySwarxTheme(c)
		ui.Row(c).Padding(10).Children(func() {
			swarxTabLED(c.Key("led-perf"), p, protocol.AgentTabWorking, false)
		})
	}
	tt := ui.NewTester(view, 120, 40)
	initialBuilds := builds
	for i := 0; i < 10; i++ {
		tt.Advance(50 * time.Millisecond)
	}
	extraBuilds := builds - initialBuilds
	if extraBuilds > 0 {
		t.Fatalf("working tab LED triggered %d full view rebuilds over 500ms; expected 0 (paint-only Draw)", extraBuilds)
	}
}

func TestSwarxInspectorTabDirectionMatchesSwitchOrder(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "workbench loaded", func() bool {
		return wb.uiTaskID == "task_csv" && tt.HasText("Graph")
	})
	tt.Advance(400 * time.Millisecond)

	// Switch forward: Board(0) -> Graph(1). On the very first animation tick after switching,
	// Graph pane content should slide IN from the RIGHT (current X > resting X).
	if err := tt.Click("Graph"); err != nil {
		t.Fatalf("click Graph: %v", err)
	}
	tt.Advance(16 * time.Millisecond)
	midFwd, ok1 := tt.Find("全部成员")
	tt.Advance(500 * time.Millisecond)
	restFwd, ok2 := tt.Find("全部成员")
	if !ok1 || !ok2 {
		t.Fatalf("could not locate Graph toolbar button '全部成员': ok1=%v ok2=%v", ok1, ok2)
	}
	if midFwd.X <= restFwd.X+0.5 {
		t.Fatalf("forward switch Board->Graph did not enter from right: midX=%.2f restX=%.2f", midFwd.X, restFwd.X)
	}

	// Switch backward: Graph(1) -> Board(0). Board pane content should slide IN from the LEFT (current X < resting X).
	if err := tt.Click("Board"); err != nil {
		t.Fatalf("click Board: %v", err)
	}
	tt.Advance(16 * time.Millisecond)
	midBack, ok3 := tt.Find("填写消息板指令")
	tt.Advance(500 * time.Millisecond)
	restBack, ok4 := tt.Find("填写消息板指令")
	if !ok3 || !ok4 {
		t.Fatalf("could not locate Board composer '填写消息板指令': ok3=%v ok4=%v", ok3, ok4)
	}
	if midBack.X >= restBack.X-0.5 {
		t.Fatalf("backward switch Graph->Board did not enter from left: midX=%.2f restX=%.2f", midBack.X, restBack.X)
	}

	// Verify active inspector tab icon (Board) is visible (not covered by opaque pill).
	boardRect, ok := tt.Find("Board")
	if !ok {
		t.Fatal("could not find active inspector tab 'Board'")
	}
	img := tt.Image()
	brightIconPx := 0
	for y := int(boardRect.Y) + 2; y < int(boardRect.Y+boardRect.H)-2; y++ {
		for x := int(boardRect.X) + 2; x < int(boardRect.X+boardRect.W)-2; x++ {
			px := img.RGBAAt(x, y)
			if px.R > 160 && px.G > 160 && px.B > 160 {
				brightIconPx++
			}
		}
	}
	if brightIconPx < 10 {
		t.Fatalf("active inspector tab icon 'Board' is occluded by pill: only %d bright pixels in %+v", brightIconPx, boardRect)
	}
}

func TestSwarxGlassModalRapidReopenMidExit(t *testing.T) {
	open := false
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Fill().Children(func() {
			if swarxPrimaryButton(c.Key("reopen-btn"), p, "打开弹窗").Clicked() {
				open = true
			}
		})
		if open {
			swarxGlassModal(c, "reopen-modal", p, &open, 340, func() {
				ui.Column(c).Padding(16).Gap(8).Children(func() {
					ui.Text(c, "重开内容")
				})
			})
		}
	}
	tt := ui.NewTester(view, 800, 600)
	if err := tt.Click("打开弹窗"); err != nil {
		t.Fatal(err)
	}
	tt.Advance(600 * time.Millisecond)
	tt.Key(0, ui.KeyEscape)
	if open {
		t.Fatal("expected Escape to close modal")
	}
	// Reopen mid-exit (40ms into the 130ms exit transition).
	tt.Advance(40 * time.Millisecond)
	if err := tt.Click("打开弹窗"); err != nil {
		t.Fatalf("click reopen mid-exit: %v", err)
	}
	if !open || !tt.HasText("重开内容") {
		t.Fatal("modal should reopen cleanly mid-exit")
	}
	tt.Advance(900 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected reopened modal spring to settle cleanly")
	}
}

func TestSwarxCommandPaletteSelectedTextVisibleAndScrollsManyEntries(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}
	// Populate enough native history entries so the command palette exceeds viewport height.
	wb.nativeHistLoaded = true
	wb.nativeHistAt = time.Now()
	wb.nativeHistory = make([]nativeSessionEntry, 0, 24)
	for i := 0; i < 24; i++ {
		wb.nativeHistory = append(wb.nativeHistory, nativeSessionEntry{
			Source:        "codex",
			SessionID:     "sess-" + string(rune('a'+i)),
			WorkspacePath: "/tmp/proj",
			Title:         "历史会话条目 " + string(rune('A'+i)),
			UpdatedAt:     time.Now().Add(-time.Duration(i) * time.Minute),
		})
	}

	tt := ui.NewTester(wb.View, 1280, 760)
	waitUI(t, tt, "workbench loaded", func() bool { return wb.uiTaskID == "task_csv" })
	tt.Key(ui.Cmd, ui.KeyK)
	waitUI(t, tt, "palette open", func() bool { return tt.HasText("快速跳转与命令") })
	tt.Advance(500 * time.Millisecond)

	// Verify the selected entry's text is NOT obscured by the opaque pal-sel pill in non-vibrant Light mode.
	entries := wb.buildCommandPaletteEntries("")
	if len(entries) < 20 {
		t.Fatalf("expected >= 20 command palette entries, got %d", len(entries))
	}
	firstRect, ok := tt.Find("执行 " + entries[0].title)
	if !ok {
		t.Fatalf("could not locate first palette entry %q", entries[0].title)
	}
	img := tt.Image()
	// SelectionBg in Light mode is #DCE1EA (R=220,G=225,B=234). Selected title is Accent #2563EB (R=37,G=99,B=235)
	// and subtitle/icons are dark (#14161A / #646B78). Count non-background foreground pixels.
	fgPixels := 0
	for y := int(firstRect.Y) + 3; y < int(firstRect.Y+firstRect.H)-3; y++ {
		for x := int(firstRect.X) + 3; x < int(firstRect.X+firstRect.W)-3; x++ {
			px := img.RGBAAt(x, y)
			if px.R < 150 || px.G < 160 {
				fgPixels++
			}
		}
	}
	if fgPixels < 30 {
		t.Fatalf("selected command palette row is occluded by pal-sel pill: only %d foreground pixels in %+v", fgPixels, firstRect)
	}

	// Step down through 18 items and wrap back cleanly via Up/Down.
	for i := 0; i < 18; i++ {
		tt.Key(0, ui.KeyDown)
		tt.Advance(20 * time.Millisecond)
	}
	if wb.cmdPalette.selected != 18 {
		t.Fatalf("expected selected=18 after 18 KeyDown presses, got %d", wb.cmdPalette.selected)
	}
	tt.Key(0, ui.KeyUp)
	tt.Advance(20 * time.Millisecond)
	if wb.cmdPalette.selected != 17 {
		t.Fatalf("expected selected=17 after KeyUp, got %d", wb.cmdPalette.selected)
	}
}

func TestSwarxInspectorPanelSlidesInOnOpenAndRespectsReduceMotion(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	// Normal motion: collapsing then reopening the inspector must actually slide
	// the right inspector panel in from the right (not skip Enter inside new Split).
	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "workbench loaded", func() bool {
		return wb.uiTaskID == "task_csv" && wb.shouldShowInspector() && tt.HasText("Board")
	})
	tt.Advance(900 * time.Millisecond)

	if err := tt.Click("协作"); err != nil {
		t.Fatalf("click collapse inspector: %v", err)
	}
	waitUI(t, tt, "inspector collapsed", func() bool {
		return !wb.shouldShowInspector() && !tt.HasText("Board")
	})
	tt.Advance(400 * time.Millisecond)

	if err := tt.Click("协作"); err != nil {
		t.Fatalf("click expand inspector: %v", err)
	}
	tt.Advance(24 * time.Millisecond)
	midRect, ok1 := tt.Find("Board")
	if !ok1 {
		t.Fatal("could not find inspector 'Board' tab mid-enter")
	}
	if !tt.FramePending() {
		t.Fatal("expected inspector slide-in spring to still be animating at 24ms")
	}
	tt.Advance(900 * time.Millisecond)
	restRect, ok2 := tt.Find("Board")
	if !ok2 {
		t.Fatal("could not find inspector 'Board' tab at rest")
	}
	if midRect.X <= restRect.X+0.5 {
		t.Fatalf("inspector panel did not slide in from right: midX=%.2f restX=%.2f", midRect.X, restRect.X)
	}

	// Under ReduceMotion, reopening the inspector must appear at its resting X immediately.
	ttReduced := ui.NewTesterWith(wb.View, 1380, 820, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
	waitUI(t, ttReduced, "reduced workbench loaded", func() bool {
		return wb.uiTaskID == "task_csv" && wb.shouldShowInspector()
	})
	if err := ttReduced.Click("协作"); err != nil {
		t.Fatalf("reduced click collapse: %v", err)
	}
	waitUI(t, ttReduced, "reduced collapsed", func() bool { return !wb.shouldShowInspector() })
	if err := ttReduced.Click("协作"); err != nil {
		t.Fatalf("reduced click expand: %v", err)
	}
	midReduced, ok3 := ttReduced.Find("Board")
	ttReduced.Advance(500 * time.Millisecond)
	restReduced, ok4 := ttReduced.Find("Board")
	if !ok3 || !ok4 {
		t.Fatalf("could not find 'Board' under ReduceMotion: ok3=%v ok4=%v", ok3, ok4)
	}
	if diff := midReduced.X - restReduced.X; diff > 0.1 || diff < -0.1 {
		t.Fatalf("inspector panel shifted spatially under ReduceMotion: midX=%.2f restX=%.2f", midReduced.X, restReduced.X)
	}
}

func TestSwarxGraphNodeHoverRespectsReduceMotion(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	// 1. Normal motion: hovering a graph node lifts it smoothly upward (Y decreases).
	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "loaded", func() bool { return wb.uiTaskID == "task_csv" && tt.HasText("Graph") })
	if err := tt.Click("Graph"); err != nil {
		t.Fatalf("click Graph: %v", err)
	}
	waitUI(t, tt, "graph visible", func() bool { return tt.HasText("全部成员") })
	tt.Advance(900 * time.Millisecond)

	restNode, ok := tt.Find("拓扑节点 @lead")
	if !ok {
		t.Fatal("could not locate graph node '拓扑节点 @lead'")
	}
	tt.Move(restNode.X+restNode.W/2, restNode.Y+restNode.H/2)
	tt.Advance(180 * time.Millisecond)
	liftedNode, ok := tt.Find("拓扑节点 @lead")
	if !ok {
		t.Fatal("could not locate graph node after hover")
	}
	if liftedNode.Y >= restNode.Y-0.2 {
		t.Fatalf("expected graph node to lift on hover under normal motion: restY=%.2f liftedY=%.2f", restNode.Y, liftedNode.Y)
	}

	// 2. ReduceMotion: hovering the same graph node must NOT displace it spatially.
	ttReduced := ui.NewTesterWith(wb.View, 1380, 820, ui.TesterOptions{
		Preferences: ui.Preferences{ReduceMotion: true},
	})
	// Settle initial LayoutBounds measurement before sampling resting node coordinates.
	ttReduced.Frame()
	ttReduced.Frame()
	restReduced, ok := ttReduced.Find("拓扑节点 @lead")
	if !ok {
		t.Fatal("could not locate graph node under ReduceMotion")
	}
	ttReduced.Move(restReduced.X+restReduced.W/2, restReduced.Y+restReduced.H/2)
	ttReduced.Advance(180 * time.Millisecond)
	hoveredReduced, ok := ttReduced.Find("拓扑节点 @lead")
	if !ok {
		t.Fatal("could not locate graph node after ReduceMotion hover")
	}
	if dy := hoveredReduced.Y - restReduced.Y; dy > 0.05 || dy < -0.05 {
		t.Fatalf("graph node jumped spatially on hover under ReduceMotion: restY=%.2f hoverY=%.2f", restReduced.Y, hoveredReduced.Y)
	}
}

func TestSwarxGlassAlertDialogAnimatesEnterExitWithoutShrinkingBackdrop(t *testing.T) {
	open := false
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Fill().Background(ui.Hex("#FFFFFF")).Children(func() {
			if swarxPrimaryButton(c.Key("open-alert"), p, "打开警告框").Clicked() {
				open = true
			}
		})
		if open {
			swarxGlassAlertDialog(c, "test-alert-motion", p, &open, "确认停止成员？", "停止后仍可重试。", "继续运行", "确认停止", true)
		}
	}

	tt := ui.NewTester(view, 800, 600)
	if err := tt.Click("打开警告框"); err != nil {
		t.Fatalf("click open alert: %v", err)
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected alert dialog enter animation frames at 30ms")
	}
	tt.Advance(900 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected alert dialog enter animation to settle after 900ms")
	}

	// Dismiss via Escape and verify smooth exit without shrinking the full-window scrim.
	tt.Key(0, ui.KeyEscape)
	if open || tt.HasText("确认停止成员？") {
		t.Fatal("Escape should close alert dialog immediately in accessibility tree")
	}
	tt.Advance(50 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected alert dialog exit transition frames at 50ms")
	}
	img := tt.Image()
	// Sample bottom-right white canvas (away from the top-left trigger button).
	corner := img.RGBAAt(797, 597)
	inner := img.RGBAAt(740, 540)
	diff := int(corner.R) - int(inner.R)
	if diff < 0 {
		diff = -diff
	}
	if diff > 2 {
		t.Fatalf("alert backdrop shrank during exit: corner(797,597)=%v vs inner(740,540)=%v", corner, inner)
	}
	tt.Advance(500 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected alert dialog exit transition to settle after 500ms")
	}
}

func TestSwarxRailSelectionAccentVisibleAndGlides(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "workbench loaded", func() bool {
		return wb.uiTaskID == "task_csv" && len(wb.uiRailTasks) >= 2
	})
	tt.Advance(600 * time.Millisecond)

	// Verify the active conversation row's left Accent indicator bar is visibly painted.
	var activeTitle, otherTitle string
	for _, vm := range wb.uiRailTasks {
		if vm.isSelected(wb) {
			activeTitle = vm.displayTitle()
		} else if otherTitle == "" {
			otherTitle = vm.displayTitle()
		}
	}
	if activeTitle == "" || otherTitle == "" {
		t.Fatalf("expected active and secondary rail entries, got active=%q other=%q", activeTitle, otherTitle)
	}
	rowRect, ok := tt.Find(activeTitle)
	if !ok {
		t.Fatalf("could not find active rail row %q", activeTitle)
	}
	img := tt.Image()
	// Light mode Accent is #2563EB (strong blue dominance: B - R > 80).
	blueAccentPx := 0
	for y := int(rowRect.Y) + 5; y < int(rowRect.Y+rowRect.H)-5; y++ {
		for x := int(rowRect.X) + 1; x <= int(rowRect.X)+6; x++ {
			px := img.RGBAAt(x, y)
			if int(px.B)-int(px.R) > 80 {
				blueAccentPx++
			}
		}
	}
	if blueAccentPx < 10 {
		t.Fatalf("selected rail row left Accent bar not visible: only %d accent pixels in left strip of %+v", blueAccentPx, rowRect)
	}

	// Clicking another conversation row triggers smooth spring glide frames.
	if err := tt.Click(otherTitle); err != nil {
		t.Fatalf("click other conversation %q: %v", otherTitle, err)
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected gliding rail selection indicator to animate at 30ms")
	}
}

func TestSwarxStackedGlassModalsHaveDistinctScrimKeysAndIndependentExit(t *testing.T) {
	openBase := true
	openTop := true
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Box(c).Fill().Background(ui.Hex("#FFFFFF"))
		if openBase {
			swarxGlassModal(c, "base-modal", p, &openBase, 420, func() {
				ui.Column(c).Padding(16).Children(func() {
					ui.Text(c, "底层弹窗内容")
				})
			})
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

	// Must NOT panic with duplicateKey("scrim") when two glass modals are open simultaneously.
	tt := ui.NewTester(view, 800, 600)
	if !tt.HasText("底层弹窗内容") || !tt.HasText("顶层弹窗内容") {
		t.Fatal("expected both stacked glass modals to render")
	}
	tt.Advance(600 * time.Millisecond)

	// Dismiss top modal and verify bottom modal + its dimmed scrim remain intact.
	if err := tt.Click("关闭顶层"); err != nil {
		t.Fatalf("click close top: %v", err)
	}
	if openTop || !openBase || !tt.HasText("底层弹窗内容") {
		t.Fatalf("expected only top modal to close: openTop=%v openBase=%v", openTop, openBase)
	}
	tt.Advance(500 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected top modal exit animation to settle")
	}
	img := tt.Image()
	corner := img.RGBAAt(4, 4)
	if corner.R >= 250 {
		t.Fatalf("bottom modal scrim disappeared after closing top modal: corner=%v (want dimmed < 250)", corner)
	}
}

func TestSwarxInspectorCloseAnimatesOutAndPreservesWorkerConsole(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "workbench loaded with worker", func() bool {
		return wb.uiTaskID == "task_csv" && wb.uiSnap != nil && len(wb.uiSnap.Workers) > 0 && wb.shouldShowInspector()
	})
	// Focus a worker console and let its enter animation settle completely.
	wb.focusedWorkerID = wb.uiSnap.Workers[0].ID
	tt.Frame()
	tt.Advance(900 * time.Millisecond)
	if !tt.HasText("回到主终端") {
		t.Fatal("expected worker console to be visible")
	}
	beforeBack, ok := tt.Find("回到主终端")
	if !ok {
		t.Fatal("could not find '回到主终端' before collapsing inspector")
	}

	// Collapse inspector: must animate out smoothly AND must NOT reparent / re-slide Worker Console.
	if err := tt.Click("协作"); err != nil {
		t.Fatalf("click collapse inspector: %v", err)
	}
	if wb.shouldShowInspector() || tt.HasText("Board") {
		t.Fatal("inspector should collapse immediately in state/accessibility tree")
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected inspector close exit animation frames at 30ms")
	}
	afterBack, ok := tt.Find("回到主终端")
	if !ok {
		t.Fatal("could not find '回到主终端' during inspector close")
	}
	if dx := afterBack.X - beforeBack.X; dx > 0.5 || dx < -0.5 {
		t.Fatalf("collapsing inspector reparented/re-animated worker console: beforeX=%.2f afterX=%.2f", beforeBack.X, afterBack.X)
	}

	// Mid-flight reopen while inspector is still exiting should smoothly reverse and settle.
	if err := tt.Click("协作"); err != nil {
		t.Fatalf("click reopen inspector mid-exit: %v", err)
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected inspector reopen animation frames at 30ms")
	}
	tt.Advance(900 * time.Millisecond)
	if !wb.shouldShowInspector() || !tt.HasText("Board") {
		t.Fatal("expected inspector to be open after mid-flight reopen")
	}
}

func TestSwarxDisabledButtonDoesNotHoverOrPressScale(t *testing.T) {
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Row(c).Padding(20).Gap(10).Background(ui.Hex("#FFFFFF")).Children(func() {
			swarxPrimaryButton(c.Key("dis-prim"), p, "禁用主按钮", true)
			swarxDangerButton(c.Key("dis-dang"), p, "禁用危险按钮", true)
			swarxSecondaryButton(c.Key("dis-sec"), p, "禁用次按钮", true)
		})
	}
	tt := ui.NewTester(view, 500, 120)
	tt.Advance(500 * time.Millisecond)

	r, ok := tt.Find("禁用主按钮")
	if !ok {
		t.Fatal("could not find disabled primary button")
	}
	cx, cy := r.X+r.W/2, r.Y+r.H/2
	// Hovering over a disabled button must NOT trigger hover color/shadow animations.
	tt.Move(cx, cy)
	tt.Advance(30 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("hovering a disabled primary button triggered hover animation frames")
	}
	// Clicking/pressing a disabled button must NOT trigger press-scale animation frames.
	tt.ClickAt(cx, cy)
	tt.Advance(30 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("pressing a disabled primary button triggered press-scale animation frames")
	}
}

func TestSwarxAccordionAnimatesEnterExitAndKeepsControlsClickableImmediately(t *testing.T) {
	open := false
	clickedInner := false
	view := func(c *ui.Context) {
		p := applySwarxTheme(c)
		ui.Column(c).Padding(16).Fill().Children(func() {
			if swarxSecondaryButton(c.Key("acc-toggle"), p, "切换折叠").Clicked() {
				open = !open
			}
			if open {
				ui.Column(c.Key("acc-body")).FillWidth().Transition(swarxAccordionTransition()).Children(func() {
					if swarxPrimaryButton(c.Key("acc-inner"), p, "立即操作").Clicked() {
						clickedInner = true
					}
				})
			}
		})
	}

	tt := ui.NewTester(view, 400, 300)
	if err := tt.Click("切换折叠"); err != nil {
		t.Fatalf("click expand: %v", err)
	}
	// Action inside accordion must be immediately clickable on frame 0 (not clipped to height 0).
	if err := tt.Click("立即操作"); err != nil {
		t.Fatalf("click inner action immediately on expand: %v", err)
	}
	if !clickedInner {
		t.Fatal("expected inner button click to register immediately on expand")
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected accordion enter animation frames at 30ms")
	}
	tt.Advance(900 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected accordion enter animation to settle")
	}

	// Collapsing runs the exit collapse transition and settles cleanly.
	if err := tt.Click("切换折叠"); err != nil {
		t.Fatalf("click collapse: %v", err)
	}
	tt.Advance(30 * time.Millisecond)
	if !tt.FramePending() {
		t.Fatal("expected accordion collapse exit animation frames at 30ms")
	}
	tt.Advance(500 * time.Millisecond)
	if tt.FramePending() {
		t.Fatal("expected accordion collapse exit animation to settle")
	}
}

func TestSwarxWorkspaceSplitDividerDragAndDoubleClickReset(t *testing.T) {
	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	prefsPath := filepath.Join(t.TempDir(), "gui-prefs.json")
	wb.EnablePrefs(prefsPath)
	defer wb.DetachPTY()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	windowWidth := 1380
	tt := ui.NewTester(wb.View, windowWidth, 820)
	waitUI(t, tt, "workbench loaded", func() bool {
		return wb.uiTaskID == "task_csv" && wb.shouldShowInspector() && tt.HasText("Board")
	})
	tt.Advance(600 * time.Millisecond)

	divider := func() ui.Rect {
		t.Helper()
		rect, ok := tt.Find("调整侧栏宽度")
		if !ok {
			t.Fatal("could not locate workspace split divider")
		}
		return rect
	}
	visibleWidth := func() float32 {
		rect := divider()
		return float32(windowWidth) - rect.X - rect.W - 8 // 6 pt outer inset and 2 pt from handle to panel
	}
	assertWidth := func(want float32) {
		t.Helper()
		if width := visibleWidth(); width < want-1 || width > want+1 {
			t.Fatalf("rendered inspector width at %d pt window = %.1f, want %.1f", windowWidth, width, want)
		}
	}
	drag := func(dx float32) {
		rect := divider()
		x, y := rect.X+rect.W/2, rect.Y+rect.H/2
		tt.Press(x, y)
		tt.Move(x+dx, y)
		tt.Release(x+dx, y)
	}
	resize := func(width int) {
		windowWidth = width
		tt.SetSize(width, 820)
	}

	assertWidth(300)
	resize(1180)
	assertWidth(300)

	drag(-80)
	assertWidth(380)
	reopened := NewWorkbench(cli, "", "")
	reopened.EnablePrefs(prefsPath)
	if reopened.inspectorWidth != 380 {
		t.Fatalf("reopening after drag: inspector width=%.1f, want 380", reopened.inspectorWidth)
	}

	resize(1380)
	drag(-420)
	assertWidth(800)
	resize(980)
	if visibleWidth() >= 800 || wb.inspectorWidth != 800 {
		t.Fatalf("narrow window squeezed inspector to %.1f and retained %.1f, want a reduced width with 800 retained", visibleWidth(), wb.inspectorWidth)
	}
	resize(1380)
	assertWidth(800)

	rect := divider()
	x, y := rect.X+rect.W/2, rect.Y+rect.H/2
	tt.ClickAt(x, y)
	tt.ClickAt(x, y)
	assertWidth(300)
	reopened.EnablePrefs(prefsPath)
	if reopened.inspectorWidth != 300 {
		t.Fatalf("reopening after double-click reset: inspector width=%.1f, want 300", reopened.inspectorWidth)
	}
}
