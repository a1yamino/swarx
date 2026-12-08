package ptyhost

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"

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
	return &FrameConn{rw: rw, dec: json.NewDecoder(br), enc: json.NewEncoder(rw)}
}

// ReadFrame decodes the next protocol.PTYFrame from the stream.
func (fc *FrameConn) ReadFrame() (protocol.PTYFrame, error) {
	var f protocol.PTYFrame
	return f, fc.dec.Decode(&f)
}

// WriteFrame encodes and flushes a protocol.PTYFrame safely from any goroutine.
func (fc *FrameConn) WriteFrame(f protocol.PTYFrame) error {
	fc.wmu.Lock()
	defer fc.wmu.Unlock()
	return fc.enc.Encode(f)
}

// Close closes the underlying transport.
func (fc *FrameConn) Close() error { return fc.rw.Close() }

// ServeFrameConn binds an attached PTY Client to a FrameConn until either side
// closes or ctx is cancelled. Disconnecting never terminates the PTY process.
func (s *Session) ServeFrameConn(ctx context.Context, fc *FrameConn, mode AttachMode) error {
	client, err := s.Attach(mode)
	if err != nil {
		ef := s.frame(protocol.PTYFrameError)
		ef.Error = err.Error()
		_ = fc.WriteFrame(ef)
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
					err = nil
				}
				errCh <- err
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
						ef := s.frame(protocol.PTYFrameError)
						ef.Error = err.Error()
						_ = fc.WriteFrame(ef)
					}
				}
			case protocol.PTYFrameClear:
				client.ClearScreen()
			case protocol.PTYFramePing:
				_ = fc.WriteFrame(s.frame(protocol.PTYFramePong))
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
	s, err := m.lookup(sessionID)
	if err != nil {
		writeJSONError(w, err)
		return
	}

	mode := cmp.Or(AttachMode(strings.TrimSpace(r.URL.Query().Get("mode"))), AttachModeMirror)
	if mode != AttachModeMirror && mode != AttachModeRaw {
		writeJSONError(w, protocol.Errorf(protocol.ErrInvalidArgument, "invalid attach mode %q", mode))
		return
	}

	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), UpgradeProtocol) {
		w.Header().Set("Upgrade", UpgradeProtocol)
		writeJSON(w, http.StatusUpgradeRequired, protocol.ErrorEnvelope{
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

	if _, err = io.WriteString(rw, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: "+UpgradeProtocol+"\r\n\r\n"); err != nil {
		return
	}
	if err := rw.Flush(); err != nil {
		return
	}

	_ = s.ServeFrameConn(r.Context(), NewFrameConn(conn, rw.Reader), mode)
}

func parsePTYPath(path string) (id, action string, isPTY bool) {
	if path == protocol.PathPTYSessions {
		return "", "", true
	}
	rest, ok := strings.CutPrefix(path, protocol.PathPTYSessions+"/")
	if !ok {
		return "", "", false
	}
	id, action, _ = strings.Cut(rest, "/")
	return id, action, true
}

func decodeJSON[T any](w http.ResponseWriter, r *http.Request, errMsg string) (T, bool) {
	var v T
	if err := json.NewDecoder(r.Body).Decode(&v); err != nil {
		writeJSONError(w, protocol.WrapError(protocol.ErrInvalidArgument, errMsg, err))
		return v, false
	}
	return v, true
}

func respondJSON(w http.ResponseWriter, status int, v any, err error) {
	if err != nil {
		writeJSONError(w, err)
		return
	}
	writeJSON(w, status, v)
}

func (m *Manager) buildMux() *http.ServeMux {
	base := protocol.PathPTYSessions
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+base, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, protocol.ListPTYResponse{Sessions: m.List()})
	})
	mux.HandleFunc("POST "+base, func(w http.ResponseWriter, r *http.Request) {
		req, ok := decodeJSON[protocol.CreatePTYRequest](w, r, "invalid create PTY body")
		if !ok {
			return
		}
		if req.ExpectedLeadOwner != nil {
			writeJSONError(w, protocol.NewError(protocol.ErrInvalidArgument, "lead handoff requires a coordinator"))
			return
		}
		s, err := m.StartRequestWithWorkspace(req, "", "")
		if err != nil {
			writeJSONError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, protocol.CreatePTYResponse{Session: s.Metadata()})
	})
	mux.HandleFunc("GET "+base+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		s, err := m.lookup(r.PathValue("id"))
		if err != nil {
			writeJSONError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, s.Metadata())
	})
	mux.HandleFunc("DELETE "+base+"/{id}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		respondJSON(w, http.StatusOK, map[string]any{"closed": true, "id": id}, m.CloseSession(id))
	})
	mux.HandleFunc("GET "+base+"/{id}/attach", func(w http.ResponseWriter, r *http.Request) {
		m.ServeAttachHTTP(w, r, r.PathValue("id"))
	})
	mux.HandleFunc("POST "+base+"/{id}/resize", func(w http.ResponseWriter, r *http.Request) {
		req, ok := decodeJSON[protocol.ResizePTYRequest](w, r, "invalid resize body")
		if !ok {
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"ok": true}, m.Resize(r.PathValue("id"), req.Cols, req.Rows, req.CellW, req.CellH))
	})
	mux.HandleFunc("POST "+base+"/{id}/clear", func(w http.ResponseWriter, r *http.Request) {
		respondJSON(w, http.StatusOK, map[string]any{"ok": true}, m.ClearScreen(r.PathValue("id")))
	})
	mux.HandleFunc("POST "+base+"/{id}/theme", func(w http.ResponseWriter, r *http.Request) {
		payload, ok := decodeJSON[ThemePayload](w, r, "invalid theme body")
		if !ok {
			return
		}
		respondJSON(w, http.StatusOK, map[string]any{"ok": true}, m.UseTheme(r.PathValue("id"), payload.ToTerminalTheme()))
	})
	mux.HandleFunc("POST "+base+"/{id}/activity", func(w http.ResponseWriter, r *http.Request) {
		req, ok := decodeJSON[protocol.ReportPTYActivityRequest](w, r, "invalid activity body")
		if !ok {
			return
		}
		res, err := m.ReportActivity(r.PathValue("id"), req.State, req.Source)
		respondJSON(w, http.StatusOK, res, err)
	})
	return mux
}

// ServeHTTP exposes the full /v1/pty/sessions REST + Upgrade attach API so
// swarxd (and tests) can mount Manager directly onto an http.ServeMux.
func (m *Manager) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m.mux.ServeHTTP(w, r)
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

// StartRequestWithWorkspace starts the requested PTY with an optional reserved ID
// and canonical workspace ID override.
func (m *Manager) StartRequestWithWorkspace(req protocol.CreatePTYRequest, id, workspaceID string) (*Session, error) {
	return m.Start(StartOptions{
		ID:          id,
		WorkspaceID: cmp.Or(strings.TrimSpace(workspaceID), req.WorkspacePath),
		TaskID:      req.TaskID,
		TabID:       req.TabID,
		Command:     req.Command,
		Args:        req.Args,
		Argv:        req.Argv,
		Cwd:         cmp.Or(req.Cwd, req.WorkspacePath),
		Env:         req.Env,
		Cols:              req.Cols,
		Rows:              req.Rows,
		AGYImportSourceID: req.AGYImportSourceID,
	})
}
