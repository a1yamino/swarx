package main

import (
	"cmp"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/egoist/mygo/plugins/glass"
	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/markdown"

	"github.com/a1yamino/swarx/internal/protocol"
)

const swarxHeaderHeight = 30

// swarxLEDState represents the optical LED indicator state.
type swarxLEDState uint8

const (
	ledHollow swarxLEDState = iota
	ledRunning
	ledAttention
	ledRedline
)

// swarxPalette holds derived B1 Dark / B1 Light semantic colors and surface tokens.
type swarxPalette struct {
	Dark            bool
	Hairline        ui.Color
	BorderStrong    ui.Color
	InspectorBg     ui.Color
	CardBg          ui.Color
	GlassBg         ui.Color
	SurfaceSubtle   ui.Color
	SelectionBg     ui.Color
	AccentTint      ui.Color
	DangerTint      ui.Color
	WarningTint     ui.Color
	SuccessTint     ui.Color
	AddedColor      ui.Color
	DeletedColor    ui.Color
	DiffAddedBg     ui.Color
	DiffDeletedBg   ui.Color
	SpecularRimFrom ui.Color
	SpecularRimTo   ui.Color
	PrimaryBtnBg    ui.Color
	PrimaryBtnHover ui.Color
	PrimaryBtnFg    ui.Color
	ActiveSegmentBg ui.Color
	ActiveSegmentFg ui.Color
	GraphActive     ui.Color
	LEDRunning      ui.Color
	LEDAttention    ui.Color
	LEDRedline      ui.Color
	TabIdle         ui.Color
	TabWorking      ui.Color
	TabWaiting      ui.Color
	TabError        ui.Color
}

type swarxColorScheme struct {
	bg, surface, text, textMuted                         ui.Color
	surfHover, surfPress, vibHover, vibPress             ui.Color
	accent, accentHover, accentPress, accentText         ui.Color
	danger, warning, success                             ui.Color
	selection, termSelection, focus, scrollbar           ui.Color
	hairline, borderStrong                               ui.Color
	inspectorBg, vibInspectorBg, cardBg, vibCardBg       ui.Color
	glassBg, vibGlassBg, subtle, vibSubtle, sel, vibSel  ui.Color
	diffAddedBg, diffDeletedBg, rimFrom, rimTo           ui.Color
	primaryBg, primaryHover, primaryFg, segBg, segFg     ui.Color
	tabIdle, tabWorking, tabWaiting, tabError            ui.Color
	accentAlpha, semanticAlpha                           float32
}

var swarxSchemes = map[bool]swarxColorScheme{
	true: {
		bg: ui.Hex("#0D0F12"), surface: ui.Hex("#181B20"), text: ui.Hex("#ECEEF2"), textMuted: ui.Hex("#8A909E"),
		surfHover: ui.Hex("#1F232B"), surfPress: ui.Hex("#272C36"), vibHover: ui.RGBA(255, 255, 255, 0.075), vibPress: ui.RGBA(255, 255, 255, 0.12),
		accent: ui.Hex("#7EB3FF"), accentHover: ui.Hex("#97C2FF"), accentPress: ui.Hex("#639FEF"), accentText: ui.Hex("#0D0F12"),
		danger: ui.Hex("#F87171"), warning: ui.Hex("#FBBF24"), success: ui.Hex("#34D399"),
		selection: ui.RGBA(126, 179, 255, 0.30), termSelection: ui.RGBA(126, 179, 255, 0.28), focus: ui.RGBA(126, 179, 255, 0.55), scrollbar: ui.RGBA(255, 255, 255, 0.20),
		hairline: ui.RGBA(255, 255, 255, 0.09), borderStrong: ui.RGBA(255, 255, 255, 0.16),
		inspectorBg: ui.Hex("#121418"), vibInspectorBg: ui.RGBA(14, 16, 20, 0.44),
		cardBg: ui.Hex("#181B20"), vibCardBg: ui.RGBA(28, 32, 40, 0.68),
		glassBg: ui.Hex("#181B20"), vibGlassBg: ui.RGBA(24, 28, 35, 0.72),
		subtle: ui.Hex("#15181D"), vibSubtle: ui.RGBA(255, 255, 255, 0.055),
		sel: ui.Hex("#272C36"), vibSel: ui.RGBA(255, 255, 255, 0.12),
		diffAddedBg: ui.RGBA(52, 211, 153, 0.10), diffDeletedBg: ui.RGBA(248, 113, 113, 0.10),
		rimFrom: ui.RGBA(255, 255, 255, 0.24), rimTo: ui.RGBA(255, 255, 255, 0.06),
		primaryBg: ui.Hex("#EEF1F5"), primaryHover: ui.Hex("#FFFFFF"), primaryFg: ui.Hex("#0D0F12"),
		segBg: ui.Hex("#D4D6DA"), segFg: ui.Hex("#0D0F12"),
		tabIdle: ui.Hex("#60A5FA"), tabWorking: ui.Hex("#34D399"), tabWaiting: ui.Hex("#FBBF24"), tabError: ui.Hex("#F87171"),
		accentAlpha: 0.15, semanticAlpha: 0.14,
	},
	false: {
		bg: ui.Hex("#F7F8FA"), surface: ui.Hex("#FFFFFF"), text: ui.Hex("#14161A"), textMuted: ui.Hex("#646B78"),
		surfHover: ui.Hex("#E3E6EC"), surfPress: ui.Hex("#D8DCE4"), vibHover: ui.RGBA(15, 23, 42, 0.055), vibPress: ui.RGBA(15, 23, 42, 0.095),
		accent: ui.Hex("#2563EB"), accentHover: ui.Hex("#1D4ED8"), accentPress: ui.Hex("#1E40AF"), accentText: ui.Hex("#FFFFFF"),
		danger: ui.Hex("#DC2626"), warning: ui.Hex("#D97706"), success: ui.Hex("#15803D"),
		selection: ui.RGBA(37, 99, 235, 0.18), termSelection: ui.RGBA(37, 99, 235, 0.18), focus: ui.RGBA(37, 99, 235, 0.50), scrollbar: ui.RGBA(15, 23, 42, 0.20),
		hairline: ui.RGBA(15, 23, 42, 0.08), borderStrong: ui.RGBA(15, 23, 42, 0.14),
		inspectorBg: ui.Hex("#F0F2F5"), vibInspectorBg: ui.RGBA(240, 242, 245, 0.48),
		cardBg: ui.Hex("#FFFFFF"), vibCardBg: ui.RGBA(255, 255, 255, 0.78),
		glassBg: ui.Hex("#FFFFFF"), vibGlassBg: ui.RGBA(255, 255, 255, 0.78),
		subtle: ui.Hex("#E7EAEF"), vibSubtle: ui.RGBA(15, 23, 42, 0.045),
		sel: ui.Hex("#DCE1EA"), vibSel: ui.RGBA(15, 23, 42, 0.08),
		diffAddedBg: ui.Hex("#E6F4EE"), diffDeletedBg: ui.Hex("#FCECED"),
		rimFrom: ui.RGBA(255, 255, 255, 0.92), rimTo: ui.RGBA(255, 255, 255, 0.32),
		primaryBg: ui.Hex("#14161A"), primaryHover: ui.Hex("#23272F"), primaryFg: ui.Hex("#FFFFFF"),
		segBg: ui.Hex("#14161A"), segFg: ui.Hex("#FFFFFF"),
		tabIdle: ui.Hex("#2563EB"), tabWorking: ui.Hex("#16A34A"), tabWaiting: ui.Hex("#D97706"), tabError: ui.Hex("#DC2626"),
		accentAlpha: 0.11, semanticAlpha: 0.11,
	},
}

var (
	iconSearch       = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><circle cx="11" cy="11" r="7"/><path d="m20 20-3.5-3.5"/></svg>`))
	iconPlus         = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M12 5v14"/><path d="M5 12h14"/></svg>`))
	iconChevronDown  = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="m6 9 6 6 6-6"/></svg>`))
	iconChevronRight = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="m9 18 6-6-6-6"/></svg>`))
	iconChevronLeft  = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="m15 18-6-6 6-6"/></svg>`))
	iconArrowLeft    = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M19 12H5"/><path d="m12 19-7-7 7-7"/></svg>`))
	iconMore         = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><circle cx="5" cy="12" r="1.25"/><circle cx="12" cy="12" r="1.25"/><circle cx="19" cy="12" r="1.25"/></svg>`))
	iconSliders      = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M4 7h10"/><path d="M18 7h2"/><circle cx="16" cy="7" r="2"/><path d="M4 17h4"/><path d="M12 17h8"/><circle cx="10" cy="17" r="2"/></svg>`))
	iconTerminal     = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><rect x="3" y="4" width="18" height="16" rx="2"/><path d="m7 10 3 3-3 3"/><path d="M13 16h4"/></svg>`))
	iconGitBranch    = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><circle cx="6" cy="6" r="2.5"/><circle cx="18" cy="8" r="2.5"/><circle cx="6" cy="18" r="2.5"/><path d="M6 8.5v7"/><path d="M18 10.5c0 4-3 5.5-12 5.5"/></svg>`))
	iconGitMerge     = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><circle cx="18" cy="18" r="3"/><circle cx="6" cy="6" r="3"/><path d="M6 21V9a9 9 0 0 0 9 9"/></svg>`))
	iconSettings     = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><circle cx="12" cy="12" r="3"/><path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09a1.65 1.65 0 0 0-1-1.51 1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09a1.65 1.65 0 0 0 1.51-1 1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9c0 .66.39 1.26 1 1.51.31.13.65.19.99.19H21a2 2 0 1 1 0 4h-.09c-.66 0-1.26.39-1.51 1Z"/></svg>`))
	iconCheck        = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M20 6 9 17l-5-5"/></svg>`))
	iconAlert        = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M12 4 3 20h18L12 4Z"/><path d="M12 10v4.5"/><circle cx="12" cy="17.25" r="0.6" fill="currentColor"/></svg>`))
	iconRefresh      = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M3 12a9 9 0 1 0 9-9 9.75 9.75 0 0 0-6.74 2.74L3 8"/><path d="M3 3v5h5"/></svg>`))
	iconClose        = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M18 6 6 18"/><path d="m6 6 12 12"/></svg>`))
	iconFolder       = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M20 20a2 2 0 0 0 2-2V8a2 2 0 0 0-2-2h-7.9a2 2 0 0 1-1.69-.9L9.6 3.9A2 2 0 0 0 7.93 3H4a2 2 0 0 0-2 2v13a2 2 0 0 0 2 2Z"/></svg>`))
	iconSend         = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M14.536 21.686a.5.5 0 0 0 .937-.024l6.5-19a.496.496 0 0 0-.635-.635l-19 6.5a.5.5 0 0 0-.024.937l7.93 3.18a2 2 0 0 1 1.112 1.11z"/><path d="m21.854 2.147-10.94 10.939"/></svg>`))
	iconShieldCheck  = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M20 13c0 5-3.5 7.5-7.66 8.95a1 1 0 0 1-.67-.01C7.5 20.5 4 18 4 13V6a1 1 0 0 1 1-1c2 0 4.5-1.2 6.24-2.72a1.17 1.17 0 0 1 1.52 0C14.51 3.81 17 5 19 5a1 1 0 0 1 1 1z"/><path d="m9 12 2 2 4-4"/></svg>`))
	iconMaximize     = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M15 3h6v6"/><path d="m21 3-7 7"/><path d="m3 21 7-7"/><path d="M9 21H3v-6"/></svg>`))
	iconExternal     = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M15 3h6v6"/><path d="M10 14 21 3"/><path d="M18 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V8a2 2 0 0 1 2-2h6"/></svg>`))
	iconStopSquare   = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><rect width="14" height="14" x="5" y="5" rx="2"/></svg>`))
	iconSwitch       = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M8 3 4 7l4 4"/><path d="M4 7h16"/><path d="m16 21 4-4-4-4"/><path d="M20 17H4"/></svg>`))

	iconTabBoard   = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M22 17a2 2 0 0 1-2 2H6.828a2 2 0 0 0-1.414.586l-2.202 2.202A.71.71 0 0 1 2 21.286V5a2 2 0 0 1 2-2h16a2 2 0 0 1 2 2z"/></svg>`))
	iconTabGraph   = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><circle cx="18" cy="5" r="3"/><circle cx="6" cy="12" r="3"/><circle cx="18" cy="19" r="3"/><line x1="8.59" x2="15.42" y1="13.51" y2="17.49"/><line x1="15.41" x2="8.59" y1="6.51" y2="10.49"/></svg>`))
	iconTabMembers = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="M16 21v-2a4 4 0 0 0-4-4H6a4 4 0 0 0-4 4v2"/><path d="M16 3.128a4 4 0 0 1 0 7.744"/><path d="M22 21v-2a4 4 0 0 0-3-3.87"/><circle cx="9" cy="7" r="4"/></svg>`))
	iconTabDiff    = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.6" stroke-linecap="round" stroke-linejoin="round"><path d="m18 16 4-4-4-4"/><path d="m6 8-4 4 4 4"/><path d="m14.5 4-5 16"/></svg>`))

	iconAgentAGY    = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="currentColor" fill-rule="evenodd"><path d="M21.751 22.607c1.34 1.005 3.35.335 1.508-1.508C17.73 15.74 18.904 1 12.037 1 5.17 1 6.342 15.74.815 21.1c-2.01 2.009.167 2.511 1.507 1.506 5.192-3.517 4.857-9.714 9.715-9.714 4.857 0 4.522 6.197 9.714 9.715z"/></svg>`))
	iconAgentCodex  = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="currentColor" fill-rule="evenodd"><path clip-rule="evenodd" d="M8.086.457a6.105 6.105 0 013.046-.415c1.333.153 2.521.72 3.564 1.7a.117.117 0 00.107.029c1.408-.346 2.762-.224 4.061.366l.063.03.154.076c1.357.703 2.33 1.77 2.918 3.198.278.679.418 1.388.421 2.126a5.655 5.655 0 01-.18 1.631.167.167 0 00.04.155 5.982 5.982 0 011.578 2.891c.385 1.901-.01 3.615-1.183 5.14l-.182.22a6.063 6.063 0 01-2.934 1.851.162.162 0 00-.108.102c-.255.736-.511 1.364-.987 1.992-1.199 1.582-2.962 2.462-4.948 2.451-1.583-.008-2.986-.587-4.21-1.736a.145.145 0 00-.14-.032c-.518.167-1.04.191-1.604.185a5.924 5.924 0 01-2.595-.622 6.058 6.058 0 01-2.146-1.781c-.203-.269-.404-.522-.551-.821a7.74 7.74 0 01-.495-1.283 6.11 6.11 0 01-.017-3.064.166.166 0 00.008-.074.115.115 0 00-.037-.064 5.958 5.958 0 01-1.38-2.202 5.196 5.196 0 01-.333-1.589 6.915 6.915 0 01.188-2.132c.45-1.484 1.309-2.648 2.577-3.493.282-.188.55-.334.802-.438.286-.12.573-.22.861-.304a.129.129 0 00.087-.087A6.016 6.016 0 015.635 2.31C6.315 1.464 7.132.846 8.086.457zm-.804 7.85a.848.848 0 00-1.473.842l1.694 2.965-1.688 2.848a.849.849 0 001.46.864l1.94-3.272a.849.849 0 00.007-.854l-1.94-3.393zm5.446 6.24a.849.849 0 000 1.695h4.848a.849.849 0 000-1.696h-4.848z"/></svg>`))
	iconAgentClaude = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="currentColor" fill-rule="evenodd"><path d="M4.709 15.955l4.72-2.647.08-.23-.08-.128H9.2l-.79-.048-2.698-.073-2.339-.097-2.266-.122-.571-.121L0 11.784l.055-.352.48-.321.686.06 1.52.103 2.278.158 1.652.097 2.449.255h.389l.055-.157-.134-.098-.103-.097-2.358-1.596-2.552-1.688-1.336-.972-.724-.491-.364-.462-.158-1.008.656-.722.881.06.225.061.893.686 1.908 1.476 2.491 1.833.365.304.145-.103.019-.073-.164-.274-1.355-2.446-1.446-2.49-.644-1.032-.17-.619a2.97 2.97 0 01-.104-.729L6.283.134 6.696 0l.996.134.42.364.62 1.414 1.002 2.229 1.555 3.03.456.898.243.832.091.255h.158V9.01l.128-1.706.237-2.095.23-2.695.08-.76.376-.91.747-.492.584.28.48.685-.067.444-.286 1.851-.559 2.903-.364 1.942h.212l.243-.242.985-1.306 1.652-2.064.73-.82.85-.904.547-.431h1.033l.76 1.129-.34 1.166-1.064 1.347-.881 1.142-1.264 1.7-.79 1.36.073.11.188-.02 2.856-.606 1.543-.28 1.841-.315.833.388.091.395-.328.807-1.969.486-2.309.462-3.439.813-.042.03.049.061 1.549.146.662.036h1.622l3.02.225.79.522.474.638-.079.485-1.215.62-1.64-.389-3.829-.91-1.312-.329h-.182v.11l1.093 1.068 2.006 1.81 2.509 2.33.127.578-.322.455-.34-.049-2.205-1.657-.851-.747-1.926-1.62h-.128v.17l.444.649 2.345 3.521.122 1.08-.17.353-.608.213-.668-.122-1.374-1.925-1.415-2.167-1.143-1.943-.14.08-.674 7.254-.316.37-.729.28-.607-.461-.322-.747.322-1.476.389-1.924.315-1.53.286-1.9.17-.632-.012-.042-.14.018-1.434 1.967-2.18 2.945-1.726 1.845-.414.164-.717-.37.067-.662.401-.589 2.388-3.036 1.44-1.882.93-1.086-.006-.158h-.055L4.132 18.56l-1.13.146-.487-.456.061-.746.231-.243 1.908-1.312-.006.006z"/></svg>`))
	iconAgentPi     = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2.4" stroke-linecap="round"><path d="M3 9c1-2 2.5-3 5-3h13M9 6c0 6-1 10-3 13M16 6v9c0 2.5 1 4 3.5 4"/></svg>`))
	iconAgentShell  = iconTerminal
	iconSwarxHive   = ui.MustParseSVG([]byte(`<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round"><path d="M12 2.55 16.68 5.25v5.4l4.67 2.7v5.4l-4.67 2.7L12 18.75l-4.68 2.7-4.67-2.7v-5.4l4.67-2.7v-5.4Z"/><path d="M7.32 10.65 12 13.35l4.68-2.7"/><path d="M12 13.35v5.4"/></svg>`))

	swarxLightTerminal = buildSwarxTerminalTheme(false)
	swarxDarkTerminal  = buildSwarxTerminalTheme(true)
)

func agentIconFor(agentOrCmd string) *ui.SVG {
	s := strings.ToLower(strings.TrimSpace(agentOrCmd))
	if fields := strings.Fields(s); len(fields) > 0 {
		s = filepath.Base(fields[0])
	}
	switch s {
	case "agy", "antigravity":
		return iconAgentAGY
	case "codex", "codex-acp", "openai":
		return iconAgentCodex
	case "pi", "pi-acp":
		return iconAgentPi
	case "claude", "claude-code", "claude-code-acp":
		return iconAgentClaude
	case "", "shell", "终端", "sh", "zsh", "bash", "fish":
		return iconAgentShell
	default:
		return iconSwarxHive
	}
}

func pickColor(cond bool, a, b ui.Color) ui.Color {
	if cond {
		return a
	}
	return b
}

func buildSwarxPalette(dark, vibrant bool) swarxPalette {
	sc := swarxSchemes[dark]
	dangerAlpha := sc.semanticAlpha
	if !dark {
		dangerAlpha = 0.10
	}
	return swarxPalette{
		Dark:            dark,
		Hairline:        sc.hairline,
		BorderStrong:    sc.borderStrong,
		InspectorBg:     pickColor(vibrant, sc.vibInspectorBg, sc.inspectorBg),
		CardBg:          pickColor(vibrant, sc.vibCardBg, sc.cardBg),
		GlassBg:         pickColor(vibrant, sc.vibGlassBg, sc.glassBg),
		SurfaceSubtle:   pickColor(vibrant, sc.vibSubtle, sc.subtle),
		SelectionBg:     pickColor(vibrant, sc.vibSel, sc.sel),
		AccentTint:      sc.accent.Alpha(sc.accentAlpha),
		DangerTint:      sc.danger.Alpha(dangerAlpha),
		WarningTint:     sc.warning.Alpha(sc.semanticAlpha),
		SuccessTint:     sc.success.Alpha(sc.semanticAlpha),
		AddedColor:      sc.success,
		DeletedColor:    sc.danger,
		DiffAddedBg:     sc.diffAddedBg,
		DiffDeletedBg:   sc.diffDeletedBg,
		SpecularRimFrom: sc.rimFrom,
		SpecularRimTo:   sc.rimTo,
		PrimaryBtnBg:    sc.primaryBg,
		PrimaryBtnHover: sc.primaryHover,
		PrimaryBtnFg:    sc.primaryFg,
		ActiveSegmentBg: sc.segBg,
		ActiveSegmentFg: sc.segFg,
		GraphActive:     sc.accent,
		LEDRunning:      sc.success,
		LEDAttention:    sc.warning,
		LEDRedline:      sc.danger,
		TabIdle:         sc.tabIdle,
		TabWorking:      sc.tabWorking,
		TabWaiting:      sc.tabWaiting,
		TabError:        sc.tabError,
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
	sc := swarxSchemes[dark]

	th := *cur
	th.Dark, th.Radius, th.ScrollbarWidth, th.FocusRingWidth, th.FocusRingOffset = dark, 8, 4, 2, 1
	th.Background, th.Surface = sc.bg, sc.surface
	th.SurfaceHover = pickColor(vibrant, sc.vibHover, sc.surfHover)
	th.SurfacePressed = pickColor(vibrant, sc.vibPress, sc.surfPress)
	th.Border, th.Text, th.TextMuted = sc.hairline, sc.text, sc.textMuted
	th.Accent, th.AccentHover, th.AccentPressed, th.AccentText = sc.accent, sc.accentHover, sc.accentPress, sc.accentText
	th.Danger, th.Warning, th.Success = sc.danger, sc.warning, sc.success
	th.Selection, th.Focus, th.Scrollbar = sc.selection, sc.focus, sc.scrollbar
	th.Inverse, th.InverseText = sc.primaryBg, sc.primaryFg

	c.SetTheme(&th)
	if vibrant {
		c.Root().Background(ui.Transparent)
	}
	return buildSwarxPalette(dark, vibrant)
}

func swarxHeaderBar(c *ui.Context, _ swarxPalette, children func()) ui.Element {
	row := ui.Row(c).Height(swarxHeaderHeight).Padding(0, 10).Gap(6).AlignItems(ui.Center).FillWidth().Shrink(0).DragWindow()
	if children != nil {
		row.Children(children)
	}
	return row
}

func swarxGhostButtonColors(c *ui.Context, p swarxPalette, b ui.Element, active bool) ui.Color {
	t := c.Theme()
	bg, fg := ui.Transparent, t.TextMuted
	switch {
	case active:
		bg, fg = p.SelectionBg, t.Text
	case b.Pressed():
		bg, fg = t.SurfacePressed, t.Text
	case b.Hovered():
		bg, fg = t.SurfaceHover, t.Text
	}
	bg = swarxAnimateColor(c, b, "bg", bg)
	fg = swarxAnimateColor(c, b, "fg", fg)
	b.Background(bg).TextColor(fg)
	swarxApplyPressScale(c, b)
	return fg
}

func swarxGhostButton(c *ui.Context, p swarxPalette, label string, active bool, disabled ...bool) ui.Element {
	b := ui.ButtonBase(c).Padding(4, 9).Gap(5).Radius(6)
	if len(disabled) > 0 && disabled[0] {
		b.Disabled(true)
	}
	if label != "" {
		b.Label(label)
	}
	fg := swarxGhostButtonColors(c, p, b, active)
	if label != "" {
		b.Children(func() { ui.Text(c, label).FontSize(11).FontWeight(500).SingleLine().TextColor(fg) })
	}
	return b
}

func swarxPrimaryButton(c *ui.Context, p swarxPalette, label string, disabled ...bool) ui.Element {
	shadowAlpha := float32(0.16)
	if p.Dark {
		shadowAlpha = 0.34
	}
	return swarxFilledButton(c, label, p.PrimaryBtnFg, p.PrimaryBtnBg, p.PrimaryBtnHover, ui.RGBA(0, 0, 0, shadowAlpha), disabled)
}

func swarxDangerButton(c *ui.Context, p swarxPalette, label string, disabled ...bool) ui.Element {
	danger := c.Theme().Danger
	return swarxFilledButton(c, label, pickColor(p.Dark, ui.Hex("#0D0F12"), ui.Hex("#FFFFFF")), danger, danger.Alpha(0.92), danger.Alpha(0.28), disabled)
}

func swarxFilledButton(c *ui.Context, label string, fg, bg, hover, shadow ui.Color, disabled []bool) ui.Element {
	b := ui.ButtonBase(c).Padding(5, 11).Gap(5).Radius(7).Shrink(0)
	if len(disabled) > 0 && disabled[0] {
		b.Disabled(true)
	}
	if label != "" {
		b.Label(label)
	}
	if b.Pressed() {
		bg = bg.Alpha(0.84)
	} else if b.Hovered() {
		bg = hover
	}
	b.Background(swarxAnimateColor(c, b, "bg", bg)).TextColor(fg)
	if !b.Hovered() || b.Pressed() {
		shadow = ui.Transparent
	}
	if sh := swarxAnimateColor(c, b, "shadow", shadow); sh.A > 0 {
		b.Shadow(0, 3, 10, 0, sh)
	}
	swarxApplyPressScale(c, b)
	if label != "" {
		b.Children(func() { ui.Text(c, label).FontSize(11).FontWeight(600).SingleLine().TextColor(fg) })
	}
	return b
}

func swarxSecondaryButton(c *ui.Context, p swarxPalette, label string, disabled ...bool) ui.Element {
	t := c.Theme()
	b := ui.ButtonBase(c).Padding(5, 10).Gap(5).Radius(7).Shrink(0)
	if len(disabled) > 0 && disabled[0] {
		b.Disabled(true)
	}
	if label != "" {
		b.Label(label)
	}
	bg, border, fg := p.SurfaceSubtle, p.BorderStrong, t.Text
	if b.Pressed() {
		bg = t.SurfacePressed
	} else if b.Hovered() {
		bg, border = t.SurfaceHover, t.TextMuted.Alpha(0.32)
	}
	b.Background(swarxAnimateColor(c, b, "bg", bg)).Border(1, swarxAnimateColor(c, b, "border", border)).TextColor(fg)
	swarxApplyPressScale(c, b)
	if label != "" {
		b.Children(func() { ui.Text(c, label).FontSize(11).FontWeight(500).SingleLine().TextColor(fg) })
	}
	return b
}

func swarxTintedButton(c *ui.Context, label string, fg, tint ui.Color, radius, padV, padH float32, disabled ...bool) ui.Element {
	b := ui.ButtonBase(c).Padding(padV, padH).Gap(5).Radius(radius).Shrink(0)
	if len(disabled) > 0 && disabled[0] {
		b.Disabled(true)
	}
	if label != "" {
		b.Label(label)
	}
	bg := tint
	if b.Pressed() {
		bg = fg.Alpha(0.28)
	} else if b.Hovered() {
		bg = fg.Alpha(0.22)
	}
	b.Background(swarxAnimateColor(c, b, "bg", bg)).Border(1, fg.Alpha(0.28)).TextColor(fg)
	swarxApplyPressScale(c, b)
	if label != "" {
		b.Children(func() { ui.Text(c, label).FontSize(11).FontWeight(600).SingleLine().TextColor(fg) })
	}
	return b
}

func swarxIconLabel(c *ui.Context, btn ui.Element, icon *ui.SVG, iconSize float32, label string, fg ui.Color, weight int) ui.Element {
	btn.Label(label).Children(func() {
		ui.Row(c).Gap(5).AlignItems(ui.Center).Children(func() {
			ui.Icon(c, icon).FontSize(iconSize).TextColor(fg)
			ui.Text(c, label).FontSize(11).FontWeight(weight).SingleLine().TextColor(fg)
		})
	})
	return btn
}

func swarxIconButton(c *ui.Context, p swarxPalette, icon *ui.SVG, size float32, tooltipOrLabel string, active bool, disabled ...bool) ui.Element {
	if size <= 0 {
		size = 24
	}
	b := ui.ButtonBase(c).Size(size, size).Justify(ui.Center).AlignItems(ui.Center).Radius(6).Shrink(0)
	if len(disabled) > 0 && disabled[0] {
		b.Disabled(true)
	}
	if tooltipOrLabel != "" {
		b.Label(tooltipOrLabel).Tooltip(tooltipOrLabel)
	}
	fg := swarxGhostButtonColors(c, p, b, active)
	if icon != nil {
		iconSize := float32(14)
		if size < 24 {
			iconSize = max(11, size-9)
		}
		b.Children(func() { ui.Icon(c, icon).FontSize(iconSize).TextColor(fg) })
	}
	return b
}

func swarxLED(c *ui.Context, p swarxPalette, state swarxLEDState) ui.Element {
	dot := ui.Box(c).Size(5, 5).Radius(999).Shrink(0)
	if state == ledHollow {
		return dot.Border(1.15, c.Theme().TextMuted.Alpha(0.50))
	}
	col := p.LEDRunning
	if state == ledAttention {
		col = p.LEDAttention
	} else if state == ledRedline {
		col = p.LEDRedline
	}
	return dot.Background(swarxAnimateColor(c, dot, "led-col", col))
}

func agentTabStatusColor(p swarxPalette, status protocol.AgentTabStatus) ui.Color {
	switch status {
	case protocol.AgentTabWorking:
		return p.TabWorking
	case protocol.AgentTabWaiting:
		return p.TabWaiting
	case protocol.AgentTabError:
		return p.TabError
	default:
		return p.TabIdle
	}
}

func agentTabStatusTooltip(status protocol.AgentTabStatus, offline bool) string {
	switch status {
	case protocol.AgentTabWorking:
		return "执行中"
	case protocol.AgentTabWaiting:
		return "待确认"
	case protocol.AgentTabError:
		return "异常"
	default:
		if offline {
			return "离线"
		}
		return "空闲"
	}
}

func swarxTabLED(c *ui.Context, p swarxPalette, status protocol.AgentTabStatus, offline bool) ui.Element {
	tip := agentTabStatusTooltip(status, offline)
	dot := ui.Box(c).Size(6, 6).Radius(999).Shrink(0).Label("状态:" + tip).Tooltip(tip)
	if status == protocol.AgentTabIdle && offline {
		return dot.Border(1.25, p.TabIdle.Alpha(0.55))
	}
	col := swarxAnimateColor(c, dot, "tab-led-col", agentTabStatusColor(p, status))
	dot.Background(col)
	if c != nil && !c.Preferences().ReduceMotion && (status == protocol.AgentTabWorking || status == protocol.AgentTabWaiting) {
		periodMs, blurSpan, alphaBase, alphaSpan := int64(2200), float32(5.0), float32(0.16), float32(0.34)
		if status == protocol.AgentTabWaiting {
			periodMs, blurSpan, alphaBase, alphaSpan = 1700, 5.5, 0.20, 0.40
		}
		ease := ui.Bounce(ui.EaseInOut)
		dot.Draw(func(pr *ui.Painter, r ui.Rect) {
			pr.AnimationFrameRate(30)
			pulse := ease(float32(pr.Now().UnixMilli()%periodMs) / float32(periodMs))
			pr.Shadow(r, 999, 0, 0, 3+blurSpan*pulse, 1+1.5*pulse, col.Alpha(alphaBase+alphaSpan*pulse))
		})
	}
	return dot
}

func swarxInteractiveChip(c *ui.Context, p swarxPalette, label string, active bool, disabled ...bool) (ui.Element, ui.Color) {
	t := c.Theme()
	btn := ui.ButtonBase(c).Padding(3, 8).Gap(5).Radius(999).Shrink(0)
	if len(disabled) > 0 && disabled[0] {
		btn.Disabled(true)
	}
	if label != "" {
		btn.Label(label)
	}
	bg, fg, border := p.SurfaceSubtle, t.TextMuted, p.Hairline
	switch {
	case active:
		bg, fg, border = p.SelectionBg, t.Text, t.Accent
	case btn.Pressed():
		bg, fg, border = t.SurfacePressed, t.Text, p.BorderStrong
	case btn.Hovered():
		bg, fg, border = t.SurfaceHover, t.Text, p.BorderStrong
	}
	bg = swarxAnimateColor(c, btn, "chip-bg", bg)
	fg = swarxAnimateColor(c, btn, "chip-fg", fg)
	border = swarxAnimateColor(c, btn, "chip-border", border)
	btn.Background(bg).Border(1, border).TextColor(fg)
	swarxApplyPressScale(c, btn)
	return btn, fg
}

func swarxSelectableTile(c *ui.Context, p swarxPalette, active, disabled bool) ui.Element {
	t := c.Theme()
	tile := ui.ButtonBase(c).Radius(10).Disabled(disabled)
	bg, border := p.CardBg, p.Hairline
	switch {
	case active:
		bg, border = p.AccentTint, t.Accent
	case !disabled && tile.Pressed():
		bg, border = t.SurfacePressed, p.BorderStrong
	case !disabled && tile.Hovered():
		bg, border = t.SurfaceHover, p.BorderStrong
	}
	tile.Background(swarxAnimateColor(c, tile, "tile-bg", bg)).Border(1, swarxAnimateColor(c, tile, "tile-border", border))
	swarxApplyTilePose(c, tile, !disabled)
	return tile
}

func swarxSegmented(c *ui.Context, p swarxPalette, selected *int, matchKey any, labels ...string) ui.Element {
	return swarxSegmentedDisabled(c, p, selected, matchKey, false, labels...)
}

func swarxSegmentedDisabled(c *ui.Context, p swarxPalette, selected *int, matchKey any, disabled bool, labels ...string) ui.Element {
	seg := ui.SegmentedBase(c, selected, len(labels))
	swarxSegmentTrack(seg.Track, p, 8).Disabled(disabled).AlignItems(ui.Stretch)
	seg.Track.Children(func() {
		for i, label := range labels {
			s := seg.Segment(i)
			active := *selected == i
			s.Padding(4, 10).Justify(ui.Center).AlignItems(ui.Center).Label(label)
			fg := swarxSegmentColors(c, s, p, active, "sseg", 6)
			s.Children(func() {
				weight := 500
				if active {
					swarxSegmentIndicator(c.Key(fmt.Sprintf("seg-pill-%d", i)), p, 6, matchKey)
					weight = 600
				}
				ui.Text(c, label).FontSize(11).FontWeight(weight).SingleLine().TextColor(fg)
			})
		}
	})
	return seg.Track
}

func swarxSegmentTrack(track ui.Element, p swarxPalette, radius float32) ui.Element {
	return track.Padding(2).Gap(2).Radius(radius).Background(p.SurfaceSubtle).Border(1, p.Hairline).Shrink(0)
}

func swarxSegmentColors(c *ui.Context, segment ui.Element, p swarxPalette, active bool, animKey string, radius float32) ui.Color {
	t := c.Theme()
	bg, fg := ui.Transparent, t.TextMuted
	switch {
	case active:
		fg = p.ActiveSegmentFg
		segment.ZIndex(-1)
	case segment.Pressed():
		bg, fg = t.SurfacePressed, t.Text
	case segment.Hovered():
		bg, fg = t.SurfaceHover, t.Text
	}
	segment.Radius(radius).Background(swarxAnimateColor(c, segment, animKey+"-bg", bg))
	swarxApplyPressScale(c, segment)
	return swarxAnimateColor(c, segment, animKey+"-fg", fg)
}

func swarxSegmentIndicator(c *ui.Context, p swarxPalette, radius float32, matchKey any) {
	shadowAlpha := float32(0.14)
	if p.Dark {
		shadowAlpha = 0.28
	}
	ui.Box(c).Absolute().Left(0).Top(0).Right(0).Bottom(0).ZIndex(-1).
		Radius(radius).Background(p.ActiveSegmentBg).
		Shadow(0, 1, 4, 0, ui.RGBA(0, 0, 0, shadowAlpha)).PassThrough().
		Transition(ui.ElementTransition{Animation: &swarxSpringSnap, Match: matchKey})
}

func swarxKeycap(c *ui.Context, p swarxPalette, text string) ui.Element {
	return ui.Row(c).Padding(1, 5).Radius(4).Background(p.SurfaceSubtle).Border(1, p.Hairline).Shrink(0).Children(func() {
		ui.Text(c, text).Font("monospace").FontSize(10.5).FontWeight(500).TextColor(c.Theme().TextMuted).SingleLine()
	})
}

func swarxPill(c *ui.Context, text string, fg, bg ui.Color) ui.Element {
	return ui.Row(c).AlignItems(ui.Center).Padding(2, 7).Radius(999).Background(bg).Shrink(0).Children(func() {
		ui.Text(c, text).FontSize(10.5).FontWeight(500).SingleLine().TextColor(fg)
	})
}

func swarxInlineBanner(c *ui.Context, text string, fg, bg ui.Color) ui.Element {
	return ui.Row(c).FillWidth().Padding(6, 10).Radius(7).Background(bg).Transition(swarxBannerTransition()).Children(func() {
		ui.Text(c, text).FontSize(11).TextColor(fg).Wrap()
	})
}

func swarxDiffStatsRow(c *ui.Context, p swarxPalette, added, deleted int, fontSize float32) ui.Element {
	return ui.Row(c).Gap(3).AlignItems(ui.Center).Shrink(0).Children(func() {
		ui.Text(c, fmt.Sprintf("+%d", added)).Font("monospace").FontSize(fontSize).TextColor(p.AddedColor).SingleLine().ContentTransition(swarxNumericTransition())
		ui.Text(c, fmt.Sprintf("-%d", deleted)).Font("monospace").FontSize(fontSize).TextColor(p.DeletedColor).SingleLine().ContentTransition(swarxNumericTransition())
	})
}

func swarxLoadingRow(c *ui.Context, text string) ui.Element {
	return ui.Row(c).Padding(12).Gap(8).AlignItems(ui.Center).Children(func() {
		ui.Spinner(c).Size(14, 14)
		ui.Text(c, text).FontSize(11.5).TextColor(c.Theme().TextMuted)
	})
}

func swarxStatusDot(c *ui.Context, color ui.Color) ui.Element {
	return ui.Box(c).Size(5, 5).Radius(999).Background(color).Shrink(0)
}

func swarxSpecularBorder(e ui.Element, p swarxPalette) ui.Element {
	return e.Border(1, ui.Color{}).BorderLinearGradient(ui.LinearGradient{From: p.SpecularRimFrom, To: p.SpecularRimTo, Angle: 180})
}

func swarxGlassSurface(c *ui.Context, e ui.Element, p swarxPalette, radius float32) ui.Element {
	e.Radius(radius)
	if c != nil && c.Preferences().ReduceTransparency {
		e.Background(p.CardBg).Border(1, p.BorderStrong)
	} else {
		e.Material(glass.Glass{Style: glass.Regular, Clarity: 0.52, Tint: pickColor(p.Dark, ui.RGBA(24, 28, 36, 0.34), ui.RGBA(255, 255, 255, 0.42))})
		swarxSpecularBorder(e, p)
	}
	shadowAlpha := float32(0.14)
	if p.Dark {
		shadowAlpha = 0.42
	}
	return e.Shadow(0, 12, 32, 0, ui.RGBA(0, 0, 0, shadowAlpha))
}

func swarxScrim(c *ui.Context, key string, dark bool, lightAlpha, darkAlpha float32) {
	alpha := lightAlpha
	if dark {
		alpha = darkAlpha
	}
	ui.Box(c.Key(key + "-scrim")).Absolute().Left(0).Top(0).Right(0).Bottom(0).
		Background(ui.RGBA(0, 0, 0, alpha)).PassThrough().Transition(swarxModalBackdropTransition())
}

func swarxGlassModal(c *ui.Context, key string, p swarxPalette, open *bool, width float32, fn func()) ui.Element {
	if !*open {
		return ui.Element{}
	}
	key = cmp.Or(key, "swarx-modal")
	ui.Overlay(c, func() { swarxScrim(c, key, p.Dark, 0.14, 0.28) })
	return ui.DialogBase(c.Key(key+"-dialog"), open, func(backdrop, panel ui.Element) {
		backdrop.Background(ui.Transparent).Transition(swarxModalPanelTransition(c))
		cw, ch := c.Size()
		panel.Width(width).MaxWidth(cw - 40).MaxHeight(ch - 40).Clip()
		swarxGlassSurface(c, panel, p, 12)
		panel.Children(fn)
	})
}

func swarxGlassPopover(c *ui.Context, p swarxPalette, anchor ui.Element, open *bool, fn func()) ui.Element {
	return ui.PopoverBase(c, anchor, open, func(panel ui.Element) {
		panel.Margin(5, 0, 0, 0).Clip()
		swarxGlassSurface(c, panel, p, 11)
		panel.Transition(swarxPopoverTransition())
		panel.Children(fn)
	})
}

func swarxGlassAlertDialog(c *ui.Context, key string, p swarxPalette, open *bool, title, message, cancelLabel, confirmLabel string, danger bool) int {
	if !*open {
		return -1
	}
	key = cmp.Or(key, "swarx-alert")
	t := c.Theme()
	chosen, dismissed := -1, false
	ui.Overlay(c, func() {
		swarxScrim(c, key, p.Dark, 0.16, 0.30)
		back := ui.Box(c.Key(key + "-wrap")).Absolute().Left(0).Top(0).Right(0).Bottom(0).
			Center().Modal().Background(ui.Transparent).Transition(swarxModalPanelTransition(c))
		dismissed = back.OverlayShortcut(0, ui.KeyEscape)
		back.Children(func() {
			cw, ch := c.Size()
			panel := ui.Column(c.Key(key+"-panel")).Width(400).MaxWidth(cw - 40).MaxHeight(ch - 40).Clip().Role(ui.RoleAlertDialog).Label(title)
			swarxGlassSurface(c, panel, p, 12)
			panel.Children(func() {
				ui.Column(c.Key("alert-body")).FillWidth().Padding(18, 20).Gap(10).Children(func() {
					ui.Row(c.Key("alert-hdr")).Gap(8).AlignItems(ui.Center).FillWidth().Children(func() {
						if danger {
							ui.Box(c).Size(26, 26).Radius(7).Background(p.DangerTint).AlignItems(ui.Center).Justify(ui.Center).Shrink(0).Children(func() {
								ui.Icon(c, iconAlert).FontSize(13.5).TextColor(t.Danger)
							})
						}
						ui.Text(c, title).FontSize(13.5).FontWeight(600).TextColor(t.Text).Wrap().Grow(1)
					})
					if message != "" {
						ui.Text(c, message).FontSize(11.5).TextColor(t.TextMuted).Wrap().FillWidth()
					}
					ui.Row(c.Key("alert-actions")).Gap(8).Justify(ui.End).FillWidth().Padding(6, 0, 0, 0).Children(func() {
						if cancelLabel != "" && swarxSecondaryButton(c.Key("alert-cancel"), p, cancelLabel).Clicked() {
							chosen = 0
						}
						if confirmLabel != "" {
							var btn ui.Element
							if danger {
								btn = swarxDangerButton(c.Key("alert-confirm"), p, confirmLabel)
							} else {
								btn = swarxPrimaryButton(c.Key("alert-confirm"), p, confirmLabel)
							}
							if btn.AutoFocus().Clicked() {
								chosen = 1
							}
						}
					})
				})
			})
		})
	})
	if dismissed && chosen < 0 {
		chosen = ui.AlertDismissed
	}
	if chosen != -1 {
		*open = false
	}
	return chosen
}

func swarxCard(c *ui.Context, p swarxPalette) ui.Element {
	return ui.Column(c).Padding(10, 12).Radius(10).Gap(7).FillWidth().Background(p.CardBg).Border(1, p.Hairline)
}

func swarxStripeCard(c *ui.Context, p swarxPalette, stripe ui.Color) ui.Element {
	return swarxCard(c, p).BorderWidth(1, 1, 1, 2.5).BorderColor(stripe).Transition(swarxCardTransition())
}

func swarxSectionLabel(c *ui.Context, text string) ui.Element {
	return ui.Text(c, text).FontSize(10.5).FontWeight(600).TextColor(c.Theme().TextMuted).SingleLine()
}

func swarxEmptyState(c *ui.Context, p swarxPalette, icon *ui.SVG, title, subtitle string, actions func()) ui.Element {
	t := c.Theme()
	return ui.Column(c).Grow(1).FillWidth().Padding(24).Gap(10).AlignItems(ui.Center).Justify(ui.Center).Children(func() {
		if icon != nil {
			ui.Box(c).Size(38, 38).Radius(10).Background(p.SurfaceSubtle).Border(1, p.Hairline).
				AlignItems(ui.Center).Justify(ui.Center).Children(func() {
				ui.Icon(c, icon).FontSize(18).TextColor(t.TextMuted)
			})
		}
		if title != "" {
			ui.Text(c, title).FontSize(13).FontWeight(600).TextColor(t.Text)
		}
		if subtitle != "" {
			ui.Text(c, subtitle).FontSize(11.5).TextColor(t.TextMuted).Wrap()
		}
		if actions != nil {
			ui.Row(c).Padding(4, 0, 0, 0).Gap(8).AlignItems(ui.Center).Children(actions)
		}
	})
}

func expandHomePath(path, home string) string {
	path = strings.TrimSpace(path)
	if home == "" {
		home, _ = os.UserHomeDir()
	}
	if home == "" || path == "" || path[0] != '~' {
		return path
	}
	if path == "~" {
		return home
	}
	if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
		return filepath.Join(home, path[2:])
	}
	return path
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
	home, clean := filepath.Clean(home), filepath.Clean(trimmed)
	if clean == home {
		return "~"
	}
	if strings.HasPrefix(clean, home+string(filepath.Separator)) {
		return "~" + clean[len(home):]
	}
	return trimmed
}

func swarxMarkdownTheme(t *ui.Theme, p swarxPalette) *markdown.Theme {
	if t == nil {
		return nil
	}
	th := markdown.DefaultTheme(t)
	th.Text, th.Muted, th.Link, th.Strong, th.Code = t.Text, t.TextMuted, t.Accent, t.Text, t.Text
	th.CodeBackground, th.QuoteBar, th.QuoteText, th.Rule = p.SurfaceSubtle, p.BorderStrong, t.TextMuted, p.Hairline
	th.CodeBlockBackground, th.CodeBlockBorder, th.CodeBlockRadius = p.SurfaceSubtle, p.Hairline, 8
	th.TableBorder, th.TableHeader = p.Hairline, p.SurfaceSubtle
	return th
}

func buildSwarxTerminalTheme(dark bool) *terminal.Theme {
	sc := swarxSchemes[dark]
	var th terminal.Theme
	if dark {
		th = *terminal.DarkTheme()
	} else {
		th = *terminal.LightTheme()
	}
	th.Background, th.Foreground, th.Cursor, th.CursorText, th.Selection = sc.bg, sc.text, sc.accent, sc.accentText, sc.termSelection
	return &th
}

func swarxTerminalTheme(t *ui.Theme, _ swarxPalette) *terminal.Theme {
	if t != nil && t.Dark {
		return swarxDarkTerminal
	}
	return swarxLightTerminal
}
