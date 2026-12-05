package acp

import (
	"context"
	"sync"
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

func (s *sessionState) DriverName() string                { return s.driverName }
func (s *sessionState) Capabilities() SessionCapabilities { return s.caps }
func (s *sessionState) Done() <-chan struct{}             { return s.done }

func (s *sessionState) Warnings() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]string{}, s.warnings...)
}

func (s *sessionState) emit(ev Event) {
	if s.onEvent != nil {
		s.onEvent(ev)
	}
}

func (s *sessionState) registerPermCancel(id string, cancel context.CancelFunc) {
	s.permMu.Lock()
	if s.permCancels == nil {
		s.permCancels = make(map[string]context.CancelFunc)
	}
	s.permCancels[id] = cancel
	s.permMu.Unlock()
}

func (s *sessionState) unregisterPermCancel(id string) {
	s.permMu.Lock()
	delete(s.permCancels, id)
	s.permMu.Unlock()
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
