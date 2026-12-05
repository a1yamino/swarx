package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	headerWorkerToken = "X-Swarx-Worker-Token"
	headerWorkerID    = "X-Swarx-Worker-ID"
	maxJSONBodyBytes  = 8 << 20
)

func (s *Server) buildHandler() http.Handler {
	mux := http.NewServeMux()

	mux.HandleFunc(protocol.PathHealth, s.handleHealth)
	mux.HandleFunc(protocol.PathProfiles, s.handleProfiles)
	mux.HandleFunc(protocol.PathProfilesSet, s.handleProfilesSet)
	mux.HandleFunc(protocol.PathProfilesAllow, s.handleProfilesAllow)
	mux.HandleFunc(protocol.PathProfilesValidate, s.handleProfilesValidate)
	mux.HandleFunc(protocol.PathPolicyDefaults, s.handlePolicyDefaults)
	mux.HandleFunc(protocol.PathTasks, s.handleTasksRoot)
	mux.HandleFunc(protocol.PathTasks+"/", s.handleTasksSubroutes)
	mux.HandleFunc(protocol.PathAgentTabs, s.handleAgentTabs)
	mux.HandleFunc(protocol.PathAgentTabs+"/", s.handleAgentTabs)
	mux.HandleFunc(protocol.PathWorkspaces, s.handleEnsureWorkspace)
	mux.HandleFunc(protocol.PathWorkspaces+"/", s.handleWorkspaceDeletion)
	mux.HandleFunc(protocol.PathWorkspaces+"/{workspaceID}/diff", s.handleWorkspaceDiff)
	mux.HandleFunc(protocol.PathProjects+"/", s.handleWorkspaceDeletion)
	mux.HandleFunc(protocol.PathEvents, s.handleEventsSSE)
	mux.HandleFunc(protocol.PathPTYSessions, s.handlePTY)
	mux.HandleFunc(protocol.PathPTYSessions+"/", s.handlePTY)

	return mux
}

// --- Health ---

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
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

// --- Profiles ---

func (s *Server) handleProfiles(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	var req protocol.ListProfilesRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		writeError(w, err)
		return
	}

	resp, err := s.coord.ListProfiles(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleProfilesSet(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	var req protocol.SetProfileRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	view, err := s.coord.SetProfile(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, view)
}

func (s *Server) handleProfilesAllow(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	var req protocol.AllowProfilesRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	resp, err := s.coord.AllowProfiles(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleProfilesValidate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	var req protocol.ValidateProfilesRequest
	if err := decodeJSONBody(r, &req, true); err != nil {
		writeError(w, err)
		return
	}
	resp, err := s.coord.ValidateProfiles(r.Context(), req)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePolicyDefaults(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	wsPath := strings.TrimSpace(r.URL.Query().Get("workspace_path"))
	resp, err := s.coord.GetPolicyDefaults(r.Context(), wsPath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// --- Tasks & Sub-routes ---

func (s *Server) handleTasksRoot(w http.ResponseWriter, r *http.Request) {
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	switch r.Method {
	case http.MethodGet:
		q := r.URL.Query()
		wsID := strings.TrimSpace(q.Get("workspace_id"))
		wsPath := strings.TrimSpace(q.Get("workspace_path"))
		status := protocol.TaskStatus(strings.TrimSpace(q.Get("status")))
		if status != "" && !status.Valid() {
			writeError(w, protocol.Errorf(protocol.ErrInvalidArgument, "invalid status filter %q", status))
			return
		}
		if wsID == "" && wsPath == "" && status == "" && q.Get("include_workspaces") == "true" {
			tasks, workspaces, err := s.store.ListTasksAndWorkspaces(r.Context())
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, protocol.ListTasksResponse{Tasks: tasks, Workspaces: workspaces})
			return
		}
		resp, err := s.coord.ListTasks(r.Context(), wsID, wsPath, status)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	case http.MethodPost:
		var req protocol.CreateTaskRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		req.LeadSource = leadSource(r)
		if id := strings.TrimSpace(req.ReuseTaskID); id != "" {
			unlock := s.lockLead(id)
			defer unlock()
			if err := s.checkLead(r, id, false); err != nil {
				writeError(w, err)
				return
			}
		}
		resp, err := s.coord.CreateTask(r.Context(), req)
		if err != nil {
			writeError(w, err)
			return
		}
		s.bindTaskToCallerTab(r.Context(), r, req.TabID, resp.Task.ID)
		s.maybeBindManagedSession(r, resp.Task.ID)
		writeJSON(w, http.StatusCreated, resp)
	default:
		writeMethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) handleTasksSubroutes(w http.ResponseWriter, r *http.Request) {
	rel := strings.TrimPrefix(r.URL.Path, protocol.PathTasks+"/")
	rel = strings.TrimSuffix(rel, "/")
	if rel == "" {
		s.handleTasksRoot(w, r)
		return
	}

	rawSegs := strings.Split(rel, "/")
	segs := make([]string, 0, len(rawSegs))
	for _, seg := range rawSegs {
		unesc, err := url.PathUnescape(seg)
		if err != nil {
			unesc = seg
		}
		segs = append(segs, unesc)
	}

	taskID := strings.TrimSpace(segs[0])
	if taskID == "" {
		writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "task_id is required"))
		return
	}

	if len(segs) == 2 {
		switch segs[1] {
		case "takeover":
			s.handleTakeover(w, r, taskID)
			return
		case "archive":
			s.handleConversationArchive(w, r, taskID)
			return
		}
	}
	if len(segs) == 1 && r.Method == http.MethodDelete {
		s.handleConversationDeletion(w, r, taskID)
		return
	}
	_, _, worker := extractWorkerAuth(r)
	if !worker && len(segs) >= 2 && guardsLeadAction(r, segs[1]) {
		if segs[1] == "session-binding" {
			// Order this before the lead lock, as in hosted PTY creation.
			s.ptyLifecycle.Lock()
			defer s.ptyLifecycle.Unlock()
		}
		unlock := s.lockLead(taskID)
		err := s.checkLead(r, taskID, segs[1] != "session-binding")
		if segs[1] == "wait" {
			unlock() // Long polls fence the cursor update against the owner separately.
		} else {
			defer unlock()
		}
		if err != nil {
			writeError(w, err)
			return
		}
	}
	if !worker && !(len(segs) >= 2 && segs[1] == "session-binding") {
		s.maybeBindManagedSession(r, taskID)
	}

	// GET / PATCH /v1/tasks/{id}
	if len(segs) == 1 {
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		switch r.Method {
		case http.MethodGet:
			snap, err := s.coord.GetTaskSnapshot(r.Context(), taskID)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, snap)
		case http.MethodPatch:
			var req protocol.UpdateTaskRequest
			if err := decodeJSONBody(r, &req, false); err != nil {
				writeError(w, err)
				return
			}
			task, err := s.coord.RenameTask(r.Context(), taskID, req.Title)
			if err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, task)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodPatch, http.MethodDelete)
		}
		return
	}

	action := segs[1]
	switch action {
	case "complete":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		var req protocol.CompleteTaskRequest
		if err := decodeJSONBody(r, &req, true); err != nil {
			writeError(w, err)
			return
		}
		task, err := s.coord.CompleteTask(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, task)

	case "reopen":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		var req protocol.ReopenTaskRequest
		if err := decodeJSONBody(r, &req, true); err != nil {
			writeError(w, err)
			return
		}
		snap, err := s.coord.ReopenTask(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, snap)

	case "cancel":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		var req protocol.CancelTaskRequest
		if err := decodeJSONBody(r, &req, true); err != nil {
			writeError(w, err)
			return
		}
		task, err := s.coord.CancelTask(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, task)

	case "session-binding":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		switch r.Method {
		case http.MethodPut:
			var req protocol.BindSessionRequest
			if err := decodeJSONBody(r, &req, false); err != nil {
				writeError(w, err)
				return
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
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, resp)
		case http.MethodDelete:
			if err := s.coord.ClearTaskSessionBinding(r.Context(), taskID); err != nil {
				writeError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"cleared": true, "task_id": taskID})
		default:
			writeMethodNotAllowed(w, http.MethodPut, http.MethodDelete)
		}

	case "workers":
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		s.handleTaskWorkers(w, r, taskID, segs[2:])

	case "board":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		s.handleTaskBoard(w, r, taskID)

	case "inbox":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		memberID := strings.TrimSpace(r.URL.Query().Get("member_id"))
		resp, err := s.coord.Inbox(r.Context(), taskID, memberID)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "reply":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		var req protocol.ReplyRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		resp, err := s.coord.ReplyClarification(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "submit-verify":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		var req protocol.SubmitVerifyRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		if workerID, isWorker, err := s.authenticateWorkerRequest(r, taskID); err != nil {
			writeError(w, err)
			return
		} else if isWorker {
			req.WorkerID = workerID
		} else if req.AssignmentSeq != 0 {
			writeError(w, protocol.NewError(protocol.ErrForbidden, "an assigned submission requires the worker's credentials"))
			return
		}
		resp, err := s.coord.SubmitVerify(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "integration-snapshot":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		workerID, isWorker, err := s.authenticateWorkerRequest(r, taskID)
		if err != nil {
			writeError(w, err)
			return
		}
		if !isWorker {
			writeError(w, protocol.NewError(protocol.ErrForbidden, "integration verification requires an authenticated verifier"))
			return
		}
		var req protocol.IntegrationSnapshotRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		resp, err := s.coord.IntegrationSnapshot(r.Context(), taskID, workerID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "report-verify":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		var req protocol.ReportVerifyRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		if workerID, isWorker, err := s.authenticateWorkerRequest(r, taskID); err != nil {
			writeError(w, err)
			return
		} else if isWorker {
			req.VerifierID = workerID
		} else if req.IntegrationSnapshotSeq != 0 {
			writeError(w, protocol.NewError(protocol.ErrForbidden, "integration verification requires an authenticated verifier"))
			return
		}
		resp, err := s.coord.ReportVerify(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "ask-lead":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		var req protocol.AskLeadRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		if workerID, isWorker, err := s.authenticateWorkerRequest(r, taskID); err != nil {
			writeError(w, err)
			return
		} else if isWorker {
			req.WorkerID = workerID
		}
		resp, err := s.coord.AskLead(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "wait":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		var req protocol.WaitRequest
		if err := decodeJSONBody(r, &req, true); err != nil {
			writeError(w, err)
			return
		}
		var timeout time.Duration
		if req.TimeoutSeconds > 0 {
			timeout = time.Duration(req.TimeoutSeconds) * time.Second
		}
		waitCtx, cancel := s.withShutdownCancel(r.Context())
		defer cancel()
		ev, err := s.coord.WaitForLead(waitCtx, taskID, req.SinceSeq, timeout, leadSource(r))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, protocol.WaitResponse{Event: ev})

	case "permissions":
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		s.handleTaskPermissions(w, r, taskID, segs[2:])

	case "approval-mode":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		var req protocol.SetApprovalModeRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		resp, err := s.coord.SetApprovalMode(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "merge-authorization":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		var req struct {
			AllowLeadMerge *bool `json:"allow_lead_merge"`
		}
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		if req.AllowLeadMerge == nil {
			writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "allow_lead_merge is required"))
			return
		}
		task, err := s.coord.SetLeadMergeAuthorization(r.Context(), taskID, *req.AllowLeadMerge)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, task)

	case "merge":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if err := s.rejectIfWorkerRequest(r); err != nil {
			writeError(w, err)
			return
		}
		var req protocol.MergeRequest
		if err := decodeJSONBody(r, &req, true); err != nil {
			writeError(w, err)
			return
		}
		resp, err := s.coord.MergeWorker(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "diff":
		if len(segs) != 2 {
			http.NotFound(w, r)
			return
		}
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		if _, _, err := s.authenticateWorkerRequest(r, taskID); err != nil {
			writeError(w, err)
			return
		}
		q := r.URL.Query()
		resp, err := s.coord.GetDiff(r.Context(), taskID, strings.TrimSpace(q.Get("worker_id")), strings.TrimSpace(q.Get("worker_name")))
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleTaskWorkers(w http.ResponseWriter, r *http.Request, taskID string, rest []string) {
	// POST /v1/tasks/{id}/workers (spawn)
	if len(rest) == 0 {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		var req protocol.SpawnWorkerRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		resp, err := s.coord.SpawnWorker(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, resp)
		return
	}

	if len(rest) != 2 {
		http.NotFound(w, r)
		return
	}
	if r.Method != http.MethodPost {
		writeMethodNotAllowed(w, http.MethodPost)
		return
	}
	workerID := strings.TrimSpace(rest[0])
	op := rest[1]

	switch op {
	case "stop":
		var req protocol.StopWorkerRequest
		if err := decodeJSONBody(r, &req, true); err != nil {
			writeError(w, err)
			return
		}
		resp, err := s.coord.StopWorker(r.Context(), taskID, workerID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "retry":
		var req protocol.RetryWorkerRequest
		if err := decodeJSONBody(r, &req, true); err != nil {
			writeError(w, err)
			return
		}
		resp, err := s.coord.RetryWorker(r.Context(), taskID, workerID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case "switch-profile":
		var req protocol.SwitchProfileRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		resp, err := s.coord.SwitchWorkerProfile(r.Context(), taskID, workerID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleTaskBoard(w http.ResponseWriter, r *http.Request, taskID string) {
	switch r.Method {
	case http.MethodGet:
		workerID, isWorker, err := s.authenticateWorkerRequest(r, taskID)
		if err != nil {
			writeError(w, err)
			return
		}
		q := r.URL.Query()
		hasSeqs := q.Has("seqs")
		hasSinceSeq := strings.TrimSpace(q.Get("since_seq")) != ""
		hasLimit := strings.TrimSpace(q.Get("limit")) != ""

		var seqs []int64
		if hasSeqs {
			if hasSinceSeq || hasLimit {
				writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "seqs cannot be combined with since_seq or limit"))
				return
			}
			rawSeqs := strings.TrimSpace(q.Get("seqs"))
			if rawSeqs == "" {
				writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "seqs must not be empty"))
				return
			}
			parts := strings.Split(rawSeqs, ",")
			seqs = make([]int64, 0, len(parts))
			for _, part := range parts {
				p := strings.TrimSpace(part)
				if p == "" {
					writeError(w, protocol.Errorf(protocol.ErrInvalidArgument, "invalid seqs %q", rawSeqs))
					return
				}
				v, err := strconv.ParseInt(p, 10, 64)
				if err != nil || v <= 0 {
					writeError(w, protocol.Errorf(protocol.ErrInvalidArgument, "invalid seq %q in seqs", p))
					return
				}
				seqs = append(seqs, v)
			}
		}

		var sinceSeq int64
		if raw := strings.TrimSpace(q.Get("since_seq")); raw != "" {
			v, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || v < 0 {
				writeError(w, protocol.Errorf(protocol.ErrInvalidArgument, "invalid since_seq %q", raw))
				return
			}
			sinceSeq = v
		}
		var limit int
		if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
			v, err := strconv.Atoi(raw)
			if err != nil || v < 0 {
				writeError(w, protocol.Errorf(protocol.ErrInvalidArgument, "invalid limit %q", raw))
				return
			}
			limit = v
		}
		memberID := strings.TrimSpace(q.Get("member_id"))
		if isWorker {
			memberID = workerID
		}
		var resp protocol.ListBoardResponse
		if hasSeqs {
			resp, err = s.coord.ListBoardBySeqs(r.Context(), taskID, seqs, memberID)
		} else {
			resp, err = s.coord.ListBoard(r.Context(), taskID, sinceSeq, limit, memberID)
		}
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)

	case http.MethodPost:
		var req protocol.PostMessageRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		if workerID, isWorker, err := s.authenticateWorkerRequest(r, taskID); err != nil {
			writeError(w, err)
			return
		} else if isWorker {
			req.AuthorID = workerID
			if req.Kind == "" {
				req.Kind = protocol.PostProgress
			}
			if req.Kind != protocol.PostProgress && req.Kind != protocol.PostReply {
				writeError(w, protocol.Errorf(protocol.ErrForbidden, "worker board posts only allow progress or reply kinds, got %q", req.Kind))
				return
			}
		} else if req.AssignmentSeq != 0 || req.Result != "" || req.ReviewSeq != 0 {
			writeError(w, protocol.NewError(protocol.ErrForbidden, "review verdicts require authenticated worker credentials"))
			return
		}
		resp, err := s.coord.PostMessage(r.Context(), taskID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, resp)

	default:
		writeMethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

func (s *Server) handleTaskPermissions(w http.ResponseWriter, r *http.Request, taskID string, rest []string) {
	// GET /v1/tasks/{id}/permissions
	if len(rest) == 0 {
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		pendingOnly := parseBoolQuery(r.URL.Query().Get("pending_only"))
		resp, err := s.coord.ListPermissions(r.Context(), taskID, pendingOnly)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	// POST /v1/tasks/{id}/permissions/{pid}/approve
	if len(rest) == 2 && rest[1] == "approve" {
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		permID := strings.TrimSpace(rest[0])
		var req protocol.ApprovePermissionRequest
		if err := decodeJSONBody(r, &req, false); err != nil {
			writeError(w, err)
			return
		}
		resp, err := s.coord.ApprovePermission(r.Context(), taskID, permID, req)
		if err != nil {
			writeError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
		return
	}

	http.NotFound(w, r)
}

// --- Real-Time SSE Stream (GET /v1/events) ---

func (s *Server) handleEventsSSE(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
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
	workerID = strings.TrimSpace(r.Header.Get(headerWorkerID))
	token = strings.TrimSpace(r.Header.Get(headerWorkerToken))
	if token == "" {
		if auth := strings.TrimSpace(r.Header.Get("Authorization")); strings.HasPrefix(auth, "Bearer ") {
			token = strings.TrimSpace(strings.TrimPrefix(auth, "Bearer "))
		}
	}
	isWorkerReq = workerID != "" || token != ""
	return workerID, token, isWorkerReq
}

func (s *Server) rejectIfWorkerRequest(r *http.Request) error {
	_, _, isWorker := extractWorkerAuth(r)
	if isWorker {
		return protocol.NewError(protocol.ErrForbidden, "background workers are forbidden from calling privileged lead/admin endpoints")
	}
	return nil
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

func writeMethodNotAllowed(w http.ResponseWriter, allowed ...string) {
	if len(allowed) > 0 {
		w.Header().Set("Allow", strings.Join(allowed, ", "))
	}
	writeJSON(w, http.StatusMethodNotAllowed, protocol.ErrorEnvelope{
		Error: protocol.NewError(protocol.ErrInvalidArgument, "HTTP method not allowed"),
	})
}
