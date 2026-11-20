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

	"github.com/a1yamino/open-swarm/internal/client"
	"github.com/a1yamino/open-swarm/internal/protocol"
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

	var (
		ttyFD    uintptr
		isTTY    bool
		rawState *termState
	)
	if f, ok := a.Stdin.(*os.File); ok && isTerminal(f.Fd()) {
		ttyFD = f.Fd()
		isTTY = true
		if cols <= 0 || rows <= 0 {
			if w, h, szErr := getTermSize(ttyFD); szErr == nil {
				if cols <= 0 {
					cols = w
				}
				if rows <= 0 {
					rows = h
				}
			}
		}
	}
	if cols <= 0 {
		cols = 80
	}
	if rows <= 0 {
		rows = 24
	}

	ptyConn, err := cli.AttachPTY(ctx, sessionID, client.PTYAttachOptions{
		Mode: client.PTYAttachRaw,
		Cols: cols,
		Rows: rows,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	defer ptyConn.Close()

	if isTTY {
		st, rawErr := makeRaw(ttyFD)
		if rawErr != nil {
			return a.fail(*g, protocol.WrapError(protocol.ErrInternal, "enter raw terminal mode", rawErr))
		}
		rawState = st
		defer func() {
			_ = restoreTerm(ttyFD, rawState)
		}()
	}

	attachCtx, cancelAttach := context.WithCancel(ctx)
	defer cancelAttach()

	// Forward SIGWINCH terminal resizes in-band to open-swarmd.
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
				if errors.Is(rerr, io.EOF) || attachCtx.Err() != nil {
					readDone <- readOutcome{exitCode: 0}
					return
				}
				readDone <- readOutcome{exitCode: 1, err: rerr}
				return
			}
			switch frame.Type {
			case protocol.PTYFrameOutput, protocol.PTYFrameSnapshot, protocol.PTYFrameMirrorFrame:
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
			return a.fail(*g, out.err)
		}
		return out.exitCode
	case <-ctx.Done():
		cancelAttach()
		_ = ptyConn.Close()
		<-readDone
		return 0
	}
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
