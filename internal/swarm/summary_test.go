package swarm

import "testing"

func TestSummaryHonorsUTF8ByteBudget(t *testing.T) {
	for size, want := range map[int]string{0: "", 2: "", 3: "中", 6: "中...", 7: "中...", 9: "中文..."} {
		if got := truncateOneLine("中文通知", size); got != want {
			t.Errorf("budget %d: got %q, want %q", size, got, want)
		}
	}
}
