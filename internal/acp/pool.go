package acp

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"

	"github.com/a1yamino/swarx/internal/protocol"
)

// Registry maps canonical driver names and aliases (e.g., "antigravity"/"agy",
// "codex"/"codex-acp", or custom/non-ACP drivers) to Driver implementations.
type Registry struct {
	mu      sync.RWMutex
	drivers map[string]Driver
	order   []string
}

// NewRegistry returns an empty driver Registry.
func NewRegistry() *Registry {
	return &Registry{
		drivers: make(map[string]Driver),
	}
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
	if _, existed := r.drivers[name]; !existed {
		r.order = append(r.order, name)
	}
	r.drivers[name] = d
	for _, alias := range d.Aliases() {
		key := strings.ToLower(strings.TrimSpace(alias))
		if key != "" {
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

// List returns the canonical names of all registered drivers.
func (r *Registry) List() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]string, len(r.order))
	copy(out, r.order)
	return out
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
func (p *ClientPool) Registry() *Registry {
	return p.registry
}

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

// Get returns the active Session for workerID.
func (p *ClientPool) Get(workerID string) (Session, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	s, ok := p.sessions[workerID]
	return s, ok
}

// ActiveWorkers returns a sorted snapshot of worker IDs currently in the pool.
func (p *ClientPool) ActiveWorkers() []string {
	p.mu.RLock()
	out := make([]string, 0, len(p.sessions))
	for id := range p.sessions {
		out = append(out, id)
	}
	p.mu.RUnlock()
	slices.Sort(out)
	return out
}

// Cancel sends a session cancellation to workerID.
func (p *ClientPool) Cancel(ctx context.Context, workerID string) error {
	sess, ok := p.Get(workerID)
	if !ok {
		return protocol.Errorf(protocol.ErrNotFound, "no active session for worker %q", workerID)
	}
	return sess.Cancel(ctx)
}

// Close closes and removes the Session for workerID.
func (p *ClientPool) Close(workerID string) error {
	p.mu.Lock()
	sess, ok := p.sessions[workerID]
	if ok {
		delete(p.sessions, workerID)
	}
	p.mu.Unlock()
	if !ok {
		return nil
	}
	return sess.Close()
}

// CloseAll closes all active Sessions in the pool.
func (p *ClientPool) CloseAll() error {
	p.mu.Lock()
	all := make([]Session, 0, len(p.sessions))
	for id, s := range p.sessions {
		all = append(all, s)
		delete(p.sessions, id)
	}
	p.mu.Unlock()

	var errs []error
	for _, s := range all {
		if err := s.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
