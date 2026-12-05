// Package fakeacp provides a programmable, deterministic Fake ACP Server
// built on github.com/coder/acp-go-sdk@v0.20.0.
package fakeacp

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/coder/acp-go-sdk"
)

// Dialect selects which real ACP server's wire conventions the fake mimics.
type Dialect string

const (
	DialectAntigravity Dialect = "antigravity"
	DialectCodex       Dialect = "codex"
	DialectNoThinking  Dialect = "no_thinking"
)

// Scenario selects a built-in deterministic behavior for Prompt turns.
type Scenario string

const (
	ScenarioNormalFix       Scenario = "normal_fix"
	ScenarioPermissionBlock Scenario = "permission_block"
	ScenarioQuotaExhausted  Scenario = "quota_exhausted"
)

// Config controls a Fake ACP Server's dialect, scenario, and failure injection.
type Config struct {
	Dialect               Dialect  `json:"dialect,omitempty"`
	Scenario              Scenario `json:"scenario,omitempty"`
	DisableLoadSession    bool     `json:"disable_load_session,omitempty"`
	InitialMode           string   `json:"initial_mode,omitempty"`
	IgnoreModelChanges    bool     `json:"ignore_model_changes,omitempty"`
	StateFile             string   `json:"state_file,omitempty"`
	QuotaTurn             int      `json:"quota_turn,omitempty"`
	PermissionToolName    string   `json:"permission_tool_name,omitempty"`
	PermissionCommand     string   `json:"permission_command,omitempty"`
	PermissionCommandArgs []string `json:"permission_command_args,omitempty"`

	OnTurn func(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) `json:"-"`
}

// TurnContext gives custom OnTurn handlers access to active session state
// and outbound ACP notifications / RequestPermission calls.
type TurnContext struct {
	SessionID  sdk.SessionId
	Cwd        string
	Turn       int
	PromptText string
	History    []string
	Config     map[string]string
	Conn       *sdk.AgentSideConnection
	Server     *Server
}

func (tc *TurnContext) SendMessage(ctx context.Context, text string) {
	tc.Server.sendUpdate(ctx, tc.SessionID, sdk.UpdateAgentMessageText(text))
}

func (tc *TurnContext) SendThought(ctx context.Context, text string) {
	tc.Server.sendUpdate(ctx, tc.SessionID, sdk.UpdateAgentThoughtText(text))
}

func (tc *TurnContext) SendToolCall(ctx context.Context, id, name string, kind sdk.ToolKind, title string, rawInput any) {
	raw, _ := json.Marshal(rawInput)
	tc.Server.sendToolStart(ctx, tc.SessionID, sdk.ToolCallId(id), name, kind, title, raw)
}

func (tc *TurnContext) RequestPermission(ctx context.Context, id, name string, kind sdk.ToolKind, title string, rawInput any) (sdk.RequestPermissionResponse, error) {
	raw, _ := json.Marshal(rawInput)
	return tc.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
		SessionId: tc.SessionID,
		ToolCall: sdk.ToolCallUpdate{
			ToolCallId: sdk.ToolCallId(id),
			Name:       sdk.PatchSet(name),
			Kind:       sdk.PatchSet(kind),
			Title:      sdk.PatchSet(title),
			RawInput:   sdk.PatchSet(json.RawMessage(raw)),
		},
		Options: defaultPermissionOptions(),
	})
}

// SessionRecord captures durable session state for cross-process session/load.
type SessionRecord struct {
	ID                 string            `json:"id"`
	Cwd                string            `json:"cwd"`
	TurnCount          int               `json:"turn_count"`
	History            []string          `json:"history,omitempty"`
	Config             map[string]string `json:"config,omitempty"`
	Mode               string            `json:"mode,omitempty"`
	MCPServerNames     []string          `json:"mcp_server_names,omitempty"`
	PermissionOutcomes []string          `json:"permission_outcomes,omitempty"`
}

// SessionStore persists fake ACP sessions in memory and optionally to a JSON StateFile.
type SessionStore struct {
	mu        sync.Mutex
	stateFile string
	sessions  map[string]*SessionRecord
	nextSeq   uint64
}

func NewSessionStore(stateFile string) *SessionStore {
	st := &SessionStore{
		stateFile: strings.TrimSpace(stateFile),
		sessions:  make(map[string]*SessionRecord),
	}
	st.loadFromDiskLocked()
	return st
}

func (st *SessionStore) create(cwd string, defaults map[string]string, mcpNames []string) *SessionRecord {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadFromDiskLocked()
	st.nextSeq++
	id := fmt.Sprintf("fake-sess-%d-%d", time.Now().UnixNano(), st.nextSeq)
	rec := &SessionRecord{
		ID:             id,
		Cwd:            cwd,
		Config:         maps.Clone(defaults),
		Mode:           "default",
		MCPServerNames: slices.Clone(mcpNames),
	}
	st.sessions[id] = rec
	st.saveToDiskLocked()
	return cloneRecord(rec)
}

func (st *SessionStore) get(id string) (*SessionRecord, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadFromDiskLocked()
	rec, ok := st.sessions[id]
	if !ok {
		return nil, false
	}
	return cloneRecord(rec), true
}

func (st *SessionStore) update(id string, fn func(*SessionRecord)) (*SessionRecord, bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadFromDiskLocked()
	rec, ok := st.sessions[id]
	if !ok {
		return nil, false
	}
	fn(rec)
	st.saveToDiskLocked()
	return cloneRecord(rec), true
}

func (st *SessionStore) snapshot() map[string]SessionRecord {
	st.mu.Lock()
	defer st.mu.Unlock()
	st.loadFromDiskLocked()
	out := make(map[string]SessionRecord, len(st.sessions))
	for k, v := range st.sessions {
		out[k] = *cloneRecord(v)
	}
	return out
}

func (st *SessionStore) loadFromDiskLocked() {
	if st.stateFile == "" {
		return
	}
	data, err := os.ReadFile(st.stateFile)
	if err != nil {
		return
	}
	var loaded map[string]*SessionRecord
	if json.Unmarshal(data, &loaded) == nil && loaded != nil {
		st.sessions = loaded
	}
}

func (st *SessionStore) saveToDiskLocked() {
	if st.stateFile == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(st.stateFile), 0o755)
	if data, err := json.MarshalIndent(st.sessions, "", "  "); err == nil {
		tmp := st.stateFile + ".tmp"
		if os.WriteFile(tmp, data, 0o644) == nil {
			_ = os.Rename(tmp, st.stateFile)
		}
	}
}

func cloneRecord(r *SessionRecord) *SessionRecord {
	if r == nil {
		return nil
	}
	cp := *r
	cp.History = slices.Clone(r.History)
	cp.MCPServerNames = slices.Clone(r.MCPServerNames)
	cp.PermissionOutcomes = slices.Clone(r.PermissionOutcomes)
	cp.Config = maps.Clone(r.Config)
	return &cp
}

// Server implements sdk.Agent and sdk.AgentLoader for deterministic tests.
type Server struct {
	cfg   Config
	store *SessionStore

	connMu sync.RWMutex
	conn   *sdk.AgentSideConnection

	cancelMu     sync.Mutex
	activeCancel map[sdk.SessionId]context.CancelFunc

	toolSeq atomic.Uint64
}

func NewServer(cfg Config) *Server {
	return NewServerWithStore(cfg, NewSessionStore(cfg.StateFile))
}

func NewServerWithStore(cfg Config, store *SessionStore) *Server {
	cfg.Dialect = cmp.Or(cfg.Dialect, DialectAntigravity)
	cfg.Scenario = cmp.Or(cfg.Scenario, ScenarioNormalFix)
	if store == nil {
		store = NewSessionStore(cfg.StateFile)
	}
	return &Server{
		cfg:          cfg,
		store:        store,
		activeCancel: make(map[sdk.SessionId]context.CancelFunc),
	}
}

func (s *Server) SetConnection(conn *sdk.AgentSideConnection) {
	s.connMu.Lock()
	s.conn = conn
	s.connMu.Unlock()
}

func (s *Server) connection() *sdk.AgentSideConnection {
	s.connMu.RLock()
	defer s.connMu.RUnlock()
	return s.conn
}

func (s *Server) Snapshot() map[string]SessionRecord { return s.store.snapshot() }

// PipeTransport implements internal/acp.Transport backed by in-process io.Pipes.
type PipeTransport struct {
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	agentIn   io.ReadCloser
	agentOut  io.WriteCloser
	conn      *sdk.AgentSideConnection
	closeOnce sync.Once
}

func NewPipeTransport(srv *Server) *PipeTransport {
	agentIn, clientToAgent := io.Pipe()
	clientFromAgent, agentOut := io.Pipe()
	conn := sdk.NewAgentSideConnection(srv, agentOut, agentIn)
	srv.SetConnection(conn)
	return &PipeTransport{
		stdin: clientToAgent, stdout: clientFromAgent,
		agentIn: agentIn, agentOut: agentOut, conn: conn,
	}
}

func (p *PipeTransport) Stdin() io.WriteCloser { return p.stdin }
func (p *PipeTransport) Stdout() io.ReadCloser { return p.stdout }
func (p *PipeTransport) Stderr() string        { return "" }

func (p *PipeTransport) Close() error {
	p.closeOnce.Do(func() {
		_ = p.stdin.Close()
		_ = p.agentOut.Close()
		_ = p.agentIn.Close()
		_ = p.stdout.Close()
	})
	return nil
}

func ServeStdio(ctx context.Context, r io.Reader, w io.Writer, cfg Config) error {
	srv := NewServer(cfg)
	conn := sdk.NewAgentSideConnection(srv, w, r)
	srv.SetConnection(conn)
	select {
	case <-conn.Done():
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// --- sdk.Agent & sdk.AgentLoader implementation ---

func (s *Server) Initialize(_ context.Context, _ sdk.InitializeRequest) (sdk.InitializeResponse, error) {
	caps := sdk.AgentCapabilities{LoadSession: !s.cfg.DisableLoadSession}
	if !s.cfg.DisableLoadSession {
		caps.SessionCapabilities.Resume = &sdk.SessionResumeCapabilities{}
	}
	return sdk.InitializeResponse{
		ProtocolVersion:   sdk.ProtocolVersionNumber,
		AgentCapabilities: caps,
		AgentInfo:         &sdk.Implementation{Name: "fakeacp-" + string(s.cfg.Dialect), Version: "1.0.0"},
		AuthMethods:       []sdk.AuthMethod{},
	}, nil
}

func (s *Server) Authenticate(_ context.Context, _ sdk.AuthenticateRequest) (sdk.AuthenticateResponse, error) {
	return sdk.AuthenticateResponse{}, nil
}

func (s *Server) Logout(_ context.Context, _ sdk.LogoutRequest) (sdk.LogoutResponse, error) {
	return sdk.LogoutResponse{}, nil
}

func (s *Server) NewSession(_ context.Context, params sdk.NewSessionRequest) (sdk.NewSessionResponse, error) {
	rec := s.store.create(params.Cwd, s.defaultConfigValues(), extractMCPNames(params.McpServers))
	return sdk.NewSessionResponse{
		SessionId:     sdk.SessionId(rec.ID),
		ConfigOptions: s.buildConfigOptions(rec.Config),
	}, nil
}

func (s *Server) LoadSession(ctx context.Context, params sdk.LoadSessionRequest) (sdk.LoadSessionResponse, error) {
	if s.cfg.DisableLoadSession {
		return sdk.LoadSessionResponse{}, sdk.NewMethodNotFound(sdk.AgentMethodSessionLoad)
	}
	mcpNames := extractMCPNames(params.McpServers)
	rec, ok := s.store.update(string(params.SessionId), func(r *SessionRecord) {
		if params.Cwd != "" {
			r.Cwd = params.Cwd
		}
		if len(mcpNames) > 0 {
			r.MCPServerNames = mcpNames
		}
	})
	if !ok {
		return sdk.LoadSessionResponse{}, sdk.NewInvalidParams(map[string]any{"sessionId": string(params.SessionId), "error": "session not found"})
	}
	for _, h := range rec.History {
		s.sendUpdate(ctx, params.SessionId, sdk.UpdateUserMessageText(h))
	}
	return sdk.LoadSessionResponse{ConfigOptions: s.buildConfigOptions(rec.Config)}, nil
}

func (s *Server) ResumeSession(_ context.Context, params sdk.ResumeSessionRequest) (sdk.ResumeSessionResponse, error) {
	if s.cfg.DisableLoadSession {
		return sdk.ResumeSessionResponse{}, sdk.NewMethodNotFound(sdk.AgentMethodSessionResume)
	}
	rec, ok := s.store.get(string(params.SessionId))
	if !ok {
		return sdk.ResumeSessionResponse{}, sdk.NewInvalidParams(map[string]any{"sessionId": string(params.SessionId), "error": "session not found"})
	}
	return sdk.ResumeSessionResponse{ConfigOptions: s.buildConfigOptions(rec.Config)}, nil
}

func (s *Server) CloseSession(_ context.Context, params sdk.CloseSessionRequest) (sdk.CloseSessionResponse, error) {
	s.cancelSession(params.SessionId)
	return sdk.CloseSessionResponse{}, nil
}

func (s *Server) DeleteSession(_ context.Context, _ sdk.DeleteSessionRequest) (sdk.DeleteSessionResponse, error) {
	return sdk.DeleteSessionResponse{}, nil
}

func (s *Server) ListSessions(_ context.Context, _ sdk.ListSessionsRequest) (sdk.ListSessionsResponse, error) {
	return sdk.ListSessionsResponse{Sessions: []sdk.SessionInfo{}}, nil
}

func (s *Server) Cancel(_ context.Context, params sdk.CancelNotification) error {
	s.cancelSession(params.SessionId)
	return nil
}

func (s *Server) SetSessionMode(_ context.Context, params sdk.SetSessionModeRequest) (sdk.SetSessionModeResponse, error) {
	if _, ok := s.store.update(string(params.SessionId), func(r *SessionRecord) { r.Mode = string(params.ModeId) }); !ok {
		return sdk.SetSessionModeResponse{}, sdk.NewInvalidParams("session not found")
	}
	return sdk.SetSessionModeResponse{}, nil
}

func (s *Server) SetSessionConfigOption(_ context.Context, params sdk.SetSessionConfigOptionRequest) (sdk.SetSessionConfigOptionResponse, error) {
	if params.ValueId == nil {
		return sdk.SetSessionConfigOptionResponse{}, sdk.NewInvalidParams("only select config options supported")
	}
	sid, cid, val := string(params.ValueId.SessionId), string(params.ValueId.ConfigId), string(params.ValueId.Value)
	allowed := s.allowedConfigValues(cid)
	if allowed == nil {
		return sdk.SetSessionConfigOptionResponse{}, sdk.NewInvalidParams(fmt.Sprintf("unsupported configId %q", cid))
	}
	if !slices.Contains(allowed, val) {
		return sdk.SetSessionConfigOptionResponse{}, sdk.NewInvalidParams(fmt.Sprintf("unsupported value %q for configId %q", val, cid))
	}
	rec, ok := s.store.update(sid, func(r *SessionRecord) {
		if cid == "model" && s.cfg.IgnoreModelChanges {
			return
		}
		if r.Config == nil {
			r.Config = make(map[string]string)
		}
		r.Config[cid] = val
	})
	if !ok {
		return sdk.SetSessionConfigOptionResponse{}, sdk.NewInvalidParams("session not found")
	}
	return sdk.SetSessionConfigOptionResponse{ConfigOptions: s.buildConfigOptions(rec.Config)}, nil
}

func (s *Server) Prompt(ctx context.Context, params sdk.PromptRequest) (sdk.PromptResponse, error) {
	promptText := joinPromptText(params.Prompt)
	var priorHist []string
	rec, ok := s.store.update(string(params.SessionId), func(r *SessionRecord) {
		priorHist = slices.Clone(r.History)
		r.TurnCount++
		r.History = append(r.History, promptText)
	})
	if !ok {
		return sdk.PromptResponse{}, sdk.NewInvalidParams("session not found")
	}

	turnCtx, cancel := context.WithCancel(ctx)
	s.setCancel(params.SessionId, cancel)
	defer func() {
		s.setCancel(params.SessionId, nil)
		cancel()
	}()

	tc := &TurnContext{
		SessionID: params.SessionId, Cwd: rec.Cwd, Turn: rec.TurnCount,
		PromptText: promptText, History: priorHist, Config: rec.Config,
		Conn: s.connection(), Server: s,
	}
	if s.cfg.OnTurn != nil {
		return s.cfg.OnTurn(turnCtx, tc)
	}
	switch s.cfg.Scenario {
	case ScenarioPermissionBlock:
		return s.runPermissionBlock(turnCtx, tc)
	case ScenarioQuotaExhausted:
		return s.runQuotaExhausted(turnCtx, tc)
	default:
		return s.runNormalFix(turnCtx, tc)
	}
}

func (s *Server) runNormalFix(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	toolID := s.nextToolCallID()
	s.sendToolStart(ctx, tc.SessionID, toolID, s.defaultExecToolName(), sdk.ToolKindExecute, "Run tests", s.buildExecuteRawInput("go test ./...", nil, tc.Cwd))
	s.sendToolComplete(ctx, tc.SessionID, toolID, sdk.ToolCallStatusCompleted, `{"exit_code":0,"output":"PASS"}`)

	var msg strings.Builder
	msg.WriteString("FIX_APPLIED")
	if strings.Contains(strings.ToLower(tc.PromptText), "recall") && len(tc.History) > 0 {
		msg.WriteString(" RECALLED_HISTORY: " + strings.Join(tc.History, " | "))
	}
	if model := tc.Config["model"]; model != "" {
		msg.WriteString(" [model=" + model + "]")
	}
	tc.SendMessage(ctx, msg.String())
	return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
}

func (s *Server) runPermissionBlock(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	toolID := s.nextToolCallID()
	toolName := cmp.Or(s.cfg.PermissionToolName, s.defaultExecToolName())
	cmdStr := s.cfg.PermissionCommand
	if cmdStr == "" && len(s.cfg.PermissionCommandArgs) == 0 {
		cmdStr = "git push origin main"
	}
	rawInput := s.buildExecuteRawInput(cmdStr, s.cfg.PermissionCommandArgs, tc.Cwd)
	s.sendToolStart(ctx, tc.SessionID, toolID, toolName, sdk.ToolKindExecute, "Execute command", rawInput)

	permResp, err := tc.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
		SessionId: tc.SessionID,
		ToolCall: sdk.ToolCallUpdate{
			ToolCallId: toolID,
			Name:       sdk.PatchSet(toolName),
			Kind:       sdk.PatchSet(sdk.ToolKindExecute),
			Title:      sdk.PatchSet("Execute command"),
			RawInput:   sdk.PatchSet(rawInput),
		},
		Options: defaultPermissionOptions(),
	})
	if err != nil {
		if errors.Is(err, context.Canceled) || ctx.Err() != nil {
			s.recordPermissionOutcome(tc.SessionID, "cancelled")
			return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
		}
		return sdk.PromptResponse{}, err
	}
	if permResp.Outcome.Cancelled != nil {
		s.recordPermissionOutcome(tc.SessionID, "cancelled")
		s.sendToolComplete(ctx, tc.SessionID, toolID, sdk.ToolCallStatusFailed, `{"cancelled":true}`)
		return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
	}
	selected := ""
	if permResp.Outcome.Selected != nil {
		selected = string(permResp.Outcome.Selected.OptionId)
	}
	s.recordPermissionOutcome(tc.SessionID, selected)
	if strings.HasPrefix(selected, "allow") {
		s.sendToolComplete(ctx, tc.SessionID, toolID, sdk.ToolCallStatusCompleted, `{"allowed":true}`)
		tc.SendMessage(ctx, "PERMISSION_ALLOWED: "+selected)
	} else {
		s.sendToolComplete(ctx, tc.SessionID, toolID, sdk.ToolCallStatusFailed, `{"allowed":false}`)
		tc.SendMessage(ctx, "PERMISSION_REJECTED: "+selected)
	}
	return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
}

func (s *Server) runQuotaExhausted(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	quotaTurn := max(s.cfg.QuotaTurn, 1)
	if tc.Turn < quotaTurn {
		tc.SendMessage(ctx, fmt.Sprintf("PARTIAL_PROGRESS turn=%d", tc.Turn))
		return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
	}
	return sdk.PromptResponse{}, sdk.NewRequestError(429, "quota exceeded: rate limit reached for model", map[string]any{
		"code": "quota_exhausted", "driver": string(s.cfg.Dialect),
	})
}

func (s *Server) defaultExecToolName() string {
	if s.cfg.Dialect == DialectCodex {
		return "shell"
	}
	return "run_command"
}

func (s *Server) buildExecuteRawInput(cmdStr string, argv []string, cwd string) json.RawMessage {
	payload := map[string]any{}
	if s.cfg.Dialect == DialectCodex {
		if len(argv) > 0 {
			payload["command"] = argv
		} else {
			payload["command"] = cmdStr
		}
		if cwd != "" {
			payload["cwd"] = cwd
		}
	} else {
		if cmdStr == "" && len(argv) > 0 {
			cmdStr = strings.Join(argv, " ")
		}
		payload["CommandLine"] = cmdStr
		if cwd != "" {
			payload["Cwd"] = cwd
		}
	}
	b, _ := json.Marshal(payload)
	return b
}

func (s *Server) defaultConfigValues() map[string]string {
	switch s.cfg.Dialect {
	case DialectCodex:
		return map[string]string{"model": "gpt-5-codex", "reasoning_effort": "medium", "mode": s.cfg.InitialMode}
	case DialectNoThinking:
		return map[string]string{"model": "basic-model"}
	default:
		return map[string]string{"model": "gemini-pro", "thought_level": "medium"}
	}
}

func (s *Server) allowedConfigValues(configID string) []string {
	switch configID {
	case "model":
		switch s.cfg.Dialect {
		case DialectCodex:
			return []string{"gpt-5-codex", "gpt-5.4-codex", "o4-mini"}
		case DialectNoThinking:
			return []string{"basic-model", "fast-model"}
		default:
			return []string{"gemini-pro", "gemini-flash", "claude-sonnet"}
		}
	case "thought_level":
		if s.cfg.Dialect == DialectAntigravity {
			return []string{"low", "medium", "high"}
		}
	case "reasoning_effort":
		if s.cfg.Dialect == DialectCodex {
			return []string{"low", "medium", "high", "xhigh"}
		}
	case "mode":
		if s.cfg.Dialect == DialectCodex && s.cfg.InitialMode != "" {
			return []string{"agent", "workspace-write", "read-only"}
		}
	}
	return nil
}

func (s *Server) buildConfigOptions(current map[string]string) []sdk.SessionConfigOption {
	var opts []sdk.SessionConfigOption
	add := func(id, name string, category sdk.SessionConfigOptionCategory) {
		values := s.allowedConfigValues(id)
		if len(values) == 0 {
			return
		}
		choices := make(sdk.SessionConfigSelectOptionsUngrouped, 0, len(values))
		for _, v := range values {
			choices = append(choices, sdk.SessionConfigSelectOption{Value: sdk.SessionConfigValueId(v), Name: v})
		}
		opts = append(opts, sdk.SessionConfigOption{
			Select: &sdk.SessionConfigOptionSelect{
				Id:           sdk.SessionConfigId(id),
				Name:         name,
				Category:     &category,
				CurrentValue: sdk.SessionConfigValueId(cmp.Or(current[id], values[0])),
				Options:      sdk.SessionConfigSelectOptions{Ungrouped: &choices},
				Type:         "select",
			},
		})
	}
	add("model", "Model", sdk.SessionConfigOptionCategoryModel)
	add("thought_level", "Thought Level", sdk.SessionConfigOptionCategoryThoughtLevel)
	add("reasoning_effort", "Reasoning Effort", sdk.SessionConfigOptionCategoryThoughtLevel)
	add("mode", "Mode", sdk.SessionConfigOptionCategoryMode)
	return opts
}

func (s *Server) sendUpdate(ctx context.Context, sid sdk.SessionId, update sdk.SessionUpdate) {
	if conn := s.connection(); conn != nil {
		_ = conn.SessionUpdate(ctx, sdk.SessionNotification{SessionId: sid, Update: update})
	}
}

func (s *Server) sendToolStart(ctx context.Context, sid sdk.SessionId, id sdk.ToolCallId, name string, kind sdk.ToolKind, title string, rawInput json.RawMessage) {
	s.sendUpdate(ctx, sid, sdk.SessionUpdate{
		ToolCall: &sdk.SessionUpdateToolCall{
			ToolCallId: id, Name: sdk.Ptr(name), Kind: kind, Title: title,
			Status: sdk.ToolCallStatusInProgress, RawInput: rawInput,
		},
	})
}

func (s *Server) sendToolComplete(ctx context.Context, sid sdk.SessionId, id sdk.ToolCallId, status sdk.ToolCallStatus, rawOutput string) {
	s.sendUpdate(ctx, sid, sdk.SessionUpdate{
		ToolCallUpdate: &sdk.SessionToolCallUpdate{
			ToolCallId: id, Status: sdk.PatchSet(status), RawOutput: sdk.PatchSet(json.RawMessage(rawOutput)),
		},
	})
}

func (s *Server) recordPermissionOutcome(sid sdk.SessionId, outcome string) {
	s.store.update(string(sid), func(r *SessionRecord) {
		r.PermissionOutcomes = append(r.PermissionOutcomes, outcome)
	})
}

func (s *Server) nextToolCallID() sdk.ToolCallId {
	return sdk.ToolCallId(fmt.Sprintf("call-%d", s.toolSeq.Add(1)))
}

func (s *Server) setCancel(sid sdk.SessionId, cancel context.CancelFunc) {
	s.cancelMu.Lock()
	if cancel == nil {
		delete(s.activeCancel, sid)
	} else {
		s.activeCancel[sid] = cancel
	}
	s.cancelMu.Unlock()
}

func (s *Server) cancelSession(sid sdk.SessionId) {
	s.cancelMu.Lock()
	cancel := s.activeCancel[sid]
	s.cancelMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func defaultPermissionOptions() []sdk.PermissionOption {
	return []sdk.PermissionOption{
		{OptionId: "allow_once", Kind: sdk.PermissionOptionKindAllowOnce, Name: "Allow once"},
		{OptionId: "allow_always", Kind: sdk.PermissionOptionKindAllowAlways, Name: "Allow always"},
		{OptionId: "reject_once", Kind: sdk.PermissionOptionKindRejectOnce, Name: "Reject once"},
		{OptionId: "reject_always", Kind: sdk.PermissionOptionKindRejectAlways, Name: "Reject always"},
	}
}

func extractMCPNames(servers []sdk.McpServer) []string {
	out := make([]string, 0, len(servers))
	for _, s := range servers {
		if s.Stdio != nil && s.Stdio.Name != "" {
			out = append(out, s.Stdio.Name)
		}
	}
	return out
}

func joinPromptText(blocks []sdk.ContentBlock) string {
	var parts []string
	for _, b := range blocks {
		if b.Text != nil && b.Text.Text != "" {
			parts = append(parts, b.Text.Text)
		}
	}
	return strings.Join(parts, "\n")
}
