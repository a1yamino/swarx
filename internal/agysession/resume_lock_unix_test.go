//go:build unix

package agysession

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"
)

func TestInspectResumeDeclinesLockedSQLite(t *testing.T) {
	const lockDB = "SWARX_TEST_AGY_RESUME_LOCK_DB"
	if path := os.Getenv(lockDB); path != "" {
		db, err := sql.Open("sqlite", path)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		execResumeSQL(t, db, "BEGIN EXCLUSIVE")
		fmt.Fprint(os.Stdout, "R")
		_, _ = io.Copy(io.Discard, os.Stdin)
		execResumeSQL(t, db, "ROLLBACK")
		return
	}

	dir := t.TempDir()
	writeResumeEvidence(t, dir, "opaque", explicitResumeTurn)
	path := resumeDBPath(dir)
	if err := openResumeTestDB(t, path, "CREATE TABLE steps (idx INTEGER PRIMARY KEY)").Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInspectResumeDeclinesLockedSQLite$")
	child.Env = append(os.Environ(), lockDB+"="+path)
	child.Stderr = os.Stderr
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	output, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer child.Wait()
	defer input.Close()
	var ready [1]byte
	if _, err := io.ReadFull(output, ready[:]); err != nil || ready[0] != 'R' {
		t.Fatalf("could not hold the database lock: %v", err)
	}
	if got := InspectResume(ctx, dir, resumeTestID); got != (ResumeInspection{ResumeUnknown, ResumeSQLiteBusy}) {
		t.Fatalf("a lock must not be read as an empty database, got %+v", got)
	}
}
