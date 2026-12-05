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
