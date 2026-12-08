// Package ptyhost manages daemon-hosted interactive foreground PTY sessions.
//
// Each session runs a real pseudo-terminal (via github.com/creack/pty) paired
// with a headless Ghostty VT emulator (github.com/egoist/mygo/plugins/terminal).
// Attached GUI clients subscribe via per-client Mirror frames (preventing TUI
// cursor drift on resize or reconnect), while CLI `swarx attach` clients
// can subscribe in raw byte-stream mode backed by a bounded ring buffer.
// Detaching or closing clients never terminates the underlying PTY process.
package ptyhost

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/creack/pty"
	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

// AttachMode selects how a client consumes a hosted PTY session stream.
type AttachMode string

const (
	// AttachModeMirror streams cell-accurate Ghostty Mirror frames preceded by
	// in-band resize frames whenever server dimensions change.
	AttachModeMirror AttachMode = "mirror"
	// AttachModeRaw streams an initial ring-buffer snapshot followed by live raw
	// PTY output bytes (for CLI `swarx attach`).
	AttachModeRaw AttachMode = "raw"
)

const (
	defaultCols            = 80
	defaultRows            = 24
	defaultCellW           = 8
	defaultCellH           = 16
	mirrorDueRetryDelay    = 20 * time.Millisecond
	clientSendQueueDepth   = 256
	defaultActivitySilence = 3 * time.Second
)

// StartOptions configures a new daemon-hosted PTY session.
type StartOptions struct {
	ID              string
	WorkspaceID     string
	TaskID          string
	TabID           string
	Command         string
	Args            []string
	Argv            []string
	Cwd             string
	Env             map[string]string
	Cols            int
	Rows            int
	CellW           int
	CellH           int
	RingBufferBytes   int
	DisableMirror     bool
	SilenceTimeout    time.Duration
	AGYImportSourceID string
}

// ColorRGB is a wire-safe sRGB color tuple used to sync window themes to the
// daemon's headless terminal emulator.
type ColorRGB struct {
	R uint8 `json:"r"`
	G uint8 `json:"g"`
	B uint8 `json:"b"`
	A uint8 `json:"a"`
}

// ThemePayload serializes a terminal.Theme for daemon-side UseTheme syncing.
type ThemePayload struct {
	Foreground ColorRGB     `json:"foreground"`
	Background ColorRGB     `json:"background"`
	Cursor     ColorRGB     `json:"cursor"`
	Palette    [16]ColorRGB `json:"palette"`
}

func colorRGBFrom(c ui.Color) ColorRGB { return ColorRGB{R: c.R, G: c.G, B: c.B, A: c.A} }
func (c ColorRGB) toUIColor() ui.Color { return ui.Color{R: c.R, G: c.G, B: c.B, A: c.A} }

// ThemePayloadFrom converts a *terminal.Theme to a wire-safe ThemePayload.
func ThemePayloadFrom(th *terminal.Theme) *ThemePayload {
	if th == nil {
		return nil
	}
	p := &ThemePayload{
		Foreground: colorRGBFrom(th.Foreground),
		Background: colorRGBFrom(th.Background),
		Cursor:     colorRGBFrom(th.Cursor),
	}
	for i, c := range th.Palette {
		p.Palette[i] = colorRGBFrom(c)
	}
	return p
}

// ToTerminalTheme converts a ThemePayload back into a *terminal.Theme.
func (p *ThemePayload) ToTerminalTheme() *terminal.Theme {
	if p == nil {
		return nil
	}
	th := &terminal.Theme{
		Foreground: p.Foreground.toUIColor(),
		Background: p.Background.toUIColor(),
		Cursor:     p.Cursor.toUIColor(),
	}
	for i, c := range p.Palette {
		th.Palette[i] = c.toUIColor()
	}
	return th
}

// ManagerOption configures a Manager.
type ManagerOption func(*Manager)

// WithSessionCallback installs a hook invoked whenever a session starts,
// resizes, or exits (used by swarxd to persist state and broadcast SSE).
func WithSessionCallback(fn func(protocol.PTYSession)) ManagerOption {
	return func(m *Manager) { m.onSession = fn }
}

// WithActivityCallback installs a hook invoked whenever a PTY session's
// activity state or foreground provider changes.
func WithActivityCallback(fn func(protocol.PTYActivity)) ManagerOption {
	return func(m *Manager) { m.onActivity = fn }
}

// Manager owns the lifecycle of all foreground PTY sessions hosted by swarxd.
type Manager struct {
	mu              sync.RWMutex
	sessions        map[string]*Session
	onSession       func(protocol.PTYSession)
	onActivity      func(protocol.PTYActivity)
	silenceDuration time.Duration
	agyDataDir      string
	mux             *http.ServeMux
}

// NewManager creates an empty PTY session manager.
func NewManager(opts ...ManagerOption) *Manager {
	m := &Manager{
		sessions:        make(map[string]*Session),
		silenceDuration: defaultActivitySilence,
	}
	if home, err := os.UserHomeDir(); err == nil {
		m.agyDataDir = filepath.Join(home, ".gemini", "antigravity-cli")
	}
	for _, opt := range opts {
		if opt != nil {
			opt(m)
		}
	}
	m.mux = m.buildMux()
	return m
}

// Start launches a new persistent PTY session and registers it in the manager.
func (m *Manager) Start(opts StartOptions) (*Session, error) {
	if opts.ID == "" {
		opts.ID = NewSessionID()
	}
	opts.Cols = cmp.Or(max(opts.Cols, 0), defaultCols)
	opts.Rows = cmp.Or(max(opts.Rows, 0), defaultRows)
	opts.CellW = cmp.Or(max(opts.CellW, 0), defaultCellW)
	opts.CellH = cmp.Or(max(opts.CellH, 0), defaultCellH)

	argv := opts.Argv
	executable, cmdDisplay := opts.Command, strings.Join(argv, " ")
	if len(argv) == 0 {
		argv, cmdDisplay = resolveCommand(opts.Command, opts.Args)
		executable = ""
	}
	if len(argv) == 0 || argv[0] == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "empty PTY command")
	}
	executable = cmp.Or(executable, argv[0])

	cwd := opts.Cwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	ptyEnv := maps.Clone(opts.Env)
	if ptyEnv == nil {
		ptyEnv = make(map[string]string)
	}
	ptyEnv["SWARX_PTY_SESSION_ID"] = opts.ID
	for key, value := range map[string]string{"SWARX_TASK_ID": opts.TaskID, "SWARX_TAB_ID": opts.TabID} {
		if _, exists := ptyEnv[key]; !exists && strings.TrimSpace(value) != "" {
			ptyEnv[key] = value
		}
	}

	cmd := exec.Command(executable, argv[1:]...)
	cmd.Args[0] = argv[0]
	cmd.Dir = cwd
	cmd.Env = buildPTYEnv(ptyEnv)

	ws := &pty.Winsize{
		Cols: uint16(opts.Cols), Rows: uint16(opts.Rows),
		X: uint16(opts.Cols * opts.CellW), Y: uint16(opts.Rows * opts.CellH),
	}
	recovery, err := m.prepareAGYResume(argv, cwd, opts.Env, opts.AGYImportSourceID)
	if err != nil {
		return nil, err
	}
	ptmx, err := pty.StartWithSize(cmd, ws)
	if err != nil {
		return nil, protocol.WrapError(protocol.ErrInternal, "start PTY process failed", err)
	}

	silenceDur := cmp.Or(max(opts.SilenceTimeout, 0), max(m.silenceDuration, 0), defaultActivitySilence)
	now := time.Now().UTC()

	s := &Session{
		id:              opts.ID,
		workspaceID:     opts.WorkspaceID,
		taskID:          opts.TaskID,
		launchTaskID:    opts.TaskID,
		tabID:           opts.TabID,
		command:         cmdDisplay,
		cwd:             cwd,
		createdAt:       now,
		shellSession:    isShellCommand(argv[0]),
		cmd:             cmd,
		ptmx:            ptmx,
		ring:            newRingBuffer(opts.RingBufferBytes),
		cols:            opts.Cols,
		rows:            opts.Rows,
		cellW:           opts.CellW,
		cellH:           opts.CellH,
		status:          protocol.PTYRunning,
		activityState:   protocol.AgentTabIdle,
		activityAt:      now,
		silenceDuration: silenceDur,
		clients:         make(map[uint64]*Client),
		waitDone:        make(chan struct{}),
		readDone:        make(chan struct{}),
		onChange:        m.onSession,
		onActivity:      m.onActivity,
	}
	if s.shellSession {
		s.refreshForegroundLocked()
	} else {
		s.foregroundProvider = foregroundAgent(argv)
		if isForegroundAgent(s.foregroundProvider) {
			s.foregroundSessionID = foregroundSessionID(argv)
		}
	}

	if recovery != nil {
		if recovery.awaitingImport && recovery.observation != nil {
			s.recovery = &protocol.PTYRecovery{
				State:                "awaiting_import",
				SourceConversationID: recovery.importSourceID,
				SourceApp:            recovery.sourceApp,
			}
		} else {
			state := "unconfirmed"
			if recovery.observation != nil {
				state = "checking"
			}
			s.recovery = &protocol.PTYRecovery{State: state}
		}
	}

	if !opts.DisableMirror {
		if err := s.initHeadlessTerminal(opts.Cols, opts.Rows, opts.CellW, opts.CellH); err != nil {
			_ = ptmx.Close()
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
				_, _ = cmd.Process.Wait()
			}
			return nil, protocol.WrapError(protocol.ErrInternal, "init headless Ghostty terminal failed", err)
		}
	}

	m.mu.Lock()
	if _, exists := m.sessions[s.id]; exists {
		m.mu.Unlock()
		_ = s.Close()
		return nil, protocol.Errorf(protocol.ErrConflict, "PTY session %q already exists", s.id)
	}
	m.sessions[s.id] = s
	m.mu.Unlock()

	go s.waitLoop()
	go s.readLoop()

	m.notify(s.Metadata())
	if s.shellSession || isAGYProgram(argv) {
		go s.watchForeground()
	}
	if recovery != nil && recovery.observation != nil {
		go s.observeAGYResume(recovery, 20*time.Second, 3*time.Second)
	}
	return s, nil
}

// Get returns a session by ID.
func (m *Manager) Get(id string) (*Session, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	s, ok := m.sessions[id]
	return s, ok
}

func (m *Manager) lookup(id string) (*Session, error) {
	s, ok := m.Get(id)
	if !ok {
		return nil, protocol.Errorf(protocol.ErrNotFound, "PTY session %q not found", id)
	}
	return s, nil
}

// List returns metadata snapshots for all tracked sessions, oldest first.
func (m *Manager) List() []protocol.PTYSession {
	m.mu.RLock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.mu.RUnlock()

	out := make([]protocol.PTYSession, 0, len(sessions))
	for _, s := range sessions {
		out = append(out, s.Metadata())
	}
	slices.SortFunc(out, func(a, b protocol.PTYSession) int {
		if c := a.CreatedAt.Compare(b.CreatedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// Resize updates the dimensions of the specified PTY session.
func (m *Manager) Resize(id string, cols, rows, cellW, cellH int) error {
	s, err := m.lookup(id)
	if err != nil {
		return err
	}
	return s.ResizePixels(cols, rows, cellW, cellH)
}

// ClearScreen clears scrollback and lines above the prompt on the server VT.
func (m *Manager) ClearScreen(id string) error {
	s, err := m.lookup(id)
	if err != nil {
		return err
	}
	s.ClearScreen()
	return nil
}

// UseTheme applies window theme colors to the server's headless terminal.
func (m *Manager) UseTheme(id string, theme *terminal.Theme) error {
	s, err := m.lookup(id)
	if err != nil {
		return err
	}
	s.UseTheme(theme)
	return nil
}

// CloseSession terminates a session's PTY process and removes it from the manager.
func (m *Manager) CloseSession(id string) error {
	m.mu.Lock()
	s, ok := m.sessions[id]
	if ok {
		delete(m.sessions, id)
	}
	m.mu.Unlock()
	if !ok {
		return protocol.Errorf(protocol.ErrNotFound, "PTY session %q not found", id)
	}
	return s.Close()
}

// Shutdown gracefully terminates all managed PTY sessions.
func (m *Manager) Shutdown() {
	m.mu.Lock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	clear(m.sessions)
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, s := range sessions {
		wg.Go(func() { _ = s.Close() })
	}
	wg.Wait()
}

// ReportActivity applies an explicit Layer-1 CLI lifecycle hook transition to a
// session, overriding fallback PTY output silence heuristics.
func (m *Manager) ReportActivity(id string, state protocol.AgentTabStatus, source string) (protocol.PTYActivity, error) {
	if !state.Valid() {
		return protocol.PTYActivity{}, protocol.Errorf(protocol.ErrInvalidArgument, "invalid pty activity state %q", state)
	}
	s, err := m.lookup(id)
	if err != nil {
		return protocol.PTYActivity{}, err
	}
	return s.ReportHookActivity(state, source), nil
}

func (m *Manager) notify(meta protocol.PTYSession) {
	if m.onSession != nil {
		m.onSession(meta)
	}
}

// ptyReplyConn bridges server-side headless terminal query replies (e.g. DSR,
// DA, OSC 10/11 color queries) back to the live PTY master descriptor.
// Read blocks until closed because Session.readLoop feeds PTY output directly
// into srvTerm.Feed under s.vtMu for strict ordering with Mirror.Frame().
type ptyReplyConn struct {
	write func([]byte) (int, error)
	once  sync.Once
	done  chan struct{}
}

func newPTYReplyConn(write func([]byte) (int, error)) *ptyReplyConn {
	return &ptyReplyConn{write: write, done: make(chan struct{})}
}

func (c *ptyReplyConn) Read(_ []byte) (int, error) { <-c.done; return 0, io.EOF }
func (c *ptyReplyConn) Write(p []byte) (int, error) {
	select {
	case <-c.done:
		return 0, io.ErrClosedPipe
	default:
		return c.write(p)
	}
}
func (c *ptyReplyConn) Close() error { c.once.Do(func() { close(c.done) }); return nil }

// Session represents a single persistent foreground PTY process and its
// headless Ghostty VT state.
type Session struct {
	id           string
	workspaceID  string
	taskID       string
	launchTaskID string
	tabID        string
	command      string
	cwd          string
	createdAt    time.Time
	shellSession bool

	cmd  *exec.Cmd
	ptmx *os.File

	writeMu          sync.Mutex // serializes writes to ptmx
	managedBindingMu sync.Mutex
	lastManagedPID   int
	lastManagedID    string

	vtMu    sync.Mutex // serializes headless srvTerm access + size fields
	srvTerm *terminal.Terminal
	cols    int
	rows    int
	cellW   int
	cellH   int

	ring *ringBuffer

	mu                 sync.Mutex // guards lifecycle status, activity & client registry
	status             protocol.PTYStatus
	lastLocalCwd       string
	recovery           *protocol.PTYRecovery
	exited             bool
	exitCode           int
	closed             bool
	activityState      protocol.AgentTabStatus
	hookDriven         bool
	activitySource     string
	activityAt         time.Time
	activityGen        uint64
	foregroundGroup     int
	hookSessionGroup    int
	foregroundProvider  string
	foregroundSessionID string
	silenceDuration    time.Duration
	silenceTimer       *time.Timer
	nextClient         uint64
	clients            map[uint64]*Client

	agyContext         *protocol.AGYActivityContext
	agyContextRevision uint64

	waitDone   chan struct{}
	readDone   chan struct{}
	onChange   func(protocol.PTYSession)
	onActivity func(protocol.PTYActivity)
}

func (s *Session) initHeadlessTerminal(cols, rows, cellW, cellH int) error {
	if err := terminal.Load(); err != nil {
		return err
	}
	bridge := newPTYReplyConn(s.WriteInput)
	srvTerm, err := terminal.New(terminal.Options{
		Conn:          bridge,
		ClipboardRead: terminal.ClipboardForward,
		NoExitMessage: true,
	})
	if err != nil {
		_ = bridge.Close()
		return err
	}
	srvTerm.ResizePixels(cols, rows, cellW, cellH)
	s.srvTerm = srvTerm
	return nil
}

// ID returns the unique session identifier.
func (s *Session) ID() string { return s.id }

// TaskID returns the current bound task ID for this session.
func (s *Session) TaskID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.taskID
}

// SetTaskID updates the bound task ID for this live session.
func (s *Session) SetTaskID(taskID string) {
	s.mu.Lock()
	s.taskID = strings.TrimSpace(taskID)
	s.mu.Unlock()
}

// SetForegroundSession records an authoritative hook-reported session identity
// for the current foreground agent process, superseding initial launch argv
// until the foreground process changes. If a shell session's actual foreground
// process is not a matching agent (e.g. already returned to the shell), it is
// not spoofed.
func (s *Session) SetForegroundSession(provider, sessionID string) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "antigravity" {
		provider = protocol.AgentAntigravity
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return
	}
	s.mu.Lock()
	if s.shellSession {
		s.refreshForegroundLocked()
	}
	if !isForegroundAgent(s.foregroundProvider) || (provider != "" && s.foregroundProvider != provider) {
		s.mu.Unlock()
		return
	}
	if s.agyContext != nil {
		s.mu.Unlock()
		return
	}
	changed := s.foregroundSessionID != sessionID
	s.foregroundSessionID = sessionID
	s.hookSessionGroup = s.foregroundGroup
	if !s.shellSession && s.hookSessionGroup == 0 {
		s.hookSessionGroup = -1
	}
	if changed {
		s.activityAt = time.Now().UTC()
	}
	act := s.activitySnapshotLocked()
	cb := s.onActivity
	s.mu.Unlock()
	s.emitActivity(changed, cb, act)
}

func (s *Session) frame(typ protocol.PTYFrameType) protocol.PTYFrame {
	return protocol.PTYFrame{Type: typ, SessionID: s.id, Timestamp: time.Now().UTC()}
}

func (s *Session) stopSilenceTimerLocked() {
	if s.silenceTimer != nil {
		s.silenceTimer.Stop()
		s.silenceTimer = nil
	}
	s.activityGen++
}

func (s *Session) emitActivity(changed bool, cb func(protocol.PTYActivity), act protocol.PTYActivity) {
	if changed && cb != nil {
		cb(act)
	}
}

func (s *Session) snapshotClientsLocked(mode AttachMode) []*Client {
	targets := make([]*Client, 0, len(s.clients))
	for _, c := range s.clients {
		if mode == "" || c.mode == mode {
			targets = append(targets, c)
		}
	}
	return targets
}

func (s *Session) snapshotClients(mode AttachMode) []*Client {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snapshotClientsLocked(mode)
}

func (s *Session) activitySnapshotLocked() protocol.PTYActivity {
	act := protocol.PTYActivity{
		SessionID:          s.id,
		TabID:              s.tabID,
		State:              s.activityState,
		HookDriven:         s.hookDriven,
		ForegroundProvider:  s.foregroundProvider,
		ForegroundSessionID: s.foregroundSessionID,
		Source:             s.activitySource,
		UpdatedAt:          s.activityAt,
	}
	if s.exited {
		code := s.exitCode
		act.ExitCode = &code
	} else if s.agyContext != nil {
		snapshot := *s.agyContext
		act.AGYContext = &snapshot
	}
	return act
}

// Metadata returns the current wire-safe protocol.PTYSession snapshot.
func (s *Session) Metadata() protocol.PTYSession {
	s.vtMu.Lock()
	cols, rows := s.cols, s.rows
	s.vtMu.Unlock()

	s.mu.Lock()
	if s.agyContext != nil && !s.exited && !s.closed {
		s.refreshForegroundLocked()
	}
	status, taskID, lastLocalCwd := s.status, s.taskID, s.lastLocalCwd
	var recovery *protocol.PTYRecovery
	if s.recovery != nil {
		snapshot := *s.recovery
		recovery = &snapshot
	}
	act := s.activitySnapshotLocked()
	s.mu.Unlock()

	var nativeArgv []string
	if s.cmd != nil && protocol.NativeResumeID(s.cmd.Args) != "" && (s.cmd.Args[0] == s.cmd.Path || s.cmd.Args[0] == filepath.Base(s.cmd.Path)) {
		nativeArgv = slices.Clone(s.cmd.Args)
	}
	return protocol.PTYSession{
		NativeResumeArgv: nativeArgv,
		Recovery:         recovery,
		ID:               s.id,
		WorkspaceID:      s.workspaceID,
		TaskID:           taskID,
		TabID:            s.tabID,
		Command:          s.command,
		Cwd:              s.cwd,
		LastLocalCwd:     lastLocalCwd,
		Cols:             cols,
		Rows:             rows,
		Status:           status,
		CreatedAt:        s.createdAt,
		Activity:         &act,
	}
}

// ReportHookActivity transitions the session into hookDriven mode and applies
// an authoritative Layer-1 CLI lifecycle state.
func (s *Session) ReportHookActivity(state protocol.AgentTabStatus, source string) protocol.PTYActivity {
	if !state.Valid() {
		state = protocol.AgentTabIdle
	}
	source = strings.TrimSpace(source)
	s.mu.Lock()
	if s.exited || s.closed {
		act := s.activitySnapshotLocked()
		s.mu.Unlock()
		return act
	}
	changed := s.shellSession && s.refreshForegroundLocked()
	provider, _, _ := strings.Cut(source, ":")
	provider = strings.ToLower(provider)
	switch {
	case isAGYName(provider):
		provider = protocol.AgentAntigravity
	case provider != protocol.AgentCodex:
		provider = ""
	}
	if !s.shellSession || provider == "" || s.foregroundProvider == provider {
		s.stopSilenceTimerLocked()
		changed = changed || !s.hookDriven || s.activityState != state || s.activitySource != source
		s.hookDriven = true
		s.activityState = state
		s.activitySource = source
		s.activityAt = time.Now().UTC()
	}
	act, cb := s.activitySnapshotLocked(), s.onActivity
	s.mu.Unlock()
	s.emitActivity(changed, cb, act)
	return act
}

func (s *Session) noteOutputActivity() {
	s.mu.Lock()
	if s.exited || s.closed || s.hookDriven {
		s.mu.Unlock()
		return
	}
	s.stopSilenceTimerLocked()
	gen := s.activityGen
	changed := s.activityState != protocol.AgentTabWorking
	s.activityState = protocol.AgentTabWorking
	s.activitySource = "pty_output"
	s.activityAt = time.Now().UTC()
	dur := cmp.Or(max(s.silenceDuration, 0), defaultActivitySilence)
	s.silenceTimer = time.AfterFunc(dur, func() { s.handleSilenceTimeout(gen) })
	act, cb := s.activitySnapshotLocked(), s.onActivity
	s.mu.Unlock()
	s.emitActivity(changed, cb, act)
}

func (s *Session) handleSilenceTimeout(gen uint64) {
	s.mu.Lock()
	if s.exited || s.closed || s.hookDriven || s.activityGen != gen {
		s.mu.Unlock()
		return
	}
	changed := s.shellSession && s.refreshForegroundLocked()
	hasOtherForegroundJob := s.shellSession &&
		s.foregroundGroup > 0 && s.foregroundGroup != s.cmd.Process.Pid &&
		!isForegroundAgent(s.foregroundProvider)
	if hasOtherForegroundJob {
		s.silenceTimer = time.AfterFunc(s.silenceDuration, func() { s.handleSilenceTimeout(gen) })
	} else {
		s.silenceTimer = nil
		changed = changed || s.activityState != protocol.AgentTabIdle
		s.activityState = protocol.AgentTabIdle
		s.activitySource = "pty_silence"
		s.activityAt = time.Now().UTC()
	}
	act, cb := s.activitySnapshotLocked(), s.onActivity
	s.mu.Unlock()
	s.emitActivity(changed, cb, act)
}

// IsAlive reports whether the underlying PTY child process is still running.
func (s *Session) IsAlive() bool {
	s.mu.Lock()
	exited := s.exited
	s.mu.Unlock()
	if exited || s.cmd == nil || s.cmd.Process == nil {
		return false
	}
	return syscall.Kill(s.cmd.Process.Pid, 0) == nil
}

// ExitCode returns the exit code and true once the child process has exited.
func (s *Session) ExitCode() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.exitCode, s.exited
}

// Size returns the current terminal cell grid size.
func (s *Session) Size() (cols, rows int) {
	s.vtMu.Lock()
	defer s.vtMu.Unlock()
	return s.cols, s.rows
}

// WriteInput sends raw user input bytes to the PTY child process.
func (s *Session) WriteInput(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	s.mu.Lock()
	if s.closed || s.exited {
		s.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	s.mu.Unlock()

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	return s.ptmx.Write(p)
}

// ResizePixels applies a cell and pixel resize atomically to both the kernel PTY
// and the server-side headless terminal, then signals all attached clients so
// Mirror clients emit an in-band PTYFrameResize strictly before frames of the
// new size.
func (s *Session) ResizePixels(cols, rows, cellW, cellH int) error {
	if cols <= 0 || rows <= 0 {
		return protocol.NewError(protocol.ErrInvalidArgument, "PTY cols and rows must be positive")
	}
	s.mu.Lock()
	if s.closed || s.exited {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	s.vtMu.Lock()
	cellW, cellH = cmp.Or(max(cellW, 0), s.cellW), cmp.Or(max(cellH, 0), s.cellH)
	if cols == s.cols && rows == s.rows && cellW == s.cellW && cellH == s.cellH {
		s.vtMu.Unlock()
		return nil
	}
	ws := &pty.Winsize{Cols: uint16(cols), Rows: uint16(rows), X: uint16(cols * cellW), Y: uint16(rows * cellH)}
	if err := pty.Setsize(s.ptmx, ws); err != nil {
		s.vtMu.Unlock()
		return protocol.WrapError(protocol.ErrInternal, "resize PTY failed", err)
	}
	s.cols, s.rows, s.cellW, s.cellH = cols, rows, cellW, cellH
	if s.srvTerm != nil {
		s.srvTerm.ResizePixels(cols, rows, cellW, cellH)
	}
	s.vtMu.Unlock()

	s.notifyMirrorClients()
	f := s.frame(protocol.PTYFrameResize)
	f.Cols, f.Rows, f.CellW, f.CellH = cols, rows, cellW, cellH
	s.broadcastRawFrame(f)
	if s.onChange != nil {
		s.onChange(s.Metadata())
	}
	return nil
}

// ClearScreen clears the server-side terminal scrollback and lines above the
// cursor (when not on the alternate screen) and notifies mirror clients.
func (s *Session) ClearScreen() bool {
	s.vtMu.Lock()
	cleared := s.srvTerm != nil && s.srvTerm.ClearScreen()
	s.vtMu.Unlock()
	if cleared {
		s.ring.Reset()
		s.notifyMirrorClients()
	}
	return cleared
}

// UseTheme updates the headless server terminal's default colors so programs
// querying OSC 4/10/11/12 or mode 2031 receive the active window's palette.
func (s *Session) UseTheme(theme *terminal.Theme) {
	if theme == nil {
		return
	}
	s.vtMu.Lock()
	if s.srvTerm != nil {
		s.srvTerm.UseTheme(theme)
	}
	s.vtMu.Unlock()
}

// feedOutput owns p until the raw clients finish reading their queued frames.
func (s *Session) feedOutput(p []byte, trackActivity bool) {
	s.ring.Write(p)
	s.vtMu.Lock()
	if s.srvTerm != nil {
		s.srvTerm.Feed(p)
	}
	s.vtMu.Unlock()

	s.notifyMirrorClients()
	if trackActivity {
		s.noteOutputActivity()
	}
	f := s.frame(protocol.PTYFrameOutput)
	f.Data = p
	s.broadcastRawFrame(f)
}

func (s *Session) readLoop() {
	defer close(s.readDone)
	buf := make([]byte, 32*1024)
	for {
		n, err := s.ptmx.Read(buf)
		if n > 0 {
			s.feedOutput(slices.Clone(buf[:n]), true)
		}
		if err != nil {
			break
		}
	}

	// Wait for waitLoop so exitCode is finalized before broadcasting PTYFrameExited.
	<-s.waitDone

	s.mu.Lock()
	code := s.exitCode
	s.status = protocol.PTYExited
	clients := s.snapshotClientsLocked("")
	s.mu.Unlock()

	for _, c := range clients {
		c.signalExit(code)
	}
	if s.onChange != nil {
		s.onChange(s.Metadata())
	}
}

func (s *Session) waitLoop() {
	defer close(s.waitDone)
	err := s.cmd.Wait()
	code := 0
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			code = exitErr.ExitCode()
		} else {
			code = -1
		}
	}
	s.mu.Lock()
	s.stopSilenceTimerLocked()
	s.exited = true
	s.exitCode = code
	s.status = protocol.PTYExited
	if code == 0 {
		s.activityState = protocol.AgentTabIdle
	} else {
		s.activityState = protocol.AgentTabError
	}
	s.activitySource = "process_exit"
	s.activityAt = time.Now().UTC()
	if s.recovery != nil && (s.recovery.State == "checking" || s.recovery.State == "awaiting_import") {
		s.recovery = &protocol.PTYRecovery{State: "unconfirmed"}
	}
	act, cb := s.activitySnapshotLocked(), s.onActivity
	s.mu.Unlock()
	s.emitActivity(true, cb, act)
}

// Close terminates the underlying PTY process, detaches all clients, and frees
// the headless Ghostty terminal resources.
func (s *Session) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	s.stopSilenceTimerLocked()
	clients := s.snapshotClientsLocked("")
	s.mu.Unlock()

	for _, c := range clients {
		_ = c.Close()
	}

	_ = s.ptmx.Close()
	if s.cmd != nil && s.cmd.Process != nil {
		_ = s.cmd.Process.Signal(syscall.SIGHUP)
		select {
		case <-s.waitDone:
		case <-time.After(2 * time.Second):
			_ = s.cmd.Process.Kill()
			select {
			case <-s.waitDone:
			case <-time.After(500 * time.Millisecond):
			}
		}
	}

	select {
	case <-s.readDone:
	case <-time.After(500 * time.Millisecond):
	}

	s.vtMu.Lock()
	if s.srvTerm != nil {
		_ = s.srvTerm.Close()
		s.srvTerm = nil
	}
	s.vtMu.Unlock()
	return nil
}

// Attach attaches a new independent client to this session. Closing the returned
// Client detaches only that client and never terminates the underlying PTY.
func (s *Session) Attach(mode AttachMode) (*Client, error) {
	mode = cmp.Or(mode, AttachModeMirror)
	if mode != AttachModeMirror && mode != AttachModeRaw {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "unsupported attach mode %q", mode)
	}

	s.vtMu.Lock()
	cols, rows, cellW, cellH := s.cols, s.rows, s.cellW, s.cellH
	var m *terminal.Mirror
	if mode == AttachModeMirror {
		if s.srvTerm == nil {
			s.vtMu.Unlock()
			return nil, protocol.NewError(protocol.ErrInternal, "mirror mode unavailable on this PTY session")
		}
		var err error
		m, err = s.srvTerm.NewMirror()
		if err != nil {
			s.vtMu.Unlock()
			return nil, protocol.WrapError(protocol.ErrInternal, "create terminal mirror failed", err)
		}
	}
	s.vtMu.Unlock()

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		if m != nil {
			s.vtMu.Lock()
			m.Close()
			s.vtMu.Unlock()
		}
		return nil, protocol.NewError(protocol.ErrConflict, "PTY session is closed")
	}
	s.nextClient++
	id := s.nextClient
	alreadyExited, exitCode := s.exited, s.exitCode

	c := &Client{
		id:      id,
		session: s,
		mode:    mode,
		mirror:  m,
		frames:  make(chan protocol.PTYFrame, clientSendQueueDepth),
		dirty:   make(chan struct{}, 1),
		exitCh:  make(chan int, 1),
		done:    make(chan struct{}),
	}

	if mode == AttachModeRaw {
		// Seed raw client with initial size and chronological ring buffer snapshot
		// before subscribing to live output frames.
		rf := c.frame(protocol.PTYFrameResize)
		rf.Cols, rf.Rows, rf.CellW, rf.CellH = cols, rows, cellW, cellH
		c.enqueue(rf)
		if snap := s.ring.Bytes(); len(snap) > 0 {
			sf := c.frame(protocol.PTYFrameSnapshot)
			sf.Data = snap
			c.enqueue(sf)
		}
	}

	s.clients[id] = c
	s.mu.Unlock()

	if mode == AttachModeMirror {
		go c.mirrorLoop()
		c.markDirty()
	}
	if alreadyExited {
		c.signalExit(exitCode)
	}
	return c, nil
}

func (s *Session) detachClient(c *Client) {
	s.mu.Lock()
	delete(s.clients, c.id)
	s.mu.Unlock()

	if c.mirror != nil {
		s.vtMu.Lock()
		if !c.mirrorClosed {
			c.mirrorClosed = true
			c.mirror.Close()
		}
		s.vtMu.Unlock()
	}
}

func (s *Session) notifyMirrorClients() {
	for _, c := range s.snapshotClients(AttachModeMirror) {
		c.markDirty()
	}
}

func (s *Session) broadcastRawFrame(f protocol.PTYFrame) {
	for _, c := range s.snapshotClients(AttachModeRaw) {
		fCopy := f
		fCopy.Seq = c.nextSeq()
		c.enqueue(fCopy)
	}
}

// Client is an attached viewer/controller of a Session.
type Client struct {
	id      uint64
	session *Session
	mode    AttachMode

	mirror       *terminal.Mirror
	mirrorClosed bool // guarded by session.vtMu

	frames chan protocol.PTYFrame
	dirty  chan struct{}
	exitCh chan int
	done   chan struct{}

	seq       atomic.Uint64
	closeOnce sync.Once
	exitOnce  sync.Once

	sendMu     sync.Mutex
	framesDone bool

	initialized bool
	sentCols    int
	sentRows    int
	sentCellW   int
	sentCellH   int
}

// Frames returns the channel of outbound protocol.PTYFrame messages for this
// attached client. It closes when the client is closed or after the final
// PTYFrameExited frame has been delivered.
func (c *Client) Frames() <-chan protocol.PTYFrame { return c.frames }

// WriteInput forwards input bytes to the hosted PTY process.
func (c *Client) WriteInput(p []byte) (int, error) { return c.session.WriteInput(p) }

// Resize resizes the hosted PTY session.
func (c *Client) Resize(cols, rows, cellW, cellH int) error {
	return c.session.ResizePixels(cols, rows, cellW, cellH)
}

// ClearScreen requests a server-side terminal clear.
func (c *Client) ClearScreen() bool { return c.session.ClearScreen() }

// Close detaches this client without affecting the underlying PTY process or
// other attached clients.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		close(c.done)
		c.session.detachClient(c)
		if c.mode == AttachModeRaw {
			c.closeFrames()
		}
	})
	return nil
}

func (c *Client) nextSeq() uint64 { return c.seq.Add(1) }

func (c *Client) frame(typ protocol.PTYFrameType) protocol.PTYFrame {
	f := c.session.frame(typ)
	f.Seq = c.nextSeq()
	return f
}

func (c *Client) markDirty() {
	select {
	case c.dirty <- struct{}{}:
	default:
	}
}

func (c *Client) signalExit(code int) {
	c.exitOnce.Do(func() {
		if c.mode == AttachModeMirror {
			select {
			case c.exitCh <- code:
			default:
			}
			return
		}
		exitCode := code
		f := c.frame(protocol.PTYFrameExited)
		f.ExitCode = &exitCode
		c.enqueue(f)
		c.closeFrames()
	})
}

func (c *Client) enqueue(f protocol.PTYFrame) bool {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.framesDone {
		return false
	}
	select {
	case c.frames <- f:
		return true
	case <-c.done:
		return false
	default:
		// Slow raw consumer backpressure: drop oldest non-control frame to keep live stream moving.
		if f.Type == protocol.PTYFrameOutput {
			select {
			case <-c.frames:
			default:
			}
			select {
			case c.frames <- f:
				return true
			default:
				return false
			}
		}
		// Control/mirror frames wait boundedly or until detach.
		select {
		case c.frames <- f:
			return true
		case <-c.done:
			return false
		}
	}
}

func (c *Client) closeFrames() {
	c.sendMu.Lock()
	if !c.framesDone {
		c.framesDone = true
		close(c.frames)
	}
	c.sendMu.Unlock()
}

// mirrorLoop coalesces server VT updates into Mirror.Frame() emissions, honors
// mode 2026 synchronized-output holds via a retry timer when due==true, and
// guarantees in-band PTYFrameResize precedes any Mirror frame at a new size.
func (c *Client) mirrorLoop() {
	defer c.closeFrames()

	var dueTimer *time.Timer
	var dueCh <-chan time.Time
	stopDue := func() {
		if dueTimer != nil {
			dueTimer.Stop()
			dueTimer, dueCh = nil, nil
		}
	}
	defer stopDue()

	armDue := func() {
		if dueTimer == nil {
			dueTimer = time.NewTimer(mirrorDueRetryDelay)
		} else {
			dueTimer.Reset(mirrorDueRetryDelay)
		}
		dueCh = dueTimer.C
	}

	flush := func() bool {
		s := c.session
		s.vtMu.Lock()
		if s.srvTerm == nil || c.mirrorClosed {
			s.vtMu.Unlock()
			return false
		}
		cols, rows, cellW, cellH := s.cols, s.rows, s.cellW, s.cellH
		frame, due := c.mirror.Frame()
		s.vtMu.Unlock()

		if due {
			armDue()
			return true
		}
		stopDue()

		if !c.initialized || cols != c.sentCols || rows != c.sentRows || cellW != c.sentCellW || cellH != c.sentCellH {
			rf := c.frame(protocol.PTYFrameResize)
			rf.Cols, rf.Rows, rf.CellW, rf.CellH = cols, rows, cellW, cellH
			if !c.enqueue(rf) {
				return false
			}
			c.initialized, c.sentCols, c.sentRows, c.sentCellW, c.sentCellH = true, cols, rows, cellW, cellH
		}
		if len(frame) > 0 {
			mf := c.frame(protocol.PTYFrameMirrorFrame)
			mf.Data = frame
			if !c.enqueue(mf) {
				return false
			}
		}
		return true
	}

	for {
		select {
		case <-c.done:
			return
		case <-c.dirty:
			if !flush() {
				return
			}
		case <-dueCh:
			dueTimer, dueCh = nil, nil
			if !flush() {
				return
			}
		case code := <-c.exitCh:
			// Flush any final screen updates before announcing process exit.
			_ = flush()
			exitCode := code
			ef := c.frame(protocol.PTYFrameExited)
			ef.ExitCode = &exitCode
			c.enqueue(ef)
			return
		}
	}
}

func NewSessionID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return "pty_" + hex.EncodeToString(b[:])
}

func resolveCommand(command string, args []string) ([]string, string) {
	command = strings.TrimSpace(command)
	if command == "" {
		shell := cmp.Or(os.Getenv("SHELL"), "/bin/sh")
		return []string{shell, "-l"}, filepath.Base(shell) + " -l"
	}
	if len(args) > 0 {
		argv := append([]string{command}, args...)
		return argv, strings.Join(argv, " ")
	}
	fields := strings.Fields(command)
	if len(fields) == 0 {
		return nil, ""
	}
	return fields, command
}

var strippedPTYEnvKeys = map[string]bool{
	"ANTIGRAVITY_CONVERSATION_ID": true,
	"ANTIGRAVITY_SOURCE_METADATA": true,
	"NO_COLOR":                    true,
	"CI":                          true,
	"CODEX_CI":                    true,
	"CODEX_SHELL":                 true,
	"CODEX_THREAD_ID":             true,
	"CODEX_TOOL_CALL_ID":          true,
	"FORCE_COLOR":                 true,
	"CLICOLOR_FORCE":              true,
	"TERM_PROGRAM":                true,
	"SWARX_TASK_ID":               true,
	"SWARX_TAB_ID":                true,
	"SWARX_WORKER_TOKEN":          true,
}

func buildPTYEnv(extra map[string]string) []string {
	rawEnv := os.Environ()
	env := make([]string, 0, len(rawEnv)+4)
	for _, entry := range rawEnv {
		if k, _, ok := strings.Cut(entry, "="); ok && !strippedPTYEnvKeys[k] {
			env = append(env, entry)
		}
	}
	set := func(k, v string) {
		prefix := k + "="
		for i, existing := range env {
			if strings.HasPrefix(existing, prefix) {
				env[i] = prefix + v
				return
			}
		}
		env = append(env, prefix+v)
	}
	set("TERM", "xterm-256color")
	set("COLORTERM", "truecolor")
	set("CLICOLOR", "1")
	if os.Getenv("LANG") == "" && os.Getenv("LC_ALL") == "" && os.Getenv("LC_CTYPE") == "" {
		set("LANG", "en_US.UTF-8")
	}
	for k, v := range extra {
		if k != "" {
			set(k, v)
		}
	}
	return env
}

func formatSessionError(err error) (int, protocol.ErrorEnvelope) {
	var pe *protocol.Error
	if errors.As(err, &pe) {
		return pe.HTTPStatus(), protocol.ErrorEnvelope{Error: pe}
	}
	pe = protocol.WrapError(protocol.ErrInternal, fmt.Sprintf("%v", err), err)
	return pe.HTTPStatus(), protocol.ErrorEnvelope{Error: pe}
}
