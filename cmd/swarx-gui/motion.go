package main

import (
	"time"

	"github.com/egoist/mygo/ui"
)

// Swarx motion system: tuned physics springs and paint-only GPU transforms.
// All spatial motion respects ui.Preferences.ReduceMotion automatically via
// MyGo's AnimatePose / ElementTransition / ContentTransition engines, while
// color fades remain NonMotion so state feedback stays legible everywhere.
var (
	// swarxSpringPress gives buttons and interactive controls crisp tactile press/release.
	swarxSpringPress = ui.Animation{
		Spring: ui.SpringOptions{Duration: 190 * time.Millisecond, Bounce: 0.12},
	}
	// swarxSpringSnap drives sliding selection pills, tabs, chevrons, and zoom.
	swarxSpringSnap = ui.Animation{
		Spring: ui.SpringOptions{Duration: 260 * time.Millisecond, Bounce: 0.10},
	}
	// swarxSpringSmooth is critically damped for panels, cards, lists, and banners.
	swarxSpringSmooth = ui.Animation{
		Spring: ui.SpringOptions{Duration: 290 * time.Millisecond, Bounce: 0},
	}
	// swarxSpringModal lifts glass modals, command palette, and popovers into view.
	swarxSpringModal = ui.Animation{
		Spring: ui.SpringOptions{Duration: 270 * time.Millisecond, Bounce: 0.08},
	}
	// swarxColorAnim smoothly interpolates surface, border, and foreground colors in Oklab.
	swarxColorAnim = ui.Animation{
		Duration:  150 * time.Millisecond,
		Ease:      ui.EaseOut,
		Oklab:     true,
		NonMotion: true,
	}
)

// Shared-element match tokens for gliding active indicators across siblings.
type (
	railSelectionMatch       struct{}
	sideTabIndicatorMatch    struct{}
	cmdPaletteSelectionMatch struct{}
	memberSelectionMatch     struct{}
	policyModeMatch          struct{}
	profileScopeMatch        struct{}
)

// swarxApplyPressScale applies a paint-only spring press scale to buttons and
// interactive pills. Because AnimatePose runs in paint-only frames, press
// feedback stays at display refresh rate without triggering view rebuilds.
func swarxApplyPressScale(c *ui.Context, e ui.Element) {
	if c == nil || c.Preferences().ReduceMotion {
		return
	}
	pose := ui.Pose{Scale: 1}
	if e.Pressed() {
		pose.Scale = 0.965
	}
	e.AnimatePose(pose, swarxSpringPress)
}

// swarxApplyRowPress applies a subtle tactile press compression tailored for
// wide list rows (sidebar conversations, command palette items, member rows).
func swarxApplyRowPress(c *ui.Context, e ui.Element) {
	if c == nil || c.Preferences().ReduceMotion {
		return
	}
	pose := ui.Pose{Scale: 1}
	if e.Pressed() {
		pose.Scale = 0.988
	}
	e.AnimatePose(pose, swarxSpringPress)
}

// swarxApplyTilePose gives selectable cards, quick-launch tiles, and graph
// nodes a subtle hover lift and tactile press depression.
func swarxApplyTilePose(c *ui.Context, e ui.Element, interactive bool) {
	if c == nil || c.Preferences().ReduceMotion {
		return
	}
	pose := ui.Pose{Scale: 1}
	if interactive {
		switch {
		case e.Pressed():
			pose = ui.Pose{Y: 0.5, Scale: 0.97}
		case e.Hovered():
			pose = ui.Pose{Y: -1.5, Scale: 1.015}
		}
	}
	e.AnimatePose(pose, swarxSpringPress)
}

// swarxAnimateColor smoothly interpolates an element color in Oklab space.
func swarxAnimateColor(c *ui.Context, e ui.Element, key any, target ui.Color) ui.Color {
	if c == nil {
		return target
	}
	return e.AnimateColor(key, target, swarxColorAnim)
}

// swarxApplyEnterPose smoothly springs a newly mounted container from a starting
// pose into its resting state (even inside freshly created parents such as ui.Split),
// keeping visual transforms, hit-testing, and accessibility bounds in lockstep.
func swarxApplyEnterPose(c *ui.Context, e ui.Element, from ui.Pose, anim ui.Animation) {
	if c == nil || c.Preferences().ReduceMotion {
		return
	}
	entered := ui.Local(e, "swarx-entered", func() bool { return false })
	if !*entered {
		*entered = true
		e.Jump("swarx-enter-p", 1)
	}
	p := e.AnimateTo("swarx-enter-p", 0, anim)
	if p == 0 {
		return
	}
	if from.X != 0 || from.Y != 0 {
		e.Translate(from.X*p, from.Y*p)
	}
	if from.Scale != 0 && from.Scale != 1 {
		s := 1 + (from.Scale-1)*p
		e.Scale(s, s)
	}
	if from.Fade > 0 {
		op := max(float32(0), min(float32(1), 1-from.Fade*p))
		e.Opacity(op)
	}
}

// swarxRotateChevron rotates a right-pointing chevron icon smoothly between
// collapsed (0 deg) and expanded (90 deg).
func swarxRotateChevron(c *ui.Context, icon ui.Element, expanded bool) {
	deg := float32(0)
	if expanded {
		deg = 90
	}
	if c == nil || c.Preferences().ReduceMotion {
		if deg != 0 {
			icon.Rotate(deg)
		}
		return
	}
	icon.AnimatePose(ui.Pose{Rotate: deg}, swarxSpringSnap)
}

func swarxCardTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Animation:    &swarxSpringSmooth,
		ExitDuration: 150 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, Y: -6, Scale: 0.98},
		Exit:         &ui.Motion{Opacity: 0, Y: -4, Scale: 0.96},
	}
}

func swarxToastTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Position:     true,
		Animation:    &swarxSpringSnap,
		ExitDuration: 150 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, X: 24, Scale: 0.96},
		Exit:         &ui.Motion{Opacity: 0, X: 28, Scale: 0.96},
	}
}

func swarxBannerTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Animation:    &swarxSpringSmooth,
		ExitDuration: 140 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, Y: -5, Scale: 0.98},
		Exit:         &ui.Motion{Opacity: 0, Y: -5, Scale: 0.98},
	}
}

func swarxTabPaneTransition(dir float32) ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Animation:    &swarxSpringSmooth,
		ExitDuration: 120 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, X: dir * 12},
		Exit:         &ui.Motion{Opacity: 0, X: -dir * 10},
	}
}

func swarxPanelSlideInTransition(offsetX float32) ui.ElementTransition {
	return ui.ElementTransition{
		Colors:    true,
		Animation: &swarxSpringSmooth,
		Enter:     &ui.Motion{Opacity: 0, X: offsetX},
	}
}

func swarxInspectorSlideTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Animation:    &swarxSpringSmooth,
		ExitDuration: 170 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, X: 20},
		Exit:         &ui.Motion{Opacity: 0, X: 20},
	}
}

func swarxWorkerConsoleTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Animation:    &swarxSpringSmooth,
		ExitDuration: 150 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, X: 14},
		Exit:         &ui.Motion{Opacity: 0, X: 14},
	}
}

func swarxDockSlideUpTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Animation:    &swarxSpringSmooth,
		ExitDuration: 130 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, Y: 8},
		Exit:         &ui.Motion{Opacity: 0, Y: 8},
	}
}

func swarxAccordionTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Animation:    &swarxSpringSmooth,
		ExitDuration: 140 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, Y: -5},
		Exit:         &ui.Motion{Opacity: 0, Collapse: true},
	}
}

func swarxNumericTransition() ui.ContentTransition {
	return ui.ContentTransition{
		Numeric:   true,
		Animation: &swarxSpringSnap,
	}
}

func swarxModalBackdropTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Duration:     150 * time.Millisecond,
		ExitDuration: 130 * time.Millisecond,
		Ease:         ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0},
		Exit:         &ui.Motion{Opacity: 0},
	}
}

func swarxModalPanelTransition(c *ui.Context) ui.ElementTransition {
	if c != nil && c.Preferences().ReduceMotion {
		return swarxModalBackdropTransition()
	}
	return ui.ElementTransition{
		Colors:       true,
		Animation:    &swarxSpringModal,
		ExitDuration: 130 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, Y: 10, Scale: 0.96},
		Exit:         &ui.Motion{Opacity: 0, Y: 6, Scale: 0.97},
	}
}

func swarxPopoverTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Animation:    &swarxSpringModal,
		ExitDuration: 120 * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        &ui.Motion{Opacity: 0, Scale: 0.95, Y: -6, Flip: true},
		Exit:         &ui.Motion{Opacity: 0, Scale: 0.97, Y: -4, Flip: true},
	}
}
