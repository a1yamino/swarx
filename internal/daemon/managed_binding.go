package daemon

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Server) maybeBindManagedSession(r *http.Request, taskID string) {
	if s.ptyMgr == nil {
		return
	}
	raw := r.Header.Get(protocol.HeaderManagedSession)
	if raw == "" {
		return
	}
	var evidence protocol.ManagedSession
	if len(raw) > 1024 || json.Unmarshal([]byte(raw), &evidence) != nil || evidence.TaskID != taskID ||
		r.Header.Get(protocol.HeaderLeadSource) != "pty:"+evidence.PTYID {
		return
	}
	terminal, ok := s.ptyMgr.Get(evidence.PTYID)
	if !ok {
		return
	}
	if err := terminal.ObserveManagedBinding(evidence, func(binding protocol.SessionBinding) (bool, error) {
		return s.coord.RecordManagedBinding(r.Context(), binding)
	}); err != nil {
		slog.WarnContext(r.Context(), "could not record managed terminal session", "task_id", taskID, "error", err)
	}
}
