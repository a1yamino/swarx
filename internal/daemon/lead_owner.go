package daemon

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
)

func leadSource(r *http.Request) string {
	if r.Header.Get(protocol.HeaderInteractiveUser) == "1" {
		return ""
	}
	return strings.TrimSpace(r.Header.Get(protocol.HeaderLeadSource))
}

func (s *Server) lockLead(id string) func() {
	v, _ := s.leadLocks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

func guardsLeadAction(r *http.Request, action string) bool {
	switch action {
	case "workers", "complete", "reopen", "cancel", "reply", "merge", "wait", "permissions", "submit-verify", "report-verify", "ask-lead":
		return r.Method == http.MethodPost
	case "board":
		q := r.URL.Query()
		return r.Method == http.MethodPost || (r.Method == http.MethodGet && !q.Has("seqs") && q.Get("member_id") != "")
	case "session-binding":
		return r.Method == http.MethodPut || r.Method == http.MethodDelete
	}
	return false
}

// checkLead runs while the request holds the task handoff lock. The desktop's
// direct user controls are independent of the autonomous foreground role.
func (s *Server) checkLead(r *http.Request, taskID string, claim bool) error {
	if r.Header.Get(protocol.HeaderInteractiveUser) == "1" {
		return nil
	}
	task, err := s.store.GetTask(r.Context(), taskID)
	if err != nil {
		return err
	}
	source := leadSource(r)
	if task.LeadOwner != "" && task.LeadOwner != source {
		return protocol.Errorf(protocol.ErrConflict, "task %s is held by %s; use status to view it, or explicitly take over from that owner", taskID, task.LeadOwner)
	}
	if claim && task.LeadOwner == "" && !task.Status.Terminal() {
		if source == "" {
			return protocol.NewError(protocol.ErrInvalidArgument, "a foreground lead source is required; use the current swarx CLI or MCP server")
		}
		if err := s.store.ChangeLeadOwner(r.Context(), taskID, "", source); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) handleTakeover(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	var req protocol.TakeoverRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	source := leadSource(r)
	if source == "" || req.ExpectedOwner == nil {
		writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "expected_owner and a new lead source are required"))
		return
	}
	unlock := s.lockLead(id)
	defer unlock()
	if err := s.store.ChangeLeadOwner(r.Context(), id, *req.ExpectedOwner, source); err != nil {
		writeError(w, err)
		return
	}
	task, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	s.coord.Events().PublishStream(protocol.StreamTaskUpdated, id, task)
	writeJSON(w, http.StatusOK, task)
}

func (s *Server) createHostedPTY(w http.ResponseWriter, r *http.Request) {
	var req protocol.CreatePTYRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	req.TaskID = strings.TrimSpace(req.TaskID)
	req.TabID = strings.TrimSpace(req.TabID)
	var workspaceID string
	if req.TaskID != "" && s.store != nil {
		task, err := s.store.GetTask(r.Context(), req.TaskID)
		if err != nil {
			writeError(w, err)
			return
		}
		workspaceID = task.WorkspaceID
	}
	var tab *protocol.AgentTab
	if req.TabID != "" && s.store != nil {
		if t, err := s.store.GetAgentTab(r.Context(), req.TabID); err == nil {
			tab = &t
			if workspaceID == "" {
				workspaceID = t.WorkspaceID
			}
		}
	}
	if workspaceID == "" && s.store != nil {
		root := strings.TrimSpace(req.WorkspacePath)
		if root == "" {
			root = strings.TrimSpace(req.Cwd)
		}
		if root != "" {
			ws, err := s.store.GetWorkspace(r.Context(), root)
			if protocol.IsCode(err, protocol.ErrNotFound) {
				ws, err = s.store.EnsureWorkspace(r.Context(), root)
			}
			if err == nil {
				workspaceID = ws.ID
			}
		}
	}
	if req.TabID != "" && req.ExpectedLeadOwner == nil && s.ptyMgr != nil {
		tabPTYID := ""
		if tab != nil {
			tabPTYID = tab.PTYSessionID
		}
		for _, meta := range s.ptyMgr.List() {
			if meta.TabID == req.TabID || (tabPTYID != "" && meta.ID == tabPTYID) {
				if existing, ok := s.ptyMgr.Get(meta.ID); ok && existing.IsAlive() {
					writeError(w, protocol.Errorf(protocol.ErrConflict, "tab %q already has a running PTY session %q", req.TabID, meta.ID).
						WithDetails(map[string]any{"existing_pty_id": meta.ID}))
					return
				}
			}
		}
	}
	id := ptyhost.NewSessionID()
	owner := "pty:" + id
	if req.ExpectedLeadOwner != nil {
		unlock := s.lockLead(req.TaskID)
		defer unlock()
		if err := s.store.ChangeLeadOwner(r.Context(), req.TaskID, *req.ExpectedLeadOwner, owner); err != nil {
			writeError(w, err)
			return
		}
	}
	session, err := s.ptyMgr.StartRequestWithWorkspace(req, id, workspaceID)
	if err != nil {
		if req.ExpectedLeadOwner != nil {
			rollbackErr := s.store.ChangeLeadOwner(context.WithoutCancel(r.Context()), req.TaskID, owner, *req.ExpectedLeadOwner)
			if rollbackErr != nil {
				err = errors.Join(err, rollbackErr)
			}
		}
		writeError(w, err)
		return
	}
	s.registerPTYSession(session.Metadata(), workspaceID)
	s.syncPTYSessionToStore(session.Metadata())
	if req.TabID != "" && s.store != nil {
		pid := session.Metadata().ID
		if updated, uerr := s.store.UpdateAgentTab(r.Context(), req.TabID, protocol.UpdateAgentTabRequest{PTYSessionID: &pid}); uerr == nil {
			s.coord.Events().PublishStream(protocol.StreamTabUpdated, updated.ActiveTaskID, updated)
		}
	}
	writeJSON(w, http.StatusCreated, protocol.CreatePTYResponse{Session: session.Metadata()})
}
