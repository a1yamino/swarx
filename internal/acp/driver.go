package acp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	clientInfoName    = "swarx"
	clientInfoVersion = "0.1.0"
	maxStderrBytes    = 64 * 1024
)

// ACPDriverOption customizes an ACPDriver.
type ACPDriverOption func(*ACPDriver)

// WithLookPath overrides PATH lookup for command resolution.
func WithLookPath(fn LookPathFunc) ACPDriverOption {
	return func(d *ACPDriver) {
		d.lookPath = fn
	}
}

// WithTransportFactory replaces OS subprocess spawning with a custom Transport
// factory (used by in-process tests and custom transports).
func WithTransportFactory(fn TransportFactory) ACPDriverOption {
	return func(d *ACPDriver) {
		d.transportFactory = fn
	}
}

// WithLogger configures the slog.Logger attached to underlying ACP connections.
func WithLogger(l *slog.Logger) ACPDriverOption {
	return func(d *ACPDriver) {
		d.logger = l
	}
}

// ACPDriver implements Driver on top of github.com/coder/acp-go-sdk@v0.20.0.
type ACPDriver struct {
	adapter          Adapter
	lookPath         LookPathFunc
	transportFactory TransportFactory
	logger           *slog.Logger
}

// NewACPDriver creates an ACP Driver backed by adapter.
func NewACPDriver(adapter Adapter, opts ...ACPDriverOption) *ACPDriver {
	d := &ACPDriver{
		adapter:  adapter,
		lookPath: exec.LookPath,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(d)
		}
	}
	return d
}

func (d *ACPDriver) Name() string      { return d.adapter.Name() }
func (d *ACPDriver) Aliases() []string { return d.adapter.Aliases() }
func (d *ACPDriver) Kind() DriverKind  { return DriverKindACP }

// Adapter returns the underlying Adapter for inspection or command resolution.
func (d *ACPDriver) Adapter() Adapter { return d.adapter }

// Open launches or connects to the ACP server, performs Initialize and
// NewSession / LoadSession, and applies optional Model / Thinking config
// options via standard ACP SetSessionConfigOption.
func (d *ACPDriver) Open(ctx context.Context, spec SessionSpec) (Session, error) {
	if strings.TrimSpace(spec.Cwd) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "session cwd is required")
	}

	var (
		transport Transport
		err       error
	)
	if d.transportFactory != nil {
		transport, err = d.transportFactory(ctx, spec)
		if err != nil {
			return nil, ClassifyError(d.Name(), err, "")
		}
	} else {
		cmdSpec, resolveErr := d.adapter.ResolveCommand(d.lookPath)
		if resolveErr != nil {
			return nil, resolveErr
		}
		transport, err = startProcessTransport(cmdSpec, spec.Cwd, spec.Env)
		if err != nil {
			return nil, ClassifyError(d.Name(), err, "")
		}
	}

	sessionCtx, sessionCancel := context.WithCancel(context.Background())
	s := &ACPSession{
		driverName:    d.Name(),
		adapter:       d.adapter,
		transport:     transport,
		onEvent:       spec.OnEvent,
		onPermission:  spec.OnPermission,
		sessionCtx:    sessionCtx,
		sessionCancel: sessionCancel,
		done:          make(chan struct{}),
	}

	bridge := &clientBridge{session: s}
	conn := sdk.NewClientSideConnection(bridge, transport.Stdin(), transport.Stdout())
	if d.logger != nil {
		conn.SetLogger(d.logger)
	}
	s.conn = conn

	// Close s.done when the underlying ACP connection terminates.
	go func() {
		<-conn.Done()
		s.cancelAllPermissions()
		close(s.done)
	}()

	fail := func(cause error) (Session, error) {
		_ = s.Close()
		return nil, ClassifyError(d.Name(), cause, transport.Stderr())
	}

	initResp, err := conn.Initialize(ctx, sdk.InitializeRequest{
		ProtocolVersion: sdk.ProtocolVersionNumber,
		ClientInfo: &sdk.Implementation{
			Name:    clientInfoName,
			Version: clientInfoVersion,
		},
	})
	if err != nil {
		return fail(err)
	}

	caps := SessionCapabilities{
		LoadSession:   initResp.AgentCapabilities.LoadSession,
		ResumeSession: initResp.AgentCapabilities.SessionCapabilities.Resume != nil,
	}
	if initResp.AgentInfo != nil {
		caps.AgentName = initResp.AgentInfo.Name
		caps.AgentVersion = initResp.AgentInfo.Version
	}
	s.caps = caps

	mcpServers := buildMCPServers(spec.MCPServers)

	if resumeID := strings.TrimSpace(spec.ResumeSessionID); resumeID != "" {
		switch {
		case caps.LoadSession:
			resp, loadErr := conn.LoadSession(ctx, sdk.LoadSessionRequest{
				SessionId:  sdk.SessionId(resumeID),
				Cwd:        spec.Cwd,
				McpServers: mcpServers,
			})
			if loadErr != nil {
				return fail(loadErr)
			}
			s.sessionID = sdk.SessionId(resumeID)
			s.setConfigOptions(convertConfigOptions(resp.ConfigOptions))
		case caps.ResumeSession:
			resp, resErr := conn.ResumeSession(ctx, sdk.ResumeSessionRequest{
				SessionId:  sdk.SessionId(resumeID),
				Cwd:        spec.Cwd,
				McpServers: mcpServers,
			})
			if resErr != nil {
				return fail(resErr)
			}
			s.sessionID = sdk.SessionId(resumeID)
			s.setConfigOptions(convertConfigOptions(resp.ConfigOptions))
		default:
			_ = s.Close()
			return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q does not support session/load or session/resume", d.Name()).
				WithDetails(map[string]any{"driver": d.Name(), "resume_unsupported": true})
		}
	} else {
		resp, newErr := conn.NewSession(ctx, sdk.NewSessionRequest{
			Cwd:        spec.Cwd,
			McpServers: mcpServers,
		})
		if newErr != nil {
			return fail(newErr)
		}
		s.sessionID = resp.SessionId
		s.setConfigOptions(convertConfigOptions(resp.ConfigOptions))
		if spec.OnNewSessionConfig != nil {
			if err := spec.OnNewSessionConfig(s.ConfigOptions()); err != nil {
				return fail(err)
			}
		}
	}

	if mode := strings.TrimSpace(spec.Mode); mode != "" {
		if _, err := conn.SetSessionMode(ctx, sdk.SetSessionModeRequest{
			SessionId: s.sessionID,
			ModeId:    sdk.SessionModeId(mode),
		}); err != nil {
			return fail(err)
		}
	} else if _, isCodex := d.adapter.(*CodexAdapter); isCodex && spec.OnPermission != nil {
		if err := s.routeCodexApprovals(ctx); err != nil {
			return fail(err)
		}
	}

	// Empty model/thinking intentionally stays unset to inherit official CLI defaults.
	foregroundModel := strings.TrimSpace(spec.ForegroundModel)
	if model := strings.TrimSpace(spec.Model); model != "" && foregroundModel == "" {
		if err := s.SetModel(ctx, model); err != nil {
			return fail(err)
		}
	}
	if foregroundModel != "" {
		if err := s.selectForegroundModel(ctx, foregroundModel); err != nil {
			return fail(err)
		}
	}
	if thinking := strings.TrimSpace(spec.Thinking); thinking != "" {
		if err := s.SetThinking(ctx, thinking); err != nil {
			return fail(err)
		}
	}
	if spec.VerifySelection {
		selected, _ := s.findConfigOption("model", s.adapter.ModelConfigID())
		if selected.CurrentValue != spec.Model {
			return fail(protocol.Errorf(protocol.ErrDriverUnavailable, "driver reported model %q after selecting %q", selected.CurrentValue, spec.Model))
		}
		if spec.Thinking != "" {
			selected, _ := s.findConfigOption("thought_level", s.adapter.ThoughtConfigID())
			if selected.CurrentValue != spec.Thinking {
				return fail(protocol.Errorf(protocol.ErrDriverUnavailable, "driver reported thinking %q after selecting %q", selected.CurrentValue, spec.Thinking))
			}
		}
	}
	if foregroundModel != "" {
		if err := s.verifyForegroundModel(foregroundModel); err != nil {
			return fail(err)
		}
	}

	return s, nil
}

// ACPSession is a live Session connected to an ACP server.
type ACPSession struct {
	driverName   string
	adapter      Adapter
	transport    Transport
	conn         *sdk.ClientSideConnection
	sessionID    sdk.SessionId
	caps         SessionCapabilities
	onEvent      EventHandler
	onPermission PermissionHandler

	sessionCtx    context.Context
	sessionCancel context.CancelFunc

	mu            sync.RWMutex
	configOptions []ConfigOption
	warnings      []string
	turnBuf       *strings.Builder
	codexMCPCalls map[string]NormalizedToolCall

	permMu      sync.Mutex
	permCancels map[string]context.CancelFunc

	closeOnce sync.Once
	done      chan struct{}
}

func (s *ACPSession) DriverName() string                { return s.driverName }
func (s *ACPSession) NativeSessionID() string           { return string(s.sessionID) }
func (s *ACPSession) Capabilities() SessionCapabilities { return s.caps }
func (s *ACPSession) Done() <-chan struct{}             { return s.done }

func (s *ACPSession) ConfigOptions() []ConfigOption {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ConfigOption, len(s.configOptions))
	copy(out, s.configOptions)
	return out
}

func (s *ACPSession) Warnings() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]string, len(s.warnings))
	copy(out, s.warnings)
	return out
}

// Prompt sends one user turn to the ACP session and returns the stop reason
// plus accumulated streamed agent text.
func (s *ACPSession) Prompt(ctx context.Context, text string) (PromptResult, error) {
	var buf strings.Builder
	s.mu.Lock()
	s.turnBuf = &buf
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.turnBuf == &buf {
			s.turnBuf = nil
			clear(s.codexMCPCalls)
		}
		s.mu.Unlock()
	}()

	resp, err := s.conn.Prompt(ctx, sdk.PromptRequest{
		SessionId: s.sessionID,
		Prompt:    []sdk.ContentBlock{sdk.TextBlock(text)},
	})

	s.mu.Lock()
	if s.turnBuf == &buf {
		s.turnBuf = nil
	}
	outText := buf.String()
	s.mu.Unlock()

	if err != nil {
		return PromptResult{Text: outText}, ClassifyError(s.driverName, err, s.transport.Stderr())
	}
	return PromptResult{
		StopReason: string(resp.StopReason),
		Text:       outText,
	}, nil
}

// SetModel updates the session's active model via ACP SetSessionConfigOption
// matching category "model" or the adapter's ModelConfigID.
func (s *ACPSession) SetModel(ctx context.Context, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	opt, found := s.findConfigOption(string(sdk.SessionConfigOptionCategoryModel), s.adapter.ModelConfigID())
	configID := s.adapter.ModelConfigID()
	if found {
		configID = opt.ID
	}
	resp, err := s.conn.SetSessionConfigOption(ctx, sdk.SetSessionConfigOptionRequest{
		ValueId: &sdk.SetSessionConfigOptionValueId{
			SessionId: s.sessionID,
			ConfigId:  sdk.SessionConfigId(configID),
			Value:     sdk.SessionConfigValueId(model),
		},
	})
	if err != nil {
		return ClassifyError(s.driverName, err, s.transport.Stderr())
	}
	if len(resp.ConfigOptions) > 0 {
		s.setConfigOptions(convertConfigOptions(resp.ConfigOptions))
	}
	return nil
}

func (s *ACPSession) selectForegroundModel(ctx context.Context, model string) error {
	if _, _, matches := s.foregroundModelReadback(model); matches {
		return nil
	}
	if err := s.SetModel(ctx, model); err != nil {
		classified := ClassifyError(s.driverName, err, s.transport.Stderr())
		classified.Message = fmt.Sprintf("could not select foreground model %q: %s", model, classified.Message)
		return classified
	}
	return nil
}

func (s *ACPSession) verifyForegroundModel(model string) error {
	selected, effort, matches := s.foregroundModelReadback(model)
	if matches {
		return nil
	}
	if selected == "" {
		return protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q did not report the selected model for requested foreground model %q", s.driverName, model)
	}
	if effort != "" {
		return protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q reported model %q with thinking %q after selecting foreground model %q", s.driverName, selected, effort, model)
	}
	return protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q reported model %q after selecting foreground model %q", s.driverName, selected, model)
}

func (s *ACPSession) foregroundModelReadback(requested string) (model, effort string, matches bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	selected, _ := findConfigOption(s.configOptions, string(sdk.SessionConfigOptionCategoryModel), s.adapter.ModelConfigID())
	if selected.CurrentValue == requested {
		return selected.CurrentValue, "", true
	}
	if _, ok := s.adapter.(*AntigravityAdapter); ok && selected.CurrentValue != "" {
		// Antigravity's CLI can include the reasoning effort in the model ID,
		// while ACP reports the selected model and effort as distinct options.
		thinking, _ := findConfigOption(s.configOptions, string(sdk.SessionConfigOptionCategoryThoughtLevel), s.adapter.ThoughtConfigID())
		return selected.CurrentValue, thinking.CurrentValue,
			thinking.CurrentValue != "" && selected.CurrentValue+"-"+thinking.CurrentValue == requested
	}
	return selected.CurrentValue, "", false
}

// SetThinking updates the session's thought/reasoning level via ACP
// SetSessionConfigOption matching category "thought_level" or the adapter's
// ThoughtConfigID (e.g., `thought_level` for agy, `reasoning_effort` for codex).
//
// If the driver does not advertise a thinking config option, SetThinking emits
// a clear warning (accessible via Warnings() and EventWarning) instead of
// silently ignoring or crashing the session.
func (s *ACPSession) SetThinking(ctx context.Context, level string) error {
	level = strings.TrimSpace(level)
	if level == "" {
		return nil
	}
	opt, found := s.findConfigOption(string(sdk.SessionConfigOptionCategoryThoughtLevel), s.adapter.ThoughtConfigID())
	if !found {
		s.recordWarning(fmt.Sprintf(
			"driver %q does not advertise a thinking config option (expected category %q or id %q); requested thinking=%q will use driver default",
			s.driverName, sdk.SessionConfigOptionCategoryThoughtLevel, s.adapter.ThoughtConfigID(), level,
		))
		return nil
	}

	if len(opt.Choices) > 0 && !choiceSupported(opt.Choices, level) {
		supported := make([]string, 0, len(opt.Choices))
		for _, ch := range opt.Choices {
			supported = append(supported, ch.Value)
		}
		s.recordWarning(fmt.Sprintf(
			"driver %q option %q does not list thinking=%q (supported: %s)",
			s.driverName, opt.ID, level, strings.Join(supported, ", "),
		))
	}

	resp, err := s.conn.SetSessionConfigOption(ctx, sdk.SetSessionConfigOptionRequest{
		ValueId: &sdk.SetSessionConfigOptionValueId{
			SessionId: s.sessionID,
			ConfigId:  sdk.SessionConfigId(opt.ID),
			Value:     sdk.SessionConfigValueId(level),
		},
	})
	if err != nil {
		// Record a clear warning if the driver rejects an unsupported thinking value.
		s.recordWarning(fmt.Sprintf("driver %q rejected thinking=%q on config %q: %v", s.driverName, level, opt.ID, err))
		return ClassifyError(s.driverName, err, s.transport.Stderr())
	}
	if len(resp.ConfigOptions) > 0 {
		s.setConfigOptions(convertConfigOptions(resp.ConfigOptions))
	}
	return nil
}

// Cancel cancels any pending permission waits (causing them to respond
// `cancelled` per ACP v1) and sends `session/cancel` to the agent.
func (s *ACPSession) Cancel(ctx context.Context) error {
	s.cancelAllPermissions()
	if s.conn == nil || s.sessionID == "" {
		return nil
	}
	return s.conn.Cancel(ctx, sdk.CancelNotification{SessionId: s.sessionID})
}

// Close shuts down the transport and cancels any pending permission waits.
func (s *ACPSession) Close() error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.cancelAllPermissions()
		s.sessionCancel()
		if s.transport != nil {
			closeErr = s.transport.Close()
		}
	})
	return closeErr
}

func (s *ACPSession) setConfigOptions(opts []ConfigOption) {
	s.mu.Lock()
	s.configOptions = opts
	s.mu.Unlock()
}

func (s *ACPSession) findConfigOption(category, preferredID string) (ConfigOption, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return findConfigOption(s.configOptions, category, preferredID)
}

func findConfigOption(options []ConfigOption, category, preferredID string) (ConfigOption, bool) {
	for _, opt := range options {
		if category != "" && strings.EqualFold(opt.Category, category) {
			return opt, true
		}
	}
	for _, opt := range options {
		if preferredID != "" && strings.EqualFold(opt.ID, preferredID) {
			return opt, true
		}
	}
	return ConfigOption{}, false
}

func (s *ACPSession) recordWarning(msg string) {
	s.mu.Lock()
	if !slices.Contains(s.warnings, msg) {
		s.warnings = append(s.warnings, msg)
	}
	s.mu.Unlock()
	s.emit(Event{
		Type:      EventWarning,
		SessionID: string(s.sessionID),
		Timestamp: time.Now().UTC(),
		Warning:   msg,
	})
}

func (s *ACPSession) emit(ev Event) {
	if s.onEvent != nil {
		s.onEvent(ev)
	}
}

func (s *ACPSession) registerPermCancel(id string, cancel context.CancelFunc) {
	s.permMu.Lock()
	if s.permCancels == nil {
		s.permCancels = make(map[string]context.CancelFunc)
	}
	s.permCancels[id] = cancel
	s.permMu.Unlock()
}

func (s *ACPSession) unregisterPermCancel(id string) {
	s.permMu.Lock()
	delete(s.permCancels, id)
	s.permMu.Unlock()
}

func (s *ACPSession) cancelAllPermissions() {
	s.permMu.Lock()
	cancels := s.permCancels
	s.permCancels = nil
	s.permMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

// clientBridge implements sdk.Client for a single ACPSession.
type clientBridge struct {
	session *ACPSession
}

func (b *clientBridge) RequestPermission(ctx context.Context, params sdk.RequestPermissionRequest) (sdk.RequestPermissionResponse, error) {
	s := b.session
	norm := s.adapter.NormalizeToolCall(params.ToolCall)
	if _, isCodex := s.adapter.(*CodexAdapter); isCodex && string(params.Meta[codexMCPApprovalMarker]) == "true" {
		call, ok := normalizeCodexMCPCall(norm)
		if !ok {
			call, ok = s.lookupCodexMCPCall(string(params.ToolCall.ToolCallId))
		}
		if !ok || params.SessionId != s.sessionID {
			s.recordWarning("Codex ACP approval cancelled because the request lacks a matching MCP tool identity.")
			return selectPermissionResponse(params.Options, PermissionResolution{Outcome: PermissionCancelled}), nil
		}
		norm = call
	}

	opts := make([]PermissionOptionView, 0, len(params.Options))
	for _, o := range params.Options {
		opts = append(opts, PermissionOptionView{
			OptionID: string(o.OptionId),
			Kind:     string(o.Kind),
			Name:     o.Name,
		})
	}

	prompt := PermissionPrompt{
		SessionID:  string(params.SessionId),
		ToolCallID: string(params.ToolCall.ToolCallId),
		Driver:     s.driverName,
		Normalized: norm,
		Options:    opts,
		Raw:        params,
	}

	if s.onPermission == nil {
		// Safe fail-closed default when no permission handler is wired.
		return selectPermissionResponse(params.Options, PermissionResolution{Outcome: PermissionRejectOnce}), nil
	}

	permCtx, cancel := context.WithCancel(ctx)
	key := fmt.Sprintf("%s:%d", prompt.ToolCallID, time.Now().UnixNano())
	s.registerPermCancel(key, cancel)
	defer func() {
		s.unregisterPermCancel(key)
		cancel()
	}()

	// Also abort wait if the session itself is closed.
	doneWatch := make(chan struct{})
	go func() {
		select {
		case <-s.sessionCtx.Done():
			cancel()
		case <-doneWatch:
		}
	}()

	res, err := s.onPermission(permCtx, prompt)
	close(doneWatch)

	if err != nil {
		if errors.Is(err, context.Canceled) || permCtx.Err() != nil {
			return sdk.RequestPermissionResponse{
				Outcome: sdk.NewRequestPermissionOutcomeCancelled(),
			}, nil
		}
		// Non-cancellation error fails closed (reject once).
		return selectPermissionResponse(params.Options, PermissionResolution{Outcome: PermissionRejectOnce}), nil
	}

	return selectPermissionResponse(params.Options, res), nil
}

func (b *clientBridge) SessionUpdate(_ context.Context, params sdk.SessionNotification) error {
	s := b.session
	u := params.Update
	now := time.Now().UTC()
	sid := string(params.SessionId)

	switch {
	case u.AgentMessageChunk != nil:
		text := contentBlockText(u.AgentMessageChunk.Content)
		if text != "" {
			s.mu.Lock()
			if s.turnBuf != nil {
				s.turnBuf.WriteString(text)
			}
			s.mu.Unlock()
		}
		s.emit(Event{
			Type:      EventMessageChunk,
			SessionID: sid,
			Timestamp: now,
			Text:      text,
		})

	case u.AgentThoughtChunk != nil:
		s.emit(Event{
			Type:      EventThoughtChunk,
			SessionID: sid,
			Timestamp: now,
			Text:      contentBlockText(u.AgentThoughtChunk.Content),
		})

	case u.ToolCall != nil:
		tcUpdate := sdk.ToolCallUpdate{
			ToolCallId: u.ToolCall.ToolCallId,
			Name:       sdk.PatchFromPtr(u.ToolCall.Name),
			Kind:       sdk.PatchSet(u.ToolCall.Kind),
			Title:      sdk.PatchSet(u.ToolCall.Title),
			RawInput:   sdk.PatchSet(u.ToolCall.RawInput),
			Locations:  sdk.PatchSet(u.ToolCall.Locations),
		}
		norm := s.adapter.NormalizeToolCall(tcUpdate)
		if _, isCodex := s.adapter.(*CodexAdapter); isCodex && params.SessionId == s.sessionID {
			if call, ok := normalizeCodexMCPCall(norm); ok {
				norm = call
				s.rememberCodexMCPCall(call)
			}
		}
		s.emit(Event{
			Type:       EventToolCall,
			SessionID:  sid,
			Timestamp:  now,
			ToolCall:   &norm,
			ToolStatus: string(u.ToolCall.Status),
			RawOutput:  u.ToolCall.RawOutput,
		})

	case u.ToolCallUpdate != nil:
		tcUpdate := sdk.ToolCallUpdate{
			ToolCallId: u.ToolCallUpdate.ToolCallId,
			Name:       u.ToolCallUpdate.Name,
			Kind:       u.ToolCallUpdate.Kind,
			Title:      u.ToolCallUpdate.Title,
			RawInput:   u.ToolCallUpdate.RawInput,
			Locations:  u.ToolCallUpdate.Locations,
		}
		norm := s.adapter.NormalizeToolCall(tcUpdate)
		var status string
		if st, ok := u.ToolCallUpdate.Status.Value(); ok {
			status = string(st)
		}
		if status == string(sdk.ToolCallStatusCompleted) || status == string(sdk.ToolCallStatusFailed) {
			s.mu.Lock()
			delete(s.codexMCPCalls, string(u.ToolCallUpdate.ToolCallId))
			s.mu.Unlock()
		}
		var rawOut []byte
		if ro, ok := u.ToolCallUpdate.RawOutput.Value(); ok {
			rawOut = ro
		}
		s.emit(Event{
			Type:       EventToolCallUpdate,
			SessionID:  sid,
			Timestamp:  now,
			ToolCall:   &norm,
			ToolStatus: status,
			RawOutput:  rawOut,
		})

	case u.ConfigOptionUpdate != nil:
		opts := convertConfigOptions(u.ConfigOptionUpdate.ConfigOptions)
		s.setConfigOptions(opts)
		s.emit(Event{
			Type:          EventConfigUpdate,
			SessionID:     sid,
			Timestamp:     now,
			ConfigOptions: opts,
		})

	case u.CurrentModeUpdate != nil:
		s.emit(Event{
			Type:      EventModeUpdate,
			SessionID: sid,
			Timestamp: now,
			ModeID:    string(u.CurrentModeUpdate.CurrentModeId),
		})
	}
	return nil
}

func (b *clientBridge) CompleteElicitation(context.Context, sdk.CompleteElicitationNotification) error {
	return nil
}

func (b *clientBridge) CreateElicitation(context.Context, sdk.CreateElicitationRequest) (sdk.CreateElicitationResponse, error) {
	return sdk.CreateElicitationResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodElicitationCreate)
}

func (b *clientBridge) ReadTextFile(context.Context, sdk.ReadTextFileRequest) (sdk.ReadTextFileResponse, error) {
	return sdk.ReadTextFileResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodFsReadTextFile)
}

func (b *clientBridge) WriteTextFile(context.Context, sdk.WriteTextFileRequest) (sdk.WriteTextFileResponse, error) {
	return sdk.WriteTextFileResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodFsWriteTextFile)
}

func (b *clientBridge) CreateTerminal(context.Context, sdk.CreateTerminalRequest) (sdk.CreateTerminalResponse, error) {
	return sdk.CreateTerminalResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalCreate)
}

func (b *clientBridge) KillTerminal(context.Context, sdk.KillTerminalRequest) (sdk.KillTerminalResponse, error) {
	return sdk.KillTerminalResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalKill)
}

func (b *clientBridge) TerminalOutput(context.Context, sdk.TerminalOutputRequest) (sdk.TerminalOutputResponse, error) {
	return sdk.TerminalOutputResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalOutput)
}

func (b *clientBridge) ReleaseTerminal(context.Context, sdk.ReleaseTerminalRequest) (sdk.ReleaseTerminalResponse, error) {
	return sdk.ReleaseTerminalResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalRelease)
}

func (b *clientBridge) WaitForTerminalExit(context.Context, sdk.WaitForTerminalExitRequest) (sdk.WaitForTerminalExitResponse, error) {
	return sdk.WaitForTerminalExitResponse{}, sdk.NewMethodNotFound(sdk.ClientMethodTerminalWaitForExit)
}

func selectPermissionResponse(options []sdk.PermissionOption, res PermissionResolution) sdk.RequestPermissionResponse {
	if res.Outcome == PermissionCancelled {
		return sdk.RequestPermissionResponse{
			Outcome: sdk.NewRequestPermissionOutcomeCancelled(),
		}
	}
	if strings.TrimSpace(res.OptionID) != "" {
		return sdk.RequestPermissionResponse{
			Outcome: sdk.NewRequestPermissionOutcomeSelected(sdk.PermissionOptionId(res.OptionID)),
		}
	}

	var preferredKinds []sdk.PermissionOptionKind
	switch res.Outcome {
	case PermissionAllowOnce:
		preferredKinds = []sdk.PermissionOptionKind{sdk.PermissionOptionKindAllowOnce}
	case PermissionAllowAlways:
		preferredKinds = []sdk.PermissionOptionKind{sdk.PermissionOptionKindAllowAlways, sdk.PermissionOptionKindAllowOnce}
	case PermissionRejectAlways:
		preferredKinds = []sdk.PermissionOptionKind{sdk.PermissionOptionKindRejectAlways, sdk.PermissionOptionKindRejectOnce}
	case PermissionRejectOnce, "":
		preferredKinds = []sdk.PermissionOptionKind{sdk.PermissionOptionKindRejectOnce, sdk.PermissionOptionKindRejectAlways}
	}

	for _, want := range preferredKinds {
		for _, o := range options {
			if o.Kind == want {
				return sdk.RequestPermissionResponse{
					Outcome: sdk.NewRequestPermissionOutcomeSelected(o.OptionId),
				}
			}
		}
	}
	// If the server offered no matching option, cancel rather than guessing allow.
	return sdk.RequestPermissionResponse{
		Outcome: sdk.NewRequestPermissionOutcomeCancelled(),
	}
}

func buildMCPServers(configs []MCPServerConfig) []sdk.McpServer {
	out := make([]sdk.McpServer, 0, len(configs))
	for _, cfg := range configs {
		args := cfg.Args
		if args == nil {
			args = []string{}
		}
		env := make([]sdk.EnvVariable, 0, len(cfg.Env))
		for k, v := range cfg.Env {
			env = append(env, sdk.EnvVariable{Name: k, Value: v})
		}
		out = append(out, sdk.McpServer{
			Stdio: &sdk.McpServerStdio{
				Name:    cfg.Name,
				Command: cfg.Command,
				Args:    args,
				Env:     env,
			},
		})
	}
	return out
}

func convertConfigOptions(raw []sdk.SessionConfigOption) []ConfigOption {
	out := make([]ConfigOption, 0, len(raw))
	for _, item := range raw {
		if item.Select != nil {
			sel := item.Select
			opt := ConfigOption{
				ID:           string(sel.Id),
				Name:         sel.Name,
				CurrentValue: string(sel.CurrentValue),
			}
			if sel.Category != nil {
				opt.Category = string(*sel.Category)
			}
			if sel.Options.Ungrouped != nil {
				for _, ch := range *sel.Options.Ungrouped {
					c := ConfigChoice{Value: string(ch.Value), Name: ch.Name}
					if ch.Description != nil {
						c.Description = *ch.Description
					}
					opt.Choices = append(opt.Choices, c)
				}
			}
			if sel.Options.Grouped != nil {
				for _, grp := range *sel.Options.Grouped {
					for _, ch := range grp.Options {
						c := ConfigChoice{Value: string(ch.Value), Name: ch.Name, Group: grp.Name}
						if ch.Description != nil {
							c.Description = *ch.Description
						}
						opt.Choices = append(opt.Choices, c)
					}
				}
			}
			out = append(out, opt)
		} else if item.Boolean != nil {
			b := item.Boolean
			val := "false"
			if b.CurrentValue {
				val = "true"
			}
			opt := ConfigOption{
				ID:           string(b.Id),
				Name:         b.Name,
				CurrentValue: val,
			}
			if b.Category != nil {
				opt.Category = string(*b.Category)
			}
			out = append(out, opt)
		}
	}
	return out
}

func choiceSupported(choices []ConfigChoice, value string) bool {
	for _, ch := range choices {
		if ch.Value == value {
			return true
		}
	}
	return false
}

func contentBlockText(cb sdk.ContentBlock) string {
	if cb.Text != nil {
		return cb.Text.Text
	}
	return ""
}

// processTransport spawns an ACP server binary over stdio pipes with bounded
// thread-safe stderr capture and clean process termination.
type processTransport struct {
	cmd       *exec.Cmd
	stdin     io.WriteCloser
	stdout    io.ReadCloser
	stderrBuf *boundedBuffer
	waitDone  chan struct{}
	closeOnce sync.Once
}

func startProcessTransport(cmdSpec CommandSpec, cwd string, extraEnv map[string]string) (*processTransport, error) {
	cmd := exec.Command(cmdSpec.Binary, cmdSpec.Args...)
	cmd.Dir = cwd
	env := append([]string(nil), os.Environ()...)
	for k, v := range cmdSpec.Env {
		env = append(env, k+"="+v)
	}
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderrBuf := newBoundedBuffer(maxStderrBytes)
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}

	pt := &processTransport{
		cmd:       cmd,
		stdin:     stdin,
		stdout:    stdout,
		stderrBuf: stderrBuf,
		waitDone:  make(chan struct{}),
	}
	go func() {
		_ = cmd.Wait()
		close(pt.waitDone)
	}()
	return pt, nil
}

func (p *processTransport) Stdin() io.WriteCloser { return p.stdin }
func (p *processTransport) Stdout() io.ReadCloser { return p.stdout }
func (p *processTransport) Stderr() string        { return p.stderrBuf.String() }

func (p *processTransport) Close() error {
	p.closeOnce.Do(func() {
		_ = p.stdin.Close()
		select {
		case <-p.waitDone:
			return
		case <-time.After(500 * time.Millisecond):
		}
		if p.cmd.Process != nil {
			_ = p.cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-p.waitDone:
				return
			case <-time.After(1 * time.Second):
			}
			_ = p.cmd.Process.Kill()
			<-p.waitDone
		}
	})
	return nil
}

type boundedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func newBoundedBuffer(max int) *boundedBuffer {
	return &boundedBuffer{max: max}
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if b.buf.Len()+len(p) > b.max {
		excess := b.buf.Len() + len(p) - b.max
		if excess >= b.buf.Len() {
			b.buf.Reset()
		} else {
			b.buf.Next(excess)
		}
		if len(p) > b.max {
			p = p[len(p)-b.max:]
		}
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func (b *boundedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
