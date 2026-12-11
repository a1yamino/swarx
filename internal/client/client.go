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

	"github.com/stillpluto/swarx/internal/protocol"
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
	// DialContext optionally overrides Unix socket dialing (mainly for tests).
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
}

// Client is a thin Unix domain socket client for swarxd.
type Client struct {
	leadSource     string
	socketPath     string
	autoStart      bool
	startTimeout   time.Duration
	requestTimeout time.Duration
	daemonBinary   string
	daemonArgs     []string
	startDaemonFn  StartDaemonFunc
	workerToken    string
	workerID       string
	dialContext    func(ctx context.Context, network, addr string) (net.Conn, error)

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
	if source == "" {
		source = fmt.Sprintf("process:%d", os.Getpid())
	}
	return &Client{
		leadSource:     source,
		socketPath:     socketPath,
		autoStart:      !opts.DisableAutoStart,
		startTimeout:   startTimeout,
		requestTimeout: requestTimeout,
		daemonBinary:   opts.DaemonBinary,
		daemonArgs:     append([]string(nil), opts.DaemonArgs...),
		startDaemonFn:  opts.StartDaemon,
		workerToken:    opts.WorkerToken,
		workerID:       opts.WorkerID,
		dialContext:    dialFn,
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

// --- Health ---

// Health checks swarxd health without triggering daemon lazy-start.
func (c *Client) Health(ctx context.Context) (*protocol.HealthResponse, error) {
	var resp protocol.HealthResponse
	if err := c.doJSONWithTimeout(ctx, http.MethodGet, protocol.PathHealth, nil, nil, &resp, false); err != nil {
		return nil, err
	}
	return &resp, nil
}

// --- Profiles ---

// ListProfiles returns authorized profiles (and optionally detected local CLI
// candidates) for a workspace or task context.
func (c *Client) ListProfiles(ctx context.Context, req protocol.ListProfilesRequest) (*protocol.ListProfilesResponse, error) {
	return requestJSON[protocol.ListProfilesResponse](ctx, c, http.MethodPost, protocol.PathProfiles, nil, req)
}

// SetProfile adds or updates a profile entry in global or repo profiles.yaml.
func (c *Client) SetProfile(ctx context.Context, req protocol.SetProfileRequest) (*protocol.ProfileView, error) {
	return requestJSON[protocol.ProfileView](ctx, c, http.MethodPost, protocol.PathProfilesSet, nil, req)
}

// AllowProfiles narrows the repo-level allow_profiles list.
func (c *Client) AllowProfiles(ctx context.Context, req protocol.AllowProfilesRequest) (*protocol.ListProfilesResponse, error) {
	return requestJSON[protocol.ListProfilesResponse](ctx, c, http.MethodPost, protocol.PathProfilesAllow, nil, req)
}

// ValidateProfiles validates profiles.yaml schema, driver availability, and
// thinking-level compatibility.
func (c *Client) ValidateProfiles(ctx context.Context, req protocol.ValidateProfilesRequest) (*protocol.ValidateProfilesResponse, error) {
	return requestJSON[protocol.ValidateProfilesResponse](ctx, c, http.MethodPost, protocol.PathProfilesValidate, nil, req)
}

// --- Tasks ---

// ListTasksFilter filters tasks returned by ListTasks.
type ListTasksFilter struct {
	WorkspaceID   string
	WorkspacePath string
	Status        protocol.TaskStatus
}

// ListTasks returns tasks matching the optional filter.
func (c *Client) ListTasks(ctx context.Context, filter ListTasksFilter) (*protocol.ListTasksResponse, error) {
	q := queryValues(
		"workspace_id", filter.WorkspaceID,
		"workspace_path", filter.WorkspacePath,
		"status", string(filter.Status),
	)
	return requestJSON[protocol.ListTasksResponse](ctx, c, http.MethodGet, protocol.PathTasks, q, nil)
}

// CreateTask creates a new swarm task in a workspace.
func (c *Client) CreateTask(ctx context.Context, req protocol.CreateTaskRequest) (*protocol.CreateTaskResponse, error) {
	if req.ReuseTaskID != "" {
		if err := c.requireLeadOwnership(ctx); err != nil {
			return nil, err
		}
	}
	return requestJSON[protocol.CreateTaskResponse](ctx, c, http.MethodPost, protocol.PathTasks, nil, req)
}

// GetPolicyDefaults returns the effective default approval and merge settings
// for workspacePath resolved from repo -> global -> baseline.
func (c *Client) GetPolicyDefaults(ctx context.Context, workspacePath string) (*protocol.PolicyDefaultsResponse, error) {
	return requestJSON[protocol.PolicyDefaultsResponse](ctx, c, http.MethodGet, protocol.PathPolicyDefaults, queryValues("workspace_path", strings.TrimSpace(workspacePath)), nil)
}

// GetTask fetches the aggregated TaskSnapshot for a task.
func (c *Client) GetTask(ctx context.Context, taskID string) (*protocol.TaskSnapshot, error) {
	return requestResource[protocol.TaskSnapshot](ctx, c, taskResource, http.MethodGet, taskID, nil)
}

// RenameTask updates a task's display title.
func (c *Client) RenameTask(ctx context.Context, taskID, title string) (*protocol.Task, error) {
	return requestResource[protocol.Task](ctx, c, taskResource, http.MethodPatch, taskID, protocol.UpdateTaskRequest{Title: title})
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
	return requestJSON[protocol.TaskSnapshot](ctx, c, http.MethodPost, taskResource.path(taskID, "reopen"), nil, req)
}

// CompleteTask marks a task completed after lead final review.
func (c *Client) CompleteTask(ctx context.Context, taskID string, req protocol.CompleteTaskRequest) (*protocol.Task, error) {
	return requestResource[protocol.Task](ctx, c, taskResource, http.MethodPost, taskID, req, "complete")
}

// CancelTask cancels a task and optionally discards unmerged worktrees.
func (c *Client) CancelTask(ctx context.Context, taskID string, req protocol.CancelTaskRequest) (*protocol.Task, error) {
	return requestResource[protocol.Task](ctx, c, taskResource, http.MethodPost, taskID, req, "cancel")
}

// --- Workers ---

// SpawnWorker spawns a background worker on a task using an allowlisted profile.
func (c *Client) SpawnWorker(ctx context.Context, taskID string, req protocol.SpawnWorkerRequest) (*protocol.SpawnWorkerResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	// Older daemons ignore unrecognized JSON fields and would start the default model.
	if req.ForegroundModel != "" {
		if err := c.requireHealth(ctx, func(health protocol.HealthResponse) error {
			supported := health.ForegroundModelForAllDrivers
			if !supported && health.ForegroundModelSupported {
				// Daemons predating multi-driver inheritance accept the field but
				// only apply it to synthesized Codex workers.
				snapshot, err := c.GetTask(ctx, taskID)
				if err != nil {
					return err
				}
				supported = snapshot.Task.LeadAgent == protocol.AgentCodex || snapshot.Task.LeadAgent == "codex-acp"
			}
			if !supported {
				return protocol.NewError(protocol.ErrConflict, "the running swarxd cannot inherit the foreground model; restart it with the updated swarx after its active sessions finish")
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	return requestJSON[protocol.SpawnWorkerResponse](ctx, c, http.MethodPost, taskResource.path(taskID, "workers"), nil, req)
}

// StopWorker stops a running or waiting worker.
func (c *Client) StopWorker(ctx context.Context, taskID, workerID string, req protocol.StopWorkerRequest) (*protocol.WorkerActionResponse, error) {
	return c.workerAction(ctx, taskID, workerID, "stop", req)
}

// RetryWorker retries a failed, stopped, or quota-exhausted worker.
func (c *Client) RetryWorker(ctx context.Context, taskID, workerID string, req protocol.RetryWorkerRequest) (*protocol.WorkerActionResponse, error) {
	return c.workerAction(ctx, taskID, workerID, "retry", req)
}

// SwitchProfile switches a worker to a new profile while preserving task context.
func (c *Client) SwitchProfile(ctx context.Context, taskID, workerID string, req protocol.SwitchProfileRequest) (*protocol.WorkerActionResponse, error) {
	return c.workerAction(ctx, taskID, workerID, "switch-profile", req)
}

func (c *Client) workerAction(ctx context.Context, taskID, workerID, action string, req any) (*protocol.WorkerActionResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if err := requireID("worker_id", workerID); err != nil {
		return nil, err
	}
	return requestJSON[protocol.WorkerActionResponse](ctx, c, http.MethodPost, taskResource.path(taskID, "workers", workerID, action), nil, req)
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
	var seqs string
	if len(opts.Seqs) > 0 {
		parts := make([]string, len(opts.Seqs))
		for i, seq := range opts.Seqs {
			parts[i] = strconv.FormatInt(seq, 10)
		}
		seqs = strings.Join(parts, ",")
	}
	q := queryValues(
		"since_seq", posInt64(opts.SinceSeq),
		"limit", posInt64(int64(opts.Limit)),
		"member_id", opts.MemberID,
		"seqs", seqs,
	)
	return requestJSON[protocol.ListBoardResponse](ctx, c, http.MethodGet, taskResource.path(taskID, "board"), q, nil)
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
	return requestJSON[protocol.PostMessageResponse](ctx, c, http.MethodPost, taskResource.path(taskID, "board"), nil, req)
}

// Inbox fetches unread/actionable posts, pending permissions, and waiting merges
// for a member (defaults to "lead" when memberID is empty).
func (c *Client) Inbox(ctx context.Context, taskID, memberID string) (*protocol.InboxResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	return requestJSON[protocol.InboxResponse](ctx, c, http.MethodGet, taskResource.path(taskID, "inbox"), queryValues("member_id", memberID), nil)
}

// Reply answers a worker's clarification question and resumes the worker.
func (c *Client) Reply(ctx context.Context, taskID string, req protocol.ReplyRequest) (*protocol.PostMessageResponse, error) {
	return requestResource[protocol.PostMessageResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "reply")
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
	return requestJSON[protocol.SubmitVerifyResponse](ctx, c, http.MethodPost, taskResource.path(taskID, "submit-verify"), nil, req)
}

// IntegrationSnapshot records the workspace state the verifier is about to test.
func (c *Client) IntegrationSnapshot(ctx context.Context, taskID string, req protocol.IntegrationSnapshotRequest) (*protocol.PostMessageResponse, error) {
	return requestResource[protocol.PostMessageResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "integration-snapshot")
}

// ReportVerify records a verifier's pass/fail report against a submission or an integration snapshot.
func (c *Client) ReportVerify(ctx context.Context, taskID string, req protocol.ReportVerifyRequest) (*protocol.ReportVerifyResponse, error) {
	return requestResource[protocol.ReportVerifyResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "report-verify")
}

// AskLead raises a design/requirements clarification question from a worker.
func (c *Client) AskLead(ctx context.Context, taskID string, req protocol.AskLeadRequest) (*protocol.PostMessageResponse, error) {
	return requestResource[protocol.PostMessageResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "ask-lead")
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
	if err := c.doJSONWithContext(waitCtx, http.MethodPost, taskResource.path(taskID, "wait"), nil, req, &resp, c.autoStart); err != nil {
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
	return requestJSON[protocol.ListPermissionsResponse](ctx, c, http.MethodGet, taskResource.path(taskID, "permissions"), queryValues("pending_only", boolFlag(pendingOnly)), nil)
}

// ApprovePermission resolves a pending permission request.
func (c *Client) ApprovePermission(ctx context.Context, taskID, permID string, req protocol.ApprovePermissionRequest) (*protocol.ApprovePermissionResponse, error) {
	if err := requireID("task_id", taskID); err != nil {
		return nil, err
	}
	if err := requireID("permission_id", permID); err != nil {
		return nil, err
	}
	path := taskResource.path(taskID, "permissions", permID, "approve")
	return requestJSON[protocol.ApprovePermissionResponse](ctx, c, http.MethodPost, path, nil, req)
}

// SetApprovalMode dynamically toggles a task's lead_approval_mode.
func (c *Client) SetApprovalMode(ctx context.Context, taskID string, req protocol.SetApprovalModeRequest) (*protocol.SetApprovalModeResponse, error) {
	return requestResource[protocol.SetApprovalModeResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "approval-mode")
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
	return requestJSON[protocol.Task](ctx, c, http.MethodPost, taskResource.path(taskID, "merge-authorization"), nil, req)
}

// Merge merges a verified worktree branch into the main branch/workspace.
func (c *Client) Merge(ctx context.Context, taskID string, req protocol.MergeRequest) (*protocol.MergeResponse, error) {
	return requestResource[protocol.MergeResponse](ctx, c, taskResource, http.MethodPost, taskID, req, "merge")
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
	q := queryValues("worker_id", opts.WorkerID, "worker_name", opts.WorkerName)
	return requestJSON[protocol.DiffResponse](ctx, c, http.MethodGet, taskResource.path(taskID, "diff"), q, nil)
}

// --- Internal HTTP Helpers ---

func requestJSON[T any](ctx context.Context, c *Client, method, path string, query url.Values, reqBody any) (*T, error) {
	var resp T
	if err := c.doJSON(ctx, method, path, query, reqBody, &resp); err != nil {
		return nil, err
	}
	return &resp, nil
}

func (c *Client) doJSON(ctx context.Context, method, path string, query url.Values, reqBody, out any) error {
	return c.doJSONWithTimeout(ctx, method, path, query, reqBody, out, c.autoStart)
}

func (c *Client) doJSONWithTimeout(ctx context.Context, method, path string, query url.Values, reqBody, out any, allowAutoStart bool) error {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, c.requestTimeout)
		defer cancel()
	}
	return c.doJSONWithContext(ctx, method, path, query, reqBody, out, allowAutoStart)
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
	return withAutoStart(ctx, c, allowAutoStart, func() (*http.Response, error) {
		var bodyReader io.Reader
		if payload != nil {
			bodyReader = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, buildURL(path, query), bodyReader)
		if err != nil {
			return nil, protocol.WrapError(protocol.ErrInvalidArgument, "build daemon request", err)
		}
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		req.Header.Set("Accept", "application/json")
		c.applyAuthHeaders(req)
		return c.httpClient.Do(req)
	})
}

func withAutoStart[T any](ctx context.Context, c *Client, allowAutoStart bool, attempt func() (T, error)) (T, error) {
	res, err := attempt()
	if err != nil && allowAutoStart && isDaemonUnreachable(err) && ctx.Err() == nil {
		if startErr := c.EnsureDaemon(ctx); startErr != nil {
			var zero T
			return zero, startErr
		}
		res, err = attempt()
	}
	if err != nil {
		var zero T
		var pe *protocol.Error
		if errors.As(err, &pe) {
			return zero, err
		}
		return zero, classifyTransportError(ctx, err, c.socketPath)
	}
	return res, nil
}

func (c *Client) applyAuthHeaders(req *http.Request) {
	h := req.Header
	if c.workerToken == "" && c.workerID == "" {
		h.Set(protocol.HeaderLeadSource, c.leadSource)
	}
	if c.workerToken != "" {
		h.Set(HeaderWorkerToken, c.workerToken)
		h.Set("Authorization", "Bearer "+c.workerToken)
	}
	if c.workerID != "" {
		h.Set(HeaderWorkerID, c.workerID)
	}
}

func queryValues(kv ...string) url.Values {
	var q url.Values
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] == "" {
			continue
		}
		if q == nil {
			q = url.Values{}
		}
		q.Set(kv[i], kv[i+1])
	}
	return q
}

func boolFlag(b bool) string {
	if b {
		return "true"
	}
	return ""
}

func posInt64(v int64) string {
	if v > 0 {
		return strconv.FormatInt(v, 10)
	}
	return ""
}

func buildURL(path string, query url.Values) string {
	u := "http://" + defaultDaemonHost + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	return u
}

type resource struct {
	basePath string
	idName   string
}

var taskResource = resource{protocol.PathTasks, "task_id"}

func requestResource[T any](ctx context.Context, c *Client, res resource, method, id string, body any, parts ...string) (*T, error) {
	if err := requireID(res.idName, id); err != nil {
		return nil, err
	}
	return requestJSON[T](ctx, c, method, res.path(id, parts...), nil, body)
}

func (res resource) path(id string, parts ...string) string {
	segs := make([]string, 0, 2+len(parts))
	segs = append(segs, res.basePath, url.PathEscape(id))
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

func (c *Client) requireHealth(ctx context.Context, check func(protocol.HealthResponse) error) error {
	var health protocol.HealthResponse
	if err := c.doJSON(ctx, http.MethodGet, protocol.PathHealth, nil, nil, &health); err != nil {
		return err
	}
	return check(health)
}

// Older daemons ignore new fields. Check before asking them to reuse a task
// or launch a process whose safe start depends on comparing lead owners.
func (c *Client) requireLeadOwnership(ctx context.Context) error {
	return c.requireHealth(ctx, func(health protocol.HealthResponse) error {
		if !health.LeadOwnershipSupported {
			return protocol.NewError(protocol.ErrConflict, "running swarxd does not support strict task reuse or lead handoff; restart the updated daemon after active sessions finish")
		}
		return nil
	})
}

// Older daemons can silently treat a review verdict as a chat message or
// submit changes without linking the assignment. Check before writing.
func (c *Client) requireAssignmentWorkflow(ctx context.Context, review bool) error {
	return c.requireHealth(ctx, func(health protocol.HealthResponse) error {
		if !health.AssignmentWorkflowSupported {
			return protocol.NewError(protocol.ErrConflict, "running swarxd does not support structured assignments; restart the updated daemon after active sessions finish and retry")
		}
		if review && !health.ReviewCheckpointSupported {
			return protocol.NewError(protocol.ErrConflict, "running swarxd cannot bind reviews to a version before work starts; restart the updated daemon after active sessions finish and retry")
		}
		return nil
	})
}

// Takeover transfers the named task from the observed owner to this foreground caller.
func (c *Client) Takeover(ctx context.Context, taskID, from string) (*protocol.Task, error) {
	return requestResource[protocol.Task](ctx, c, taskResource, http.MethodPost, taskID, protocol.TakeoverRequest{ExpectedOwner: &from}, "takeover")
}
