package daemon

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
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
	serveJSON(w, r, http.StatusCreated, false, s.startHostedPTY)
}

// The route holds the terminal lifecycle lock before this may acquire the lead lock.
func (s *Server) startHostedPTY(ctx context.Context, req protocol.CreatePTYRequest) (*protocol.CreatePTYResponse, error) {
	req.TaskID = strings.TrimSpace(req.TaskID)
	req.TabID = strings.TrimSpace(req.TabID)
	var workspaceID, title string
	if req.TaskID != "" && s.store != nil {
		task, err := s.store.GetTask(ctx, req.TaskID)
		if err != nil {
			return nil, err
		}
		workspaceID = task.WorkspaceID
		title = task.Title
	}
	var tab *protocol.AgentTab
	if req.TabID != "" && s.store != nil {
		t, err := s.store.GetAgentTab(ctx, req.TabID)
		if err != nil {
			return nil, err
		}
		tab = &t
		if workspaceID == "" {
			workspaceID = t.WorkspaceID
		}
	}
	if workspaceID == "" && s.store != nil {
		root := strings.TrimSpace(req.WorkspacePath)
		if root == "" {
			root = strings.TrimSpace(req.Cwd)
		}
		if root == "" {
			var err error
			root, err = os.Getwd()
			if err != nil {
				return nil, err
			}
		}
		if root != "" {
			ws, err := s.store.EnsureWorkspace(ctx, root)
			if err != nil {
				return nil, err
			}
			workspaceID = ws.ID
		}
	}
	host, err := s.terminalHost(ctx, true)
	if err != nil || host == nil {
		if err == nil {
			err = protocol.NewError(protocol.ErrDriverUnavailable, "terminal host unavailable")
		}
		return nil, err
	}
	if tab != nil && req.ExpectedLeadOwner == nil {
		sessions, err := host.Sessions(ctx)
		if err != nil {
			return nil, err
		}
		for _, meta := range sessions {
			if meta.Status == protocol.PTYRunning && terminalBelongsToTab(meta, *tab) {
				return nil, protocol.Errorf(protocol.ErrConflict, "tab %q already has a running PTY session %q", tab.ID, meta.ID).
					WithDetails(map[string]any{"existing_pty_id": meta.ID})
			}
		}
	}
	if req.Env == nil {
		req.Env = make(map[string]string)
	}
	req.Env["SWARX_SOCKET"] = s.socketPath
	provisionalTab := false
	if tab == nil {
		// Task-only GUI clients and direct PTY API callers get the same stable
		// address as "term run". Reserve it before the program reads its env.
		ws, err := s.store.GetWorkspace(ctx, workspaceID)
		if err != nil {
			return nil, err
		}
		if req.Cwd == "" {
			req.Cwd = ws.RootPath
		}
		command := req.Command
		if len(req.Argv) > 0 {
			command = req.Argv[0]
		}
		if title == "" {
			title = "Shell"
			if command != "" {
				title = filepath.Base(command)
			}
		}
		created, err := s.store.CreateAgentTab(ctx, protocol.AgentTab{
			WorkspaceID: workspaceID, Title: title, Provider: "shell", Cwd: req.Cwd, ActiveTaskID: req.TaskID,
		})
		if err != nil {
			return nil, err
		}
		tab = &created
		req.TabID = created.ID
		provisionalTab = true
	}
	// Identity comes from the selected tab/instance, including for clients
	// launched inside a different managed terminal.
	req.Env["SWARX_TAB_ID"] = req.TabID
	req.Env["SWARX_TASK_ID"] = req.TaskID
	defer func() {
		if provisionalTab {
			_ = s.store.DeleteAgentTab(context.WithoutCancel(ctx), tab.ID)
		}
	}()
	id := ptyhost.NewSessionID()
	owner := "pty:" + id
	if req.ExpectedLeadOwner != nil {
		unlock := s.lockLead(req.TaskID)
		defer unlock()
		if err := s.store.ChangeLeadOwner(ctx, req.TaskID, *req.ExpectedLeadOwner, owner); err != nil {
			return nil, err
		}
	}
	meta, err := host.StartSession(ctx, req, id, workspaceID)
	if err != nil {
		if req.ExpectedLeadOwner != nil {
			if rollbackErr := s.store.ChangeLeadOwner(context.WithoutCancel(ctx), req.TaskID, owner, *req.ExpectedLeadOwner); rollbackErr != nil {
				err = errors.Join(err, rollbackErr)
			}
		}
		if protocol.IsCode(err, protocol.ErrTimeout) || protocol.IsCode(err, protocol.ErrDaemonUnavailable) ||
			errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			provisionalTab = false
			return nil, uncertainTerminalStart(tab.ID, id, err)
		}
		return nil, err
	}
	provisionalTab = false
	// Finish registration even if the client detaches just after launch.
	finishCtx := context.WithoutCancel(ctx)
	if err := s.registerPTYSession(finishCtx, meta, workspaceID); err != nil {
		return nil, uncertainTerminalStart(tab.ID, id, err)
	}
	updated, err := s.store.SetStartedTabPTY(finishCtx, tab.ID, meta)
	if err != nil {
		return nil, uncertainTerminalStart(tab.ID, id, err)
	}
	s.recoveryErrors.Delete(tab.ID)
	s.coord.Events().PublishStream(protocol.StreamTabUpdated, updated.ActiveTaskID, updated)
	s.wakeTerminals()
	return &protocol.CreatePTYResponse{Session: meta}, nil
}

func uncertainTerminalStart(tabID, id string, err error) error {
	return protocol.WrapError(protocol.ErrDaemonUnavailable, "terminal start outcome unknown; inspect the terminal before retrying", err).
		WithDetails(map[string]any{"tab_id": tabID, "pty_session_id": id})
}
