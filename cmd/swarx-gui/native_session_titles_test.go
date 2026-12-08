package main

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestNativeSessionTitleLooksUpExactProviderAndID(t *testing.T) {
	home := t.TempDir()
	writeDB := func(relativePath, schema, records string) {
		t.Helper()
		path := filepath.Join(home, relativePath)
		testutil.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		db, err := sql.Open("sqlite", path)
		testutil.NoError(t, err)
		_, err = db.Exec(schema)
		testutil.NoError(t, err)
		_, err = db.Exec(records)
		testutil.NoError(t, err)
		testutil.NoError(t, db.Close())
	}
	writeDB(".codex/state_5.sqlite", `CREATE TABLE threads (id TEXT PRIMARY KEY, cwd TEXT, title TEXT, name TEXT)`,
		`INSERT INTO threads VALUES ('one','', 'Codex prompt', 'Codex name'), ('two','', 'Other title','')`)
	writeDB(".gemini/antigravity-cli/conversation_summaries.db", `CREATE TABLE conversation_summaries (conversation_id TEXT PRIMARY KEY, title TEXT, preview TEXT, workspace_uris TEXT, app_data_dir TEXT)`,
		`INSERT INTO conversation_summaries VALUES ('one','','AGY preview','[]','antigravity-cli'), ('two','AGY title','Wrong preview','[]','antigravity-cli'), ('desktop','Desktop title','','[]','antigravity')`)
	claude := filepath.Join(home, ".claude", "projects", "example", "one.jsonl")
	testutil.NoError(t, os.MkdirAll(filepath.Dir(claude), 0700))
	testutil.NoError(t, os.WriteFile(claude, []byte(`{"sessionId":"one","cwd":"/project","summary":"Original prompt"}
{"type":"custom-title","sessionId":"one","customTitle":"Claude name"}
{"type":"custom-title","sessionId":"other","customTitle":"Wrong title"}
`), 0600))

	for _, tc := range []struct{ provider, id, title string }{
		{"codex", "one", "Codex name"}, {"agy", "one", "AGY preview"}, {"claude", "one", "Claude name"},
		{"agy", "two", "AGY title"}, {"agy", "desktop", ""}, {"claude", "two", ""}, {"codex", "unknown", ""},
	} {
		got, _ := lookupNativeSessionTitle(home, nil, nativeSessionTitleLookup{key: nativeSessionTitleKey{tc.provider, tc.id}, firstLookup: true})
		if got != tc.title {
			t.Errorf("%s/%s title = %q, want %q", tc.provider, tc.id, got, tc.title)
		}
	}
}

func TestManualTabTitleSkipsLookupUntilAutomaticTitleIsRestored(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(home, ".claude", "projects", "example", "one.jsonl")
	testutil.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
	writeTitle := func(title string) {
		t.Helper()
		testutil.NoError(t, os.WriteFile(path, []byte(`{"sessionId":"one","cwd":"/project","summary":"`+title+`"}`+"\n"), 0600))
	}
	writeTitle("Original conversation name")
	w := &Workbench{nativeHistHome: home}
	w.store.agentTabs = []protocol.AgentTab{{Provider: "claude", ExternalSessionID: "one"}}

	refresh := func(customTitle string) bool {
		w.mu.Lock()
		defer w.mu.Unlock()
		w.store.agentTabs[0].CustomTitle = customTitle
		w.refreshNativeSessionTitlesLocked()
		return w.nativeSessionTitlesLoading
	}
	waitTitle := func(expected string) {
		t.Helper()
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			w.mu.Lock()
			got := w.store.nativeSessionTitleLocked("claude", "one")
			w.mu.Unlock()
			if got == expected {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("automatic title did not refresh to %q", expected)
	}
	refresh("")
	waitTitle("Original conversation name")
	if refresh("Manual label") {
		t.Fatal("manually titled tab still scheduled a history lookup")
	}
	writeTitle("Renamed conversation")
	if !refresh("") {
		t.Fatal("restoring automatic title did not invalidate the previous metadata cache")
	}
	waitTitle("Renamed conversation")
}
