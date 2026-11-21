package codexsession

import (
	"bufio"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCurrentModelUsesCallingThreadAndActiveTurn(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	t.Setenv("CODEX_SQLITE_HOME", "")
	t.Setenv("CODEX_THREAD_ID", "child")
	t.Setenv("CODEX_SESSION_ID", "parent")

	const previous = `{"type":"session_meta","payload":{"id":"child","history_mode":"paginated"}}
{"type":"event_msg","payload":{"type":"task_started","turn_id":"past"}}
{"type":"turn_context","payload":{"turn_id":"past","model":"old-model"}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"past"}}
`
	const active = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"active"}}
{"type":"response_item","payload":{"id":123,"model":"untrusted-content"}}
{"type":"turn_context","payload":{"turn_id":"active","model":"child-model"}}
`
	rollout := filepath.Join(home, "child.jsonl")
	if err := os.WriteFile(rollout, []byte(previous+active), 0600); err != nil {
		t.Fatal(err)
	}
	state := openTestDB(t, home, "state_5.sqlite")
	if _, err := state.Exec(`CREATE TABLE threads (id TEXT PRIMARY KEY, rollout_path TEXT, model TEXT);
		INSERT INTO threads VALUES ('child', ?, 'thread-default'), ('parent', 'parent.jsonl', 'parent-model')`, rollout); err != nil {
		t.Fatal(err)
	}
	history := openTestDB(t, home, "thread_history_1.sqlite")
	if _, err := history.Exec(`CREATE TABLE thread_turns (thread_id TEXT, turn_id TEXT, status TEXT, rollout_ordinal INTEGER, rollout_byte_offset INTEGER);
		INSERT INTO thread_turns VALUES ('child', 'active', 'inProgress', 4, ?), ('parent', 'other', 'inProgress', 8, 100)`, len(previous)); err != nil {
		t.Fatal(err)
	}

	model, err := CurrentModel()
	if err != nil || model != "child-model" {
		t.Fatalf("CurrentModel() = %q, %v; want child-model", model, err)
	}

	if err := os.WriteFile(rollout, []byte(strings.Replace(previous+active, `"turn_id":"active","model"`, `"turn_id":"past","model"`, 1)), 0600); err != nil {
		t.Fatal(err)
	}
	if model, err := CurrentModel(); err == nil || model != "" {
		t.Fatalf("active turn without matching context: CurrentModel() = %q, %v; want error", model, err)
	}
}

func TestCurrentModelRequiresThreadID(t *testing.T) {
	t.Setenv("CODEX_THREAD_ID", "")
	t.Setenv("CODEX_SESSION_ID", "parent")
	model, err := CurrentModel()
	if err == nil || model != "" || !strings.Contains(err.Error(), "CODEX_THREAD_ID") {
		t.Fatalf("CurrentModel() = %q, %v; want missing thread error", model, err)
	}
}

func TestLegacyRolloutRejectsCompletedTurn(t *testing.T) {
	const completed = `{"type":"event_msg","payload":{"type":"task_started","turn_id":"old"}}
{"type":"turn_context","payload":{"turn_id":"old","model":"old-model"}}
{"type":"event_msg","payload":{"type":"turn_aborted","turn_id":"old"}}
`
	model, err := activeModel(bufio.NewReader(strings.NewReader(completed)), "")
	if err == nil || model != "" {
		t.Fatalf("activeModel() = %q, %v; want error", model, err)
	}
}

func openTestDB(t *testing.T, home, filename string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(home, filename))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}
