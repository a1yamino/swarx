package client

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
	"reflect"
	"strconv"
	"sync"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

// PTYAttachMode selects the PTY stream frame mode.
type PTYAttachMode string

const (
	// PTYAttachRaw streams raw PTY byte output suitable for CLI `swarx attach`.
	PTYAttachRaw PTYAttachMode = "raw"
	// PTYAttachMirror streams server-side Ghostty mirror frames suitable for MyGo GUI.
	PTYAttachMirror PTYAttachMode = "mirror"
)

// PTYAttachOptions configures a bidirectional PTY frame connection.
type PTYAttachOptions struct {
	Mode PTYAttachMode
	Cols int
	Rows int
}

// PTYConn is a bidirectional newline-delimited JSON protocol.PTYFrame stream
// over an upgraded Unix socket connection to swarxd.
type PTYConn struct {
	sessionID string
	conn      net.Conn
	dec       *json.Decoder
	writeMu   sync.Mutex
	closeOnce sync.Once
	closeErr  error
}

// AttachPTY upgrades a Unix socket connection to GET
// /v1/pty/sessions/{id}/attach?mode=raw|mirror and returns a bidirectional
// PTYConn for exchanging protocol.PTYFrame messages.
func (c *Client) AttachPTY(ctx context.Context, sessionID string, opts PTYAttachOptions) (*PTYConn, error) {
	if err := requireID("session_id", sessionID); err != nil {
		return nil, err
	}
	mode := opts.Mode
	if mode == "" {
		mode = PTYAttachRaw
	}

	conn, err := c.dialPTY(ctx)
	if err != nil {
		return nil, err
	}

	q := url.Values{}
	q.Set("mode", string(mode))
	if opts.Cols > 0 {
		q.Set("cols", strconv.Itoa(opts.Cols))
	}
	if opts.Rows > 0 {
		q.Set("rows", strconv.Itoa(opts.Rows))
	}

	reqPath := ptyPath(sessionID, "attach")
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, buildURL(reqPath, q), nil)
	if err != nil {
		_ = conn.Close()
		return nil, protocol.WrapError(protocol.ErrInvalidArgument, "build PTY attach request", err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", UpgradeProtocolPTY)
	req.Header.Set("Accept", "application/x-ndjson")
	c.applyAuthHeaders(req.Header)

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	if err := req.Write(conn); err != nil {
		_ = conn.Close()
		return nil, classifyTransportError(ctx, err, c.socketPath)
	}

	br := bufio.NewReaderSize(conn, 16*1024)
	resp, err := http.ReadResponse(br, req)
	if err != nil {
		_ = conn.Close()
		return nil, classifyTransportError(ctx, err, c.socketPath)
	}

	if resp.StatusCode != http.StatusSwitchingProtocols && resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		_ = conn.Close()
		return nil, decodeHTTPError(resp.StatusCode, body)
	}

	// Clear handshake deadline once upgraded; lifecycle is now managed by Close().
	_ = conn.SetDeadline(time.Time{})

	return &PTYConn{
		sessionID: sessionID,
		conn:      conn,
		dec:       json.NewDecoder(br),
	}, nil
}

func (c *Client) dialPTY(ctx context.Context) (net.Conn, error) {
	conn, err := c.dialContext(ctx, "unix", c.socketPath)
	if err == nil {
		return conn, nil
	}
	if c.autoStart && isDaemonUnreachable(err) && ctx.Err() == nil {
		if startErr := c.EnsureDaemon(ctx); startErr != nil {
			return nil, startErr
		}
		conn, err = c.dialContext(ctx, "unix", c.socketPath)
		if err == nil {
			return conn, nil
		}
	}
	return nil, classifyTransportError(ctx, err, c.socketPath)
}

// SessionID returns the attached PTY session identifier.
func (p *PTYConn) SessionID() string {
	return p.sessionID
}

// ReadFrame blocks until the next protocol.PTYFrame arrives from swarxd.
func (p *PTYConn) ReadFrame() (protocol.PTYFrame, error) {
	var frame protocol.PTYFrame
	if err := p.dec.Decode(&frame); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
			return protocol.PTYFrame{}, io.EOF
		}
		return protocol.PTYFrame{}, protocol.WrapError(protocol.ErrDaemonUnavailable, "read PTY frame", err)
	}
	return frame, nil
}

// SendFrame writes a single NDJSON protocol.PTYFrame to swarxd.
func (p *PTYConn) SendFrame(frame protocol.PTYFrame) error {
	if frame.SessionID == "" {
		frame.SessionID = p.sessionID
	}
	if frame.Timestamp.IsZero() {
		frame.Timestamp = time.Now().UTC()
	}
	data, err := json.Marshal(frame)
	if err != nil {
		return protocol.WrapError(protocol.ErrInvalidArgument, "encode PTY frame", err)
	}
	data = append(data, '\n')

	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	if _, err := p.conn.Write(data); err != nil {
		return protocol.WrapError(protocol.ErrDaemonUnavailable, "write PTY frame", err)
	}
	return nil
}

// WriteInput sends user keystrokes/bytes to the remote PTY.
func (p *PTYConn) WriteInput(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	cp := append([]byte(nil), data...)
	return p.SendFrame(protocol.PTYFrame{
		Type: protocol.PTYFrameInput,
		Data: cp,
	})
}

// Resize sends an in-band terminal column/row resize event.
func (p *PTYConn) Resize(cols, rows int) error {
	if cols <= 0 || rows <= 0 {
		return protocol.NewError(protocol.ErrInvalidArgument, fmt.Sprintf("invalid terminal dimensions %dx%d", cols, rows))
	}
	return p.SendFrame(protocol.PTYFrame{
		Type: protocol.PTYFrameResize,
		Cols: cols,
		Rows: rows,
	})
}

// ResizePixels sends an in-band terminal resize event with cell pixel dimensions.
func (p *PTYConn) ResizePixels(cols, rows, cellW, cellH int) error {
	if cols <= 0 || rows <= 0 {
		return protocol.NewError(protocol.ErrInvalidArgument, fmt.Sprintf("invalid terminal dimensions %dx%d", cols, rows))
	}
	return p.SendFrame(protocol.PTYFrame{
		Type:  protocol.PTYFrameResize,
		Cols:  cols,
		Rows:  rows,
		CellW: cellW,
		CellH: cellH,
	})
}

// Clear forwards a clear-screen request to the daemon-hosted PTY.
func (p *PTYConn) Clear() error {
	return p.SendFrame(protocol.PTYFrame{Type: protocol.PTYFrameClear})
}

// Ping sends a keepalive ping frame.
func (p *PTYConn) Ping() error {
	return p.SendFrame(protocol.PTYFrame{Type: protocol.PTYFramePing})
}

// Pong responds to a keepalive ping frame.
func (p *PTYConn) Pong() error {
	return p.SendFrame(protocol.PTYFrame{Type: protocol.PTYFramePong})
}

// Close detaches this client from the PTY stream without killing the remote
// daemon-hosted PTY process.
func (p *PTYConn) Close() error {
	p.closeOnce.Do(func() {
		p.closeErr = p.conn.Close()
	})
	return p.closeErr
}

// SyncPTYTheme pushes a theme payload to a daemon-hosted PTY session.
// Nil or typed-nil payloads are treated as a no-op, and ErrNotFound is ignored
// so callers can sync best-effort across transient session lifecycles.
func (c *Client) SyncPTYTheme(ctx context.Context, sessionID string, payload any) error {
	if payload == nil {
		return nil
	}
	if v := reflect.ValueOf(payload); v.Kind() == reflect.Pointer && v.IsNil() {
		return nil
	}
	if err := requireID("session_id", sessionID); err != nil {
		return err
	}
	if err := c.doJSON(ctx, http.MethodPost, ptyPath(sessionID, "theme"), nil, payload, nil); err != nil {
		if protocol.IsCode(err, protocol.ErrNotFound) {
			return nil
		}
		return err
	}
	return nil
}
