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
	if s.ptyMgr == nil {
		return
	}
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
	terminal, ok := s.ptyMgr.Get(evidence.PTYID)
	if !ok {
		return
	}
	if err := terminal.ObserveManagedBinding(taskID, evidence, func(binding protocol.SessionBinding) (bool, error) {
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
	var (
		tab protocol.AgentTab
		err error
	)
	if tabID != "" {
		tab, err = s.store.GetAgentTab(ctx, tabID)
	} else {
		tab, err = s.store.GetAgentTabByPTYSession(ctx, binding.PTYSessionID)
	}
	if err != nil {
		return
	}
	// Only populate or refresh matching external session metadata so an automatic
	// background sync never clears active_task_id via UpdateAgentTabSession's /new check.
	if tab.ExternalSessionID != "" && tab.ExternalSessionID != binding.ExternalSessionID {
		return
	}
	updated, _, uerr := s.store.UpdateAgentTabSession(ctx, tab.ID, protocol.BindTabSessionRequest{
		Provider:          binding.Provider,
		PTYSessionID:      binding.PTYSessionID,
		ExternalSessionID: binding.ExternalSessionID,
		Cwd:               binding.Cwd,
		ResumeArgv:        binding.ResumeArgv,
	})
	if uerr == nil {
		s.coord.Events().PublishStream(protocol.StreamTabUpdated, updated.ActiveTaskID, updated)
	}
}
