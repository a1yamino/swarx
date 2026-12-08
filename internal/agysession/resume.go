package agysession

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	_ "modernc.org/sqlite"
)

type ResumeStatus string

const (
	ResumeShadowed   ResumeStatus = "shadowed"
	ResumeHistory    ResumeStatus = "history"
	ResumeForeignApp ResumeStatus = "foreign_app"
	ResumeUnknown    ResumeStatus = "unknown"
)

type ResumeReason string

const (
	ResumeEmptySQLite       ResumeReason = "empty_sqlite_with_proto_history"
	ResumeSQLiteHistory     ResumeReason = "sqlite_history"
	ResumeLegacyHistory     ResumeReason = "legacy_proto_history"
	ResumeForeignAppHistory ResumeReason = "foreign_app_history"
	ResumeInvalidLocation   ResumeReason = "invalid_location"
	ResumeSQLiteBusy        ResumeReason = "sqlite_busy"
	ResumeSQLiteUnreadable  ResumeReason = "sqlite_unreadable"
	ResumeSQLiteSchema      ResumeReason = "sqlite_schema_unknown"
	ResumeNoHistory         ResumeReason = "insufficient_history_evidence"
	ResumeCheckCancelled    ResumeReason = "check_cancelled"
)

// ResumeInspection reports storage evidence without reading a conversation
// through AGY or returning conversation contents. History is not proof of a
// successful resume. Shadowed identifies an empty SQLite store alongside
// evidence of legacy history for the same conversation. ForeignApp identifies
// a conversation stored under another Antigravity app directory (e.g. Desktop
// or IDE) that cannot be resumed directly by `agy --conversation`.
type ResumeInspection struct {
	Status    ResumeStatus
	Reason    ResumeReason
	SourceApp string
}

var resumeConversationID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var foreignAppDirs = []string{"antigravity", "antigravity-ide"}

// InspectResume examines the explicitly selected AGY data directory. It uses
// an immutable SQLite connection and declines to classify an active database
// snapshot rather than recover or checkpoint it. When no local history exists,
// it checks sibling Antigravity app directories to detect cross-app sessions.
func InspectResume(ctx context.Context, dataDir, conversationID string) ResumeInspection {
	primary := inspectResumeInDir(ctx, dataDir, conversationID)
	if primary != (ResumeInspection{Status: ResumeUnknown, Reason: ResumeNoHistory}) {
		return primary
	}
	base, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return primary
	}
	parentDir := filepath.Dir(base)
	selfDir := filepath.Base(base)
	for _, sibling := range foreignAppDirs {
		if sibling == selfDir {
			continue
		}
		res := inspectResumeInDir(ctx, filepath.Join(parentDir, sibling), conversationID)
		if res.Reason == ResumeCheckCancelled {
			return ResumeInspection{Status: ResumeUnknown, Reason: ResumeCheckCancelled}
		}
		if res.Status == ResumeHistory || res.Status == ResumeShadowed || res.Reason == ResumeSQLiteBusy {
			return ResumeInspection{Status: ResumeForeignApp, Reason: ResumeForeignAppHistory, SourceApp: sibling}
		}
	}
	return primary
}

func inspectResumeInDir(ctx context.Context, dataDir, conversationID string) ResumeInspection {
	unknown := func(reason ResumeReason) ResumeInspection { return ResumeInspection{Status: ResumeUnknown, Reason: reason} }
	if !resumeConversationID.MatchString(conversationID) || !filepath.IsAbs(dataDir) {
		return unknown(ResumeInvalidLocation)
	}
	if ctx.Err() != nil {
		return unknown(ResumeCheckCancelled)
	}
	base, err := filepath.EvalSymlinks(dataDir)
	if err != nil {
		return unknown(ResumeInvalidLocation)
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return unknown(ResumeInvalidLocation)
	}
	defer root.Close()

	stem := filepath.Join("conversations", conversationID)
	dbPath := stem + ".db"
	dbInfo, err := resumeRegularFile(root, dbPath)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return unknown(ResumeInvalidLocation)
	}
	if sqliteResumeChanges(root, dbPath) {
		return unknown(ResumeSQLiteBusy)
	}
	if dbInfo != nil {
		reason, hasHistory := resumeSQLiteHistory(ctx, root, base, dbPath, dbInfo)
		if reason != "" {
			return unknown(reason)
		}
		if hasHistory {
			return ResumeInspection{Status: ResumeHistory, Reason: ResumeSQLiteHistory}
		}
	}

	proto, err := resumeRegularFile(root, stem+".pb")
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return unknown(ResumeInvalidLocation)
	}
	if proto == nil || proto.Size() == 0 {
		return unknown(ResumeNoHistory)
	}
	logDir := filepath.Join("brain", conversationID, ".system_generated", "logs")
	history, reason := resumeTranscriptHistory(ctx, root, logDir)
	if reason != "" {
		return unknown(reason)
	}
	if !history {
		return unknown(ResumeNoHistory)
	}
	if !sameResumeDatabase(root, dbPath, dbInfo) || sqliteResumeChanges(root, dbPath) {
		return unknown(ResumeSQLiteBusy)
	}
	if dbInfo == nil {
		return ResumeInspection{Status: ResumeHistory, Reason: ResumeLegacyHistory}
	}
	return ResumeInspection{Status: ResumeShadowed, Reason: ResumeEmptySQLite}
}

// AGY paths are keyed by UUID. A symlink is not evidence about the requested
// conversation, even when its target is still within this root.
func resumeRegularFile(root *os.Root, name string) (fs.FileInfo, error) {
	parts := strings.Split(name, string(filepath.Separator))
	var info fs.FileInfo
	for i := range parts {
		var err error
		info, err = root.Lstat(filepath.Join(parts[:i+1]...))
		if err != nil {
			return nil, err
		}
		if (i < len(parts)-1 && !info.IsDir()) || (i == len(parts)-1 && !info.Mode().IsRegular()) {
			return nil, fs.ErrInvalid
		}
	}
	return info, nil
}

func sqliteResumeChanges(root *os.Root, dbPath string) bool {
	for _, suffix := range []string{"-wal", "-journal"} {
		info, err := resumeRegularFile(root, dbPath+suffix)
		if err == nil && info.Size() > 0 || err != nil && !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	return false
}

func sameResumeDatabase(root *os.Root, dbPath string, before fs.FileInfo) bool {
	after, err := resumeRegularFile(root, dbPath)
	if before == nil {
		return errors.Is(err, fs.ErrNotExist)
	}
	return err == nil && os.SameFile(before, after) && before.Size() == after.Size() && before.ModTime().Equal(after.ModTime())
}

func resumeSQLiteHistory(ctx context.Context, root *os.Root, base, dbPath string, before fs.FileInfo) (ResumeReason, bool) {
	file, err := root.Open(dbPath)
	if err != nil {
		return ResumeSQLiteUnreadable, false
	}
	defer file.Close()
	if busy, err := resumeSQLiteWriteLocked(file); err != nil || busy {
		return ResumeSQLiteBusy, false
	}

	path := url.URL{Scheme: "file", Path: filepath.Join(base, dbPath), RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", path.String())
	if err != nil {
		return ResumeSQLiteUnreadable, false
	}
	defer db.Close()

	var stepsTable, hasSteps bool
	err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'steps' AND type = 'table')").Scan(&stepsTable)
	if err == nil && stepsTable {
		err = db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM steps)").Scan(&hasSteps)
	}
	if ctx.Err() != nil {
		return ResumeCheckCancelled, false
	}
	if busy, err := resumeSQLiteWriteLocked(file); err != nil || busy ||
		!sameResumeDatabase(root, dbPath, before) || sqliteResumeChanges(root, dbPath) {
		return ResumeSQLiteBusy, false
	}
	if err != nil {
		return ResumeSQLiteUnreadable, false
	}
	if !stepsTable {
		return ResumeSQLiteSchema, false
	}
	return "", hasSteps
}

func resumeTranscriptHistory(ctx context.Context, root *os.Root, logDir string) (bool, ResumeReason) {
	for _, name := range []string{"transcript.jsonl", "transcript_full.jsonl"} {
		path := filepath.Join(logDir, name)
		if _, err := resumeRegularFile(root, path); err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return false, ResumeInvalidLocation
		}
		file, err := root.Open(path)
		if err != nil {
			return false, ResumeNoHistory
		}
		history, reason := transcriptShowsUserHistory(ctx, file)
		file.Close()
		if history || reason != "" {
			return history, reason
		}
	}
	return false, ""
}

func transcriptShowsUserHistory(ctx context.Context, file io.Reader) (bool, ResumeReason) {
	reader := bufio.NewReader(file)
	for {
		if ctx.Err() != nil {
			return false, ResumeCheckCancelled
		}
		line, err := reader.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return false, ResumeNoHistory
		}
		// Decode only the event envelope. Fields containing conversation
		// text and tool data are skipped, even in very long records.
		var event transcriptRecord
		if json.Unmarshal(line, &event) == nil && event.StepIndex != nil && *event.StepIndex >= 0 &&
			event.Type == "USER_INPUT" && event.Source == "USER_EXPLICIT" {
			return true, ""
		}
		if err == io.EOF {
			return false, ""
		}
	}
}
