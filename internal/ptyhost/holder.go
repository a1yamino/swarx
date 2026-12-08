package ptyhost

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

// This version describes the IPC contract, independent of the CLI release.
// Keep additive changes compatible so a newer daemon can adopt a live holder.
const (
	holderVersion        = 1
	holderAPI            = "/internal/pty-holder/v1/"
	holderIdentityHeader = "X-Swarx-PTY-Holder"
	holderGrace          = 30 * time.Second
)

type holderIdentity struct {
	Version         int    `json:"version"`
	ID              string `json:"id"`
	PID             int    `json:"pid"`
	CodexForeground bool   `json:"codex_foreground,omitempty"`
}

type holderCommand struct {
	ID          string                    `json:"id,omitempty"`
	IDs         []string                  `json:"ids,omitempty"`
	WorkspaceID string                    `json:"workspace_id,omitempty"`
	TaskID      string                    `json:"task_id,omitempty"`
	Create      protocol.CreatePTYRequest `json:"create,omitempty"`
	Evidence    protocol.ManagedSession   `json:"evidence,omitempty"`
	BindingPID  int                       `json:"binding_pid,omitempty"`
	Provider    string                    `json:"provider,omitempty"`
	ExternalID  string                    `json:"external_id,omitempty"`

	AGYContext *protocol.AGYActivityContext `json:"agy_context,omitempty"`
}

type bindingCandidate struct {
	Binding *protocol.SessionBinding `json:"binding,omitempty"`
	PID     int                      `json:"pid,omitempty"`
}

type holder struct {
	identity holderIdentity
	manager  *Manager

	mu sync.Mutex
	// Keep acknowledged output briefly so clients can drain their exit frames.
	acked     map[string]time.Time
	idleSince time.Time
	requests  int
	stopping  bool
	createMu  sync.Mutex
}

func privateHolderDir(socketPath string) error {
	if !filepath.IsAbs(socketPath) {
		return fmt.Errorf("PTY holder requires an absolute socket path")
	}
	dir := filepath.Dir(socketPath)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return checkHolderDir(dir)
}

func checkHolderDir(dir string) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() || info.Mode().Perm()&0077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return fmt.Errorf("PTY holder directory %s must be private to the current user (0700)", dir)
	}
	return nil
}

// statHolderSocket verifies that an existing path is a Unix domain socket.
func statHolderSocket(path string) error {
	fi, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSocket == 0 {
		return fmt.Errorf("PTY socket path %s is occupied by a non-socket", path)
	}
	return nil
}

// Never unlink a lock file: two open file descriptions must agree on the inode.
// Closing the descriptor releases the advisory lock, including on process death.
func holderLock(path string, create bool) (*os.File, error) {
	flags := os.O_RDWR
	if create {
		flags |= os.O_CREATE
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

func listenHolder(ctx context.Context, path string) (*net.UnixListener, error) {
	if err := statHolderSocket(path); err == nil {
		var d net.Dialer
		conn, derr := d.DialContext(ctx, "unix", path)
		if derr == nil {
			conn.Close()
			return nil, fmt.Errorf("PTY socket %s is already in use", path)
		}
		if !errors.Is(derr, syscall.ECONNREFUSED) {
			return nil, derr
		}
		// Our lifetime lock excludes other holders while we remove a stale
		// socket left by SIGKILL. A live or unresponsive listener is preserved.
		if err := os.Remove(path); err != nil {
			return nil, err
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0600); err != nil {
		ln.Close()
		return nil, err
	}
	return ln, nil
}

// ServeHolder owns the PTYs and VT emulators independently of client connections.
func ServeHolder(ctx context.Context, socketPath string) error {
	if err := privateHolderDir(socketPath); err != nil {
		return err
	}
	lock, err := holderLock(socketPath+".lock", true)
	if err != nil {
		return fmt.Errorf("lock PTY holder: %w", err)
	}
	defer lock.Close()
	ln, err := listenHolder(ctx, socketPath)
	if err != nil {
		return err
	}
	defer ln.Close()

	h := &holder{
		identity: holderIdentity{Version: holderVersion, ID: NewSessionID(), PID: os.Getpid(), CodexForeground: true},
		manager:  NewManager(), acked: make(map[string]time.Time), idleSince: time.Now(),
	}
	defer h.manager.Shutdown()
	serviceCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	server := &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second,
		BaseContext: func(net.Listener) context.Context { return serviceCtx }}
	go func() {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-serviceCtx.Done():
				server.Close()
				return
			case now := <-ticker.C:
				if h.retire(now) {
					server.Close()
					return
				}
			}
		}
	}()
	if err := server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func (h *holder) retire(now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id, since := range h.acked {
		if now.Sub(since) < holderGrace {
			continue
		}
		if s, ok := h.manager.Get(id); ok {
			select {
			case <-s.readDone:
				_ = h.manager.CloseSession(id)
			default:
				continue
			}
		}
		delete(h.acked, id)
	}
	h.manager.mu.RLock()
	empty := len(h.manager.sessions) == 0
	h.manager.mu.RUnlock()
	if h.requests == 0 && empty && now.Sub(h.idleSince) >= holderGrace {
		h.stopping = true
	}
	return h.stopping
}

func (h *holder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	if h.stopping {
		h.mu.Unlock()
		writeJSONError(w, protocol.NewError(protocol.ErrDaemonUnavailable, "PTY holder is retiring"))
		return
	}
	h.requests++
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		h.requests--
		h.mu.Unlock()
	}()

	if r.URL.Path == holderAPI+"identity" && r.Method == http.MethodGet {
		writeJSON(w, http.StatusOK, h.identity)
		return
	}
	if r.Header.Get(holderIdentityHeader) != h.identity.ID {
		writeJSONError(w, protocol.NewError(protocol.ErrConflict, "PTY holder instance changed; reconnect"))
		return
	}
	if id, action, ok := parsePTYPath(r.URL.Path); ok {
		if r.Method == http.MethodDelete && id != "" && action == "" {
			respondJSON(w, http.StatusOK, map[string]any{"closed": true, "id": id}, h.end(id))
			return
		}
		if r.Method == http.MethodGet && action == "attach" {
			cols, _ := strconv.Atoi(r.URL.Query().Get("cols"))
			rows, _ := strconv.Atoi(r.URL.Query().Get("rows"))
			if cols > 0 && rows > 0 {
				_ = h.manager.Resize(id, cols, rows, 0, 0)
			}
		}
		h.manager.ServeHTTP(w, r)
		return
	}
	action, ok := strings.CutPrefix(r.URL.Path, holderAPI)
	if !ok || r.Method != http.MethodPost {
		http.NotFound(w, r)
		return
	}
	req, ok := decodeJSON[holderCommand](w, r, "invalid PTY holder request")
	if !ok {
		return
	}
	result, err := h.command(r.Context(), action, req)
	respondJSON(w, http.StatusOK, result, err)
}

func (h *holder) end(id string) error {
	s, err := h.manager.lookup(id)
	if err != nil {
		return err
	}
	// Keep the exit status available until the daemon durably acknowledges it.
	return s.Close()
}

func (h *holder) command(ctx context.Context, action string, req holderCommand) (any, error) {
	switch action {
	case "start":
		h.createMu.Lock()
		defer h.createMu.Unlock()
		if _, ok := h.manager.Get(req.ID); ok {
			return nil, protocol.Errorf(protocol.ErrConflict, "PTY session %q already exists", req.ID)
		}
		s, err := h.manager.StartRequestWithWorkspace(req.Create, req.ID, req.WorkspaceID)
		if err != nil {
			return nil, err
		}
		return s.Metadata(), nil
	case "ack":
		h.mu.Lock()
		defer h.mu.Unlock()
		for _, id := range req.IDs {
			if _, acknowledged := h.acked[id]; acknowledged {
				continue
			}
			if s, ok := h.manager.Get(id); ok {
				if _, exited := s.ExitCode(); exited {
					now := time.Now()
					h.acked[id] = now
					h.idleSince = now
				}
			}
		}
		return nil, nil
	}
	s, err := h.manager.lookup(req.ID)
	if err != nil {
		return nil, err
	}
	switch action {
	case "end":
		return nil, s.Close()
	case "idle-shell":
		return s.IdleInteractiveShell(ctx), nil
	case "task":
		s.SetTaskID(req.TaskID)
		return nil, nil
	case "foreground-session":
		s.SetForegroundSession(req.Provider, req.ExternalID)
		return nil, nil
	case "agy-context":
		if req.AGYContext == nil {
			return nil, protocol.NewError(protocol.ErrInvalidArgument, "AGY active conversation report is required")
		}
		return s.ReportAGYActivityContext(*req.AGYContext)
	case "skips-permissions":
		return s.AGYSkipsPermissions(req.TaskID), nil
	case "binding":
		binding, pid := s.managedBindingCandidate(req.TaskID, req.Evidence)
		s.managedBindingMu.Lock()
		defer s.managedBindingMu.Unlock()
		if binding != nil && (pid != s.lastManagedPID || binding.ExternalSessionID != s.lastManagedID) {
			return bindingCandidate{Binding: binding, PID: pid}, nil
		}
		return bindingCandidate{}, nil
	case "binding-stored":
		s.managedBindingMu.Lock()
		defer s.managedBindingMu.Unlock()
		if pid, _ := s.foregroundProgram(); pid == req.BindingPID && s.TaskID() == req.TaskID {
			s.lastManagedPID, s.lastManagedID = req.BindingPID, req.ExternalID
		}
		return nil, nil
	default:
		return nil, protocol.NewError(protocol.ErrNotFound, "unknown PTY holder operation")
	}
}
