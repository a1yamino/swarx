package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

// Mode selects which isolated tool surface the MCP server exposes.
type Mode string

const (
	// ModeLead exposes the foreground lead orchestration toolset (swarm_*).
	ModeLead Mode = "lead"
	// ModeWorker exposes ONLY the restricted background worker toolset (worker_*).
	ModeWorker Mode = "worker"
)

// Valid reports whether m is a recognized MCP server mode.
func (m Mode) Valid() bool {
	return m == ModeLead || m == ModeWorker
}

// Backend defines the swarxd operations required by the MCP server.
// *client.Client directly implements Backend.
type Backend interface {
	ListProfiles(ctx context.Context, req protocol.ListProfilesRequest) (*protocol.ListProfilesResponse, error)
	CreateTask(ctx context.Context, req protocol.CreateTaskRequest) (*protocol.CreateTaskResponse, error)
	GetTask(ctx context.Context, taskID string) (*protocol.TaskSnapshot, error)
	SpawnWorker(ctx context.Context, taskID string, req protocol.SpawnWorkerRequest) (*protocol.SpawnWorkerResponse, error)
	Wait(ctx context.Context, taskID string, req protocol.WaitRequest) (*protocol.WaitResponse, error)
	Inbox(ctx context.Context, taskID, memberID string) (*protocol.InboxResponse, error)
	PostMessage(ctx context.Context, taskID string, req protocol.PostMessageRequest) (*protocol.PostMessageResponse, error)
	Reply(ctx context.Context, taskID string, req protocol.ReplyRequest) (*protocol.PostMessageResponse, error)
	ApprovePermission(ctx context.Context, taskID, permID string, req protocol.ApprovePermissionRequest) (*protocol.ApprovePermissionResponse, error)
	Merge(ctx context.Context, taskID string, req protocol.MergeRequest) (*protocol.MergeResponse, error)
	StopWorker(ctx context.Context, taskID, workerID string, req protocol.StopWorkerRequest) (*protocol.WorkerActionResponse, error)
	RetryWorker(ctx context.Context, taskID, workerID string, req protocol.RetryWorkerRequest) (*protocol.WorkerActionResponse, error)
	SwitchProfile(ctx context.Context, taskID, workerID string, req protocol.SwitchProfileRequest) (*protocol.WorkerActionResponse, error)
	CompleteTask(ctx context.Context, taskID string, req protocol.CompleteTaskRequest) (*protocol.Task, error)
	ReopenTask(ctx context.Context, taskID string, req protocol.ReopenTaskRequest) (*protocol.TaskSnapshot, error)

	// Worker-scoped operations.
	SubmitVerify(ctx context.Context, taskID string, req protocol.SubmitVerifyRequest) (*protocol.SubmitVerifyResponse, error)
	IntegrationSnapshot(ctx context.Context, taskID string, req protocol.IntegrationSnapshotRequest) (*protocol.PostMessageResponse, error)
	ReportVerify(ctx context.Context, taskID string, req protocol.ReportVerifyRequest) (*protocol.ReportVerifyResponse, error)
	AskLead(ctx context.Context, taskID string, req protocol.AskLeadRequest) (*protocol.PostMessageResponse, error)
	ListBoard(ctx context.Context, taskID string, opts client.ListBoardOptions) (*protocol.ListBoardResponse, error)
	Diff(ctx context.Context, taskID string, opts client.DiffOptions) (*protocol.DiffResponse, error)
}

var _ Backend = (*client.Client)(nil)

// Config configures a Server instance.
type Config struct {
	Mode                 Mode
	TaskID               string
	WorkerID             string
	WorkerToken          string
	DefaultWorkspacePath string
	DefaultLeadAgent     string
	ServerName           string
	ServerVersion        string
	Stderr               io.Writer
}

type toolHandler func(ctx context.Context, args json.RawMessage) (any, error)

type registeredTool struct {
	spec    Tool
	handler toolHandler
}

// Server is a pure Go JSON-RPC 2.0 stdio MCP server.
type Server struct {
	backend Backend
	cfg     Config

	// Only tools permitted for cfg.Mode are registered here.
	toolList []Tool
	tools    map[string]registeredTool

	inflightMu sync.Mutex
	inflight   map[string]context.CancelFunc
}

// NewServer constructs an MCP Server bound strictly to either ModeLead or ModeWorker.
func NewServer(backend Backend, cfg Config) (*Server, error) {
	if backend == nil {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "mcp backend is required")
	}
	if cfg.Mode == "" {
		cfg.Mode = ModeLead
	}
	if !cfg.Mode.Valid() {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "invalid mcp mode %q (want lead or worker)", cfg.Mode)
	}
	if cfg.Mode == ModeWorker {
		if strings.TrimSpace(cfg.TaskID) == "" {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "worker mode requires task_id context")
		}
		if strings.TrimSpace(cfg.WorkerID) == "" {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "worker mode requires worker_id context")
		}
	}
	if cfg.ServerName == "" {
		if cfg.Mode == ModeWorker {
			cfg.ServerName = "swarx-worker"
		} else {
			cfg.ServerName = "swarx"
		}
	}
	if cfg.ServerVersion == "" {
		cfg.ServerVersion = "0.1.0"
	}

	s := &Server{
		backend:  backend,
		cfg:      cfg,
		tools:    make(map[string]registeredTool),
		inflight: make(map[string]context.CancelFunc),
	}

	switch cfg.Mode {
	case ModeLead:
		s.registerLeadTools()
	case ModeWorker:
		s.registerWorkerTools()
	}

	return s, nil
}

// Mode returns the server's active isolation mode.
func (s *Server) Mode() Mode {
	return s.cfg.Mode
}

// Tools returns a copy of the tools exposed in the server's active mode.
func (s *Server) Tools() []Tool {
	out := make([]Tool, len(s.toolList))
	copy(out, s.toolList)
	return out
}

func (s *Server) registerTool(spec Tool, handler toolHandler) {
	s.toolList = append(s.toolList, spec)
	s.tools[spec.Name] = registeredTool{spec: spec, handler: handler}
}

// Serve runs the newline-delimited JSON-RPC 2.0 loop over in/out until EOF or
// ctx cancellation. Outbound messages are strictly newline-delimited JSON;
// diagnostics are never written to out.
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	serveCtx, cancelServe := context.WithCancel(ctx)
	defer cancelServe()

	reader := bufio.NewReaderSize(in, 32*1024)
	var (
		writeMu sync.Mutex
		wg      sync.WaitGroup
	)

	writeResponse := func(resp Response) {
		b, err := json.Marshal(resp)
		if err != nil {
			s.logf("marshal mcp response: %v", err)
			return
		}
		b = append(b, '\n')
		writeMu.Lock()
		defer writeMu.Unlock()
		if _, err := out.Write(b); err != nil {
			s.logf("write mcp response: %v", err)
		}
	}

	// Read lines in a helper goroutine so ctx cancellation unblocks Serve cleanly.
	type readResult struct {
		line []byte
		err  error
	}
	lines := make(chan readResult, 1)
	go func() {
		defer close(lines)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				lines <- readResult{line: line}
			}
			if err != nil {
				if !errors.Is(err, io.EOF) {
					lines <- readResult{err: err}
				}
				return
			}
		}
	}()

	for {
		select {
		case <-serveCtx.Done():
			wg.Wait()
			return nil
		case res, ok := <-lines:
			if !ok {
				wg.Wait()
				return nil
			}
			if res.err != nil {
				wg.Wait()
				return res.err
			}

			trimmed := bytes.TrimSpace(res.line)
			if len(trimmed) == 0 {
				continue
			}

			var req Request
			if err := json.Unmarshal(trimmed, &req); err != nil {
				writeResponse(errorResponse(json.RawMessage("null"), CodeParseError, "parse error: "+err.Error(), nil))
				continue
			}

			if req.Method == "notifications/cancelled" {
				s.handleCancelled(req.Params)
				continue
			}

			if req.IsNotification() {
				// Notifications never produce JSON-RPC responses.
				_, _ = s.dispatch(serveCtx, req)
				continue
			}

			reqIDKey := canonicalID(req.ID)
			reqCtx, reqCancel := context.WithCancel(serveCtx)
			s.trackInflight(reqIDKey, reqCancel)

			wg.Add(1)
			go func(r Request, idKey string, rCtx context.Context, rCancel context.CancelFunc) {
				defer wg.Done()
				defer rCancel()
				defer s.untrackInflight(idKey)

				resp, hasResp := s.dispatch(rCtx, r)
				if hasResp {
					writeResponse(resp)
				}
			}(req, reqIDKey, reqCtx, reqCancel)
		}
	}
}

// HandleMessage processes a single raw JSON-RPC message and returns the encoded
// response bytes and whether a response should be emitted (false for notifications).
func (s *Server) HandleMessage(ctx context.Context, raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil, false
	}
	var req Request
	if err := json.Unmarshal(trimmed, &req); err != nil {
		b, _ := json.Marshal(errorResponse(json.RawMessage("null"), CodeParseError, "parse error: "+err.Error(), nil))
		return b, true
	}
	resp, ok := s.dispatch(ctx, req)
	if !ok {
		return nil, false
	}
	b, _ := json.Marshal(resp)
	return b, true
}

func (s *Server) dispatch(ctx context.Context, req Request) (Response, bool) {
	if req.JSONRPC != "" && req.JSONRPC != JSONRPCVersion {
		if req.IsNotification() {
			return Response{}, false
		}
		return errorResponse(req.ID, CodeInvalidRequest, fmt.Sprintf("unsupported jsonrpc version %q", req.JSONRPC), nil), true
	}
	if req.Method == "" {
		if req.IsNotification() {
			return Response{}, false
		}
		return errorResponse(req.ID, CodeInvalidRequest, "missing method", nil), true
	}

	switch req.Method {
	case "initialize":
		var params InitializeParams
		if len(bytes.TrimSpace(req.Params)) > 0 {
			if err := json.Unmarshal(req.Params, &params); err != nil {
				return errorResponse(req.ID, CodeInvalidParams, "invalid initialize params: "+err.Error(), nil), true
			}
		}
		res := InitializeResult{
			ProtocolVersion: supportedProtocolVersion(params.ProtocolVersion),
			Capabilities: ServerCapabilities{
				Tools: &ToolsCapability{ListChanged: false},
			},
			ServerInfo: Implementation{
				Name:    s.cfg.ServerName,
				Version: s.cfg.ServerVersion,
			},
		}
		return okResponse(req.ID, res), true

	case "notifications/initialized", "initialized":
		if req.IsNotification() {
			return Response{}, false
		}
		return okResponse(req.ID, map[string]any{}), true

	case "notifications/cancelled":
		s.handleCancelled(req.Params)
		return Response{}, false

	case "ping":
		if req.IsNotification() {
			return Response{}, false
		}
		return okResponse(req.ID, map[string]any{}), true

	case "tools/list":
		if req.IsNotification() {
			return Response{}, false
		}
		return okResponse(req.ID, ToolsListResult{Tools: s.Tools()}), true

	case "tools/call":
		if req.IsNotification() {
			return Response{}, false
		}
		return s.handleToolCall(ctx, req.ID, req.Params), true

	default:
		if req.IsNotification() || strings.HasPrefix(req.Method, "notifications/") {
			return Response{}, false
		}
		return errorResponse(req.ID, CodeMethodNotFound, fmt.Sprintf("method not found: %s", req.Method), nil), true
	}
}

func (s *Server) handleToolCall(ctx context.Context, id json.RawMessage, rawParams json.RawMessage) Response {
	var params CallToolParams
	if err := json.Unmarshal(rawParams, &params); err != nil {
		return errorResponse(id, CodeInvalidParams, "invalid tools/call params: "+err.Error(), nil)
	}
	name := strings.TrimSpace(params.Name)
	if name == "" {
		return errorResponse(id, CodeInvalidParams, "tools/call requires non-empty tool name", nil)
	}

	// HARD PRIVILEGE ISOLATION AT DISPATCHER LEVEL:
	// Worker mode strictly rejects any swarm_* tool call before handler lookup
	// or backend invocation. Likewise, lead mode rejects worker_* calls.
	lowerName := strings.ToLower(name)
	if s.cfg.Mode == ModeWorker && strings.HasPrefix(lowerName, "swarm_") {
		return errorResponse(
			id,
			CodeForbidden,
			fmt.Sprintf("forbidden: privileged tool %q is not permitted in worker mode", name),
			map[string]any{"code": protocol.ErrForbidden, "mode": ModeWorker, "tool": name},
		)
	}
	if s.cfg.Mode == ModeLead && strings.HasPrefix(lowerName, "worker_") {
		return errorResponse(
			id,
			CodeForbidden,
			fmt.Sprintf("forbidden: worker tool %q is not permitted in lead mode", name),
			map[string]any{"code": protocol.ErrForbidden, "mode": ModeLead, "tool": name},
		)
	}

	tool, ok := s.tools[name]
	if !ok {
		return errorResponse(id, CodeMethodNotFound, fmt.Sprintf("unknown tool %q in %s mode", name, s.cfg.Mode), nil)
	}

	args := params.Arguments
	if len(bytes.TrimSpace(args)) == 0 {
		args = json.RawMessage("{}")
	}

	// Additional worker-mode identity anti-spoofing guard at the dispatcher level:
	// reject any attempt to supply a conflicting task_id or worker_id.
	if s.cfg.Mode == ModeWorker {
		if errResp, rejected := s.checkWorkerIdentitySpoof(id, name, args); rejected {
			return errResp
		}
	}

	result, err := tool.handler(ctx, args)
	if err != nil {
		var forb *forbiddenError
		if errors.As(err, &forb) {
			return errorResponse(id, CodeForbidden, forb.Error(), map[string]any{
				"code": protocol.ErrForbidden,
				"mode": s.cfg.Mode,
				"tool": name,
			})
		}
		return okResponse(id, toolErrorResult(err))
	}

	return okResponse(id, toolJSONResult(result))
}

type forbiddenError struct {
	msg string
}

func (e *forbiddenError) Error() string { return e.msg }

func (s *Server) checkWorkerIdentitySpoof(id json.RawMessage, toolName string, args json.RawMessage) (Response, bool) {
	var probe struct {
		TaskID     string `json:"task_id"`
		WorkerID   string `json:"worker_id"`
		AuthorID   string `json:"author_id"`
		VerifierID string `json:"verifier_id"`
	}
	if err := json.Unmarshal(args, &probe); err != nil {
		return Response{}, false // let tool handler return validation error
	}
	if probe.TaskID != "" && probe.TaskID != s.cfg.TaskID {
		return errorResponse(
			id,
			CodeForbidden,
			fmt.Sprintf("forbidden: worker is bound to task %q, cannot access task %q", s.cfg.TaskID, probe.TaskID),
			map[string]any{"code": protocol.ErrForbidden, "mode": ModeWorker, "tool": toolName},
		), true
	}
	for field, val := range map[string]string{
		"worker_id":   probe.WorkerID,
		"author_id":   probe.AuthorID,
		"verifier_id": probe.VerifierID,
	} {
		if val != "" && val != s.cfg.WorkerID {
			return errorResponse(
				id,
				CodeForbidden,
				fmt.Sprintf("forbidden: worker is bound to %q, cannot spoof %s=%q", s.cfg.WorkerID, field, val),
				map[string]any{"code": protocol.ErrForbidden, "mode": ModeWorker, "tool": toolName},
			), true
		}
	}
	return Response{}, false
}

func (s *Server) handleCancelled(raw json.RawMessage) {
	var p CancelledParams
	if err := json.Unmarshal(raw, &p); err != nil || len(bytes.TrimSpace(p.RequestID)) == 0 {
		return
	}
	key := canonicalID(p.RequestID)
	s.inflightMu.Lock()
	cancel := s.inflight[key]
	s.inflightMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (s *Server) trackInflight(idKey string, cancel context.CancelFunc) {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	s.inflight[idKey] = cancel
}

func (s *Server) untrackInflight(idKey string) {
	s.inflightMu.Lock()
	defer s.inflightMu.Unlock()
	delete(s.inflight, idKey)
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Stderr != nil {
		_, _ = fmt.Fprintf(s.cfg.Stderr, "[swarx-mcp] "+format+"\n", args...)
	}
}

func canonicalID(id json.RawMessage) string {
	return string(bytes.TrimSpace(id))
}

func okResponse(id json.RawMessage, result any) Response {
	return Response{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Result:  result,
	}
}

func errorResponse(id json.RawMessage, code int, msg string, data any) Response {
	if len(bytes.TrimSpace(id)) == 0 {
		id = json.RawMessage("null")
	}
	return Response{
		JSONRPC: JSONRPCVersion,
		ID:      id,
		Error: &RPCError{
			Code:    code,
			Message: msg,
			Data:    data,
		},
	}
}

func toolJSONResult(v any) CallToolResult {
	b, err := json.Marshal(v)
	if err != nil {
		return toolErrorResult(protocol.WrapError(protocol.ErrInternal, "encode tool result", err))
	}
	return CallToolResult{
		Content: []TextContent{{Type: "text", Text: string(b)}},
	}
}

func toolErrorResult(err error) CallToolResult {
	var pe *protocol.Error
	if !errors.As(err, &pe) {
		pe = protocol.NewError(protocol.CodeOf(err), err.Error())
	}
	payload := protocol.ErrorEnvelope{Error: pe}
	b, _ := json.Marshal(payload)
	return CallToolResult{
		Content: []TextContent{{Type: "text", Text: string(b)}},
		IsError: true,
	}
}

func decodeArgs(raw json.RawMessage, dst any) error {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	if err := json.Unmarshal(raw, dst); err != nil {
		return protocol.WrapError(protocol.ErrInvalidArgument, "invalid tool arguments", err)
	}
	return nil
}
