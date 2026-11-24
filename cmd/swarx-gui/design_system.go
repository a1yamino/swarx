package main

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"
)

const swarxHeaderHeight = 44

// swarxPalette holds derived semantic colors and hairlines for the active
// Swarx Light or Dark theme that sit alongside ui.Theme.
type swarxPalette struct {
	Dark          bool
	Hairline      ui.Color
	BorderStrong  ui.Color
	RailBg        ui.Color
	CardBg        ui.Color
	SurfaceSubtle ui.Color
	SelectionBg   ui.Color
	AccentTint    ui.Color
	DangerTint    ui.Color
	WarningTint   ui.Color
	SuccessTint   ui.Color
	AddedColor    ui.Color
	DeletedColor  ui.Color
}

var (
	iconSearch       = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/></svg>`))
	iconPlus         = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M12 5v14"/><path d="M5 12h14"/></svg>`))
	iconPanelRight   = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="4" width="18" height="16" rx="2"/><path d="M15 4v16"/></svg>`))
	iconChevronDown  = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="m6 9 6 6 6-6"/></svg>`))
	iconChevronRight = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="m9 6 6 6-6 6"/></svg>`))
	iconArrowLeft    = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M19 12H5"/><path d="m12 19-7-7 7-7"/></svg>`))
	iconMore         = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><circle cx="5" cy="12" r="1.25"/><circle cx="12" cy="12" r="1.25"/><circle cx="19" cy="12" r="1.25"/></svg>`))
	iconSliders      = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M4 7h10"/><path d="M18 7h2"/><circle cx="16" cy="7" r="2"/><path d="M4 17h4"/><path d="M12 17h8"/><circle cx="10" cy="17" r="2"/></svg>`))
	iconTerminal     = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="4" width="18" height="16" rx="2"/><path d="m7 10 3 3-3 3"/><path d="M13 16h4"/></svg>`))
	iconGitBranch    = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><circle cx="6" cy="6" r="2.5"/><circle cx="18" cy="8" r="2.5"/><circle cx="6" cy="18" r="2.5"/><path d="M6 8.5v7"/><path d="M18 10.5c0 4-3 5.5-12 5.5"/></svg>`))
	iconSettings     = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09a1.65 1.65 0 0 0-1-1.51 1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09a1.65 1.65 0 0 0 1.51-1 1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9c0 .66.39 1.26 1 1.51.31.13.65.19.99.19H21a2 2 0 1 1 0 4h-.09c-.66 0-1.26.39-1.51 1Z"/></svg>`))
	iconCheck        = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="m5 12.5 4.5 4.5L19 7.5"/></svg>`))
	iconAlert        = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M12 4 3 20h18L12 4Z"/><path d="M12 10v4.5"/><circle cx="12" cy="17.25" r="0.6" fill="currentColor"/></svg>`))
	iconSpark        = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="m12 3 1.9 5.1L19 10l-5.1 1.9L12 17l-1.9-5.1L5 10l5.1-1.9L12 3Z"/><path d="m19 15 .9 2.1L22 18l-2.1.9L19 21l-.9-2.1L16 18l2.1-.9L19 15Z"/></svg>`))
	iconRefresh      = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="M20 11a8 8 0 0 0-14.6-4.5L4 8"/><path d="M4 4v4h4"/><path d="M4 13a8 8 0 0 0 14.6 4.5L20 16"/><path d="M20 20v-4h-4"/></svg>`))
	iconClose        = ui.MustParseSVG([]byte(`<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.5" stroke-linecap="round" stroke-linejoin="round"><path d="m6 6 12 12"/><path d="M18 6 6 18"/></svg>`))
)

var (
	swarxLightTerminal = buildSwarxTerminalTheme(false)
	swarxDarkTerminal  = buildSwarxTerminalTheme(true)
)

func buildSwarxPalette(dark, vibrant bool) swarxPalette {
	if dark {
		railBg := ui.Hex("#16181D")
		if vibrant {
			railBg = ui.RGBA(22, 24, 29, 0.65)
		}
		accent := ui.Hex("#5B8DEF")
		danger := ui.Hex("#F87171")
		warning := ui.Hex("#FBBF24")
		success := ui.Hex("#34D399")
		return swarxPalette{
			Dark:          true,
			Hairline:      ui.RGBA(255, 255, 255, 0.08),
			BorderStrong:  ui.RGBA(255, 255, 255, 0.14),
			RailBg:        railBg,
			CardBg:        ui.Hex("#1B1D24"),
			SurfaceSubtle: ui.Hex("#171920"),
			SelectionBg:   accent.Alpha(0.15),
			AccentTint:    accent.Alpha(0.15),
			DangerTint:    danger.Alpha(0.15),
			WarningTint:   warning.Alpha(0.15),
			SuccessTint:   success.Alpha(0.15),
			AddedColor:    success,
			DeletedColor:  danger,
		}
	}

	railBg := ui.Hex("#F3F4F6")
	if vibrant {
		railBg = ui.RGBA(243, 244, 246, 0.70)
	}
	accent := ui.Hex("#3B6FE8")
	danger := ui.Hex("#DC2626")
	warning := ui.Hex("#B45309")
	success := ui.Hex("#15803D")
	return swarxPalette{
		Dark:          false,
		Hairline:      ui.RGBA(15, 23, 42, 0.08),
		BorderStrong:  ui.RGBA(15, 23, 42, 0.14),
		RailBg:        railBg,
		CardBg:        ui.Hex("#FFFFFF"),
		SurfaceSubtle: ui.Hex("#F5F6F8"),
		SelectionBg:   accent.Alpha(0.10),
		AccentTint:    accent.Alpha(0.10),
		DangerTint:    danger.Alpha(0.10),
		WarningTint:   warning.Alpha(0.10),
		SuccessTint:   success.Alpha(0.10),
		AddedColor:    success,
		DeletedColor:  danger,
	}
}

func swarxPaletteOf(c *ui.Context) swarxPalette {
	if c == nil {
		return buildSwarxPalette(false, false)
	}
	return buildSwarxPalette(c.Theme().Dark, c.Vibrancy() && !c.Preferences().ReduceTransparency)
}

func applySwarxTheme(c *ui.Context) swarxPalette {
	cur := c.Theme()
	dark := cur.Dark
	vibrant := c.Vibrancy() && !c.Preferences().ReduceTransparency

	th := *cur
	th.Dark = dark
	th.Radius = 8
	th.ScrollbarWidth = 5
	th.FocusRingWidth = 2
	th.FocusRingOffset = 1

	if dark {
		th.Background = ui.Hex("#111216")
		th.Surface = ui.Hex("#1B1D24")
		th.SurfaceHover = ui.Hex("#232630")
		th.SurfacePressed = ui.Hex("#2B2F3B")
		th.Border = ui.RGBA(255, 255, 255, 0.08)
		th.Text = ui.Hex("#F1F3F5")
		th.TextMuted = ui.Hex("#8E929E")
		th.Accent = ui.Hex("#5B8DEF")
		th.AccentHover = ui.Hex("#74A0F7")
		th.AccentPressed = ui.Hex("#4578DC")
		th.AccentText = ui.Hex("#FFFFFF")
		th.Danger = ui.Hex("#F87171")
		th.Warning = ui.Hex("#FBBF24")
		th.Success = ui.Hex("#34D399")
		th.Selection = ui.RGBA(91, 141, 239, 0.34)
		th.Focus = ui.RGBA(116, 160, 247, 0.55)
		th.Scrollbar = ui.RGBA(255, 255, 255, 0.24)
		th.Inverse = ui.Hex("#F1F3F5")
		th.InverseText = ui.Hex("#111216")
	} else {
		th.Background = ui.Hex("#FAFAFB")
		th.Surface = ui.Hex("#FFFFFF")
		th.SurfaceHover = ui.Hex("#ECEEF2")
		th.SurfacePressed = ui.Hex("#E2E5EB")
		th.Border = ui.RGBA(15, 23, 42, 0.08)
		th.Text = ui.Hex("#14151A")
		th.TextMuted = ui.Hex("#6B7280")
		th.Accent = ui.Hex("#3B6FE8")
		th.AccentHover = ui.Hex("#2E5ED3")
		th.AccentPressed = ui.Hex("#244DB8")
		th.AccentText = ui.Hex("#FFFFFF")
		th.Danger = ui.Hex("#DC2626")
		th.Warning = ui.Hex("#B45309")
		th.Success = ui.Hex("#15803D")
		th.Selection = ui.RGBA(59, 111, 232, 0.20)
		th.Focus = ui.RGBA(59, 111, 232, 0.50)
		th.Scrollbar = ui.RGBA(15, 23, 42, 0.22)
		th.Inverse = ui.Hex("#14151A")
		th.InverseText = ui.Hex("#FAFAFB")
	}

	c.SetTheme(&th)
	if vibrant {
		c.Root().Background(ui.Transparent)
	}
	return buildSwarxPalette(dark, vibrant)
}

func swarxHeaderBar(c *ui.Context, p swarxPalette, children func()) ui.Element {
	row := ui.Row(c).
		Height(swarxHeaderHeight).
		Padding(0, 12).
		Gap(8).
		AlignItems(ui.Center).
		FillWidth().
		BorderWidth(0, 0, 1, 0).
		BorderColor(p.Hairline).
		DragWindow()
	if children != nil {
		row.Children(children)
	}
	return row
}

func swarxGhostButton(c *ui.Context, p swarxPalette, label string, active bool) ui.Element {
	t := c.Theme()
	b := ui.ButtonBase(c).Padding(5, 10).Gap(6).Radius(6)
	if label != "" {
		b.Label(label)
	}
	bg := ui.Transparent
	fg := t.TextMuted
	switch {
	case active:
		bg = p.AccentTint
		fg = t.Accent
	case b.Pressed():
		bg = t.SurfacePressed
		fg = t.Text
	case b.Hovered():
		bg = t.SurfaceHover
		fg = t.Text
	}
	b.Background(bg).TextColor(fg)
	if label != "" {
		b.Children(func() {
			ui.Text(c, label).FontSize(12).SingleLine().TextColor(fg)
		})
	}
	return b
}

func swarxIconButton(c *ui.Context, p swarxPalette, icon *ui.SVG, size float32, tooltipOrLabel string, active bool) ui.Element {
	t := c.Theme()
	if size <= 0 {
		size = 28
	}
	b := ui.ButtonBase(c).Size(size, size).Justify(ui.Center).AlignItems(ui.Center).Radius(6)
	if tooltipOrLabel != "" {
		b.Label(tooltipOrLabel).Tooltip(tooltipOrLabel)
	}
	bg := ui.Transparent
	fg := t.TextMuted
	switch {
	case active:
		bg = p.AccentTint
		fg = t.Accent
	case b.Pressed():
		bg = t.SurfacePressed
		fg = t.Text
	case b.Hovered():
		bg = t.SurfaceHover
		fg = t.Text
	}
	b.Background(bg).TextColor(fg)
	if icon != nil {
		iconSize := float32(15)
		if size < 24 {
			iconSize = max(12, size-8)
		}
		b.Children(func() {
			ui.Icon(c, icon).FontSize(iconSize).TextColor(fg)
		})
	}
	return b
}

func swarxPill(c *ui.Context, text string, fg, bg ui.Color) ui.Element {
	pill := ui.Row(c).AlignItems(ui.Center).Padding(2, 8).Radius(999).Background(bg).Shrink(0)
	pill.Children(func() {
		ui.Text(c, text).FontSize(11).FontWeight(500).SingleLine().TextColor(fg)
	})
	return pill
}

func swarxStatusDot(c *ui.Context, color ui.Color) ui.Element {
	return ui.Box(c).Size(7, 7).Radius(999).Background(color).Shrink(0)
}

func swarxCard(c *ui.Context, p swarxPalette) ui.Element {
	return ui.Column(c).
		Padding(12).
		Radius(10).
		Gap(8).
		FillWidth().
		Background(p.CardBg).
		Border(1, p.Hairline)
}

func swarxSectionLabel(c *ui.Context, text string) ui.Element {
	return ui.Text(c, text).
		FontSize(11).
		FontWeight(600).
		TextColor(c.Theme().TextMuted).
		SingleLine()
}

func swarxEmptyState(c *ui.Context, p swarxPalette, icon *ui.SVG, title, subtitle string, actions func()) ui.Element {
	t := c.Theme()
	box := ui.Column(c).Grow(1).FillWidth().Padding(24).Gap(10).AlignItems(ui.Center).Justify(ui.Center)
	box.Children(func() {
		if icon != nil {
			ui.Box(c).
				Size(40, 40).
				Radius(10).
				Background(p.SurfaceSubtle).
				Border(1, p.Hairline).
				AlignItems(ui.Center).
				Justify(ui.Center).
				Children(func() {
					ui.Icon(c, icon).FontSize(20).TextColor(t.TextMuted)
				})
		}
		if title != "" {
			ui.Text(c, title).FontSize(14).FontWeight(600).TextColor(t.Text)
		}
		if subtitle != "" {
			ui.Text(c, subtitle).FontSize(12).TextColor(t.TextMuted).Wrap()
		}
		if actions != nil {
			ui.Row(c).Padding(4, 0, 0, 0).Gap(8).AlignItems(ui.Center).Children(actions)
		}
	})
	return box
}

func shortenHomePath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return trimmed
	}
	home = filepath.Clean(home)
	clean := filepath.Clean(trimmed)
	if clean == home {
		return "~"
	}
	sep := string(filepath.Separator)
	if strings.HasPrefix(clean, home+sep) {
		return "~" + clean[len(home):]
	}
	return trimmed
}

func swarxMarkdownTheme(t *ui.Theme, p swarxPalette) *markdown.Theme {
	if t == nil {
		return nil
	}
	th := markdown.DefaultTheme(t)
	th.Text = t.Text
	th.Muted = t.TextMuted
	th.Link = t.Accent
	th.Strong = t.Text
	th.Code = t.Text
	th.CodeBackground = p.SurfaceSubtle
	th.QuoteBar = p.BorderStrong
	th.QuoteText = t.TextMuted
	th.Rule = p.Hairline
	th.CodeBlockBackground = p.SurfaceSubtle
	th.CodeBlockBorder = p.Hairline
	th.CodeBlockRadius = 8
	th.TableBorder = p.Hairline
	th.TableHeader = p.SurfaceSubtle
	return th
}

func buildSwarxTerminalTheme(dark bool) *terminal.Theme {
	if dark {
		th := *terminal.DarkTheme()
		th.Background = ui.Hex("#111216")
		th.Foreground = ui.Hex("#F1F3F5")
		th.Cursor = ui.Hex("#5B8DEF")
		th.CursorText = ui.Hex("#FFFFFF")
		th.Selection = ui.RGBA(91, 141, 239, 0.30)
		return &th
	}
	th := *terminal.LightTheme()
	th.Background = ui.Hex("#FAFAFB")
	th.Foreground = ui.Hex("#14151A")
	th.Cursor = ui.Hex("#3B6FE8")
	th.CursorText = ui.Hex("#FFFFFF")
	th.Selection = ui.RGBA(59, 111, 232, 0.18)
	return &th
}

func swarxTerminalTheme(t *ui.Theme, _ swarxPalette) *terminal.Theme {
	if t != nil && t.Dark {
		return swarxDarkTerminal
	}
	return swarxLightTerminal
}
