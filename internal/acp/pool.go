package acp

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/stillpluto/swarx/internal/protocol"
)

// Registry maps canonical driver names and aliases (e.g., "antigravity"/"agy",
// "codex"/"codex-acp", or custom/non-ACP drivers) to Driver implementations.
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]Driver
}

// NewRegistry returns an empty driver Registry.
func NewRegistry() *Registry {
	return &Registry{drivers: make(map[string]Driver)}
}

// NewDefaultRegistry creates a Registry pre-populated with the built-in
// drivers (`antigravity`, `codex`, and native `pi` RPC). Registering a driver
// here does not authorize executing or probing it; authorization is enforced
// separately by profile.Resolve and Coordinator.
func NewDefaultRegistry(opts ...ACPDriverOption) *Registry {
	r := NewRegistry()
	_ = r.Register(NewACPDriver(NewAntigravityAdapter(AntigravityOptions{}), opts...))
	_ = r.Register(NewACPDriver(NewCodexAdapter(CodexOptions{}), opts...))
	_ = r.Register(newPiDriverFromACPOptions(opts...))
	return r
}

// Register adds or replaces a Driver under its canonical name and all aliases.
func (r *Registry) Register(d Driver) error {
	if d == nil {
		return protocol.NewError(protocol.ErrInvalidArgument, "driver is nil")
	}
	name := strings.ToLower(strings.TrimSpace(d.Name()))
	if name == "" {
		return protocol.NewError(protocol.ErrInvalidArgument, "driver name is required")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	r.drivers[name] = d
	for _, alias := range d.Aliases() {
		if key := strings.ToLower(strings.TrimSpace(alias)); key != "" {
			r.drivers[key] = d
		}
	}
	return nil
}

// Resolve looks up a Driver by canonical name or alias.
func (r *Registry) Resolve(nameOrAlias string) (Driver, error) {
	key := strings.ToLower(strings.TrimSpace(nameOrAlias))
	if key == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "driver name is required")
	}
	r.mu.RLock()
	d, ok := r.drivers[key]
	r.mu.RUnlock()
	if !ok {
		return nil, protocol.Errorf(protocol.ErrDriverUnavailable, "unknown driver %q", nameOrAlias)
	}
	return d, nil
}

// ClientPool manages live worker Sessions across registered drivers.
// Each worker owns an isolated Session so a blocked RequestPermission on one
// worker never blocks concurrent workers in the same pool.
type ClientPool struct {
	registry *Registry

	mu       sync.RWMutex
	sessions map[string]Session
}

// NewClientPool creates a ClientPool backed by registry (or NewDefaultRegistry
// if nil).
func NewClientPool(registry *Registry) *ClientPool {
	if registry == nil {
		registry = NewDefaultRegistry()
	}
	return &ClientPool{
		registry: registry,
		sessions: make(map[string]Session),
	}
}

// Registry returns the pool's driver Registry.
func (p *ClientPool) Registry() *Registry { return p.registry }

// Open starts (or resumes via spec.ResumeSessionID) a Session for spec.WorkerID
// using the named driver. If a prior session exists for the same WorkerID, it
// is closed cleanly before storing the new one.
func (p *ClientPool) Open(ctx context.Context, driverName string, spec SessionSpec) (Session, error) {
	if strings.TrimSpace(spec.WorkerID) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "worker_id is required")
	}
	driver, err := p.registry.Resolve(driverName)
	if err != nil {
		return nil, err
	}
	sess, err := driver.Open(ctx, spec)
	if err != nil {
		return nil, err
	}

	p.mu.Lock()
	prev := p.sessions[spec.WorkerID]
	p.sessions[spec.WorkerID] = sess
	p.mu.Unlock()

	if prev != nil {
		_ = prev.Close()
	}
	return sess, nil
}

// CloseAll closes all active Sessions in the pool.
func (p *ClientPool) CloseAll() error {
	p.mu.Lock()
	all := make([]Session, 0, len(p.sessions))
	for _, s := range p.sessions {
		all = append(all, s)
	}
	clear(p.sessions)
	p.mu.Unlock()

	var errs []error
	for _, s := range all {
		if err := s.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
