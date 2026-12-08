package daemon

import (
	"context"
	"net/http"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Server) handleListAgentTabs(w http.ResponseWriter, r *http.Request) error {
	wsID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
	includeArchived := r.URL.Query().Get("include_archived") == "true"
	tabs, err := s.store.ListAgentTabs(r.Context(), wsID, includeArchived)
	if err != nil {
		return err
	}
	if tabs == nil {
		tabs = []protocol.AgentTab{}
	}
	for i := range tabs {
		s.withRecoveryError(&tabs[i])
	}
	writeJSON(w, http.StatusOK, protocol.ListAgentTabsResponse{Tabs: tabs})
	return nil
}

func (s *Server) handleGetAgentTab(w http.ResponseWriter, r *http.Request) error {
	tab, err := s.store.GetAgentTab(r.Context(), r.PathValue("tabID"))
	if err != nil {
		return err
	}
	s.withRecoveryError(&tab)
	writeJSON(w, http.StatusOK, tab)
	return nil
}

func (s *Server) handlePatchAgentTab(w http.ResponseWriter, r *http.Request) error {
	tabID := r.PathValue("tabID")
	return serveJSON(w, r, http.StatusOK, false, func(ctx context.Context, req protocol.UpdateAgentTabRequest) (protocol.AgentTab, error) {
		return s.patchAgentTab(ctx, tabID, req)
	})
}

func (s *Server) handleDeleteAgentTab(w http.ResponseWriter, r *http.Request) error {
	tabID := r.PathValue("tabID")
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()
	tab, err := s.store.GetAgentTab(r.Context(), tabID)
	if err != nil {
		return err
	}
	host, sessions, err := s.liveTerminals(r.Context())
	if err != nil {
		return err
	}
	for _, meta := range sessions {
		if terminalBelongsToTab(meta, tab) && s.terminalBlocksDeletion(r.Context(), host, meta) {
			return protocol.NewError(protocol.ErrConflict, "终端有正在运行的程序，请先选择“结束终端”再移除标签")
		}
	}
	for _, meta := range sessions {
		if meta.Status == protocol.PTYRunning && terminalBelongsToTab(meta, tab) {
			if err := s.endTerminal(r.Context(), meta.ID); err != nil {
				return err
			}
		}
	}
	s.recoveryErrors.Delete(tabID)
	if err := s.store.DeleteAgentTab(r.Context(), tabID); err != nil {
		return err
	}
	s.coord.Events().PublishStream(protocol.StreamTabDeleted, tab.ActiveTaskID, map[string]string{"id": tabID, "workspace_id": tab.WorkspaceID})
	writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": tabID})
	return nil
}

func (s *Server) handleRetryAgentTab(w http.ResponseWriter, r *http.Request) error {
	tabID := r.PathValue("tabID")
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()
	tab, err := s.store.GetAgentTab(r.Context(), tabID)
	if err != nil {
		return err
	}
	if tab.TerminalStatus != protocol.PTYLost {
		return protocol.NewError(protocol.ErrConflict, "only a lost terminal can be recovered")
	}
	if s.holder == nil {
		return protocol.NewError(protocol.ErrDriverUnavailable, "terminal recovery requires an independent host")
	}
	s.queueTerminalRecovery(tab.ID)
	s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
	writeJSON(w, http.StatusOK, tab)
	return nil
}

func (s *Server) handleEndAgentTab(w http.ResponseWriter, r *http.Request) error {
	tabID := r.PathValue("tabID")
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()
	tab, err := s.store.GetAgentTab(r.Context(), tabID)
	if err != nil {
		return err
	}
	if tab.PTYSessionID == "" {
		return protocol.NewError(protocol.ErrConflict, "terminal has not started")
	}
	if err := s.endTerminal(r.Context(), tab.PTYSessionID); err != nil {
		return err
	}
	delete(s.supersededSessions, tab.PTYSessionID)
	tab, err = s.store.GetAgentTab(r.Context(), tabID)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, tab)
	return nil
}

func (s *Server) handleBindAgentTabSession(w http.ResponseWriter, r *http.Request) error {
	tabID := r.PathValue("tabID")
	return serveJSON(w, r, http.StatusOK, false, func(ctx context.Context, req protocol.BindTabSessionRequest) (protocol.AgentTab, error) {
		return s.bindAgentTabSession(ctx, tabID, req)
	})
}

func (s *Server) createAgentTab(ctx context.Context, req protocol.CreateAgentTabRequest) (protocol.AgentTab, error) {
	wsPath := defaultStr(req.WorkspacePath, strings.TrimSpace(req.Cwd))
	if wsPath == "" {
		return protocol.AgentTab{}, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path or cwd is required")
	}
	ws, err := s.store.EnsureWorkspace(ctx, wsPath)
	if err != nil {
		return protocol.AgentTab{}, err
	}
	tab, err := s.store.CreateAgentTab(ctx, protocol.AgentTab{
		WorkspaceID:       ws.ID,
		Title:             req.Title,
		CustomTitle:       req.CustomTitle,
		Provider:          req.Provider,
		Cwd:               req.Cwd,
		PTYSessionID:      req.PTYSessionID,
		ExternalSessionID: req.ExternalSessionID,
		ResumeArgv:        req.ResumeArgv,
		ActiveTaskID:      req.ActiveTaskID,
		Pinned:            req.Pinned,
	})
	if err != nil {
		return protocol.AgentTab{}, err
	}
	s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
	s.coord.Events().PublishStream(protocol.StreamTaskListUpdated, "", nil)
	return tab, nil
}

func (s *Server) patchAgentTab(ctx context.Context, tabID string, req protocol.UpdateAgentTabRequest) (protocol.AgentTab, error) {
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()
	tab, err := s.store.UpdateAgentTab(ctx, tabID, req)
	if err != nil {
		return protocol.AgentTab{}, err
	}
	if req.PTYSessionID != nil || (req.KeepAfterLoss != nil && *req.KeepAfterLoss && tab.TerminalStatus == protocol.PTYLost) {
		s.queueTerminalRecovery(tab.ID)
	}
	s.withRecoveryError(&tab)
	s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
	return tab, nil
}

func canonicalProviderName(p string) string {
	switch strings.ToLower(strings.TrimSpace(p)) {
	case "antigravity":
		return protocol.AgentAntigravity
	default:
		return strings.ToLower(strings.TrimSpace(p))
	}
}

func (s *Server) bindAgentTabSession(ctx context.Context, tabID string, req protocol.BindTabSessionRequest) (protocol.AgentTab, error) {
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()

	ptyID := strings.TrimSpace(req.PTYSessionID)
	nextExt := strings.TrimSpace(req.ExternalSessionID)
	if ptyID != "" && nextExt != "" {
		if existing, err := s.store.GetAgentTab(ctx, tabID); err == nil && existing.PTYSessionID == ptyID {
			nextProv := canonicalProviderName(req.Provider)
			if nextProv == "" {
				nextProv = canonicalProviderName(existing.Provider)
			}
			nextKey := nextProv + ":" + nextExt
			if s.supersededSessions != nil && s.supersededSessions[ptyID][nextKey] {
				return protocol.AgentTab{}, protocol.NewError(protocol.ErrConflict, "stale session report superseded by a newer session on this PTY")
			}
			if existing.ExternalSessionID != "" && existing.ExternalSessionID != nextExt {
				oldKey := canonicalProviderName(existing.Provider) + ":" + existing.ExternalSessionID
				if s.supersededSessions == nil {
					s.supersededSessions = make(map[string]map[string]bool)
				}
				if s.supersededSessions[ptyID] == nil {
					s.supersededSessions[ptyID] = make(map[string]bool)
				}
				s.supersededSessions[ptyID][oldKey] = true
			}
		}
	}

	tab, taskChanged, err := s.store.UpdateAgentTabSession(ctx, tabID, req)
	if err != nil {
		return protocol.AgentTab{}, err
	}
	if tab.PTYSessionID != "" && tab.ExternalSessionID != "" {
		if host, hErr := s.terminalHost(ctx, false); hErr == nil && host != nil {
			_ = host.SetForegroundSession(ctx, tab.PTYSessionID, tab.Provider, tab.ExternalSessionID)
		}
	}
	if taskChanged && tab.PTYSessionID != "" {
		s.syncTabPTYTask(ctx, tab.PTYSessionID, tab.ActiveTaskID)
	}
	s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
	return tab, nil
}

func terminalBelongsToTab(meta protocol.PTYSession, tab protocol.AgentTab) bool {
	return meta.TabID == tab.ID || meta.ID == tab.PTYSessionID
}

func (s *Server) syncTabPTYTask(ctx context.Context, ptyID, taskID string) {
	ptyID = strings.TrimSpace(ptyID)
	if ptyID == "" {
		return
	}
	taskID = strings.TrimSpace(taskID)
	if host, err := s.terminalHost(ctx, false); err == nil && host != nil {
		_ = host.SetSessionTask(ctx, ptyID, taskID)
	}
	if s.store != nil {
		_ = s.store.UpdatePTYSessionTaskID(ctx, ptyID, taskID)
	}
}

func (s *Server) bindTaskToCallerTab(ctx context.Context, r *http.Request, explicitTabID, taskID string) {
	if s.store == nil || taskID == "" {
		return
	}
	tabID := strings.TrimSpace(explicitTabID)
	if tabID == "" && r != nil {
		tabID = strings.TrimSpace(r.Header.Get(protocol.HeaderTabID))
	}
	var ptyID string
	if r != nil {
		if src := leadSource(r); strings.HasPrefix(src, "pty:") {
			ptyID = strings.TrimSpace(strings.TrimPrefix(src, "pty:"))
		}
	}
	if tabID == "" {
		if ptyID == "" {
			return
		}
		found, err := s.store.GetAgentTabByPTYSession(ctx, ptyID)
		if err != nil {
			s.syncTabPTYTask(ctx, ptyID, taskID)
			return
		}
		tabID = found.ID
	}
	tab, err := s.store.BindAgentTabTask(ctx, tabID, taskID)
	if err == nil {
		if ptyID == "" {
			ptyID = tab.PTYSessionID
		}
		s.syncTabPTYTask(ctx, ptyID, taskID)
		if tab.ExternalSessionID != "" && tab.Provider != "" && !strings.EqualFold(tab.Provider, "shell") &&
			len(tab.ResumeArgv) > 0 && ptyID != "" && tab.RecoveryPTYID == ptyID &&
			s.livePTYForegroundMatchesProvider(ctx, ptyID, tab.Provider) {
			_, _ = s.coord.RecordManagedBinding(ctx, protocol.SessionBinding{
				TaskID:            taskID,
				PTYSessionID:      ptyID,
				Provider:          tab.Provider,
				ExternalSessionID: tab.ExternalSessionID,
				Cwd:               tab.Cwd,
				ResumeArgv:        tab.ResumeArgv,
			})
		}
		s.coord.Events().PublishStream(protocol.StreamTabUpdated, taskID, tab)
	}
}

func (s *Server) livePTYForegroundMatchesProvider(ctx context.Context, ptyID, provider string) bool {
	want := canonicalProviderName(provider)
	if want == "" || want == "shell" {
		return false
	}
	_, sessions, err := s.liveTerminals(ctx)
	if err != nil {
		return false
	}
	for _, meta := range sessions {
		if meta.ID != ptyID || meta.Status != protocol.PTYRunning || meta.Activity == nil {
			continue
		}
		return canonicalProviderName(meta.Activity.ForegroundProvider) == want
	}
	return false
}
