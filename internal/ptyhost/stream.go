package ptyhost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

// UpgradeProtocol is the HTTP/1.1 Upgrade token used for full-duplex NDJSON
// protocol.PTYFrame streaming over Unix sockets with Go stdlib only.
const UpgradeProtocol = "swarx-pty"

// FrameConn wraps a bidirectional stream exchanging newline-delimited JSON
// protocol.PTYFrame messages.
type FrameConn struct {
	rw  io.ReadWriteCloser
	dec *json.Decoder

	wmu sync.Mutex
	enc *json.Encoder
}

// NewFrameConn constructs a FrameConn over rw (with optional pre-buffered reader
// from an HTTP hijack or response handshake).
func NewFrameConn(rw io.ReadWriteCloser, br io.Reader) *FrameConn {
	if br == nil {
		br = rw
	}
	return &FrameConn{
		rw:  rw,
		dec: json.NewDecoder(br),
		enc: json.NewEncoder(rw),
	}
}

// ReadFrame decodes the next protocol.PTYFrame from the stream.
func (fc *FrameConn) ReadFrame() (protocol.PTYFrame, error) {
	var f protocol.PTYFrame
	err := fc.dec.Decode(&f)
	return f, err
}

// WriteFrame encodes and flushes a protocol.PTYFrame safely from any goroutine.
func (fc *FrameConn) WriteFrame(f protocol.PTYFrame) error {
	fc.wmu.Lock()
	defer fc.wmu.Unlock()
	return fc.enc.Encode(f)
}

// Close closes the underlying transport.
func (fc *FrameConn) Close() error {
	return fc.rw.Close()
}

// ServeFrameConn binds an attached PTY Client to a FrameConn until either side
// closes or ctx is cancelled. Disconnecting never terminates the PTY process.
func (s *Session) ServeFrameConn(ctx context.Context, fc *FrameConn, mode AttachMode) error {
	client, err := s.Attach(mode)
	if err != nil {
		_ = fc.WriteFrame(protocol.PTYFrame{
			Type:      protocol.PTYFrameError,
			SessionID: s.id,
			Error:     err.Error(),
			Timestamp: time.Now().UTC(),
		})
		return err
	}
	defer client.Close()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	// Cancel blocked reads if context expires or client detaches.
	go func() {
		<-ctx.Done()
		_ = fc.Close()
	}()

	errCh := make(chan error, 2)

	// Outbound pump: server PTY/Mirror frames -> client socket.
	go func() {
		for {
			select {
			case <-ctx.Done():
				errCh <- nil
				return
			case frame, ok := <-client.Frames():
				if !ok {
					errCh <- nil
					return
				}
				if err := fc.WriteFrame(frame); err != nil {
					errCh <- err
					return
				}
			}
		}
	}()

	// Inbound pump: client input/resize/clear/ping frames -> server PTY.
	go func() {
		for {
			frame, err := fc.ReadFrame()
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
					errCh <- nil
				} else {
					errCh <- err
				}
				return
			}
			switch frame.Type {
			case protocol.PTYFrameInput:
				if len(frame.Data) > 0 {
					_, _ = client.WriteInput(frame.Data)
				}
			case protocol.PTYFrameResize:
				if frame.Cols > 0 && frame.Rows > 0 {
					if err := client.Resize(frame.Cols, frame.Rows, frame.CellW, frame.CellH); err != nil {
						_ = fc.WriteFrame(protocol.PTYFrame{
							Type:      protocol.PTYFrameError,
							SessionID: s.id,
							Error:     err.Error(),
							Timestamp: time.Now().UTC(),
						})
					}
				}
			case protocol.PTYFrameClear:
				client.ClearScreen()
			case protocol.PTYFramePing:
				_ = fc.WriteFrame(protocol.PTYFrame{
					Type:      protocol.PTYFramePong,
					SessionID: s.id,
					Timestamp: time.Now().UTC(),
				})
			}
		}
	}()

	err = <-errCh
	cancel()
	<-errCh
	return err
}

// ServeAttachHTTP handles GET /v1/pty/sessions/{id}/attach?mode=mirror|raw by
// upgrading the HTTP/1.1 connection to UpgradeProtocol (NDJSON protocol.PTYFrame).
func (m *Manager) ServeAttachHTTP(w http.ResponseWriter, r *http.Request, sessionID string) {
	s, ok := m.Get(sessionID)
	if !ok {
		writeJSONError(w, protocol.Errorf(protocol.ErrNotFound, "PTY session %q not found", sessionID))
		return
	}

	mode := AttachMode(strings.TrimSpace(r.URL.Query().Get("mode")))
	if mode == "" {
		mode = AttachModeMirror
	}
	if mode != AttachModeMirror && mode != AttachModeRaw {
		writeJSONError(w, protocol.Errorf(protocol.ErrInvalidArgument, "invalid attach mode %q", mode))
		return
	}

	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), UpgradeProtocol) {
		w.Header().Set("Upgrade", UpgradeProtocol)
		w.WriteHeader(http.StatusUpgradeRequired)
		_ = json.NewEncoder(w).Encode(protocol.ErrorEnvelope{
			Error: protocol.NewError(protocol.ErrInvalidArgument, "Upgrade: swarx-pty header required"),
		})
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		writeJSONError(w, protocol.NewError(protocol.ErrInternal, "response writer does not support hijack"))
		return
	}

	conn, rw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()

	_, err = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+UpgradeProtocol+"\r\n\r\n")
	if err != nil {
		return
	}
	if err := rw.Flush(); err != nil {
		return
	}

	fc := NewFrameConn(conn, rw.Reader)
	_ = s.ServeFrameConn(r.Context(), fc, mode)
}

// DialAttach opens an upgraded NDJSON PTYFrame stream to
// /v1/pty/sessions/{sessionID}/attach?mode={mode} using dialFn (e.g. Unix socket).
func DialAttach(ctx context.Context, dialFn func(context.Context) (net.Conn, error), sessionID string, mode AttachMode) (*FrameConn, error) {
	if mode == "" {
		mode = AttachModeMirror
	}
	conn, err := dialFn(ctx)
	if err != nil {
		return nil, err
	}

	target := fmt.Sprintf("%s/%s/attach?mode=%s", protocol.PathPTYSessions, url.PathEscape(sessionID), url.QueryEscape(string(mode)))
	reqStr := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: swarxd\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", target, UpgradeProtocol)
	if _, err := io.WriteString(conn, reqStr); err != nil {
		_ = conn.Close()
		return nil, err
	}

	br := bufio.NewReader(conn)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		_ = conn.Close()
		var env protocol.ErrorEnvelope
		if json.Unmarshal(body, &env) == nil && env.Error != nil {
			return nil, env.Error
		}
		return nil, protocol.Errorf(protocol.ErrInternal, "PTY attach upgrade failed (status %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return NewFrameConn(conn, br), nil
}

// ServeHTTP exposes the full /v1/pty/sessions REST + Upgrade attach API so
// swarxd (and tests) can mount Manager directly onto an http.ServeMux.
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	if path == protocol.PathPTYSessions {
		switch r.Method {
		case http.MethodGet:
			writeJSON(w, http.StatusOK, protocol.ListPTYResponse{Sessions: m.List()})
		case http.MethodPost:
			var req protocol.CreatePTYRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				writeJSONError(w, protocol.WrapError(protocol.ErrInvalidArgument, "invalid create PTY body", err))
				return
			}
			if req.ExpectedLeadOwner != nil {
				writeJSONError(w, protocol.NewError(protocol.ErrInvalidArgument, "lead handoff requires a coordinator"))
				return
			}
			s, err := m.StartRequest(req, "")
			if err != nil {
				writeJSONError(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, protocol.CreatePTYResponse{Session: s.Metadata()})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}

	prefix := protocol.PathPTYSessions + "/"
	if !strings.HasPrefix(path, prefix) {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(path, prefix)
	id, action, hasAction := strings.Cut(rest, "/")
	if id == "" {
		http.NotFound(w, r)
		return
	}

	if !hasAction || action == "" {
		switch r.Method {
		case http.MethodGet:
			s, ok := m.Get(id)
			if !ok {
				writeJSONError(w, protocol.Errorf(protocol.ErrNotFound, "PTY session %q not found", id))
				return
			}
			writeJSON(w, http.StatusOK, s.Metadata())
		case http.MethodDelete:
			if err := m.CloseSession(id); err != nil {
				writeJSONError(w, err)
				return
			}
			writeJSON(w, http.StatusOK, map[string]any{"closed": true, "id": id})
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
		return
	}

	switch action {
	case "attach":
		if r.Method != http.MethodGet {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		m.ServeAttachHTTP(w, r, id)
	case "resize":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req protocol.ResizePTYRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, protocol.WrapError(protocol.ErrInvalidArgument, "invalid resize body", err))
			return
		}
		if err := m.Resize(id, req.Cols, req.Rows, req.CellW, req.CellH); err != nil {
			writeJSONError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "clear":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if err := m.ClearScreen(id); err != nil {
			writeJSONError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "theme":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var payload ThemePayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			writeJSONError(w, protocol.WrapError(protocol.ErrInvalidArgument, "invalid theme body", err))
			return
		}
		if err := m.UseTheme(id, payload.ToTerminalTheme()); err != nil {
			writeJSONError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	case "activity":
		if r.Method != http.MethodPost {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		var req protocol.ReportPTYActivityRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, protocol.WrapError(protocol.ErrInvalidArgument, "invalid activity body", err))
			return
		}
		act, err := m.ReportActivity(id, req.State, req.Source)
		if err != nil {
			writeJSONError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, act)
	default:
		http.NotFound(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONError(w http.ResponseWriter, err error) {
	status, env := formatSessionError(err)
	writeJSON(w, status, env)
}

// StartRequest starts the requested PTY with an optional ID reserved for a lead handoff.
func (m *Manager) StartRequest(req protocol.CreatePTYRequest, id string) (*Session, error) {
	return m.StartRequestWithWorkspace(req, id, "")
}

// StartRequestWithWorkspace starts the requested PTY with an optional reserved ID
// and canonical workspace ID override.
func (m *Manager) StartRequestWithWorkspace(req protocol.CreatePTYRequest, id, workspaceID string) (*Session, error) {
	cwd := req.Cwd
	if cwd == "" {
		cwd = req.WorkspacePath
	}
	wsID := strings.TrimSpace(workspaceID)
	if wsID == "" {
		wsID = req.WorkspacePath
	}
	return m.Start(StartOptions{
		ID:          id,
		WorkspaceID: wsID,
		TaskID:      req.TaskID,
		TabID:       req.TabID,
		Command:     req.Command,
		Args:        req.Args,
		Argv:        req.Argv,
		Cwd:         cwd,
		Env:         req.Env,
		Cols:        req.Cols,
		Rows:        req.Rows,
	})
}
