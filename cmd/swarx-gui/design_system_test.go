package main

import (
	"bytes"
	"image/color"
	"image/png"
	"testing"

	"github.com/egoist/mygo/ui"
)

func TestAllRegisteredSVGIconsParseAndRenderNonEmpty(t *testing.T) {
	icons := []struct {
		name string
		svg  *ui.SVG
	}{
		{"search", iconSearch},
		{"plus", iconPlus},
		{"panel_right", iconPanelRight},
		{"chevron_down", iconChevronDown},
		{"chevron_right", iconChevronRight},
		{"chevron_left", iconChevronLeft},
		{"arrow_left", iconArrowLeft},
		{"more", iconMore},
		{"sliders", iconSliders},
		{"terminal", iconTerminal},
		{"git_branch", iconGitBranch},
		{"git_merge", iconGitMerge},
		{"settings", iconSettings},
		{"check", iconCheck},
		{"alert", iconAlert},
		{"spark", iconSpark},
		{"refresh", iconRefresh},
		{"close", iconClose},
		{"folder", iconFolder},
		{"send", iconSend},
		{"shield_check", iconShieldCheck},
		{"shield_alert", iconShieldAlert},
		{"maximize", iconMaximize},
		{"external", iconExternal},
		{"play", iconPlay},
		{"stop_square", iconStopSquare},
		{"switch", iconSwitch},
		{"tab_board", iconTabBoard},
		{"tab_graph", iconTabGraph},
		{"tab_members", iconTabMembers},
		{"tab_diff", iconTabDiff},
		{"agent_agy", iconAgentAGY},
		{"agent_codex", iconAgentCodex},
		{"agent_claude", iconAgentClaude},
		{"agent_shell", iconAgentShell},
		{"swarx_constellation", iconSwarxConstellation},
	}

	for _, tc := range icons {
		if tc.svg == nil {
			t.Fatalf("icon %s is nil", tc.name)
		}
		if unsupported := tc.svg.Unsupported(); len(unsupported) > 0 {
			t.Fatalf("icon %s has unsupported SVG features: %v", tc.name, unsupported)
		}
		w, h := tc.svg.Size()
		if w != 24 || h != 24 {
			t.Fatalf("icon %s size = (%v, %v), want (24, 24)", tc.name, w, h)
		}
		img := tc.svg.Image(32, 32, color.Black)
		nonEmpty := 0
		for y := 0; y < 32; y++ {
			for x := 0; x < 32; x++ {
				_, _, _, a := img.At(x, y).RGBA()
				if a > 0 {
					nonEmpty++
				}
			}
		}
		if nonEmpty == 0 {
			t.Fatalf("icon %s rasterized to empty 32x32 bitmap", tc.name)
		}
	}

	// Verify agent mapping contract.
	if agentIconFor("agy") != iconAgentAGY || agentIconFor("antigravity") != iconAgentAGY {
		t.Fatal("agentIconFor failed for agy")
	}
	if agentIconFor("codex-acp") != iconAgentCodex || agentIconFor("codex") != iconAgentCodex {
		t.Fatal("agentIconFor failed for codex")
	}
	if agentIconFor("claude") != iconAgentClaude || agentIconFor("claude-code") != iconAgentClaude {
		t.Fatal("agentIconFor failed for claude")
	}
	if agentIconFor("shell") != iconAgentShell || agentIconFor("") != iconAgentShell {
		t.Fatal("agentIconFor failed for shell")
	}
	if agentIconFor("custom-agent") != iconSwarxConstellation {
		t.Fatal("agentIconFor fallback did not return swarx constellation")
	}

	// Verify tray PNG generation from constellation SVG.
	trayBytes := renderTrayTemplatePNG()
	if _, err := png.Decode(bytes.NewReader(trayBytes)); err != nil {
		t.Fatalf("renderTrayTemplatePNG produced invalid PNG: %v", err)
	}

	// Verify B1 Dark, Light, ReduceTransparency, and ReduceMotion theme passes render cleanly.
	wb := NewWorkbench(nil, "", "")
	tt := ui.NewTester(wb.View, 1280, 800)
	tt.SetDark(true)
	tt.Frame()
	tt.SetDark(false)
	tt.Frame()
	tt.SetPreferences(ui.Preferences{ReduceMotion: true, ReduceTransparency: true})
	tt.Frame()
}

func TestVibrancySurfaceAlphaHierarchy(t *testing.T) {
	for _, dark := range []bool{true, false} {
		vp := buildSwarxPalette(dark, true)
		if vp.RailBg.A > 32 {
			t.Fatalf("dark=%v RailBg alpha too opaque for native VibrancySidebar: %d", dark, vp.RailBg.A)
		}
		if vp.InspectorBg.A <= vp.RailBg.A || vp.InspectorBg.A > 135 {
			t.Fatalf("dark=%v InspectorBg alpha must sit cleanly between RailBg(%d) and opaque center(255): %d", dark, vp.RailBg.A, vp.InspectorBg.A)
		}
		if vp.CardBg.A >= 210 {
			t.Fatalf("dark=%v CardBg should stay translucent in vibrant mode, got alpha %d", dark, vp.CardBg.A)
		}
		if vp.SurfaceSubtle.A >= 40 {
			t.Fatalf("dark=%v SurfaceSubtle should be a subtle tint in vibrant mode, got alpha %d", dark, vp.SurfaceSubtle.A)
		}

		op := buildSwarxPalette(dark, false)
		if op.RailBg.A != 255 || op.InspectorBg.A != 255 || op.CardBg.A != 255 || op.SurfaceSubtle.A != 255 {
			t.Fatalf("dark=%v ReduceTransparency fallback must stay 255 opaque: %+v", dark, op)
		}
	}
}
