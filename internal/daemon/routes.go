package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

const maxJSONBodyBytes = 8 << 20

type apiFunc func(http.ResponseWriter, *http.Request) error
type taskAPIFunc func(http.ResponseWriter, *http.Request, string) error

type leadGuard uint8

const (
	leadNone leadGuard = iota
	leadLockAndClaim
	leadWaitUnlock
	leadSessionBinding
	leadBoardGet
)

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()

	// Health, profiles, policy defaults
	mux.HandleFunc("GET "+protocol.PathHealth, s.handleHealth)
	mux.HandleFunc("POST "+protocol.PathProfiles, userJSONHandler(s, http.StatusOK, true, s.coord.ListProfiles))
	mux.HandleFunc("POST "+protocol.PathProfilesSet, userJSONHandler(s, http.StatusOK, false, s.coord.SetProfile))
	mux.HandleFunc("POST "+protocol.PathProfilesAllow, userJSONHandler(s, http.StatusOK, false, s.coord.AllowProfiles))
	mux.HandleFunc("POST "+protocol.PathProfilesValidate, userJSONHandler(s, http.StatusOK, true, s.coord.ValidateProfiles))
	mux.HandleFunc("GET "+protocol.PathPolicyDefaults, s.userAPI(s.handlePolicyDefaults))

	// Tasks collection & subroutes
	mux.HandleFunc("GET "+protocol.PathTasks, s.userAPI(s.handleListTasks))
	mux.HandleFunc("POST "+protocol.PathTasks, s.userAPI(s.handleCreateTask))
	mux.HandleFunc("GET "+protocol.PathTasks+"/{taskID}", s.taskRoute(false, leadNone, true, s.handleGetTask))
	mux.HandleFunc("PATCH "+protocol.PathTasks+"/{taskID}", s.taskRoute(false, leadNone, true, s.handleRenameTask))
	mux.HandleFunc("DELETE "+protocol.PathTasks+"/{taskID}", s.convUserAPI(s.handleConversationDeletion))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/takeover", s.userAPI(s.handleTakeover))
	mux.HandleFunc("PUT "+protocol.PathTasks+"/{taskID}/archive", s.convUserAPI(s.handleConversationArchive))

	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/complete", taskJSONHandler(s, http.StatusOK, true, leadLockAndClaim, s.coord.CompleteTask))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/reopen", taskJSONHandler(s, http.StatusOK, true, leadLockAndClaim, s.coord.ReopenTask))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/cancel", taskJSONHandler(s, http.StatusOK, true, leadLockAndClaim, s.coord.CancelTask))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/reply", taskJSONHandler(s, http.StatusOK, false, leadLockAndClaim, s.coord.ReplyClarification))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/approval-mode", taskJSONHandler(s, http.StatusOK, false, leadNone, s.coord.SetApprovalMode))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/merge", taskJSONHandler(s, http.StatusOK, true, leadLockAndClaim, s.coord.MergeWorker))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/merge-authorization", s.taskRoute(false, leadNone, true, s.handleMergeAuthorization))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/wait", s.taskRoute(false, leadWaitUnlock, true, s.handleTaskWait))
	mux.HandleFunc("GET "+protocol.PathTasks+"/{taskID}/inbox", s.taskRoute(false, leadNone, true, s.handleTaskInbox))
	mux.HandleFunc("GET "+protocol.PathTasks+"/{taskID}/diff", s.taskRoute(true, leadNone, true, s.handleTaskDiff))

	mux.HandleFunc("PUT "+protocol.PathTasks+"/{taskID}/session-binding", s.taskRoute(false, leadSessionBinding, false, s.handleBindTaskSession))
	mux.HandleFunc("DELETE "+protocol.PathTasks+"/{taskID}/session-binding", s.taskRoute(false, leadSessionBinding, false, s.handleClearTaskSession))

	mux.HandleFunc("GET "+protocol.PathTasks+"/{taskID}/board", s.taskRoute(true, leadBoardGet, true, s.handleListTaskBoard))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/board", s.taskRoute(true, leadLockAndClaim, true, serveWorkerTaskPost(s, http.StatusCreated, prepareBoardPost, s.coord.PostMessage)))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/submit-verify", s.taskRoute(true, leadLockAndClaim, true, serveWorkerTaskPost(s, http.StatusOK, prepareSubmitVerify, s.coord.SubmitVerify)))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/report-verify", s.taskRoute(true, leadLockAndClaim, true, serveWorkerTaskPost(s, http.StatusOK, prepareReportVerify, s.coord.ReportVerify)))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/ask-lead", s.taskRoute(true, leadLockAndClaim, true, serveWorkerTaskPost(s, http.StatusOK, prepareAskLead, s.coord.AskLead)))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/integration-snapshot", s.taskRoute(true, leadNone, true, s.handleIntegrationSnapshot))

	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/workers", taskJSONHandler(s, http.StatusCreated, false, leadLockAndClaim, s.coord.SpawnWorker))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/workers/{workerID}/stop", taskResourceJSONHandler(s, "workerID", true, leadLockAndClaim, s.coord.StopWorker))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/workers/{workerID}/retry", taskResourceJSONHandler(s, "workerID", true, leadLockAndClaim, s.coord.RetryWorker))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/workers/{workerID}/switch-profile", taskResourceJSONHandler(s, "workerID", false, leadLockAndClaim, s.coord.SwitchWorkerProfile))

	mux.HandleFunc("GET "+protocol.PathTasks+"/{taskID}/permissions", s.taskRoute(false, leadNone, true, s.handleListPermissions))
	mux.HandleFunc("POST "+protocol.PathTasks+"/{taskID}/permissions/{permID}/approve", taskResourceJSONHandler(s, "permID", false, leadLockAndClaim, s.coord.ApprovePermission))

	// Agent tabs
	mux.HandleFunc("GET "+protocol.PathAgentTabs, s.userAPI(s.handleListAgentTabs))
	mux.HandleFunc("POST "+protocol.PathAgentTabs, userJSONHandler(s, http.StatusCreated, false, s.createAgentTab))
	mux.HandleFunc("GET "+protocol.PathAgentTabs+"/{tabID}", s.userAPI(s.handleGetAgentTab))
	mux.HandleFunc("PATCH "+protocol.PathAgentTabs+"/{tabID}", s.userAPI(s.handlePatchAgentTab))
	mux.HandleFunc("DELETE "+protocol.PathAgentTabs+"/{tabID}", s.userAPI(s.handleDeleteAgentTab))
	mux.HandleFunc("POST "+protocol.PathAgentTabs+"/{tabID}/end", s.userAPI(s.handleEndAgentTab))
	mux.HandleFunc("POST "+protocol.PathAgentTabs+"/{tabID}/retry", s.userAPI(s.handleRetryAgentTab))
	mux.HandleFunc("POST "+protocol.PathAgentTabs+"/{tabID}/session", s.userAPI(s.handleBindAgentTabSession))

	// Workspaces & projects
	mux.HandleFunc("POST "+protocol.PathWorkspaces, s.convUserAPI(s.handleEnsureWorkspace))
	mux.HandleFunc("DELETE "+protocol.PathWorkspaces+"/{workspaceID}", s.convUserAPI(s.deleteWorkspaceRoute(deleteWorkspaceScope)))
	mux.HandleFunc("GET "+protocol.PathWorkspaces+"/{workspaceID}/diff", s.userAPI(s.handleWorkspaceDiff))
	mux.HandleFunc("DELETE "+protocol.PathProjects+"/{workspaceID}", s.convUserAPI(s.deleteWorkspaceRoute(deleteProjectScope)))

	// Events & PTY
	mux.HandleFunc("GET "+protocol.PathEvents, s.handleEventsSSE)
	mux.HandleFunc(protocol.PathPTYSessions, s.handlePTY)
	mux.HandleFunc(protocol.PathPTYSessions+"/", s.handlePTY)

	return mux
}

// --- Route Middleware ---

func handleAPI(fn apiFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			writeError(w, err)
		}
	}
}

func (s *Server) userAPI(fn apiFunc) http.HandlerFunc {
	return handleAPI(func(w http.ResponseWriter, r *http.Request) error {
		if err := s.rejectIfWorkerRequest(r); err != nil {
			return err
		}
		return fn(w, r)
	})
}

func (s *Server) convUserAPI(fn apiFunc) http.HandlerFunc {
	return handleAPI(func(w http.ResponseWriter, r *http.Request) error {
		if err := s.requireConversationUser(r); err != nil {
			return err
		}
		return fn(w, r)
	})
}

func (s *Server) taskRoute(allowWorker bool, guard leadGuard, bindManaged bool, fn taskAPIFunc) http.HandlerFunc {
	return handleAPI(func(w http.ResponseWriter, r *http.Request) error {
		taskID := strings.TrimSpace(r.PathValue("taskID"))
		if taskID == "" {
			return protocol.NewError(protocol.ErrInvalidArgument, "task_id is required")
		}
		_, _, isWorker := extractWorkerAuth(r)
		if isWorker && !allowWorker {
			return protocol.NewError(protocol.ErrForbidden, "background workers are forbidden from calling privileged lead/admin endpoints")
		}
		if !isWorker {
			switch guard {
			case leadLockAndClaim:
				unlock := s.lockLead(taskID)
				defer unlock()
				if err := s.checkLead(r, taskID, true); err != nil {
					return err
				}
			case leadWaitUnlock:
				unlock := s.lockLead(taskID)
				err := s.checkLead(r, taskID, true)
				unlock() // Long polls fence the cursor update against the owner separately.
				if err != nil {
					return err
				}
			case leadSessionBinding:
				// Order this before the lead lock, as in hosted PTY creation.
				s.ptyLifecycle.Lock()
				defer s.ptyLifecycle.Unlock()
				unlock := s.lockLead(taskID)
				defer unlock()
				if err := s.checkLead(r, taskID, false); err != nil {
					return err
				}
			case leadBoardGet:
				q := r.URL.Query()
				if !q.Has("seqs") && q.Get("member_id") != "" {
					unlock := s.lockLead(taskID)
					defer unlock()
					if err := s.checkLead(r, taskID, true); err != nil {
						return err
					}
				}
			}
			if bindManaged {
				s.maybeBindManagedSession(r, taskID)
			}
		}
		return fn(w, r, taskID)
	})
}

// --- Health & Policy ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, protocol.HealthResponse{
		Status:                       "ok",
		Version:                      s.version,
		BuildID:                      s.buildID,
		PID:                          os.Getpid(),
		PTYHolderPID:                 s.holder.pid(),
		TerminalRetentionSupported:   s.holder != nil,
		StartedAt:                    s.startedAt,
		SocketPath:                   s.socketPath,
		DBPath:                       s.dbPath,
		ForegroundModelSupported:     true,
		ForegroundModelForAllDrivers: true,
		ForegroundProviderSupported:  true,
		WorkerMCPOverridesGlobal:     true,
		LeadOwnershipSupported:       true,
		SidebarLifecycleSupported:    true,
		TaskReopenSupported:          true,
		AssignmentWorkflowSupported:  true,
		ReviewCheckpointSupported:    true,
	})
}

func (s *Server) handlePolicyDefaults(w http.ResponseWriter, r *http.Request) error {
	resp, err := s.coord.GetPolicyDefaults(r.Context(), strings.TrimSpace(r.URL.Query().Get("workspace_path")))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

// --- Tasks ---

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request) error {
	q := r.URL.Query()
	wsID := strings.TrimSpace(q.Get("workspace_id"))
	wsPath := strings.TrimSpace(q.Get("workspace_path"))
	status := protocol.TaskStatus(strings.TrimSpace(q.Get("status")))
	if status != "" && !status.Valid() {
		return protocol.Errorf(protocol.ErrInvalidArgument, "invalid status filter %q", status)
	}
	if wsID == "" && wsPath == "" && status == "" && q.Get("include_workspaces") == "true" {
		tasks, workspaces, err := s.store.ListTasksAndWorkspaces(r.Context())
		if err != nil {
			return err
		}
		bindings, err := s.store.ListTaskSessionBindings(r.Context())
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, protocol.ListTasksResponse{
			Tasks:           tasks,
			Workspaces:      workspaces,
			SessionBindings: bindings,
		})
		return nil
	}
	resp, err := s.coord.ListTasks(r.Context(), wsID, wsPath, status)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) handleCreateTask(w http.ResponseWriter, r *http.Request) error {
	var req protocol.CreateTaskRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	req.LeadSource = leadSource(r)
	tabID := defaultStr(strings.TrimSpace(req.TabID), strings.TrimSpace(r.Header.Get(protocol.HeaderTabID)))
	var host terminalHost
	var meta protocol.PTYSession
	var err error
	var attachToAGY bool
	if tabID != "" || strings.HasPrefix(req.LeadSource, "pty:") {
		s.ptyLifecycle.Lock()
		defer s.ptyLifecycle.Unlock()
		host, meta, err = s.callerAGYContext(r, tabID)
		if err != nil {
			return err
		}
		attachToAGY = host != nil
	}
	if id := strings.TrimSpace(req.ReuseTaskID); id != "" {
		unlock := s.lockLead(id)
		defer unlock()
		if err := s.checkLead(r, id, false); err != nil {
			return err
		}
		if host != nil {
			binding, err := s.store.GetTaskSessionBinding(r.Context(), id)
			if err != nil {
				return err
			}
			attachToAGY = binding == nil || (canonicalProviderName(binding.Provider) == protocol.AgentAntigravity &&
				binding.ExternalSessionID == meta.Activity.AGYContext.ConversationID)
		}
	}
	resp, err := s.coord.CreateTask(r.Context(), req)
	if err != nil {
		return err
	}
	if attachToAGY {
		tab, err := s.store.BindAGYContextTask(r.Context(), meta, resp.Task.ID)
		if err != nil {
			return err
		}
		if tab.ID != "" {
			s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
		}
		if err := s.syncAGYActivityContext(r.Context(), host, &meta); err != nil {
			return err
		}
	} else if host == nil {
		s.bindTaskToCallerTab(r.Context(), r, req.TabID, resp.Task.ID)
		s.maybeBindManagedSession(r, resp.Task.ID)
	}
	s.maybeBindExternalLeadSession(r.Context(), req.LeadSource, resp.Task.ID)
	writeJSON(w, http.StatusCreated, resp)
	return nil
}

func (s *Server) handleGetTask(w http.ResponseWriter, r *http.Request, taskID string) error {
	snap, err := s.coord.GetTaskSnapshot(r.Context(), taskID)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, snap)
	return nil
}

func (s *Server) handleRenameTask(w http.ResponseWriter, r *http.Request, taskID string) error {
	var req protocol.UpdateTaskRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	task, err := s.coord.RenameTask(r.Context(), taskID, req.Title)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, task)
	return nil
}

func (s *Server) handleBindTaskSession(w http.ResponseWriter, r *http.Request, taskID string) error {
	var req protocol.BindSessionRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	if req.InferAGYPermissions && req.ExternalSessionID != "" &&
		(strings.EqualFold(req.Provider, "agy") || strings.EqualFold(req.Provider, "antigravity")) &&
		slices.Equal(req.ResumeArgv, []string{"agy", "--conversation", req.ExternalSessionID}) {
		if host, err := s.terminalHost(r.Context(), false); err == nil && host != nil {
			if skips, err := host.SkipsPermissions(r.Context(), req.PTYSessionID, taskID); err == nil && skips {
				req.ResumeArgv = append(req.ResumeArgv, "--dangerously-skip-permissions")
			}
		}
	}
	resp, err := s.coord.BindTaskSession(r.Context(), taskID, req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) handleClearTaskSession(w http.ResponseWriter, r *http.Request, taskID string) error {
	if err := s.coord.ClearTaskSessionBinding(r.Context(), taskID); err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, map[string]any{"cleared": true, "task_id": taskID})
	return nil
}

func (s *Server) handleTaskInbox(w http.ResponseWriter, r *http.Request, taskID string) error {
	resp, err := s.coord.Inbox(r.Context(), taskID, strings.TrimSpace(r.URL.Query().Get("member_id")))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) handleIntegrationSnapshot(w http.ResponseWriter, r *http.Request, taskID string) error {
	workerID, isWorker, err := s.authenticateWorkerRequest(r, taskID)
	if err != nil {
		return err
	}
	if !isWorker {
		return protocol.NewError(protocol.ErrForbidden, "integration verification requires an authenticated verifier")
	}
	var req protocol.IntegrationSnapshotRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	resp, err := s.coord.IntegrationSnapshot(r.Context(), taskID, workerID, req)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) handleTaskWait(w http.ResponseWriter, r *http.Request, taskID string) error {
	var req protocol.WaitRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		return err
	}
	var timeout time.Duration
	if req.TimeoutSeconds > 0 {
		timeout = time.Duration(req.TimeoutSeconds) * time.Second
	}
	waitCtx, cancel := s.withShutdownCancel(r.Context())
	defer cancel()
	ev, err := s.coord.WaitForLead(waitCtx, taskID, req.SinceSeq, timeout, leadSource(r))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, protocol.WaitResponse{Event: ev})
	return nil
}

func (s *Server) handleMergeAuthorization(w http.ResponseWriter, r *http.Request, taskID string) error {
	var req struct {
		AllowLeadMerge *bool `json:"allow_lead_merge"`
	}
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	if req.AllowLeadMerge == nil {
		return protocol.NewError(protocol.ErrInvalidArgument, "allow_lead_merge is required")
	}
	task, err := s.coord.SetLeadMergeAuthorization(r.Context(), taskID, *req.AllowLeadMerge)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, task)
	return nil
}

func (s *Server) handleTaskDiff(w http.ResponseWriter, r *http.Request, taskID string) error {
	if _, _, err := s.authenticateWorkerRequest(r, taskID); err != nil {
		return err
	}
	q := r.URL.Query()
	resp, err := s.coord.GetDiff(r.Context(), taskID, strings.TrimSpace(q.Get("worker_id")), strings.TrimSpace(q.Get("worker_name")))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) handleListTaskBoard(w http.ResponseWriter, r *http.Request, taskID string) error {
	workerID, isWorker, err := s.authenticateWorkerRequest(r, taskID)
	if err != nil {
		return err
	}
	q := r.URL.Query()
	memberID := strings.TrimSpace(q.Get("member_id"))
	if isWorker {
		memberID = workerID
	}
	if q.Has("seqs") {
		if strings.TrimSpace(q.Get("since_seq")) != "" || strings.TrimSpace(q.Get("limit")) != "" {
			return protocol.NewError(protocol.ErrInvalidArgument, "seqs cannot be combined with since_seq or limit")
		}
		seqs, err := parsePositiveSeqs(q.Get("seqs"))
		if err != nil {
			return err
		}
		resp, err := s.coord.ListBoardBySeqs(r.Context(), taskID, seqs, memberID)
		if err != nil {
			return err
		}
		writeJSON(w, http.StatusOK, resp)
		return nil
	}
	sinceSeq, err := parseNonNegInt64(q.Get("since_seq"), "since_seq")
	if err != nil {
		return err
	}
	limit, err := parseNonNegInt64(q.Get("limit"), "limit")
	if err != nil {
		return err
	}
	resp, err := s.coord.ListBoard(r.Context(), taskID, sinceSeq, int(limit), memberID)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func parsePositiveSeqs(raw string) ([]int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "seqs must not be empty")
	}
	parts := strings.Split(raw, ",")
	seqs := make([]int64, 0, len(parts))
	for _, part := range parts {
		p := strings.TrimSpace(part)
		if p == "" {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid seqs %q", raw)
		}
		v, err := strconv.ParseInt(p, 10, 64)
		if err != nil || v <= 0 {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid seq %q in seqs", p)
		}
		seqs = append(seqs, v)
	}
	return seqs, nil
}

func parseNonNegInt64(raw, name string) (int64, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	v, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || v < 0 {
		return 0, protocol.Errorf(protocol.ErrInvalidArgument, "invalid %s %q", name, raw)
	}
	return v, nil
}

func (s *Server) handleListPermissions(w http.ResponseWriter, r *http.Request, taskID string) error {
	resp, err := s.coord.ListPermissions(r.Context(), taskID, parseBoolQuery(r.URL.Query().Get("pending_only")))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func prepareBoardPost(req *protocol.PostMessageRequest, workerID string, isWorker bool) error {
	if isWorker {
		req.AuthorID = workerID
		if req.Kind == "" {
			req.Kind = protocol.PostProgress
		}
		if req.Kind != protocol.PostProgress && req.Kind != protocol.PostReply {
			return protocol.Errorf(protocol.ErrForbidden, "worker board posts only allow progress or reply kinds, got %q", req.Kind)
		}
	} else if req.AssignmentSeq != 0 || req.Result != "" || req.ReviewSeq != 0 {
		return protocol.NewError(protocol.ErrForbidden, "review verdicts require authenticated worker credentials")
	}
	return nil
}

func prepareSubmitVerify(req *protocol.SubmitVerifyRequest, workerID string, isWorker bool) error {
	if isWorker {
		req.WorkerID = workerID
	} else if req.AssignmentSeq != 0 {
		return protocol.NewError(protocol.ErrForbidden, "an assigned submission requires the worker's credentials")
	}
	return nil
}

func prepareReportVerify(req *protocol.ReportVerifyRequest, workerID string, isWorker bool) error {
	if isWorker {
		req.VerifierID = workerID
	} else if req.IntegrationSnapshotSeq != 0 {
		return protocol.NewError(protocol.ErrForbidden, "integration verification requires an authenticated verifier")
	}
	return nil
}

func prepareAskLead(req *protocol.AskLeadRequest, workerID string, isWorker bool) error {
	if isWorker {
		req.WorkerID = workerID
	}
	return nil
}

// --- Real-Time SSE Stream (GET /v1/events) ---

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, protocol.NewError(protocol.ErrInternal, "response writer does not support SSE flushing"))
		return
	}

	q := r.URL.Query()
	taskID := strings.TrimSpace(q.Get("task_id"))
	lastEventID := strings.TrimSpace(r.Header.Get("Last-Event-ID"))
	if lastEventID == "" {
		lastEventID = strings.TrimSpace(q.Get("last_event_id"))
	}

	ch, replay, unsub := s.coord.Events().Subscribe(taskID, lastEventID, 64)
	defer unsub()

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, ": connected\n\n")
	flusher.Flush()

	for _, ev := range replay {
		if err := writeSSEEvent(w, flusher, ev); err != nil {
			return
		}
	}

	ticker := time.NewTicker(s.sseKeepalive)
	defer ticker.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		case ev, ok := <-ch:
			if !ok {
				return
			}
			if err := writeSSEEvent(w, flusher, ev); err != nil {
				return
			}
		case <-ticker.C:
			if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func writeSSEEvent(w io.Writer, flusher http.Flusher, ev protocol.StreamEvent) error {
	b, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	var sb strings.Builder
	if ev.ID != "" {
		sb.WriteString("id: ")
		sb.WriteString(ev.ID)
		sb.WriteByte('\n')
	}
	if ev.Type != "" {
		sb.WriteString("event: ")
		sb.WriteString(string(ev.Type))
		sb.WriteByte('\n')
	}
	sb.WriteString("data: ")
	sb.Write(b)
	sb.WriteString("\n\n")
	if _, err := io.WriteString(w, sb.String()); err != nil {
		return err
	}
	flusher.Flush()
	return nil
}

// --- PTY Mount (/v1/pty/sessions & /v1/pty/sessions/...) ---

func (s *Server) handlePTY(w http.ResponseWriter, r *http.Request) {
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	isCollection := r.URL.Path == protocol.PathPTYSessions
	if s.holder == nil && (s.ptyMgr == nil || s.ptyHandler != s.ptyMgr) {
		if s.ptyHandler == nil {
			writeError(w, protocol.NewError(protocol.ErrDriverUnavailable, "terminal host is not configured"))
			return
		}
		if r.Method == http.MethodGet && isCollection && s.ptyMgr != nil &&
			(r.URL.Query().Get("workspace_id") != "" || r.URL.Query().Get("task_id") != "") {
			s.listTerminals(w, r)
			return
		}
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/attach") {
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, protocol.PathPTYSessions+"/"), "/attach")
			if resizer, ok := s.ptyHandler.(terminalResizer); ok {
				resizeForAttach(resizer, id, r)
			} else if s.ptyMgr != nil {
				resizeForAttach(s.ptyMgr, id, r)
			}
		}
		s.ptyHandler.ServeHTTP(w, r)
		return
	}
	if (r.Method == http.MethodPost && isCollection) || r.Method == http.MethodDelete {
		s.ptyLifecycle.Lock()
		defer s.ptyLifecycle.Unlock()
	}
	if r.Method == http.MethodPost && isCollection {
		s.createHostedPTY(w, r)
		return
	}
	if r.Method == http.MethodGet && isCollection {
		s.listTerminals(w, r)
		return
	}
	id, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, protocol.PathPTYSessions+"/"), "/")
	if r.Method == http.MethodDelete && id != "" && action == "" {
		if err := s.endTerminal(r.Context(), id); err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"closed": true, "id": id})
		return
	}
	host, err := s.terminalHost(r.Context(), false)
	if err != nil {
		writeError(w, err)
		return
	}
	if r.Method == http.MethodGet && action == "" && id != "" && s.holder != nil {
		if meta, err := s.store.GetPTYSession(r.Context(), id); err == nil && meta.Status != protocol.PTYRunning {
			writeJSON(w, http.StatusOK, meta)
			return
		}
	}
	if host == nil {
		writeError(w, protocol.Errorf(protocol.ErrNotFound, "terminal %q is not running", id))
		return
	}
	if r.Method == http.MethodPost && id != "" && action == "agy-context" {
		s.reportAGYActivityContext(w, r, id, host)
		return
	}
	if r.Method == http.MethodGet && id != "" && action == "" {
		s.ptyLifecycle.Lock()
		defer s.ptyLifecycle.Unlock()
		meta, err := s.getLiveTerminal(r.Context(), host, id)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, meta)
		return
	}
	if r.Method == http.MethodGet && action == "attach" && s.ptyMgr != nil {
		resizeForAttach(s.ptyMgr, id, r)
	}
	host.ServeHTTP(w, r)
}

type terminalResizer interface {
	Resize(string, int, int, int, int) error
}

func resizeForAttach(host terminalResizer, id string, r *http.Request) {
	cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
	rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
	if id != "" && cols > 0 && rows > 0 {
		_ = host.Resize(id, cols, rows, 0, 0)
	}
}

// --- Worker Isolation & Auth Helpers ---

func extractWorkerAuth(r *http.Request) (workerID string, token string, isWorkerReq bool) {
	workerID = strings.TrimSpace(r.Header.Get(client.HeaderWorkerID))
	token = strings.TrimSpace(r.Header.Get(client.HeaderWorkerToken))
	if token == "" {
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	return workerID, token, workerID != "" || token != ""
}

func (s *Server) rejectIfWorkerRequest(r *http.Request) error {
	if _, _, isWorker := extractWorkerAuth(r); isWorker {
		return protocol.NewError(protocol.ErrForbidden, "background workers are forbidden from calling privileged lead/admin endpoints")
	}
	return nil
}

// Task posts decode the payload before checking the optional worker credentials.
func (s *Server) readTaskPost(r *http.Request, taskID string, req any) (string, bool, error) {
	if err := decodeJSONBody(r, req, false); err != nil {
		return "", false, err
	}
	return s.authenticateWorkerRequest(r, taskID)
}

func (s *Server) authenticateWorkerRequest(r *http.Request, taskID string) (string, bool, error) {
	workerID, token, isWorker := extractWorkerAuth(r)
	if !isWorker {
		return "", false, nil
	}
	if workerID == "" {
		return "", true, protocol.NewError(protocol.ErrUnauthorized, "missing X-Swarx-Worker-ID header")
	}
	w, err := s.store.GetWorker(r.Context(), workerID)
	if err != nil {
		if taskID != "" {
			if byName, nerr := s.store.GetWorkerByName(r.Context(), taskID, workerID); nerr == nil {
				w = byName
				err = nil
			}
		}
		if err != nil {
			return "", true, protocol.Errorf(protocol.ErrUnauthorized, "unknown worker %q", workerID)
		}
	}
	if !s.coord.ValidateWorkerToken(w.ID, token) {
		return "", true, protocol.NewError(protocol.ErrUnauthorized, "invalid or missing worker bearer token")
	}
	if taskID != "" && w.TaskID != taskID {
		return "", true, protocol.Errorf(protocol.ErrForbidden, "worker %q is not authorized for task %q", w.ID, taskID)
	}
	return w.ID, true, nil
}

func (s *Server) withShutdownCancel(ctx context.Context) (context.Context, context.CancelFunc) {
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		select {
		case <-s.shutdownCh:
			cancel()
		case <-cctx.Done():
		}
	}()
	return cctx, cancel
}

// --- JSON Helpers ---

func userJSONHandler[Req, Resp any](s *Server, status int, allowEmpty bool, action func(context.Context, Req) (Resp, error)) http.HandlerFunc {
	return s.userAPI(func(w http.ResponseWriter, r *http.Request) error {
		return serveJSON(w, r, status, allowEmpty, action)
	})
}

func taskJSONHandler[Req, Resp any](s *Server, status int, allowEmpty bool, guard leadGuard, action func(context.Context, string, Req) (Resp, error)) http.HandlerFunc {
	return s.taskRoute(false, guard, true, func(w http.ResponseWriter, r *http.Request, taskID string) error {
		return serveJSON(w, r, status, allowEmpty, func(ctx context.Context, req Req) (Resp, error) {
			return action(ctx, taskID, req)
		})
	})
}

func taskResourceJSONHandler[Req, Resp any](s *Server, param string, allowEmpty bool, guard leadGuard, action func(context.Context, string, string, Req) (Resp, error)) http.HandlerFunc {
	return s.taskRoute(false, guard, true, func(w http.ResponseWriter, r *http.Request, taskID string) error {
		resourceID := strings.TrimSpace(r.PathValue(param))
		return serveJSON(w, r, http.StatusOK, allowEmpty, func(ctx context.Context, req Req) (Resp, error) {
			return action(ctx, taskID, resourceID, req)
		})
	})
}

func serveWorkerTaskPost[Req, Resp any](
	s *Server,
	status int,
	prepare func(*Req, string, bool) error,
	action func(context.Context, string, Req) (Resp, error),
) taskAPIFunc {
	return func(w http.ResponseWriter, r *http.Request, taskID string) error {
		var req Req
		workerID, isWorker, err := s.readTaskPost(r, taskID, &req)
		if err != nil {
			return err
		}
		if err := prepare(&req, workerID, isWorker); err != nil {
			return err
		}
		resp, err := action(r.Context(), taskID, req)
		if err != nil {
			return err
		}
		writeJSON(w, status, resp)
		return nil
	}
}

func serveJSON[Req, Resp any](w http.ResponseWriter, r *http.Request, status int, allowEmpty bool, action func(context.Context, Req) (Resp, error)) error {
	var req Req
	if err := decodeJSONBody(r, &req, allowEmpty); err != nil {
		return err
	}
	resp, err := action(r.Context(), req)
	if err != nil {
		return err
	}
	writeJSON(w, status, resp)
	return nil
}

func decodeJSONBody(r *http.Request, dst any, allowEmpty bool) error {
	if r.Body == nil {
		if allowEmpty {
			return nil
		}
		return protocol.NewError(protocol.ErrInvalidArgument, "request body is required")
	}
	defer r.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(r.Body, maxJSONBodyBytes))
	if err != nil {
		return protocol.WrapError(protocol.ErrInvalidArgument, "read request body", err)
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		if allowEmpty {
			return nil
		}
		return protocol.NewError(protocol.ErrInvalidArgument, "request body must not be empty")
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return protocol.WrapError(protocol.ErrInvalidArgument, "invalid JSON request body", err)
	}
	return nil
}

func parseBoolQuery(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, err error) {
	if err == nil {
		w.WriteHeader(http.StatusOK)
		return
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			pe = protocol.WrapError(protocol.ErrTimeout, "request timed out or cancelled", err)
		} else {
			pe = protocol.WrapError(protocol.ErrInternal, err.Error(), err)
		}
	}
	writeJSON(w, pe.HTTPStatus(), protocol.ErrorEnvelope{Error: pe})
}
