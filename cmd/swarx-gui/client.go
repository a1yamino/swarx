package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/egoist/mygo/plugins/terminal"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
)

const daemonBaseURL = "http://swarxd"

// DefaultSocketPath resolves the swarxd Unix domain socket path, honoring
// SWARX_SOCKET first and falling back to
// ~/.local/state/swarx/swarxd.sock.
func DefaultSocketPath() string {
	if env := strings.TrimSpace(os.Getenv("SWARX_SOCKET")); env != "" {
		return env
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "swarxd.sock")
	}
	return filepath.Join(home, ".local", "state", "swarx", "swarxd.sock")
}

// DaemonClient communicates with swarxd over its Unix domain socket using
// internal/protocol REST endpoints, SSE streams, and upgraded PTY streams.
type DaemonClient struct {
	socketPath string
	httpClient *http.Client
	sseClient  *http.Client
}

// NewDaemonClient constructs a Unix socket client targeting socketPath.
func NewDaemonClient(socketPath string) *DaemonClient {
	if strings.TrimSpace(socketPath) == "" {
		socketPath = DefaultSocketPath()
	}
	dialCtx := func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socketPath)
	}
	return &DaemonClient{
		socketPath: socketPath,
		httpClient: &http.Client{
			Timeout: 15 * time.Second,
			Transport: &http.Transport{
				DialContext: dialCtx,
			},
		},
		sseClient: &http.Client{
			Transport: &http.Transport{
				DialContext: dialCtx,
			},
		},
	}
}

func (c *DaemonClient) SocketPath() string { return c.socketPath }

func (c *DaemonClient) dialUnix(ctx context.Context) (net.Conn, error) {
	var d net.Dialer
	return d.DialContext(ctx, "unix", c.socketPath)
}

func (c *DaemonClient) doJSON(ctx context.Context, method, path string, reqBody, out any) error {
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, daemonBaseURL+path, body)
	if err != nil {
		return err
	}
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return protocol.WrapError(protocol.ErrDaemonUnavailable, "failed to reach swarxd", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var env protocol.ErrorEnvelope
		if json.Unmarshal(raw, &env) == nil && env.Error != nil {
			return env.Error
		}
		return protocol.Errorf(protocol.ErrInternal, "%s %s returned HTTP %d: %s", method, path, resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("decode %s %s: %w", method, path, err)
		}
	}
	return nil
}

func (c *DaemonClient) Health(ctx context.Context) (protocol.HealthResponse, error) {
	var resp protocol.HealthResponse
	err := c.doJSON(ctx, http.MethodGet, protocol.PathHealth, nil, &resp)
	return resp, err
}

func (c *DaemonClient) ListTasks(ctx context.Context) ([]protocol.Task, error) {
	var resp protocol.ListTasksResponse
	err := c.doJSON(ctx, http.MethodGet, protocol.PathTasks, nil, &resp)
	return resp.Tasks, err
}

func (c *DaemonClient) CreateTask(ctx context.Context, req protocol.CreateTaskRequest) (protocol.CreateTaskResponse, error) {
	var resp protocol.CreateTaskResponse
	err := c.doJSON(ctx, http.MethodPost, protocol.PathTasks, req, &resp)
	return resp, err
}

func (c *DaemonClient) SpawnWorker(ctx context.Context, taskID string, req protocol.SpawnWorkerRequest) (protocol.SpawnWorkerResponse, error) {
	var resp protocol.SpawnWorkerResponse
	path := fmt.Sprintf("%s/%s/workers", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodPost, path, req, &resp)
	return resp, err
}

func (c *DaemonClient) GetTaskSnapshot(ctx context.Context, taskID string) (protocol.TaskSnapshot, error) {
	var resp protocol.TaskSnapshot
	path := fmt.Sprintf("%s/%s", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
	return resp, err
}

func (c *DaemonClient) RenameTask(ctx context.Context, taskID, title string) (protocol.Task, error) {
	var resp protocol.Task
	path := fmt.Sprintf("%s/%s", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodPatch, path, protocol.UpdateTaskRequest{Title: title}, &resp)
	return resp, err
}

func (c *DaemonClient) ListBoard(ctx context.Context, taskID string, sinceSeq int64) (protocol.ListBoardResponse, error) {
	var resp protocol.ListBoardResponse
	path := fmt.Sprintf("%s/%s/board", protocol.PathTasks, url.PathEscape(taskID))
	if sinceSeq > 0 {
		path += "?since_seq=" + strconv.FormatInt(sinceSeq, 10)
	}
	err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
	return resp, err
}

func (c *DaemonClient) GetInbox(ctx context.Context, taskID, memberID string) (protocol.InboxResponse, error) {
	var resp protocol.InboxResponse
	path := fmt.Sprintf("%s/%s/inbox", protocol.PathTasks, url.PathEscape(taskID))
	if memberID != "" {
		path += "?member_id=" + url.QueryEscape(memberID)
	}
	err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
	return resp, err
}

func (c *DaemonClient) GetDiff(ctx context.Context, taskID string) (protocol.DiffResponse, error) {
	var resp protocol.DiffResponse
	path := fmt.Sprintf("%s/%s/diff", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
	return resp, err
}

func (c *DaemonClient) ListProfiles(ctx context.Context, req protocol.ListProfilesRequest) (protocol.ListProfilesResponse, error) {
	var resp protocol.ListProfilesResponse
	q := url.Values{}
	if req.WorkspacePath != "" {
		q.Set("workspace_path", req.WorkspacePath)
	}
	if req.TaskID != "" {
		q.Set("task_id", req.TaskID)
	}
	if req.LeadAgent != "" {
		q.Set("lead_agent", req.LeadAgent)
	}
	if req.IncludeDetect {
		q.Set("include_detect", "true")
	}
	path := protocol.PathProfiles
	if enc := q.Encode(); enc != "" {
		path += "?" + enc
	}
	err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
	return resp, err
}

func (c *DaemonClient) StopWorker(ctx context.Context, taskID, workerID, reason string) (protocol.WorkerActionResponse, error) {
	var resp protocol.WorkerActionResponse
	path := fmt.Sprintf("%s/%s/workers/%s/stop", protocol.PathTasks, url.PathEscape(taskID), url.PathEscape(workerID))
	err := c.doJSON(ctx, http.MethodPost, path, protocol.StopWorkerRequest{Reason: reason}, &resp)
	return resp, err
}

func (c *DaemonClient) RetryWorker(ctx context.Context, taskID, workerID, prompt string) (protocol.WorkerActionResponse, error) {
	var resp protocol.WorkerActionResponse
	path := fmt.Sprintf("%s/%s/workers/%s/retry", protocol.PathTasks, url.PathEscape(taskID), url.PathEscape(workerID))
	err := c.doJSON(ctx, http.MethodPost, path, protocol.RetryWorkerRequest{Prompt: prompt}, &resp)
	return resp, err
}

func (c *DaemonClient) SwitchProfile(ctx context.Context, taskID, workerID, profileID, reason string) (protocol.WorkerActionResponse, error) {
	var resp protocol.WorkerActionResponse
	path := fmt.Sprintf("%s/%s/workers/%s/switch-profile", protocol.PathTasks, url.PathEscape(taskID), url.PathEscape(workerID))
	err := c.doJSON(ctx, http.MethodPost, path, protocol.SwitchProfileRequest{
		ProfileID: profileID,
		Reason:    reason,
	}, &resp)
	return resp, err
}

func (c *DaemonClient) ApprovePermission(ctx context.Context, taskID, permID string, req protocol.ApprovePermissionRequest) (protocol.ApprovePermissionResponse, error) {
	var resp protocol.ApprovePermissionResponse
	path := fmt.Sprintf("%s/%s/permissions/%s/approve", protocol.PathTasks, url.PathEscape(taskID), url.PathEscape(permID))
	err := c.doJSON(ctx, http.MethodPost, path, req, &resp)
	return resp, err
}

func (c *DaemonClient) SetApprovalMode(ctx context.Context, taskID string, req protocol.SetApprovalModeRequest) (protocol.SetApprovalModeResponse, error) {
	var resp protocol.SetApprovalModeResponse
	path := fmt.Sprintf("%s/%s/approval-mode", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodPost, path, req, &resp)
	return resp, err
}

func (c *DaemonClient) ReplyClarification(ctx context.Context, taskID string, req protocol.ReplyRequest) (protocol.PostMessageResponse, error) {
	var resp protocol.PostMessageResponse
	path := fmt.Sprintf("%s/%s/reply", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodPost, path, req, &resp)
	return resp, err
}

func (c *DaemonClient) PostMessage(ctx context.Context, taskID string, req protocol.PostMessageRequest) (protocol.PostMessageResponse, error) {
	var resp protocol.PostMessageResponse
	path := fmt.Sprintf("%s/%s/board", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodPost, path, req, &resp)
	return resp, err
}

func (c *DaemonClient) CompleteTask(ctx context.Context, taskID string, req protocol.CompleteTaskRequest) (protocol.Task, error) {
	var task protocol.Task
	path := fmt.Sprintf("%s/%s/complete", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodPost, path, req, &task)
	return task, err
}

func (c *DaemonClient) CancelTask(ctx context.Context, taskID string, req protocol.CancelTaskRequest) (protocol.Task, error) {
	var task protocol.Task
	path := fmt.Sprintf("%s/%s/cancel", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodPost, path, req, &task)
	return task, err
}

func (c *DaemonClient) MergeWorker(ctx context.Context, taskID string, req protocol.MergeRequest) (protocol.MergeResponse, error) {
	var resp protocol.MergeResponse
	path := fmt.Sprintf("%s/%s/merge", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodPost, path, req, &resp)
	return resp, err
}

func (c *DaemonClient) SetLeadMergeAuthorization(ctx context.Context, taskID string, allow bool) (protocol.Task, error) {
	var task protocol.Task
	path := fmt.Sprintf("%s/%s/merge-authorization", protocol.PathTasks, url.PathEscape(taskID))
	err := c.doJSON(ctx, http.MethodPost, path, map[string]bool{"allow_lead_merge": allow}, &task)
	return task, err
}

func (c *DaemonClient) GetWorkerDiff(ctx context.Context, taskID, workerID, workerName string) (protocol.DiffResponse, error) {
	var resp protocol.DiffResponse
	q := url.Values{}
	if workerID != "" {
		q.Set("worker_id", workerID)
	} else if workerName != "" {
		q.Set("worker_name", workerName)
	} else {
		return resp, protocol.NewError(protocol.ErrInvalidArgument, "diff worker is required")
	}
	path := fmt.Sprintf("%s/%s/diff?%s", protocol.PathTasks, url.PathEscape(taskID), q.Encode())
	err := c.doJSON(ctx, http.MethodGet, path, nil, &resp)
	return resp, err
}

func (c *DaemonClient) ListPTYSessions(ctx context.Context) ([]protocol.PTYSession, error) {
	var resp protocol.ListPTYResponse
	err := c.doJSON(ctx, http.MethodGet, protocol.PathPTYSessions, nil, &resp)
	return resp.Sessions, err
}

func (c *DaemonClient) CreatePTYSession(ctx context.Context, req protocol.CreatePTYRequest) (protocol.PTYSession, error) {
	var resp protocol.CreatePTYResponse
	err := c.doJSON(ctx, http.MethodPost, protocol.PathPTYSessions, req, &resp)
	return resp.Session, err
}

func (c *DaemonClient) SyncPTYTheme(ctx context.Context, sessionID string, theme *terminal.Theme) error {
	payload := ptyhost.ThemePayloadFrom(theme)
	if payload == nil {
		return nil
	}
	path := fmt.Sprintf("%s/%s/theme", protocol.PathPTYSessions, url.PathEscape(sessionID))
	err := c.doJSON(ctx, http.MethodPost, path, payload, nil)
	if protocol.IsCode(err, protocol.ErrNotFound) {
		return nil
	}
	return err
}

func (c *DaemonClient) AttachPTY(ctx context.Context, sessionID string) (*ptyhost.FrameConn, error) {
	return ptyhost.DialAttach(ctx, c.dialUnix, sessionID, ptyhost.AttachModeMirror)
}

// SubscribeEvents streams protocol.StreamEvent messages from GET /v1/events
// until ctx is cancelled or the server closes the connection.
func (c *DaemonClient) SubscribeEvents(ctx context.Context, taskID string, onEvent func(protocol.StreamEvent)) error {
	path := protocol.PathEvents
	if taskID != "" {
		path += "?task_id=" + url.QueryEscape(taskID)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, daemonBaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "text/event-stream")

	resp, err := c.sseClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 400 {
		return protocol.Errorf(protocol.ErrInternal, "SSE %s returned HTTP %d", path, resp.StatusCode)
	}

	br := bufio.NewReader(resp.Body)
	var dataLines []string
	flush := func() {
		if len(dataLines) == 0 {
			return
		}
		payload := strings.Join(dataLines, "\n")
		dataLines = dataLines[:0]
		var ev protocol.StreamEvent
		if err := json.Unmarshal([]byte(payload), &ev); err == nil && onEvent != nil {
			onEvent(ev)
		}
	}

	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			switch {
			case trimmed == "":
				flush()
			case strings.HasPrefix(trimmed, ":"):
				// SSE comment / heartbeat.
			case strings.HasPrefix(trimmed, "data:"):
				dataLines = append(dataLines, strings.TrimSpace(strings.TrimPrefix(trimmed, "data:")))
			}
		}
		if err != nil {
			flush()
			if ctx.Err() != nil || err == io.EOF {
				return ctx.Err()
			}
			return err
		}
	}
}
