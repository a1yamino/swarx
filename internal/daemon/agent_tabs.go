package daemon

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Server) handleAgentTabs(w http.ResponseWriter, r *http.Request) {
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}

	if r.URL.Path == protocol.PathAgentTabs {
		switch r.Method {
		case http.MethodGet:
			wsID := strings.TrimSpace(r.URL.Query().Get("workspace_id"))
			includeArchived := r.URL.Query().Get("include_archived") == "true"
			tabs, err := s.store.ListAgentTabs(r.Context(), wsID, includeArchived)
			if err != nil {
				writeError(w, err)
				return
			}
			if tabs == nil {
				tabs = []protocol.AgentTab{}
			}
			for i := range tabs {
				s.withRecoveryError(&tabs[i])
			}
			writeJSON(w, http.StatusOK, protocol.ListAgentTabsResponse{Tabs: tabs})
		case http.MethodPost:
			var req protocol.CreateAgentTabRequest
			if err := decodeJSONBody(r, &req, false); err != nil {
				writeError(w, err)
				return
			}
			wsPath := strings.TrimSpace(req.WorkspacePath)
			if wsPath == "" {
				wsPath = strings.TrimSpace(req.Cwd)
			}
			if wsPath == "" {
				writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "workspace_path or cwd is required"))
				return
			}
			ws, err := s.store.EnsureWorkspace(r.Context(), wsPath)
			if err != nil {
				writeError(w, err)
				return
			}
			tab, err := s.store.CreateAgentTab(r.Context(), protocol.AgentTab{
				WorkspaceID:       ws.ID,
				Title:             req.Title,
				Provider:          req.Provider,
				Cwd:               req.Cwd,
				PTYSessionID:      req.PTYSessionID,
				ExternalSessionID: req.ExternalSessionID,
				ResumeArgv:        req.ResumeArgv,
				ActiveTaskID:      req.ActiveTaskID,
				Pinned:            req.Pinned,
			})
			if err != nil {
				writeError(w, err)
				return
			}
			s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
			s.coord.Events().PublishStream(protocol.StreamTaskListUpdated, "", nil)
			writeJSON(w, http.StatusCreated, tab)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodPost)
		}
		return
	}

	rel := strings.TrimPrefix(r.URL.Path, protocol.PathAgentTabs+"/")
	rel = strings.TrimSuffix(rel, "/")
	if rel == "" {
		http.NotFound(w, r)
		return
	}
	idPart, action, hasAction := strings.Cut(rel, "/")
	tabID, err := url.PathUnescape(idPart)
	if err != nil || strings.TrimSpace(tabID) == "" {
		http.NotFound(w, r)
		return
	}

	if !hasAction || action == "" {
		switch r.Method {
		case http.MethodGet:
			tab, err := s.store.GetAgentTab(r.Context(), tabID)
			if err != nil {
				writeError(w, err)
				return
			}
			s.withRecoveryError(&tab)
			writeJSON(w, http.StatusOK, tab)
		case http.MethodPatch:
			var req protocol.UpdateAgentTabRequest
			if err := decodeJSONBody(r, &req, false); err != nil {
				writeError(w, err)
				return
			}
			s.ptyLifecycle.Lock()
			defer s.ptyLifecycle.Unlock()
			tab, err := s.store.UpdateAgentTab(r.Context(), tabID, req)
			if err != nil {
				writeError(w, err)
				return
			}
			if req.PTYSessionID != nil || (req.KeepAfterLoss != nil && *req.KeepAfterLoss && tab.TerminalStatus == protocol.PTYLost) {
				s.queueTerminalRecovery(tab.ID)
			}
			s.withRecoveryError(&tab)
			s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
			writeJSON(w, http.StatusOK, tab)
		case http.MethodDelete:
			s.ptyLifecycle.Lock()
			defer s.ptyLifecycle.Unlock()
			tab, gerr := s.store.GetAgentTab(r.Context(), tabID)
			if gerr != nil {
				writeError(w, gerr)
				return
			}
			host, sessions, err := s.liveTerminals(r.Context())
			if err != nil {
				writeError(w, err)
				return
			}
			for _, meta := range sessions {
				if (meta.TabID == tab.ID || meta.ID == tab.PTYSessionID) && s.terminalBlocksDeletion(r.Context(), host, meta) {
					writeError(w, protocol.NewError(protocol.ErrConflict, "终端有正在运行的程序，请先选择“结束终端”再移除标签"))
					return
				}
			}
			for _, meta := range sessions {
				if meta.Status == protocol.PTYRunning && (meta.TabID == tab.ID || meta.ID == tab.PTYSessionID) {
					if err := s.endTerminal(r.Context(), meta.ID); err != nil {
						writeError(w, err)
						return
					}
				}
			}
			s.recoveryErrors.Delete(tabID)
			if err := s.store.DeleteAgentTab(r.Context(), tabID); err != nil {
				writeError(w, err)
				return
			}
			s.coord.Events().PublishStream(protocol.StreamTabDeleted, tab.ActiveTaskID, map[string]string{"id": tabID, "workspace_id": tab.WorkspaceID})
			writeJSON(w, http.StatusOK, map[string]any{"deleted": true, "id": tabID})
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodPatch, http.MethodDelete)
		}
		return
	}

	if action == "end" || action == "retry" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.ptyLifecycle.Lock()
		defer s.ptyLifecycle.Unlock()
		tab, err := s.store.GetAgentTab(r.Context(), tabID)
		if err != nil {
			writeError(w, err)
			return
		}
		if action == "retry" {
			if tab.TerminalStatus != protocol.PTYLost {
				writeError(w, protocol.NewError(protocol.ErrConflict, "only a lost terminal can be recovered"))
				return
			}
			if s.holder == nil {
				writeError(w, protocol.NewError(protocol.ErrDriverUnavailable, "terminal recovery requires an independent host"))
				return
			}
			s.queueTerminalRecovery(tab.ID)
			s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
			writeJSON(w, http.StatusOK, tab)
			return
		}
		if tab.PTYSessionID == "" {
			writeError(w, protocol.NewError(protocol.ErrConflict, "terminal has not started"))
			return
		}
		if err := s.endTerminal(r.Context(), tab.PTYSessionID); err != nil {
			writeError(w, err)
			return
		}
		tab, err = s.store.GetAgentTab(r.Context(), tabID)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, tab)
		return
	}
	if action == "session" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		var req protocol.BindTabSessionRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		s.ptyLifecycle.Lock()
		defer s.ptyLifecycle.Unlock()
		tab, unbound, err := s.store.UpdateAgentTabSession(r.Context(), tabID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		if unbound && tab.PTYSessionID != "" {
			s.syncTabPTYTask(r.Context(), tab.PTYSessionID, "")
		}
		s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
		writeJSON(w, http.StatusOK, tab)
		return
	}

	http.NotFound(w, r)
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
	var (
		tab protocol.AgentTab
		err error
	)
	if tabID != "" {
		tab, err = s.store.BindAgentTabTask(ctx, tabID, taskID)
	} else if ptyID != "" {
		if found, ferr := s.store.GetAgentTabByPTYSession(ctx, ptyID); ferr == nil {
			tab, err = s.store.BindAgentTabTask(ctx, found.ID, taskID)
		} else {
			s.syncTabPTYTask(ctx, ptyID, taskID)
			return
		}
	} else {
		return
	}
	if err == nil {
		if ptyID == "" {
			ptyID = tab.PTYSessionID
		}
		s.syncTabPTYTask(ctx, ptyID, taskID)
		s.coord.Events().PublishStream(protocol.StreamTabUpdated, taskID, tab)
	}
}
