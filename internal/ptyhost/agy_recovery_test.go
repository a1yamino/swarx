package ptyhost

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/agysession"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

// Exercise the same Start entry used by POST /v1/pty/sessions. The fake CLI
// records whether it ran and emits the two native log headers observed in 1.5.16.
func TestAGYResumeChecksHistoryBeforeAndAfterPTYStart(t *testing.T) {
	const id = "fa20be41-315f-43dc-9ed7-9d16bdca53f0"
	root := t.TempDir()
	data := filepath.Join(root, "user-data")
	stores := filepath.Join(data, "conversations")
	source := filepath.Join(data, "brain", id, ".system_generated", "logs")
	for _, dir := range []string{stores, source, filepath.Join(data, "log")} {
		testutil.NoError(t, os.MkdirAll(dir, 0700))
	}
	database := filepath.Join(stores, id+".db")
	db, err := sql.Open("sqlite", database)
	testutil.NoError(t, err)
	if _, err = db.Exec("CREATE TABLE steps(idx INTEGER PRIMARY KEY)"); err != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		filepath.Join(stores, id+".pb"):           "opaque archive",
		filepath.Join(source, "transcript.jsonl"): `{"source":"USER_EXPLICIT","type":"USER_INPUT","step_index":0,"content":"fixture"}`,
		filepath.Join(root, "agy"): `#!/bin/sh
set -eu
touch launched
printf 'I1125 11:26:35.101185      35 server.go:2723] Starting language server process with pid %d\n' "$$" > "$NATIVE_LOG"
printf 'I1125 11:26:35.186083     406 manager.go:1190] Full redraw completed (RerenderAll) for conversation %s (epoch 0, items 35) in 2ms\n' "$2" >> "$NATIVE_LOG"
exec sleep 30
`,
	} {
		testutil.NoError(t, os.WriteFile(path, []byte(content), 0700))
	}
	events := make(chan protocol.PTYSession, 8)
	mgr := NewManager(WithSessionCallback(func(meta protocol.PTYSession) { events <- meta }))
	mgr.agyDataDir = data
	opts := StartOptions{TaskID: "task", Command: filepath.Join(root, "agy"), Args: []string{"--conversation", id}, Cwd: root, DisableMirror: true, Env: map[string]string{"NATIVE_LOG": filepath.Join(data, "log", "cli-20261125_112635.log")}}
	_, err = mgr.Start(opts)
	var failure *protocol.Error
	if !errors.As(err, &failure) || failure.Code != protocol.ErrConflict || failure.Details["reason"] != "agy_history_shadowed" {
		t.Fatalf("unexpected preflight error: %v", err)
	}
	if len(mgr.List()) != 0 {
		t.Fatal("registered an empty resume")
	}
	if _, err := os.Stat(filepath.Join(root, "launched")); !os.IsNotExist(err) {
		t.Fatalf("process launched before refusal: %v", err)
	}
	testutil.NoError(t, os.Rename(database, database+".saved"))
	session, err := mgr.Start(opts)
	testutil.NoError(t, err)
	defer session.Close()
	if first := <-events; first.Recovery == nil || first.Recovery.State != "checking" {
		t.Fatalf("initial metadata %+v", first)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	select {
	case event := <-events:
		if event.ID != session.Metadata().ID || event.Recovery == nil || event.Recovery.State != "rendered" || event.Recovery.Items != 35 {
			t.Fatalf("unexpected event: %+v", event)
		}
	case <-ctx.Done():
		t.Fatal("missing observed redraw update")
	}
}

// The native TUI can first name its conversation during a much later resize.
func TestAGYLateRedrawUpdatesRunningSession(t *testing.T) {
	const id = "fa20be41-315f-43dc-9ed7-9d16bdca53f0"
	dir := t.TempDir()
	obs, err := agysession.BeginResumeObservation(dir, id, filepath.Join(dir, "native.log"))
	testutil.NoError(t, err)
	events := make(chan protocol.PTYRecovery, 4)
	mgr := NewManager(WithSessionCallback(func(meta protocol.PTYSession) {
		if meta.Recovery != nil {
			select {
			case events <- *meta.Recovery:
			default:
			}
		}
	}))
	// read blocks until the test observes the initial timeout at the consumer.
	const script = `printf 'I1125 11:42:00.001 35 server.go:2723] Starting language server process with pid %d\n' "$$" > native.log
printf 'I1125 11:42:00.010 406 manager.go:1190] Full redraw completed (RerenderAll) for conversation  (epoch 0, items 1) in 1ms\n' >> native.log
read -r ready
printf 'I1125 11:52:27.001 406 manager.go:1190] Full redraw completed (RerenderAll) for conversation %s (epoch 0, items 45) in 49ms\n' "$1" >> native.log
exec /bin/cat`
	session, err := mgr.Start(StartOptions{Command: "/bin/sh", Args: []string{"-c", script, "fixture", id}, Cwd: dir, DisableMirror: true})
	testutil.NoError(t, err)
	defer session.Close()
	go session.observeAGYResume(&agyResume{observation: obs, historical: true}, 100*time.Millisecond, 20*time.Millisecond)
	expect := func(state string, items int) {
		t.Helper()
		select {
		case got := <-events:
			if got.State != state || got.Items != items {
				t.Fatalf("expected %s (%d), got %+v", state, items, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("missing %s recovery update", state)
		}
	}
	expect("unconfirmed", 0)
	if _, err := session.WriteInput([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	expect("rendered", 45)
	if meta := session.Metadata(); meta.Status != protocol.PTYRunning || meta.Recovery.State != "rendered" {
		t.Fatalf("late evidence missing from running PTY: %+v", meta)
	}
}

func TestParseAGYArgs(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
		want agyArgs
	}{
		{"resume and skip", []string{"/opt/bin/agy", "--conversation", "c1", "--log-file=out.log", "--dangerously-skip-permissions"}, agyArgs{"c1", "out.log", true}},
		{"skip disabled inline", []string{"agy", "--conversation=c1", "--dangerously-skip-permissions=false"}, agyArgs{"c1", "", false}},
		{"sandbox blocks skip only when inline", []string{"agy", "--sandbox=workspace-write", "--conversation", "c1", "--dangerously-skip-permissions"}, agyArgs{"c1", "", false}},
		{"unknown flag blocks skip", []string{"agy", "--unknown-opt", "--dangerously-skip-permissions", "--conversation", "c1"}, agyArgs{"c1", "", false}},
		{"double dash keeps skip drops resume", []string{"agy", "--dangerously-skip-permissions", "--", "--conversation", "c1"}, agyArgs{"", "", true}},
		{"print disables both", []string{"agy", "--conversation", "c1", "--dangerously-skip-permissions", "--print"}, agyArgs{}},
		{"prompt interactive skips value for skip", []string{"agy", "-i", "hi", "--dangerously-skip-permissions"}, agyArgs{"", "", true}},
	} {
		if got := parseAGYArgs(tc.argv); got != tc.want {
			t.Fatalf("%s: parseAGYArgs(%q) = %+v, want %+v", tc.name, tc.argv, got, tc.want)
		}
	}
}

func TestAGYResumeBlocksForeignAppAndTracksManualImportFork(t *testing.T) {
	const (
		foreignID = "1f7a64be-aeaa-4edd-9dee-a61df221c8a4"
		cliID     = "cfee7825-925b-4430-825e-5154333f898a"
	)
	root := t.TempDir()
	desktopDir := filepath.Join(root, "antigravity", "conversations")
	cliDataDir := filepath.Join(root, "antigravity-cli")
	testutil.NoError(t, os.MkdirAll(desktopDir, 0o700))
	testutil.NoError(t, os.MkdirAll(filepath.Join(cliDataDir, "log"), 0o700))

	db, err := sql.Open("sqlite", filepath.Join(desktopDir, foreignID+".db"))
	testutil.NoError(t, err)
	_, err = db.Exec("CREATE TABLE steps (idx INTEGER PRIMARY KEY); INSERT INTO steps (idx) VALUES (1);")
	testutil.NoError(t, err)
	testutil.NoError(t, db.Close())

	agyBin := filepath.Join(root, "agy")
	testutil.NoError(t, os.WriteFile(agyBin, []byte(`#!/bin/sh
set -eu
touch launched
printf 'I1208 11:35:11.804791      50 server.go:2980] Starting language server process with pid %d\n' "$$" > "$NATIVE_LOG"
printf 'I1208 12:53:00.195546   22957 server.go:2831] Forked conversation %s -> %s\n' "$SRC_ID" "$DST_ID" >> "$NATIVE_LOG"
exec sleep 30
`), 0o700))

	events := make(chan protocol.PTYSession, 8)
	mgr := NewManager(WithSessionCallback(func(meta protocol.PTYSession) {
		select {
		case events <- meta:
		default:
		}
	}))
	mgr.agyDataDir = cliDataDir

	// 1. Direct `agy --conversation <foreignID>` is rejected without spawning.
	_, err = mgr.Start(StartOptions{
		TaskID:        "task",
		Command:       agyBin,
		Args:          []string{"--conversation", foreignID},
		Cwd:           root,
		DisableMirror: true,
	})
	var failure *protocol.Error
	if !errors.As(err, &failure) || failure.Code != protocol.ErrConflict ||
		failure.Details["reason"] != "agy_foreign_app_session" || failure.Details["source_app"] != "antigravity" {
		t.Fatalf("expected foreign-app conflict error, got %v", err)
	}
	if _, statErr := os.Stat(filepath.Join(root, "launched")); !os.IsNotExist(statErr) {
		t.Fatalf("process should not have been launched on foreign-app conflict: %v", statErr)
	}

	// 2. Plain `agy` with AGYImportSourceID tracks awaiting_import -> imported.
	logPath := filepath.Join(cliDataDir, "log", "cli-20261208_113511.log")
	sess, err := mgr.Start(StartOptions{
		TaskID:            "task",
		Command:           agyBin,
		Cwd:               root,
		DisableMirror:     true,
		AGYImportSourceID: foreignID,
		Env: map[string]string{
			"NATIVE_LOG": logPath,
			"SRC_ID":     foreignID,
			"DST_ID":     cliID,
		},
	})
	testutil.NoError(t, err)
	defer sess.Close()

	// Note: StartOptions without Args means log-file wasn't passed; let's verify default log dir discovery worked.
	first := <-events
	if first.Recovery == nil || first.Recovery.State != "awaiting_import" ||
		first.Recovery.SourceConversationID != foreignID || first.Recovery.SourceApp != "antigravity" {
		t.Fatalf("expected initial awaiting_import recovery, got %+v", first.Recovery)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	for {
		select {
		case ev := <-events:
			if ev.Recovery != nil && ev.Recovery.State == "imported" {
				if ev.Recovery.ConversationID != cliID || ev.Recovery.SourceConversationID != foreignID || ev.Recovery.SourceApp != "antigravity" {
					t.Fatalf("unexpected imported recovery: %+v", ev.Recovery)
				}
				if ev.Activity == nil || ev.Activity.ForegroundSessionID != cliID {
					t.Fatalf("expected foreground session ID updated to %s, got %+v", cliID, ev.Activity)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("timed out waiting for imported recovery event (latest=%+v)", sess.Metadata())
		}
	}
}
