package store

import (
	"context"
	"database/sql"

	"github.com/a1yamino/swarx/internal/protocol"
)

// ChangeLeadOwner compares the owner's observed value inside the write transaction.
// The empty value is the unclaimed state for GUI-created and pre-migration tasks.
func (s *Store) ChangeLeadOwner(ctx context.Context, taskID, expected, next string) error {
	return s.withWriteTx(ctx, func(conn *sql.Conn) error {
		if err := requireTaskOpen(ctx, conn, taskID); err != nil {
			return err
		}
		res, err := conn.ExecContext(ctx, "UPDATE tasks SET lead_owner = ? WHERE id = ? AND lead_owner = ?", next, taskID, expected)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n != 1 {
			return protocol.Errorf(protocol.ErrConflict, "lead owner changed for %s; refresh status before taking over", taskID)
		}
		return err
	})
}

func (s *Store) AdvanceOwnedWait(ctx context.Context, taskID, owner string, seq int64) error {
	res, err := s.db.ExecContext(ctx, "UPDATE tasks SET lead_wait_seq = MAX(lead_wait_seq, ?) WHERE id = ? AND lead_owner = ?", seq, taskID, owner)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return protocol.Errorf(protocol.ErrConflict, "lead owner changed while waiting on %s", taskID)
	}
	return err
}
