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

	"github.com/a1yamino/swarx/internal/testutil"
)

func TestInspectResumeDeclinesLockedSQLite(t *testing.T) {
	const lockDB = "SWARX_TEST_AGY_RESUME_LOCK_DB"
	if path := os.Getenv(lockDB); path != "" {
		db, err := sql.Open("sqlite", path)
		testutil.NoError(t, err)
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
	testutil.NoError(t, openResumeTestDB(t, path, "CREATE TABLE steps (idx INTEGER PRIMARY KEY)").Close())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestInspectResumeDeclinesLockedSQLite$")
	child.Env = append(os.Environ(), lockDB+"="+path)
	child.Stderr = os.Stderr
	input, err := child.StdinPipe()
	testutil.NoError(t, err)
	defer input.Close()
	output, err := child.StdoutPipe()
	testutil.NoError(t, err)
	testutil.NoError(t, child.Start())
	defer child.Wait()
	defer input.Close()
	var ready [1]byte
	if _, err := io.ReadFull(output, ready[:]); err != nil || ready[0] != 'R' {
		t.Fatalf("could not hold the database lock: %v", err)
	}
	if got := InspectResume(ctx, dir, resumeTestID); got != (ResumeInspection{Status: ResumeUnknown, Reason: ResumeSQLiteBusy}) {
		t.Fatalf("a lock must not be read as an empty database, got %+v", got)
	}
}
