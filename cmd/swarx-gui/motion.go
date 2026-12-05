package main

import (
	"time"

	"github.com/egoist/mygo/ui"
)

// Swarx motion system: tuned physics springs and paint-only GPU transforms.
var (
	swarxSpringPress  = ui.Animation{Spring: ui.SpringOptions{Duration: 190 * time.Millisecond, Bounce: 0.12}}
	swarxSpringSnap   = ui.Animation{Spring: ui.SpringOptions{Duration: 260 * time.Millisecond, Bounce: 0.10}}
	swarxSpringSmooth = ui.Animation{Spring: ui.SpringOptions{Duration: 290 * time.Millisecond, Bounce: 0}}
	swarxSpringModal  = ui.Animation{Spring: ui.SpringOptions{Duration: 270 * time.Millisecond, Bounce: 0.08}}
	swarxColorAnim    = ui.Animation{Duration: 150 * time.Millisecond, Ease: ui.EaseOut, Oklab: true, NonMotion: true}
)

type (
	railSelectionMatch       struct{}
	sideTabIndicatorMatch    struct{}
	cmdPaletteSelectionMatch struct{}
	memberSelectionMatch     struct{}
	policyModeMatch          struct{}
	profileScopeMatch        struct{}
)

func swarxApplyPressScaleValue(c *ui.Context, e ui.Element, pressedScale float32) {
	if c == nil || c.Preferences().ReduceMotion {
		return
	}
	pose := ui.Pose{Scale: 1}
	if e.Pressed() {
		pose.Scale = pressedScale
	}
	e.AnimatePose(pose, swarxSpringPress)
}

func swarxApplyPressScale(c *ui.Context, e ui.Element) { swarxApplyPressScaleValue(c, e, 0.965) }
func swarxApplyRowPress(c *ui.Context, e ui.Element)   { swarxApplyPressScaleValue(c, e, 0.988) }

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

func swarxAnimateColor(c *ui.Context, e ui.Element, key any, target ui.Color) ui.Color {
	if c == nil {
		return target
	}
	return e.AnimateColor(key, target, swarxColorAnim)
}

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

func swarxElemTransition(anim *ui.Animation, exitMs time.Duration, enter, exit *ui.Motion) ui.ElementTransition {
	return ui.ElementTransition{
		Colors:       true,
		Animation:    anim,
		ExitDuration: exitMs * time.Millisecond,
		ExitEase:     ui.EaseOut,
		Enter:        enter,
		Exit:         exit,
	}
}

func swarxCardTransition() ui.ElementTransition {
	return swarxElemTransition(&swarxSpringSmooth, 150, &ui.Motion{Opacity: 0, Y: -6, Scale: 0.98}, &ui.Motion{Opacity: 0, Y: -4, Scale: 0.96})
}

func swarxToastTransition() ui.ElementTransition {
	return ui.ElementTransition{
		Position: true, Animation: &swarxSpringSnap, ExitDuration: 150 * time.Millisecond, ExitEase: ui.EaseOut,
		Enter: &ui.Motion{Opacity: 0, X: 24, Scale: 0.96}, Exit: &ui.Motion{Opacity: 0, X: 28, Scale: 0.96},
	}
}

func swarxBannerTransition() ui.ElementTransition {
	m := &ui.Motion{Opacity: 0, Y: -5, Scale: 0.98}
	return swarxElemTransition(&swarxSpringSmooth, 140, m, m)
}

func swarxTabPaneTransition(dir float32) ui.ElementTransition {
	return swarxElemTransition(&swarxSpringSmooth, 120, &ui.Motion{Opacity: 0, X: dir * 12}, &ui.Motion{Opacity: 0, X: -dir * 10})
}

func swarxPanelSlideInTransition(offsetX float32) ui.ElementTransition {
	return ui.ElementTransition{Colors: true, Animation: &swarxSpringSmooth, Enter: &ui.Motion{Opacity: 0, X: offsetX}}
}

func swarxInspectorSlideTransition() ui.ElementTransition {
	m := &ui.Motion{Opacity: 0, X: 20}
	return swarxElemTransition(&swarxSpringSmooth, 170, m, m)
}

func swarxWorkerConsoleTransition() ui.ElementTransition {
	m := &ui.Motion{Opacity: 0, X: 14}
	return swarxElemTransition(&swarxSpringSmooth, 150, m, m)
}

func swarxDockSlideUpTransition() ui.ElementTransition {
	m := &ui.Motion{Opacity: 0, Y: 8}
	return swarxElemTransition(&swarxSpringSmooth, 130, m, m)
}

func swarxAccordionTransition() ui.ElementTransition {
	return swarxElemTransition(&swarxSpringSmooth, 140, &ui.Motion{Opacity: 0, Y: -5}, &ui.Motion{Opacity: 0, Collapse: true})
}

func swarxNumericTransition() ui.ContentTransition {
	return ui.ContentTransition{Numeric: true, Animation: &swarxSpringSnap}
}

func swarxModalBackdropTransition() ui.ElementTransition {
	fade := &ui.Motion{Opacity: 0}
	return ui.ElementTransition{Colors: true, Duration: 150 * time.Millisecond, ExitDuration: 130 * time.Millisecond, Ease: ui.EaseOut, Enter: fade, Exit: fade}
}

func swarxModalPanelTransition(c *ui.Context) ui.ElementTransition {
	if c != nil && c.Preferences().ReduceMotion {
		return swarxModalBackdropTransition()
	}
	return swarxElemTransition(&swarxSpringModal, 130, &ui.Motion{Opacity: 0, Y: 10, Scale: 0.96}, &ui.Motion{Opacity: 0, Y: 6, Scale: 0.97})
}

func swarxPopoverTransition() ui.ElementTransition {
	return swarxElemTransition(&swarxSpringModal, 120, &ui.Motion{Opacity: 0, Scale: 0.95, Y: -6, Flip: true}, &ui.Motion{Opacity: 0, Scale: 0.97, Y: -4, Flip: true})
}
