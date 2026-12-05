package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/testutil"
)

func TestWorkbenchEscapeReachesForegroundProgram(t *testing.T) {
	mustLoadTestGhostty(t)
	path := filepath.Join(t.TempDir(), "first-key")
	term, err := terminal.New(terminal.Options{Command: []string{"/bin/sh", "-c", `stty raw -echo; printf READY; dd bs=1 count=1 of="$1" 2>/dev/null`, "check", path}})
	testutil.NoError(t, err)
	defer term.Close()
	w := &Workbench{page: pageWorkbench}
	tt := ui.NewTester(func(c *ui.Context) {
		w.registerWindowShortcuts(c)
		terminal.View(c, term).Fill().AutoFocus()
	}, 600, 300)
	waitUI(t, tt, "foreground program ready", func() bool { return strings.Contains(term.Text(), "READY") })
	tt.Key(0, ui.KeyEscape)
	waitUI(t, tt, "foreground program received escape", func() bool { b, _ := os.ReadFile(path); return string(b) == "\x1b" })
}
