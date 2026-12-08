package main

import (
	"database/sql"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"
	_ "modernc.org/sqlite"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestConversationComposerQuickLaunchTilesDefaultShellAndExplicitSelect(t *testing.T) {
	daemon := startTestDaemonServer(t)
	daemon.mu.Lock()
	daemon.tasks = nil
	daemon.mu.Unlock()

	ctx := t.Context()
	wb := loadTestWorkbench(t, ctx, newTestDaemonClient(t, daemon.sockPath), "", "")

	tt := ui.NewTester(wb.View, 1280, 800)
	wb.openConversationComposer("")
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
	clickUI(t, tt, "启动 Codex")
	waitUI(t, tt, "codex tile selected", func() bool {
		return wb.taskComposer.startupCommand == "codex"
	})

	// Switching back to Shell clears startupCommand cleanly.
	clickUI(t, tt, "启动 Shell")
	waitUI(t, tt, "shell tile restored", func() bool {
		return wb.taskComposer.startupCommand == ""
	})
}

func TestCmdPaletteCrossAgentNativeHistoryReadOnly(t *testing.T) {
	home := t.TempDir()

	// 1. Codex SQLite fixture.
	codexDir := filepath.Join(home, ".codex")
	testutil.NoError(t, os.MkdirAll(codexDir, 0o755))
	codexDB := filepath.Join(codexDir, "state_5.sqlite")
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(codexDB)}
	db, err := sql.Open("sqlite", uri.String())
	testutil.NoError(t, err)
	if _, err := db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, cwd TEXT, title TEXT, updated_at INTEGER);`); err != nil {
		t.Fatal(err)
	}
	nowUnix := time.Now().Add(-15 * time.Minute).Unix()
	if _, err := db.Exec(`INSERT INTO threads (id, cwd, title, updated_at) VALUES (?, ?, ?, ?)`,
		"codex-thread-42", home, "Fix OAuth token rotation", nowUnix); err != nil {
		t.Fatal(err)
	}
	testutil.NoError(t, db.Close())

	// 2. AGY CLI SQLite + conversation store fixture (and Desktop-only items that must be ignored).
	agyCliDir := filepath.Join(home, ".gemini", "antigravity-cli")
	agyConvDir := filepath.Join(agyCliDir, "conversations")
	testutil.NoError(t, os.MkdirAll(agyConvDir, 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(agyConvDir, "conv-agy-99.db"), []byte("cli-conv"), 0o600))
	testutil.NoError(t, os.WriteFile(filepath.Join(agyConvDir, "conv-desktop-row.db"), []byte("desktop-row"), 0o600))
	testutil.NoError(t, os.WriteFile(filepath.Join(agyConvDir, "conv-zero-step.db"), []byte("zero-step"), 0o600))
	testutil.NoError(t, os.WriteFile(filepath.Join(agyConvDir, "conv-excluded-ws.db"), []byte("excluded-ws"), 0o600))

	// Desktop-only brain directory must not be scanned as resumable CLI history.
	desktopBrainDir := filepath.Join(home, ".gemini", "antigravity", "brain", "desktop-only-99")
	testutil.NoError(t, os.MkdirAll(desktopBrainDir, 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(desktopBrainDir, "task.md"), []byte("# Desktop Only Session\n"), 0o644))

	agyDB := filepath.Join(agyCliDir, "conversation_summaries.db")
	agyURI := url.URL{Scheme: "file", Path: filepath.ToSlash(agyDB)}
	adb, err := sql.Open("sqlite", agyURI.String())
	testutil.NoError(t, err)
	if _, err := adb.Exec(`CREATE TABLE conversation_summaries (
		conversation_id TEXT PRIMARY KEY,
		title TEXT NOT NULL DEFAULT "",
		preview TEXT NOT NULL DEFAULT "",
		step_count INTEGER NOT NULL DEFAULT 0,
		last_modified_time TEXT NOT NULL,
		workspace_uris TEXT NOT NULL,
		app_data_dir TEXT NOT NULL DEFAULT ""
	);`); err != nil {
		t.Fatal(err)
	}
	homeURI := (&url.URL{Scheme: "file", Path: filepath.ToSlash(home)}).String()
	sshURI := (&url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(home, ".ssh"))}).String()
	nowRFC := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339Nano)
	for _, row := range []struct {
		id, title, preview, uris, appDir string
		steps                            int
	}{
		{"conv-agy-99", "Design Graph Topology Canvas", "preview", `["` + homeURI + `"]`, "antigravity-cli", 12},
		{"conv-desktop-row", "Desktop App Row", "preview", `["` + homeURI + `"]`, "antigravity", 12},
		{"conv-zero-step", "Empty Zero Step", "preview", `["` + homeURI + `"]`, "antigravity-cli", 0},
		{"conv-excluded-ws", "Secret SSH Session", "preview", `["` + sshURI + `"]`, "antigravity-cli", 5},
		{"conv-missing-store", "Deleted Store Row", "preview", `["` + homeURI + `"]`, "antigravity-cli", 9},
	} {
		if _, err := adb.Exec(`INSERT INTO conversation_summaries (conversation_id, title, preview, step_count, last_modified_time, workspace_uris, app_data_dir) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			row.id, row.title, row.preview, row.steps, nowRFC, row.uris, row.appDir); err != nil {
			t.Fatal(err)
		}
	}
	testutil.NoError(t, adb.Close())

	// 3. Claude JSONL fixture.
	claudeProjDir := filepath.Join(home, ".claude", "projects", "-tmp-repo")
	testutil.NoError(t, os.MkdirAll(claudeProjDir, 0o755))
	claudeFile := filepath.Join(claudeProjDir, "claude-sess-7.jsonl")
	testutil.NoError(t, os.WriteFile(claudeFile, []byte(`{"sessionId":"claude-sess-7","cwd":"`+filepath.ToSlash(home)+`","summary":"Audit billing webhook"}`+"\n"), 0o644))

	// Record initial mtimes and bytes to prove read-only behavior (L2).
	tracked := []string{codexDB, agyDB, claudeFile}
	origMod := make(map[string]time.Time, len(tracked))
	origBytes := make(map[string][]byte, len(tracked))
	for _, p := range tracked {
		st, err := os.Stat(p)
		testutil.NoError(t, err)
		origMod[p] = st.ModTime()
		b, err := os.ReadFile(p)
		testutil.NoError(t, err)
		origBytes[p] = b
	}

	entries := scanNativeSessionHistory(home)
	if len(entries) != 3 {
		t.Fatalf("expected 3 scanned native history entries, got %d (%+v)", len(entries), entries)
	}

	daemon := startTestDaemonServer(t)
	wb := newTestWorkbench(t, newTestDaemonClient(t, daemon.sockPath), "", "")
	wb.nativeHistHome = home
	ctx := t.Context()
	refreshWorkbenchUI(t, ctx, wb)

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
		testutil.NoError(t, err)
		if !st.ModTime().Equal(origMod[p]) {
			t.Fatalf("read-only violation: mtime changed for %s (%v -> %v)", p, origMod[p], st.ModTime())
		}
		after, err := os.ReadFile(p)
		testutil.NoError(t, err)
		if string(after) != string(origBytes[p]) {
			t.Fatalf("read-only violation: bytes changed for %s", p)
		}
	}
	for _, suffix := range []string{"-wal", "-shm", "-journal"} {
		if _, err := os.Lstat(agyDB + suffix); !os.IsNotExist(err) {
			t.Fatalf("read-only scan created SQLite sidecar %s: %v", suffix, err)
		}
	}

	// Verify AGY resume command uses `--conversation <id>` and resolved workspace path.
	var agyFound bool
	for _, e := range entries {
		if e.Source == "agy" {
			if e.SessionID != "conv-agy-99" {
				t.Fatalf("unexpected AGY entry leaked (desktop/zero-step/excluded/missing): %+v", e)
			}
			agyFound = true
			if e.Command != "agy --conversation conv-agy-99" ||
				e.WorkspacePath != filepath.Clean(home) ||
				len(e.ResumeArgv) != 3 ||
				e.ResumeArgv[0] != "agy" ||
				e.ResumeArgv[1] != "--conversation" ||
				e.ResumeArgv[2] != "conv-agy-99" {
				t.Fatalf("unexpected AGY resume command/argv/workspace: %+v", e)
			}
		}
	}
	if !agyFound {
		t.Fatalf("expected AGY entry in scanned results: %+v", entries)
	}

	// Verify launching a native history entry creates an AgentTab + PTY without creating a fake Task.
	daemon.mu.Lock()
	daemon.tasks = nil
	daemon.agentTabs = nil
	daemon.snapshots = make(map[string]protocol.TaskSnapshot)
	daemon.mu.Unlock()
	refreshWorkbenchUI(t, ctx, wb)
	histDir := t.TempDir()
	wb.launchNativeHistoryEntry(nativeSessionEntry{
		Source:        "codex",
		SessionID:     "resume-no-task-1",
		Title:         "Resumed From History",
		WorkspacePath: histDir,
		UpdatedAt:     time.Now(),
		Command:       "/bin/sh -c 'sleep 1'",
		ResumeArgv:    []string{"/bin/sh", "-c", "printf 'HIST_TAB_READY\\n'; sleep 1"},
	})
	waitUI(t, tt, "history resume creates AgentTab and attaches PTY with 0 Tasks", func() bool {
		daemon.mu.Lock()
		nTasks := len(daemon.tasks)
		nTabs := len(daemon.agentTabs)
		daemon.mu.Unlock()
		return nTasks == 0 && nTabs == 1 && wb.uiActiveTabID != "" && wb.uiTerm != nil
	})
}

func TestNativeHistoryScanWindowCapAndCredentialExclusions(t *testing.T) {
	home := t.TempDir()
	now := time.Now().UTC()

	// Seed Codex SQLite with 55 recent valid sessions, 1 stale (>30d), and 3 excluded paths.
	codexDir := filepath.Join(home, ".codex")
	testutil.NoError(t, os.MkdirAll(codexDir, 0o755))
	uri := url.URL{Scheme: "file", Path: filepath.ToSlash(filepath.Join(codexDir, "state_5.sqlite"))}
	db, err := sql.Open("sqlite", uri.String())
	testutil.NoError(t, err)
	if _, err := db.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, cwd TEXT, title TEXT, updated_at INTEGER);`); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 55; i++ {
		if _, err := db.Exec(`INSERT INTO threads (id, cwd, title, updated_at) VALUES (?, ?, ?, ?)`,
			filepath.Join("valid", string(rune('a'+i%26)))+now.Add(-time.Duration(i)*time.Minute).Format("150405")+string(rune('0'+i/10))+string(rune('0'+i%10)),
			home, "Valid thread", now.Add(-time.Duration(i+1)*time.Minute).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO threads (id, cwd, title, updated_at) VALUES ('stale-31d', ?, 'Stale Thread', ?)`,
		home, now.Add(-31*24*time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	for idx, exPath := range []string{
		filepath.Join(home, ".ssh"),
		filepath.Join(home, ".aws", "creds"),
		filepath.Join(home, "private-secret"),
	} {
		if _, err := db.Exec(`INSERT INTO threads (id, cwd, title, updated_at) VALUES (?, ?, ?, ?)`,
			"excluded-"+string(rune('0'+idx)), exPath, "Excluded Secret", now.Unix()); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()

	entries := scanNativeSessionHistoryWithOptions(home, now, []string{"~/private-secret"})
	if len(entries) != maxNativeHistoryPerSource {
		t.Fatalf("expected bounded %d Codex entries, got %d", maxNativeHistoryPerSource, len(entries))
	}
	for _, e := range entries {
		if e.SessionID == "stale-31d" || e.Title == "Excluded Secret" {
			t.Fatalf("unexpected stale or excluded history entry leaked: %+v", e)
		}
	}
}

func TestAGYNativeHistoryCLIBrainFallback(t *testing.T) {
	home := t.TempDir()
	brainConv := filepath.Join(home, ".gemini", "antigravity-cli", "brain", "cli-brain-1")
	testutil.NoError(t, os.MkdirAll(brainConv, 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(brainConv, "task.md"), []byte("# Fallback CLI Brain Title\n"), 0o644))

	// Desktop brain directory must still be ignored when DB is absent.
	desktopBrain := filepath.Join(home, ".gemini", "antigravity", "brain", "desktop-brain-1")
	testutil.NoError(t, os.MkdirAll(desktopBrain, 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(desktopBrain, "task.md"), []byte("# Desktop Brain\n"), 0o644))

	entries := scanNativeSessionHistoryWithOptions(home, time.Now(), nil)
	if len(entries) != 1 || entries[0].SessionID != "cli-brain-1" || entries[0].Title != "Fallback CLI Brain Title" {
		t.Fatalf("expected only antigravity-cli brain fallback entry, got %+v", entries)
	}
}
