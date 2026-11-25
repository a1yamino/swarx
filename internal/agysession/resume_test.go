package agysession

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const resumeTestID = "fa20be41-315f-43dc-9ed7-9d16bdca53f0"
const explicitResumeTurn = `{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT"}` + "\n"

func TestInspectResume(t *testing.T) {
	longEvent := fmt.Sprintf("{\"step_index\":0,\"type\":\"USER_INPUT\",\"source\":\"USER_EXPLICIT\",\"content\":%q}\n", strings.Repeat("x", 2<<20))
	for _, tc := range []struct {
		name, sqlite, proto, transcript string
		status                          ResumeStatus
		reason                          ResumeReason
	}{
		{"empty SQLite shadows transcript and proto", "empty", "opaque", longEvent, ResumeShadowed, ResumeEmptySQLite},
		{"SQLite has steps", "populated", "", "", ResumeHistory, ResumeSQLiteHistory},
		{"legacy proto without SQLite", "", "opaque", explicitResumeTurn, ResumeHistory, ResumeLegacyHistory},
		{"proto format cannot be inferred from size", "", "opaque", "", ResumeUnknown, ResumeNoHistory},
		{"no storage", "", "", "", ResumeUnknown, ResumeNoHistory},
		{"absent proto", "empty", "", explicitResumeTurn, ResumeUnknown, ResumeNoHistory},
		{"zero-length proto", "empty", "zero", explicitResumeTurn, ResumeUnknown, ResumeNoHistory},
		{"transcript not complete", "empty", "opaque", `{"step_index":0,"type":"USER_INPUT",`, ResumeUnknown, ResumeNoHistory},
		{"system text is not a user turn", "empty", "opaque", `{"step_index":0,"type":"GENERIC","source":"SYSTEM","content":{"type":"USER_INPUT","source":"USER_EXPLICIT"}}`, ResumeUnknown, ResumeNoHistory},
		{"damaged database", "damaged", "opaque", explicitResumeTurn, ResumeUnknown, ResumeSQLiteUnreadable},
		{"unknown SQLite schema", "unknown-schema", "opaque", explicitResumeTurn, ResumeUnknown, ResumeSQLiteSchema},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			writeResumeEvidence(t, dir, tc.proto, tc.transcript)
			path := resumeDBPath(dir)
			switch tc.sqlite {
			case "damaged":
				writeResumeFixture(t, path, "not a database")
			case "unknown-schema":
				if err := openResumeTestDB(t, path, "CREATE TABLE other (idx INTEGER PRIMARY KEY)").Close(); err != nil {
					t.Fatal(err)
				}
			case "empty", "populated":
				db := openResumeTestDB(t, path, "CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_payload BLOB)")
				if tc.sqlite == "populated" {
					execResumeSQL(t, db, "INSERT INTO steps (idx, step_payload) VALUES (1, X'0102')")
				}
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}
			got := InspectResume(context.Background(), dir, resumeTestID)
			if want := (ResumeInspection{tc.status, tc.reason}); got != want {
				t.Fatalf("InspectResume() = %+v, want %+v", got, want)
			}
			for _, suffix := range []string{"-wal", "-shm", "-journal"} {
				if _, err := os.Lstat(path + suffix); !os.IsNotExist(err) {
					t.Fatalf("inspection created a SQLite sidecar %q: %v", suffix, err)
				}
			}
		})
	}
}

func TestInspectResumeRejectsForeignPaths(t *testing.T) {
	dir := t.TempDir()
	for _, id := range []string{"../" + resumeTestID, resumeTestID + ".db", resumeTestID + "\n", ""} {
		if got := InspectResume(context.Background(), dir, id); got != (ResumeInspection{ResumeUnknown, ResumeInvalidLocation}) {
			t.Fatalf("invalid ID should not inspect the filesystem, got %+v", got)
		}
	}
	if got := InspectResume(context.Background(), ".", resumeTestID); got != (ResumeInspection{ResumeUnknown, ResumeInvalidLocation}) {
		t.Fatalf("relative data directory should fail closed, got %+v", got)
	}
	foreignDir := t.TempDir()
	file := resumeDBPath(foreignDir)
	if err := openResumeTestDB(t, file, "CREATE TABLE steps (idx INTEGER PRIMARY KEY)").Close(); err != nil {
		t.Fatal(err)
	}
	mkdirResumeFixture(t, filepath.Join(dir, "conversations"))
	if err := os.Symlink(file, resumeDBPath(dir)); err != nil {
		t.Fatal(err)
	}
	if got := InspectResume(context.Background(), dir, resumeTestID); got != (ResumeInspection{ResumeUnknown, ResumeInvalidLocation}) {
		t.Fatalf("another SQLite file is not evidence for this conversation, got %+v", got)
	}
}

func TestInspectResumeDoesNotClassifyUncheckpointedWALAsEmpty(t *testing.T) {
	dir := t.TempDir()
	writeResumeEvidence(t, dir, "opaque", explicitResumeTurn)
	path := resumeDBPath(dir)
	db := openResumeTestDB(t, path,
		"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0",
		"CREATE TABLE steps (idx INTEGER PRIMARY KEY)", "PRAGMA wal_checkpoint(TRUNCATE)",
		"INSERT INTO steps (idx) VALUES (1)")
	info, err := os.Stat(path + "-wal")
	if err != nil || info.Size() == 0 {
		t.Fatalf("test does not have uncheckpointed writes: %v", err)
	}
	if got := InspectResume(context.Background(), dir, resumeTestID); got != (ResumeInspection{ResumeUnknown, ResumeSQLiteBusy}) {
		t.Fatalf("WAL steps are not an empty DB, got %+v", got)
	}
	after, err := os.Stat(path + "-wal")
	if err != nil || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		t.Fatalf("inspection changed the WAL: %v", err)
	}
	execResumeSQL(t, db, "PRAGMA wal_checkpoint(TRUNCATE)")
	if got := InspectResume(context.Background(), dir, resumeTestID); got != (ResumeInspection{ResumeHistory, ResumeSQLiteHistory}) {
		t.Fatalf("checkpointed SQLite history: %+v", got)
	}
}

func resumeDBPath(dir string) string {
	return filepath.Join(dir, "conversations", resumeTestID+".db")
}

func writeResumeEvidence(t *testing.T, dir, proto, transcript string) {
	t.Helper()
	if proto != "" {
		if proto == "zero" {
			proto = ""
		}
		writeResumeFixture(t, filepath.Join(dir, "conversations", resumeTestID+".pb"), proto)
	}
	if transcript != "" {
		writeResumeFixture(t, filepath.Join(dir, "brain", resumeTestID, ".system_generated", "logs", "transcript.jsonl"), transcript)
	}
}

func openResumeTestDB(t *testing.T, path string, queries ...string) *sql.DB {
	t.Helper()
	mkdirResumeFixture(t, filepath.Dir(path))
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	execResumeSQL(t, db, queries...)
	return db
}

func execResumeSQL(t *testing.T, db *sql.DB, queries ...string) {
	t.Helper()
	for _, q := range queries {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
}

func writeResumeFixture(t *testing.T, path, contents string) {
	t.Helper()
	mkdirResumeFixture(t, filepath.Dir(path))
	if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mkdirResumeFixture(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
}
