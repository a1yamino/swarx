package agysession

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/testutil"
)

const (
	resumeTestID       = "fa20be41-315f-43dc-9ed7-9d16bdca53f0"
	explicitResumeTurn = `{"step_index":0,"type":"USER_INPUT","source":"USER_EXPLICIT"}` + "\n"
)

func assertResume(t *testing.T, dir, id string, status ResumeStatus, reason ResumeReason) {
	t.Helper()
	if got, want := InspectResume(context.Background(), dir, id), (ResumeInspection{Status: status, Reason: reason}); got != want {
		t.Fatalf("InspectResume(%q, %q) = %+v, want %+v", dir, id, got, want)
	}
}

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
				testutil.NoError(t, openResumeTestDB(t, path, "CREATE TABLE other (idx INTEGER PRIMARY KEY)").Close())
			case "empty", "populated":
				db := openResumeTestDB(t, path, "CREATE TABLE steps (idx INTEGER PRIMARY KEY, step_payload BLOB)")
				if tc.sqlite == "populated" {
					execResumeSQL(t, db, "INSERT INTO steps (idx, step_payload) VALUES (1, X'0102')")
				}
				testutil.NoError(t, db.Close())
			}
			assertResume(t, dir, resumeTestID, tc.status, tc.reason)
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
		assertResume(t, dir, id, ResumeUnknown, ResumeInvalidLocation)
	}
	assertResume(t, ".", resumeTestID, ResumeUnknown, ResumeInvalidLocation)

	file := resumeDBPath(t.TempDir())
	testutil.NoError(t, openResumeTestDB(t, file, "CREATE TABLE steps (idx INTEGER PRIMARY KEY)").Close())
	testutil.NoError(t, os.MkdirAll(filepath.Join(dir, "conversations"), 0o700))
	testutil.NoError(t, os.Symlink(file, resumeDBPath(dir)))
	assertResume(t, dir, resumeTestID, ResumeUnknown, ResumeInvalidLocation)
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
	assertResume(t, dir, resumeTestID, ResumeUnknown, ResumeSQLiteBusy)
	after, err := os.Stat(path + "-wal")
	if err != nil || info.Size() != after.Size() || !info.ModTime().Equal(after.ModTime()) {
		t.Fatalf("inspection changed the WAL: %v", err)
	}
	execResumeSQL(t, db, "PRAGMA wal_checkpoint(TRUNCATE)")
	assertResume(t, dir, resumeTestID, ResumeHistory, ResumeSQLiteHistory)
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
	testutil.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	db, err := sql.Open("sqlite", path)
	testutil.NoError(t, err)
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
	testutil.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
	testutil.NoError(t, os.WriteFile(path, []byte(contents), 0o600))
}

func TestInspectResumeDetectsForeignAppHistory(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sibling   string
		walActive bool
		populated bool
		localPop  bool
		want      ResumeInspection
	}{
		{
			name:      "desktop SQLite history",
			sibling:   "antigravity",
			populated: true,
			want:      ResumeInspection{Status: ResumeForeignApp, Reason: ResumeForeignAppHistory, SourceApp: "antigravity"},
		},
		{
			name:      "desktop active WAL busy",
			sibling:   "antigravity",
			walActive: true,
			want:      ResumeInspection{Status: ResumeForeignApp, Reason: ResumeForeignAppHistory, SourceApp: "antigravity"},
		},
		{
			name:      "IDE SQLite history",
			sibling:   "antigravity-ide",
			populated: true,
			want:      ResumeInspection{Status: ResumeForeignApp, Reason: ResumeForeignAppHistory, SourceApp: "antigravity-ide"},
		},
		{
			name:    "empty 0-step DB in sibling is not foreign history",
			sibling: "antigravity",
			want:    ResumeInspection{Status: ResumeUnknown, Reason: ResumeNoHistory},
		},
		{
			name:      "local CLI history takes precedence over sibling",
			sibling:   "antigravity",
			populated: true,
			localPop:  true,
			want:      ResumeInspection{Status: ResumeHistory, Reason: ResumeSQLiteHistory},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cliDir := filepath.Join(root, "antigravity-cli")
			sibDir := filepath.Join(root, tc.sibling)
			testutil.NoError(t, os.MkdirAll(cliDir, 0o700))

			sibPath := resumeDBPath(sibDir)
			if tc.walActive {
				db := openResumeTestDB(t, sibPath,
					"PRAGMA journal_mode=WAL", "PRAGMA wal_autocheckpoint=0",
					"CREATE TABLE steps (idx INTEGER PRIMARY KEY)", "PRAGMA wal_checkpoint(TRUNCATE)",
					"INSERT INTO steps (idx) VALUES (1)")
				_ = db
			} else {
				db := openResumeTestDB(t, sibPath, "CREATE TABLE steps (idx INTEGER PRIMARY KEY)")
				if tc.populated {
					execResumeSQL(t, db, "INSERT INTO steps (idx) VALUES (1)")
				}
				testutil.NoError(t, db.Close())
			}

			if tc.localPop {
				localDB := openResumeTestDB(t, resumeDBPath(cliDir), "CREATE TABLE steps (idx INTEGER PRIMARY KEY)")
				execResumeSQL(t, localDB, "INSERT INTO steps (idx) VALUES (1)")
				testutil.NoError(t, localDB.Close())
			}

			got := InspectResume(context.Background(), cliDir, resumeTestID)
			if got != tc.want {
				t.Fatalf("InspectResume = %+v, want %+v", got, tc.want)
			}
		})
	}
}
