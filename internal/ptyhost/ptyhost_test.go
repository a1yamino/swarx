package ptyhost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/plugins/terminal"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestRingBufferWrapAndCopy(t *testing.T) {
	rb := newRingBuffer(8)
	if got := rb.Bytes(); got != nil {
		t.Fatalf("empty ring returned %q, want nil", got)
	}

	rb.Write([]byte("abcd"))
	if got := string(rb.Bytes()); got != "abcd" {
		t.Fatalf("partial write = %q, want abcd", got)
	}

	rb.Write([]byte("efgh"))
	if got := string(rb.Bytes()); got != "abcdefgh" {
		t.Fatalf("exact full write = %q, want abcdefgh", got)
	}

	rb.Write([]byte("123"))
	if got := string(rb.Bytes()); got != "defgh123" {
		t.Fatalf("wrapped write = %q, want defgh123", got)
	}

	rb.Write([]byte("0123456789XY"))
	if got := string(rb.Bytes()); got != "456789XY" {
		t.Fatalf("oversized write = %q, want 456789XY", got)
	}

	rb.Reset()
	if got := rb.Bytes(); got != nil {
		t.Fatalf("after Reset got %q, want nil", got)
	}
}

type testPipeConn struct {
	mu     sync.Mutex
	buf    bytes.Buffer
	notify chan struct{}
	closed bool
}

func newTestPipeConn() *testPipeConn {
	return &testPipeConn{notify: make(chan struct{}, 1)}
}

func (p *testPipeConn) push(b []byte) {
	if len(b) == 0 {
		return
	}
	p.mu.Lock()
	p.buf.Write(b)
	p.mu.Unlock()
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *testPipeConn) Read(dst []byte) (int, error) {
	for {
		p.mu.Lock()
		if p.buf.Len() > 0 {
			n, err := p.buf.Read(dst)
			p.mu.Unlock()
			return n, err
		}
		if p.closed {
			p.mu.Unlock()
			return 0, io.EOF
		}
		p.mu.Unlock()
		<-p.notify
	}
}

func (p *testPipeConn) Write(src []byte) (int, error) { return len(src), nil }

func (p *testPipeConn) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	select {
	case p.notify <- struct{}{}:
	default:
	}
	return nil
}

func waitUntil(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for !fn() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", desc)
		}
		time.Sleep(15 * time.Millisecond)
	}
}

func TestSessionMirrorAttachDetachReattach(t *testing.T) {
	mgr := NewManager()
	defer mgr.Shutdown()

	sess, err := mgr.Start(StartOptions{
		WorkspaceID: "ws_1",
		TaskID:      "task_1",
		Command:     "/bin/sh",
		Env:         map[string]string{"PS1": "HOST$ ", "ENV": ""},
		Cols:        80,
		Rows:        24,
	})
	if err != nil {
		t.Fatalf("mgr.Start failed: %v", err)
	}

	// Client 1 attaches in Mirror mode and feeds a real Ghostty client terminal
	// configured with ResizeByConn: true.
	c1, err := sess.Attach(AttachModeMirror)
	if err != nil {
		t.Fatalf("Attach #1 failed: %v", err)
	}

	pipe1 := newTestPipeConn()
	term1, err := terminal.New(terminal.Options{Conn: pipe1, ResizeByConn: true, NoExitMessage: true})
	if err != nil {
		t.Fatalf("client terminal #1 failed: %v", err)
	}

	var (
		mu1        sync.Mutex
		order1     []protocol.PTYFrameType
		lastSize1  [4]int
		sawResize2 bool
	)
	pumpDone1 := make(chan struct{})
	go func() {
		defer close(pumpDone1)
		for f := range c1.Frames() {
			mu1.Lock()
			order1 = append(order1, f.Type)
			mu1.Unlock()
			switch f.Type {
			case protocol.PTYFrameResize:
				term1.ResizePixels(f.Cols, f.Rows, f.CellW, f.CellH)
				mu1.Lock()
				lastSize1 = [4]int{f.Cols, f.Rows, f.CellW, f.CellH}
				if f.Cols == 104 && f.Rows == 30 {
					sawResize2 = true
				}
				mu1.Unlock()
			case protocol.PTYFrameMirrorFrame:
				pipe1.push(f.Data)
			}
		}
	}()

	waitUntil(t, 8*time.Second, "initial shell prompt in mirror #1", func() bool {
		return strings.Contains(term1.Text(), "HOST$")
	})

	mu1.Lock()
	if len(order1) < 2 || order1[0] != protocol.PTYFrameResize || order1[1] != protocol.PTYFrameMirrorFrame {
		t.Fatalf("expected in-band resize before first mirror frame, got order %v", order1)
	}
	mu1.Unlock()

	if _, err := c1.WriteInput([]byte("printf '中文镜像测试_OK\\n'\n")); err != nil {
		t.Fatalf("WriteInput failed: %v", err)
	}
	waitUntil(t, 8*time.Second, "chinese output on mirror #1", func() bool {
		return strings.Contains(term1.Text(), "中文镜像测试_OK")
	})

	// ResizePixels must emit in-band PTYFrameResize before emitting new-size Mirror frames.
	if err := c1.Resize(104, 30, 9, 18); err != nil {
		t.Fatalf("Resize failed: %v", err)
	}
	waitUntil(t, 5*time.Second, "in-band resize 104x30", func() bool {
		mu1.Lock()
		defer mu1.Unlock()
		return sawResize2 && lastSize1 == [4]int{104, 30, 9, 18}
	})
	if cols, rows := term1.Size(); cols != 104 || rows != 30 {
		t.Fatalf("client term1 size = %dx%d, want 104x30", cols, rows)
	}

	// Detach client 1: underlying PTY process MUST stay alive.
	_ = c1.Close()
	<-pumpDone1
	_ = term1.Close()
	time.Sleep(60 * time.Millisecond)
	if !sess.IsAlive() {
		t.Fatal("closing mirror client killed underlying PTY process")
	}

	// Background TUI draws while no client is attached.
	sess.FeedVT([]byte("\x1b[2;1H\x1b[33m[后台继续]\x1b[0m 相对光标重绘_PASS\r\n"))

	// Client 2 attaches and receives exact server size + complete mirrored state.
	c2, err := sess.Attach(AttachModeMirror)
	if err != nil {
		t.Fatalf("Attach #2 failed: %v", err)
	}
	defer c2.Close()

	pipe2 := newTestPipeConn()
	term2, err := terminal.New(terminal.Options{Conn: pipe2, ResizeByConn: true, NoExitMessage: true})
	if err != nil {
		t.Fatalf("client terminal #2 failed: %v", err)
	}
	defer term2.Close()

	go func() {
		for f := range c2.Frames() {
			switch f.Type {
			case protocol.PTYFrameResize:
				term2.ResizePixels(f.Cols, f.Rows, f.CellW, f.CellH)
			case protocol.PTYFrameMirrorFrame:
				pipe2.push(f.Data)
			}
		}
	}()

	waitUntil(t, 8*time.Second, "reattached mirror #2 state", func() bool {
		txt := term2.Text()
		return strings.Contains(txt, "中文镜像测试_OK") && strings.Contains(txt, "相对光标重绘_PASS")
	})
	if cols, rows := term2.Size(); cols != 104 || rows != 30 {
		t.Fatalf("reattached client term2 size = %dx%d, want 104x30", cols, rows)
	}

	// Interactive input still works on reattached session.
	if _, err := c2.WriteInput([]byte("echo REATTACH_INPUT_OK\n")); err != nil {
		t.Fatalf("WriteInput on #2 failed: %v", err)
	}
	waitUntil(t, 8*time.Second, "reattached input output", func() bool {
		return strings.Contains(term2.Text(), "REATTACH_INPUT_OK")
	})
}

func TestSessionMode2026SyncOutputDueFlush(t *testing.T) {
	mgr := NewManager()
	defer mgr.Shutdown()

	sess, err := mgr.Start(StartOptions{
		Command: "/bin/sh",
		Env:     map[string]string{"PS1": "SYNC$ ", "ENV": ""},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("mgr.Start failed: %v", err)
	}

	c, err := sess.Attach(AttachModeMirror)
	if err != nil {
		t.Fatalf("Attach failed: %v", err)
	}
	defer c.Close()

	pipe := newTestPipeConn()
	term, err := terminal.New(terminal.Options{Conn: pipe, ResizeByConn: true, NoExitMessage: true})
	if err != nil {
		t.Fatalf("client terminal failed: %v", err)
	}
	defer term.Close()

	go func() {
		for f := range c.Frames() {
			switch f.Type {
			case protocol.PTYFrameResize:
				term.ResizePixels(f.Cols, f.Rows, f.CellW, f.CellH)
			case protocol.PTYFrameMirrorFrame:
				pipe.push(f.Data)
			}
		}
	}()

	waitUntil(t, 5*time.Second, "initial sync prompt", func() bool {
		return strings.Contains(term.Text(), "SYNC$")
	})

	// Hold synchronized output (mode 2026): frame must be held back until released.
	sess.FeedVT([]byte("\x1b[?2026hSYNC_PART_A_"))
	time.Sleep(120 * time.Millisecond)
	if strings.Contains(term.Text(), "SYNC_PART_A_") {
		t.Fatalf("expected mirror frame to be held while mode 2026 is active, got %q", term.Text())
	}

	// Release synchronized output: both parts flush immediately.
	sess.FeedVT([]byte("SYNC_PART_B\x1b[?2026l\r\n"))
	waitUntil(t, 5*time.Second, "released mode 2026 batch", func() bool {
		return strings.Contains(term.Text(), "SYNC_PART_A_SYNC_PART_B")
	})

	// Unreleased mode 2026 hold must still flush automatically via the due retry
	// timer once Ghostty's 1-second hold limit expires.
	sess.FeedVT([]byte("\x1b[?2026hSYNC_TIMEOUT_AUTORELEASE\r\n"))
	waitUntil(t, 4*time.Second, "due timer flush after 1s hold", func() bool {
		return strings.Contains(term.Text(), "SYNC_TIMEOUT_AUTORELEASE")
	})
}

func TestSessionRawAttachRingBufferAndDetach(t *testing.T) {
	mgr := NewManager()
	defer mgr.Shutdown()

	sess, err := mgr.Start(StartOptions{
		Command: "/bin/sh",
		Env:     map[string]string{"PS1": "RAW$ ", "ENV": ""},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("mgr.Start failed: %v", err)
	}

	if _, err := sess.WriteInput([]byte("echo BEFORE_RAW_ATTACH\n")); err != nil {
		t.Fatalf("WriteInput failed: %v", err)
	}
	waitUntil(t, 5*time.Second, "history buffered in ring", func() bool {
		return strings.Contains(string(sess.ring.Bytes()), "BEFORE_RAW_ATTACH")
	})

	rawClient, err := sess.Attach(AttachModeRaw)
	if err != nil {
		t.Fatalf("Attach raw failed: %v", err)
	}

	var (
		mu        sync.Mutex
		sawResize bool
		snapData  string
		liveData  strings.Builder
	)
	rawDone := make(chan struct{})
	go func() {
		defer close(rawDone)
		for f := range rawClient.Frames() {
			mu.Lock()
			switch f.Type {
			case protocol.PTYFrameResize:
				sawResize = true
			case protocol.PTYFrameSnapshot:
				snapData += string(f.Data)
			case protocol.PTYFrameOutput:
				liveData.Write(f.Data)
			}
			mu.Unlock()
		}
	}()

	waitUntil(t, 5*time.Second, "raw snapshot replay", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return sawResize && strings.Contains(snapData, "BEFORE_RAW_ATTACH")
	})

	if _, err := rawClient.WriteInput([]byte("echo LIVE_RAW_OK\n")); err != nil {
		t.Fatalf("raw WriteInput failed: %v", err)
	}
	waitUntil(t, 5*time.Second, "live raw output", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return strings.Contains(liveData.String(), "LIVE_RAW_OK")
	})

	_ = rawClient.Close()
	<-rawDone
	if !sess.IsAlive() {
		t.Fatal("closing raw client must not kill PTY process")
	}
}

func TestSessionClearScreenAndExitCode(t *testing.T) {
	mgr := NewManager()
	defer mgr.Shutdown()

	sess, err := mgr.Start(StartOptions{
		Command: "/bin/sh",
		Env:     map[string]string{"PS1": "CLR$ ", "ENV": ""},
		Cols:    80,
		Rows:    24,
	})
	if err != nil {
		t.Fatalf("mgr.Start failed: %v", err)
	}

	c, err := sess.Attach(AttachModeMirror)
	if err != nil {
		t.Fatalf("Attach failed: %v", err)
	}
	defer c.Close()

	pipe := newTestPipeConn()
	term, err := terminal.New(terminal.Options{Conn: pipe, ResizeByConn: true, NoExitMessage: true})
	if err != nil {
		t.Fatalf("client terminal failed: %v", err)
	}
	defer term.Close()

	exitedCh := make(chan int, 1)
	go func() {
		for f := range c.Frames() {
			switch f.Type {
			case protocol.PTYFrameResize:
				term.ResizePixels(f.Cols, f.Rows, f.CellW, f.CellH)
			case protocol.PTYFrameMirrorFrame:
				pipe.push(f.Data)
			case protocol.PTYFrameExited:
				if f.ExitCode != nil {
					exitedCh <- *f.ExitCode
				}
			}
		}
	}()

	if _, err := c.WriteInput([]byte("echo OLD_LINE_TO_CLEAR\n")); err != nil {
		t.Fatalf("WriteInput failed: %v", err)
	}
	waitUntil(t, 5*time.Second, "OLD_LINE_TO_CLEAR visible", func() bool {
		return strings.Contains(term.Text(), "OLD_LINE_TO_CLEAR")
	})

	if !c.ClearScreen() {
		t.Fatal("ClearScreen returned false on main screen")
	}
	waitUntil(t, 5*time.Second, "OLD_LINE_TO_CLEAR cleared from mirror", func() bool {
		return !strings.Contains(term.Text(), "OLD_LINE_TO_CLEAR")
	})

	if _, err := c.WriteInput([]byte("exit 7\n")); err != nil {
		t.Fatalf("exit command failed: %v", err)
	}

	select {
	case code := <-exitedCh:
		if code != 7 {
			t.Fatalf("PTYFrameExited code = %d, want 7", code)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("timed out waiting for PTYFrameExited")
	}

	waitUntil(t, 5*time.Second, "session metadata status exited", func() bool {
		return sess.Metadata().Status == protocol.PTYExited
	})
}

func TestUnixSocketHTTPUpgradeAttachEndToEnd(t *testing.T) {
	mgr := NewManager()
	defer mgr.Shutdown()

	sockDir, err := os.MkdirTemp("/tmp", "osw-pty-*")
	if err != nil {
		t.Fatalf("MkdirTemp failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(sockDir) })
	sockPath := filepath.Join(sockDir, "p.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix failed: %v", err)
	}
	defer ln.Close()

	srv := &http.Server{Handler: mgr}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	dialUnix := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sockPath)
	}
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
				return dialUnix(ctx)
			},
		},
	}

	// 1. Create PTY session over REST.
	createBody, _ := json.Marshal(protocol.CreatePTYRequest{
		WorkspacePath: t.TempDir(),
		TaskID:        "task_e2e",
		Command:       "/bin/sh",
		Env:           map[string]string{"PS1": "UDS$ ", "ENV": ""},
		Cols:          80,
		Rows:          24,
	})
	resp, err := httpClient.Post("http://unix"+protocol.PathPTYSessions, "application/json", bytes.NewReader(createBody))
	if err != nil {
		t.Fatalf("POST /v1/pty/sessions failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201", resp.StatusCode)
	}
	var created protocol.CreatePTYResponse
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode create response failed: %v", err)
	}
	sid := created.Session.ID
	if sid == "" || created.Session.Status != protocol.PTYRunning {
		t.Fatalf("unexpected session: %+v", created.Session)
	}

	// 2. Sync theme over REST.
	themeBody, _ := json.Marshal(ThemePayloadFrom(terminal.DarkTheme()))
	themeResp, err := httpClient.Post("http://unix"+protocol.PathPTYSessions+"/"+sid+"/theme", "application/json", bytes.NewReader(themeBody))
	if err != nil {
		t.Fatalf("POST theme failed: %v", err)
	}
	_ = themeResp.Body.Close()
	if themeResp.StatusCode != http.StatusOK {
		t.Fatalf("theme status = %d, want 200", themeResp.StatusCode)
	}

	// 3. Attach over Unix socket HTTP Upgrade (mirror mode).
	fc, err := DialAttach(context.Background(), dialUnix, sid, AttachModeMirror)
	if err != nil {
		t.Fatalf("DialAttach failed: %v", err)
	}

	if err := fc.WriteFrame(protocol.PTYFrame{Type: protocol.PTYFramePing}); err != nil {
		t.Fatalf("WriteFrame ping failed: %v", err)
	}
	if err := fc.WriteFrame(protocol.PTYFrame{Type: protocol.PTYFrameResize, Cols: 96, Rows: 28, CellW: 8, CellH: 16}); err != nil {
		t.Fatalf("WriteFrame resize failed: %v", err)
	}
	if err := fc.WriteFrame(protocol.PTYFrame{Type: protocol.PTYFrameInput, Data: []byte("echo SOCKET_MIRROR_OK\n")}); err != nil {
		t.Fatalf("WriteFrame input failed: %v", err)
	}

	pipe := newTestPipeConn()
	clientTerm, err := terminal.New(terminal.Options{Conn: pipe, ResizeByConn: true, NoExitMessage: true})
	if err != nil {
		t.Fatalf("clientTerm failed: %v", err)
	}
	defer clientTerm.Close()

	var (
		mu      sync.Mutex
		sawPong bool
	)
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		for {
			f, err := fc.ReadFrame()
			if err != nil {
				return
			}
			switch f.Type {
			case protocol.PTYFramePong:
				mu.Lock()
				sawPong = true
				mu.Unlock()
			case protocol.PTYFrameResize:
				clientTerm.ResizePixels(f.Cols, f.Rows, f.CellW, f.CellH)
			case protocol.PTYFrameMirrorFrame:
				pipe.push(f.Data)
			}
		}
	}()

	waitUntil(t, 8*time.Second, "pong and mirror output over unix socket", func() bool {
		mu.Lock()
		pong := sawPong
		mu.Unlock()
		return pong && strings.Contains(clientTerm.Text(), "SOCKET_MIRROR_OK")
	})
	if cols, rows := clientTerm.Size(); cols != 96 || rows != 28 {
		t.Fatalf("clientTerm size = %dx%d, want 96x28", cols, rows)
	}

	// 4. Close socket connection -> session stays alive in manager.
	_ = fc.Close()
	<-readDone
	sess, ok := mgr.Get(sid)
	if !ok || !sess.IsAlive() {
		t.Fatal("expected PTY session to remain alive after Unix socket detach")
	}

	// 5. Explicitly delete session over REST.
	delReq, _ := http.NewRequest(http.MethodDelete, "http://unix"+protocol.PathPTYSessions+"/"+sid, nil)
	delResp, err := httpClient.Do(delReq)
	if err != nil {
		t.Fatalf("DELETE session failed: %v", err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d, want 200", delResp.StatusCode)
	}
	if _, exists := mgr.Get(sid); exists {
		t.Fatal("session still registered after DELETE")
	}
}

func TestBuildPTYEnvStripsNoColorAndHeadlessVars(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	t.Setenv("CI", "1")
	t.Setenv("CODEX_CI", "1")
	t.Setenv("CODEX_SHELL", "1")
	t.Setenv("CODEX_TOOL_CALL_ID", "call_123")
	t.Setenv("CODEX_THREAD_ID", "parent-codex")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "parent-agy")
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", `{"tool":{"conversationId":"parent-agy"}}`)
	t.Setenv("FORCE_COLOR", "0")
	t.Setenv("CLICOLOR_FORCE", "0")
	t.Setenv("TERM_PROGRAM", "headless")
	t.Setenv("CLICOLOR", "0")

	env := buildPTYEnv(map[string]string{"SWARX_TASK_ID": "task_abc"})
	got := make(map[string]string, len(env))
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if ok {
			got[k] = v
		}
	}

	for _, stripped := range []string{
		"NO_COLOR", "CI", "CODEX_CI", "CODEX_SHELL", "CODEX_TOOL_CALL_ID", "CODEX_THREAD_ID",
		"ANTIGRAVITY_CONVERSATION_ID", "ANTIGRAVITY_SOURCE_METADATA", "FORCE_COLOR", "CLICOLOR_FORCE", "TERM_PROGRAM",
	} {
		if _, exists := got[stripped]; exists {
			t.Fatalf("expected %s to be stripped from PTY env, got %q", stripped, got[stripped])
		}
	}
	if got["TERM"] != "xterm-256color" {
		t.Fatalf("TERM = %q, want xterm-256color", got["TERM"])
	}
	if got["COLORTERM"] != "truecolor" {
		t.Fatalf("COLORTERM = %q, want truecolor", got["COLORTERM"])
	}
	if got["CLICOLOR"] != "1" {
		t.Fatalf("CLICOLOR = %q, want 1", got["CLICOLOR"])
	}
	if got["SWARX_TASK_ID"] != "task_abc" {
		t.Fatalf("SWARX_TASK_ID = %q, want task_abc", got["SWARX_TASK_ID"])
	}
}

func TestSessionInjectsSwarxPTYAndTaskEnv(t *testing.T) {
	mgr := NewManager()

	outFile := filepath.Join(t.TempDir(), "pty-env.txt")
	sess, err := mgr.Start(StartOptions{
		WorkspaceID:   "ws_1",
		TaskID:        "task_env_1",
		Command:       "/bin/sh",
		Args:          []string{"-c", `printf '%s|%s\n' "$SWARX_PTY_SESSION_ID" "$SWARX_TASK_ID" > ` + outFile},
		Cwd:           t.TempDir(),
		DisableMirror: true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	t.Cleanup(func() { _ = mgr.CloseSession(sess.ID()) })
	waitUntil(t, 3*time.Second, "env file written by PTY child", func() bool {
		b, err := os.ReadFile(outFile)
		return err == nil && len(bytes.TrimSpace(b)) > 0
	})
	raw, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	want := sess.ID() + "|task_env_1"
	if got := strings.TrimSpace(string(raw)); got != want {
		t.Fatalf("PTY child env = %q, want %q", got, want)
	}
}

func TestSessionActivityTwoLayerStateMachine(t *testing.T) {
	var (
		mu     sync.Mutex
		events []protocol.PTYActivity
	)
	mgr := NewManager(
		WithSilenceDuration(120*time.Millisecond),
		WithActivityCallback(func(act protocol.PTYActivity) {
			mu.Lock()
			events = append(events, act)
			mu.Unlock()
		}),
	)
	defer mgr.Shutdown()

	sess, err := mgr.Start(StartOptions{
		TabID:         "tab_act_1",
		WorkspaceID:   "ws_1",
		Command:       "/bin/sh",
		Env:           map[string]string{"PS1": "ACT$ ", "ENV": ""},
		Cols:          80,
		Rows:          24,
		DisableMirror: true,
	})
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	id := sess.ID()

	// Layer-2 output burst transitions idle -> working, then silence reverts to idle.
	if _, err := sess.WriteInput([]byte("echo BURST_ACTIVITY_1\n")); err != nil {
		t.Fatalf("WriteInput: %v", err)
	}
	waitUntil(t, 3*time.Second, "layer-2 burst working and silence idle", func() bool {
		mu.Lock()
		defer mu.Unlock()
		var sawWork, sawIdleAfter bool
		for _, ev := range events {
			if ev.SessionID != id {
				continue
			}
			if ev.State == protocol.AgentTabWorking && !ev.HookDriven {
				sawWork = true
			} else if sawWork && ev.State == protocol.AgentTabIdle && !ev.HookDriven {
				sawIdleAfter = true
			}
		}
		return sawWork && sawIdleAfter
	})

	// Layer-1 hook transitions take precedence: silence timer must not revert HookDriven=true working.
	if _, err := mgr.ReportActivity(id, protocol.AgentTabWorking, "UserPromptSubmit"); err != nil {
		t.Fatalf("ReportActivity UserPromptSubmit: %v", err)
	}
	time.Sleep(220 * time.Millisecond)
	snap := sess.Metadata()
	if snap.Activity == nil || snap.Activity.State != protocol.AgentTabWorking || !snap.Activity.HookDriven {
		t.Fatalf("expected hook-driven working to resist silence timer, got %+v", snap.Activity)
	}

	// Hook PermissionRequest -> waiting; Hook Stop -> idle.
	if _, err := mgr.ReportActivity(id, protocol.AgentTabWaiting, "PermissionRequest"); err != nil {
		t.Fatalf("ReportActivity PermissionRequest: %v", err)
	}
	if snap = sess.Metadata(); snap.Activity == nil || snap.Activity.State != protocol.AgentTabWaiting {
		t.Fatalf("expected waiting state, got %+v", snap.Activity)
	}
	if _, err := mgr.ReportActivity(id, protocol.AgentTabIdle, "Stop"); err != nil {
		t.Fatalf("ReportActivity Stop: %v", err)
	}
	if snap = sess.Metadata(); snap.Activity == nil || snap.Activity.State != protocol.AgentTabIdle {
		t.Fatalf("expected idle state after Stop hook, got %+v", snap.Activity)
	}

	// Clean exit 0 -> idle with ExitCode == 0.
	if _, err := sess.WriteInput([]byte("exit 0\n")); err != nil {
		t.Fatalf("WriteInput exit 0: %v", err)
	}
	waitUntil(t, 3*time.Second, "exit 0 -> idle", func() bool {
		s := sess.Metadata()
		return s.Status == protocol.PTYExited && s.Activity != nil && s.Activity.State == protocol.AgentTabIdle &&
			s.Activity.ExitCode != nil && *s.Activity.ExitCode == 0
	})

	// Non-zero exit 1 -> error with ExitCode == 1.
	sessErr, err := mgr.Start(StartOptions{
		TabID:         "tab_act_err",
		WorkspaceID:   "ws_1",
		Command:       "/bin/sh",
		Args:          []string{"-c", "exit 1"},
		DisableMirror: true,
	})
	if err != nil {
		t.Fatalf("Start failing pty: %v", err)
	}
	waitUntil(t, 3*time.Second, "exit 1 -> error", func() bool {
		s := sessErr.Metadata()
		return s.Status == protocol.PTYExited && s.Activity != nil && s.Activity.State == protocol.AgentTabError &&
			s.Activity.ExitCode != nil && *s.Activity.ExitCode == 1
	})
}
