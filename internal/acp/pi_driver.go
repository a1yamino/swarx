package acp

import (
	"bufio"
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

	"github.com/a1yamino/swarx/internal/protocol"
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

// WithPiLookPath overrides PATH lookup for resolving the `pi` executable.
func WithPiLookPath(fn LookPathFunc) PiDriverOption {
	return func(d *PiDriver) {
		d.lookPath = fn
	}
}

// WithPiTransportFactory overrides subprocess spawning with a custom Transport
// factory for in-process testing.
func WithPiTransportFactory(fn TransportFactory) PiDriverOption {
	return func(d *PiDriver) {
		d.transportFactory = fn
	}
}

// WithPiSessionDir configures the default directory where Pi worker sessions
// are persisted.
func WithPiSessionDir(dir string) PiDriverOption {
	return func(d *PiDriver) {
		d.sessionDir = strings.TrimSpace(dir)
	}
}

// WithPiSourceAgentDir overrides the user's ~/.pi/agent directory used as the
// read-only source for auth.json, models.json, models-store.json, and default
// model/thinking settings when constructing an isolated PI_CODING_AGENT_DIR.
func WithPiSourceAgentDir(dir string) PiDriverOption {
	return func(d *PiDriver) {
		d.sourceAgentDir = strings.TrimSpace(dir)
	}
}

// WithPiBridgeReadyTimeout overrides how long Open waits for the embedded
// Swarx Pi bridge extension to emit its ready handshake.
func WithPiBridgeReadyTimeout(timeout time.Duration) PiDriverOption {
	return func(d *PiDriver) {
		if timeout > 0 {
			d.bridgeReadyTimeout = timeout
		}
	}
}

// WithPiCommandTimeout overrides the default per-command RPC timeout used when
// callers pass a context without a deadline.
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

	var sessionDir string
	var resumeFile string
	var expectedResumeUUID string
	if !isProbe {
		sessionDir = strings.TrimSpace(spec.Env["SWARX_PI_SESSION_DIR"])
		if sessionDir == "" {
			sessionDir = d.sessionDir
		}
		if sessionDir == "" {
			sessionDir = filepath.Join(isolatedDir, "sessions")
		}
		if err := os.MkdirAll(sessionDir, 0o700); err != nil {
			return nil, ClassifyError(d.Name(), fmt.Errorf("create pi session dir: %w", err), "")
		}
		if resumeID != "" && d.transportFactory == nil {
			foundFile, foundUUID, err := resolvePiResumeSessionFile(sessionDir, resumeID, spec.Cwd)
			if err != nil {
				return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "pi session %q cannot be resumed: %v", resumeID, err).
					WithDetails(map[string]any{"driver": d.Name(), "resume_unsupported": true})
			}
			resumeFile = foundFile
			expectedResumeUUID = foundUUID
		} else if resumeID != "" {
			// In-process transport tests may pass either a managed session file or UUID.
			if foundFile, foundUUID, err := resolvePiResumeSessionFile(sessionDir, resumeID, spec.Cwd); err == nil {
				resumeFile = foundFile
				expectedResumeUUID = foundUUID
			} else if filepath.IsAbs(resumeID) {
				return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "pi session %q cannot be resumed: %v", resumeID, err).
					WithDetails(map[string]any{"driver": d.Name(), "resume_unsupported": true})
			} else {
				resumeFile = resumeID
				expectedResumeUUID = resumeID
			}
		}
	}

	args := buildPiArgs(isProbe, needsBridge, sessionDir, bridgePath, resumeFile)

	childEnv := make(map[string]string, len(spec.Env)+3)
	maps.Copy(childEnv, spec.Env)
	childEnv["PI_CODING_AGENT_DIR"] = isolatedDir
	if needsBridge {
		childEnv["SWARX_PI_BRIDGE_CONFIG"] = bridgeCfgPath
	}

	var transport Transport
	if d.transportFactory != nil {
		specCopy := spec
		specCopy.Env = childEnv
		transport, err = d.transportFactory(ctx, specCopy)
		if err != nil {
			return nil, ClassifyError(d.Name(), err, "")
		}
	} else {
		lp := d.lookPath
		if lp == nil {
			lp = exec.LookPath
		}
		bin, lpErr := lp("pi")
		if lpErr != nil {
			return nil, protocol.WrapError(protocol.ErrDriverUnavailable, `pi binary not found in PATH`, lpErr)
		}
		transport, err = startProcessTransport(CommandSpec{
			Binary: bin,
			Args:   args,
		}, spec.Cwd, childEnv)
		if err != nil {
			return nil, ClassifyError(d.Name(), err, "")
		}
	}

	cmdTimeout := d.commandTimeout
	if cmdTimeout <= 0 {
		cmdTimeout = defaultPiRPCCommandTimeout
	}

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	s := &PiSession{
		driverName:     d.Name(),
		transport:      transport,
		cwd:            spec.Cwd,
		isolatedDir:    isolatedDir,
		bridgePath:     bridgePath,
		bridgeNonce:    bridgeNonce,
		needsBridge:    needsBridge,
		commandTimeout: cmdTimeout,
		onEvent:        spec.OnEvent,
		onPermission:   spec.OnPermission,
		sessionCtx:     sessionCtx,
		sessionCancel:  sessionCancel,
		writeCh:        make(chan []byte, 64),
		pending:        make(map[string]chan piRPCResponse),
		permCancels:    make(map[string]context.CancelFunc),
		bridgeReadyCh:  make(chan struct{}),
		bridgeErrCh:    make(chan error, 1),
		done:           make(chan struct{}),
		caps:           SessionCapabilities{LoadSession: true, ResumeSession: true, AgentName: protocol.AgentPi},
	}
	cleanupIsolated = false // owned by PiSession.Close now

	go s.writeLoop()
	go s.readLoop()

	fail := func(cause error) (Session, error) {
		_ = s.Close()
		return nil, ClassifyError(d.Name(), cause, transport.Stderr())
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
	thinkingLevels, err := s.getAvailableThinkingLevels(ctx)
	if err != nil {
		thinkingLevels = nil
	}
	s.setCatalogSnapshot(state, models, thinkingLevels)

	if resumeID == "" && spec.OnNewSessionConfig != nil {
		if err := spec.OnNewSessionConfig(s.ConfigOptions()); err != nil {
			return fail(err)
		}
	}

	// Apply requested model / thinking. When omitted, preserve Pi's own defaults (L1).
	// Avoid redundant set_model when the session is already on the requested model
	// because Pi's set_model recalculates thinking level and would clobber resumed history.
	foregroundModel := strings.TrimSpace(spec.ForegroundModel)
	requestedModel := strings.TrimSpace(spec.Model)
	if foregroundModel != "" {
		requestedModel = foregroundModel
	}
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
			actualModel := formatPiModelID(finalState.Model)
			if actualModel != requestedModel {
				return fail(protocol.Errorf(protocol.ErrDriverUnavailable,
					"driver reported model %q after selecting %q", actualModel, requestedModel))
			}
		}
		if requestedThinking != "" {
			if !strings.EqualFold(strings.TrimSpace(finalState.ThinkingLevel), requestedThinking) {
				return fail(protocol.Errorf(protocol.ErrDriverUnavailable,
					"driver reported thinking %q after selecting %q", finalState.ThinkingLevel, requestedThinking))
			}
		}
	}

	return s, nil
}

func buildPiArgs(isProbe, needsBridge bool, sessionDir, bridgePath, resumeFile string) []string {
	if isProbe {
		return []string{"--mode", "rpc", "--no-session", "--no-extensions", "--no-approve", "--offline"}
	}
	args := []string{
		"--mode", "rpc",
		"--no-extensions",
		"--no-approve",
		"--session-dir", sessionDir,
	}
	if needsBridge {
		args = append(args, "-e", "builtin:mcp", "-e", bridgePath)
	}
	if resumeFile != "" {
		args = append(args, "--session", resumeFile)
	}
	return args
}

func (d *PiDriver) prepareIsolatedAgentDir(spec SessionSpec, needsBridge bool) (dir, bridgePath, cfgPath, nonce string, err error) {
	isolatedDir, err := os.MkdirTemp("", "swarx-pi-agent-*")
	if err != nil {
		return "", "", "", "", fmt.Errorf("create isolated pi agent dir: %w", err)
	}
	if err := os.Chmod(isolatedDir, 0o700); err != nil {
		_ = os.RemoveAll(isolatedDir)
		return "", "", "", "", fmt.Errorf("chmod isolated pi agent dir: %w", err)
	}

	sourceDir := d.sourceAgentDir
	if sourceDir == "" {
		sourceDir = strings.TrimSpace(spec.Env["PI_CODING_AGENT_DIR"])
	}
	if sourceDir == "" {
		sourceDir = strings.TrimSpace(os.Getenv("PI_CODING_AGENT_DIR"))
	}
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
				_ = os.Symlink(src, filepath.Join(isolatedDir, name))
			}
		}
		// Copy only safe default model/thinking settings from settings.json, including per-model thinking defaults.
		srcSettings := filepath.Join(sourceDir, "settings.json")
		if raw, readErr := os.ReadFile(srcSettings); readErr == nil {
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
						_ = os.WriteFile(filepath.Join(isolatedDir, "settings.json"), encoded, 0o600)
					}
				}
			}
		}
	}

	if !needsBridge {
		return isolatedDir, "", "", "", nil
	}

	nonce, err = randomHexNonce(16)
	if err != nil {
		_ = os.RemoveAll(isolatedDir)
		return "", "", "", "", fmt.Errorf("generate pi bridge nonce: %w", err)
	}

	bridgePath = filepath.Join(isolatedDir, "swarx-pi-bridge.js")
	if err := os.WriteFile(bridgePath, piBridgeScript, 0o600); err != nil {
		_ = os.RemoveAll(isolatedDir)
		return "", "", "", "", fmt.Errorf("write pi bridge script: %w", err)
	}

	type bridgeMCPServer struct {
		Name        string            `json:"name"`
		Command     string            `json:"command"`
		Args        []string          `json:"args,omitempty"`
		Env         map[string]string `json:"env,omitempty"`
		Description string            `json:"description,omitempty"`
	}
	servers := make([]bridgeMCPServer, 0, len(spec.MCPServers))
	for _, srv := range spec.MCPServers {
		servers = append(servers, bridgeMCPServer{
			Name:        srv.Name,
			Command:     srv.Command,
			Args:        append([]string(nil), srv.Args...),
			Env:         cloneStringMap(srv.Env),
			Description: "Swarx worker coordination MCP server",
		})
	}
	cfgPayload := struct {
		Nonce      string            `json:"nonce"`
		MCPServers []bridgeMCPServer `json:"mcpServers,omitempty"`
	}{
		Nonce:      nonce,
		MCPServers: servers,
	}
	rawCfg, err := json.Marshal(cfgPayload)
	if err != nil {
		_ = os.RemoveAll(isolatedDir)
		return "", "", "", "", fmt.Errorf("marshal pi bridge config: %w", err)
	}
	cfgPath = filepath.Join(isolatedDir, "swarx-bridge-config.json")
	if err := os.WriteFile(cfgPath, rawCfg, 0o600); err != nil {
		_ = os.RemoveAll(isolatedDir)
		return "", "", "", "", fmt.Errorf("write pi bridge config: %w", err)
	}

	return isolatedDir, bridgePath, cfgPath, nonce, nil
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
	realRoot := canonicalPath(rootDir)
	realTarget := canonicalPath(targetPath)
	rel, err := filepath.Rel(realRoot, realTarget)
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
	return piTranscriptMeta{
		ID:       strings.TrimSpace(hdr.ID),
		Cwd:      strings.TrimSpace(hdr.Cwd),
		Messages: msgCount,
	}, nil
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
	checkMeta := func(path string, wantUUID string) (string, error) {
		if !pathWithinDir(sessionDir, path) {
			return "", fmt.Errorf("session file %q is outside managed session dir", path)
		}
		meta, err := inspectPiSessionFile(path)
		if err != nil {
			return "", err
		}
		if meta.ID != wantUUID {
			return "", fmt.Errorf("session file id %q does not match %q", meta.ID, wantUUID)
		}
		if meta.Cwd == "" {
			return "", errors.New("session header missing cwd")
		}
		if wantCwd != "" && canonicalPath(meta.Cwd) != wantCwd {
			return "", fmt.Errorf("session file cwd %q does not match workspace %q", meta.Cwd, wantCwd)
		}
		if meta.Messages == 0 {
			return "", errors.New("session transcript contains no message history")
		}
		return meta.ID, nil
	}

	var matchedPath string
	var matchedUUID string
	_ = filepath.WalkDir(sessionDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".jsonl") {
			return nil
		}
		if uuid, verr := checkMeta(path, resumeID); verr == nil {
			matchedPath = path
			matchedUUID = uuid
			return filepath.SkipAll
		}
		return nil
	})
	if matchedPath == "" {
		return "", "", fmt.Errorf("no valid session transcript found for %q in %q", resumeID, sessionDir)
	}
	return matchedPath, matchedUUID, nil
}

func piResumeMatches(wantUUID, wantFile string, state piState) bool {
	if wantUUID == "" || strings.TrimSpace(state.SessionID) != wantUUID {
		return false
	}
	if wantFile != "" && filepath.IsAbs(wantFile) {
		if strings.TrimSpace(state.SessionFile) == "" {
			return false
		}
		if canonicalPath(wantFile) != canonicalPath(state.SessionFile) {
			return false
		}
	}
	return true
}

// PiSession is a live Session connected to a `pi --mode rpc` child process.
type PiSession struct {
	driverName     string
	transport      Transport
	cwd            string
	isolatedDir    string
	bridgePath     string
	bridgeNonce    string
	needsBridge    bool
	commandTimeout time.Duration
	onEvent        EventHandler
	onPermission   PermissionHandler
	caps           SessionCapabilities

	sessionCtx    context.Context
	sessionCancel context.CancelFunc

	writeCh  chan []byte
	promptMu sync.Mutex
	reqSeq   atomic.Uint64

	pendingMu sync.Mutex
	pending   map[string]chan piRPCResponse

	mu            sync.RWMutex
	nativeID      string
	sessionFile   string
	sessionUUID   string
	configOptions []ConfigOption
	piModels      []piModelInfo
	warnings      []string
	activeTurn    *piTurnState

	permMu      sync.Mutex
	permCancels map[string]context.CancelFunc

	bridgeReadyOnce sync.Once
	bridgeReadyCh   chan struct{}
	bridgeErrCh     chan error

	closeOnce sync.Once
	done      chan struct{}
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

func newPiTurnState() *piTurnState {
	return &piTurnState{
		settled: make(chan struct{}),
	}
}

func (t *piTurnState) markSettled(aborted bool) {
	t.mu.Lock()
	if aborted {
		t.aborted = true
	}
	t.mu.Unlock()
	t.settleOnce.Do(func() {
		close(t.settled)
	})
}

func (s *PiSession) DriverName() string                { return s.driverName }
func (s *PiSession) Capabilities() SessionCapabilities { return s.caps }
func (s *PiSession) Done() <-chan struct{}             { return s.done }

func (s *PiSession) NativeSessionID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.nativeID
}

func (s *PiSession) setNativeSessionID(state piState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sessionFile = strings.TrimSpace(state.SessionFile)
	s.sessionUUID = strings.TrimSpace(state.SessionID)
	// Prefer immutable session UUID so resume strictly validates inside managed sessionDir.
	if s.sessionUUID != "" {
		s.nativeID = s.sessionUUID
	} else {
		s.nativeID = s.sessionFile
	}
}

func (s *PiSession) ConfigOptions() []ConfigOption {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ConfigOption, len(s.configOptions))
	for i, opt := range s.configOptions {
		copied := opt
		if len(opt.Choices) > 0 {
			copied.Choices = make([]ConfigChoice, len(opt.Choices))
			for j, ch := range opt.Choices {
				copied.Choices[j] = ch
				if len(ch.ThinkingLevels) > 0 {
					copied.Choices[j].ThinkingLevels = append([]string(nil), ch.ThinkingLevels...)
				}
			}
		}
		out[i] = copied
	}
	return out
}

func (s *PiSession) Warnings() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.warnings))
	copy(out, s.warnings)
	return out
}

func (s *PiSession) addWarning(msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	s.mu.Lock()
	s.warnings = append(s.warnings, msg)
	s.mu.Unlock()
	s.emitEvent(Event{
		Type:      EventWarning,
		SessionID: s.NativeSessionID(),
		Timestamp: time.Now().UTC(),
		Warning:   msg,
	})
}

func (s *PiSession) emitEvent(ev Event) {
	if s.onEvent == nil {
		return
	}
	s.onEvent(ev)
}

func (s *PiSession) waitBridgeReady(ctx context.Context, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = defaultPiBridgeReadyTimeout
	}
	timer := time.NewTimer(timeout)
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

func (s *PiSession) getState(ctx context.Context) (piState, error) {
	resp, err := s.callRPC(ctx, map[string]any{"type": "get_state"})
	if err != nil {
		return piState{}, err
	}
	if !resp.Success {
		return piState{}, fmt.Errorf("pi get_state failed: %s", resp.Error)
	}
	var st piState
	if err := json.Unmarshal(resp.Data, &st); err != nil {
		return piState{}, fmt.Errorf("decode pi get_state: %w", err)
	}
	return st, nil
}

func (s *PiSession) getAvailableModels(ctx context.Context) ([]piModelInfo, error) {
	resp, err := s.callRPC(ctx, map[string]any{"type": "get_available_models"})
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("pi get_available_models failed: %s", resp.Error)
	}
	var data struct {
		Models []piModelInfo `json:"models"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		return nil, fmt.Errorf("decode pi get_available_models: %w", err)
	}
	return data.Models, nil
}

func (s *PiSession) getAvailableThinkingLevels(ctx context.Context) ([]string, error) {
	resp, err := s.callRPC(ctx, map[string]any{"type": "get_available_thinking_levels"})
	if err != nil {
		return nil, err
	}
	if !resp.Success {
		return nil, fmt.Errorf("pi get_available_thinking_levels failed: %s", resp.Error)
	}
	var data struct {
		Levels []string `json:"levels"`
	}
	if err := json.Unmarshal(resp.Data, &data); err != nil {
		return nil, fmt.Errorf("decode pi get_available_thinking_levels: %w", err)
	}
	return data.Levels, nil
}

func (s *PiSession) setCatalogSnapshot(state piState, models []piModelInfo, thinkingLevels []string) {
	modelChoices := make([]ConfigChoice, 0, len(models))
	for _, m := range models {
		fullID := formatPiModelID(&m)
		if fullID == "" {
			continue
		}
		displayName := strings.TrimSpace(m.Name)
		if displayName == "" {
			displayName = fullID
		}
		modelChoices = append(modelChoices, ConfigChoice{
			Value:          fullID,
			Name:           displayName,
			Group:          m.Provider,
			ThinkingLevels: derivePiModelThinkingLevels(m),
		})
	}

	curModel := formatPiModelID(state.Model)
	if len(thinkingLevels) == 0 && state.Model != nil {
		thinkingLevels = derivePiModelThinkingLevels(*state.Model)
	}
	thinkingChoices := make([]ConfigChoice, 0, len(thinkingLevels))
	for _, lvl := range thinkingLevels {
		lvl = strings.TrimSpace(lvl)
		if lvl == "" {
			continue
		}
		thinkingChoices = append(thinkingChoices, ConfigChoice{
			Value: lvl,
			Name:  lvl,
		})
	}

	opts := []ConfigOption{
		{
			ID:           "model",
			Name:         "Model",
			Category:     "model",
			CurrentValue: curModel,
			Choices:      modelChoices,
		},
		{
			ID:           "thought_level",
			Name:         "Thinking Level",
			Category:     "thought_level",
			CurrentValue: strings.TrimSpace(state.ThinkingLevel),
			Choices:      thinkingChoices,
		},
	}

	s.mu.Lock()
	s.piModels = append([]piModelInfo(nil), models...)
	s.configOptions = opts
	s.mu.Unlock()
}

func (s *PiSession) updateStateOptions(state piState) {
	curModel := formatPiModelID(state.Model)
	curThinking := strings.TrimSpace(state.ThinkingLevel)
	s.mu.Lock()
	for i := range s.configOptions {
		switch s.configOptions[i].Category {
		case "model":
			s.configOptions[i].CurrentValue = curModel
		case "thought_level":
			s.configOptions[i].CurrentValue = curThinking
		}
	}
	s.mu.Unlock()
}

func (s *PiSession) updateThinkingChoices(levels []string, current string) {
	choices := make([]ConfigChoice, 0, len(levels))
	for _, lvl := range levels {
		lvl = strings.TrimSpace(lvl)
		if lvl == "" {
			continue
		}
		choices = append(choices, ConfigChoice{Value: lvl, Name: lvl})
	}
	s.mu.Lock()
	for i := range s.configOptions {
		if s.configOptions[i].Category == "thought_level" {
			s.configOptions[i].Choices = choices
			if current != "" {
				s.configOptions[i].CurrentValue = current
			}
		}
	}
	s.mu.Unlock()
}

func formatPiModelID(m *piModelInfo) string {
	if m == nil {
		return ""
	}
	provider := strings.TrimSpace(m.Provider)
	id := strings.TrimSpace(m.ID)
	if id == "" {
		return ""
	}
	if provider == "" {
		return id
	}
	return provider + "/" + id
}

func splitPiModelID(full string) (provider, modelID string, err error) {
	full = strings.TrimSpace(full)
	if full == "" {
		return "", "", protocol.NewError(protocol.ErrInvalidArgument, "pi model id is required")
	}
	provider, modelID, ok := strings.Cut(full, "/")
	provider = strings.TrimSpace(provider)
	modelID = strings.TrimSpace(modelID)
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
		mapped, exists := m.ThinkingLevelMap[lvl]
		if exists {
			if mapped != nil && strings.TrimSpace(*mapped) != "" {
				levels = append(levels, lvl)
			}
			continue
		}
		if slices.Contains(baseOrder, lvl) {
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
	resp, err := s.callRPC(ctx, map[string]any{
		"type":     "set_model",
		"provider": provider,
		"modelId":  modelID,
	})
	if err != nil {
		return ClassifyError(s.driverName, err, s.transport.Stderr())
	}
	if !resp.Success {
		return protocol.Errorf(protocol.ErrInvalidArgument, "pi set_model %q failed: %s", model, resp.Error)
	}

	levels, _ := s.getAvailableThinkingLevels(ctx)
	state, err := s.getState(ctx)
	if err != nil {
		return ClassifyError(s.driverName, err, s.transport.Stderr())
	}
	actual := formatPiModelID(state.Model)
	if actual != provider+"/"+modelID {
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
	levels, err := s.getAvailableThinkingLevels(ctx)
	if err == nil && len(levels) > 0 {
		s.updateThinkingChoices(levels, "")
		if !slices.Contains(levels, level) {
			return protocol.Errorf(protocol.ErrInvalidArgument,
				"thinking level %q is not supported by active pi model (supported: %s)",
				level, strings.Join(levels, ", "))
		}
	}
	resp, err := s.callRPC(ctx, map[string]any{
		"type":  "set_thinking_level",
		"level": level,
	})
	if err != nil {
		return ClassifyError(s.driverName, err, s.transport.Stderr())
	}
	if !resp.Success {
		return protocol.Errorf(protocol.ErrInvalidArgument, "pi set_thinking_level %q failed: %s", level, resp.Error)
	}
	state, err := s.getState(ctx)
	if err != nil {
		return ClassifyError(s.driverName, err, s.transport.Stderr())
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
		return PromptResult{}, ClassifyError(s.driverName, io.EOF, s.transport.Stderr())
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
		abortTimeout := min(s.commandTimeout, 3*time.Second)
		abortCtx, cancel := context.WithTimeout(context.Background(), abortTimeout)
		_, abortErr := s.callRPC(abortCtx, map[string]any{"type": "abort"})
		cancel()
		if abortErr != nil {
			_ = s.Close()
			return
		}
		drainTimeout := min(s.commandTimeout, 2*time.Second)
		select {
		case <-turn.settled:
		case <-s.done:
		case <-time.After(drainTimeout):
			// Could not confirm the aborted turn settled; tear down the process
			// so late events cannot be misattributed to a future Prompt.
			_ = s.Close()
		}
	}

	resp, err := s.callRPC(ctx, map[string]any{
		"type":    "prompt",
		"message": text,
	})
	if err != nil {
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			abortAndDrain()
		}
		return PromptResult{}, ClassifyError(s.driverName, err, s.transport.Stderr())
	}
	if !resp.Success {
		return PromptResult{}, ClassifyError(s.driverName, errors.New(resp.Error), s.transport.Stderr())
	}
	var promptData struct {
		Disposition string `json:"disposition"`
	}
	_ = json.Unmarshal(resp.Data, &promptData)
	if promptData.Disposition == "handled" {
		return PromptResult{}, ClassifyError(s.driverName, errors.New("pi prompt was handled without starting a model run"), s.transport.Stderr())
	}

	select {
	case <-turn.settled:
	case <-s.done:
		return PromptResult{Text: turn.resultText()}, ClassifyError(s.driverName, io.EOF, s.transport.Stderr())
	case <-ctx.Done():
		abortAndDrain()
		return PromptResult{Text: turn.resultText()}, ClassifyError(s.driverName, ctx.Err(), s.transport.Stderr())
	}

	turn.mu.Lock()
	aborted := turn.aborted
	stopReason := turn.finalStopReason
	finalErr := turn.finalError
	turn.mu.Unlock()
	outText := turn.resultText()

	if aborted {
		return PromptResult{Text: outText}, ClassifyError(s.driverName, context.Canceled, s.transport.Stderr())
	}
	if stopReason == "error" || stopReason == "aborted" {
		msg := finalErr
		if msg == "" {
			msg = fmt.Sprintf("pi assistant turn ended with stopReason=%q", stopReason)
		}
		return PromptResult{Text: outText}, ClassifyError(s.driverName, errors.New(msg), s.transport.Stderr())
	}
	if stopReason == "" {
		stopReason = "end_turn"
	}
	return PromptResult{
		StopReason: stopReason,
		Text:       outText,
	}, nil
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
	timeout := min(s.commandTimeout, defaultPiCancelTimeout)
	cancelCtx, cancel := s.withCommandDeadline(ctx, timeout)
	defer cancel()
	_, err := s.callRPC(cancelCtx, map[string]any{"type": "abort"})
	if err != nil && !errors.Is(err, io.EOF) {
		return ClassifyError(s.driverName, err, s.transport.Stderr())
	}
	return nil
}

// Close gracefully terminates the Pi RPC process and cleans up its isolated
// PI_CODING_AGENT_DIR.
func (s *PiSession) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.sessionCancel()
		s.cancelAllPermissions()
		closeErr = s.transport.Close()
		<-s.done
		if s.isolatedDir != "" {
			_ = os.RemoveAll(s.isolatedDir)
		}
	})
	return closeErr
}

func (s *PiSession) cancelAllPermissions() {
	s.permMu.Lock()
	for id, cancel := range s.permCancels {
		cancel()
		delete(s.permCancels, id)
	}
	s.permMu.Unlock()
}

// readLoop strictly splits stdout on LF (0x0A) only, accepting optional CR and
// arbitrarily large lines without splitting on Unicode U+2028/U+2029.
func (s *PiSession) readLoop() {
	defer func() {
		s.cancelAllPermissions()
		s.pendingMu.Lock()
		for id, ch := range s.pending {
			close(ch)
			delete(s.pending, id)
		}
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
	trimmed := strings.TrimRight(string(line), "\r\n")
	if strings.TrimSpace(trimmed) == "" {
		return
	}
	var envelope struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal([]byte(trimmed), &envelope); err != nil {
		return
	}

	switch envelope.Type {
	case "response":
		var resp piRPCResponse
		if json.Unmarshal([]byte(trimmed), &resp) != nil {
			return
		}
		if resp.ID == "" {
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
		if json.Unmarshal([]byte(trimmed), &req) != nil {
			return
		}
		s.handleExtensionUIRequest(req)
	default:
		s.handleSessionEvent([]byte(trimmed), envelope.Type)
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
				s.bridgeReadyOnce.Do(func() {
					close(s.bridgeReadyCh)
				})
			}
			return
		}
		if req.NotifyType == "warning" || req.NotifyType == "error" {
			s.addWarning(req.Message)
		}
	case "confirm":
		if req.Title == "swarx_pi_perm" {
			go s.handlePermissionRequest(req)
			return
		}
		// Any unexpected confirmation dialog fails closed.
		go s.sendExtensionUIResponse(map[string]any{
			"type":      "extension_ui_response",
			"id":        req.ID,
			"cancelled": true,
		})
	case "select", "input", "editor":
		// Interactive dialogs outside our permission bridge fail closed.
		go s.sendExtensionUIResponse(map[string]any{
			"type":      "extension_ui_response",
			"id":        req.ID,
			"cancelled": true,
		})
	}
}

func (s *PiSession) sendExtensionUIResponse(resp map[string]any) {
	ctx, cancel := context.WithTimeout(s.sessionCtx, 2*time.Second)
	defer cancel()
	_ = s.enqueueJSONLine(ctx, resp)
}

func (s *PiSession) handlePermissionRequest(req piExtensionUIRequest) {
	deny := func() {
		s.sendExtensionUIResponse(map[string]any{
			"type":      "extension_ui_response",
			"id":        req.ID,
			"confirmed": false,
		})
	}
	if !s.needsBridge || s.onPermission == nil {
		deny()
		return
	}
	var payload piPermPayload
	if err := json.Unmarshal([]byte(req.Message), &payload); err != nil {
		deny()
		return
	}
	if payload.Nonce == "" || payload.Nonce != s.bridgeNonce {
		deny()
		return
	}

	cwd := strings.TrimSpace(payload.Cwd)
	if cwd == "" {
		cwd = s.cwd
	}
	norm, valid := normalizePiToolCallStrict(payload.ToolCallID, payload.ToolName, payload.Input, cwd)
	if !valid {
		deny()
		return
	}

	pctx, cancel := context.WithCancel(s.sessionCtx)
	s.permMu.Lock()
	s.permCancels[req.ID] = cancel
	s.permMu.Unlock()
	defer func() {
		cancel()
		s.permMu.Lock()
		delete(s.permCancels, req.ID)
		s.permMu.Unlock()
	}()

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
		deny()
		return
	}
	switch res.Outcome {
	case PermissionAllowOnce, PermissionAllowAlways:
		s.sendExtensionUIResponse(map[string]any{
			"type":      "extension_ui_response",
			"id":        req.ID,
			"confirmed": true,
		})
	case PermissionCancelled:
		s.sendExtensionUIResponse(map[string]any{
			"type":      "extension_ui_response",
			"id":        req.ID,
			"cancelled": true,
		})
	default:
		deny()
	}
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
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		switch ev.AssistantMessageEvent.Type {
		case "text_delta":
			if ev.AssistantMessageEvent.Delta == "" {
				return
			}
			s.mu.RLock()
			turn := s.activeTurn
			s.mu.RUnlock()
			if turn != nil {
				turn.mu.Lock()
				turn.deltaBuf.WriteString(ev.AssistantMessageEvent.Delta)
				turn.mu.Unlock()
			}
			s.emitEvent(Event{
				Type:      EventMessageChunk,
				SessionID: sid,
				Timestamp: now,
				Text:      ev.AssistantMessageEvent.Delta,
			})
		case "thinking_delta":
			if ev.AssistantMessageEvent.Delta == "" {
				return
			}
			s.emitEvent(Event{
				Type:      EventThoughtChunk,
				SessionID: sid,
				Timestamp: now,
				Text:      ev.AssistantMessageEvent.Delta,
			})
		}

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
		s.mu.RLock()
		turn := s.activeTurn
		s.mu.RUnlock()
		if turn != nil {
			turn.mu.Lock()
			turn.finalStopReason = strings.TrimSpace(ev.Message.StopReason)
			turn.finalError = strings.TrimSpace(ev.Message.ErrorMessage)
			if len(parts) > 0 {
				turn.finalText = strings.Join(parts, "\n")
				turn.hasFinalText = true
			}
			turn.mu.Unlock()
		}

	case "tool_execution_start":
		var ev struct {
			ToolCallID string         `json:"toolCallId"`
			ToolName   string         `json:"toolName"`
			Args       map[string]any `json:"args"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		norm := NormalizePiToolCall(ev.ToolCallID, ev.ToolName, ev.Args, s.cwd)
		s.emitEvent(Event{
			Type:       EventToolCall,
			SessionID:  sid,
			Timestamp:  now,
			ToolCall:   &norm,
			ToolStatus: "in_progress",
		})

	case "tool_execution_update":
		var ev struct {
			ToolCallID    string          `json:"toolCallId"`
			ToolName      string          `json:"toolName"`
			Args          map[string]any  `json:"args"`
			PartialResult json.RawMessage `json:"partialResult"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		norm := NormalizePiToolCall(ev.ToolCallID, ev.ToolName, ev.Args, s.cwd)
		s.emitEvent(Event{
			Type:       EventToolCallUpdate,
			SessionID:  sid,
			Timestamp:  now,
			ToolCall:   &norm,
			ToolStatus: "in_progress",
			RawOutput:  ev.PartialResult,
		})

	case "tool_execution_end":
		var ev struct {
			ToolCallID string          `json:"toolCallId"`
			ToolName   string          `json:"toolName"`
			Result     json.RawMessage `json:"result"`
			IsError    bool            `json:"isError"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		status := "completed"
		if ev.IsError {
			status = "failed"
		}
		norm := NormalizePiToolCall(ev.ToolCallID, ev.ToolName, nil, s.cwd)
		s.emitEvent(Event{
			Type:       EventToolCallUpdate,
			SessionID:  sid,
			Timestamp:  now,
			ToolCall:   &norm,
			ToolStatus: status,
			RawOutput:  ev.Result,
		})

	case "auto_retry_start":
		var ev struct {
			Attempt      int    `json:"attempt"`
			MaxAttempts  int    `json:"maxAttempts"`
			ErrorMessage string `json:"errorMessage"`
		}
		if json.Unmarshal(raw, &ev) == nil {
			s.addWarning(fmt.Sprintf("pi auto-retry %d/%d: %s", ev.Attempt, ev.MaxAttempts, ev.ErrorMessage))
		}

	case "auto_retry_end":
		var ev struct {
			Success    bool   `json:"success"`
			FinalError string `json:"finalError"`
		}
		if json.Unmarshal(raw, &ev) == nil && !ev.Success && ev.FinalError != "" {
			s.mu.RLock()
			turn := s.activeTurn
			s.mu.RUnlock()
			if turn != nil {
				turn.mu.Lock()
				if turn.finalError == "" {
					turn.finalError = ev.FinalError
				}
				if turn.finalStopReason == "" {
					turn.finalStopReason = "error"
				}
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
			s.addWarning(msg)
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
		s.mu.RLock()
		turn := s.activeTurn
		s.mu.RUnlock()
		if turn != nil {
			turn.markSettled(ev.Aborted)
		}
	}
}
