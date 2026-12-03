package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Server) maybeBindManagedSession(r *http.Request, taskID string) {
	raw := r.Header.Get(protocol.HeaderManagedSession)
	if raw == "" {
		return
	}
	var evidence protocol.ManagedSession
	if len(raw) > 1024 || json.Unmarshal([]byte(raw), &evidence) != nil ||
		(evidence.TaskID != "" && evidence.TaskID != taskID) ||
		r.Header.Get(protocol.HeaderLeadSource) != "pty:"+evidence.PTYID {
		return
	}
	host, err := s.terminalHost(r.Context(), false)
	if err != nil || host == nil {
		return
	}
	if err := host.ObserveManagedBinding(r.Context(), evidence.PTYID, taskID, evidence, func(binding protocol.SessionBinding) (bool, error) {
		stored, err := s.coord.RecordManagedBinding(r.Context(), binding)
		if err == nil && stored {
			tabID := strings.TrimSpace(evidence.TabID)
			if tabID == "" {
				tabID = strings.TrimSpace(r.Header.Get(protocol.HeaderTabID))
			}
			s.syncManagedBindingToTab(r.Context(), tabID, binding)
		}
		return stored, err
	}); err != nil {
		slog.WarnContext(r.Context(), "could not record managed terminal session", "task_id", taskID, "error", err)
	}
}

func (s *Server) syncManagedBindingToTab(ctx context.Context, tabID string, binding protocol.SessionBinding) {
	if s.store == nil || binding.ExternalSessionID == "" {
		return
	}
	updated, err := s.store.SyncManagedTab(ctx, tabID, binding)
	if err == nil && updated.RecoveryPTYID == binding.PTYSessionID {
		s.coord.Events().PublishStream(protocol.StreamTabUpdated, updated.ActiveTaskID, updated)
	}
}
