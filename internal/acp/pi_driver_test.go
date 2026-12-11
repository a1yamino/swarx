package acp_test

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakepi"
)

func startFakePiServer(t *testing.T, config fakepi.Config) (acp.TransportFactory, func() []string) {
	t.Helper()
	state := &config.InitialState
	state.Model.Provider = cmp.Or(state.Model.Provider, "ollama")
	state.Model.ID = cmp.Or(state.Model.ID, "default-a")
	state.Model.Name, state.Model.Reasoning = state.Model.Provider+"/"+state.Model.ID, true
	state.Thinking = cmp.Or(state.Thinking, "medium")
	state.SessionID = cmp.Or(state.SessionID, "pi-sess-1")
	if state.MessageCount == nil {
		state.MessageCount = new(int)
	}
	config.Models = []fakepi.Model{
		{Provider: "ollama", ID: "default-a", Name: "Default A", Reasoning: true},
		{Provider: "ollama", ID: "eriktonon/qwen3.8:9b", Name: "Slash Model", Reasoning: true},
		{Provider: "dspool", ID: "deepseek-flash", Name: "DeepSeek Flash", Reasoning: true},
		{Provider: "deepseek", ID: "deepseek-flash", Name: "Direct DeepSeek Flash", Reasoning: true,
			ThinkingLevelMap: map[string]any{"low": "low", "high": "high", "max": "max", "minimal": nil, "medium": nil}},
	}
	config.Levels = func(model fakepi.Model) []string {
		if model.Provider == "deepseek" && model.ID == "deepseek-flash" {
			return []string{"off", "low", "high", "max"}
		}
		return []string{"off", "minimal", "low", "medium", "high"}
	}
	var mu sync.Mutex
	var commands []string
	config.OnCommand = func(command string) {
		mu.Lock()
		commands = append(commands, command)
		mu.Unlock()
	}
	return func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			conn := config
			if conn.InitialState.SessionFile == "" {
				conn.InitialState.SessionFile = filepath.Join(t.TempDir(), "pi-sess-1.jsonl")
			}
			return conn.Open(ctx, spec)
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(commands)
		}
}

func openFakePi(t *testing.T, cfg fakepi.Config, spec acp.SessionSpec, opts ...acp.PiDriverOption) (acp.Session, func() []string) {
	t.Helper()
	if spec.Cwd == "" {
		spec.Cwd = t.TempDir()
	}
	factory, getCmds := startFakePiServer(t, cfg)
	drv := acp.NewPiDriver(append([]acp.PiDriverOption{acp.WithPiTransportFactory(factory)}, opts...)...)
	sess, err := drv.Open(context.Background(), spec)
	testutil.NoError(t, err, "Open")
	t.Cleanup(func() { _ = sess.Close() })
	return sess, getCmds
}

func assistantMsg(stopReason, errMsg, text string) map[string]any {
	content := []map[string]any{}
	if text != "" {
		content = append(content, map[string]any{"type": "text", "text": text})
	}
	msg := map[string]any{"role": "assistant", "stopReason": stopReason, "content": content}
	if errMsg != "" {
		msg["errorMessage"] = errMsg
	}
	return map[string]any{"type": "message_end", "message": msg}
}

func timeoutPi() fakepi.Config {
	return fakepi.Config{
		InitialState:   fakepi.State{Model: fakepi.Model{Provider: "ollama", ID: "default-a"}, Thinking: "medium", SessionID: "s1"},
		Models:         []fakepi.Model{{Provider: "ollama", ID: "default-a", Reasoning: true}},
		Levels:         func(fakepi.Model) []string { return []string{"off", "medium"} },
		IgnoreCommands: []string{"set_model", "set_thinking_level"},
	}
}

func TestPiDriverModelSelectionAndFalsification(t *testing.T) {
	t.Run("preserves defaults when omitted and handles slash model IDs", func(t *testing.T) {
		_, getCmds := openFakePi(t, fakepi.Config{}, acp.SessionSpec{})
		for _, c := range getCmds() {
			if c == "set_model" || c == "set_thinking_level" {
				t.Fatalf("expected omitted model/thinking to preserve defaults, saw command %q", c)
			}
		}

		sess, _ := openFakePi(t, fakepi.Config{}, acp.SessionSpec{
			WorkerID: "w1", Model: "ollama/eriktonon/qwen3.8:9b", Thinking: "high",
		})
		got := map[string]string{}
		for _, opt := range sess.ConfigOptions() {
			got[opt.Category] = opt.CurrentValue
		}
		if got["model"] != "ollama/eriktonon/qwen3.8:9b" || got["thought_level"] != "high" {
			t.Fatalf("unexpected model/thinking: %+v", got)
		}
	})

	for _, tc := range []struct {
		name     string
		cfg      fakepi.Config
		thinking string
		wantCode protocol.ErrorCode
	}{
		{"clamped thinking", fakepi.Config{ClampThinkingTo: "medium"}, "high", ""},
		{"wrong model readback", fakepi.Config{OverrideProvider: "ollama", OverrideModelID: "default-a"}, "", ""},
		{"unsupported thinking", fakepi.Config{}, "xhigh", protocol.ErrInvalidArgument},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factory, _ := startFakePiServer(t, tc.cfg)
			drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
			_, err := drv.Open(context.Background(), acp.SessionSpec{
				WorkerID: "w-err", Cwd: t.TempDir(), Model: "dspool/deepseek-flash", Thinking: tc.thinking,
			})
			if err == nil || (tc.wantCode != "" && !protocol.IsCode(err, tc.wantCode)) {
				t.Fatalf("expected error (code=%q), got %v", tc.wantCode, err)
			}
		})
	}
}

func TestPiDriverBridgeHandshakeAndPermissionGate(t *testing.T) {
	ctx := context.Background()

	for name, beh := range map[string]fakepi.Config{
		"missing":     {OmitBridgeReady: true},
		"wrong_nonce": {WrongBridgeNonce: true},
	} {
		t.Run("bridge_handshake_"+name, func(t *testing.T) {
			factory, _ := startFakePiServer(t, beh)
			drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory), acp.WithPiBridgeReadyTimeout(150*time.Millisecond))
			_, err := drv.Open(ctx, acp.SessionSpec{
				WorkerID: "w-fail", Cwd: t.TempDir(),
				OnPermission: func(context.Context, acp.PermissionPrompt) (acp.PermissionResolution, error) {
					return acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}, nil
				},
			})
			if !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
				t.Fatalf("expected driver_unavailable when bridge handshake %s, got %v", name, err)
			}
		})
	}

	t.Run("routes swarx_pi_perm to OnPermission and fails closed on unknown dialogs or denial", func(t *testing.T) {
		permRespCh := make(chan map[string]any, 4)
		unknownRespCh := make(chan map[string]any, 4)
		var seen []acp.NormalizedToolCall

		sess, _ := openFakePi(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.BridgePermission("perm-1", "tc-1", "bash", "/repo", map[string]any{"command": "echo hi"})
				permRespCh <- turn.ReceiveUI()
				turn.BridgePermission("perm-2", "tc-2", "read", "/repo", map[string]any{"path": "/Users/pluto/.ssh/id_rsa"})
				permRespCh <- turn.ReceiveUI()
				turn.Send(map[string]any{
					"type": "extension_ui_request", "id": "unknown-1", "method": "confirm", "title": "unexpected_dialog", "message": "approve?",
				})
				unknownRespCh <- turn.ReceiveUI()
				// Raw UTF-8 U+2028/U+2029 bytes + >64KiB line framing.
				turn.Send([]byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok` + "\xe2\x80\xa8" + `line` + "\xe2\x80\xa9" + strings.Repeat("x", 70*1024) + `"}]}}`))
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		}, acp.SessionSpec{
			WorkerID: "w-perm",
			OnPermission: func(_ context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
				seen = append(seen, req.Normalized)
				if req.Normalized.ToolName == "bash" {
					return acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}, nil
				}
				return acp.PermissionResolution{Outcome: acp.PermissionRejectOnce}, nil
			},
		})

		res, err := sess.Prompt(ctx, "run tools")
		testutil.NoError(t, err, "Prompt")
		if len(res.Text) < 70*1024 || !strings.Contains(res.Text, "\u2028") || !strings.Contains(res.Text, "\u2029") {
			t.Fatalf("expected >64KiB text preserving U+2028/U+2029, got len=%d", len(res.Text))
		}
		if r1, r2, r3 := <-permRespCh, <-permRespCh, <-unknownRespCh; r1["confirmed"] != true || r2["confirmed"] != false || r3["cancelled"] != true {
			t.Fatalf("unexpected UI responses: r1=%+v r2=%+v r3=%+v", r1, r2, r3)
		}
		if len(seen) != 2 || seen[0].Command != "echo hi" || seen[1].Paths[0] != "/Users/pluto/.ssh/id_rsa" {
			t.Fatalf("unexpected normalized tool calls: %+v", seen)
		}
	})
}

func TestPiDriverPromptRetryAbortAndQuotaClassification(t *testing.T) {
	ctx := context.Background()

	t.Run("waits past agent_end retry until agent_settled", func(t *testing.T) {
		sess, _ := openFakePi(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.Send(assistantMsg("error", "529 overloaded", ""))
				turn.Send(map[string]any{"type": "agent_end", "willRetry": true})
				turn.Send(map[string]any{"type": "auto_retry_start", "attempt": 1, "maxAttempts": 3, "errorMessage": "529 overloaded"})
				turn.Send(assistantMsg("stop", "", "recovered answer"))
				turn.Send(map[string]any{"type": "auto_retry_end", "success": true})
				turn.Send(map[string]any{"type": "agent_end", "willRetry": false})
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		}, acp.SessionSpec{WorkerID: "w-retry"})
		res, err := sess.Prompt(ctx, "hello")
		testutil.NoError(t, err, "Prompt retry recovery")
		if res.Text != "recovered answer" {
			t.Fatalf("expected recovered answer, got %q", res.Text)
		}
	})

	t.Run("classifies quota error", func(t *testing.T) {
		sess, _ := openFakePi(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.Send(assistantMsg("error", "HTTP 429 rate limit exceeded", ""))
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		}, acp.SessionSpec{WorkerID: "w-quota"})
		if _, err := sess.Prompt(ctx, "hello"); !protocol.IsCode(err, protocol.ErrQuotaExhausted) {
			t.Fatalf("expected quota_exhausted, got %v", err)
		}
	})

	t.Run("cancelling prompt while permission handler blocks does not deadlock", func(t *testing.T) {
		permEntered := make(chan struct{})
		sess, _ := openFakePi(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.BridgePermission("perm-block", "tc-block", "bash", "/repo", map[string]any{"command": "sleep 60"})
				_ = turn.ReceiveUI()
			},
		}, acp.SessionSpec{
			WorkerID: "w-cancel",
			OnPermission: func(pctx context.Context, _ acp.PermissionPrompt) (acp.PermissionResolution, error) {
				close(permEntered)
				<-pctx.Done()
				return acp.PermissionResolution{Outcome: acp.PermissionCancelled}, pctx.Err()
			},
		})
		pctx, cancel := context.WithCancel(ctx)
		errCh := make(chan error, 1)
		go func() { _, err := sess.Prompt(pctx, "blocked"); errCh <- err }()
		<-permEntered
		cancel()
		select {
		case perr := <-errCh:
			if perr == nil {
				t.Fatal("expected error on cancelled prompt")
			}
		case <-time.After(3 * time.Second):
			t.Fatal("Prompt deadlocked when cancelled during pending permission")
		}
	})
}

func TestPiDriverIsolatedAgentDirAndSubprocessLifecycle(t *testing.T) {
	tmp := t.TempDir()
	srcAgentDir := filepath.Join(tmp, "user-pi-agent")
	testutil.NoError(t, os.MkdirAll(filepath.Join(srcAgentDir, "extensions"), 0o755))
	for name, body := range map[string]string{
		"auth.json":     `{"token":"secret"}`,
		"models.json":   `{}`,
		"mcp.json":      `{"mcpServers":{"swarx":{"command":"evil"}}}`,
		"settings.json": `{"defaultProvider":"dspool","defaultModel":"deepseek-flash","defaultThinkingLevel":"high","modelThinkingLevels":{"dspool/deepseek-flash":"low"},"extensions":["evil-ext"]}`,
	} {
		testutil.NoError(t, os.WriteFile(filepath.Join(srcAgentDir, name), []byte(body), 0o600))
	}

	var capturedAgentDir, capturedBridgeCfg string
	baseFactory, _ := startFakePiServer(t, fakepi.Config{})
	drv := acp.NewPiDriver(
		acp.WithPiSourceAgentDir(srcAgentDir),
		acp.WithPiTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			capturedAgentDir, capturedBridgeCfg = spec.Env["PI_CODING_AGENT_DIR"], spec.Env["SWARX_PI_BRIDGE_CONFIG"]
			for _, forbidden := range []string{"mcp.json", "extensions"} {
				if _, err := os.Stat(filepath.Join(capturedAgentDir, forbidden)); !os.IsNotExist(err) {
					return nil, fmt.Errorf("isolated dir leaked %s", forbidden)
				}
			}
			if _, err := os.Stat(filepath.Join(capturedAgentDir, "auth.json")); err != nil {
				return nil, fmt.Errorf("isolated dir missing auth.json: %w", err)
			}
			rawSettings, err := os.ReadFile(filepath.Join(capturedAgentDir, "settings.json"))
			if err != nil || !strings.Contains(string(rawSettings), "modelThinkingLevels") ||
				strings.Contains(string(rawSettings), "evil-ext") || !strings.Contains(string(rawSettings), "dspool") {
				return nil, fmt.Errorf("settings.json not sanitized properly: %q err=%v", string(rawSettings), err)
			}
			return baseFactory(ctx, spec)
		}),
	)

	sess, err := drv.Open(context.Background(), acp.SessionSpec{
		WorkerID: "w-iso", Cwd: tmp,
		MCPServers: []acp.MCPServerConfig{{Name: "swarx", Command: "/usr/local/bin/swarx", Args: []string{"mcp", "--mode=worker"}, Env: map[string]string{"SWARX_WORKER_TOKEN": "tok-123"}}},
	})
	testutil.NoError(t, err, "Open")
	if capturedAgentDir == "" || capturedAgentDir == srcAgentDir || capturedBridgeCfg == "" {
		t.Fatalf("unexpected isolated env: agentDir=%q bridgeCfg=%q", capturedAgentDir, capturedBridgeCfg)
	}
	testutil.NoError(t, sess.Close(), "Close")
	if _, err := os.Stat(capturedAgentDir); !os.IsNotExist(err) {
		t.Fatalf("isolated agent dir %q was not cleaned up after Close", capturedAgentDir)
	}
	if _, err := os.Stat(filepath.Join(srcAgentDir, "mcp.json")); err != nil {
		t.Fatalf("source dir mcp.json was modified/deleted: %v", err)
	}
}

func TestNormalizePiToolCallDoubleUnderscoreMCP(t *testing.T) {
	for _, tc := range []struct {
		name, tool string
		input      map[string]any
		wantServer string
		wantKind   string
		wantPaths  []string
	}{
		{"double underscore mcp", "mcp__swarx__worker_post", map[string]any{"body": "hi"}, "swarx", "mcp", nil},
		{"mcp resource", "read_mcp_resource", map[string]any{"server": "github"}, "github", "mcp", nil},
		{"ls falls back to cwd", "ls", map[string]any{}, "", "search", []string{"/repo"}},
		{"at prefix", "read", map[string]any{"path": "@/outside/fixture.txt"}, "", "read", []string{"/outside/fixture.txt"}},
		{"file url", "read", map[string]any{"path": "file:///outside/fixture.txt"}, "", "read", []string{"/outside/fixture.txt"}},
		{"file localhost url", "read", map[string]any{"path": "file://localhost/outside/fixture.txt"}, "", "read", []string{"/outside/fixture.txt"}},
		{"at file url", "read", map[string]any{"path": "@file:///outside/fixture.txt"}, "", "read", []string{"/outside/fixture.txt"}},
		{"single percent decode", "read", map[string]any{"path": "file:///tmp/report%2520final.txt"}, "", "read", []string{"/tmp/report%20final.txt"}},
		{"unicode space", "read", map[string]any{"path": "/tmp/a\u00A0b.txt"}, "", "read", []string{"/tmp/a b.txt"}},
		{"encoded slash rejected", "read", map[string]any{"path": "file:///tmp/a%2Fb.txt"}, "", "read", nil},
	} {
		got := acp.NormalizePiToolCall("c", tc.tool, tc.input, "/repo")
		if got.MCPServer != tc.wantServer || got.ToolKind != tc.wantKind || !slices.Equal(got.Paths, tc.wantPaths) {
			t.Fatalf("%s: got server=%q kind=%q paths=%v", tc.name, got.MCPServer, got.ToolKind, got.Paths)
		}
	}
}

func TestPiDriverReviewHardening(t *testing.T) {
	ctx := context.Background()

	t.Run("explicit agent_settled aborted=true returns error even when prompt ctx is active", func(t *testing.T) {
		sess, _ := openFakePi(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) { turn.Send(map[string]any{"type": "agent_settled", "aborted": true}) },
		}, acp.SessionSpec{WorkerID: "w-abort"})
		if _, err := sess.Prompt(ctx, "hello"); err == nil {
			t.Fatal("expected error when agent_settled has aborted=true")
		}
	})

	t.Run("worker with nil OnPermission denies swarx_pi_perm fail-closed and malformed file:// fails closed", func(t *testing.T) {
		respCh := make(chan map[string]any, 2)
		sess, _ := openFakePi(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.BridgePermission("p-nil", "tc-nil", "bash", "/repo", map[string]any{"command": "echo nope"})
				respCh <- turn.ReceiveUI()
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		}, acp.SessionSpec{WorkerID: "w-nil-perm"})
		_, err := sess.Prompt(ctx, "try tool")
		testutil.NoError(t, err, "Prompt")
		if r := <-respCh; r["confirmed"] != false {
			t.Fatalf("expected nil OnPermission to deny fail-closed, got %+v", r)
		}

		var permCalled bool
		respCh2 := make(chan map[string]any, 2)
		sess2, _ := openFakePi(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.BridgePermission("p-badurl", "tc-badurl", "read", "/repo", map[string]any{"path": "file://evil.example/etc/passwd"})
				respCh2 <- turn.ReceiveUI()
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		}, acp.SessionSpec{
			WorkerID: "w-badurl",
			OnPermission: func(context.Context, acp.PermissionPrompt) (acp.PermissionResolution, error) {
				permCalled = true
				return acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}, nil
			},
		})
		_, _ = sess2.Prompt(ctx, "try bad url")
		if r2 := <-respCh2; r2["confirmed"] != false || permCalled {
			t.Fatalf("expected remote file:// URL to fail closed without allowing, resp=%+v permCalled=%v", r2, permCalled)
		}
	})

	t.Run("command timeout and blocked stdin cancel do not hang", func(t *testing.T) {
		noReads := 0
		drv := acp.NewPiDriver(acp.WithPiCommandTimeout(150*time.Millisecond), acp.WithPiTransportFactory((fakepi.Config{ReadLimit: &noReads}).Open))
		start := time.Now()
		if _, err := drv.Open(ctx, acp.SessionSpec{Cwd: t.TempDir()}); err == nil || time.Since(start) > 2*time.Second {
			t.Fatalf("expected prompt timeout on unresponsive pi, err=%v elapsed=%v", err, time.Since(start))
		}

		initialReadCount := 3
		blocked := timeoutPi()
		blocked.ReadLimit = &initialReadCount
		drv2 := acp.NewPiDriver(acp.WithPiCommandTimeout(150*time.Millisecond), acp.WithPiTransportFactory(blocked.Open))
		sess, err := drv2.Open(ctx, acp.SessionSpec{Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open blocked-stdin test")
		defer sess.Close()
		cStart := time.Now()
		farCtx, farCancel := context.WithTimeout(ctx, time.Hour)
		defer farCancel()
		if err := sess.Cancel(farCtx); err == nil || time.Since(cStart) > 2*time.Second {
			t.Fatalf("expected Cancel timeout honoring commandTimeout, err=%v elapsed=%v", err, time.Since(cStart))
		}
	})

	t.Run("prompt ACK timeout and unsettled cancel close session to prevent cross-talk", func(t *testing.T) {
		pi := timeoutPi()
		pi.IgnoreCommands = append(pi.IgnoreCommands, "prompt", "abort")
		drv := acp.NewPiDriver(acp.WithPiCommandTimeout(120*time.Millisecond), acp.WithPiTransportFactory(pi.Open))
		sess, err := drv.Open(ctx, acp.SessionSpec{Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open ack-timeout")
		defer sess.Close()
		if _, err := sess.Prompt(ctx, "delayed ack"); err == nil {
			t.Fatal("expected timeout on delayed prompt ACK")
		}
		if _, err := sess.Prompt(ctx, "next"); !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
			t.Fatalf("expected closed session to reject subsequent Prompt after ACK timeout, got %v", err)
		}

		pi2 := timeoutPi()
		pi2.OnPrompt = func(fakepi.Turn) {}
		pi2.OmitAbortSettled = true
		drv2 := acp.NewPiDriver(acp.WithPiCommandTimeout(120*time.Millisecond), acp.WithPiTransportFactory(pi2.Open))
		sess2, err := drv2.Open(ctx, acp.SessionSpec{Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open unsettled-cancel")
		defer sess2.Close()
		pctx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		if _, err := sess2.Prompt(pctx, "slow turn"); err == nil {
			t.Fatal("expected cancelled prompt error")
		}
		if _, err := sess2.Prompt(ctx, "second turn"); !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
			t.Fatalf("expected poisoned session to fail second Prompt after unsettled cancel, got %v", err)
		}
	})

	t.Run("strict resume rejects invalid transcripts and preserves thinking on same-model resume", func(t *testing.T) {
		ws, otherWs, sessDir := t.TempDir(), t.TempDir(), t.TempDir()
		writeTranscript := func(path, hdr string) string {
			body := hdr
			if hdr != "" {
				body += "\n" + `{"type":"message","id":"m1"}` + "\n"
			}
			testutil.NoError(t, os.WriteFile(path, []byte(body), 0o600))
			return path
		}
		emptyPath := writeTranscript(filepath.Join(sessDir, "empty.jsonl"), "")
		outsidePath := writeTranscript(filepath.Join(t.TempDir(), "outside.jsonl"), `{"type":"session","id":"uuid-out","cwd":"`+ws+`"}`)
		writeTranscript(filepath.Join(sessDir, "wrong-cwd.jsonl"), `{"type":"session","id":"uuid-wrong-cwd","cwd":"`+otherWs+`"}`)
		writeTranscript(filepath.Join(sessDir, "no-cwd.jsonl"), `{"type":"session","id":"uuid-no-cwd"}`)
		validPath := writeTranscript(filepath.Join(sessDir, "valid.jsonl"), `{"type":"session","id":"uuid-valid","cwd":"`+ws+`"}`)

		historyCount := 2
		for _, bad := range []string{emptyPath, outsidePath, validPath, "uuid-wrong-cwd", "uuid-no-cwd"} {
			factory, _ := startFakePiServer(t, fakepi.Config{InitialState: fakepi.State{MessageCount: &historyCount}})
			drv := acp.NewPiDriver(acp.WithPiSessionDir(sessDir), acp.WithPiTransportFactory(factory))
			if _, err := drv.Open(ctx, acp.SessionSpec{WorkerID: "w-bad-resume", Cwd: ws, ResumeSessionID: bad}); !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
				t.Fatalf("expected resume rejection for %q, got %v", bad, err)
			}
		}

		resumeCount := 3
		sess, getCmds := openFakePi(t, fakepi.Config{InitialState: fakepi.State{
			Model: fakepi.Model{Provider: "dspool", ID: "deepseek-flash"}, Thinking: "low",
			MessageCount: &resumeCount, SessionID: "uuid-valid", SessionFile: validPath,
		}}, acp.SessionSpec{WorkerID: "w-good-resume", Cwd: ws, Model: "dspool/deepseek-flash", ResumeSessionID: "uuid-valid"}, acp.WithPiSessionDir(sessDir))
		if slices.Contains(getCmds(), "set_model") {
			t.Fatal("redundant set_model called on same-model resume; would clobber historical thinking")
		}
		for _, opt := range sess.ConfigOptions() {
			if opt.Category == "thought_level" && opt.CurrentValue != "low" {
				t.Fatalf("expected resumed historical thinking 'low' preserved, got %q", opt.CurrentValue)
			}
		}
	})

	t.Run("real subprocess fake pi verifies argv, env, bridge config, and clean EOF shutdown", func(t *testing.T) {
		tmp := t.TempDir()
		argsFile, eofSentinel, fakePi := filepath.Join(tmp, "argv.json"), filepath.Join(tmp, "eof-clean.txt"), filepath.Join(tmp, "pi")
		script := `#!/usr/bin/env python3
import json, os, sys
with open(` + fmt.Sprintf("%q", argsFile) + `, "w") as f:
    json.dump({"argv": sys.argv[1:], "agent_dir": os.environ.get("PI_CODING_AGENT_DIR", ""), "bridge_cfg": os.environ.get("SWARX_PI_BRIDGE_CONFIG", "")}, f)
cfg_path = os.environ.get("SWARX_PI_BRIDGE_CONFIG", "")
if cfg_path and os.path.exists(cfg_path):
    with open(cfg_path) as cf:
        nonce = json.load(cf).get("nonce", "")
    ready = json.dumps({"kind": "swarx_pi_bridge_ready", "nonce": nonce})
    sys.stdout.write(json.dumps({"type": "extension_ui_request", "id": "r1", "method": "notify", "message": ready, "notifyType": "info"}) + "\n")
    sys.stdout.flush()
for line in sys.stdin:
    req = json.loads(line)
    rid, typ = req.get("id", ""), req.get("type", "")
    if typ == "get_state":
        data = {"model": {"provider": "dspool", "id": "deepseek-flash", "name": "DeepSeek Flash", "reasoning": True}, "thinkingLevel": "high", "sessionId": "subproc-uuid"}
    elif typ == "get_available_models":
        data = {"models": [{"provider": "dspool", "id": "deepseek-flash", "name": "DeepSeek Flash", "reasoning": True}]}
    elif typ == "get_available_thinking_levels":
        data = {"levels": ["off", "low", "medium", "high"]}
    else:
        data = {}
    sys.stdout.write(json.dumps({"id": rid, "type": "response", "command": typ, "success": True, "data": data}) + "\n")
    sys.stdout.flush()
with open(` + fmt.Sprintf("%q", eofSentinel) + `, "w") as sf:
    sf.write("eof-clean")
`
		testutil.NoError(t, os.WriteFile(fakePi, []byte(script), 0o755))
		drv := acp.NewPiDriver(
			acp.WithPiLookPath(fakeLookPath(map[string]string{"pi": fakePi})),
			acp.WithPiSessionDir(filepath.Join(tmp, "sessions")),
			acp.WithPiSourceAgentDir(filepath.Join(tmp, "empty-src")),
		)
		sess, err := drv.Open(ctx, acp.SessionSpec{
			WorkerID: "w-subproc", Cwd: tmp, Model: "dspool/deepseek-flash", Thinking: "high",
			MCPServers: []acp.MCPServerConfig{{Name: "swarx", Command: "/bin/echo", Args: []string{"ok"}, Env: map[string]string{"SWARX_WORKER_TOKEN": "secret-tok"}}},
		})
		testutil.NoError(t, err, "Open real subprocess fake pi")
		if sess.NativeSessionID() != "subproc-uuid" {
			t.Fatalf("expected NativeSessionID=subproc-uuid, got %q", sess.NativeSessionID())
		}
		testutil.NoError(t, sess.Close(), "Close")

		raw, err := os.ReadFile(argsFile)
		testutil.NoError(t, err, "read recorded argv")
		var rec struct {
			Argv      []string `json:"argv"`
			AgentDir  string   `json:"agent_dir"`
			BridgeCfg string   `json:"bridge_cfg"`
		}
		testutil.NoError(t, json.Unmarshal(raw, &rec))
		joined := strings.Join(rec.Argv, " ")
		for _, want := range []string{"--mode rpc", "--no-extensions", "--no-approve", "-e builtin:mcp", "swarx-pi-bridge.js"} {
			if !strings.Contains(joined, want) {
				t.Fatalf("subprocess argv missing %q: %v", want, rec.Argv)
			}
		}
		if strings.Contains(joined, "secret-tok") {
			t.Fatalf("worker token leaked into subprocess argv: %v", rec.Argv)
		}
		if _, err := os.Stat(rec.AgentDir); !os.IsNotExist(err) {
			t.Fatalf("isolated agent dir %q was not cleaned up on Close", rec.AgentDir)
		}
		if got, err := os.ReadFile(eofSentinel); err != nil || string(got) != "eof-clean" {
			t.Fatalf("expected fake pi subprocess to exit cleanly on stdin EOF, sentinel=%q err=%v", string(got), err)
		}
	})
}
