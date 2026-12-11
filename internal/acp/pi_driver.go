package acp

import (
	"bufio"
	"cmp"
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

//go:embed pi_bridge.js
var piBridgeScript []byte

const (
	defaultPiBridgeReadyTimeout = 10 * time.Second
	defaultPiRPCCommandTimeout  = 30 * time.Second
	defaultPiCancelTimeout      = 5 * time.Second
)

// PiDriverOption customizes a PiDriver.
type PiDriverOption func(*PiDriver)

func WithPiLookPath(fn LookPathFunc) PiDriverOption { return func(d *PiDriver) { d.lookPath = fn } }
func WithPiTransportFactory(fn TransportFactory) PiDriverOption {
	return func(d *PiDriver) { d.transportFactory = fn }
}
func WithPiSessionDir(dir string) PiDriverOption {
	return func(d *PiDriver) { d.sessionDir = strings.TrimSpace(dir) }
}
func WithPiSourceAgentDir(dir string) PiDriverOption {
	return func(d *PiDriver) { d.sourceAgentDir = strings.TrimSpace(dir) }
}
func WithPiBridgeReadyTimeout(timeout time.Duration) PiDriverOption {
	return func(d *PiDriver) {
		if timeout > 0 {
			d.bridgeReadyTimeout = timeout
		}
	}
}
func WithPiCommandTimeout(timeout time.Duration) PiDriverOption {
	return func(d *PiDriver) {
		if timeout > 0 {
			d.commandTimeout = timeout
		}
	}
}

// PiDriver implements Driver directly over native `pi --mode rpc` JSONL.
type PiDriver struct {
	lookPath           LookPathFunc
	transportFactory   TransportFactory
	sessionDir         string
	sourceAgentDir     string
	bridgeReadyTimeout time.Duration
	commandTimeout     time.Duration
}

// NewPiDriver constructs a native Pi RPC Driver.
func NewPiDriver(opts ...PiDriverOption) *PiDriver {
	d := &PiDriver{
		lookPath:           exec.LookPath,
		bridgeReadyTimeout: defaultPiBridgeReadyTimeout,
		commandTimeout:     defaultPiRPCCommandTimeout,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

// newPiDriverFromACPOptions inherits shared options (such as WithLookPath) from
// NewDefaultRegistry so callers customizing lookPath affect PiDriver as well.
func newPiDriverFromACPOptions(opts ...ACPDriverOption) *PiDriver {
	probe := NewACPDriver(nil, opts...)
	var piOpts []PiDriverOption
	if probe.lookPath != nil {
		piOpts = append(piOpts, WithPiLookPath(probe.lookPath))
	}
	return NewPiDriver(piOpts...)
}

func (d *PiDriver) Name() string      { return protocol.AgentPi }
func (d *PiDriver) Aliases() []string { return []string{"pi-acp"} }
func (d *PiDriver) Kind() DriverKind  { return DriverKindPiRPC }

// Open starts a native `pi --mode rpc` subprocess (or test transport), enforces
// isolated PI_CODING_AGENT_DIR and bridge extension handshake, loads/verifies
// model & thinking options, and returns a live Session.
func (d *PiDriver) Open(ctx context.Context, spec SessionSpec) (Session, error) {
	if strings.TrimSpace(spec.Cwd) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "session cwd is required")
	}

	needsBridge := spec.OnPermission != nil || len(spec.MCPServers) > 0 || strings.TrimSpace(spec.WorkerID) != ""
	resumeID := strings.TrimSpace(spec.ResumeSessionID)
	isProbe := !needsBridge && resumeID == ""

	isolatedDir, bridgePath, bridgeCfgPath, bridgeNonce, err := d.prepareIsolatedAgentDir(spec, needsBridge)
	if err != nil {
		return nil, ClassifyError(d.Name(), err, "")
	}
	cleanupIsolated := true
	defer func() {
		if cleanupIsolated && isolatedDir != "" {
			_ = os.RemoveAll(isolatedDir)
		}
	}()

	var sessionDir, resumeFile, expectedResumeUUID string
	if !isProbe {
		sessionDir = cmp.Or(strings.TrimSpace(spec.Env["SWARX_PI_SESSION_DIR"]), d.sessionDir, filepath.Join(isolatedDir, "sessions"))
		if err := os.MkdirAll(sessionDir, 0o700); err != nil {
			return nil, ClassifyError(d.Name(), fmt.Errorf("create pi session dir: %w", err), "")
		}
		if resumeID != "" {
			resumeFile, expectedResumeUUID, err = resolvePiResumeSessionFile(sessionDir, resumeID, spec.Cwd)
			if err != nil {
				if d.transportFactory == nil || filepath.IsAbs(resumeID) {
					return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "pi session %q cannot be resumed: %v", resumeID, err).
						WithDetails(map[string]any{"driver": d.Name(), "resume_unsupported": true})
				}
				// In-process transports may identify sessions by UUID without a managed file.
				resumeFile, expectedResumeUUID = resumeID, resumeID
			}
		}
	}

	args := buildPiArgs(isProbe, needsBridge, sessionDir, bridgePath, resumeFile)
	childEnv := make(map[string]string, len(spec.Env)+2)
	maps.Copy(childEnv, spec.Env)
	childEnv["PI_CODING_AGENT_DIR"] = isolatedDir
	if needsBridge {
		childEnv["SWARX_PI_BRIDGE_CONFIG"] = bridgeCfgPath
	}

	transport, err := openTransport(ctx, d.Name(), d.transportFactory, spec, func() (CommandSpec, error) {
		bin, lpErr := resolveBinary(d.lookPath, "pi", `pi binary not found in PATH`)
		if lpErr != nil {
			return CommandSpec{}, lpErr
		}
		return CommandSpec{Binary: bin, Args: args}, nil
	}, childEnv)
	if err != nil {
		return nil, err
	}

	s := &PiSession{
		sessionState:   newSessionState(d.Name(), transport, spec),
		cwd:            spec.Cwd,
		isolatedDir:    isolatedDir,
		bridgePath:     bridgePath,
		bridgeNonce:    bridgeNonce,
		needsBridge:    needsBridge,
		commandTimeout: cmp.Or(d.commandTimeout, defaultPiRPCCommandTimeout),
		writeCh:        make(chan []byte, 64),
		pending:        make(map[string]chan piRPCResponse),
		bridgeReadyCh:  make(chan struct{}),
		bridgeErrCh:    make(chan error, 1),
	}
	s.caps = SessionCapabilities{LoadSession: true, ResumeSession: true, AgentName: protocol.AgentPi}
	cleanupIsolated = false // owned by PiSession.Close now

	go s.writeLoop()
	go s.readLoop()

	fail := func(cause error) (Session, error) {
		_ = s.Close()
		return nil, s.classifyErr(cause)
	}

	// Fetch initial session state with bounded startup timeout.
	state, err := s.getState(ctx)
	if err != nil {
		return fail(err)
	}

	// Fail closed if the worker bridge extension did not complete its nonce handshake.
	if needsBridge {
		if err := s.waitBridgeReady(ctx, d.bridgeReadyTimeout); err != nil {
			return fail(err)
		}
	}

	// Validate resumed session actually loaded the expected transcript & history.
	if resumeID != "" {
		if !piResumeMatches(expectedResumeUUID, resumeFile, state) || state.MessageCount <= 0 {
			_ = s.Close()
			return nil, protocol.Errorf(protocol.ErrDriverUnavailable,
				"pi resumed unexpected or empty session (wanted id=%q file=%q, got id=%q file=%q messages=%d)",
				expectedResumeUUID, resumeFile, state.SessionID, state.SessionFile, state.MessageCount).
				WithDetails(map[string]any{"driver": d.Name(), "resume_unsupported": true})
		}
	}
	s.setNativeSessionID(state)

	models, err := s.getAvailableModels(ctx)
	if err != nil {
		return fail(err)
	}
	thinkingLevels, _ := s.getAvailableThinkingLevels(ctx)
	s.setCatalogSnapshot(state, models, thinkingLevels)

	if resumeID == "" && spec.OnNewSessionConfig != nil {
		if err := spec.OnNewSessionConfig(s.ConfigOptions()); err != nil {
			return fail(err)
		}
	}

	// Apply requested model / thinking. When omitted, preserve Pi's own defaults (L1).
	// Avoid redundant set_model when the session is already on the requested model
	// because Pi's set_model recalculates thinking level and would clobber resumed history.
	requestedModel := cmp.Or(strings.TrimSpace(spec.ForegroundModel), strings.TrimSpace(spec.Model))
	if requestedModel != "" && formatPiModelID(state.Model) != requestedModel {
		if err := s.SetModel(ctx, requestedModel); err != nil {
			return fail(err)
		}
	}
	requestedThinking := strings.TrimSpace(spec.Thinking)
	if requestedThinking != "" {
		if err := s.SetThinking(ctx, requestedThinking); err != nil {
			return fail(err)
		}
	}

	if spec.VerifySelection || requestedModel != "" || requestedThinking != "" {
		finalState, err := s.getState(ctx)
		if err != nil {
			return fail(err)
		}
		s.updateStateOptions(finalState)
		if requestedModel != "" {
			if actualModel := formatPiModelID(finalState.Model); actualModel != requestedModel {
				return fail(protocol.Errorf(protocol.ErrDriverUnavailable,
					"driver reported model %q after selecting %q", actualModel, requestedModel))
			}
		}
		if requestedThinking != "" && !strings.EqualFold(strings.TrimSpace(finalState.ThinkingLevel), requestedThinking) {
			return fail(protocol.Errorf(protocol.ErrDriverUnavailable,
				"driver reported thinking %q after selecting %q", finalState.ThinkingLevel, requestedThinking))
		}
	}

	return s, nil
}

func buildPiArgs(isProbe, needsBridge bool, sessionDir, bridgePath, resumeFile string) []string {
	if isProbe {
		return []string{"--mode", "rpc", "--no-session", "--no-extensions", "--no-approve", "--offline"}
	}
	args := []string{"--mode", "rpc", "--no-extensions", "--no-approve", "--session-dir", sessionDir}
	if needsBridge {
		args = append(args, "-e", "builtin:mcp", "-e", bridgePath)
	}
	if resumeFile != "" {
		args = append(args, "--session", resumeFile)
	}
	return args
}

func (d *PiDriver) prepareIsolatedAgentDir(spec SessionSpec, needsBridge bool) (dir, bridgePath, cfgPath, nonce string, err error) {
	dir, err = os.MkdirTemp("", "swarx-pi-agent-*")
	if err != nil {
		return "", "", "", "", fmt.Errorf("create isolated pi agent dir: %w", err)
	}
	defer func() {
		if err != nil && dir != "" {
			_ = os.RemoveAll(dir)
			dir, bridgePath, cfgPath, nonce = "", "", "", ""
		}
	}()
	if err = os.Chmod(dir, 0o700); err != nil {
		return "", "", "", "", fmt.Errorf("chmod isolated pi agent dir: %w", err)
	}

	sourceDir := cmp.Or(d.sourceAgentDir, strings.TrimSpace(spec.Env["PI_CODING_AGENT_DIR"]), strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR")))
	if sourceDir == "" {
		if home, hErr := os.UserHomeDir(); hErr == nil && home != "" {
			sourceDir = filepath.Join(home, ".pi", "agent")
		}
	}

	if sourceDir != "" {
		// Symlink only model/auth files; never inherit user mcp.json, extensions, or trust.json.
		for _, name := range []string{"auth.json", "models.json", "models-store.json"} {
			src := filepath.Join(sourceDir, name)
			if _, statErr := os.Stat(src); statErr == nil {
				_ = os.Symlink(src, filepath.Join(dir, name))
			}
		}
		// Copy only safe default model/thinking settings from settings.json, including per-model thinking defaults.
		if raw, readErr := os.ReadFile(filepath.Join(sourceDir, "settings.json")); readErr == nil {
			var parsed map[string]any
			if json.Unmarshal(raw, &parsed) == nil && len(parsed) > 0 {
				safe := make(map[string]any, 4)
				for _, key := range []string{"defaultProvider", "defaultModel", "defaultThinkingLevel", "modelThinkingLevels"} {
					if v, ok := parsed[key]; ok {
						safe[key] = v
					}
				}
				if len(safe) > 0 {
					if encoded, mErr := json.Marshal(safe); mErr == nil {
						_ = os.WriteFile(filepath.Join(dir, "settings.json"), encoded, 0o600)
					}
				}
			}
		}
	}

	if !needsBridge {
		return dir, "", "", "", nil
	}

	if nonce, err = randomHexNonce(16); err != nil {
		return "", "", "", "", fmt.Errorf("generate pi bridge nonce: %w", err)
	}

	bridgePath = filepath.Join(dir, "swarx-pi-bridge.js")
	if err = os.WriteFile(bridgePath, piBridgeScript, 0o600); err != nil {
		return "", "", "", "", fmt.Errorf("write pi bridge script: %w", err)
	}

	type bridgeMCPServer struct {
		MCPServerConfig
		Description string `json:"description,omitempty"`
	}
	servers := make([]bridgeMCPServer, 0, len(spec.MCPServers))
	for _, server := range spec.MCPServers {
		server.Args = slices.Clone(server.Args)
		server.Env = maps.Clone(server.Env)
		servers = append(servers, bridgeMCPServer{
			MCPServerConfig: server,
			Description:     "Swarx worker coordination MCP server",
		})
	}

	rawCfg, err := json.Marshal(struct {
		Nonce      string            `json:"nonce"`
		MCPServers []bridgeMCPServer `json:"mcpServers,omitempty"`
	}{Nonce: nonce, MCPServers: servers})
	if err != nil {
		return "", "", "", "", fmt.Errorf("marshal pi bridge config: %w", err)
	}
	cfgPath = filepath.Join(dir, "swarx-bridge-config.json")
	if err = os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		return "", "", "", "", fmt.Errorf("write pi bridge config: %w", err)
	}
	return dir, bridgePath, cfgPath, nonce, nil
}

func randomHexNonce(nBytes int) (string, error) {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func canonicalPath(p string) string {
	clean := filepath.Clean(strings.TrimSpace(p))
	if real, err := filepath.EvalSymlinks(clean); err == nil {
		return real
	}
	return clean
}

func pathWithinDir(rootDir, targetPath string) bool {
	rel, err := filepath.Rel(canonicalPath(rootDir), canonicalPath(targetPath))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel)
}

type piTranscriptMeta struct {
	ID       string
	Cwd      string
	Messages int
}

func inspectPiSessionFile(path string) (piTranscriptMeta, error) {
	info, err := os.Stat(path)
	if err != nil {
		return piTranscriptMeta{}, err
	}
	if info.IsDir() {
		return piTranscriptMeta{}, fmt.Errorf("%q is a directory", path)
	}
	if info.Size() == 0 {
		return piTranscriptMeta{}, errors.New("session transcript is empty")
	}
	f, err := os.Open(path)
	if err != nil {
		return piTranscriptMeta{}, err
	}
	defer f.Close()

	r := bufio.NewReader(f)
	firstLine, err := r.ReadBytes('\n')
	if len(firstLine) == 0 && err != nil {
		return piTranscriptMeta{}, errors.New("missing session header")
	}
	var hdr struct {
		Type string `json:"type"`
		ID   string `json:"id"`
		Cwd  string `json:"cwd"`
	}
	if json.Unmarshal(firstLine, &hdr) != nil || hdr.Type != "session" || strings.TrimSpace(hdr.ID) == "" {
		return piTranscriptMeta{}, errors.New("invalid pi session header")
	}

	msgCount := 0
	for {
		line, rerr := r.ReadBytes('\n')
		if len(line) > 0 {
			var entry struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(line, &entry) == nil && entry.Type == "message" {
				msgCount++
			}
		}
		if rerr != nil {
			break
		}
	}
	return piTranscriptMeta{ID: strings.TrimSpace(hdr.ID), Cwd: strings.TrimSpace(hdr.Cwd), Messages: msgCount}, nil
}

// resolvePiResumeSessionFile validates that the requested session exists inside
// the managed sessionDir, matches the expected UUID and non-empty workspace cwd,
// and has persisted message history (rejecting zero-byte, legacy raw-path, or
// foreign transcripts).
func resolvePiResumeSessionFile(sessionDir, resumeID, expectedCwd string) (string, string, error) {
	resumeID = strings.TrimSpace(resumeID)
	if resumeID == "" {
		return "", "", errors.New("empty resume session id")
	}
	if filepath.IsAbs(resumeID) {
		return "", "", fmt.Errorf("legacy path resume %q lacks an independent session UUID", resumeID)
	}
	wantCwd := canonicalPath(expectedCwd)
	var matchedPath string
	_ = filepath.WalkDir(sessionDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") || !pathWithinDir(sessionDir, path) {
			return nil
		}
		meta, err := inspectPiSessionFile(path)
		if err != nil || meta.ID != resumeID || meta.Cwd == "" || meta.Messages == 0 {
			return nil
		}
		if wantCwd != "" && canonicalPath(meta.Cwd) != wantCwd {
			return nil
		}
		matchedPath = path
		return filepath.SkipAll
	})
	if matchedPath == "" {
		return "", "", fmt.Errorf("no valid session transcript found for %q in %q", resumeID, sessionDir)
	}
	return matchedPath, resumeID, nil
}

func piResumeMatches(wantUUID, wantFile string, state piState) bool {
	if wantUUID == "" || strings.TrimSpace(state.SessionID) != wantUUID {
		return false
	}
	if wantFile != "" && filepath.IsAbs(wantFile) {
		return strings.TrimSpace(state.SessionFile) != "" && canonicalPath(wantFile) == canonicalPath(state.SessionFile)
	}
	return true
}

// PiSession is a live Session connected to a `pi --mode rpc` child process.
type PiSession struct {
	sessionState
	cwd            string
	isolatedDir    string
	bridgePath     string
	bridgeNonce    string
	needsBridge    bool
	commandTimeout time.Duration

	writeCh  chan []byte
	promptMu sync.Mutex
	reqSeq   atomic.Uint64

	pendingMu sync.Mutex
	pending   map[string]chan piRPCResponse

	nativeID   string
	activeTurn *piTurnState

	bridgeReadyOnce sync.Once
	bridgeReadyCh   chan struct{}
	bridgeErrCh     chan error
}

type piTurnState struct {
	mu              sync.Mutex
	deltaBuf        strings.Builder
	finalText       string
	hasFinalText    bool
	finalStopReason string
	finalError      string
	aborted         bool
	settled         chan struct{}
	settleOnce      sync.Once
}

func newPiTurnState() *piTurnState { return &piTurnState{settled: make(chan struct{})} }

func (t *piTurnState) markSettled(aborted bool) {
	if aborted {
		t.mu.Lock()
		t.aborted = true
		t.mu.Unlock()
	}
	t.settleOnce.Do(func() { close(t.settled) })
}

func (s *PiSession) NativeSessionID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nativeID
}

func (s *PiSession) setNativeSessionID(state piState) {
	s.mu.Lock()
	// Prefer the immutable session UUID for resume validation.
	s.nativeID = cmp.Or(strings.TrimSpace(state.SessionID), strings.TrimSpace(state.SessionFile))
	s.mu.Unlock()
}

func (s *PiSession) waitBridgeReady(ctx context.Context, timeout time.Duration) error {
	timer := time.NewTimer(cmp.Or(timeout, defaultPiBridgeReadyTimeout))
	defer timer.Stop()
	select {
	case <-s.bridgeReadyCh:
		return nil
	case err := <-s.bridgeErrCh:
		return err
	case <-s.done:
		return protocol.NewError(protocol.ErrDriverUnavailable, "pi process exited before Swarx bridge initialized")
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return protocol.NewError(protocol.ErrDriverUnavailable, "timed out waiting for Swarx Pi bridge initialization")
	}
}

// --- RPC wire types ---

type piRPCResponse struct {
	ID      string          `json:"id"`
	Type    string          `json:"type"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`
}

type piModelInfo struct {
	ID               string             `json:"id"`
	Name             string             `json:"name"`
	Provider         string             `json:"provider"`
	Reasoning        bool               `json:"reasoning"`
	ThinkingLevelMap map[string]*string `json:"thinkingLevelMap"`
}

type piState struct {
	Model         *piModelInfo `json:"model"`
	ThinkingLevel string       `json:"thinkingLevel"`
	IsStreaming   bool         `json:"isStreaming"`
	SessionFile   string       `json:"sessionFile"`
	SessionID     string       `json:"sessionId"`
	MessageCount  int          `json:"messageCount"`
}

type piExtensionUIRequest struct {
	Type       string   `json:"type"`
	ID         string   `json:"id"`
	Method     string   `json:"method"`
	Title      string   `json:"title"`
	Message    string   `json:"message"`
	NotifyType string   `json:"notifyType"`
	Options    []string `json:"options"`
}

type piPermPayload struct {
	Nonce            string         `json:"nonce"`
	ToolCallID       string         `json:"toolCallId"`
	ParentToolCallID string         `json:"parentToolCallId"`
	ToolName         string         `json:"toolName"`
	Input            map[string]any `json:"input"`
	Cwd              string         `json:"cwd"`
}

// writeLoop serializes all writes to child stdin off the caller goroutine so a
// child that stops draining stdin can never permanently wedge callRPC/Cancel.
func (s *PiSession) writeLoop() {
	for {
		select {
		case <-s.sessionCtx.Done():
			return
		case <-s.done:
			return
		case data := <-s.writeCh:
			if _, err := s.transport.Stdin().Write(data); err != nil {
				return
			}
		}
	}
}

func (s *PiSession) enqueueJSONLine(ctx context.Context, v any) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	select {
	case s.writeCh <- data:
		return nil
	case <-s.sessionCtx.Done():
		return io.EOF
	case <-s.done:
		return io.EOF
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *PiSession) withCommandDeadline(ctx context.Context, fallback time.Duration) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	// context.WithTimeout automatically enforces the earlier of parent deadline and fallback.
	return context.WithTimeout(ctx, fallback)
}

func (s *PiSession) callRPC(ctx context.Context, payload map[string]any) (piRPCResponse, error) {
	callCtx, cancel := s.withCommandDeadline(ctx, s.commandTimeout)
	defer cancel()

	reqID := fmt.Sprintf("swarx-%d", s.reqSeq.Add(1))
	payload["id"] = reqID
	ch := make(chan piRPCResponse, 1)

	s.pendingMu.Lock()
	select {
	case <-s.done:
		s.pendingMu.Unlock()
		return piRPCResponse{}, io.EOF
	default:
		s.pending[reqID] = ch
	}
	s.pendingMu.Unlock()

	cleanup := func() {
		s.pendingMu.Lock()
		delete(s.pending, reqID)
		s.pendingMu.Unlock()
	}

	if err := s.enqueueJSONLine(callCtx, payload); err != nil {
		cleanup()
		return piRPCResponse{}, err
	}

	select {
	case resp, ok := <-ch:
		if !ok {
			return piRPCResponse{}, io.EOF
		}
		return resp, nil
	case <-s.done:
		cleanup()
		return piRPCResponse{}, io.EOF
	case <-callCtx.Done():
		cleanup()
		return piRPCResponse{}, callCtx.Err()
	}
}

func (s *PiSession) readRPC(ctx context.Context, command string, result any) error {
	resp, err := s.callRPC(ctx, map[string]any{"type": command})
	if err != nil {
		return err
	}
	if !resp.Success {
		return fmt.Errorf("pi %s failed: %s", command, resp.Error)
	}
	if err := json.Unmarshal(resp.Data, result); err != nil {
		return fmt.Errorf("decode pi %s: %w", command, err)
	}
	return nil
}

func (s *PiSession) getState(ctx context.Context) (piState, error) {
	var state piState
	err := s.readRPC(ctx, "get_state", &state)
	return state, err
}

func (s *PiSession) getAvailableModels(ctx context.Context) ([]piModelInfo, error) {
	var data struct {
		Models []piModelInfo `json:"models"`
	}
	err := s.readRPC(ctx, "get_available_models", &data)
	return data.Models, err
}

func (s *PiSession) getAvailableThinkingLevels(ctx context.Context) ([]string, error) {
	var data struct {
		Levels []string `json:"levels"`
	}
	err := s.readRPC(ctx, "get_available_thinking_levels", &data)
	return data.Levels, err
}

func (s *PiSession) setCatalogSnapshot(state piState, models []piModelInfo, thinkingLevels []string) {
	modelChoices := make([]ConfigChoice, 0, len(models))
	for _, m := range models {
		fullID := formatPiModelID(&m)
		if fullID == "" {
			continue
		}
		modelChoices = append(modelChoices, ConfigChoice{
			Value:          fullID,
			Name:           cmp.Or(strings.TrimSpace(m.Name), fullID),
			Group:          m.Provider,
			ThinkingLevels: derivePiModelThinkingLevels(m),
		})
	}
	if len(thinkingLevels) == 0 && state.Model != nil {
		thinkingLevels = derivePiModelThinkingLevels(*state.Model)
	}
	s.setConfigOptions([]ConfigOption{
		{ID: "model", Name: "Model", Category: "model", CurrentValue: formatPiModelID(state.Model), Choices: modelChoices},
		{ID: "thought_level", Name: "Thinking Level", Category: "thought_level", CurrentValue: strings.TrimSpace(state.ThinkingLevel), Choices: piThinkingChoices(thinkingLevels)},
	})
}

func (s *PiSession) mutateConfigOptions(fn func(*ConfigOption)) {
	s.mu.Lock()
	for i := range s.configOptions {
		fn(&s.configOptions[i])
	}
	s.mu.Unlock()
}

func (s *PiSession) updateStateOptions(state piState) {
	curModel, curThinking := formatPiModelID(state.Model), strings.TrimSpace(state.ThinkingLevel)
	s.mutateConfigOptions(func(opt *ConfigOption) {
		switch opt.Category {
		case "model":
			opt.CurrentValue = curModel
		case "thought_level":
			opt.CurrentValue = curThinking
		}
	})
}

func piThinkingChoices(levels []string) []ConfigChoice {
	choices := make([]ConfigChoice, 0, len(levels))
	for _, lvl := range levels {
		if lvl = strings.TrimSpace(lvl); lvl != "" {
			choices = append(choices, ConfigChoice{Value: lvl, Name: lvl})
		}
	}
	return choices
}

func (s *PiSession) updateThinkingChoices(levels []string, current string) {
	choices := piThinkingChoices(levels)
	s.mutateConfigOptions(func(opt *ConfigOption) {
		if opt.Category == "thought_level" {
			opt.Choices = choices
			if current != "" {
				opt.CurrentValue = current
			}
		}
	})
}

func formatPiModelID(m *piModelInfo) string {
	if m == nil {
		return ""
	}
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return ""
	}
	if provider := strings.TrimSpace(m.Provider); provider != "" {
		return provider + "/" + id
	}
	return id
}

func splitPiModelID(full string) (provider, modelID string, err error) {
	full = strings.TrimSpace(full)
	if full == "" {
		return "", "", protocol.NewError(protocol.ErrInvalidArgument, "pi model id is required")
	}
	provider, modelID, ok := strings.Cut(full, "/")
	provider, modelID = strings.TrimSpace(provider), strings.TrimSpace(modelID)
	if !ok || provider == "" || modelID == "" {
		return "", "", protocol.Errorf(protocol.ErrInvalidArgument, "pi model %q must be formatted as <provider>/<model_id>", full)
	}
	return provider, modelID, nil
}

// derivePiModelThinkingLevels mirrors Pi 1.5.2's model thinking level derivation
// for catalog reporting before a model is selected.
func derivePiModelThinkingLevels(m piModelInfo) []string {
	if !m.Reasoning {
		return []string{"off"}
	}
	baseOrder := []string{"off", "minimal", "low", "medium", "high"}
	if len(m.ThinkingLevelMap) == 0 {
		return baseOrder
	}
	var levels []string
	for _, lvl := range []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"} {
		if mapped, exists := m.ThinkingLevelMap[lvl]; exists {
			if mapped != nil && strings.TrimSpace(*mapped) != "" {
				levels = append(levels, lvl)
			}
		} else if slices.Contains(baseOrder, lvl) {
			levels = append(levels, lvl)
		}
	}
	if len(levels) == 0 {
		return []string{"off"}
	}
	return levels
}

// SetModel selects an exact `<provider>/<model_id>` model on the live Pi
// session, refreshes available thinking levels, and verifies the resulting
// model via get_state.
func (s *PiSession) SetModel(ctx context.Context, model string) error {
	provider, modelID, err := splitPiModelID(model)
	if err != nil {
		return err
	}
	resp, err := s.callRPC(ctx, map[string]any{"type": "set_model", "provider": provider, "modelId": modelID})
	if err != nil {
		return s.classifyErr(err)
	}
	if !resp.Success {
		return protocol.Errorf(protocol.ErrInvalidArgument, "pi set_model %q failed: %s", model, resp.Error)
	}

	levels, _ := s.getAvailableThinkingLevels(ctx)
	state, err := s.getState(ctx)
	if err != nil {
		return s.classifyErr(err)
	}
	if actual := formatPiModelID(state.Model); actual != provider+"/"+modelID {
		return protocol.Errorf(protocol.ErrDriverUnavailable,
			"pi reported model %q after set_model %q", actual, provider+"/"+modelID)
	}
	s.updateStateOptions(state)
	if len(levels) > 0 {
		s.updateThinkingChoices(levels, state.ThinkingLevel)
	}
	return nil
}

// SetThinking updates the Pi session's thinking level, checking authoritative
// available levels and verifying via get_state that Pi did not clamp the value.
func (s *PiSession) SetThinking(ctx context.Context, level string) error {
	level = strings.ToLower(strings.TrimSpace(level))
	if level == "" {
		return nil
	}
	if levels, err := s.getAvailableThinkingLevels(ctx); err == nil && len(levels) > 0 {
		s.updateThinkingChoices(levels, "")
		if !slices.Contains(levels, level) {
			return protocol.Errorf(protocol.ErrInvalidArgument,
				"thinking level %q is not supported by active pi model (supported: %s)",
				level, strings.Join(levels, ", "))
		}
	}
	resp, err := s.callRPC(ctx, map[string]any{"type": "set_thinking_level", "level": level})
	if err != nil {
		return s.classifyErr(err)
	}
	if !resp.Success {
		return protocol.Errorf(protocol.ErrInvalidArgument, "pi set_thinking_level %q failed: %s", level, resp.Error)
	}
	state, err := s.getState(ctx)
	if err != nil {
		return s.classifyErr(err)
	}
	s.updateStateOptions(state)
	if !strings.EqualFold(strings.TrimSpace(state.ThinkingLevel), level) {
		return protocol.Errorf(protocol.ErrDriverUnavailable,
			"pi clamped thinking level to %q after requesting %q", state.ThinkingLevel, level)
	}
	return nil
}

// Prompt sends one prompt turn and waits until Pi emits `agent_settled`.
// If cancellation occurs and Pi does not settle cleanly, the session is closed
// so a subsequent Prompt can never consume a stale `agent_settled` from a prior turn.
func (s *PiSession) Prompt(ctx context.Context, text string) (PromptResult, error) {
	s.promptMu.Lock()
	defer s.promptMu.Unlock()

	select {
	case <-s.done:
		return PromptResult{}, s.classifyErr(io.EOF)
	default:
	}

	turn := newPiTurnState()
	s.mu.Lock()
	s.activeTurn = turn
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.activeTurn == turn {
			s.activeTurn = nil
		}
		s.mu.Unlock()
	}()

	abortAndDrain := func() {
		s.cancelAllPermissions()
		abortCtx, cancel := context.WithTimeout(context.Background(), min(s.commandTimeout, 3*time.Second))
		_, abortErr := s.callRPC(abortCtx, map[string]any{"type": "abort"})
		cancel()
		if abortErr != nil {
			_ = s.Close()
			return
		}
		select {
		case <-turn.settled:
		case <-s.done:
		case <-time.After(min(s.commandTimeout, 2*time.Second)):
			// Could not confirm the aborted turn settled; tear down the process
			// so late events cannot be misattributed to a future Prompt.
			_ = s.Close()
		}
	}

	resp, err := s.callRPC(ctx, map[string]any{"type": "prompt", "message": text})
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			abortAndDrain()
		}
		return PromptResult{}, s.classifyErr(err)
	}
	if !resp.Success {
		return PromptResult{}, s.classifyErr(errors.New(resp.Error))
	}
	var promptData struct {
		Disposition string `json:"disposition"`
	}
	_ = json.Unmarshal(resp.Data, &promptData)
	if promptData.Disposition == "handled" {
		return PromptResult{}, s.classifyErr(errors.New("pi prompt was handled without starting a model run"))
	}

	select {
	case <-turn.settled:
	case <-s.done:
		return PromptResult{Text: turn.resultText()}, s.classifyErr(io.EOF)
	case <-ctx.Done():
		abortAndDrain()
		return PromptResult{Text: turn.resultText()}, s.classifyErr(ctx.Err())
	}

	turn.mu.Lock()
	aborted, stopReason, finalErr := turn.aborted, turn.finalStopReason, turn.finalError
	turn.mu.Unlock()
	outText := turn.resultText()

	if aborted {
		return PromptResult{Text: outText}, s.classifyErr(context.Canceled)
	}
	if stopReason == "error" || stopReason == "aborted" {
		msg := cmp.Or(finalErr, fmt.Sprintf("pi assistant turn ended with stopReason=%q", stopReason))
		return PromptResult{Text: outText}, s.classifyErr(errors.New(msg))
	}
	return PromptResult{StopReason: cmp.Or(stopReason, "end_turn"), Text: outText}, nil
}

func (t *piTurnState) resultText() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hasFinalText {
		return t.finalText
	}
	return t.deltaBuf.String()
}

// Cancel aborts any active prompt and cancels pending permission prompts with
// a bounded deadline even if the caller passes context.Background().
func (s *PiSession) Cancel(ctx context.Context) error {
	s.cancelAllPermissions()
	cancelCtx, cancel := s.withCommandDeadline(ctx, min(s.commandTimeout, defaultPiCancelTimeout))
	defer cancel()
	if _, err := s.callRPC(cancelCtx, map[string]any{"type": "abort"}); err != nil && !errors.Is(err, io.EOF) {
		return s.classifyErr(err)
	}
	return nil
}

// Close gracefully terminates the Pi RPC process and cleans up its isolated
// PI_CODING_AGENT_DIR.
func (s *PiSession) Close() error {
	return s.close(func() {
		<-s.done
		if s.isolatedDir != "" {
			_ = os.RemoveAll(s.isolatedDir)
		}
	})
}

// readLoop strictly splits stdout on LF (0x0A) only, accepting optional CR and
// arbitrarily large lines without splitting on Unicode U+2028/U+2029.
func (s *PiSession) readLoop() {
	defer func() {
		s.cancelAllPermissions()
		s.pendingMu.Lock()
		for _, ch := range s.pending {
			close(ch)
		}
		clear(s.pending)
		s.pendingMu.Unlock()
		close(s.done)
	}()

	reader := bufio.NewReaderSize(s.transport.Stdout(), 64*1024)
	for {
		line, err := reader.ReadBytes('\n')
		if len(line) > 0 {
			s.handleRawLine(line)
		}
		if err != nil {
			return
		}
	}
}

func (s *PiSession) handleRawLine(line []byte) {
	var envelope struct {
		Type string `json:"type"`
	}
	if json.Unmarshal(line, &envelope) != nil {
		return
	}

	switch envelope.Type {
	case "response":
		var resp piRPCResponse
		if json.Unmarshal(line, &resp) != nil || resp.ID == "" {
			return
		}
		s.pendingMu.Lock()
		ch, ok := s.pending[resp.ID]
		if ok {
			delete(s.pending, resp.ID)
		}
		s.pendingMu.Unlock()
		if ok {
			ch <- resp
		}
	case "extension_ui_request":
		var req piExtensionUIRequest
		if json.Unmarshal(line, &req) == nil {
			s.handleExtensionUIRequest(req)
		}
	default:
		s.handleSessionEvent(line, envelope.Type)
	}
}

func (s *PiSession) handleExtensionUIRequest(req piExtensionUIRequest) {
	switch req.Method {
	case "notify":
		var marker struct {
			Kind  string `json:"kind"`
			Nonce string `json:"nonce"`
		}
		if json.Unmarshal([]byte(req.Message), &marker) == nil && marker.Kind == "swarx_pi_bridge_ready" {
			if s.needsBridge && marker.Nonce != "" && marker.Nonce == s.bridgeNonce {
				s.bridgeReadyOnce.Do(func() { close(s.bridgeReadyCh) })
			}
			return
		}
		if req.NotifyType == "warning" || req.NotifyType == "error" {
			s.recordWarning(s.NativeSessionID(), req.Message)
		}
	case "confirm":
		if req.Title == "swarx_pi_perm" {
			go s.handlePermissionRequest(req)
			return
		}
		fallthrough
	case "select", "input", "editor":
		// Interactive dialogs outside our permission bridge fail closed.
		go s.sendExtensionUIResponse(req.ID, PermissionCancelled)
	}
}

func (s *PiSession) sendExtensionUIResponse(id string, outcome PermissionOutcome) {
	resp := map[string]any{"type": "extension_ui_response", "id": id}
	if outcome == PermissionCancelled {
		resp["cancelled"] = true
	} else {
		resp["confirmed"] = outcome == PermissionAllowOnce || outcome == PermissionAllowAlways
	}
	ctx, cancel := context.WithTimeout(s.sessionCtx, 2*time.Second)
	defer cancel()
	_ = s.enqueueJSONLine(ctx, resp)
}

func (s *PiSession) handlePermissionRequest(req piExtensionUIRequest) {
	var payload piPermPayload
	if !s.needsBridge || s.onPermission == nil || json.Unmarshal([]byte(req.Message), &payload) != nil ||
		payload.Nonce == "" || payload.Nonce != s.bridgeNonce {
		s.sendExtensionUIResponse(req.ID, PermissionRejectOnce)
		return
	}

	norm, valid := normalizePiToolCallStrict(payload.ToolCallID, payload.ToolName, payload.Input, cmp.Or(strings.TrimSpace(payload.Cwd), s.cwd))
	if !valid {
		s.sendExtensionUIResponse(req.ID, PermissionRejectOnce)
		return
	}

	pctx, release := s.withPermCancel(s.sessionCtx, req.ID)
	defer release()

	res, err := s.onPermission(pctx, PermissionPrompt{
		SessionID:  s.NativeSessionID(),
		ToolCallID: payload.ToolCallID,
		Driver:     s.driverName,
		Normalized: norm,
		Options: []PermissionOptionView{
			{OptionID: "allow", Kind: "allow_once", Name: "Allow"},
			{OptionID: "reject", Kind: "reject_once", Name: "Block"},
		},
	})
	if err != nil {
		s.sendExtensionUIResponse(req.ID, PermissionRejectOnce)
		return
	}
	s.sendExtensionUIResponse(req.ID, res.Outcome)
}

func (s *PiSession) currentTurn() *piTurnState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.activeTurn
}

type piToolEvent struct {
	ToolCallID    string          `json:"toolCallId"`
	ToolName      string          `json:"toolName"`
	Args          map[string]any  `json:"args"`
	PartialResult json.RawMessage `json:"partialResult"`
	Result        json.RawMessage `json:"result"`
	IsError       bool            `json:"isError"`
}

func (s *PiSession) emitToolEvent(evType string, raw []byte, sid string, now time.Time) {
	var ev piToolEvent
	if json.Unmarshal(raw, &ev) != nil {
		return
	}
	typ, status, out := EventToolCallUpdate, "in_progress", ev.PartialResult
	switch evType {
	case "tool_execution_start":
		typ, out = EventToolCall, nil
	case "tool_execution_end":
		ev.Args, out, status = nil, ev.Result, "completed"
		if ev.IsError {
			status = "failed"
		}
	}
	norm := NormalizePiToolCall(ev.ToolCallID, ev.ToolName, ev.Args, s.cwd)
	s.emit(Event{Type: typ, SessionID: sid, Timestamp: now, ToolCall: &norm, ToolStatus: status, RawOutput: out})
}

func (s *PiSession) handleSessionEvent(raw []byte, evType string) {
	now := time.Now().UTC()
	sid := s.NativeSessionID()

	switch evType {
	case "message_update":
		var ev struct {
			AssistantMessageEvent struct {
				Type  string `json:"type"`
				Delta string `json:"delta"`
			} `json:"assistantMessageEvent"`
		}
		if json.Unmarshal(raw, &ev) != nil || ev.AssistantMessageEvent.Delta == "" {
			return
		}
		delta := ev.AssistantMessageEvent.Delta
		chunk := Event{SessionID: sid, Timestamp: now, Text: delta}
		switch ev.AssistantMessageEvent.Type {
		case "text_delta":
			chunk.Type = EventMessageChunk
			if turn := s.currentTurn(); turn != nil {
				turn.mu.Lock()
				turn.deltaBuf.WriteString(delta)
				turn.mu.Unlock()
			}
		case "thinking_delta":
			chunk.Type = EventThoughtChunk
		default:
			return
		}
		s.emit(chunk)

	case "message_end":
		var ev struct {
			Message struct {
				Role         string `json:"role"`
				StopReason   string `json:"stopReason"`
				ErrorMessage string `json:"errorMessage"`
				Content      []struct {
					Type string `json:"type"`
					Text string `json:"text"`
				} `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(raw, &ev) != nil || ev.Message.Role != "assistant" {
			return
		}
		var parts []string
		for _, block := range ev.Message.Content {
			if block.Type == "text" && block.Text != "" {
				parts = append(parts, block.Text)
			}
		}
		if turn := s.currentTurn(); turn != nil {
			turn.mu.Lock()
			turn.finalStopReason = strings.TrimSpace(ev.Message.StopReason)
			turn.finalError = strings.TrimSpace(ev.Message.ErrorMessage)
			if len(parts) > 0 {
				turn.finalText = strings.Join(parts, "\n")
				turn.hasFinalText = true
			}
			turn.mu.Unlock()
		}

	case "tool_execution_start", "tool_execution_update", "tool_execution_end":
		s.emitToolEvent(evType, raw, sid, now)

	case "auto_retry_start":
		var ev struct {
			Attempt      int    `json:"attempt"`
			MaxAttempts  int    `json:"maxAttempts"`
			ErrorMessage string `json:"errorMessage"`
		}
		if json.Unmarshal(raw, &ev) == nil {
			s.recordWarning(sid, fmt.Sprintf("pi auto-retry %d/%d: %s", ev.Attempt, ev.MaxAttempts, ev.ErrorMessage))
		}

	case "auto_retry_end":
		var ev struct {
			Success    bool   `json:"success"`
			FinalError string `json:"finalError"`
		}
		if json.Unmarshal(raw, &ev) == nil && !ev.Success && ev.FinalError != "" {
			if turn := s.currentTurn(); turn != nil {
				turn.mu.Lock()
				turn.finalError = cmp.Or(turn.finalError, ev.FinalError)
				turn.finalStopReason = cmp.Or(turn.finalStopReason, "error")
				turn.mu.Unlock()
			}
		}

	case "extension_error":
		var ev struct {
			ExtensionPath string `json:"extensionPath"`
			Event         string `json:"event"`
			Error         string `json:"error"`
		}
		if json.Unmarshal(raw, &ev) == nil {
			msg := fmt.Sprintf("pi extension error (%s %s): %s", ev.ExtensionPath, ev.Event, ev.Error)
			s.recordWarning(sid, msg)
			if s.needsBridge && (ev.ExtensionPath == s.bridgePath || strings.Contains(ev.ExtensionPath, "swarx-pi-bridge.js")) {
				select {
				case s.bridgeErrCh <- protocol.NewError(protocol.ErrDriverUnavailable, msg):
				default:
				}
			}
		}

	case "agent_settled":
		var ev struct {
			Aborted bool `json:"aborted"`
		}
		_ = json.Unmarshal(raw, &ev)
		if turn := s.currentTurn(); turn != nil {
			turn.markSettled(ev.Aborted)
		}
	}
}
