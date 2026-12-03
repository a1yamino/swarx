package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func (a *App) cmdAttach(ctx context.Context, g *globalOpts, args []string) int {
	var (
		sessionID string
		taskID    string
		detachKey = "ctrl-]"
		cols      int
		rows      int
	)
	fs := a.newFlagSet("attach", g)
	fs.StringVar(&sessionID, "session", "", "PTY session ID to attach (defaults to active session for --task)")
	fs.StringVar(&taskID, "task", "", "Task ID to resolve an active PTY session when --session is omitted")
	fs.StringVar(&detachKey, "detach-key", detachKey, "Detach key sequence (default ctrl-]; use 'none' to disable)")
	fs.IntVar(&cols, "cols", 0, "Initial columns override (auto-detected from TTY when 0)")
	fs.IntVar(&rows, "rows", 0, "Initial rows override (auto-detected from TTY when 0)")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if sessionID == "" && fs.NArg() > 0 {
		sessionID = fs.Arg(0)
	}

	detachByte, hasDetach, err := parseDetachKey(detachKey)
	if err != nil {
		return a.fail(*g, err)
	}

	cli := a.newClient(*g)
	defer cli.Close()

	if sessionID == "" {
		list, err := cli.ListPTYSessions(ctx, client.ListPTYFilter{TaskID: taskID})
		if err != nil {
			return a.fail(*g, err)
		}
		for _, s := range list.Sessions {
			if s.Status == protocol.PTYRunning {
				sessionID = s.ID
				break
			}
		}
		if sessionID == "" {
			return a.fail(*g, protocol.NewError(protocol.ErrNotFound, "no running PTY session found to attach"))
		}
	}

	return a.attachPTY(ctx, *g, cli, sessionID, cols, rows, detachByte, hasDetach, false)
}

func (a *App) attachPTY(ctx context.Context, g globalOpts, cli *client.Client, sessionID string, cols, rows int, detachByte byte, hasDetach, redraw bool) int {
	var ttyFD uintptr
	var isTTY bool
	if f, ok := a.Stdin.(*os.File); ok && isTerminal(f.Fd()) {
		ttyFD = f.Fd()
		isTTY = true
	}

	cols, rows = a.attachSize(cols, rows)
	mode := client.PTYAttachRaw
	if f, ok := a.Stdout.(*os.File); redraw && isTTY && ok && isTerminal(f.Fd()) {
		mode = client.PTYAttachMirror
	}
	ptyConn, err := cli.AttachPTY(ctx, sessionID, client.PTYAttachOptions{
		Mode: mode,
		Cols: cols,
		Rows: rows,
	})
	if err != nil {
		return a.fail(g, err)
	}
	defer ptyConn.Close()

	if isTTY {
		st, rawErr := makeRaw(ttyFD)
		if rawErr != nil {
			return a.fail(g, protocol.WrapError(protocol.ErrInternal, "enter raw terminal mode", rawErr))
		}
		defer func() {
			_ = restoreTerm(ttyFD, st)
		}()
	}
	if mode == client.PTYAttachMirror {
		// Preserve the invoking terminal's title and restore input and display
		// modes that a mirrored full-screen program may have left active.
		_, _ = io.WriteString(a.Stdout, "\x1b[22;0t")
		defer func() {
			_, _ = io.WriteString(a.Stdout, "\x1b[?1049l\x1b[?1;5;9;66;67;1000;1002;1003;1004;1005;1006;1007;1015;1016;1035;1036;1039;2004;2027l\x1b[?25h\x1b[=0;1u\x1b[>4;0m\x1b[0m\x1b[0 q\x1b]110\x1b\\\x1b]111\x1b\\\x1b]112\x1b\\\x1b]104\x1b\\\x1b[23;0t\r\n")
		}()
	}

	attachCtx, cancelAttach := context.WithCancel(ctx)
	defer cancelAttach()

	// Forward SIGWINCH terminal resizes in-band to swarxd.
	if isTTY {
		winch := make(chan os.Signal, 2)
		if watchWinch(winch) {
			defer signal.Stop(winch)
			go func() {
				for {
					select {
					case <-attachCtx.Done():
						return
					case <-winch:
						if w, h, szErr := getTermSize(ttyFD); szErr == nil && w > 0 && h > 0 {
							_ = ptyConn.Resize(w, h)
						}
					}
				}
			}()
		}
	}

	// Close ptyConn if parent context is cancelled.
	stopCtxClose := context.AfterFunc(attachCtx, func() {
		_ = ptyConn.Close()
	})
	defer stopCtxClose()

	type readOutcome struct {
		exitCode int
		err      error
	}
	readDone := make(chan readOutcome, 1)
	go func() {
		for {
			frame, rerr := ptyConn.ReadFrame()
			if rerr != nil {
				if attachCtx.Err() != nil || (errors.Is(rerr, io.EOF) && !redraw) {
					readDone <- readOutcome{exitCode: 0}
					return
				}
				if errors.Is(rerr, io.EOF) {
					rerr = protocol.NewError(protocol.ErrDaemonUnavailable, "terminal connection interrupted")
				}
				readDone <- readOutcome{exitCode: 1, err: rerr}
				return
			}
			switch frame.Type {
			case protocol.PTYFrameMirrorFrame:
				// Ghostty's mirror clears the destination's old scrollback when
				// it redraws. Keep the invoking terminal's scrollback intact.
				if mode == client.PTYAttachMirror {
					frame.Data = bytes.ReplaceAll(frame.Data, []byte("\x1b[3J"), nil)
				}
				_, _ = a.Stdout.Write(frame.Data)
			case protocol.PTYFrameOutput, protocol.PTYFrameSnapshot:
				if len(frame.Data) > 0 {
					_, _ = a.Stdout.Write(frame.Data)
				}
			case protocol.PTYFrameClear:
				_, _ = io.WriteString(a.Stdout, "\x1b[2J\x1b[H")
			case protocol.PTYFramePing:
				_ = ptyConn.Pong()
			case protocol.PTYFrameExited:
				code := 0
				if frame.ExitCode != nil {
					code = *frame.ExitCode
				}
				readDone <- readOutcome{exitCode: code}
				return
			case protocol.PTYFrameError:
				readDone <- readOutcome{exitCode: 1, err: protocol.NewError(protocol.ErrInternal, frame.Error)}
				return
			}
		}
	}()

	detached := make(chan struct{}, 1)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, rerr := a.Stdin.Read(buf)
			if n > 0 {
				chunk := buf[:n]
				if hasDetach {
					if idx := bytes.IndexByte(chunk, detachByte); idx >= 0 {
						if idx > 0 {
							_ = ptyConn.WriteInput(chunk[:idx])
						}
						cancelAttach()
						_ = ptyConn.Close()
						select {
						case detached <- struct{}{}:
						default:
						}
						return
					}
				}
				if werr := ptyConn.WriteInput(chunk); werr != nil {
					return
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	select {
	case <-detached:
		<-readDone
		return 0
	case out := <-readDone:
		cancelAttach()
		if out.err != nil {
			return a.fail(g, out.err)
		}
		return out.exitCode
	case <-ctx.Done():
		cancelAttach()
		_ = ptyConn.Close()
		<-readDone
		return 0
	}
}

func (a *App) attachSize(cols, rows int) (int, int) {
	if f, ok := a.Stdin.(*os.File); ok && isTerminal(f.Fd()) && (cols <= 0 || rows <= 0) {
		if w, h, err := getTermSize(f.Fd()); err == nil {
			if cols <= 0 {
				cols = w
			}
			if rows <= 0 {
				rows = h
			}
		}
	}
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}
	return cols, rows
}

func parseDetachKey(spec string) (byte, bool, error) {
	s := strings.ToLower(strings.TrimSpace(spec))
	switch s {
	case "", "none", "off":
		return 0, false, nil
	case "ctrl-]":
		return 0x1d, true, nil
	case "ctrl-\\":
		return 0x1c, true, nil
	case "ctrl-^":
		return 0x1e, true, nil
	}
	if strings.HasPrefix(s, "ctrl-") && len(s) == 6 {
		ch := s[5]
		if ch >= 'a' && ch <= 'z' {
			return ch - 'a' + 1, true, nil
		}
	}
	return 0, false, protocol.NewError(protocol.ErrInvalidArgument, fmt.Sprintf("unsupported --detach-key %q (examples: ctrl-], ctrl-a, none)", spec))
}
