package main

import (
	"context"
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	_ "modernc.org/sqlite"
)

func TestWelcomeQuickLaunchTilesDefaultShellAndExplicitSelect(t *testing.T) {
	daemon := startTestDaemonServer(t)
	daemon.mu.Lock()
	daemon.tasks = nil
	daemon.mu.Unlock()

	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	defer wb.DetachPTY()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_ = wb.RefreshAll(ctx)

	tt := ui.NewTester(wb.View, 1280, 800)
	waitUI(t, tt, "welcome screen shown", func() bool {
		return tt.HasText("本地多智能体协同工作台") && tt.HasText("新对话")
	})

	if err := tt.Click("新对话"); err != nil {
		t.Fatalf("click 新对话: %v", err)
	}
	waitUI(t, tt, "composer opened", func() bool {
		return wb.page == pageNewTask && tt.HasText("快速启动（默认 Shell）")
	})
	if _, ok := tt.Access("选择 Agent"); ok {
		t.Fatal("unexpected agent selector dropdown in new conversation composer")
	}

	// Default tile is Shell -> empty startupCommand.
	if wb.taskComposer.startupCommand != "" {
		t.Fatalf("expected default quick-launch command empty (Shell), got %q", wb.taskComposer.startupCommand)
	}

	// Explicitly clicking Codex sets startupCommand = "codex".
	if err := tt.Click("启动 Codex"); err != nil {
		t.Fatalf("click 启动 Codex: %v", err)
	}
	waitUI(t, tt, "codex tile selected", func() bool {
		return wb.taskComposer.startupCommand == "codex"
	})

	// Switching back to Shell clears startupCommand cleanly.
	if err := tt.Click("启动 Shell"); err != nil {
		t.Fatalf("click 启动 Shell: %v", err)
	}
	waitUI(t, tt, "shell tile restored", func() bool {
		return wb.taskComposer.startupCommand == ""
	})
}

func TestCmdPaletteCrossAgentNativeHistoryReadOnly(t *testing.T) {
	home := t.TempDir()

	// 1. Codex SQLite fixture.
	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	codexDB := filepath.Join(codexDir, "state_5.sqlite")
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(codexDB)}
	db, err := sql.Open("sqlite", uri.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, cwd TEXT, title TEXT, updated_at INTEGER);`); err != nil {
		t.Fatal(err)
	}
	nowUnix := time.Now().Add(-15 * time.Minute).Unix()
	if _, err := db.Exec(`INSERT INTO threads (id, cwd, title, updated_at) VALUES (?, ?, ?, ?)`,
		"codex-thread-42", home, "Fix OAuth token rotation", nowUnix); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 2. AGY brain fixture.
	agyConvDir := filepath.Join(home, ".gemini", "antigravity", "brain", "conv-agy-99")
	if err := os.MkdirAll(agyConvDir, 0o755); err != nil {
		t.Fatal(err)
	}
	agyTaskFile := filepath.Join(agyConvDir, "task.md")
	if err := os.WriteFile(agyTaskFile, []byte("# Design Graph Topology Canvas\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 3. Claude JSONL fixture.
	claudeProjDir := filepath.Join(home, ".claude", "projects", "-tmp-repo")
	if err := os.MkdirAll(claudeProjDir, 0o755); err != nil {
		t.Fatal(err)
	}
	claudeFile := filepath.Join(claudeProjDir, "claude-sess-7.jsonl")
	if err := os.WriteFile(claudeFile, []byte(`{"sessionId":"claude-sess-7","cwd":"`+filepath.ToSlash(home)+`","summary":"Audit billing webhook"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// Record initial mtimes and bytes to prove read-only behavior (L2).
	tracked := []string{codexDB, agyTaskFile, claudeFile}
	origMod := make(map[string]time.Time, len(tracked))
	origBytes := make(map[string][]byte, len(tracked))
	for _, p := range tracked {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		origMod[p] = st.ModTime()
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		origBytes[p] = b
	}

	entries := scanNativeSessionHistory(home)
	if len(entries) != 3 {
		t.Fatalf("expected 3 scanned native history entries, got %d (%+v)", len(entries), entries)
	}

	daemon := startTestDaemonServer(t)
	cli := newDaemonClient(daemon.sockPath)
	wb := NewWorkbench(cli, "", "")
	wb.nativeHistHome = home
	defer wb.DetachPTY()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := wb.RefreshAll(ctx); err != nil {
		t.Fatal(err)
	}

	tt := ui.NewTester(wb.View, 1380, 820)
	waitUI(t, tt, "workbench ready", func() bool { return wb.uiTaskID == "task_csv" })

	tt.Key(ui.Cmd, ui.KeyK)
	waitUI(t, tt, "native history shown in palette", func() bool {
		return wb.nativeHistLoaded &&
			tt.HasText("原生历史") &&
			tt.HasText("Fix OAuth token rotation") &&
			tt.HasText("Design Graph Topology Canvas") &&
			tt.HasText("Audit billing webhook")
	})

	for _, p := range tracked {
		st, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		if !st.ModTime().Equal(origMod[p]) {
			t.Fatalf("read-only violation: mtime changed for %s (%v -> %v)", p, origMod[p], st.ModTime())
		}
		after, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(origBytes[p]) {
			t.Fatalf("read-only violation: bytes changed for %s", p)
		}
	}
}
