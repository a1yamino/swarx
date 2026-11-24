// Package fakeacp provides a programmable, deterministic Fake ACP Server
// built on github.com/coder/acp-go-sdk@v0.20.0.
//
// It supports both zero-overhead in-process pipe connections (via
// NewPipeTransport) and real stdio-spawnable OS subprocess execution (via
// ServeStdio and ./cmd/fakeacp) with persistent session state for true
// cross-process `session/load` testing.
package fakeacp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/coder/acp-go-sdk"
)

// Dialect selects which real ACP server's wire conventions the fake mimics.
type Dialect string

const (
	// DialectAntigravity mimics `agy acp --stdio` (thought_level + CommandLine rawInput).
	DialectAntigravity Dialect = "antigravity"
	// DialectCodex mimics `codex-acp` (reasoning_effort + command/cwd rawInput).
	DialectCodex Dialect = "codex"
	// DialectNoThinking advertises only model config and omits thought_level.
	DialectNoThinking Dialect = "no_thinking"
)

// Scenario selects a built-in deterministic behavior for Prompt turns.
type Scenario string

const (
	ScenarioNormalFix          Scenario = "normal_fix"
	ScenarioVerifyFailThenPass Scenario = "verify_fail_then_pass"
	ScenarioReworkEscalation   Scenario = "rework_escalation"
	ScenarioPermissionBlock    Scenario = "permission_block"
	ScenarioClarification      Scenario = "clarification"
	ScenarioQuotaExhausted     Scenario = "quota_exhausted"
	ScenarioSilentStall        Scenario = "silent_stall"
	ScenarioScript             Scenario = "script"
)

// TurnScript defines a JSON-serializable scripted turn for ScenarioScript.
type TurnScript struct {
	ThoughtChunks     []string          `json:"thought_chunks,omitempty"`
	MessageChunks     []string          `json:"message_chunks,omitempty"`
	FileEdits         map[string]string `json:"file_edits,omitempty"`
	RequestPermission bool              `json:"request_permission,omitempty"`
	PermissionTool    string            `json:"permission_tool,omitempty"`
	PermissionCommand string            `json:"permission_command,omitempty"`
	PermissionPath    string            `json:"permission_path,omitempty"`
	DelayMS           int               `json:"delay_ms,omitempty"`
	ErrorCode         int               `json:"error_code,omitempty"`
	ErrorMessage      string            `json:"error_message,omitempty"`
	StopReason        string            `json:"stop_reason,omitempty"`
	EchoHistory       bool              `json:"echo_history,omitempty"`
}

// Config controls a Fake ACP Server's dialect, scenario, and failure injection.
// All exported fields except OnTurn are JSON-serializable so the exact same
// Config can drive both in-process and stdio-spawned tests.
type Config struct {
	Dialect               Dialect           `json:"dialect,omitempty"`
	Scenario              Scenario          `json:"scenario,omitempty"`
	AgentName             string            `json:"agent_name,omitempty"`
	AgentVersion          string            `json:"agent_version,omitempty"`
	DisableLoadSession    bool              `json:"disable_load_session,omitempty"`
	InitialMode           string            `json:"initial_mode,omitempty"`
	IgnoreModelChanges    bool              `json:"ignore_model_changes,omitempty"`
	StateFile             string            `json:"state_file,omitempty"`
	FailRounds            int               `json:"fail_rounds,omitempty"`
	QuotaTurn             int               `json:"quota_turn,omitempty"`
	QuotaMessage          string            `json:"quota_message,omitempty"`
	StallTimeoutMS        int               `json:"stall_timeout_ms,omitempty"`
	PermissionToolName    string            `json:"permission_tool_name,omitempty"`
	PermissionCommand     string            `json:"permission_command,omitempty"`
	PermissionCommandArgs []string          `json:"permission_command_args,omitempty"`
	PermissionPath        string            `json:"permission_path,omitempty"`
	ClarificationQuestion string            `json:"clarification_question,omitempty"`
	ClarificationOptions  []string          `json:"clarification_options,omitempty"`
	FileEdits             map[string]string `json:"file_edits,omitempty"`
	Script                []TurnScript      `json:"script,omitempty"`

	// OnTurn overrides built-in scenario handling in in-process tests.
	OnTurn func(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) `json:"-"`
}

// TurnContext gives custom OnTurn handlers access to the active session state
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

// SessionRecord captures durable session state for cross-process session/load
// and test inspection.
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

// SessionStore persists fake ACP sessions in memory and optionally to a JSON
// StateFile so separate OS processes can share session history for session/load.
type SessionStore struct {
	mu        sync.Mutex
	stateFile string
	sessions  map[string]*SessionRecord
	nextSeq   uint64
}

// NewSessionStore creates a SessionStore optionally backed by stateFile.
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
	cfgCopy := make(map[string]string, len(defaults))
	for k, v := range defaults {
		cfgCopy[k] = v
	}
	rec := &SessionRecord{
		ID:             id,
		Cwd:            cwd,
		Config:         cfgCopy,
		Mode:           "default",
		MCPServerNames: append([]string(nil), mcpNames...),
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
	if err := json.Unmarshal(data, &loaded); err == nil && loaded != nil {
		st.sessions = loaded
	}
}

func (st *SessionStore) saveToDiskLocked() {
	if st.stateFile == "" {
		return
	}
	_ = os.MkdirAll(filepath.Dir(st.stateFile), 0o755)
	data, err := json.MarshalIndent(st.sessions, "", "  ")
	if err != nil {
		return
	}
	tmp := st.stateFile + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err == nil {
		_ = os.Rename(tmp, st.stateFile)
	}
}

func cloneRecord(r *SessionRecord) *SessionRecord {
	if r == nil {
		return nil
	}
	cp := *r
	cp.History = append([]string(nil), r.History...)
	cp.MCPServerNames = append([]string(nil), r.MCPServerNames...)
	cp.PermissionOutcomes = append([]string(nil), r.PermissionOutcomes...)
	cp.Config = make(map[string]string, len(r.Config))
	for k, v := range r.Config {
		cp.Config[k] = v
	}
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

// NewServer constructs a Fake ACP Server with its own SessionStore (or backed
// by cfg.StateFile if provided).
func NewServer(cfg Config) *Server {
	return NewServerWithStore(cfg, NewSessionStore(cfg.StateFile))
}

// NewServerWithStore constructs a Fake ACP Server sharing an explicit
// SessionStore (useful for in-process cross-connection session/load tests).
func NewServerWithStore(cfg Config, store *SessionStore) *Server {
	if cfg.Dialect == "" {
		cfg.Dialect = DialectAntigravity
	}
	if cfg.Scenario == "" {
		cfg.Scenario = ScenarioNormalFix
	}
	if store == nil {
		store = NewSessionStore(cfg.StateFile)
	}
	return &Server{
		cfg:          cfg,
		store:        store,
		activeCancel: make(map[sdk.SessionId]context.CancelFunc),
	}
}

// SetConnection binds the outbound AgentSideConnection.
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

// Store returns the underlying SessionStore for test assertions.
func (s *Server) Store() *SessionStore { return s.store }

// Snapshot returns a copy of all known session records.
func (s *Server) Snapshot() map[string]SessionRecord { return s.store.snapshot() }

// PipeTransport implements the Transport interface shape (`Stdin`, `Stdout`,
// `Stderr`, `Close`) backed by in-process io.Pipes connected to a fakeacp.Server.
type PipeTransport struct {
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	agentIn   io.ReadCloser
	agentOut  io.WriteCloser
	conn      *sdk.AgentSideConnection
	closeOnce sync.Once
}

// NewPipeTransport connects a fakeacp.Server to an in-process io.Pipe pair
// whose methods satisfy internal/acp.Transport directly.
func NewPipeTransport(srv *Server) *PipeTransport {
	agentIn, clientToAgent := io.Pipe()
	clientFromAgent, agentOut := io.Pipe()

	conn := sdk.NewAgentSideConnection(srv, agentOut, agentIn)
	srv.SetConnection(conn)

	return &PipeTransport{
		stdin:    clientToAgent,
		stdout:   clientFromAgent,
		agentIn:  agentIn,
		agentOut: agentOut,
		conn:     conn,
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

// ServeStdio runs a fakeacp.Server over arbitrary stdio streams until ctx is
// cancelled or the peer disconnects.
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
	name := s.cfg.AgentName
	if name == "" {
		name = "fakeacp-" + string(s.cfg.Dialect)
	}
	ver := s.cfg.AgentVersion
	if ver == "" {
		ver = "1.0.0"
	}

	caps := sdk.AgentCapabilities{
		LoadSession: !s.cfg.DisableLoadSession,
	}
	if !s.cfg.DisableLoadSession {
		caps.SessionCapabilities.Resume = &sdk.SessionResumeCapabilities{}
	}

	return sdk.InitializeResponse{
		ProtocolVersion:   sdk.ProtocolVersionNumber,
		AgentCapabilities: caps,
		AgentInfo: &sdk.Implementation{
			Name:    name,
			Version: ver,
		},
		AuthMethods: []sdk.AuthMethod{},
	}, nil
}

func (s *Server) Authenticate(_ context.Context, _ sdk.AuthenticateRequest) (sdk.AuthenticateResponse, error) {
	return sdk.AuthenticateResponse{}, nil
}

func (s *Server) Logout(_ context.Context, _ sdk.LogoutRequest) (sdk.LogoutResponse, error) {
	return sdk.LogoutResponse{}, nil
}

func (s *Server) NewSession(_ context.Context, params sdk.NewSessionRequest) (sdk.NewSessionResponse, error) {
	mcpNames := extractMCPNames(params.McpServers)
	rec := s.store.create(params.Cwd, s.defaultConfigValues(), mcpNames)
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

	// Replay prior prompts as user_message_chunk notifications per ACP session/load spec.
	if conn := s.connection(); conn != nil {
		for _, h := range rec.History {
			_ = conn.SessionUpdate(ctx, sdk.SessionNotification{
				SessionId: params.SessionId,
				Update:    sdk.UpdateUserMessageText(h),
			})
		}
	}

	return sdk.LoadSessionResponse{
		ConfigOptions: s.buildConfigOptions(rec.Config),
	}, nil
}

func (s *Server) ResumeSession(_ context.Context, params sdk.ResumeSessionRequest) (sdk.ResumeSessionResponse, error) {
	if s.cfg.DisableLoadSession {
		return sdk.ResumeSessionResponse{}, sdk.NewMethodNotFound(sdk.AgentMethodSessionResume)
	}
	rec, ok := s.store.get(string(params.SessionId))
	if !ok {
		return sdk.ResumeSessionResponse{}, sdk.NewInvalidParams(map[string]any{"sessionId": string(params.SessionId), "error": "session not found"})
	}
	return sdk.ResumeSessionResponse{
		ConfigOptions: s.buildConfigOptions(rec.Config),
	}, nil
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
	_, ok := s.store.update(string(params.SessionId), func(r *SessionRecord) {
		r.Mode = string(params.ModeId)
	})
	if !ok {
		return sdk.SetSessionModeResponse{}, sdk.NewInvalidParams("session not found")
	}
	return sdk.SetSessionModeResponse{}, nil
}

func (s *Server) SetSessionConfigOption(_ context.Context, params sdk.SetSessionConfigOptionRequest) (sdk.SetSessionConfigOptionResponse, error) {
	if params.ValueId == nil {
		return sdk.SetSessionConfigOptionResponse{}, sdk.NewInvalidParams("only select config options supported")
	}
	sid := string(params.ValueId.SessionId)
	cid := string(params.ValueId.ConfigId)
	val := string(params.ValueId.Value)

	allowed := s.allowedConfigValues(cid)
	if allowed == nil {
		return sdk.SetSessionConfigOptionResponse{}, sdk.NewInvalidParams(fmt.Sprintf("unsupported configId %q", cid))
	}
	valid := false
	for _, a := range allowed {
		if a == val {
			valid = true
			break
		}
	}
	if !valid {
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
	return sdk.SetSessionConfigOptionResponse{
		ConfigOptions: s.buildConfigOptions(rec.Config),
	}, nil
}

func (s *Server) Prompt(ctx context.Context, params sdk.PromptRequest) (sdk.PromptResponse, error) {
	promptText := joinPromptText(params.Prompt)

	var (
		turn        int
		priorHist   []string
		cwd         string
		cfgSnapshot map[string]string
	)
	rec, ok := s.store.update(string(params.SessionId), func(r *SessionRecord) {
		priorHist = append([]string(nil), r.History...)
		r.TurnCount++
		turn = r.TurnCount
		r.History = append(r.History, promptText)
		cwd = r.Cwd
		cfgSnapshot = make(map[string]string, len(r.Config))
		for k, v := range r.Config {
			cfgSnapshot[k] = v
		}
	})
	if !ok {
		return sdk.PromptResponse{}, sdk.NewInvalidParams("session not found")
	}
	_ = rec

	turnCtx, cancel := context.WithCancel(ctx)
	s.registerCancel(params.SessionId, cancel)
	defer func() {
		s.unregisterCancel(params.SessionId)
		cancel()
	}()

	tc := &TurnContext{
		SessionID:  params.SessionId,
		Cwd:        cwd,
		Turn:       turn,
		PromptText: promptText,
		History:    priorHist,
		Config:     cfgSnapshot,
		Conn:       s.connection(),
		Server:     s,
	}

	if s.cfg.OnTurn != nil {
		return s.cfg.OnTurn(turnCtx, tc)
	}

	switch s.cfg.Scenario {
	case ScenarioNormalFix:
		return s.runNormalFix(turnCtx, tc)
	case ScenarioVerifyFailThenPass:
		return s.runVerifyFailThenPass(turnCtx, tc)
	case ScenarioReworkEscalation:
		return s.runReworkEscalation(turnCtx, tc)
	case ScenarioPermissionBlock:
		return s.runPermissionBlock(turnCtx, tc)
	case ScenarioClarification:
		return s.runClarification(turnCtx, tc)
	case ScenarioQuotaExhausted:
		return s.runQuotaExhausted(turnCtx, tc)
	case ScenarioSilentStall:
		return s.runSilentStall(turnCtx, tc)
	case ScenarioScript:
		return s.runScript(turnCtx, tc)
	default:
		return s.runNormalFix(turnCtx, tc)
	}
}

// --- Built-in deterministic scenario implementations ---

func (s *Server) runNormalFix(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	if err := s.applyFileEdits(tc.Cwd, s.cfg.FileEdits); err != nil {
		return sdk.PromptResponse{}, sdk.NewInternalError(err.Error())
	}

	toolID := s.nextToolCallID()
	rawInput := s.buildExecuteRawInput("go test ./...", nil, tc.Cwd)
	s.sendToolStart(ctx, tc.SessionID, toolID, s.defaultExecToolName(), sdk.ToolKindExecute, "Run tests", rawInput, nil)
	s.sendToolComplete(ctx, tc.SessionID, toolID, sdk.ToolCallStatusCompleted, `{"exit_code":0,"output":"PASS"}`)

	var msg strings.Builder
	msg.WriteString("FIX_APPLIED")
	if strings.Contains(strings.ToLower(tc.PromptText), "recall") && len(tc.History) > 0 {
		msg.WriteString(" RECALLED_HISTORY: ")
		msg.WriteString(strings.Join(tc.History, " | "))
	}
	if model := tc.Config["model"]; model != "" {
		msg.WriteString(" [model=" + model + "]")
	}
	s.sendMessage(ctx, tc.SessionID, msg.String())
	return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
}

func (s *Server) runVerifyFailThenPass(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	failRounds := s.cfg.FailRounds
	if failRounds <= 0 {
		failRounds = 1
	}

	toolID := s.nextToolCallID()
	rawInput := s.buildExecuteRawInput("go test -v ./...", nil, tc.Cwd)
	s.sendToolStart(ctx, tc.SessionID, toolID, s.defaultExecToolName(), sdk.ToolKindExecute, "Verify tests", rawInput, nil)

	if tc.Turn <= failRounds {
		s.sendToolComplete(ctx, tc.SessionID, toolID, sdk.ToolCallStatusFailed, `{"exit_code":1,"failed":"TestExportEmptyOrdersWritesOnlyHeader"}`)
		s.sendMessage(ctx, tc.SessionID, fmt.Sprintf(
			"VERIFY_FAIL round=%d/%d failed_tests=TestExportEmptyOrdersWritesOnlyHeader repro='go test -run TestExportEmptyOrdersWritesOnlyHeader ./...' @fixer please fix",
			tc.Turn, failRounds,
		))
		return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
	}

	s.sendToolComplete(ctx, tc.SessionID, toolID, sdk.ToolCallStatusCompleted, `{"exit_code":0,"output":"PASS"}`)
	s.sendMessage(ctx, tc.SessionID, fmt.Sprintf("VERIFY_PASS round=%d all tests passed", tc.Turn))
	return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
}

func (s *Server) runReworkEscalation(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	limit := s.cfg.FailRounds
	if limit <= 0 {
		limit = 3
	}

	toolID := s.nextToolCallID()
	rawInput := s.buildExecuteRawInput("go test -v ./...", nil, tc.Cwd)
	s.sendToolStart(ctx, tc.SessionID, toolID, s.defaultExecToolName(), sdk.ToolKindExecute, "Verify tests", rawInput, nil)
	s.sendToolComplete(ctx, tc.SessionID, toolID, sdk.ToolCallStatusFailed, `{"exit_code":1,"failed":"TestExportEscapesSpecialCharacters"}`)

	if tc.Turn >= limit {
		s.sendMessage(ctx, tc.SessionID, fmt.Sprintf(
			"VERIFY_FAIL round=%d/%d REWORK_ESCALATED failed_tests=TestExportEscapesSpecialCharacters @lead rework limit reached",
			tc.Turn, limit,
		))
	} else {
		s.sendMessage(ctx, tc.SessionID, fmt.Sprintf(
			"VERIFY_FAIL round=%d/%d failed_tests=TestExportEscapesSpecialCharacters @fixer rework required",
			tc.Turn, limit,
		))
	}
	return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
}

func (s *Server) runPermissionBlock(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	toolID := s.nextToolCallID()
	toolName := s.cfg.PermissionToolName
	if toolName == "" {
		toolName = s.defaultExecToolName()
	}
	cmdStr := s.cfg.PermissionCommand
	if cmdStr == "" && len(s.cfg.PermissionCommandArgs) == 0 {
		cmdStr = "git push origin main"
	}

	rawInput := s.buildExecuteRawInput(cmdStr, s.cfg.PermissionCommandArgs, tc.Cwd)
	var locs []sdk.ToolCallLocation
	if s.cfg.PermissionPath != "" {
		locs = []sdk.ToolCallLocation{{Path: s.cfg.PermissionPath}}
	}

	s.sendToolStart(ctx, tc.SessionID, toolID, toolName, sdk.ToolKindExecute, "Execute command", rawInput, locs)

	permResp, err := tc.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
		SessionId: tc.SessionID,
		ToolCall: sdk.ToolCallUpdate{
			ToolCallId: toolID,
			Name:       sdk.PatchSet(toolName),
			Kind:       sdk.PatchSet(sdk.ToolKindExecute),
			Title:      sdk.PatchSet("Execute command"),
			RawInput:   sdk.PatchSet(rawInput),
			Locations:  sdk.PatchSet(locs),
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
		s.sendMessage(ctx, tc.SessionID, "PERMISSION_ALLOWED: "+selected)
	} else {
		s.sendToolComplete(ctx, tc.SessionID, toolID, sdk.ToolCallStatusFailed, `{"allowed":false}`)
		s.sendMessage(ctx, tc.SessionID, "PERMISSION_REJECTED: "+selected)
	}
	return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
}

func (s *Server) runClarification(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	if tc.Turn == 1 {
		q := s.cfg.ClarificationQuestion
		if q == "" {
			q = "Should empty CSV exports output only the header row without a trailing blank line?"
		}
		msg := fmt.Sprintf("@lead CLARIFICATION_REQUESTED: %s", q)
		if len(s.cfg.ClarificationOptions) > 0 {
			msg += " options=[" + strings.Join(s.cfg.ClarificationOptions, ", ") + "]"
		}
		s.sendMessage(ctx, tc.SessionID, msg)
		return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
	}

	s.sendMessage(ctx, tc.SessionID, "CLARIFICATION_RESOLVED: applied lead guidance -> "+tc.PromptText)
	return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
}

func (s *Server) runQuotaExhausted(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	quotaTurn := s.cfg.QuotaTurn
	if quotaTurn <= 0 {
		quotaTurn = 1
	}
	if tc.Turn < quotaTurn {
		s.sendMessage(ctx, tc.SessionID, fmt.Sprintf("PARTIAL_PROGRESS turn=%d", tc.Turn))
		return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
	}
	msg := s.cfg.QuotaMessage
	if msg == "" {
		msg = "quota exceeded: rate limit reached for model"
	}
	return sdk.PromptResponse{}, sdk.NewRequestError(429, msg, map[string]any{
		"code":   "quota_exhausted",
		"driver": string(s.cfg.Dialect),
	})
}

func (s *Server) runSilentStall(ctx context.Context, _ *TurnContext) (sdk.PromptResponse, error) {
	if s.cfg.StallTimeoutMS > 0 {
		timer := time.NewTimer(time.Duration(s.cfg.StallTimeoutMS) * time.Millisecond)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
		case <-timer.C:
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		}
	}
	<-ctx.Done()
	return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
}

func (s *Server) runScript(ctx context.Context, tc *TurnContext) (sdk.PromptResponse, error) {
	if len(s.cfg.Script) == 0 {
		return s.runNormalFix(ctx, tc)
	}
	idx := tc.Turn - 1
	if idx >= len(s.cfg.Script) {
		idx = len(s.cfg.Script) - 1
	}
	step := s.cfg.Script[idx]

	if step.DelayMS > 0 {
		timer := time.NewTimer(time.Duration(step.DelayMS) * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
		case <-timer.C:
		}
	}

	if step.ErrorCode != 0 || step.ErrorMessage != "" {
		code := step.ErrorCode
		if code == 0 {
			code = -32603
		}
		return sdk.PromptResponse{}, sdk.NewRequestError(code, step.ErrorMessage, nil)
	}

	if err := s.applyFileEdits(tc.Cwd, step.FileEdits); err != nil {
		return sdk.PromptResponse{}, sdk.NewInternalError(err.Error())
	}

	for _, th := range step.ThoughtChunks {
		if tc.Conn != nil {
			_ = tc.Conn.SessionUpdate(ctx, sdk.SessionNotification{
				SessionId: tc.SessionID,
				Update:    sdk.UpdateAgentThoughtText(th),
			})
		}
	}

	if step.RequestPermission {
		toolID := s.nextToolCallID()
		toolName := step.PermissionTool
		if toolName == "" {
			toolName = s.defaultExecToolName()
		}
		rawInput := s.buildExecuteRawInput(step.PermissionCommand, nil, tc.Cwd)
		var locs []sdk.ToolCallLocation
		if step.PermissionPath != "" {
			locs = []sdk.ToolCallLocation{{Path: step.PermissionPath}}
		}
		s.sendToolStart(ctx, tc.SessionID, toolID, toolName, sdk.ToolKindExecute, "Scripted tool", rawInput, locs)
		resp, err := tc.Conn.RequestPermission(ctx, sdk.RequestPermissionRequest{
			SessionId: tc.SessionID,
			ToolCall: sdk.ToolCallUpdate{
				ToolCallId: toolID,
				Name:       sdk.PatchSet(toolName),
				Kind:       sdk.PatchSet(sdk.ToolKindExecute),
				RawInput:   sdk.PatchSet(rawInput),
				Locations:  sdk.PatchSet(locs),
			},
			Options: defaultPermissionOptions(),
		})
		if err != nil {
			return sdk.PromptResponse{}, err
		}
		if resp.Outcome.Cancelled != nil {
			s.recordPermissionOutcome(tc.SessionID, "cancelled")
			return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
		}
		if resp.Outcome.Selected != nil {
			s.recordPermissionOutcome(tc.SessionID, string(resp.Outcome.Selected.OptionId))
		}
	}

	for _, chunk := range step.MessageChunks {
		s.sendMessage(ctx, tc.SessionID, chunk)
	}
	if step.EchoHistory && len(tc.History) > 0 {
		s.sendMessage(ctx, tc.SessionID, "HISTORY:"+strings.Join(tc.History, "|"))
	}

	sr := sdk.StopReason(step.StopReason)
	if sr == "" {
		sr = sdk.StopReasonEndTurn
	}
	return sdk.PromptResponse{StopReason: sr}, nil
}

// --- Helpers ---

func (s *Server) defaultExecToolName() string {
	if s.cfg.Dialect == DialectCodex {
		return "shell"
	}
	return "run_command"
}

func (s *Server) buildExecuteRawInput(cmdStr string, argv []string, cwd string) json.RawMessage {
	payload := map[string]any{}
	switch s.cfg.Dialect {
	case DialectCodex:
		if len(argv) > 0 {
			payload["command"] = argv
		} else {
			payload["command"] = cmdStr
		}
		if cwd != "" {
			payload["cwd"] = cwd
		}
	default: // antigravity / generic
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
		return map[string]string{
			"model":            "gpt-5-codex",
			"reasoning_effort": "medium",
			"mode":             s.cfg.InitialMode,
		}
	case DialectNoThinking:
		return map[string]string{
			"model": "basic-model",
		}
	default:
		return map[string]string{
			"model":         "gemini-pro",
			"thought_level": "medium",
		}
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
	modelCat := sdk.SessionConfigOptionCategoryModel
	thoughtCat := sdk.SessionConfigOptionCategoryThoughtLevel

	makeSelect := func(id, name string, cat sdk.SessionConfigOptionCategory, values []string, cur string) sdk.SessionConfigOption {
		choices := make(sdk.SessionConfigSelectOptionsUngrouped, 0, len(values))
		for _, v := range values {
			choices = append(choices, sdk.SessionConfigSelectOption{
				Value: sdk.SessionConfigValueId(v),
				Name:  v,
			})
		}
		if cur == "" && len(values) > 0 {
			cur = values[0]
		}
		return sdk.SessionConfigOption{
			Select: &sdk.SessionConfigOptionSelect{
				Id:           sdk.SessionConfigId(id),
				Name:         name,
				Category:     &cat,
				CurrentValue: sdk.SessionConfigValueId(cur),
				Options:      sdk.SessionConfigSelectOptions{Ungrouped: &choices},
				Type:         "select",
			},
		}
	}

	opts := []sdk.SessionConfigOption{
		makeSelect("model", "Model", modelCat, s.allowedConfigValues("model"), current["model"]),
	}
	switch s.cfg.Dialect {
	case DialectAntigravity:
		opts = append(opts, makeSelect("thought_level", "Thought Level", thoughtCat, s.allowedConfigValues("thought_level"), current["thought_level"]))
	case DialectCodex:
		opts = append(opts, makeSelect("reasoning_effort", "Reasoning Effort", thoughtCat, s.allowedConfigValues("reasoning_effort"), current["reasoning_effort"]))
		if choices := s.allowedConfigValues("mode"); len(choices) > 0 {
			opts = append(opts, makeSelect("mode", "Mode", sdk.SessionConfigOptionCategoryMode, choices, current["mode"]))
		}
	case DialectNoThinking:
		// Intentionally omit thinking option.
	}
	return opts
}

func (s *Server) applyFileEdits(cwd string, edits map[string]string) error {
	if len(edits) == 0 || cwd == "" {
		return nil
	}
	for rel, content := range edits {
		target := rel
		if !filepath.IsAbs(target) {
			target = filepath.Join(cwd, rel)
		}
		if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(target, []byte(content), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) sendMessage(ctx context.Context, sid sdk.SessionId, text string) {
	if conn := s.connection(); conn != nil {
		_ = conn.SessionUpdate(ctx, sdk.SessionNotification{
			SessionId: sid,
			Update:    sdk.UpdateAgentMessageText(text),
		})
	}
}

func (s *Server) sendToolStart(ctx context.Context, sid sdk.SessionId, id sdk.ToolCallId, name string, kind sdk.ToolKind, title string, rawInput json.RawMessage, locs []sdk.ToolCallLocation) {
	if conn := s.connection(); conn != nil {
		_ = conn.SessionUpdate(ctx, sdk.SessionNotification{
			SessionId: sid,
			Update: sdk.SessionUpdate{
				ToolCall: &sdk.SessionUpdateToolCall{
					ToolCallId: id,
					Name:       sdk.Ptr(name),
					Kind:       kind,
					Title:      title,
					Status:     sdk.ToolCallStatusInProgress,
					RawInput:   rawInput,
					Locations:  locs,
				},
			},
		})
	}
}

func (s *Server) sendToolComplete(ctx context.Context, sid sdk.SessionId, id sdk.ToolCallId, status sdk.ToolCallStatus, rawOutput string) {
	if conn := s.connection(); conn != nil {
		_ = conn.SessionUpdate(ctx, sdk.SessionNotification{
			SessionId: sid,
			Update: sdk.SessionUpdate{
				ToolCallUpdate: &sdk.SessionToolCallUpdate{
					ToolCallId: id,
					Status:     sdk.PatchSet(status),
					RawOutput:  sdk.PatchSet(json.RawMessage(rawOutput)),
				},
			},
		})
	}
}

func (s *Server) recordPermissionOutcome(sid sdk.SessionId, outcome string) {
	s.store.update(string(sid), func(r *SessionRecord) {
		r.PermissionOutcomes = append(r.PermissionOutcomes, outcome)
	})
}

func (s *Server) nextToolCallID() sdk.ToolCallId {
	return sdk.ToolCallId(fmt.Sprintf("call-%d", s.toolSeq.Add(1)))
}

func (s *Server) registerCancel(sid sdk.SessionId, cancel context.CancelFunc) {
	s.cancelMu.Lock()
	s.activeCancel[sid] = cancel
	s.cancelMu.Unlock()
}

func (s *Server) unregisterCancel(sid sdk.SessionId) {
	s.cancelMu.Lock()
	delete(s.activeCancel, sid)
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
