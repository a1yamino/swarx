// Package daemon implements swarxd: the local persistent Unix domain
// socket server hosting HTTP/JSON REST APIs, real-time SSE event feeds,
// PID/lock file management, stale socket cleanup, and graceful shutdown.
package daemon

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/buildinfo"
	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/profile"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/store"
	"github.com/stillpluto/swarx/internal/swarm"
	"github.com/stillpluto/swarx/internal/worktree"
)

const (
	// EnvSocketPath overrides the default Unix domain socket path.
	EnvSocketPath = client.EnvSocketPath
	// EnvStateDir overrides the default state directory (~/.local/state/swarx).
	EnvStateDir = "SWARX_STATE_DIR"

	defaultVersion      = "0.1.0"
	defaultSSEKeepalive = 15 * time.Second
)

// Config configures a swarxd Server instance.
type Config struct {
	SocketPath string
	DBPath     string
	StateDir   string
	ConfigDir  string
	PIDPath    string
	LockPath   string
	Version    string
	BuildID    string

	// Optional pre-constructed dependencies (if nil, Server initializes defaults).
	Store       *store.Store
	Coordinator *swarm.Coordinator
	Runtime     swarm.Runtime
	Worktree    swarm.WorktreeManager
	ACPPool     *acp.ClientPool

	// Optional coordinator tuning.
	GlobalProfilesPath  string
	GlobalPolicyPath    string
	DisableGlobalConfig bool
	HomeDir             string
	LookPath            profile.LookPathFunc
	WorkerMCPConfig     swarm.WorkerMCPConfigFunc
	MonitorInterval     time.Duration
	MonitorPollInterval time.Duration
	DefaultWaitTimeout  time.Duration
	SSEKeepalive        time.Duration

	// OnShutdown is invoked during graceful shutdown before closing the store.
	OnShutdown func(context.Context)
}

// DefaultStateDir returns SWARX_STATE_DIR if set, otherwise
// ~/.local/state/swarx.
func DefaultStateDir() string {
	if v := strings.TrimSpace(os.Getenv(EnvStateDir)); v != "" {
		return filepath.Clean(v)
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "swarx")
	}
	return filepath.Join(home, ".local", "state", "swarx")
}

// DefaultSocketPath returns SWARX_SOCKET if set, otherwise
// ~/.local/state/swarx/swarxd.sock.
func DefaultSocketPath() string {
	if v := strings.TrimSpace(os.Getenv(EnvSocketPath)); v != "" {
		return filepath.Clean(v)
	}
	return filepath.Join(DefaultStateDir(), "swarxd.sock")
}

// Server is a running or ready-to-start swarxd instance.
type Server struct {
	cfg          Config
	socketPath   string
	dbPath       string
	pidPath      string
	lockPath     string
	version      string
	buildID      string
	sseKeepalive time.Duration
	startedAt    time.Time

	store          *store.Store
	ownsStore      bool
	coord          *swarm.Coordinator
	ownsCoord      bool
	acpPool    *acp.ClientPool
	ownsPool   bool
	handler    http.Handler

	leadLocks    sync.Map // task ID -> *sync.Mutex; serializes handoff with admitted writes
	mu           sync.Mutex
	listener     net.Listener
	httpServer   *http.Server
	lockFile     *os.File
	shutdownCh   chan struct{}
	serveDone    chan struct{}
	shuttingDown bool
	started      bool
}

// NewServer validates configuration, initializes missing dependencies (SQLite
// store, ACP pool, Git worktree manager, and swarm Coordinator), and
// constructs the HTTP/SSE mux.
func NewServer(cfg Config) (*Server, error) {
	socketPath, lockPath := daemonEndpoint(cfg)

	stateDir, err := daemonStateDir(cfg, socketPath)
	if err != nil {
		return nil, err
	}

	dbPath := defaultStr(cfg.DBPath, filepath.Join(stateDir, "state.db"))
	pidPath := defaultStr(cfg.PIDPath, socketPath+".pid")
	version := defaultStr(cfg.Version, defaultVersion)
	buildID := defaultStr(cfg.BuildID, buildinfo.Current())
	keepalive := cfg.SSEKeepalive
	if keepalive <= 0 {
		keepalive = defaultSSEKeepalive
	}

	globalProfiles := strings.TrimSpace(cfg.GlobalProfilesPath)
	globalPolicy := strings.TrimSpace(cfg.GlobalPolicyPath)
	var workerCodexHomeConfig string
	if cfg.ConfigDir != "" {
		globalProfiles = defaultStr(globalProfiles, filepath.Join(cfg.ConfigDir, "profiles.yaml"))
		globalPolicy = defaultStr(globalPolicy, filepath.Join(cfg.ConfigDir, "policy.yaml"))
		if !cfg.DisableGlobalConfig {
			workerCodexHomeConfig = filepath.Join(cfg.ConfigDir, "worker-codex-home")
		}
	}

	s := &Server{
		cfg:          cfg,
		socketPath:   socketPath,
		dbPath:       dbPath,
		pidPath:      pidPath,
		lockPath:     lockPath,
		version:      version,
		buildID:      buildID,
		sseKeepalive: keepalive,
		startedAt:    time.Now().UTC(),
		shutdownCh:   make(chan struct{}),
		serveDone:    make(chan struct{}),
	}

	// 1) Store
	st := cfg.Store
	if st == nil && cfg.Coordinator != nil {
		st = cfg.Coordinator.Store()
	}
	if st == nil {
		opened, err := store.Open(context.Background(), dbPath)
		if err != nil {
			return nil, err
		}
		st = opened
		s.ownsStore = true
	}
	s.store = st

	// 2) Coordinator
	coord := cfg.Coordinator
	if coord == nil {
		rt := cfg.Runtime
		if rt == nil {
			pool := cfg.ACPPool
			if pool == nil {
				pool = acp.NewClientPool(nil)
				s.ownsPool = true
			}
			s.acpPool = pool
			rt = newACPRuntime(pool, workerCodexHomeConfig, filepath.Join(stateDir, "pi-sessions"))
		}
		wt := cfg.Worktree
		if wt == nil {
			wt = NewWorktreeManager(worktree.WithStateDir(stateDir))
		}
		mcpFn := cfg.WorkerMCPConfig
		if mcpFn == nil {
			mcpFn = DefaultWorkerMCPConfig(socketPath, "")
		}
		createdCoord, err := swarm.New(swarm.Config{
			Store:               st,
			Runtime:             rt,
			Worktree:            wt,
			GlobalProfilesPath:  globalProfiles,
			GlobalPolicyPath:    globalPolicy,
			DisableGlobalConfig: cfg.DisableGlobalConfig,
			HomeDir:             cfg.HomeDir,
			LookPath:            cfg.LookPath,
			WorkerMCPConfig:     mcpFn,
			MonitorInterval:     cfg.MonitorInterval,
			MonitorPollInterval: cfg.MonitorPollInterval,
			DefaultWaitTimeout:  cfg.DefaultWaitTimeout,
		})
		if err != nil {
			if s.ownsStore {
				_ = st.Close()
			}
			return nil, err
		}
		coord = createdCoord
		s.ownsCoord = true
	}
	s.coord = coord
	s.handler = s.buildHandler()
	return s, nil
}

// Handler returns the HTTP handler serving all /v1 endpoints.
func (s *Server) Handler() http.Handler { return s.handler }

// Coordinator returns the server's swarm Coordinator.
func (s *Server) Coordinator() *swarm.Coordinator { return s.coord }

// SocketPath returns the Unix domain socket path.
func (s *Server) SocketPath() string { return s.socketPath }

// DBPath returns the SQLite database file path.
func (s *Server) DBPath() string { return s.dbPath }

// Start acquires the daemon lock file, cleans up any stale Unix socket file,
// binds the Unix domain socket listener, writes the PID file, and begins
// serving HTTP/SSE/PTY requests in the background.
func (s *Server) Start(ctx context.Context) error {
	return s.start(ctx, nil)
}

func defaultStr(val, fallback string) string {
	if s := strings.TrimSpace(val); s != "" {
		return s
	}
	return fallback
}

func daemonEndpoint(cfg Config) (socket, lock string) {
	socket = filepath.Clean(defaultStr(cfg.SocketPath, DefaultSocketPath()))
	lock = defaultStr(cfg.LockPath, socket+".lock")
	return socket, lock
}

func daemonStateDir(cfg Config, socket string) (string, error) {
	dir := strings.TrimSpace(cfg.StateDir)
	if dir == "" {
		dir = DefaultStateDir()
		if cfg.SocketPath != "" {
			dir = filepath.Dir(socket)
		}
	}
	return filepath.Abs(dir)
}

func (s *Server) start(ctx context.Context, lockFile *os.File) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.started {
		return protocol.NewError(protocol.ErrConflict, "daemon server is already started")
	}
	if s.shuttingDown {
		return protocol.NewError(protocol.ErrConflict, "daemon server has already been shut down")
	}

	if lockFile == nil {
		var err error
		lockFile, err = acquireFileLock(s.lockPath)
		if err != nil {
			return err
		}
	}
	if err := os.MkdirAll(filepath.Dir(s.socketPath), 0o755); err != nil {
		releaseFileLock(lockFile, s.lockPath)
		return fmt.Errorf("create socket directory: %w", err)
	}

	// 2) Check existing socket file: if a live server answers dial, refuse to
	// overwrite; otherwise unlink the stale socket file.
	if _, statErr := os.Lstat(s.socketPath); statErr == nil {
		conn, dialErr := net.DialTimeout("unix", s.socketPath, 200*time.Millisecond)
		if dialErr == nil {
			_ = conn.Close()
			releaseFileLock(lockFile, "")
			return protocol.Errorf(protocol.ErrConflict, "swarxd is already listening on %s", s.socketPath)
		}
		if rmErr := os.Remove(s.socketPath); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			releaseFileLock(lockFile, s.lockPath)
			return fmt.Errorf("remove stale socket %q: %w", s.socketPath, rmErr)
		}
	}

	ln, err := net.Listen("unix", s.socketPath)
	if err != nil {
		releaseFileLock(lockFile, s.lockPath)
		return fmt.Errorf("listen unix %q: %w", s.socketPath, err)
	}
	_ = os.Chmod(s.socketPath, 0o600)

	if err := writePIDFile(s.pidPath); err != nil {
		_ = ln.Close()
		_ = os.Remove(s.socketPath)
		releaseFileLock(lockFile, s.lockPath)
		return err
	}

	httpSrv := &http.Server{
		Handler: s.handler,
		BaseContext: func(net.Listener) context.Context {
			return ctx
		},
	}

	s.lockFile = lockFile
	s.listener = ln
	s.httpServer = httpSrv
	s.started = true
	s.startedAt = time.Now().UTC()

	go func() {
		defer close(s.serveDone)
		_ = httpSrv.Serve(ln)
	}()

	return nil
}

// Shutdown gracefully stops the HTTP server, terminates active SSE/wait
// connections, stops background workers, closes the SQLite store, and removes
// the socket, PID, and lock files. Shutdown is safe to call multiple times.
func (s *Server) Shutdown(ctx context.Context) error {
	s.mu.Lock()
	if s.shuttingDown {
		wasStarted := s.started
		s.mu.Unlock()
		if wasStarted {
			<-s.serveDone
		}
		return nil
	}
	s.shuttingDown = true
	wasStarted := s.started
	httpSrv := s.httpServer
	ln := s.listener
	lockFile := s.lockFile
	s.lockFile = nil
	s.mu.Unlock()

	// Signal active SSE and long-polling Wait handlers to exit immediately.
	close(s.shutdownCh)

	var errs []error
	if s.cfg.OnShutdown != nil {
		s.cfg.OnShutdown(ctx)
	}

	// Close Coordinator first so blocked Wait() calls and worker sessions unblock.
	if s.ownsCoord && s.coord != nil {
		if err := s.coord.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	if s.ownsPool && s.acpPool != nil {
		if err := s.acpPool.CloseAll(); err != nil {
			errs = append(errs, err)
		}
	}

	if wasStarted && httpSrv != nil {
		shutCtx := ctx
		var cancel context.CancelFunc
		if _, hasDeadline := ctx.Deadline(); !hasDeadline {
			shutCtx, cancel = context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
		}
		if err := httpSrv.Shutdown(shutCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
			_ = httpSrv.Close()
		}
		if ln != nil {
			_ = ln.Close()
		}
		<-s.serveDone
	}

	if s.ownsStore && s.store != nil {
		if err := s.store.Close(); err != nil {
			errs = append(errs, err)
		}
	}

	if wasStarted {
		if s.socketPath != "" {
			_ = os.Remove(s.socketPath)
		}
		if s.pidPath != "" {
			_ = os.Remove(s.pidPath)
		}
		releaseFileLock(lockFile, s.lockPath)
	}

	return errors.Join(errs...)
}

// Run starts swarxd and blocks until ctx is cancelled or SIGINT/SIGTERM
// arrives, then performs a clean graceful shutdown.
func Run(ctx context.Context, cfg Config) error {
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Losing concurrent launchers must leave migrations and worker rehydration
	// untouched. Take the daemon lease before opening SQLite.
	socket, lockPath := daemonEndpoint(cfg)
	stateDir, err := daemonStateDir(cfg, socket)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(stateDir, 0700); err != nil {
		return err
	}
	// Different socket aliases can name the same state directory. Only one
	// controller may migrate it at a time.
	controller, err := acquireFileLock(filepath.Join(stateDir, "state.lock"))
	if err != nil {
		return err
	}
	defer releaseFileLock(controller, "")
	lock, err := acquireFileLock(lockPath)
	if err != nil {
		return err
	}
	srv, err := NewServer(cfg)
	if err != nil {
		releaseFileLock(lock, lockPath)
		return err
	}
	if err := srv.start(sigCtx, lock); err != nil {
		_ = srv.Shutdown(context.Background())
		return err
	}

	<-sigCtx.Done()

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return srv.Shutdown(shutCtx)
}

func writePIDFile(pidPath string) error {
	if strings.TrimSpace(pidPath) == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(pidPath), 0o755); err != nil {
		return fmt.Errorf("create pid directory: %w", err)
	}
	content := strconv.Itoa(os.Getpid()) + "\n"
	return os.WriteFile(pidPath, []byte(content), 0o644)
}
