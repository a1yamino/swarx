package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"

	"github.com/a1yamino/swarx/internal/protocol"
)

// WorkerAssignmentID identifies the immutable spawn brief. General board posts
// receive independently generated IDs, even if they have the same author and recipients.
func WorkerAssignmentID(workerID string) string { return "post_assignment_" + workerID }

func (s *Store) WorkerVerifyPaths(ctx context.Context, taskID, workerID string) ([]string, error) {
	var raw sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT json_extract(metadata_json,'$.verify_paths') FROM board_posts
WHERE id=? AND task_id=? AND author_id=? AND kind=?`, WorkerAssignmentID(workerID), taskID, protocol.MemberLead, protocol.PostBrief).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !raw.Valid {
		return nil, nil
	}
	var paths []string
	err = json.Unmarshal([]byte(raw.String), &paths)
	return paths, err
}
