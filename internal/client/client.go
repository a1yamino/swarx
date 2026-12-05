// Package client implements a thin Go stdlib Unix domain socket client for
// swarxd covering all REST endpoints, SSE event streaming, PTY frame
// attachment, and daemon lazy-start with socket-ready polling.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	// EnvSocketPath overrides the default Unix socket path for swarxd.
	EnvSocketPath = "SWARX_SOCKET"
	// EnvWorkerToken provides the worker bearer token for restricted worker calls.
	EnvWorkerToken = "SWARX_WORKER_TOKEN"

	// HeaderWorkerToken authenticates restricted worker-scoped daemon requests.
	HeaderWorkerToken = "X-Swarx-Worker-Token"
	// HeaderWorkerID identifies the worker making a scoped daemon request.
	HeaderWorkerID = "X-Swarx-Worker-ID"

	// UpgradeProtocolPTY is the HTTP Upgrade protocol name for PTY NDJSON streams.
	UpgradeProtocolPTY = "swarx-pty"

	defaultDialTimeout    = 5 * time.Second
	defaultRequestTimeout = 30 * time.Second
	defaultStartTimeout   = 5 * time.Second
	defaultDaemonHost     = "swarxd"
)

// StartDaemonFunc starts swarxd for the given Unix socket path in the
// background. It is injectable for deterministic tests.
type StartDaemonFunc func(ctx context.Context, socketPath string) error

// Options configures a Client connecting to swarxd over a Unix socket.
type Options struct {
	// LeadSource identifies one foreground caller across its CLI/MCP requests.
	LeadSource string
	// InteractiveUser marks direct workbench actions performed by the user.
	InteractiveUser bool
	// SocketPath overrides DefaultSocketPath() when non-empty.
	SocketPath string
	// DisableAutoStart disables lazy-starting swarxd when the socket is
	// unreachable. By default auto-start is enabled.
	DisableAutoStart bool
	// StartTimeout bounds how long EnsureDaemon waits for /v1/health after
	// spawning swarxd. Defaults to 5s.
	StartTimeout time.Duration
	// RequestTimeout is applied to normal RPC calls when the caller's context
	// carries no deadline. Defaults to 30s.
	RequestTimeout time.Duration
	// DaemonBinary overrides os.Executable() when lazy-starting swarxd.
	DaemonBinary string
	// DaemonArgs overrides the default ["daemon", "--socket", socketPath] args.
	DaemonArgs []string
	// StartDaemon overrides process spawning during lazy-start (mainly for tests).
	StartDaemon StartDaemonFunc
	// WorkerToken attaches worker authentication headers to outgoing requests.
	WorkerToken string
	// WorkerID attaches X-Swarx-Worker-ID to outgoing requests.
	WorkerID string
	// ManagedSession provides foreground recovery evidence for task calls.
	ManagedSession *protocol.ManagedSession
	// DialContext optionally overrides Unix socket dialing (mainly for tests).
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Client is a thin Unix domain socket client for swarxd.
type Client struct {
	leadSource      string
	interactiveUser bool
	socketPath      string
	autoStart       bool
	startTimeout    time.Duration
	requestTimeout  time.Duration
	daemonBinary    string
	daemonArgs      []string
	startDaemonFn   StartDaemonFunc
	workerToken     string
	workerID        string
	managedSession  string
	dialContext     func(ctx context.Context, network, addr string) (net.Conn, error)

	httpClient *http.Client
	startMu    sync.Mutex
}

// DefaultSocketPath returns SWARX_SOCKET if set, otherwise
// ~/.local/state/swarx/swarxd.sock.
func DefaultSocketPath() string {
	if v := strings.TrimSpace(os.Getenv(EnvSocketPath)); v != "" {
		return v
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "swarxd.sock")
	}
	return filepath.Join(home, ".local", "state", "swarx", "swarxd.sock")
}

// New constructs a Client with the given options.
func New(opts Options) *Client {
	socketPath := strings.TrimSpace(opts.SocketPath)
	if socketPath == "" {
		socketPath = DefaultSocketPath()
	}
	startTimeout := opts.StartTimeout
	if startTimeout <= 0 {
		startTimeout = defaultStartTimeout
	}
	requestTimeout := opts.RequestTimeout
	if requestTimeout <= 0 {
		requestTimeout = defaultRequestTimeout
	}

	dialFn := opts.DialContext
	if dialFn == nil {
		dialer := &net.Dialer{Timeout: defaultDialTimeout}
		dialFn = func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		}
	}

	transport := &http.Transport{
		DialContext:           dialFn,
		DisableCompression:    true,
		IdleConnTimeout:       60 * time.Second,
		MaxIdleConns:          16,
		MaxIdleConnsPerHost:   16,
		ResponseHeaderTimeout: 0, // Allow long-polling Wait and SSE streams.
	}

	source := strings.TrimSpace(opts.LeadSource)
	if source == "" && !opts.InteractiveUser {
		source = fmt.Sprintf("process:%d", os.Getpid())
	}
	return &Client{
		leadSource:      source,
		interactiveUser: opts.InteractiveUser,
		socketPath:      socketPath,
		autoStart:       !opts.DisableAutoStart,
		startTimeout:    startTimeout,
		requestTimeout:  requestTimeout,
		daemonBinary:    opts.DaemonBinary,
		daemonArgs:      append([]string(nil), opts.DaemonArgs...),
		startDaemonFn:   opts.StartDaemon,
		workerToken:     opts.WorkerToken,
		workerID:        opts.WorkerID,
		managedSession:  encodeManagedSession(opts),
		dialContext:     dialFn,
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   0, // Controlled per-request via context deadlines.
		},
	}
}

// SocketPath returns the configured Unix socket path.
func (c *Client) SocketPath() string {
	return c.socketPath
}

// Close releases idle HTTP connections held by the client.
func (c *Client) Close() error {
	if tr, ok := c.httpClient.Transport.(*http.Transport); ok {
		tr.CloseIdleConnections()
	}
	return nil
}

// --- Health & Workspaces ---

// Health checks swarxd health without triggering daemon lazy-start.
func (c *Client) Health(ctx context.Context) (*protocol.HealthResponse, error) {
	var resp protocol.HealthResponse
	if err := c.doJSONNoAutoStart(ctx, http.MethodGet, protocol.PathHealth, nil, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// EnsureWorkspace registers an existing directory and returns its workspace.
func (c *Client) EnsureWorkspace(ctx context.Context, path string) (*protocol.Workspace, error) {
	var ws protocol.Workspace
	if err := c.doJSON(ctx, http.MethodPost, protocol.PathWorkspaces, nil, protocol.EnsureWorkspaceRequest{WorkspacePath: path}, &ws); err != nil {
		return nil, err
	}
	return &ws, nil
}

// WorkspaceDiff fetches the working-tree diff for a registered workspace.
func (c *Client) WorkspaceDiff(ctx context.Context, workspaceID string) (*protocol.WorkspaceDiffResponse, error) {
	if err := requireID("workspace_id", workspaceID); err != nil {
		return nil, err
	}
	var resp protocol.WorkspaceDiffResponse
	path := protocol.PathWorkspaces + "/" + url.PathEscape(workspaceID) + "/diff"
	if err := c.doJSON(ctx, http.MethodGet, path, nil, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// --- Profiles ---

// ListProfiles returns authorized profiles (and optionally detected local CLI
// candidates) for a workspace or task context.
func (c *Client) ListProfiles(ctx context.Context, req protocol.ListProfilesRequest) (*protocol.ListProfilesResponse, error) {
	var resp protocol.ListProfilesResponse
	if err := c.doJSON(ctx, http.MethodPost, protocol.PathProfiles, nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetProfile adds or updates a profile entry in global or repo profiles.yaml.
func (c *Client) SetProfile(ctx context.Context, req protocol.SetProfileRequest) (*protocol.ProfileView, error) {
	var resp protocol.ProfileView
	if err := c.doJSON(ctx, http.MethodPost, protocol.PathProfilesSet, nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AllowProfiles narrows the repo-level allow_profiles list.
func (c *Client) AllowProfiles(ctx context.Context, req protocol.AllowProfilesRequest) (*protocol.ListProfilesResponse, error) {
	var resp protocol.ListProfilesResponse
	if err := c.doJSON(ctx, http.MethodPost, protocol.PathProfilesAllow, nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ValidateProfiles validates profiles.yaml schema, driver availability, and
// thinking-level compatibility.
func (c *Client) ValidateProfiles(ctx context.Context, req protocol.ValidateProfilesRequest) (*protocol.ValidateProfilesResponse, error) {
	var resp protocol.ValidateProfilesResponse
	if err := c.doJSON(ctx, http.MethodPost, protocol.PathProfilesValidate, nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// --- Tasks ---

// ListTasksFilter filters tasks returned by ListTasks.
type ListTasksFilter struct {
	WorkspaceID       string
	WorkspacePath     string
	Status            protocol.TaskStatus
	IncludeWorkspaces bool // Include projects, even empty ones, with an unfiltered task list.
}

// ListTasks returns tasks matching the optional filter.
func (c *Client) ListTasks(ctx context.Context, filter ListTasksFilter) (*protocol.ListTasksResponse, error) {
	q := url.Values{}
	if filter.WorkspaceID != "" {
		q.Set("workspace_id", filter.WorkspaceID)
	}
	if filter.WorkspacePath != "" {
		q.Set("workspace_path", filter.WorkspacePath)
	}
	if filter.Status != "" {
		q.Set("status", string(filter.Status))
	}
	if filter.IncludeWorkspaces {
		q.Set("include_workspaces", "true")
	}
	var resp protocol.ListTasksResponse
	if err := c.doJSON(ctx, http.MethodGet, protocol.PathTasks, q, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CreateTask creates a new swarm task in a workspace.
func (c *Client) CreateTask(ctx context.Context, req protocol.CreateTaskRequest) (*protocol.CreateTaskResponse, error) {
	if req.ReuseTaskID != "" {
		if err := c.requireLeadOwnership(ctx); err != nil {
			return nil, err
		}
	}
	var resp protocol.CreateTaskResponse
	if err := c.doJSON(ctx, http.MethodPost, protocol.PathTasks, nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetPolicyDefaults returns the effective default approval and merge settings
// for workspacePath resolved from repo -> global -> baseline.
func (c *Client) GetPolicyDefaults(ctx context.Context, workspacePath string) (*protocol.PolicyDefaultsResponse, error) {
	var q url.Values
	if ws := strings.TrimSpace(workspacePath); ws != "" {
		q = url.Values{"workspace_path": []string{ws}}
	}
	var resp protocol.PolicyDefaultsResponse
	if err := c.doJSON(ctx, http.MethodGet, protocol.PathPolicyDefaults, q, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetTask fetches the aggregated TaskSnapshot for a task.
func (c *Client) GetTask(ctx context.Context, taskID string) (*protocol.TaskSnapshot, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.TaskSnapshot
	if err := c.doJSON(ctx, http.MethodGet, taskPath(taskID), nil, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RenameTask updates a task's display title.
func (c *Client) RenameTask(ctx context.Context, taskID, title string) (*protocol.Task, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.Task
	if err := c.doJSON(ctx, http.MethodPatch, taskPath(taskID), nil, protocol.UpdateTaskRequest{Title: title}, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ReopenTask transitions a completed task back into active state for a new
// collaboration round and returns the updated snapshot.
func (c *Client) ReopenTask(ctx context.Context, taskID string, req protocol.ReopenTaskRequest) (*protocol.TaskSnapshot, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if err := c.requireLeadOwnership(ctx); err != nil {
		return nil, err
	}
	var resp protocol.TaskSnapshot
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "reopen"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetTaskArchived archives or restores a conversation in the task list.
func (c *Client) SetTaskArchived(ctx context.Context, taskID string, archived bool) error {
	if err := requireID("task_id", taskID); err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodPut, taskPath(taskID, "archive"), nil, protocol.SetTaskArchivedRequest{Archived: &archived}, nil)
}

// DeleteTask deletes a conversation and its Swarx records.
func (c *Client) DeleteTask(ctx context.Context, taskID string) error {
	if err := requireID("task_id", taskID); err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodDelete, taskPath(taskID), nil, nil, nil)
}

// DeleteWorkspace deletes one workspace and its conversations from Swarx.
func (c *Client) DeleteWorkspace(ctx context.Context, workspaceID string) error {
	if err := requireID("workspace_id", workspaceID); err != nil {
		return err
	}
	path := protocol.PathWorkspaces + "/" + url.PathEscape(workspaceID)
	return c.doJSON(ctx, http.MethodDelete, path, nil, nil, nil)
}

// DeleteProject deletes the Swarx project containing the given workspace.
func (c *Client) DeleteProject(ctx context.Context, workspaceID string) error {
	if err := requireID("workspace_id", workspaceID); err != nil {
		return err
	}
	path := protocol.PathProjects + "/" + url.PathEscape(workspaceID)
	return c.doJSON(ctx, http.MethodDelete, path, nil, nil, nil)
}

// BindTaskSession records or replaces an external CLI session binding for a task.
func (c *Client) BindTaskSession(ctx context.Context, taskID string, req protocol.BindSessionRequest) (*protocol.BindSessionResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.BindSessionResponse
	if err := c.doJSON(ctx, http.MethodPut, taskPath(taskID, "session-binding"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ClearTaskSessionBinding removes any stored external CLI session binding for a task.
func (c *Client) ClearTaskSessionBinding(ctx context.Context, taskID string) error {
	if err := requireID("task_id", taskID); err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodDelete, taskPath(taskID, "session-binding"), nil, nil, nil)
}

// CompleteTask marks a task completed after lead final review.
func (c *Client) CompleteTask(ctx context.Context, taskID string, req protocol.CompleteTaskRequest) (*protocol.Task, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.Task
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "complete"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CancelTask cancels a task and optionally discards unmerged worktrees.
func (c *Client) CancelTask(ctx context.Context, taskID string, req protocol.CancelTaskRequest) (*protocol.Task, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.Task
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "cancel"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// --- Workers ---

// SpawnWorker spawns a background worker on a task using an allowlisted profile.
func (c *Client) SpawnWorker(ctx context.Context, taskID string, req protocol.SpawnWorkerRequest) (*protocol.SpawnWorkerResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	// Older daemons ignore unrecognized JSON fields and would start the default model.
	if req.ForegroundModel != "" {
		var health protocol.HealthResponse
		if err := c.doJSON(ctx, http.MethodGet, protocol.PathHealth, nil, nil, &health); err != nil {
			return nil, err
		}
		supported := health.ForegroundModelForAllDrivers
		if !supported && health.ForegroundModelSupported {
			// Daemons predating multi-driver inheritance accept the field but
			// only apply it to synthesized Codex workers.
			snapshot, err := c.GetTask(ctx, taskID)
			if err != nil {
				return nil, err
			}
			supported = snapshot.Task.LeadAgent == protocol.AgentCodex || snapshot.Task.LeadAgent == "codex-acp"
		}
		if !supported {
			return nil, protocol.NewError(protocol.ErrConflict, "the running swarxd cannot inherit the foreground model; restart it with the updated swarx after its active sessions finish")
		}
	}
	var resp protocol.SpawnWorkerResponse
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "workers"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// StopWorker stops a running or waiting worker.
func (c *Client) StopWorker(ctx context.Context, taskID, workerID string, req protocol.StopWorkerRequest) (*protocol.WorkerActionResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if err := requireID("worker_id", workerID); err != nil {
		return nil, err
	}
	var resp protocol.WorkerActionResponse
	if err := c.doJSON(ctx, http.MethodPost, workerPath(taskID, workerID, "stop"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RetryWorker retries a failed, stopped, or quota-exhausted worker.
func (c *Client) RetryWorker(ctx context.Context, taskID, workerID string, req protocol.RetryWorkerRequest) (*protocol.WorkerActionResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if err := requireID("worker_id", workerID); err != nil {
		return nil, err
	}
	var resp protocol.WorkerActionResponse
	if err := c.doJSON(ctx, http.MethodPost, workerPath(taskID, workerID, "retry"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SwitchProfile switches a worker to a new profile while preserving task context.
func (c *Client) SwitchProfile(ctx context.Context, taskID, workerID string, req protocol.SwitchProfileRequest) (*protocol.WorkerActionResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if err := requireID("worker_id", workerID); err != nil {
		return nil, err
	}
	var resp protocol.WorkerActionResponse
	if err := c.doJSON(ctx, http.MethodPost, workerPath(taskID, workerID, "switch-profile"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// --- Board, Inbox, Verification, Clarifications & Wait ---

// ListBoardOptions filters board posts returned by ListBoard.
type ListBoardOptions struct {
	SinceSeq int64
	Limit    int
	MemberID string
	Seqs     []int64
}

// ListBoard returns ordered append-only board posts for a task.
func (c *Client) ListBoard(ctx context.Context, taskID string, opts ListBoardOptions) (*protocol.ListBoardResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	q := url.Values{}
	if opts.SinceSeq > 0 {
		q.Set("since_seq", strconv.FormatInt(opts.SinceSeq, 10))
	}
	if opts.Limit > 0 {
		q.Set("limit", strconv.Itoa(opts.Limit))
	}
	if opts.MemberID != "" {
		q.Set("member_id", opts.MemberID)
	}
	if len(opts.Seqs) > 0 {
		parts := make([]string, len(opts.Seqs))
		for i, seq := range opts.Seqs {
			parts[i] = strconv.FormatInt(seq, 10)
		}
		q.Set("seqs", strings.Join(parts, ","))
	}
	var resp protocol.ListBoardResponse
	if err := c.doJSON(ctx, http.MethodGet, taskPath(taskID, "board"), q, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// PostMessage appends a new message to a task's board.
func (c *Client) PostMessage(ctx context.Context, taskID string, req protocol.PostMessageRequest) (*protocol.PostMessageResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if req.Kind == protocol.PostAssignment || req.Kind == protocol.PostReviewPass || req.Kind == protocol.PostReviewFail ||
		req.AssignmentType != "" || req.AssignmentSeq != 0 || req.Result != "" || req.ReviewSeq != 0 {
		review := req.AssignmentType == protocol.AssignmentReview || req.AssignmentSeq != 0 || req.ReviewSeq != 0 || req.Result != ""
		if err := c.requireAssignmentWorkflow(ctx, review); err != nil {
			return nil, err
		}
	}
	var resp protocol.PostMessageResponse
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "board"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Inbox fetches unread/actionable posts, pending permissions, and waiting merges
// for a member (defaults to "lead" when memberID is empty).
func (c *Client) Inbox(ctx context.Context, taskID, memberID string) (*protocol.InboxResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	q := url.Values{}
	if memberID != "" {
		q.Set("member_id", memberID)
	}
	var resp protocol.InboxResponse
	if err := c.doJSON(ctx, http.MethodGet, taskPath(taskID, "inbox"), q, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Reply answers a worker's clarification question and resumes the worker.
func (c *Client) Reply(ctx context.Context, taskID string, req protocol.ReplyRequest) (*protocol.PostMessageResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.PostMessageResponse
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "reply"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SubmitVerify commits a worker's worktree branch, anchors HEAD SHA, and
// notifies verifier(s).
func (c *Client) SubmitVerify(ctx context.Context, taskID string, req protocol.SubmitVerifyRequest) (*protocol.SubmitVerifyResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if req.AssignmentSeq != 0 {
		if err := c.requireAssignmentWorkflow(ctx, false); err != nil {
			return nil, err
		}
	}
	var resp protocol.SubmitVerifyResponse
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "submit-verify"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// IntegrationSnapshot records the workspace state the verifier is about to test.
func (c *Client) IntegrationSnapshot(ctx context.Context, taskID string, req protocol.IntegrationSnapshotRequest) (*protocol.PostMessageResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.PostMessageResponse
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "integration-snapshot"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ReportVerify records a verifier's pass/fail report against a submission or an integration snapshot.
func (c *Client) ReportVerify(ctx context.Context, taskID string, req protocol.ReportVerifyRequest) (*protocol.ReportVerifyResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.ReportVerifyResponse
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "report-verify"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// AskLead raises a design/requirements clarification question from a worker.
func (c *Client) AskLead(ctx context.Context, taskID string, req protocol.AskLeadRequest) (*protocol.PostMessageResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.PostMessageResponse
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "ask-lead"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Wait blocks until the next actionable WaitEvent or timeout heartbeat.
func (c *Client) Wait(ctx context.Context, taskID string, req protocol.WaitRequest) (*protocol.WaitResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	waitCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		timeout := 75 * time.Second
		if req.TimeoutSeconds > 0 {
			timeout = time.Duration(req.TimeoutSeconds)*time.Second + 15*time.Second
		}
		waitCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	var resp protocol.WaitResponse
	if err := c.doJSONWithContext(waitCtx, http.MethodPost, taskPath(taskID, "wait"), nil, req, &resp, c.autoStart); err != nil {
		return nil, err
	}
	return &resp, nil
}

// --- Permissions, Approval Mode, Merge & Diff ---

// ListPermissions returns permission requests (optionally only pending ones)
// for a task.
func (c *Client) ListPermissions(ctx context.Context, taskID string, pendingOnly bool) (*protocol.ListPermissionsResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	q := url.Values{}
	if pendingOnly {
		q.Set("pending_only", "true")
	}
	var resp protocol.ListPermissionsResponse
	if err := c.doJSON(ctx, http.MethodGet, taskPath(taskID, "permissions"), q, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ApprovePermission resolves a pending permission request.
func (c *Client) ApprovePermission(ctx context.Context, taskID, permID string, req protocol.ApprovePermissionRequest) (*protocol.ApprovePermissionResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if err := requireID("permission_id", permID); err != nil {
		return nil, err
	}
	var resp protocol.ApprovePermissionResponse
	path := taskPath(taskID, "permissions", permID, "approve")
	if err := c.doJSON(ctx, http.MethodPost, path, nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetApprovalMode dynamically toggles a task's lead_approval_mode.
func (c *Client) SetApprovalMode(ctx context.Context, taskID string, req protocol.SetApprovalModeRequest) (*protocol.SetApprovalModeResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.SetApprovalModeResponse
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "approval-mode"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// SetLeadMergeAuthorization updates whether the foreground lead is authorized
// to merge verified worktree branches for a task.
func (c *Client) SetLeadMergeAuthorization(ctx context.Context, taskID string, allow bool) (*protocol.Task, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	req := struct {
		AllowLeadMerge bool `json:"allow_lead_merge"`
	}{
		AllowLeadMerge: allow,
	}
	var resp protocol.Task
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "merge-authorization"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// Merge merges a verified worktree branch into the main branch/workspace.
func (c *Client) Merge(ctx context.Context, taskID string, req protocol.MergeRequest) (*protocol.MergeResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var resp protocol.MergeResponse
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "merge"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DiffOptions filters diffs returned by Diff.
type DiffOptions struct {
	WorkerID   string
	WorkerName string
}

// Diff fetches branch/workspace diffs for a task.
func (c *Client) Diff(ctx context.Context, taskID string, opts DiffOptions) (*protocol.DiffResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	q := url.Values{}
	if opts.WorkerID != "" {
		q.Set("worker_id", opts.WorkerID)
	}
	if opts.WorkerName != "" {
		q.Set("worker_name", opts.WorkerName)
	}
	var resp protocol.DiffResponse
	if err := c.doJSON(ctx, http.MethodGet, taskPath(taskID, "diff"), q, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// --- PTY Session Control ---

// ListPTYFilter filters PTY sessions returned by ListPTYSessions.
type ListPTYFilter struct {
	WorkspaceID string
	TaskID      string
}

// ListPTYSessions lists daemon-hosted foreground PTY sessions.
func (c *Client) ListPTYSessions(ctx context.Context, filter ListPTYFilter) (*protocol.ListPTYResponse, error) {
	q := url.Values{}
	if filter.WorkspaceID != "" {
		q.Set("workspace_id", filter.WorkspaceID)
	}
	if filter.TaskID != "" {
		q.Set("task_id", filter.TaskID)
	}
	var resp protocol.ListPTYResponse
	if err := c.doJSON(ctx, http.MethodGet, protocol.PathPTYSessions, q, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// CreatePTYSession starts a daemon-hosted foreground CLI PTY session.
func (c *Client) CreatePTYSession(ctx context.Context, req protocol.CreatePTYRequest) (*protocol.CreatePTYResponse, error) {
	if req.ExpectedLeadOwner != nil {
		if err := c.requireLeadOwnership(ctx); err != nil {
			return nil, err
		}
	}
	var resp protocol.CreatePTYResponse
	if err := c.doJSON(ctx, http.MethodPost, protocol.PathPTYSessions, nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// GetPTYSession retrieves metadata for a single PTY session.
func (c *Client) GetPTYSession(ctx context.Context, sessionID string) (*protocol.PTYSession, error) {
	if err := requireID("session_id", sessionID); err != nil {
		return nil, err
	}
	var resp protocol.PTYSession
	if err := c.doJSON(ctx, http.MethodGet, ptyPath(sessionID), nil, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// ResizePTYSession resizes a daemon-hosted PTY session via REST.
func (c *Client) ResizePTYSession(ctx context.Context, sessionID string, req protocol.ResizePTYRequest) error {
	if err := requireID("session_id", sessionID); err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodPost, ptyPath(sessionID, "resize"), nil, req, nil)
}

// ClearPTYSession sends a server-side clear screen request for a PTY session.
func (c *Client) ClearPTYSession(ctx context.Context, sessionID string) error {
	if err := requireID("session_id", sessionID); err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodPost, ptyPath(sessionID, "clear"), nil, nil, nil)
}

// ReportPTYActivity posts a CLI lifecycle hook activity transition for a PTY session.
func (c *Client) ReportPTYActivity(ctx context.Context, sessionID string, req protocol.ReportPTYActivityRequest) (*protocol.PTYActivity, error) {
	if err := requireID("session_id", sessionID); err != nil {
		return nil, err
	}
	var resp protocol.PTYActivity
	if err := c.doJSON(ctx, http.MethodPost, ptyPath(sessionID, "activity"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// --- Agent Tabs ---

func tabPath(tabID string, parts ...string) string {
	segs := make([]string, 0, 2+len(parts))
	segs = append(segs, protocol.PathAgentTabs, url.PathEscape(tabID))
	for _, p := range parts {
		segs = append(segs, url.PathEscape(p))
	}
	return strings.Join(segs, "/")
}

func (c *Client) ListAgentTabs(ctx context.Context, workspaceID string, includeArchived bool) (*protocol.ListAgentTabsResponse, error) {
	q := url.Values{}
	if strings.TrimSpace(workspaceID) != "" {
		q.Set("workspace_id", strings.TrimSpace(workspaceID))
	}
	if includeArchived {
		q.Set("include_archived", "true")
	}
	var resp protocol.ListAgentTabsResponse
	if err := c.doJSON(ctx, http.MethodGet, protocol.PathAgentTabs, q, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) CreateAgentTab(ctx context.Context, req protocol.CreateAgentTabRequest) (*protocol.AgentTab, error) {
	// Older daemons require an explicit opt-in for newly created terminals.
	req.KeepAfterLoss = true
	var resp protocol.AgentTab
	if err := c.doJSON(ctx, http.MethodPost, protocol.PathAgentTabs, nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) GetAgentTab(ctx context.Context, tabID string) (*protocol.AgentTab, error) {
	if err := requireID("tab_id", tabID); err != nil {
		return nil, err
	}
	var resp protocol.AgentTab
	if err := c.doJSON(ctx, http.MethodGet, tabPath(tabID), nil, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) UpdateAgentTab(ctx context.Context, tabID string, req protocol.UpdateAgentTabRequest) (*protocol.AgentTab, error) {
	if err := requireID("tab_id", tabID); err != nil {
		return nil, err
	}
	var resp protocol.AgentTab
	if err := c.doJSON(ctx, http.MethodPatch, tabPath(tabID), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) DeleteAgentTab(ctx context.Context, tabID string) error {
	if err := requireID("tab_id", tabID); err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodDelete, tabPath(tabID), nil, nil, nil)
}

func (c *Client) EndAgentTab(ctx context.Context, tabID string) (*protocol.AgentTab, error) {
	if err := requireID("tab_id", tabID); err != nil {
		return nil, err
	}
	var resp protocol.AgentTab
	if err := c.doJSON(ctx, http.MethodPost, tabPath(tabID, "end"), nil, nil, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// RetryAgentTabTerminal requests recovery of a lost terminal.
func (c *Client) RetryAgentTabTerminal(ctx context.Context, tabID string) (*protocol.AgentTab, error) {
	if err := requireID("tab_id", tabID); err != nil {
		return nil, err
	}
	var resp protocol.AgentTab
	if err := c.doJSON(ctx, http.MethodPost, tabPath(tabID, "retry"), nil, nil, &resp); err != nil {
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != protocol.ErrNotFound || pe.Message != "404 page not found" {
			return nil, err
		}
		// Daemons without this route answered with http.NotFound and accepted
		// an explicit keep request to retry recovery.
		tab, err := c.GetAgentTab(ctx, tabID)
		if err != nil {
			return nil, err
		}
		if tab.TerminalStatus != protocol.PTYLost {
			return nil, protocol.NewError(protocol.ErrConflict, "only a lost terminal can be retried")
		}
		keep := true
		return c.UpdateAgentTab(ctx, tabID, protocol.UpdateAgentTabRequest{KeepAfterLoss: &keep})
	}
	return &resp, nil
}

func (c *Client) BindAgentTabSession(ctx context.Context, tabID string, req protocol.BindTabSessionRequest) (*protocol.AgentTab, error) {
	if err := requireID("tab_id", tabID); err != nil {
		return nil, err
	}
	var resp protocol.AgentTab
	if err := c.doJSON(ctx, http.MethodPost, tabPath(tabID, "session"), nil, req, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

// DeletePTYSession terminates a daemon-hosted PTY session.
func (c *Client) DeletePTYSession(ctx context.Context, sessionID string) error {
	if err := requireID("session_id", sessionID); err != nil {
		return err
	}
	return c.doJSON(ctx, http.MethodDelete, ptyPath(sessionID), nil, nil, nil)
}

// --- Internal HTTP Helpers ---

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, reqBody, out any) error {
	reqCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, cancel = context.WithTimeout(ctx, c.requestTimeout)
		defer cancel()
	}
	return c.doJSONWithContext(reqCtx, method, path, query, reqBody, out, c.autoStart)
}

func (c *Client) doJSONNoAutoStart(ctx context.Context, method, path string, query url.Values, reqBody, out any) error {
	reqCtx := ctx
	var cancel context.CancelFunc
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		reqCtx, cancel = context.WithTimeout(ctx, c.requestTimeout)
		defer cancel()
	}
	return c.doJSONWithContext(reqCtx, method, path, query, reqBody, out, false)
}

func (c *Client) doJSONWithContext(ctx context.Context, method, path string, query url.Values, reqBody, out any, allowAutoStart bool) error {
	var payload []byte
	if reqBody != nil {
		var err error
		payload, err = json.Marshal(reqBody)
		if err != nil {
			return protocol.WrapError(protocol.ErrInvalidArgument, "encode request body", err)
		}
	}

	resp, err := c.sendRequest(ctx, method, path, query, payload, allowAutoStart)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return protocol.WrapError(protocol.ErrInternal, "read daemon response", err)
	}

	if resp.StatusCode >= 400 {
		return decodeHTTPError(resp.StatusCode, body)
	}

	if out == nil || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		return protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("decode %s %s response", method, path), err)
	}
	return nil
}

func (c *Client) sendRequest(ctx context.Context, method, path string, query url.Values, payload []byte, allowAutoStart bool) (*http.Response, error) {
	buildReq := func() (*http.Request, error) {
		u := buildURL(path, query)
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
		if err != nil {
			return nil, protocol.WrapError(protocol.ErrInvalidArgument, "build daemon request", err)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		c.applyAuthHeaders(req.Header)
		return req, nil
	}

	req, err := buildReq()
	if err != nil {
		return nil, err
	}
	resp, err := c.httpClient.Do(req)
	if err == nil {
		return resp, nil
	}

	if allowAutoStart && isDaemonUnreachable(err) && ctx.Err() == nil {
		if startErr := c.EnsureDaemon(ctx); startErr != nil {
			return nil, startErr
		}
		retryReq, reqErr := buildReq()
		if reqErr != nil {
			return nil, reqErr
		}
		resp, err = c.httpClient.Do(retryReq)
		if err == nil {
			return resp, nil
		}
	}

	return nil, classifyTransportError(ctx, err, c.socketPath)
}

func (c *Client) applyAuthHeaders(h http.Header) {
	if c.workerToken == "" && c.workerID == "" {
		if c.interactiveUser {
			h.Set(protocol.HeaderInteractiveUser, "1")
		} else {
			h.Set(protocol.HeaderLeadSource, c.leadSource)
			c.applyManagedSessionHeader(h)
		}
		if tabID := strings.TrimSpace(os.Getenv("SWARX_TAB_ID")); tabID != "" {
			h.Set(protocol.HeaderTabID, tabID)
		}
	}
	if c.workerToken != "" {
		h.Set(HeaderWorkerToken, c.workerToken)
		h.Set("Authorization", "Bearer "+c.workerToken)
	}
	if c.workerID != "" {
		h.Set(HeaderWorkerID, c.workerID)
	}
}

func buildURL(path string, query url.Values) string {
	u := "http://" + defaultDaemonHost + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

func taskPath(taskID string, parts ...string) string {
	segs := make([]string, 0, 2+len(parts))
	segs = append(segs, protocol.PathTasks, url.PathEscape(taskID))
	for _, p := range parts {
		segs = append(segs, url.PathEscape(p))
	}
	return strings.Join(segs, "/")
}

func workerPath(taskID, workerID string, parts ...string) string {
	segs := make([]string, 0, 4+len(parts))
	segs = append(segs, protocol.PathTasks, url.PathEscape(taskID), "workers", url.PathEscape(workerID))
	for _, p := range parts {
		segs = append(segs, url.PathEscape(p))
	}
	return strings.Join(segs, "/")
}

func ptyPath(sessionID string, parts ...string) string {
	segs := make([]string, 0, 2+len(parts))
	segs = append(segs, protocol.PathPTYSessions, url.PathEscape(sessionID))
	for _, p := range parts {
		segs = append(segs, url.PathEscape(p))
	}
	return strings.Join(segs, "/")
}

func requireID(name, value string) error {
	if strings.TrimSpace(value) == "" {
		return protocol.Errorf(protocol.ErrInvalidArgument, "%s is required", name)
	}
	return nil
}

func decodeHTTPError(status int, body []byte) error {
	var env protocol.ErrorEnvelope
	if len(body) > 0 && json.Unmarshal(body, &env) == nil && env.Error != nil && (env.Error.Code != "" || env.Error.Message != "") {
		if env.Error.Code == "" {
			env.Error.Code = errorCodeForHTTPStatus(status)
		}
		return env.Error
	}
	var direct protocol.Error
	if len(body) > 0 && json.Unmarshal(body, &direct) == nil && direct.Code != "" {
		return &direct
	}
	msg := strings.TrimSpace(string(body))
	if msg == "" {
		msg = http.StatusText(status)
	}
	return protocol.NewError(errorCodeForHTTPStatus(status), msg)
}

func errorCodeForHTTPStatus(status int) protocol.ErrorCode {
	switch status {
	case http.StatusBadRequest:
		return protocol.ErrInvalidArgument
	case http.StatusUnauthorized:
		return protocol.ErrUnauthorized
	case http.StatusForbidden:
		return protocol.ErrForbidden
	case http.StatusNotFound:
		return protocol.ErrNotFound
	case http.StatusConflict:
		return protocol.ErrConflict
	case http.StatusTooManyRequests:
		return protocol.ErrQuotaExhausted
	case http.StatusGatewayTimeout:
		return protocol.ErrTimeout
	case http.StatusServiceUnavailable:
		return protocol.ErrDaemonUnavailable
	default:
		return protocol.ErrInternal
	}
}

func classifyTransportError(ctx context.Context, err error, socketPath string) error {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return protocol.WrapError(protocol.ErrTimeout, "daemon request timed out", err)
	}
	if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
		return protocol.WrapError(protocol.ErrTimeout, "daemon request cancelled", err)
	}
	if isDaemonUnreachable(err) {
		return protocol.WrapError(protocol.ErrDaemonUnavailable, fmt.Sprintf("swarxd unavailable at %s", socketPath), err).WithRetryable(true)
	}
	return protocol.WrapError(protocol.ErrDaemonUnavailable, "daemon transport error", err).WithRetryable(true)
}

// Older daemons ignore new fields. Check before asking them to reuse a task
// or launch a process whose safe start depends on comparing lead owners.
func (c *Client) requireLeadOwnership(ctx context.Context) error {
	var health protocol.HealthResponse
	if err := c.doJSON(ctx, http.MethodGet, protocol.PathHealth, nil, nil, &health); err != nil {
		return err
	}
	if !health.LeadOwnershipSupported {
		return protocol.NewError(protocol.ErrConflict, "running swarxd does not support strict task reuse or lead handoff; restart the updated daemon after active sessions finish")
	}
	return nil
}

// Older daemons can silently treat a review verdict as a chat message or
// submit changes without linking the assignment. Check before writing.
func (c *Client) requireAssignmentWorkflow(ctx context.Context, review bool) error {
	var health protocol.HealthResponse
	if err := c.doJSON(ctx, http.MethodGet, protocol.PathHealth, nil, nil, &health); err != nil {
		return err
	}
	if !health.AssignmentWorkflowSupported {
		return protocol.NewError(protocol.ErrConflict, "running swarxd does not support structured assignments; restart the updated daemon after active sessions finish and retry")
	}
	if review && !health.ReviewCheckpointSupported {
		return protocol.NewError(protocol.ErrConflict, "running swarxd cannot bind reviews to a version before work starts; restart the updated daemon after active sessions finish and retry")
	}
	return nil
}

// Takeover transfers the named task from the observed owner to this foreground caller.
func (c *Client) Takeover(ctx context.Context, taskID, from string) (*protocol.Task, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	var task protocol.Task
	if err := c.doJSON(ctx, http.MethodPost, taskPath(taskID, "takeover"), nil, protocol.TakeoverRequest{ExpectedOwner: &from}, &task); err != nil {
		return nil, err
	}
	return &task, nil
}
