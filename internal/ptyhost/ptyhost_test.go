package ptyhost

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/plugins/terminal"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestRingBufferWrapAndCopy(t *testing.T) {
	rb := newRingBuffer(8)
	if got := rb.Bytes(); got != nil {
		t.Fatalf("empty ring returned %q, want nil", got)
	}
	for _, tc := range []struct{ write, want string }{
		{"abcd", "abcd"},
		{"efgh", "abcdefgh"},
		{"123", "defgh123"},
		{"0123456789XY", "456789XY"},
	} {
		rb.Write([]byte(tc.write))
		if got := string(rb.Bytes()); got != tc.want {
			t.Fatalf("after Write(%q) = %q, want %q", tc.write, got, tc.want)
		}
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

func newTestPipeConn() *testPipeConn { return &testPipeConn{notify: make(chan struct{}, 1)} }

func (p *testPipeConn) signal() {
	select {
	case p.notify <- struct{}{}:
	default:
	}
}

func (p *testPipeConn) push(b []byte) {
	if len(b) == 0 {
		return
	}
	p.mu.Lock()
	p.buf.Write(b)
	p.mu.Unlock()
	p.signal()
}

func (p *testPipeConn) Read(dst []byte) (int, error) {
	for {
		p.mu.Lock()
		if p.buf.Len() > 0 {
			n, err := p.buf.Read(dst)
			p.mu.Unlock()
			return n, err
		}
		closed := p.closed
		p.mu.Unlock()
		if closed {
			return 0, io.EOF
		}
		<-p.notify
	}
}

func (p *testPipeConn) Write(src []byte) (int, error) { return len(src), nil }

func (p *testPipeConn) Close() error {
	p.mu.Lock()
	p.closed = true
	p.mu.Unlock()
	p.signal()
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

func writeInput(t *testing.T, w interface{ WriteInput([]byte) (int, error) }, data string) {
	t.Helper()
	if _, err := w.WriteInput([]byte(data)); err != nil {
		t.Fatalf("WriteInput(%q): %v", data, err)
	}
}

func startTestShell(t *testing.T, mgr *Manager, ps1 string, opts StartOptions) *Session {
	t.Helper()
	if opts.Command == "" {
		opts.Command = "/bin/sh"
	}
	if opts.Env == nil {
		opts.Env = map[string]string{}
	}
	if ps1 != "" {
		opts.Env["PS1"] = ps1
		opts.Env["ENV"] = ""
	}
	sess, err := mgr.Start(opts)
	testutil.NoError(t, err, "mgr.Start")
	return sess
}

type testMirror struct {
	client   *Client
	term     *terminal.Terminal
	done     chan struct{}
	exitedCh chan int

	mu       sync.Mutex
	order    []protocol.PTYFrameType
	lastSize [4]int
}

func attachTestMirror(t *testing.T, sess *Session) *testMirror {
	t.Helper()
	c, err := sess.Attach(AttachModeMirror)
	testutil.NoError(t, err, "Attach mirror")
	pipe := newTestPipeConn()
	term, err := terminal.New(terminal.Options{Conn: pipe, ResizeByConn: true, NoExitMessage: true})
	testutil.NoError(t, err, "client terminal")

	tm := &testMirror{client: c, term: term, done: make(chan struct{}), exitedCh: make(chan int, 1)}
	go func() {
		defer close(tm.done)
		for f := range c.Frames() {
			tm.mu.Lock()
			tm.order = append(tm.order, f.Type)
			tm.mu.Unlock()
			switch f.Type {
			case protocol.PTYFrameResize:
				term.ResizePixels(f.Cols, f.Rows, f.CellW, f.CellH)
				tm.mu.Lock()
				tm.lastSize = [4]int{f.Cols, f.Rows, f.CellW, f.CellH}
				tm.mu.Unlock()
			case protocol.PTYFrameMirrorFrame:
				pipe.push(f.Data)
			case protocol.PTYFrameExited:
				if f.ExitCode != nil {
					tm.exitedCh <- *f.ExitCode
				}
			}
		}
	}()
	t.Cleanup(func() {
		_ = c.Close()
		<-tm.done
		_ = term.Close()
	})
	return tm
}

func dialAttach(ctx context.Context, dialFn func(context.Context) (net.Conn, error), sessionID string, mode AttachMode) (*FrameConn, error) {
	conn, err := dialFn(ctx)
	if err != nil {
		return nil, err
	}
	target := fmt.Sprintf("%s/%s/attach?mode=%s", protocol.PathPTYSessions, url.PathEscape(sessionID), url.QueryEscape(string(mode)))
	if _, err := fmt.Fprintf(conn, "GET %s HTTP/1.1\r\nHost: swarxd\r\nConnection: Upgrade\r\nUpgrade: %s\r\n\r\n", target, UpgradeProtocol); err != nil {
		_ = conn.Close()
		return nil, err
	}
	br := bufio.NewReader(conn)
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	resp, err := http.ReadResponse(br, req)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		if resp != nil {
			_ = resp.Body.Close()
		}
		_ = conn.Close()
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("unexpected attach upgrade status %d", resp.StatusCode)
	}
	return NewFrameConn(conn, br), nil
}

func TestSessionMirrorAttachDetachReattach(t *testing.T) {
	mgr := NewManager()
	defer mgr.Shutdown()

	sess := startTestShell(t, mgr, "HOST$ ", StartOptions{WorkspaceID: "ws_1", TaskID: "task_1"})
	m1 := attachTestMirror(t, sess)

	waitUntil(t, 8*time.Second, "initial shell prompt in mirror #1", func() bool {
		return strings.Contains(m1.term.Text(), "HOST$")
	})
	m1.mu.Lock()
	if len(m1.order) < 2 || m1.order[0] != protocol.PTYFrameResize || m1.order[1] != protocol.PTYFrameMirrorFrame {
		t.Fatalf("expected in-band resize before first mirror frame, got order %v", m1.order)
	}
	m1.mu.Unlock()

	writeInput(t, m1.client, "printf '中文镜像测试_OK\\n'\n")
	waitUntil(t, 8*time.Second, "chinese output on mirror #1", func() bool {
		return strings.Contains(m1.term.Text(), "中文镜像测试_OK")
	})

	// ResizePixels must emit in-band PTYFrameResize before emitting new-size Mirror frames.
	testutil.NoError(t, m1.client.Resize(104, 30, 9, 18), "Resize")
	waitUntil(t, 5*time.Second, "in-band resize 104x30", func() bool {
		m1.mu.Lock()
		defer m1.mu.Unlock()
		return m1.lastSize == [4]int{104, 30, 9, 18}
	})
	if cols, rows := m1.term.Size(); cols != 104 || rows != 30 {
		t.Fatalf("client term1 size = %dx%d, want 104x30", cols, rows)
	}

	// Detach client 1: underlying PTY process MUST stay alive.
	_ = m1.client.Close()
	<-m1.done
	time.Sleep(60 * time.Millisecond)
	if !sess.IsAlive() {
		t.Fatal("closing mirror client killed underlying PTY process")
	}

	// Background TUI draws while no client is attached.
	sess.feedOutput([]byte("\x1b[2;1H\x1b[33m[后台继续]\x1b[0m 相对光标重绘_PASS\r\n"), false)

	// Client 2 attaches and receives exact server size + complete mirrored state.
	m2 := attachTestMirror(t, sess)
	waitUntil(t, 8*time.Second, "reattached mirror #2 state", func() bool {
		txt := m2.term.Text()
		return strings.Contains(txt, "中文镜像测试_OK") && strings.Contains(txt, "相对光标重绘_PASS")
	})
	if cols, rows := m2.term.Size(); cols != 104 || rows != 30 {
		t.Fatalf("reattached client term2 size = %dx%d, want 104x30", cols, rows)
	}

	writeInput(t, m2.client, "echo REATTACH_INPUT_OK\n")
	waitUntil(t, 8*time.Second, "reattached input output", func() bool {
		return strings.Contains(m2.term.Text(), "REATTACH_INPUT_OK")
	})
}

func TestSessionMode2026SyncOutputDueFlush(t *testing.T) {
	mgr := NewManager()
	defer mgr.Shutdown()

	sess := startTestShell(t, mgr, "SYNC$ ", StartOptions{})
	m := attachTestMirror(t, sess)

	waitUntil(t, 5*time.Second, "initial sync prompt", func() bool {
		return strings.Contains(m.term.Text(), "SYNC$")
	})

	// Hold synchronized output (mode 2026): frame must be held back until released.
	sess.feedOutput([]byte("\x1b[?2026hSYNC_PART_A_"), false)
	time.Sleep(120 * time.Millisecond)
	if strings.Contains(m.term.Text(), "SYNC_PART_A_") {
		t.Fatalf("expected mirror frame held while mode 2026 active, got %q", m.term.Text())
	}

	// Release synchronized output: both parts flush immediately.
	sess.feedOutput([]byte("SYNC_PART_B\x1b[?2026l\r\n"), false)
	waitUntil(t, 5*time.Second, "released mode 2026 batch", func() bool {
		return strings.Contains(m.term.Text(), "SYNC_PART_A_SYNC_PART_B")
	})

	// Unreleased mode 2026 hold must still flush automatically via the due retry timer.
	sess.feedOutput([]byte("\x1b[?2026hSYNC_TIMEOUT_AUTORELEASE\r\n"), false)
	waitUntil(t, 4*time.Second, "due timer flush after 1s hold", func() bool {
		return strings.Contains(m.term.Text(), "SYNC_TIMEOUT_AUTORELEASE")
	})
}

func TestSessionRawAttachRingBufferAndDetach(t *testing.T) {
	mgr := NewManager()
	defer mgr.Shutdown()

	sess := startTestShell(t, mgr, "RAW$ ", StartOptions{})
	writeInput(t, sess, "echo BEFORE_RAW_ATTACH\n")
	waitUntil(t, 5*time.Second, "history buffered in ring", func() bool {
		return strings.Contains(string(sess.ring.Bytes()), "BEFORE_RAW_ATTACH")
	})

	rawClient, err := sess.Attach(AttachModeRaw)
	testutil.NoError(t, err, "Attach raw")

	var mu sync.Mutex
	var sawResize bool
	var snapData string
	var liveData strings.Builder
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

	writeInput(t, rawClient, "echo LIVE_RAW_OK\n")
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

	sess := startTestShell(t, mgr, "CLR$ ", StartOptions{})
	m := attachTestMirror(t, sess)

	writeInput(t, m.client, "echo OLD_LINE_TO_CLEAR\n")
	waitUntil(t, 5*time.Second, "OLD_LINE_TO_CLEAR visible", func() bool {
		return strings.Contains(m.term.Text(), "OLD_LINE_TO_CLEAR")
	})

	if !m.client.ClearScreen() {
		t.Fatal("ClearScreen returned false on main screen")
	}
	waitUntil(t, 5*time.Second, "OLD_LINE_TO_CLEAR cleared from mirror", func() bool {
		return !strings.Contains(m.term.Text(), "OLD_LINE_TO_CLEAR")
	})

	writeInput(t, m.client, "exit 7\n")
	select {
	case code := <-m.exitedCh:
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

	sockPath := filepath.Join(testutil.ShortTempDir(t, "osw-pty-*"), "p.sock")
	srv := testutil.StartUnixHTTP(t, sockPath, mgr)
	defer srv.Close()

	dialUnix := func(ctx context.Context) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", sockPath)
	}
	httpClient := &http.Client{
		Transport: &http.Transport{
			DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) { return dialUnix(ctx) },
		},
	}

	// 1. Create PTY session over REST.
	createBody, _ := json.Marshal(protocol.CreatePTYRequest{
		WorkspacePath: t.TempDir(), TaskID: "task_e2e", Command: "/bin/sh",
		Env: map[string]string{"PS1": "UDS$ ", "ENV": ""}, Cols: 80, Rows: 24,
	})
	resp, err := httpClient.Post("http://unix"+protocol.PathPTYSessions, "application/json", bytes.NewReader(createBody))
	testutil.NoError(t, err, "POST /v1/pty/sessions")
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST status = %d, want 201", resp.StatusCode)
	}
	var created protocol.CreatePTYResponse
	testutil.NoError(t, json.NewDecoder(resp.Body).Decode(&created), "decode create response")
	sid := created.Session.ID
	if sid == "" || created.Session.Status != protocol.PTYRunning {
		t.Fatalf("unexpected session: %+v", created.Session)
	}

	// 2. Sync theme over REST.
	themeBody, _ := json.Marshal(ThemePayloadFrom(terminal.DarkTheme()))
	themeResp, err := httpClient.Post("http://unix"+protocol.PathPTYSessions+"/"+sid+"/theme", "application/json", bytes.NewReader(themeBody))
	testutil.NoError(t, err, "POST theme")
	_ = themeResp.Body.Close()
	if themeResp.StatusCode != http.StatusOK {
		t.Fatalf("theme status = %d, want 200", themeResp.StatusCode)
	}

	// 3. Attach over Unix socket HTTP Upgrade (mirror mode).
	fc, err := dialAttach(context.Background(), dialUnix, sid, AttachModeMirror)
	testutil.NoError(t, err, "dialAttach")

	testutil.NoError(t, fc.WriteFrame(protocol.PTYFrame{Type: protocol.PTYFramePing}), "ping")
	testutil.NoError(t, fc.WriteFrame(protocol.PTYFrame{Type: protocol.PTYFrameResize, Cols: 96, Rows: 28, CellW: 8, CellH: 16}), "resize")
	testutil.NoError(t, fc.WriteFrame(protocol.PTYFrame{Type: protocol.PTYFrameInput, Data: []byte("echo SOCKET_MIRROR_OK\n")}), "input")

	pipe := newTestPipeConn()
	clientTerm, err := terminal.New(terminal.Options{Conn: pipe, ResizeByConn: true, NoExitMessage: true})
	testutil.NoError(t, err, "clientTerm")
	defer clientTerm.Close()

	var mu sync.Mutex
	var sawPong bool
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
	if sess, ok := mgr.Get(sid); !ok || !sess.IsAlive() {
		t.Fatal("expected PTY session to remain alive after Unix socket detach")
	}

	// 5. Explicitly delete session over REST.
	delReq, _ := http.NewRequest(http.MethodDelete, "http://unix"+protocol.PathPTYSessions+"/"+sid, nil)
	delResp, err := httpClient.Do(delReq)
	testutil.NoError(t, err, "DELETE session")
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("DELETE status = %d, want 200", delResp.StatusCode)
	}
	if _, exists := mgr.Get(sid); exists {
		t.Fatal("session still registered after DELETE")
	}
}

func TestBuildPTYEnvStripsNoColorAndHeadlessVars(t *testing.T) {
	stripped := map[string]string{
		"NO_COLOR": "1", "CI": "1", "CODEX_CI": "1", "CODEX_SHELL": "1",
		"CODEX_TOOL_CALL_ID": "call_123", "CODEX_THREAD_ID": "parent-codex",
		"ANTIGRAVITY_CONVERSATION_ID": "parent-agy", "ANTIGRAVITY_SOURCE_METADATA": `{"tool":{"conversationId":"parent-agy"}}`,
		"FORCE_COLOR": "0", "CLICOLOR_FORCE": "0", "TERM_PROGRAM": "headless",
	}
	for k, v := range stripped {
		t.Setenv(k, v)
	}
	t.Setenv("CLICOLOR", "0")

	got := map[string]string{}
	for _, entry := range buildPTYEnv(map[string]string{"SWARX_TASK_ID": "task_abc"}) {
		if k, v, ok := strings.Cut(entry, "="); ok {
			got[k] = v
		}
	}
	for k := range stripped {
		if _, exists := got[k]; exists {
			t.Fatalf("expected %s stripped from PTY env, got %q", k, got[k])
		}
	}
	for k, want := range map[string]string{"TERM": "xterm-256color", "COLORTERM": "truecolor", "CLICOLOR": "1", "SWARX_TASK_ID": "task_abc"} {
		if got[k] != want {
			t.Fatalf("%s = %q, want %q", k, got[k], want)
		}
	}
}

func TestSessionInjectsSwarxPTYAndTaskEnv(t *testing.T) {
	mgr := NewManager()
	outFile := filepath.Join(t.TempDir(), "pty-env.txt")
	sess, err := mgr.Start(StartOptions{
		WorkspaceID: "ws_1", TaskID: "task_env_1", Command: "/bin/sh",
		Args:          []string{"-c", `printf '%s|%s\n' "$SWARX_PTY_SESSION_ID" "$SWARX_TASK_ID" > ` + outFile},
		Cwd:           t.TempDir(),
		DisableMirror: true,
	})
	testutil.NoError(t, err, "Start")
	t.Cleanup(func() { _ = mgr.CloseSession(sess.ID()) })
	waitUntil(t, 3*time.Second, "env file written by PTY child", func() bool {
		b, err := os.ReadFile(outFile)
		return err == nil && len(bytes.TrimSpace(b)) > 0
	})
	raw, err := os.ReadFile(outFile)
	testutil.NoError(t, err, "ReadFile")
	if got, want := strings.TrimSpace(string(raw)), sess.ID()+"|task_env_1"; got != want {
		t.Fatalf("PTY child env = %q, want %q", got, want)
	}
}

func TestSessionActivityTwoLayerStateMachine(t *testing.T) {
	var mu sync.Mutex
	var events []protocol.PTYActivity
	mgr := NewManager(WithActivityCallback(func(act protocol.PTYActivity) {
		mu.Lock()
		events = append(events, act)
		mu.Unlock()
	}))
	mgr.silenceDuration = 120 * time.Millisecond
	defer mgr.Shutdown()

	sess := startTestShell(t, mgr, "ACT$ ", StartOptions{TabID: "tab_act_1", WorkspaceID: "ws_1", DisableMirror: true})
	id := sess.ID()

	// Layer-2 output burst transitions idle -> working, then silence reverts to idle.
	writeInput(t, sess, "echo BURST_ACTIVITY_1\n")
	waitUntil(t, 3*time.Second, "layer-2 burst working and silence idle", func() bool {
		mu.Lock()
		defer mu.Unlock()
		var sawWork, sawIdleAfter bool
		for _, ev := range events {
			if ev.SessionID != id || ev.HookDriven {
				continue
			}
			if ev.State == protocol.AgentTabWorking {
				sawWork = true
			} else if sawWork && ev.State == protocol.AgentTabIdle {
				sawIdleAfter = true
			}
		}
		return sawWork && sawIdleAfter
	})

	// Layer-1 hook transitions take precedence over silence timer.
	_, err := mgr.ReportActivity(id, protocol.AgentTabWorking, "UserPromptSubmit")
	testutil.NoError(t, err, "UserPromptSubmit")
	time.Sleep(220 * time.Millisecond)
	if act := sess.Metadata().Activity; act == nil || act.State != protocol.AgentTabWorking || !act.HookDriven {
		t.Fatalf("expected hook-driven working to resist silence timer, got %+v", act)
	}

	for _, tc := range []struct {
		state  protocol.AgentTabStatus
		source string
	}{
		{protocol.AgentTabWaiting, "PermissionRequest"},
		{protocol.AgentTabIdle, "Stop"},
	} {
		_, err := mgr.ReportActivity(id, tc.state, tc.source)
		testutil.NoError(t, err, tc.source)
		if act := sess.Metadata().Activity; act == nil || act.State != tc.state {
			t.Fatalf("after %s got %+v, want %s", tc.source, act, tc.state)
		}
	}

	// Clean exit 0 -> idle with ExitCode == 0.
	writeInput(t, sess, "exit 0\n")
	waitUntil(t, 3*time.Second, "exit 0 -> idle", func() bool {
		s := sess.Metadata()
		return s.Status == protocol.PTYExited && s.Activity != nil && s.Activity.State == protocol.AgentTabIdle &&
			s.Activity.ExitCode != nil && *s.Activity.ExitCode == 0
	})

	// Non-zero exit 1 -> error with ExitCode == 1.
	sessErr, err := mgr.Start(StartOptions{
		TabID: "tab_act_err", WorkspaceID: "ws_1", Command: "/bin/sh", Args: []string{"-c", "exit 1"}, DisableMirror: true,
	})
	testutil.NoError(t, err, "Start failing pty")
	waitUntil(t, 3*time.Second, "exit 1 -> error", func() bool {
		s := sessErr.Metadata()
		return s.Status == protocol.PTYExited && s.Activity != nil && s.Activity.State == protocol.AgentTabError &&
			s.Activity.ExitCode != nil && *s.Activity.ExitCode == 1
	})
}
