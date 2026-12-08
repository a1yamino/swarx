package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
)

// The coordinator owns task authority; the terminal host owns live process facts.
type terminalHost interface {
	http.Handler
	Sessions(context.Context) ([]protocol.PTYSession, error)
	StartSession(context.Context, protocol.CreatePTYRequest, string, string) (protocol.PTYSession, error)
	EndSession(context.Context, string) error
	IdleShell(context.Context, string) (bool, error)
	SetSessionTask(context.Context, string, string) error
	SetForegroundSession(context.Context, string, string, string) error
	ReportAGYActivityContext(context.Context, string, protocol.AGYActivityContext) (protocol.PTYSession, error)
	SessionMetadata(context.Context, string) (protocol.PTYSession, error)
	SkipsPermissions(context.Context, string, string) (bool, error)
	ObserveManagedBinding(context.Context, string, string, protocol.ManagedSession, func(protocol.SessionBinding) (bool, error)) error
}

// Embedded servers can inject a manager without starting another executable.
type embeddedTerminals struct{ *ptyhost.Manager }

func (h embeddedTerminals) Sessions(context.Context) ([]protocol.PTYSession, error) {
	return h.List(), nil
}

func (h embeddedTerminals) StartSession(_ context.Context, req protocol.CreatePTYRequest, id, workspace string) (protocol.PTYSession, error) {
	session, err := h.StartRequestWithWorkspace(req, id, workspace)
	if err != nil {
		return protocol.PTYSession{}, err
	}
	return session.Metadata(), nil
}

func (h embeddedTerminals) EndSession(_ context.Context, id string) error { return h.CloseSession(id) }

func (h embeddedTerminals) IdleShell(ctx context.Context, id string) (bool, error) {
	if session, ok := h.Get(id); ok {
		return session.IdleInteractiveShell(ctx), nil
	}
	return false, protocol.Errorf(protocol.ErrNotFound, "terminal %q no longer exists", id)
}

func (h embeddedTerminals) SetSessionTask(_ context.Context, id, taskID string) error {
	if session, ok := h.Get(id); ok {
		session.SetTaskID(taskID)
		return nil
	}
	return protocol.Errorf(protocol.ErrNotFound, "terminal %q no longer exists", id)
}

func (h embeddedTerminals) SetForegroundSession(_ context.Context, id, provider, sessionID string) error {
	if session, ok := h.Get(id); ok {
		session.SetForegroundSession(provider, sessionID)
		return nil
	}
	return protocol.Errorf(protocol.ErrNotFound, "terminal %q no longer exists", id)
}

func (h embeddedTerminals) ReportAGYActivityContext(_ context.Context, id string, report protocol.AGYActivityContext) (protocol.PTYSession, error) {
	if session, ok := h.Get(id); ok {
		return session.ReportAGYActivityContext(report)
	}
	return protocol.PTYSession{}, protocol.Errorf(protocol.ErrNotFound, "terminal %q no longer exists", id)
}

func (h embeddedTerminals) SessionMetadata(_ context.Context, id string) (protocol.PTYSession, error) {
	if session, ok := h.Get(id); ok {
		return session.Metadata(), nil
	}
	return protocol.PTYSession{}, protocol.Errorf(protocol.ErrNotFound, "terminal %q no longer exists", id)
}

func (h embeddedTerminals) SkipsPermissions(_ context.Context, id, taskID string) (bool, error) {
	session, ok := h.Get(id)
	return ok && session.AGYSkipsPermissions(taskID), nil
}

func (h embeddedTerminals) ObserveManagedBinding(_ context.Context, id, taskID string, evidence protocol.ManagedSession, record func(protocol.SessionBinding) (bool, error)) error {
	if session, ok := h.Get(id); ok {
		return session.ObserveManagedBinding(taskID, evidence, record)
	}
	return nil
}

type holderConnection struct {
	executable string
	socket     string
	mu         sync.Mutex
	remote     *ptyhost.Remote
}

func holderSocketPath(stateDir string) string {
	path := filepath.Join(stateDir, "pty", "host.sock")
	// macOS has 104 bytes including the terminating NUL for a Unix socket.
	if len(path) < 104 {
		return path
	}
	if real, err := filepath.EvalSymlinks(stateDir); err == nil {
		stateDir = real
	}
	sum := sha256.Sum256([]byte(stateDir))
	return filepath.Join("/tmp", fmt.Sprintf("swarx-pty-%d-%x", os.Getuid(), sum[:12]), "host.sock")
}

// Only creation may launch a host. A failed handshake is never interpreted as
// a lost process. Reuse its transport across attach streams and reads.
func (h *holderConnection) connect(ctx context.Context, create bool) (*ptyhost.Remote, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var remote *ptyhost.Remote
	var err error
	if create {
		remote, err = ptyhost.OpenRemote(ctx, h.executable, h.socket)
	} else {
		remote, err = ptyhost.ConnectRemote(ctx, h.socket)
	}
	if err != nil {
		if !create && errors.Is(err, os.ErrNotExist) {
			if h.remote != nil {
				h.remote.Close()
				h.remote = nil
			}
			return nil, nil
		}
		return nil, err
	}
	if h.remote != nil && h.remote.InstanceID == remote.InstanceID {
		remote.Close()
		return h.remote, nil
	}
	if h.remote != nil {
		h.remote.Close()
	}
	h.remote = remote
	return remote, nil
}

func (h *holderConnection) pid() int {
	if h == nil {
		return 0
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.remote == nil {
		return 0
	}
	return h.remote.PID
}

func (h *holderConnection) close() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.remote != nil {
		h.remote.Close()
		h.remote = nil
	}
}

func (s *Server) terminalHost(ctx context.Context, create bool) (terminalHost, error) {
	if s.holder != nil {
		remote, err := s.holder.connect(ctx, create)
		if remote == nil || err != nil {
			return nil, err
		}
		return remote, nil
	}
	if s.ptyMgr != nil {
		return embeddedTerminals{s.ptyMgr}, nil
	}
	return nil, nil
}

func (s *Server) liveTerminals(ctx context.Context) (terminalHost, []protocol.PTYSession, error) {
	host, err := s.terminalHost(ctx, false)
	if err != nil || host == nil {
		return host, nil, err
	}
	sessions, err := host.Sessions(ctx)
	return host, sessions, err
}
