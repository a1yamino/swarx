package ptyhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

// Remote is bound to one instance. Reopen it to adopt a replacement holder.
type Remote struct {
	InstanceID       string
	PID              int
	http             *http.Client
	transport        *http.Transport
	proxy            *httputil.ReverseProxy
	lifetime         context.Context
	close            context.CancelFunc
	bindingMu        sync.Mutex
	legacyForeground bool
}

func newRemote(socketPath string) *Remote {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", socketPath)
		},
		MaxIdleConnsPerHost: 8, IdleConnTimeout: time.Minute, ResponseHeaderTimeout: 10 * time.Second,
	}
	lifetime, cancel := context.WithCancel(context.Background())
	r := &Remote{
		transport: tr, http: &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		lifetime: lifetime, close: cancel,
	}
	r.proxy = &httputil.ReverseProxy{Transport: tr, Rewrite: func(req *httputil.ProxyRequest) {
		req.Out.URL.Scheme = "http"
		req.Out.URL.Host = "pty-holder"
		req.Out.Host = "pty-holder"
		req.Out.Header.Set(holderIdentityHeader, r.InstanceID)
	}, ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
		writeJSONError(w, protocol.WrapError(protocol.ErrDaemonUnavailable, "PTY holder unavailable", err))
	}}
	return r
}

// ConnectRemote does not launch a process. ENOENT is authoritative only when
// both the launch lock and lifetime lock are free and no socket accepts calls.
func ConnectRemote(ctx context.Context, socketPath string) (*Remote, error) {
	return connectRemote(ctx, socketPath, true)
}

func handshake(ctx context.Context, socketPath string) (*Remote, error) {
	if !filepath.IsAbs(socketPath) {
		return nil, fmt.Errorf("PTY holder requires an absolute socket path")
	}
	if err := statHolderSocket(socketPath); err != nil {
		return nil, err
	}
	if err := checkHolderDir(filepath.Dir(socketPath)); err != nil {
		return nil, err
	}
	r := newRemote(socketPath)
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	var who holderIdentity
	err := r.call(probe, http.MethodGet, holderAPI+"identity", nil, &who)
	cancel()
	if err != nil {
		r.Close()
		return nil, err
	}
	if who.Version != holderVersion || who.PID <= 0 || who.ID == "" {
		r.Close()
		return nil, fmt.Errorf("incompatible PTY holder at %s (protocol %d, expected %d)", socketPath, who.Version, holderVersion)
	}
	r.PID, r.InstanceID = who.PID, who.ID
	r.legacyForeground = runtime.GOOS == "darwin" && !who.CodexForeground
	return r, nil
}

func connectRemote(ctx context.Context, socketPath string, checkLauncher bool) (*Remote, error) {
	remote, err := handshake(ctx, socketPath)
	if err == nil {
		return remote, nil
	}
	if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED) {
		return nil, fmt.Errorf("cannot reach PTY holder: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var paths []string
	if checkLauncher {
		paths = append(paths, socketPath+".launch")
	}
	paths = append(paths, socketPath+".lock")
	for _, path := range paths {
		lock, err := holderLock(path, false)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("PTY holder socket unavailable while checking %s: %w", path, err)
		}
		defer lock.Close()
	}
	return nil, fmt.Errorf("no PTY holder at %s: %w", socketPath, os.ErrNotExist)
}

// OpenRemote starts the detached executable only when absence was confirmed.
// A failed handshake with a reachable endpoint never triggers a replacement.
func OpenRemote(ctx context.Context, executable, socketPath string) (*Remote, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if remote, err := ConnectRemote(ctx, socketPath); err == nil || (!errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.EWOULDBLOCK)) {
		return remote, err
	}
	if err := privateHolderDir(socketPath); err != nil {
		return nil, err
	}

	var launch *os.File
	for {
		var err error
		launch, err = holderLock(socketPath+".launch", true)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
	}
	defer launch.Close()
	if remote, err := connectRemote(ctx, socketPath, false); err == nil || !errors.Is(err, os.ErrNotExist) {
		return remote, err
	}
	if executable == "" {
		return nil, fmt.Errorf("an executable is required to launch the PTY holder")
	}
	cmd := exec.Command(executable, "__pty-holder", socketPath)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// A file descriptor, rather than a pipe, lets the child outlive cmd.Wait
	// and the daemon. Startup diagnostics are kept in its private directory.
	log, err := os.OpenFile(socketPath+".log", os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0600)
	if err != nil {
		return nil, err
	}
	cmd.Stderr = log
	err = cmd.Start()
	log.Close()
	if err != nil {
		return nil, fmt.Errorf("start PTY holder: %w", err)
	}
	exited := make(chan error, 1)
	go func() { exited <- cmd.Wait() }()
	for {
		select {
		case err := <-exited:
			var startupErr bytes.Buffer
			if f, e := os.Open(socketPath + ".log"); e == nil {
				_, _ = io.Copy(&startupErr, io.LimitReader(f, 4096))
				f.Close()
			}
			return nil, fmt.Errorf("PTY holder exited during startup (%v): %s", err, startupErr.String())
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(25 * time.Millisecond):
		}
		// A stale socket can still exist while the child takes its lifetime
		// lock. Probe for readiness without competing for that lock.
		remote, err := handshake(ctx, socketPath)
		if err == nil {
			return remote, nil
		}
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, syscall.ECONNREFUSED) {
			return nil, err
		}
	}
}

func (r *Remote) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	id, action, ok := parsePTYPath(req.URL.Path)
	if !ok {
		http.NotFound(w, req)
		return
	}
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(r.lifetime, cancel)
	defer stop()
	defer cancel()
	if r.legacyForeground && req.Method == http.MethodGet && id != "" && action == "" {
		var meta protocol.PTYSession
		if err := r.call(ctx, http.MethodGet, req.URL.EscapedPath(), nil, &meta); err != nil {
			writeJSONError(w, err)
			return
		}
		enrichLegacyForeground(r.PID, []protocol.PTYSession{meta})
		writeJSON(w, http.StatusOK, meta)
		return
	}
	r.proxy.ServeHTTP(w, req.WithContext(ctx))
}

func (r *Remote) call(ctx context.Context, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, "http://pty-holder"+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set(holderIdentityHeader, r.InstanceID)
	resp, err := r.http.Do(req)
	if err != nil {
		return protocol.WrapError(protocol.ErrDaemonUnavailable, "terminal host connection failed", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		var env protocol.ErrorEnvelope
		if json.NewDecoder(resp.Body).Decode(&env) == nil && env.Error != nil {
			return env.Error
		}
		return fmt.Errorf("PTY holder returned %s for %s", resp.Status, path)
	}
	if output == nil {
		_, err = io.Copy(io.Discard, resp.Body)
		return err
	}
	if err := json.NewDecoder(resp.Body).Decode(output); err != nil {
		return protocol.WrapError(protocol.ErrDaemonUnavailable, "terminal host reply was incomplete", err)
	}
	return nil
}

func (r *Remote) command(ctx context.Context, action string, req holderCommand, result any) error {
	return r.call(ctx, http.MethodPost, holderAPI+action, req, result)
}

func commandResult[T any](r *Remote, ctx context.Context, action string, req holderCommand) (T, error) {
	var out T
	return out, r.command(ctx, action, req, &out)
}

func (r *Remote) Sessions(ctx context.Context) ([]protocol.PTYSession, error) {
	var result protocol.ListPTYResponse
	err := r.call(ctx, http.MethodGet, protocol.PathPTYSessions, nil, &result)
	if err == nil && r.legacyForeground {
		enrichLegacyForeground(r.PID, result.Sessions)
	}
	return result.Sessions, err
}

func (r *Remote) StartSession(ctx context.Context, req protocol.CreatePTYRequest, id, workspaceID string) (protocol.PTYSession, error) {
	return commandResult[protocol.PTYSession](r, ctx, "start", holderCommand{ID: id, WorkspaceID: workspaceID, Create: req})
}

func (r *Remote) EndSession(ctx context.Context, id string) error {
	return r.command(ctx, "end", holderCommand{ID: id}, nil)
}

func (r *Remote) IdleShell(ctx context.Context, id string) (bool, error) {
	return commandResult[bool](r, ctx, "idle-shell", holderCommand{ID: id})
}

func (r *Remote) SetSessionTask(ctx context.Context, id, taskID string) error {
	return r.command(ctx, "task", holderCommand{ID: id, TaskID: taskID}, nil)
}

func (r *Remote) SetForegroundSession(ctx context.Context, id, provider, sessionID string) error {
	return r.command(ctx, "foreground-session", holderCommand{ID: id, Provider: provider, ExternalID: sessionID}, nil)
}

func (r *Remote) ReportAGYActivityContext(ctx context.Context, id string, report protocol.AGYActivityContext) (protocol.PTYSession, error) {
	return commandResult[protocol.PTYSession](r, ctx, "agy-context", holderCommand{ID: id, AGYContext: &report})
}

func (r *Remote) SessionMetadata(ctx context.Context, id string) (protocol.PTYSession, error) {
	var meta protocol.PTYSession
	err := r.call(ctx, http.MethodGet, protocol.PathPTYSessions+"/"+id, nil, &meta)
	return meta, err
}

func (r *Remote) SkipsPermissions(ctx context.Context, id, taskID string) (bool, error) {
	return commandResult[bool](r, ctx, "skips-permissions", holderCommand{ID: id, TaskID: taskID})
}

func (r *Remote) ObserveManagedBinding(ctx context.Context, id, taskID string, e protocol.ManagedSession, record func(protocol.SessionBinding) (bool, error)) error {
	r.bindingMu.Lock()
	defer r.bindingMu.Unlock()
	candidate, err := commandResult[bindingCandidate](r, ctx, "binding", holderCommand{ID: id, TaskID: taskID, Evidence: e})
	if err != nil || candidate.Binding == nil {
		return err
	}
	stored, err := record(*candidate.Binding)
	if err != nil || !stored {
		return err
	}
	return r.command(ctx, "binding-stored", holderCommand{ID: id, TaskID: taskID, BindingPID: candidate.PID, ExternalID: candidate.Binding.ExternalSessionID}, nil)
}

func (r *Remote) Acknowledge(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	return r.command(ctx, "ack", holderCommand{IDs: ids}, nil)
}

// Close detaches this client's streams. The holder and all PTYs keep running.
func (r *Remote) Close() {
	r.close()
	r.transport.CloseIdleConnections()
}
