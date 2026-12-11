package acp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/protocol"
)

const (
	clientInfoName    = "swarx"
	clientInfoVersion = "0.1.0"
	maxStderrBytes    = 64 * 1024
)

// ACPDriverOption customizes an ACPDriver.
type ACPDriverOption func(*ACPDriver)

// WithLookPath overrides PATH lookup for command resolution.
func WithLookPath(fn LookPathFunc) ACPDriverOption { return func(d *ACPDriver) { d.lookPath = fn } }

// WithTransportFactory replaces OS subprocess spawning with a custom Transport
// factory (used by in-process tests and custom transports).
func WithTransportFactory(fn TransportFactory) ACPDriverOption {
	return func(d *ACPDriver) { d.transportFactory = fn }
}

// ACPDriver implements Driver on top of github.com/coder/acp-go-sdk@v0.20.0.
type ACPDriver struct {
	adapter          Adapter
	lookPath         LookPathFunc
	transportFactory TransportFactory
}

// NewACPDriver creates an ACP Driver backed by adapter.
func NewACPDriver(adapter Adapter, opts ...ACPDriverOption) *ACPDriver {
	d := &ACPDriver{adapter: adapter, lookPath: exec.LookPath}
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

// Open launches or connects to the ACP server, performs Initialize and
// NewSession / LoadSession, and applies optional Model / Thinking config
// options via standard ACP SetSessionConfigOption.
func (d *ACPDriver) Open(ctx context.Context, spec SessionSpec) (Session, error) {
	if strings.TrimSpace(spec.Cwd) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "session cwd is required")
	}

	transport, err := openTransport(ctx, d.Name(), d.transportFactory, spec, func() (CommandSpec, error) {
		return d.adapter.ResolveCommand(d.lookPath)
	}, nil)
	if err != nil {
		return nil, err
	}

	s := &ACPSession{
		sessionState: newSessionState(d.Name(), transport, spec),
		adapter:      d.adapter,
	}
	conn := sdk.NewClientSideConnection(&clientBridge{session: s}, transport.Stdin(), transport.Stdout())
	s.conn = conn

	// Close s.done when the underlying ACP connection terminates.
	go func() {
		<-conn.Done()
		s.cancelAllPermissions()
		close(s.done)
	}()

	fail := func(cause error) (Session, error) {
		_ = s.Close()
		return nil, s.classifyErr(cause)
	}

	initResp, err := conn.Initialize(ctx, sdk.InitializeRequest{
		ProtocolVersion: sdk.ProtocolVersionNumber,
		ClientInfo:      &sdk.Implementation{Name: clientInfoName, Version: clientInfoVersion},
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
		var rawOpts []sdk.SessionConfigOption
		switch {
		case caps.LoadSession:
			resp, loadErr := conn.LoadSession(ctx, sdk.LoadSessionRequest{
				SessionId: sdk.SessionId(resumeID), Cwd: spec.Cwd, McpServers: mcpServers,
			})
			if loadErr != nil {
				return fail(loadErr)
			}
			rawOpts = resp.ConfigOptions
		case caps.ResumeSession:
			resp, resErr := conn.ResumeSession(ctx, sdk.ResumeSessionRequest{
				SessionId: sdk.SessionId(resumeID), Cwd: spec.Cwd, McpServers: mcpServers,
			})
			if resErr != nil {
				return fail(resErr)
			}
			rawOpts = resp.ConfigOptions
		default:
			_ = s.Close()
			return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q does not support session/load or session/resume", d.Name()).
				WithDetails(map[string]any{"driver": d.Name(), "resume_unsupported": true})
		}
		s.sessionID = sdk.SessionId(resumeID)
		s.setConfigOptions(convertConfigOptions(rawOpts))
	} else {
		resp, newErr := conn.NewSession(ctx, sdk.NewSessionRequest{Cwd: spec.Cwd, McpServers: mcpServers})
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
		if selected, _ := s.findConfigOption("model", s.adapter.ModelConfigID()); selected.CurrentValue != spec.Model {
			return fail(protocol.Errorf(protocol.ErrDriverUnavailable, "driver reported model %q after selecting %q", selected.CurrentValue, spec.Model))
		}
		if spec.Thinking != "" {
			if selected, _ := s.findConfigOption("thought_level", s.adapter.ThoughtConfigID()); selected.CurrentValue != spec.Thinking {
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
	sessionState
	adapter   Adapter
	conn      *sdk.ClientSideConnection
	sessionID sdk.SessionId

	turnBuf       *strings.Builder
	codexMCPCalls map[string]NormalizedToolCall
}

func (s *ACPSession) NativeSessionID() string { return string(s.sessionID) }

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
		return PromptResult{Text: outText}, s.classifyErr(err)
	}
	return PromptResult{StopReason: string(resp.StopReason), Text: outText}, nil
}

func (s *ACPSession) setConfigOption(ctx context.Context, configID, value string) ([]ConfigOption, error) {
	resp, err := s.conn.SetSessionConfigOption(ctx, sdk.SetSessionConfigOptionRequest{
		ValueId: &sdk.SetSessionConfigOptionValueId{
			SessionId: s.sessionID,
			ConfigId:  sdk.SessionConfigId(configID),
			Value:     sdk.SessionConfigValueId(value),
		},
	})
	if err != nil {
		return nil, err
	}
	if len(resp.ConfigOptions) == 0 {
		return nil, nil
	}
	return convertConfigOptions(resp.ConfigOptions), nil
}

// SetModel updates the session's active model via ACP SetSessionConfigOption
// matching category "model" or the adapter's ModelConfigID.
func (s *ACPSession) SetModel(ctx context.Context, model string) error {
	model = strings.TrimSpace(model)
	if model == "" {
		return nil
	}
	configID := s.adapter.ModelConfigID()
	if opt, found := s.findConfigOption(string(sdk.SessionConfigOptionCategoryModel), configID); found {
		configID = opt.ID
	}
	opts, err := s.setConfigOption(ctx, configID, model)
	if err != nil {
		return s.classifyErr(err)
	}
	if len(opts) > 0 {
		s.setConfigOptions(opts)
	}
	return nil
}

func (s *ACPSession) selectForegroundModel(ctx context.Context, model string) error {
	if _, _, matches := s.foregroundModelReadback(model); matches {
		return nil
	}
	if err := s.SetModel(ctx, model); err != nil {
		classified := s.classifyErr(err)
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
		s.recordWarning(string(s.sessionID), fmt.Sprintf(
			"driver %q does not advertise a thinking config option (expected category %q or id %q); requested thinking=%q will use driver default",
			s.driverName, sdk.SessionConfigOptionCategoryThoughtLevel, s.adapter.ThoughtConfigID(), level,
		))
		return nil
	}

	if len(opt.Choices) > 0 && !choiceSupported(opt.Choices, level) {
		supported := make([]string, len(opt.Choices))
		for i, ch := range opt.Choices {
			supported[i] = ch.Value
		}
		s.recordWarning(string(s.sessionID), fmt.Sprintf(
			"driver %q option %q does not list thinking=%q (supported: %s)",
			s.driverName, opt.ID, level, strings.Join(supported, ", "),
		))
	}

	opts, err := s.setConfigOption(ctx, opt.ID, level)
	if err != nil {
		s.recordWarning(string(s.sessionID), fmt.Sprintf("driver %q rejected thinking=%q on config %q: %v", s.driverName, level, opt.ID, err))
		return s.classifyErr(err)
	}
	if len(opts) > 0 {
		s.setConfigOptions(opts)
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
func (s *ACPSession) Close() error { return s.close(nil) }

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
			s.recordWarning(string(s.sessionID), "Codex ACP approval cancelled because the request lacks a matching MCP tool identity.")
			return selectPermissionResponse(params.Options, PermissionResolution{Outcome: PermissionCancelled}), nil
		}
		norm = call
	}

	opts := make([]PermissionOptionView, len(params.Options))
	for i, o := range params.Options {
		opts[i] = PermissionOptionView{OptionID: string(o.OptionId), Kind: string(o.Kind), Name: o.Name}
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

	permCtx, release := s.withPermCancel(ctx, fmt.Sprintf("%s:%d", prompt.ToolCallID, time.Now().UnixNano()))
	defer release()

	res, err := s.onPermission(permCtx, prompt)
	if err != nil {
		if errors.Is(err, context.Canceled) || permCtx.Err() != nil {
			return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeCancelled()}, nil
		}
		// Non-cancellation error fails closed (reject once).
		return selectPermissionResponse(params.Options, PermissionResolution{Outcome: PermissionRejectOnce}), nil
	}
	return selectPermissionResponse(params.Options, res), nil
}

func (b *clientBridge) SessionUpdate(_ context.Context, params sdk.SessionNotification) error {
	s := b.session
	u := params.Update
	event := Event{SessionID: string(params.SessionId), Timestamp: time.Now().UTC()}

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
		event.Type, event.Text = EventMessageChunk, text

	case u.AgentThoughtChunk != nil:
		event.Type, event.Text = EventThoughtChunk, contentBlockText(u.AgentThoughtChunk.Content)

	case u.ToolCall != nil:
		norm := s.adapter.NormalizeToolCall(sdk.ToolCallUpdate{
			ToolCallId: u.ToolCall.ToolCallId,
			Name:       sdk.PatchFromPtr(u.ToolCall.Name),
			Kind:       sdk.PatchSet(u.ToolCall.Kind),
			Title:      sdk.PatchSet(u.ToolCall.Title),
			RawInput:   sdk.PatchSet(u.ToolCall.RawInput),
			Locations:  sdk.PatchSet(u.ToolCall.Locations),
		})
		if _, isCodex := s.adapter.(*CodexAdapter); isCodex && params.SessionId == s.sessionID {
			if call, ok := normalizeCodexMCPCall(norm); ok {
				norm = call
				s.rememberCodexMCPCall(call)
			}
		}
		event.Type, event.ToolCall, event.ToolStatus, event.RawOutput = EventToolCall, &norm, string(u.ToolCall.Status), u.ToolCall.RawOutput

	case u.ToolCallUpdate != nil:
		norm := s.adapter.NormalizeToolCall(sdk.ToolCallUpdate{
			ToolCallId: u.ToolCallUpdate.ToolCallId,
			Name:       u.ToolCallUpdate.Name,
			Kind:       u.ToolCallUpdate.Kind,
			Title:      u.ToolCallUpdate.Title,
			RawInput:   u.ToolCallUpdate.RawInput,
			Locations:  u.ToolCallUpdate.Locations,
		})
		st, _ := u.ToolCallUpdate.Status.Value()
		status := string(st)
		if st == sdk.ToolCallStatusCompleted || st == sdk.ToolCallStatusFailed {
			s.mu.Lock()
			delete(s.codexMCPCalls, string(u.ToolCallUpdate.ToolCallId))
			s.mu.Unlock()
		}
		rawOut, _ := u.ToolCallUpdate.RawOutput.Value()
		event.Type, event.ToolCall, event.ToolStatus, event.RawOutput = EventToolCallUpdate, &norm, status, rawOut

	case u.ConfigOptionUpdate != nil:
		opts := convertConfigOptions(u.ConfigOptionUpdate.ConfigOptions)
		s.setConfigOptions(opts)
		event.Type, event.ConfigOptions = EventConfigUpdate, opts

	case u.CurrentModeUpdate != nil:
		event.Type, event.ModeID = EventModeUpdate, string(u.CurrentModeUpdate.CurrentModeId)
	default:
		return nil
	}
	s.emit(event)
	return nil
}

func (b *clientBridge) CompleteElicitation(context.Context, sdk.CompleteElicitationNotification) error { return nil }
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
		return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeCancelled()}
	}
	if strings.TrimSpace(res.OptionID) != "" {
		return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeSelected(sdk.PermissionOptionId(res.OptionID))}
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
				return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeSelected(o.OptionId)}
			}
		}
	}
	// If the server offered no matching option, cancel rather than guessing allow.
	return sdk.RequestPermissionResponse{Outcome: sdk.NewRequestPermissionOutcomeCancelled()}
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
			Stdio: &sdk.McpServerStdio{Name: cfg.Name, Command: cfg.Command, Args: args, Env: env},
		})
	}
	return out
}

func convertConfigOptions(raw []sdk.SessionConfigOption) []ConfigOption {
	out := make([]ConfigOption, 0, len(raw))
	for _, item := range raw {
		switch {
		case item.Select != nil:
			sel := item.Select
			opt := ConfigOption{ID: string(sel.Id), Name: sel.Name, CurrentValue: string(sel.CurrentValue)}
			if sel.Category != nil {
				opt.Category = string(*sel.Category)
			}
			appendChoices := func(group string, list []sdk.SessionConfigSelectOption) {
				for _, ch := range list {
					c := ConfigChoice{Value: string(ch.Value), Name: ch.Name, Group: group}
					if ch.Description != nil {
						c.Description = *ch.Description
					}
					opt.Choices = append(opt.Choices, c)
				}
			}
			if sel.Options.Ungrouped != nil {
				appendChoices("", *sel.Options.Ungrouped)
			}
			if sel.Options.Grouped != nil {
				for _, grp := range *sel.Options.Grouped {
					appendChoices(grp.Name, grp.Options)
				}
			}
			out = append(out, opt)
		case item.Boolean != nil:
			b := item.Boolean
			opt := ConfigOption{ID: string(b.Id), Name: b.Name, CurrentValue: strconv.FormatBool(b.CurrentValue)}
			if b.Category != nil {
				opt.Category = string(*b.Category)
			}
			out = append(out, opt)
		}
	}
	return out
}

func choiceSupported(choices []ConfigChoice, value string) bool {
	return slices.ContainsFunc(choices, func(ch ConfigChoice) bool { return ch.Value == value })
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
	env := os.Environ()
	for _, m := range []map[string]string{cmdSpec.Env, extraEnv} {
		for k, v := range m {
			env = append(env, k+"="+v)
		}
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
	stderrBuf := &boundedBuffer{max: maxStderrBytes}
	cmd.Stderr = stderrBuf

	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return nil, err
	}

	pt := &processTransport{
		cmd: cmd, stdin: stdin, stdout: stdout, stderrBuf: stderrBuf, waitDone: make(chan struct{}),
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

func (b *boundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if excess := b.buf.Len() + len(p) - b.max; excess > 0 {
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
