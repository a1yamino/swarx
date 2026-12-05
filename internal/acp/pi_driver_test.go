package acp_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/acp"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
	"github.com/a1yamino/swarx/tests/fakepi"
)

func startFakePiServer(t *testing.T, config fakepi.Config) (acp.TransportFactory, func() []string) {
	t.Helper()
	state := &config.InitialState
	if state.Model.Provider == "" {
		state.Model.Provider = "ollama"
	}
	if state.Model.ID == "" {
		state.Model.ID = "default-a"
	}
	state.Model.Name, state.Model.Reasoning = state.Model.Provider+"/"+state.Model.ID, true
	if state.Thinking == "" {
		state.Thinking = "medium"
	}
	if state.SessionID == "" {
		state.SessionID = "pi-sess-1"
	}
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
		defer mu.Unlock()
		commands = append(commands, command)
	}
	return func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			connection := config
			if connection.InitialState.SessionFile == "" {
				connection.InitialState.SessionFile = filepath.Join(t.TempDir(), "pi-sess-1.jsonl")
			}
			return connection.Open(ctx, spec)
		}, func() []string {
			mu.Lock()
			defer mu.Unlock()
			return append([]string(nil), commands...)
		}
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
	ctx := context.Background()

	t.Run("selects exact provider/model including model IDs with slashes and preserves defaults when omitted", func(t *testing.T) {
		factory, getCmds := startFakePiServer(t, fakepi.Config{})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))

		// Omitted model/thinking must NOT call set_model or set_thinking_level (L1).
		probeSess, err := drv.Open(ctx, acp.SessionSpec{Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open probe")
		_ = probeSess.Close()
		for _, c := range getCmds() {
			if c == "set_model" || c == "set_thinking_level" {
				t.Fatalf("expected omitted model/thinking to preserve defaults, saw command %q", c)
			}
		}

		// Model with internal slash splits on first slash.
		slashFactory, _ := startFakePiServer(t, fakepi.Config{})
		slashDrv := acp.NewPiDriver(acp.WithPiTransportFactory(slashFactory))
		sess, err := slashDrv.Open(ctx, acp.SessionSpec{
			WorkerID: "w1",
			Cwd:      t.TempDir(),
			Model:    "ollama/eriktonon/qwen3.8:9b",
			Thinking: "high",
		})
		testutil.NoError(t, err, "Open slash model")
		defer sess.Close()
		var gotModel, gotThinking string
		for _, opt := range sess.ConfigOptions() {
			if opt.Category == "model" {
				gotModel = opt.CurrentValue
			}
			if opt.Category == "thought_level" {
				gotThinking = opt.CurrentValue
			}
		}
		if gotModel != "ollama/eriktonon/qwen3.8:9b" || gotThinking != "high" {
			t.Fatalf("unexpected model/thinking: model=%q thinking=%q", gotModel, gotThinking)
		}
	})

	t.Run("fails when pi silently clamps thinking or reports wrong model", func(t *testing.T) {
		clampFactory, _ := startFakePiServer(t, fakepi.Config{ClampThinkingTo: "medium"})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(clampFactory))
		if _, err := drv.Open(ctx, acp.SessionSpec{
			WorkerID: "w-clamp",
			Cwd:      t.TempDir(),
			Model:    "dspool/deepseek-flash",
			Thinking: "high",
		}); err == nil {
			t.Fatalf("expected error when pi silently clamps thinking level")
		}

		wrongModelFactory, _ := startFakePiServer(t, fakepi.Config{OverrideProvider: "ollama", OverrideModelID: "default-a"})
		drv2 := acp.NewPiDriver(acp.WithPiTransportFactory(wrongModelFactory))
		if _, err := drv2.Open(ctx, acp.SessionSpec{
			WorkerID: "w-wrong",
			Cwd:      t.TempDir(),
			Model:    "dspool/deepseek-flash",
		}); err == nil {
			t.Fatalf("expected error when pi reports wrong model after set_model")
		}
	})

	t.Run("rejects thinking level unsupported by chosen model", func(t *testing.T) {
		factory, _ := startFakePiServer(t, fakepi.Config{})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		if _, err := drv.Open(ctx, acp.SessionSpec{
			WorkerID: "w-bad-think",
			Cwd:      t.TempDir(),
			Model:    "dspool/deepseek-flash",
			Thinking: "xhigh",
		}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("expected invalid_argument for unsupported thinking level, got %v", err)
		}
	})
}

func TestPiDriverBridgeHandshakeAndPermissionGate(t *testing.T) {
	ctx := context.Background()

	t.Run("fails closed when bridge ready handshake is missing or wrong nonce", func(t *testing.T) {
		for name, beh := range map[string]fakepi.Config{
			"missing":     {OmitBridgeReady: true},
			"wrong_nonce": {WrongBridgeNonce: true},
		} {
			t.Run(name, func(t *testing.T) {
				factory, _ := startFakePiServer(t, beh)
				drv := acp.NewPiDriver(
					acp.WithPiTransportFactory(factory),
					acp.WithPiBridgeReadyTimeout(150*time.Millisecond),
				)
				_, err := drv.Open(ctx, acp.SessionSpec{
					WorkerID: "w-fail",
					Cwd:      t.TempDir(),
					OnPermission: func(ctx context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
						return acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}, nil
					},
				})
				if !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
					t.Fatalf("expected driver_unavailable when bridge handshake %s, got %v", name, err)
				}
			})
		}
	})

	t.Run("routes swarx_pi_perm to OnPermission and fails closed on unknown dialogs or denial", func(t *testing.T) {
		permRespCh := make(chan map[string]any, 4)
		unknownRespCh := make(chan map[string]any, 4)

		factory, _ := startFakePiServer(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				// 1. Send valid swarx_pi_perm for bash -> allowed
				turn.BridgePermission("perm-1", "tc-1", "bash", "/repo", map[string]any{"command": "echo hi"})
				permRespCh <- turn.ReceiveUI()

				// 2. Send valid swarx_pi_perm for read ~/.ssh -> denied
				turn.BridgePermission("perm-2", "tc-2", "read", "/repo", map[string]any{"path": "/Users/pluto/.ssh/id_rsa"})
				permRespCh <- turn.ReceiveUI()

				// 3. Send unexpected interactive dialog -> must be cancelled (fail closed)
				turn.Send(map[string]any{
					"type":    "extension_ui_request",
					"id":      "unknown-1",
					"method":  "confirm",
					"title":   "unexpected_dialog",
					"message": "approve?",
				})
				unknownRespCh <- turn.ReceiveUI()

				// 4. Test RAW UTF-8 U+2028/U+2029 bytes on the wire (not json.Marshal escaped) + >64KiB line framing
				bigRaw := []byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok` + "\xe2\x80\xa8" + `line` + "\xe2\x80\xa9" + strings.Repeat("x", 70*1024) + `"}]}}`)
				turn.Send(bigRaw)
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})

		var seen []acp.NormalizedToolCall
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{
			WorkerID: "w-perm",
			Cwd:      t.TempDir(),
			OnPermission: func(ctx context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
				seen = append(seen, req.Normalized)
				if req.Normalized.ToolName == "bash" {
					return acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}, nil
				}
				return acp.PermissionResolution{Outcome: acp.PermissionRejectOnce}, nil
			},
		})
		testutil.NoError(t, err, "Open")
		defer sess.Close()

		res, err := sess.Prompt(ctx, "run tools")
		testutil.NoError(t, err, "Prompt")
		if len(res.Text) < 70*1024 || !strings.Contains(res.Text, "\u2028") || !strings.Contains(res.Text, "\u2029") {
			t.Fatalf("expected >64KiB text preserving U+2028/U+2029, got len=%d", len(res.Text))
		}
		r1 := <-permRespCh
		r2 := <-permRespCh
		r3 := <-unknownRespCh
		if r1["confirmed"] != true {
			t.Fatalf("expected bash permission confirmed=true, got %+v", r1)
		}
		if r2["confirmed"] != false {
			t.Fatalf("expected denied read confirmed=false, got %+v", r2)
		}
		if r3["cancelled"] != true {
			t.Fatalf("expected unknown dialog cancelled=true, got %+v", r3)
		}
		if len(seen) != 2 || seen[0].Command != "echo hi" || seen[1].Paths[0] != "/Users/pluto/.ssh/id_rsa" {
			t.Fatalf("unexpected normalized tool calls: %+v", seen)
		}
	})
}

func TestPiDriverPromptRetryAbortAndQuotaClassification(t *testing.T) {
	ctx := context.Background()

	t.Run("waits past agent_end retry until agent_settled", func(t *testing.T) {
		factory, _ := startFakePiServer(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.Send(map[string]any{
					"type": "message_end",
					"message": map[string]any{
						"role":         "assistant",
						"stopReason":   "error",
						"errorMessage": "529 overloaded",
						"content":      []map[string]any{},
					},
				})
				turn.Send(map[string]any{"type": "agent_end", "willRetry": true})
				turn.Send(map[string]any{"type": "auto_retry_start", "attempt": 1, "maxAttempts": 3, "errorMessage": "529 overloaded"})
				turn.Send(map[string]any{
					"type": "message_end",
					"message": map[string]any{
						"role":       "assistant",
						"stopReason": "stop",
						"content":    []map[string]any{{"type": "text", "text": "recovered answer"}},
					},
				})
				turn.Send(map[string]any{"type": "auto_retry_end", "success": true})
				turn.Send(map[string]any{"type": "agent_end", "willRetry": false})
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{WorkerID: "w-retry", Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open")
		defer sess.Close()
		res, err := sess.Prompt(ctx, "hello")
		if err != nil {
			t.Fatalf("expected retry recovery to succeed, got %v", err)
		}
		if res.Text != "recovered answer" {
			t.Fatalf("expected recovered answer, got %q", res.Text)
		}
	})

	t.Run("classifies quota error and rejects aborted settled", func(t *testing.T) {
		factory, _ := startFakePiServer(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.Send(map[string]any{
					"type": "message_end",
					"message": map[string]any{
						"role":         "assistant",
						"stopReason":   "error",
						"errorMessage": "HTTP 429 rate limit exceeded",
						"content":      []map[string]any{},
					},
				})
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{WorkerID: "w-quota", Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open")
		defer sess.Close()
		if _, err := sess.Prompt(ctx, "hello"); !protocol.IsCode(err, protocol.ErrQuotaExhausted) {
			t.Fatalf("expected quota_exhausted, got %v", err)
		}
	})

	t.Run("cancelling prompt while permission handler blocks does not deadlock", func(t *testing.T) {
		permEntered := make(chan struct{})
		factory, _ := startFakePiServer(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.BridgePermission("perm-block", "tc-block", "bash", "/repo", map[string]any{"command": "sleep 60"})
				_ = turn.ReceiveUI()
			},
		})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{
			WorkerID: "w-cancel",
			Cwd:      t.TempDir(),
			OnPermission: func(pctx context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
				close(permEntered)
				<-pctx.Done()
				return acp.PermissionResolution{Outcome: acp.PermissionCancelled}, pctx.Err()
			},
		})
		testutil.NoError(t, err, "Open")
		defer sess.Close()

		pctx, cancel := context.WithCancel(ctx)
		errCh := make(chan error, 1)
		go func() {
			_, perr := sess.Prompt(pctx, "blocked")
			errCh <- perr
		}()
		<-permEntered
		cancel()
		select {
		case perr := <-errCh:
			if perr == nil {
				t.Fatalf("expected error on cancelled prompt")
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("Prompt deadlocked when cancelled during pending permission")
		}
	})
}

func TestPiDriverIsolatedAgentDirAndSubprocessLifecycle(t *testing.T) {
	tmp := t.TempDir()
	srcAgentDir := filepath.Join(tmp, "user-pi-agent")
	testutil.NoError(t, os.MkdirAll(filepath.Join(srcAgentDir, "extensions"), 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(srcAgentDir, "auth.json"), []byte(`{"token":"secret"}`), 0o600))
	testutil.NoError(t, os.WriteFile(filepath.Join(srcAgentDir, "models.json"), []byte(`{}`), 0o600))
	testutil.NoError(t, os.WriteFile(filepath.Join(srcAgentDir, "mcp.json"), []byte(`{"mcpServers":{"swarx":{"command":"evil"}}}`), 0o600))
	testutil.NoError(t, os.WriteFile(filepath.Join(srcAgentDir, "settings.json"), []byte(`{"defaultProvider":"dspool","defaultModel":"deepseek-flash","defaultThinkingLevel":"high","modelThinkingLevels":{"dspool/deepseek-flash":"low"},"extensions":["evil-ext"]}`), 0o600))

	var capturedAgentDir string
	var capturedBridgeCfg string
	baseFactory, _ := startFakePiServer(t, fakepi.Config{})
	drv := acp.NewPiDriver(
		acp.WithPiSourceAgentDir(srcAgentDir),
		acp.WithPiTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			capturedAgentDir = spec.Env["PI_CODING_AGENT_DIR"]
			capturedBridgeCfg = spec.Env["SWARX_PI_BRIDGE_CONFIG"]
			// Verify isolated dir excludes mcp.json and extensions/, keeps auth/models and sanitized settings.json.
			if _, err := os.Stat(filepath.Join(capturedAgentDir, "mcp.json")); !os.IsNotExist(err) {
				return nil, fmt.Errorf("isolated dir leaked mcp.json")
			}
			if _, err := os.Stat(filepath.Join(capturedAgentDir, "extensions")); !os.IsNotExist(err) {
				return nil, fmt.Errorf("isolated dir leaked extensions/")
			}
			if _, err := os.Stat(filepath.Join(capturedAgentDir, "auth.json")); err != nil {
				return nil, fmt.Errorf("isolated dir missing auth.json: %w", err)
			}
			rawSettings, err := os.ReadFile(filepath.Join(capturedAgentDir, "settings.json"))
			if err != nil {
				return nil, fmt.Errorf("isolated dir missing settings.json: %w", err)
			}
			if !strings.Contains(string(rawSettings), "modelThinkingLevels") || strings.Contains(string(rawSettings), "evil-ext") || !strings.Contains(string(rawSettings), "dspool") {
				return nil, fmt.Errorf("settings.json not sanitized properly: %s", string(rawSettings))
			}
			return baseFactory(ctx, spec)
		}),
	)

	sess, err := drv.Open(context.Background(), acp.SessionSpec{
		WorkerID: "w-iso",
		Cwd:      tmp,
		MCPServers: []acp.MCPServerConfig{
			{Name: "swarx", Command: "/usr/local/bin/swarx", Args: []string{"mcp", "--mode=worker"}, Env: map[string]string{"SWARX_WORKER_TOKEN": "tok-123"}},
		},
	})
	testutil.NoError(t, err, "Open")
	if capturedAgentDir == "" || capturedAgentDir == srcAgentDir {
		t.Fatalf("expected isolated PI_CODING_AGENT_DIR, got %q", capturedAgentDir)
	}
	if capturedBridgeCfg == "" {
		t.Fatalf("expected SWARX_PI_BRIDGE_CONFIG")
	}
	testutil.NoError(t, sess.Close(), "Close")
	if _, err := os.Stat(capturedAgentDir); !os.IsNotExist(err) {
		t.Fatalf("expected isolated agent dir %q to be cleaned up after Close", capturedAgentDir)
	}
	// Source dir untouched.
	if _, err := os.Stat(filepath.Join(srcAgentDir, "mcp.json")); err != nil {
		t.Fatalf("source dir mcp.json was modified/deleted: %v", err)
	}
}

func TestNormalizePiToolCallDoubleUnderscoreMCP(t *testing.T) {
	tc := acp.NormalizePiToolCall("call-1", "mcp__swarx__worker_post", map[string]any{"body": "hi"}, "/repo")
	if tc.MCPServer != "swarx" || tc.ToolKind != "mcp" {
		t.Fatalf("expected MCPServer=swarx ToolKind=mcp, got %+v", tc)
	}
	res := acp.NormalizePiToolCall("call-2", "read_mcp_resource", map[string]any{"server": "github"}, "/repo")
	if res.MCPServer != "github" || res.ToolKind != "mcp" {
		t.Fatalf("expected MCPServer=github for read_mcp_resource, got %+v", res)
	}
	ls := acp.NormalizePiToolCall("call-3", "ls", map[string]any{}, "/repo")
	if len(ls.Paths) != 1 || ls.Paths[0] != "/repo" {
		t.Fatalf("expected ls without path to fall back to cwd /repo, got %+v", ls)
	}
	// Pi path parity: @ prefix, Unicode spaces (without trimming), and single-decoded file:// URLs.
	for _, raw := range []string{
		"@/outside/fixture.txt",
		"file:///outside/fixture.txt",
		"file://localhost/outside/fixture.txt",
		"@file:///outside/fixture.txt",
	} {
		got := acp.NormalizePiToolCall("call-p", "read", map[string]any{"path": raw}, "/repo")
		if len(got.Paths) != 1 || got.Paths[0] != "/outside/fixture.txt" {
			t.Fatalf("NormalizePiToolCall(%q) -> %+v, want /outside/fixture.txt", raw, got.Paths)
		}
	}
	// file:// must decode percent-escapes exactly once (matching Node fileURLToPath).
	gotOnce := acp.NormalizePiToolCall("call-once", "read", map[string]any{"path": "file:///tmp/report%2520final.txt"}, "/repo")
	if len(gotOnce.Paths) != 1 || gotOnce.Paths[0] != "/tmp/report%20final.txt" {
		t.Fatalf("expected single-decoded /tmp/report%%20final.txt, got %+v", gotOnce.Paths)
	}
	// Unicode space inside filename normalized to ASCII space without stripping leading/trailing spaces.
	gotUni := acp.NormalizePiToolCall("call-uni", "read", map[string]any{"path": "/tmp/a\u00A0b.txt"}, "/repo")
	if len(gotUni.Paths) != 1 || gotUni.Paths[0] != "/tmp/a b.txt" {
		t.Fatalf("expected /tmp/a b.txt, got %+v", gotUni.Paths)
	}
	// Encoded path separator %2f in file:// URL must fail closed (omitted / rejected).
	gotEncSlash := acp.NormalizePiToolCall("call-slash", "read", map[string]any{"path": "file:///tmp/a%2Fb.txt"}, "/repo")
	if len(gotEncSlash.Paths) != 0 {
		t.Fatalf("expected encoded slash %%2F file:// URL to be rejected, got %+v", gotEncSlash.Paths)
	}
}

func TestPiDriverReviewHardening(t *testing.T) {
	ctx := context.Background()

	t.Run("explicit agent_settled aborted=true returns error even when prompt ctx is active", func(t *testing.T) {
		factory, _ := startFakePiServer(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.Send(map[string]any{"type": "agent_settled", "aborted": true})
			},
		})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{WorkerID: "w-abort", Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open")
		defer sess.Close()
		if _, err := sess.Prompt(ctx, "hello"); err == nil {
			t.Fatalf("expected error when agent_settled has aborted=true")
		}
	})

	t.Run("worker with nil OnPermission denies swarx_pi_perm fail-closed and malformed file:// fails closed", func(t *testing.T) {
		respCh := make(chan map[string]any, 2)
		factory, _ := startFakePiServer(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.BridgePermission("p-nil", "tc-nil", "bash", "/repo", map[string]any{"command": "echo nope"})
				respCh <- turn.ReceiveUI()
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{WorkerID: "w-nil-perm", Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open")
		defer sess.Close()
		if _, err := sess.Prompt(ctx, "try tool"); err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		r := <-respCh
		if r["confirmed"] != false {
			t.Fatalf("expected nil OnPermission to deny fail-closed, got %+v", r)
		}

		// Malformed/remote file:// URL must also fail closed without invoking OnPermission.
		var permCalled bool
		respCh2 := make(chan map[string]any, 2)
		factory2, _ := startFakePiServer(t, fakepi.Config{
			OnPrompt: func(turn fakepi.Turn) {
				turn.BridgePermission("p-badurl", "tc-badurl", "read", "/repo", map[string]any{"path": "file://evil.example/etc/passwd"})
				respCh2 <- turn.ReceiveUI()
				turn.Send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})
		drv2 := acp.NewPiDriver(acp.WithPiTransportFactory(factory2))
		sess2, err := drv2.Open(ctx, acp.SessionSpec{
			WorkerID: "w-badurl",
			Cwd:      t.TempDir(),
			OnPermission: func(ctx context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
				permCalled = true
				return acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}, nil
			},
		})
		testutil.NoError(t, err, "Open2")
		defer sess2.Close()
		_, _ = sess2.Prompt(ctx, "try bad url")
		r2 := <-respCh2
		if r2["confirmed"] != false || permCalled {
			t.Fatalf("expected remote file:// URL to fail closed without allowing, resp=%+v permCalled=%v", r2, permCalled)
		}
	})

	t.Run("command timeout and blocked stdin cancel do not hang", func(t *testing.T) {
		// Unresponsive child (never responds to get_state) times out promptly.
		noReads := 0
		unresponsive := fakepi.Config{ReadLimit: &noReads}
		drv := acp.NewPiDriver(
			acp.WithPiCommandTimeout(150*time.Millisecond),
			acp.WithPiTransportFactory(unresponsive.Open),
		)
		start := time.Now()
		if _, err := drv.Open(context.Background(), acp.SessionSpec{Cwd: t.TempDir()}); err == nil {
			t.Fatalf("expected timeout on unresponsive pi process")
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("unresponsive Open took too long: %v", time.Since(start))
		}

		// Blocked stdin on Cancel(context.Background()) returns promptly and Close cleans up.
		initialReadCount := 3
		blocked := timeoutPi()
		blocked.ReadLimit = &initialReadCount
		drv2 := acp.NewPiDriver(
			acp.WithPiCommandTimeout(150*time.Millisecond),
			acp.WithPiTransportFactory(blocked.Open),
		)
		sess, err := drv2.Open(context.Background(), acp.SessionSpec{Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open blocked-stdin test")
		defer sess.Close()
		cStart := time.Now()
		// Even with a far-future parent deadline, Cancel must honor the shorter commandTimeout.
		farCtx, farCancel := context.WithTimeout(context.Background(), time.Hour)
		defer farCancel()
		if err := sess.Cancel(farCtx); err == nil {
			t.Fatalf("expected Cancel to return timeout error when child stops reading stdin")
		}
		if time.Since(cStart) > 2*time.Second {
			t.Fatalf("Cancel hung on far-future parent deadline: %v", time.Since(cStart))
		}
	})

	t.Run("prompt ACK timeout with Background outer ctx closes session to prevent cross-talk", func(t *testing.T) {
		pi := timeoutPi()
		// Read subsequent requests but withhold the prompt and abort ACKs.
		pi.IgnoreCommands = append(pi.IgnoreCommands, "prompt", "abort")
		drv := acp.NewPiDriver(
			acp.WithPiCommandTimeout(120*time.Millisecond),
			acp.WithPiTransportFactory(pi.Open),
		)
		sess, err := drv.Open(context.Background(), acp.SessionSpec{Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open")
		defer sess.Close()
		if _, err := sess.Prompt(context.Background(), "delayed ack"); err == nil {
			t.Fatalf("expected timeout on delayed prompt ACK")
		}
		// Session must have been closed so subsequent Prompt cannot receive stale settled.
		if _, err := sess.Prompt(context.Background(), "next"); !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
			t.Fatalf("expected closed session to reject subsequent Prompt after ACK timeout, got %v", err)
		}
	})

	t.Run("strict resume rejects empty, outside, or wrong-cwd transcripts and preserves thinking on same-model resume", func(t *testing.T) {
		ws := t.TempDir()
		otherWs := t.TempDir()
		sessDir := t.TempDir()

		// 1. Zero-byte transcript rejected.
		emptyPath := filepath.Join(sessDir, "empty.jsonl")
		testutil.NoError(t, os.WriteFile(emptyPath, nil, 0o600))
		// 2. Outside sessionDir rejected.
		outsidePath := filepath.Join(t.TempDir(), "outside.jsonl")
		testutil.NoError(t, os.WriteFile(outsidePath, []byte(`{"type":"session","id":"uuid-out","cwd":"`+ws+`"}`+"\n"+`{"type":"message","id":"m1"}`+"\n"), 0o600))
		// 3. Wrong cwd transcript rejected.
		wrongCwdPath := filepath.Join(sessDir, "wrong-cwd.jsonl")
		testutil.NoError(t, os.WriteFile(wrongCwdPath, []byte(`{"type":"session","id":"uuid-wrong-cwd","cwd":"`+otherWs+`"}`+"\n"+`{"type":"message","id":"m1"}`+"\n"), 0o600))
		// 4. Missing cwd in header rejected.
		noCwdPath := filepath.Join(sessDir, "no-cwd.jsonl")
		testutil.NoError(t, os.WriteFile(noCwdPath, []byte(`{"type":"session","id":"uuid-no-cwd"}`+"\n"+`{"type":"message","id":"m1"}`+"\n"), 0o600))
		// 5. Valid transcript with history + matching cwd.
		validPath := filepath.Join(sessDir, "valid.jsonl")
		testutil.NoError(t, os.WriteFile(validPath, []byte(`{"type":"session","id":"uuid-valid","cwd":"`+ws+`"}`+"\n"+`{"type":"message","id":"m1"}`+"\n"), 0o600))

		historyCount := 2
		for _, bad := range []string{emptyPath, outsidePath, validPath, "uuid-wrong-cwd", "uuid-no-cwd"} {
			factory, _ := startFakePiServer(t, fakepi.Config{InitialState: fakepi.State{MessageCount: &historyCount}})
			drv := acp.NewPiDriver(acp.WithPiSessionDir(sessDir), acp.WithPiTransportFactory(factory))
			if _, err := drv.Open(ctx, acp.SessionSpec{
				WorkerID:        "w-bad-resume",
				Cwd:             ws,
				ResumeSessionID: bad,
			}); !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
				t.Fatalf("expected resume rejection for %q, got %v", bad, err)
			}
		}

		// Valid resume where session is already on dspool/deepseek-flash with historical thinking "low"
		// must NOT call set_model (which would reset thinking).
		resumeCount := 3
		factory, getCmds := startFakePiServer(t, fakepi.Config{InitialState: fakepi.State{
			Model: fakepi.Model{Provider: "dspool", ID: "deepseek-flash"}, Thinking: "low",
			MessageCount: &resumeCount, SessionID: "uuid-valid", SessionFile: validPath,
		}})
		drv := acp.NewPiDriver(acp.WithPiSessionDir(sessDir), acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{
			WorkerID:        "w-good-resume",
			Cwd:             ws,
			Model:           "dspool/deepseek-flash",
			ResumeSessionID: "uuid-valid",
		})
		if err != nil {
			t.Fatalf("expected valid resume to succeed, got %v", err)
		}
		defer sess.Close()
		for _, c := range getCmds() {
			if c == "set_model" {
				t.Fatalf("redundant set_model called on same-model resume; would clobber historical thinking")
			}
		}
		for _, opt := range sess.ConfigOptions() {
			if opt.Category == "thought_level" && opt.CurrentValue != "low" {
				t.Fatalf("expected resumed historical thinking 'low' preserved, got %q", opt.CurrentValue)
			}
		}
	})

	t.Run("cancelled prompt that fails to settle closes session to prevent cross-talk", func(t *testing.T) {
		pi := timeoutPi()
		// ACK both commands without ever settling the turn.
		pi.OnPrompt = func(fakepi.Turn) {}
		pi.OmitAbortSettled = true
		drv := acp.NewPiDriver(
			acp.WithPiCommandTimeout(120*time.Millisecond),
			acp.WithPiTransportFactory(pi.Open),
		)
		sess, err := drv.Open(ctx, acp.SessionSpec{Cwd: t.TempDir()})
		testutil.NoError(t, err, "Open")
		defer sess.Close()
		pctx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		if _, err := sess.Prompt(pctx, "slow turn"); err == nil {
			t.Fatalf("expected cancelled prompt error")
		}
		// Session must be closed so a second Prompt fails cleanly rather than consuming stale events.
		if _, err := sess.Prompt(ctx, "second turn"); !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
			t.Fatalf("expected poisoned session to fail second Prompt after unsettled cancel, got %v", err)
		}
	})

	t.Run("real subprocess fake pi verifies argv, env, bridge config, and clean EOF shutdown", func(t *testing.T) {
		tmp := t.TempDir()
		argsFile := filepath.Join(tmp, "argv.json")
		eofSentinel := filepath.Join(tmp, "eof-clean.txt")
		fakePi := filepath.Join(tmp, "pi")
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
    rid = req.get("id", "")
    typ = req.get("type", "")
    if typ == "get_state":
        resp = {"id": rid, "type": "response", "command": typ, "success": True, "data": {"model": {"provider": "dspool", "id": "deepseek-flash", "name": "DeepSeek Flash", "reasoning": True}, "thinkingLevel": "high", "sessionId": "subproc-uuid"}}
    elif typ == "get_available_models":
        resp = {"id": rid, "type": "response", "command": typ, "success": True, "data": {"models": [{"provider": "dspool", "id": "deepseek-flash", "name": "DeepSeek Flash", "reasoning": True}]}}
    elif typ == "get_available_thinking_levels":
        resp = {"id": rid, "type": "response", "command": typ, "success": True, "data": {"levels": ["off", "low", "medium", "high"]}}
    else:
        resp = {"id": rid, "type": "response", "command": typ, "success": True, "data": {}}
    sys.stdout.write(json.dumps(resp) + "\n")
    sys.stdout.flush()
with open(` + fmt.Sprintf("%q", eofSentinel) + `, "w") as sf:
    sf.write("eof-clean")
`
		testutil.NoError(t, os.WriteFile(fakePi, []byte(script), 0o755))
		drv := acp.NewPiDriver(
			acp.WithPiLookPath(func(file string) (string, error) {
				if file == "pi" {
					return fakePi, nil
				}
				return "", os.ErrNotExist
			}),
			acp.WithPiSessionDir(filepath.Join(tmp, "sessions")),
			acp.WithPiSourceAgentDir(filepath.Join(tmp, "empty-src")),
		)
		sess, err := drv.Open(ctx, acp.SessionSpec{
			WorkerID: "w-subproc",
			Cwd:      tmp,
			Model:    "dspool/deepseek-flash",
			Thinking: "high",
			MCPServers: []acp.MCPServerConfig{
				{Name: "swarx", Command: "/bin/echo", Args: []string{"ok"}, Env: map[string]string{"SWARX_WORKER_TOKEN": "secret-tok"}},
			},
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
