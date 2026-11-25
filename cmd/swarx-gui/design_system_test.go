package main

import (
	"testing"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestFourStatePaletteTokensDarkAndLight(t *testing.T) {
	dark := buildSwarxPalette(true, false)
	if dark.TabIdle != ui.Hex("#60A5FA") ||
		dark.TabWorking != ui.Hex("#34D399") ||
		dark.TabWaiting != ui.Hex("#FBBF24") ||
		dark.TabError != ui.Hex("#F87171") {
		t.Fatalf("unexpected dark four-state palette: %+v", dark)
	}

	light := buildSwarxPalette(false, false)
	if light.TabIdle != ui.Hex("#2563EB") ||
		light.TabWorking != ui.Hex("#16A34A") ||
		light.TabWaiting != ui.Hex("#D97706") ||
		light.TabError != ui.Hex("#DC2626") {
		t.Fatalf("unexpected light four-state palette: %+v", light)
	}

	if got := agentTabStatusColor(dark, protocol.AgentTabWaiting); got != dark.TabWaiting {
		t.Fatalf("agentTabStatusColor(waiting) = %v, want %v", got, dark.TabWaiting)
	}
	if got := agentTabStatusTooltip(protocol.AgentTabIdle, true); got != "离线" {
		t.Fatalf("offline idle tooltip = %q, want 离线", got)
	}
	if got := agentTabStatusTooltip(protocol.AgentTabIdle, false); got != "空闲" {
		t.Fatalf("online idle tooltip = %q, want 空闲", got)
	}

	tt := ui.NewTester(func(c *ui.Context) {
		p := swarxPaletteOf(c)
		ui.Row(c).Gap(6).Children(func() {
			swarxTabLED(c, p, protocol.AgentTabIdle, true)
			swarxTabLED(c, p, protocol.AgentTabIdle, false)
			swarxTabLED(c, p, protocol.AgentTabWorking, false)
			swarxTabLED(c, p, protocol.AgentTabWaiting, false)
			swarxTabLED(c, p, protocol.AgentTabError, false)
		})
	}, 200, 40)
	for _, want := range []string{"状态:离线", "状态:空闲", "状态:执行中", "状态:待确认", "状态:异常"} {
		if _, ok := tt.Find(want); !ok {
			t.Fatalf("missing swarxTabLED indicator %q", want)
		}
	}
}
