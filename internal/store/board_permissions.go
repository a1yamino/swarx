package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

// --- Board Posts (atomic per-task seq) ---

// AppendBoardPost atomically assigns the next monotonic per-task seq and
// inserts the post inside an IMMEDIATE write transaction.
func (s *Store) AppendBoardPost(ctx context.Context, post protocol.BoardPost) (protocol.BoardPost, error) {
	return s.appendBoardPost(ctx, post, nil)
}

// AppendOpenTaskBoardPost checks that the task is still open in the same
// transaction that records evidence used by completion.
func (s *Store) AppendOpenTaskBoardPost(ctx context.Context, post protocol.BoardPost) (protocol.BoardPost, error) {
	return s.appendBoardPost(ctx, post, func(conn *sql.Conn, post *protocol.BoardPost) error {
		return requireTaskOpen(ctx, conn, post.TaskID)
	})
}

// AppendWorkflowPost checks the open round, member state, and board history
// in the same write transaction as the workflow post.
func (s *Store) AppendWorkflowPost(ctx context.Context, post protocol.BoardPost, check func(*protocol.BoardPost, int, []protocol.Worker, []protocol.BoardPost) error) (protocol.BoardPost, error) {
	return s.appendBoardPost(ctx, post, func(conn *sql.Conn, post *protocol.BoardPost) error {
		round, err := requireTaskOpenRound(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		workers, err := listWorkers(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		posts, err := listBoardPosts(ctx, conn, post.TaskID, 0, 0)
		if err != nil {
			return err
		}
		return check(post, round, workers, posts)
	})
}

// AppendSubmission records the worker's new anchor and withdraws its previous
// merge approval only after the current assignment and round have been checked.
func (s *Store) AppendSubmission(ctx context.Context, post protocol.BoardPost, worker protocol.Worker, check func([]protocol.Worker, []protocol.BoardPost) error) (protocol.BoardPost, error) {
	return s.appendBoardPost(ctx, post, func(conn *sql.Conn, post *protocol.BoardPost) error {
		round, err := requireTaskOpenRound(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		if worker.Round != round {
			return protocol.NewError(protocol.ErrConflict, "submission belongs to a previous collaboration round")
		}
		workers, err := listWorkers(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		posts, err := listBoardPosts(ctx, conn, post.TaskID, 0, 0)
		if err != nil {
			return err
		}
		if err := check(workers, posts); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `UPDATE workers SET worktree_path=?, branch_name=?, base_sha=?, head_sha=?, verified_sha='', updated_at=? WHERE id=? AND task_id=?`,
			worker.WorktreePath, worker.BranchName, worker.BaseSHA, worker.HeadSHA, formatTime(post.CreatedAt), worker.ID, post.TaskID)
		if err != nil {
			return err
		}
		return deleteWaitingMerge(ctx, conn, post.TaskID, worker.ID)
	})
}

// AppendVerificationReport writes the verdict and its effects on merge eligibility together.
func (s *Store) AppendVerificationReport(ctx context.Context, workerID string, post protocol.BoardPost, check func(int, []protocol.Worker, []protocol.BoardPost) error) (protocol.BoardPost, int, error) {
	var reworkCount int
	report, err := s.appendBoardPost(ctx, post, func(conn *sql.Conn, post *protocol.BoardPost) error {
		round, err := requireTaskOpenRound(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		if check != nil {
			workers, err := listWorkers(ctx, conn, post.TaskID)
			if err != nil {
				return err
			}
			posts, err := listBoardPosts(ctx, conn, post.TaskID, 0, 0)
			if err != nil {
				return err
			}
			if err := check(round, workers, posts); err != nil {
				return err
			}
		}
		switch post.Kind {
		case protocol.PostVerifyPass:
			_, err := conn.ExecContext(ctx, "UPDATE workers SET verified_sha = ?, rework_count = 0, updated_at = ? WHERE id = ?",
				post.RefSHA, formatTime(post.CreatedAt), workerID)
			return err
		case protocol.PostVerifyFail:
			if err := conn.QueryRowContext(ctx, `
UPDATE workers SET verified_sha = '', rework_count = rework_count + 1, updated_at = ?
WHERE id = ? RETURNING rework_count`, formatTime(post.CreatedAt), workerID).Scan(&reworkCount); err != nil {
				return err
			}
			if post.Metadata == nil {
				post.Metadata = make(map[string]any)
			}
			post.Metadata["rework_count"] = reworkCount
			return deleteWaitingMerge(ctx, conn, post.TaskID, workerID)
		default:
			return protocol.Errorf(protocol.ErrInvalidArgument, "invalid verification report kind %q", post.Kind)
		}
	})
	return report, reworkCount, err
}

// CompleteTask records the decision and closes the task in the same transaction
// that checks its worker and board state.
func (s *Store) CompleteTask(ctx context.Context, post protocol.BoardPost, review func(*protocol.BoardPost, []protocol.Worker, []protocol.BoardPost) error) (protocol.BoardPost, []protocol.Worker, error) {
	var workers []protocol.Worker
	completed, err := s.appendBoardPost(ctx, post, func(conn *sql.Conn, post *protocol.BoardPost) error {
		if err := requireTaskOpen(ctx, conn, post.TaskID); err != nil {
			return err
		}
		var err error
		workers, err = listWorkers(ctx, conn, post.TaskID)
		if err != nil {
			return err
		}
		posts, err := listBoardPosts(ctx, conn, post.TaskID, 0, 0)
		if err != nil {
			return err
		}
		if err := review(post, workers, posts); err != nil {
			return err
		}
		at := formatTime(post.CreatedAt)
		if _, err := conn.ExecContext(ctx, "UPDATE tasks SET status = ?, updated_at = ? WHERE id = ?",
			protocol.TaskCompleted, at, post.TaskID); err != nil {
			return err
		}
		_, err = conn.ExecContext(ctx, `
UPDATE workers SET status = ?, updated_at = ? WHERE task_id = ?
AND status IN (?, ?, ?, ?, ?)`, protocol.WorkerStopped, at, post.TaskID,
			protocol.WorkerStarting, protocol.WorkerRunning, protocol.WorkerIdle,
			protocol.WorkerWaitingPermission, protocol.WorkerWaitingClarification)
		return err
	})
	return completed, workers, err
}

func (s *Store) appendBoardPost(ctx context.Context, post protocol.BoardPost, beforeInsert func(*sql.Conn, *protocol.BoardPost) error) (protocol.BoardPost, error) {
	if strings.TrimSpace(post.TaskID) == "" {
		return protocol.BoardPost{}, protocol.NewError(protocol.ErrInvalidArgument, "board post task_id is required")
	}
	if strings.TrimSpace(post.AuthorID) == "" {
		return protocol.BoardPost{}, protocol.NewError(protocol.ErrInvalidArgument, "board post author_id is required")
	}
	if !post.Kind.Valid() {
		return protocol.BoardPost{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid board post kind %q", post.Kind)
	}
	if post.ID == "" {
		post.ID = generateID("post")
	}
	if post.CreatedAt.IsZero() {
		post.CreatedAt = time.Now().UTC()
	}

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if beforeInsert != nil {
			if err := beforeInsert(conn, &post); err != nil {
				return err
			}
		}
		recipJSON, err := marshalStringSlice(post.Recipients)
		if err != nil {
			return err
		}
		metaJSON := "{}"
		if len(post.Metadata) > 0 {
			data, err := json.Marshal(post.Metadata)
			if err != nil {
				return err
			}
			metaJSON = string(data)
		}
		var nextSeq int64
		if err := conn.QueryRowContext(ctx,
			"SELECT COALESCE(MAX(seq), 0) + 1 FROM board_posts WHERE task_id = ?",
			post.TaskID,
		).Scan(&nextSeq); err != nil {
			return err
		}
		post.Seq = nextSeq
		_, err = conn.ExecContext(ctx, `
INSERT INTO board_posts(
	id, task_id, seq, author_id, kind, recipients_json, ref_sha, body, metadata_json, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			post.ID, post.TaskID, post.Seq, post.AuthorID, string(post.Kind),
			recipJSON, post.RefSHA, post.Body, metaJSON, formatTime(post.CreatedAt),
		)
		return err
	})
	if err != nil {
		return protocol.BoardPost{}, err
	}
	return post, nil
}

// A new submission of the same SHA supersedes its previous verdict.
func (s *Store) LatestVerificationKind(ctx context.Context, taskID, workerID, refSHA string) (protocol.PostKind, error) {
	var kind protocol.PostKind
	err := s.db.QueryRowContext(ctx, `
SELECT kind FROM board_posts
WHERE task_id = ? AND ref_sha = ? AND (
	(kind = 'submit_verify' AND json_extract(metadata_json, '$.author_worker_id') = ?)
	OR (kind IN ('verify_pass', 'verify_fail') AND json_extract(metadata_json, '$.target_worker_id') = ?)
)
ORDER BY seq DESC LIMIT 1`, taskID, refSHA, workerID, workerID).Scan(&kind)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return kind, err
}

// RevokeWorkerVerification removes a legacy approval that a newer board entry invalidated.
func (s *Store) RevokeWorkerVerification(ctx context.Context, taskID, workerID string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if _, err := conn.ExecContext(ctx, "UPDATE workers SET verified_sha = '' WHERE id = ?", workerID); err != nil {
			return err
		}
		return deleteWaitingMerge(ctx, conn, taskID, workerID)
	})
}

func (s *Store) GetBoardPost(ctx context.Context, taskID string, seq int64) (protocol.BoardPost, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, task_id, seq, author_id, kind, recipients_json, ref_sha, body, metadata_json, created_at
FROM board_posts WHERE task_id = ? AND seq = ?`, taskID, seq)
	post, err := scanBoardPost(row)
	if err != nil {
		return protocol.BoardPost{}, mapNotFound(err, "board_post", fmt.Sprintf("%s#%d", taskID, seq))
	}
	return post, nil
}

// ListBoardPosts returns board posts for taskID with seq > sinceSeq in
// ascending sequence order. If limit > 0, at most limit posts are returned.
func (s *Store) ListBoardPosts(ctx context.Context, taskID string, sinceSeq int64, limit int) ([]protocol.BoardPost, error) {
	return listBoardPosts(ctx, s.db, taskID, sinceSeq, limit)
}

func listBoardPosts(ctx context.Context, db rowQuerier, taskID string, sinceSeq int64, limit int) ([]protocol.BoardPost, error) {
	q := `
SELECT id, task_id, seq, author_id, kind, recipients_json, ref_sha, body, metadata_json, created_at
FROM board_posts
WHERE task_id = ? AND seq > ?
ORDER BY seq ASC`
	if limit > 0 {
		q += fmt.Sprintf(" LIMIT %d", limit)
	}
	return queryBoardPosts(ctx, db, q, taskID, sinceSeq)
}

// ListBoardPostsBySeqs returns board posts matching the deduplicated, strictly
// positive sequence numbers in ascending seq order.
func (s *Store) ListBoardPostsBySeqs(ctx context.Context, taskID string, seqs []int64) ([]protocol.BoardPost, error) {
	if strings.TrimSpace(taskID) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
	}
	if len(seqs) == 0 {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "seqs must not be empty")
	}
	seen := make(map[int64]bool, len(seqs))
	unique := make([]int64, 0, len(seqs))
	for _, seq := range seqs {
		if seq <= 0 {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "board post seq must be positive, got %d", seq)
		}
		if seen[seq] {
			continue
		}
		seen[seq] = true
		unique = append(unique, seq)
	}

	placeholders := make([]string, len(unique))
	args := make([]any, 0, 1+len(unique))
	args = append(args, taskID)
	for i, seq := range unique {
		placeholders[i] = "?"
		args = append(args, seq)
	}
	q := fmt.Sprintf(`
SELECT id, task_id, seq, author_id, kind, recipients_json, ref_sha, body, metadata_json, created_at
FROM board_posts
WHERE task_id = ? AND seq IN (%s)
ORDER BY seq ASC`, strings.Join(placeholders, ", "))
	return s.queryBoardPosts(ctx, q, args...)
}

// ListClarificationHistory returns the questions and replies needed to derive
// pending clarifications independently of each member's read cursor.
func (s *Store) ListClarificationHistory(ctx context.Context, taskID string) ([]protocol.BoardPost, error) {
	return s.queryBoardPosts(ctx, `
SELECT id, task_id, seq, author_id, kind, recipients_json, ref_sha, body, metadata_json, created_at
FROM board_posts
WHERE task_id = ? AND kind IN (?, ?, ?, ?)
ORDER BY seq ASC`, taskID, protocol.PostClarification, protocol.PostReply, protocol.PostTaskCompleted, protocol.PostTaskReopened)
}

func (s *Store) queryBoardPosts(ctx context.Context, query string, args ...any) ([]protocol.BoardPost, error) {
	return queryBoardPosts(ctx, s.db, query, args...)
}

func queryBoardPosts(ctx context.Context, db rowQuerier, query string, args ...any) ([]protocol.BoardPost, error) {
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.BoardPost
	for rows.Next() {
		p, err := scanBoardPost(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// LatestBoardSeq returns the highest seq on taskID's board, or 0 if empty.
func (s *Store) LatestBoardSeq(ctx context.Context, taskID string) (int64, error) {
	var seq int64
	err := s.db.QueryRowContext(ctx, "SELECT COALESCE(MAX(seq), 0) FROM board_posts WHERE task_id = ?", taskID).Scan(&seq)
	return seq, err
}

func scanBoardPost(sc scanner) (protocol.BoardPost, error) {
	var p protocol.BoardPost
	var kindRaw, recipRaw, metaRaw, createdRaw string
	if err := sc.Scan(
		&p.ID, &p.TaskID, &p.Seq, &p.AuthorID, &kindRaw,
		&recipRaw, &p.RefSHA, &p.Body, &metaRaw, &createdRaw,
	); err != nil {
		return protocol.BoardPost{}, err
	}
	p.Kind = protocol.PostKind(kindRaw)
	var err error
	if p.Recipients, err = unmarshalStringSlice(recipRaw); err != nil {
		return protocol.BoardPost{}, err
	}
	metaRaw = strings.TrimSpace(metaRaw)
	if metaRaw != "" && metaRaw != "{}" && metaRaw != "null" {
		if err := json.Unmarshal([]byte(metaRaw), &p.Metadata); err != nil {
			return protocol.BoardPost{}, err
		}
	}
	if p.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.BoardPost{}, err
	}
	return p, nil
}

// --- Member Cursors & Unread / Unprocessed Queries ---

// GetMemberCursor returns a member's cursor, returning zero sequences if no row
// exists yet for (taskID, memberID).
func (s *Store) GetMemberCursor(ctx context.Context, taskID, memberID string) (protocol.MemberCursor, error) {
	var c protocol.MemberCursor
	var updatedRaw string
	err := s.db.QueryRowContext(ctx, `
SELECT task_id, member_id, last_read_seq, last_processed_seq, updated_at
FROM member_cursors WHERE task_id = ? AND member_id = ?`, taskID, memberID).
		Scan(&c.TaskID, &c.MemberID, &c.LastReadSeq, &c.LastProcessedSeq, &updatedRaw)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.MemberCursor{TaskID: taskID, MemberID: memberID}, nil
	}
	if err != nil {
		return protocol.MemberCursor{}, err
	}
	c.UpdatedAt, err = parseTime(updatedRaw)
	return c, err
}

// ListMemberCursors returns all persisted board cursors for taskID ordered by member_id.
func (s *Store) ListMemberCursors(ctx context.Context, taskID string) ([]protocol.MemberCursor, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT task_id, member_id, last_read_seq, last_processed_seq, updated_at
FROM member_cursors
WHERE task_id = ?
ORDER BY member_id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.MemberCursor
	for rows.Next() {
		var c protocol.MemberCursor
		var updatedRaw string
		if err := rows.Scan(&c.TaskID, &c.MemberID, &c.LastReadSeq, &c.LastProcessedSeq, &updatedRaw); err != nil {
			return nil, err
		}
		if c.UpdatedAt, err = parseTime(updatedRaw); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// MarkRead monotonically advances last_read_seq for (taskID, memberID).
func (s *Store) MarkRead(ctx context.Context, taskID, memberID string, seq int64) (protocol.MemberCursor, error) {
	return s.advanceCursor(ctx, taskID, memberID, seq, 0)
}

// MarkProcessed monotonically advances last_processed_seq (and ensures
// last_read_seq is at least as high) for (taskID, memberID).
func (s *Store) MarkProcessed(ctx context.Context, taskID, memberID string, seq int64) (protocol.MemberCursor, error) {
	return s.advanceCursor(ctx, taskID, memberID, seq, seq)
}

func (s *Store) advanceCursor(ctx context.Context, taskID, memberID string, readSeq, processedSeq int64) (protocol.MemberCursor, error) {
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(memberID) == "" {
		return protocol.MemberCursor{}, protocol.NewError(protocol.ErrInvalidArgument, "task_id and member_id are required")
	}
	if processedSeq > readSeq {
		readSeq = processedSeq
	}

	var out protocol.MemberCursor
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		now := time.Now().UTC()
		_, err := conn.ExecContext(ctx, `
INSERT INTO member_cursors(task_id, member_id, last_read_seq, last_processed_seq, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(task_id, member_id) DO UPDATE SET
	last_read_seq = MAX(member_cursors.last_read_seq, excluded.last_read_seq),
	last_processed_seq = MAX(member_cursors.last_processed_seq, excluded.last_processed_seq),
	updated_at = excluded.updated_at`,
			taskID, memberID, readSeq, processedSeq, formatTime(now),
		)
		if err != nil {
			return err
		}
		var updatedRaw string
		if err := conn.QueryRowContext(ctx, `
SELECT task_id, member_id, last_read_seq, last_processed_seq, updated_at
FROM member_cursors WHERE task_id = ? AND member_id = ?`, taskID, memberID).
			Scan(&out.TaskID, &out.MemberID, &out.LastReadSeq, &out.LastProcessedSeq, &updatedRaw); err != nil {
			return err
		}
		out.UpdatedAt, err = parseTime(updatedRaw)
		return err
	})
	return out, err
}

// ListUnreadPosts returns all posts in taskID with seq > member's last_read_seq.
func (s *Store) ListUnreadPosts(ctx context.Context, taskID, memberID string) ([]protocol.BoardPost, error) {
	cur, err := s.GetMemberCursor(ctx, taskID, memberID)
	if err != nil {
		return nil, err
	}
	return s.ListBoardPosts(ctx, taskID, cur.LastReadSeq, 0)
}

// ListUnprocessedPosts returns all posts in taskID with
// seq > member's last_processed_seq.
func (s *Store) ListUnprocessedPosts(ctx context.Context, taskID, memberID string) ([]protocol.BoardPost, error) {
	cur, err := s.GetMemberCursor(ctx, taskID, memberID)
	if err != nil {
		return nil, err
	}
	return s.ListBoardPosts(ctx, taskID, cur.LastProcessedSeq, 0)
}

// ListUnprocessedAddressedPosts returns posts with seq > last_processed_seq
// authored by someone else and explicitly addressed to memberID or "all".
// This is the exact wakeup query that prevents duplicate member wakeups.
func (s *Store) ListUnprocessedAddressedPosts(ctx context.Context, taskID, memberID string) ([]protocol.BoardPost, error) {
	posts, err := s.ListUnprocessedPosts(ctx, taskID, memberID)
	if err != nil {
		return nil, err
	}
	var matched []protocol.BoardPost
	for _, p := range posts {
		if p.AuthorID == memberID {
			continue
		}
		if isAddressedTo(p.Recipients, memberID) {
			matched = append(matched, p)
		}
	}
	return matched, nil
}

func isAddressedTo(recipients []string, memberID string) bool {
	for _, r := range recipients {
		trimmed := strings.TrimPrefix(strings.TrimSpace(r), "@")
		if trimmed == memberID || trimmed == protocol.MemberAll {
			return true
		}
	}
	return false
}

// --- Permission Requests (Audit CRUD) ---

// CreatePermissionRequest inserts a permission audit record (either pending or
// already resolved by policy_auto / always_allow).
func (s *Store) CreatePermissionRequest(ctx context.Context, req protocol.PermissionRequest) (protocol.PermissionRequest, error) {
	if strings.TrimSpace(req.TaskID) == "" || strings.TrimSpace(req.WorkerID) == "" {
		return protocol.PermissionRequest{}, protocol.NewError(protocol.ErrInvalidArgument, "permission request requires task_id and worker_id")
	}
	if strings.TrimSpace(req.ToolName) == "" {
		return protocol.PermissionRequest{}, protocol.NewError(protocol.ErrInvalidArgument, "permission request requires tool_name")
	}
	if req.ID == "" {
		req.ID = generateID("perm")
	}
	if req.Decision == "" {
		req.Decision = protocol.DecisionPending
	}
	if !req.Decision.Valid() {
		return protocol.PermissionRequest{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid decision %q", req.Decision)
	}
	if req.Decision.Resolved() {
		if !req.DecidedBy.Valid() {
			return protocol.PermissionRequest{}, protocol.Errorf(protocol.ErrInvalidArgument, "resolved permission request requires valid decided_by, got %q", req.DecidedBy)
		}
	} else if req.DecidedBy != "" && !req.DecidedBy.Valid() {
		return protocol.PermissionRequest{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid decided_by %q", req.DecidedBy)
	}
	if req.CreatedAt.IsZero() {
		req.CreatedAt = time.Now().UTC()
	}
	if req.Decision.Resolved() && req.ResolvedAt == nil {
		now := req.CreatedAt
		req.ResolvedAt = &now
	}

	rawParams := "{}"
	if len(req.RawParams) > 0 {
		if !json.Valid(req.RawParams) {
			return protocol.PermissionRequest{}, protocol.NewError(protocol.ErrInvalidArgument, "raw_params must be valid JSON")
		}
		rawParams = string(req.RawParams)
	}

	var resolvedRaw sql.NullString
	if req.ResolvedAt != nil {
		resolvedRaw = sql.NullString{String: formatTime(*req.ResolvedAt), Valid: true}
	}

	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
INSERT INTO permission_requests(
	id, task_id, worker_id, tool_name, command_or_path, raw_params_json,
	matched_rule, decision, decided_by, non_delegable, reason, created_at, resolved_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			req.ID, req.TaskID, req.WorkerID, req.ToolName, req.CommandOrPath, rawParams,
			req.MatchedRule, string(req.Decision), string(req.DecidedBy),
			boolToInt(req.NonDelegable), req.Reason, formatTime(req.CreatedAt), resolvedRaw,
		)
		return err
	})
	if err != nil {
		return protocol.PermissionRequest{}, err
	}
	if len(req.RawParams) == 0 {
		req.RawParams = json.RawMessage(rawParams)
	}
	return req, nil
}

func (s *Store) GetPermissionRequest(ctx context.Context, id string) (protocol.PermissionRequest, error) {
	row := s.db.QueryRowContext(ctx, `
SELECT id, task_id, worker_id, tool_name, command_or_path, raw_params_json,
       matched_rule, decision, decided_by, non_delegable, reason, created_at, resolved_at
FROM permission_requests WHERE id = ?`, id)
	req, err := scanPermissionRequest(row)
	if err != nil {
		return protocol.PermissionRequest{}, mapNotFound(err, "permission_request", id)
	}
	return req, nil
}

// ListPermissionRequests returns permission audit rows for taskID ordered by
// creation time. If decisionFilter is empty, all rows are returned.
func (s *Store) ListPermissionRequests(ctx context.Context, taskID string, decisionFilter protocol.Decision) ([]protocol.PermissionRequest, error) {
	q := `
SELECT id, task_id, worker_id, tool_name, command_or_path, raw_params_json,
       matched_rule, decision, decided_by, non_delegable, reason, created_at, resolved_at
FROM permission_requests WHERE task_id = ?`
	args := []any{taskID}
	if decisionFilter != "" {
		q += " AND decision = ?"
		args = append(args, string(decisionFilter))
	}
	q += " ORDER BY created_at ASC, id ASC"

	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.PermissionRequest
	for rows.Next() {
		r, err := scanPermissionRequest(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ResolvePermissionRequest atomically transitions a pending permission request
// to allow or deny with a mandatory decided_by audit attribution. Attempting to
// resolve an already-resolved request returns protocol.ErrConflict.
func (s *Store) ResolvePermissionRequest(
	ctx context.Context,
	id string,
	decision protocol.Decision,
	decidedBy protocol.DecidedBy,
	reason string,
) (protocol.PermissionRequest, error) {
	if !decision.Resolved() {
		return protocol.PermissionRequest{}, protocol.Errorf(protocol.ErrInvalidArgument, "resolution decision must be allow or deny, got %q", decision)
	}
	if !decidedBy.Valid() {
		return protocol.PermissionRequest{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid decided_by %q", decidedBy)
	}

	var updated protocol.PermissionRequest
	err := s.withWriteTx(ctx, func(conn *sql.Conn) error {
		row := conn.QueryRowContext(ctx, `
SELECT id, task_id, worker_id, tool_name, command_or_path, raw_params_json,
       matched_rule, decision, decided_by, non_delegable, reason, created_at, resolved_at
FROM permission_requests WHERE id = ?`, id)
		existing, err := scanPermissionRequest(row)
		if err != nil {
			return mapNotFound(err, "permission_request", id)
		}
		if existing.Decision != protocol.DecisionPending {
			return protocol.Errorf(protocol.ErrConflict, "permission_request %q is already resolved (%s by %s)", id, existing.Decision, existing.DecidedBy)
		}

		now := time.Now().UTC()
		finalReason := existing.Reason
		if strings.TrimSpace(reason) != "" {
			finalReason = reason
		}
		if _, err := conn.ExecContext(ctx, `
UPDATE permission_requests
SET decision = ?, decided_by = ?, reason = ?, resolved_at = ?
WHERE id = ? AND decision = ?`,
			string(decision), string(decidedBy), finalReason, formatTime(now),
			id, string(protocol.DecisionPending),
		); err != nil {
			return err
		}
		existing.Decision = decision
		existing.DecidedBy = decidedBy
		existing.Reason = finalReason
		existing.ResolvedAt = &now
		updated = existing
		return nil
	})
	return updated, err
}

func scanPermissionRequest(sc scanner) (protocol.PermissionRequest, error) {
	var r protocol.PermissionRequest
	var rawParams, decisionRaw, decidedByRaw, createdRaw string
	var nonDelegable int
	var resolvedRaw sql.NullString
	if err := sc.Scan(
		&r.ID, &r.TaskID, &r.WorkerID, &r.ToolName, &r.CommandOrPath, &rawParams,
		&r.MatchedRule, &decisionRaw, &decidedByRaw, &nonDelegable, &r.Reason, &createdRaw, &resolvedRaw,
	); err != nil {
		return protocol.PermissionRequest{}, err
	}
	if rawParams != "" {
		r.RawParams = json.RawMessage(rawParams)
	}
	r.Decision = protocol.Decision(decisionRaw)
	r.DecidedBy = protocol.DecidedBy(decidedByRaw)
	r.NonDelegable = nonDelegable != 0
	var err error
	if r.CreatedAt, err = parseTime(createdRaw); err != nil {
		return protocol.PermissionRequest{}, err
	}
	if resolvedRaw.Valid && resolvedRaw.String != "" {
		ts, err := parseTime(resolvedRaw.String)
		if err != nil {
			return protocol.PermissionRequest{}, err
		}
		r.ResolvedAt = &ts
	}
	return r, nil
}

// --- Waiting Merges (durable merge pause state) ---

// UpsertWaitingMerge persists or updates a merge pause record for (taskID, workerID).
func (s *Store) UpsertWaitingMerge(ctx context.Context, taskID string, info protocol.MergeConflictInfo) error {
	if strings.TrimSpace(taskID) == "" || strings.TrimSpace(info.WorkerID) == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "waiting_merge requires task_id and worker_id")
	}
	conflictedJSON, err := marshalStringSlice(info.ConflictedFiles)
	if err != nil {
		return err
	}
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, `
INSERT INTO waiting_merges(
	task_id, worker_id, worker_name, branch_name, base_sha, head_sha,
	reason, conflicted_json, message, updated_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(task_id, worker_id) DO UPDATE SET
	worker_name = excluded.worker_name,
	branch_name = excluded.branch_name,
	base_sha = excluded.base_sha,
	head_sha = excluded.head_sha,
	reason = excluded.reason,
	conflicted_json = excluded.conflicted_json,
	message = excluded.message,
	updated_at = excluded.updated_at`,
			taskID, info.WorkerID, info.WorkerName, info.BranchName, info.BaseSHA, info.HeadSHA,
			info.Reason, conflictedJSON, info.Message, formatTime(time.Now().UTC()),
		)
		return err
	})
}

// DeleteWaitingMerge removes the merge pause record for a single worker in a task.
func (s *Store) DeleteWaitingMerge(ctx context.Context, taskID, workerID string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		return deleteWaitingMerge(ctx, conn, taskID, workerID)
	})
}

func deleteWaitingMerge(ctx context.Context, conn *sql.Conn, taskID, workerID string) error {
	_, err := conn.ExecContext(ctx, "DELETE FROM waiting_merges WHERE task_id = ? AND worker_id = ?", taskID, workerID)
	return err
}

// DeleteTaskWaitingMerges removes all merge pause records for a task.
func (s *Store) DeleteTaskWaitingMerges(ctx context.Context, taskID string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		_, err := conn.ExecContext(ctx, "DELETE FROM waiting_merges WHERE task_id = ?", taskID)
		return err
	})
}

// ListWaitingMerges returns all persisted merge pause records for taskID.
func (s *Store) ListWaitingMerges(ctx context.Context, taskID string) ([]protocol.MergeConflictInfo, error) {
	rows, err := s.db.QueryContext(ctx, `
SELECT worker_id, worker_name, branch_name, base_sha, head_sha, reason, conflicted_json, message
FROM waiting_merges
WHERE task_id = ?
ORDER BY updated_at ASC, worker_id ASC`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []protocol.MergeConflictInfo
	for rows.Next() {
		var info protocol.MergeConflictInfo
		var conflictedRaw string
		if err := rows.Scan(
			&info.WorkerID, &info.WorkerName, &info.BranchName, &info.BaseSHA, &info.HeadSHA,
			&info.Reason, &conflictedRaw, &info.Message,
		); err != nil {
			return nil, err
		}
		if info.ConflictedFiles, err = unmarshalStringSlice(conflictedRaw); err != nil {
			return nil, err
		}
		out = append(out, info)
	}
	return out, rows.Err()
}
