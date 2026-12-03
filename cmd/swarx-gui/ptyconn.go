package main

import (
	"context"
	"errors"
	"io"
	"sync"
	"time"

	"github.com/egoist/mygo/plugins/terminal"
	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
)

type terminalAttachHooks struct {
	OnExit       func(code int)
	OnDisconnect func()
	OnKey        func(mods ui.Modifiers, key ui.Key) bool
	OnCopy       func(text string, by terminal.CopySource)
	OnSearch     func(s terminal.SearchStatus)
	OpenLink     func(link string) bool
}

type streamChunk struct {
	resize *protocol.PTYFrame
	data   []byte
}

// remotePTYConn adapts a daemon client.PTYConn (Mirror mode) to mygo's
// terminal.Options.Conn interface with ResizeByConn: true.
//
// In-band PTYFrameResize events are applied strictly inside Read() immediately
// before returning the first byte of the subsequent Mirror frame so the local
// Ghostty emulator lays out every byte at the exact server dimensions.
type remotePTYConn struct {
	sessionID    string
	fc           *client.PTYConn
	onTheme      func(*terminal.Theme) error
	onExit       func(code int)
	onDisconnect func()

	mu        sync.Mutex
	cond      *sync.Cond
	term      *terminal.Terminal
	queue     []streamChunk
	curData   []byte
	closed    bool
	closeOnce sync.Once
	done      chan struct{}
}

func newRemotePTYConn(sessionID string, fc *client.PTYConn, onTheme func(*terminal.Theme) error, hooks terminalAttachHooks) *remotePTYConn {
	c := &remotePTYConn{
		sessionID:    sessionID,
		fc:           fc,
		onTheme:      onTheme,
		onExit:       hooks.OnExit,
		onDisconnect: hooks.OnDisconnect,
		done:         make(chan struct{}),
	}
	c.cond = sync.NewCond(&c.mu)
	go c.readLoop()
	return c
}

func (c *remotePTYConn) BindTerminal(t *terminal.Terminal) {
	c.mu.Lock()
	c.term = t
	c.mu.Unlock()
	c.cond.Broadcast()
}

func (c *remotePTYConn) readLoop() {
	defer c.fc.Close()
	defer func() {
		c.mu.Lock()
		wasOpen := !c.closed
		c.closed = true
		c.mu.Unlock()
		c.cond.Broadcast()
		close(c.done)
		if wasOpen && c.onDisconnect != nil {
			c.onDisconnect()
		}
	}()

	for {
		f, err := c.fc.ReadFrame()
		if err != nil {
			return
		}
		switch f.Type {
		case protocol.PTYFrameResize:
			fCopy := f
			c.mu.Lock()
			c.queue = append(c.queue, streamChunk{resize: &fCopy})
			c.mu.Unlock()
			c.cond.Signal()
		case protocol.PTYFrameMirrorFrame, protocol.PTYFrameOutput, protocol.PTYFrameSnapshot:
			if len(f.Data) == 0 {
				continue
			}
			c.mu.Lock()
			c.queue = append(c.queue, streamChunk{data: f.Data})
			c.mu.Unlock()
			c.cond.Signal()
		case protocol.PTYFrameExited:
			code := 0
			if f.ExitCode != nil {
				code = *f.ExitCode
			}
			if c.onExit != nil {
				c.onExit(code)
			}
			return
		}
	}
}

func (c *remotePTYConn) isOpen() bool {
	if c == nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return !c.closed
}

func (c *remotePTYConn) Read(p []byte) (int, error) {
	for {
		c.mu.Lock()
		for (c.term == nil || (len(c.curData) == 0 && len(c.queue) == 0)) && !c.closed {
			c.cond.Wait()
		}
		if len(c.curData) > 0 {
			n := copy(p, c.curData)
			c.curData = c.curData[n:]
			c.mu.Unlock()
			return n, nil
		}
		if len(c.queue) > 0 {
			item := c.queue[0]
			c.queue = c.queue[1:]
			term := c.term
			if item.resize != nil {
				r := item.resize
				c.mu.Unlock()
				// Applied synchronously between terminal.read()'s previous t.write()
				// and the next frame's bytes -> zero layout/cursor drift.
				if term != nil && r.Cols > 0 && r.Rows > 0 {
					term.ResizePixels(r.Cols, r.Rows, r.CellW, r.CellH)
				}
				continue
			}
			c.curData = item.data
			n := copy(p, c.curData)
			c.curData = c.curData[n:]
			c.mu.Unlock()
			return n, nil
		}
		c.mu.Unlock()
		return 0, io.EOF
	}
}

func (c *remotePTYConn) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	c.mu.Lock()
	closed := c.closed
	c.mu.Unlock()
	if closed {
		return 0, errors.New("remote PTY connection closed")
	}
	cp := make([]byte, len(p))
	copy(cp, p)
	if err := c.fc.SendFrame(protocol.PTYFrame{
		Type:      protocol.PTYFrameInput,
		SessionID: c.sessionID,
		Data:      cp,
		Timestamp: time.Now().UTC(),
	}); err != nil {
		return 0, err
	}
	return len(p), nil
}

// ResizePixels satisfies mygo plugins/terminal's pixel-aware resize interface.
func (c *remotePTYConn) ResizePixels(cols, rows, cellWidth, cellHeight int) error {
	if cols <= 0 || rows <= 0 {
		return nil
	}
	return c.fc.SendFrame(protocol.PTYFrame{
		Type:      protocol.PTYFrameResize,
		SessionID: c.sessionID,
		Cols:      cols,
		Rows:      rows,
		CellW:     cellWidth,
		CellH:     cellHeight,
		Timestamp: time.Now().UTC(),
	})
}

// Resize satisfies mygo plugins/terminal's fallback cell resize interface.
func (c *remotePTYConn) Resize(cols, rows int) error {
	return c.ResizePixels(cols, rows, 0, 0)
}

// UseTheme satisfies mygo plugins/terminal's theme-sync interface so the
// daemon's headless VT answers OSC 4/10/11/12 & dark-mode queries accurately.
func (c *remotePTYConn) UseTheme(theme *terminal.Theme) error {
	if c.onTheme == nil || theme == nil {
		return nil
	}
	return c.onTheme(theme)
}

// ClearScreen forwards user Cmd+K / context-menu Clear to the daemon's
// headless server terminal so client and server scrollback never diverge.
func (c *remotePTYConn) ClearScreen() error {
	return c.fc.SendFrame(protocol.PTYFrame{
		Type:      protocol.PTYFrameClear,
		SessionID: c.sessionID,
		Timestamp: time.Now().UTC(),
	})
}

// Close detaches this window's connection without terminating the daemon PTY.
func (c *remotePTYConn) Close() error {
	var err error
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		c.mu.Unlock()
		c.cond.Broadcast()
		err = c.fc.Close()
	})
	return err
}

func attachRemoteTerminal(
	ctx context.Context,
	cli *client.Client,
	sessionID string,
	hooks terminalAttachHooks,
) (*terminal.Terminal, *remotePTYConn, error) {
	if err := terminal.Load(); err != nil {
		return nil, nil, err
	}
	fc, err := cli.AttachPTY(ctx, sessionID, client.PTYAttachOptions{Mode: client.PTYAttachMirror})
	if err != nil {
		return nil, nil, err
	}
	conn := newRemotePTYConn(
		sessionID,
		fc,
		func(theme *terminal.Theme) error {
			payload := ptyhost.ThemePayloadFrom(theme)
			if payload == nil {
				return nil
			}
			tctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			return cli.SyncPTYTheme(tctx, sessionID, payload)
		},
		hooks,
	)
	term, err := terminal.New(terminal.Options{
		Conn:         conn,
		ResizeByConn: true,
		Font:         terminal.Font{Size: 13},
		OnKey:        hooks.OnKey,
		OnCopy:       hooks.OnCopy,
		OnSearch:     hooks.OnSearch,
		OpenLink:     hooks.OpenLink,
		OnClear: func(_ terminal.Clear) bool {
			_ = conn.ClearScreen()
			return true
		},
	})
	if err != nil {
		_ = conn.Close()
		return nil, nil, err
	}
	conn.BindTerminal(term)
	return term, conn, nil
}
