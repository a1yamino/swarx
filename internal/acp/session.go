package acp

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/stillpluto/swarx/internal/protocol"
)

// sessionState is the transport and permission lifecycle shared by both wire protocols.
// mu also guards the driver's current turn and catalog when accessed together.
type sessionState struct {
	driverName   string
	transport    Transport
	caps         SessionCapabilities
	onEvent      EventHandler
	onPermission PermissionHandler

	sessionCtx    context.Context
	sessionCancel context.CancelFunc
	closeOnce     sync.Once
	done          chan struct{}

	mu            sync.RWMutex
	configOptions []ConfigOption
	warnings      []string

	permMu      sync.Mutex
	permCancels map[string]context.CancelFunc
}

func newSessionState(driver string, transport Transport, spec SessionSpec) sessionState {
	ctx, cancel := context.WithCancel(context.Background())
	return sessionState{
		driverName: driver, transport: transport,
		onEvent: spec.OnEvent, onPermission: spec.OnPermission,
		sessionCtx: ctx, sessionCancel: cancel, done: make(chan struct{}),
	}
}

func openTransport(ctx context.Context, driverName string, factory TransportFactory, spec SessionSpec, resolve func() (CommandSpec, error), env map[string]string) (Transport, error) {
	if factory != nil {
		if env != nil {
			spec.Env = env
		}
		t, err := factory(ctx, spec)
		if err != nil {
			return nil, ClassifyError(driverName, err, "")
		}
		return t, nil
	}
	cmdSpec, err := resolve()
	if err != nil {
		return nil, err
	}
	if env == nil {
		env = spec.Env
	}
	t, err := startProcessTransport(cmdSpec, spec.Cwd, env)
	if err != nil {
		return nil, ClassifyError(driverName, err, "")
	}
	return t, nil
}

func (s *sessionState) DriverName() string                { return s.driverName }
func (s *sessionState) Capabilities() SessionCapabilities { return s.caps }
func (s *sessionState) Done() <-chan struct{}             { return s.done }

func (s *sessionState) ConfigOptions() []ConfigOption {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]ConfigOption, len(s.configOptions))
	for i, opt := range s.configOptions {
		copied := opt
		if len(opt.Choices) > 0 {
			copied.Choices = make([]ConfigChoice, len(opt.Choices))
			for j, ch := range opt.Choices {
				copied.Choices[j] = ch
				copied.Choices[j].ThinkingLevels = slices.Clone(ch.ThinkingLevels)
			}
		}
		out[i] = copied
	}
	return out
}

func (s *sessionState) setConfigOptions(opts []ConfigOption) {
	s.mu.Lock()
	s.configOptions = opts
	s.mu.Unlock()
}

func (s *sessionState) Warnings() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.warnings)
}

func (s *sessionState) recordWarning(sessionID, msg string) {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return
	}
	s.mu.Lock()
	if !slices.Contains(s.warnings, msg) {
		s.warnings = append(s.warnings, msg)
	}
	s.mu.Unlock()
	s.emit(Event{
		Type:      EventWarning,
		SessionID: sessionID,
		Timestamp: time.Now().UTC(),
		Warning:   msg,
	})
}

func (s *sessionState) emit(ev Event) {
	if s.onEvent != nil {
		s.onEvent(ev)
	}
}

func (s *sessionState) classifyErr(err error) *protocol.Error {
	var stderr string
	if s.transport != nil {
		stderr = s.transport.Stderr()
	}
	return ClassifyError(s.driverName, err, stderr)
}

func (s *sessionState) close(after func()) error {
	var closeErr error
	s.closeOnce.Do(func() {
		s.sessionCancel()
		s.cancelAllPermissions()
		if s.transport != nil {
			closeErr = s.transport.Close()
		}
		if after != nil {
			after()
		}
	})
	return closeErr
}

func (s *sessionState) withPermCancel(parent context.Context, key string) (context.Context, func()) {
	permCtx, cancel := context.WithCancel(parent)
	s.permMu.Lock()
	if s.permCancels == nil {
		s.permCancels = make(map[string]context.CancelFunc)
	}
	s.permCancels[key] = cancel
	s.permMu.Unlock()
	var stop func() bool
	if parent != s.sessionCtx {
		stop = context.AfterFunc(s.sessionCtx, cancel)
	}
	return permCtx, func() {
		if stop != nil {
			stop()
		}
		s.permMu.Lock()
		delete(s.permCancels, key)
		s.permMu.Unlock()
		cancel()
	}
}

func (s *sessionState) cancelAllPermissions() {
	s.permMu.Lock()
	cancels := s.permCancels
	s.permCancels = nil
	s.permMu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}
