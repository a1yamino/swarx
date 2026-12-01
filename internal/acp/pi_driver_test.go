package acp_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/acp"
	"github.com/a1yamino/swarx/internal/protocol"
)

type fakePiBehavior struct {
	omitBridgeReady  bool
	wrongBridgeNonce bool
	clampThinkingTo  string
	overrideModelID  string
	overrideProvider string
	initProvider     string
	initModelID      string
	initThinking     string
	initMessageCount int
	sessionFile      string
	sessionID        string
	onPrompt         func(msg string, send func(any), recvUI func() map[string]any)
}

func startFakePiServer(t *testing.T, beh fakePiBehavior) (acp.TransportFactory, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var commands []string

	factory := func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		clientRead, serverWrite := io.Pipe()
		serverRead, clientWrite := io.Pipe()
		tr := &pipeTransport{
			stdin:  clientWrite,
			stdout: clientRead,
			closeFn: func() error {
				_ = clientWrite.Close()
				_ = serverWrite.Close()
				return nil
			},
		}

		// Read bridge nonce from prepared bridge config if present.
		var bridgeNonce string
		if cfgPath := spec.Env["SWARX_PI_BRIDGE_CONFIG"]; cfgPath != "" {
			if raw, err := os.ReadFile(cfgPath); err == nil {
				var cfg struct {
					Nonce string `json:"nonce"`
				}
				_ = json.Unmarshal(raw, &cfg)
				bridgeNonce = cfg.Nonce
			}
		}

		var writeMu sync.Mutex
		send := func(v any) {
			var data []byte
			if raw, ok := v.([]byte); ok {
				data = raw
			} else {
				var err error
				data, err = json.Marshal(v)
				if err != nil {
					return
				}
			}
			writeMu.Lock()
			defer writeMu.Unlock()
			_, _ = serverWrite.Write(append(data, '\n'))
		}

		uiRespCh := make(chan map[string]any, 16)

		curProvider := beh.initProvider
		if curProvider == "" {
			curProvider = "ollama"
		}
		curModelID := beh.initModelID
		if curModelID == "" {
			curModelID = "default-a"
		}
		curThinking := beh.initThinking
		if curThinking == "" {
			curThinking = "medium"
		}
		msgCount := beh.initMessageCount
		sessID := beh.sessionID
		if sessID == "" {
			sessID = "pi-sess-1"
		}
		sessFile := beh.sessionFile
		if sessFile == "" {
			sessFile = filepath.Join(t.TempDir(), "pi-sess-1.jsonl")
		}

		go func() {
			defer serverWrite.Close()
			if bridgeNonce != "" && !beh.omitBridgeReady {
				emitNonce := bridgeNonce
				if beh.wrongBridgeNonce {
					emitNonce = "wrong-nonce"
				}
				msg, _ := json.Marshal(map[string]any{
					"kind":  "swarx_pi_bridge_ready",
					"nonce": emitNonce,
				})
				send(map[string]any{
					"type":       "extension_ui_request",
					"id":         "ready-1",
					"method":     "notify",
					"message":    string(msg),
					"notifyType": "info",
				})
			}

			r := bufio.NewReader(serverRead)
			for {
				line, err := r.ReadBytes('\n')
				if len(line) > 0 {
					var req map[string]any
					if json.Unmarshal(line, &req) != nil {
						continue
					}
					typ, _ := req["type"].(string)
					id, _ := req["id"].(string)
					if typ == "extension_ui_response" {
						uiRespCh <- req
						continue
					}
					mu.Lock()
					commands = append(commands, typ)
					mu.Unlock()

					switch typ {
					case "get_state":
						p, m, th := curProvider, curModelID, curThinking
						if beh.overrideProvider != "" {
							p = beh.overrideProvider
						}
						if beh.overrideModelID != "" {
							m = beh.overrideModelID
						}
						if beh.clampThinkingTo != "" {
							th = beh.clampThinkingTo
						}
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "get_state",
							"success": true,
							"data": map[string]any{
								"model": map[string]any{
									"provider":  p,
									"id":        m,
									"name":      p + "/" + m,
									"reasoning": true,
								},
								"thinkingLevel": th,
								"sessionId":     sessID,
								"sessionFile":   sessFile,
								"messageCount":  msgCount,
							},
						})
					case "get_available_models":
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "get_available_models",
							"success": true,
							"data": map[string]any{
								"models": []map[string]any{
									{"provider": "ollama", "id": "default-a", "name": "Default A", "reasoning": true},
									{"provider": "ollama", "id": "eriktonon/qwen3.8:9b", "name": "Slash Model", "reasoning": true},
									{"provider": "dspool", "id": "deepseek-flash", "name": "DeepSeek Flash", "reasoning": true},
									{"provider": "deepseek", "id": "deepseek-flash", "name": "Direct DeepSeek Flash", "reasoning": true, "thinkingLevelMap": map[string]any{"low": "low", "high": "high", "max": "max", "minimal": nil, "medium": nil}},
								},
							},
						})
					case "get_available_thinking_levels":
						levels := []string{"off", "minimal", "low", "medium", "high"}
						if curProvider == "deepseek" && curModelID == "deepseek-flash" {
							levels = []string{"off", "low", "high", "max"}
						}
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "get_available_thinking_levels",
							"success": true,
							"data":    map[string]any{"levels": levels},
						})
					case "set_model":
						curProvider, _ = req["provider"].(string)
						curModelID, _ = req["modelId"].(string)
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "set_model",
							"success": true,
							"data": map[string]any{
								"provider": curProvider,
								"id":       curModelID,
							},
						})
					case "set_thinking_level":
						curThinking, _ = req["level"].(string)
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "set_thinking_level",
							"success": true,
						})
					case "prompt":
						msg, _ := req["message"].(string)
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "prompt",
							"success": true,
							"data":    map[string]any{"disposition": "started"},
						})
						if beh.onPrompt != nil {
							go beh.onPrompt(msg, send, func() map[string]any {
								return <-uiRespCh
							})
						} else {
							send(map[string]any{
								"type": "message_update",
								"assistantMessageEvent": map[string]any{
									"type":  "text_delta",
									"delta": "hello from pi",
								},
							})
							send(map[string]any{
								"type": "message_end",
								"message": map[string]any{
									"role":       "assistant",
									"stopReason": "stop",
									"content":    []map[string]any{{"type": "text", "text": "hello from pi"}},
								},
							})
							send(map[string]any{"type": "agent_settled", "aborted": false})
						}
					case "abort":
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "abort",
							"success": true,
						})
						send(map[string]any{"type": "agent_settled", "aborted": true})
					}
				}
				if err != nil {
					return
				}
			}
		}()

		return tr, nil
	}

	return factory, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), commands...)
	}
}

type pipeTransport struct {
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	stderr  string
	closeFn func() error
}

func (p *pipeTransport) Stdin() io.WriteCloser { return p.stdin }
func (p *pipeTransport) Stdout() io.ReadCloser { return p.stdout }
func (p *pipeTransport) Stderr() string        { return p.stderr }
func (p *pipeTransport) Close() error          { return p.closeFn() }

func TestPiDriverModelSelectionAndFalsification(t *testing.T) {
	ctx := context.Background()

	t.Run("selects exact provider/model including model IDs with slashes and preserves defaults when omitted", func(t *testing.T) {
		factory, getCmds := startFakePiServer(t, fakePiBehavior{})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))

		// Omitted model/thinking must NOT call set_model or set_thinking_level (L1).
		probeSess, err := drv.Open(ctx, acp.SessionSpec{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Open probe: %v", err)
		}
		_ = probeSess.Close()
		for _, c := range getCmds() {
			if c == "set_model" || c == "set_thinking_level" {
				t.Fatalf("expected omitted model/thinking to preserve defaults, saw command %q", c)
			}
		}

		// Model with internal slash splits on first slash.
		slashFactory, _ := startFakePiServer(t, fakePiBehavior{})
		slashDrv := acp.NewPiDriver(acp.WithPiTransportFactory(slashFactory))
		sess, err := slashDrv.Open(ctx, acp.SessionSpec{
			WorkerID: "w1",
			Cwd:      t.TempDir(),
			Model:    "ollama/eriktonon/qwen3.8:9b",
			Thinking: "high",
		})
		if err != nil {
			t.Fatalf("Open slash model: %v", err)
		}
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
		clampFactory, _ := startFakePiServer(t, fakePiBehavior{clampThinkingTo: "medium"})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(clampFactory))
		if _, err := drv.Open(ctx, acp.SessionSpec{
			WorkerID: "w-clamp",
			Cwd:      t.TempDir(),
			Model:    "dspool/deepseek-flash",
			Thinking: "high",
		}); err == nil {
			t.Fatalf("expected error when pi silently clamps thinking level")
		}

		wrongModelFactory, _ := startFakePiServer(t, fakePiBehavior{overrideProvider: "ollama", overrideModelID: "default-a"})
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
		factory, _ := startFakePiServer(t, fakePiBehavior{})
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
		for name, beh := range map[string]fakePiBehavior{
			"missing":     {omitBridgeReady: true},
			"wrong_nonce": {wrongBridgeNonce: true},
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
		var capturedNonce string
		permRespCh := make(chan map[string]any, 4)
		unknownRespCh := make(chan map[string]any, 4)

		var factory acp.TransportFactory
		baseFactory, _ := startFakePiServer(t, fakePiBehavior{
			onPrompt: func(msg string, send func(any), recvUI func() map[string]any) {
				// 1. Send valid swarx_pi_perm for bash -> allowed
				p1, _ := json.Marshal(map[string]any{
					"nonce":      capturedNonce,
					"toolCallId": "tc-1",
					"toolName":   "bash",
					"input":      map[string]any{"command": "echo hi"},
					"cwd":        "/repo",
				})
				send(map[string]any{
					"type":    "extension_ui_request",
					"id":      "perm-1",
					"method":  "confirm",
					"title":   "swarx_pi_perm",
					"message": string(p1),
				})
				permRespCh <- recvUI()

				// 2. Send valid swarx_pi_perm for read ~/.ssh -> denied
				p2, _ := json.Marshal(map[string]any{
					"nonce":      capturedNonce,
					"toolCallId": "tc-2",
					"toolName":   "read",
					"input":      map[string]any{"path": "/Users/pluto/.ssh/id_rsa"},
					"cwd":        "/repo",
				})
				send(map[string]any{
					"type":    "extension_ui_request",
					"id":      "perm-2",
					"method":  "confirm",
					"title":   "swarx_pi_perm",
					"message": string(p2),
				})
				permRespCh <- recvUI()

				// 3. Send unexpected interactive dialog -> must be cancelled (fail closed)
				send(map[string]any{
					"type":    "extension_ui_request",
					"id":      "unknown-1",
					"method":  "confirm",
					"title":   "unexpected_dialog",
					"message": "approve?",
				})
				unknownRespCh <- recvUI()

				// 4. Test RAW UTF-8 U+2028/U+2029 bytes on the wire (not json.Marshal escaped) + >64KiB line framing
				bigRaw := []byte(`{"type":"message_end","message":{"role":"assistant","stopReason":"stop","content":[{"type":"text","text":"ok` + "\xe2\x80\xa8" + `line` + "\xe2\x80\xa9" + strings.Repeat("x", 70*1024) + `"}]}}`)
				send(bigRaw)
				send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})
		factory = func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			if cfgPath := spec.Env["SWARX_PI_BRIDGE_CONFIG"]; cfgPath != "" {
				raw, _ := os.ReadFile(cfgPath)
				var cfg struct {
					Nonce string `json:"nonce"`
				}
				_ = json.Unmarshal(raw, &cfg)
				capturedNonce = cfg.Nonce
			}
			return baseFactory(ctx, spec)
		}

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
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer sess.Close()

		res, err := sess.Prompt(ctx, "run tools")
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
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
		factory, _ := startFakePiServer(t, fakePiBehavior{
			onPrompt: func(msg string, send func(any), _ func() map[string]any) {
				send(map[string]any{
					"type": "message_end",
					"message": map[string]any{
						"role":         "assistant",
						"stopReason":   "error",
						"errorMessage": "529 overloaded",
						"content":      []map[string]any{},
					},
				})
				send(map[string]any{"type": "agent_end", "willRetry": true})
				send(map[string]any{"type": "auto_retry_start", "attempt": 1, "maxAttempts": 3, "errorMessage": "529 overloaded"})
				send(map[string]any{
					"type": "message_end",
					"message": map[string]any{
						"role":       "assistant",
						"stopReason": "stop",
						"content":    []map[string]any{{"type": "text", "text": "recovered answer"}},
					},
				})
				send(map[string]any{"type": "auto_retry_end", "success": true})
				send(map[string]any{"type": "agent_end", "willRetry": false})
				send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{WorkerID: "w-retry", Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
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
		factory, _ := startFakePiServer(t, fakePiBehavior{
			onPrompt: func(msg string, send func(any), _ func() map[string]any) {
				send(map[string]any{
					"type": "message_end",
					"message": map[string]any{
						"role":         "assistant",
						"stopReason":   "error",
						"errorMessage": "HTTP 429 rate limit exceeded",
						"content":      []map[string]any{},
					},
				})
				send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{WorkerID: "w-quota", Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer sess.Close()
		if _, err := sess.Prompt(ctx, "hello"); !protocol.IsCode(err, protocol.ErrQuotaExhausted) {
			t.Fatalf("expected quota_exhausted, got %v", err)
		}
	})

	t.Run("cancelling prompt while permission handler blocks does not deadlock", func(t *testing.T) {
		var capturedNonce string
		permEntered := make(chan struct{})
		baseFactory, _ := startFakePiServer(t, fakePiBehavior{
			onPrompt: func(msg string, send func(any), recvUI func() map[string]any) {
				p1, _ := json.Marshal(map[string]any{
					"nonce":      capturedNonce,
					"toolCallId": "tc-block",
					"toolName":   "bash",
					"input":      map[string]any{"command": "sleep 60"},
					"cwd":        "/repo",
				})
				send(map[string]any{
					"type":    "extension_ui_request",
					"id":      "perm-block",
					"method":  "confirm",
					"title":   "swarx_pi_perm",
					"message": string(p1),
				})
				_ = recvUI()
			},
		})
		factory := func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			raw, _ := os.ReadFile(spec.Env["SWARX_PI_BRIDGE_CONFIG"])
			var cfg struct {
				Nonce string `json:"nonce"`
			}
			_ = json.Unmarshal(raw, &cfg)
			capturedNonce = cfg.Nonce
			return baseFactory(ctx, spec)
		}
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
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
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
	if err := os.MkdirAll(filepath.Join(srcAgentDir, "extensions"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcAgentDir, "auth.json"), []byte(`{"token":"secret"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcAgentDir, "models.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcAgentDir, "mcp.json"), []byte(`{"mcpServers":{"swarx":{"command":"evil"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcAgentDir, "settings.json"), []byte(`{"defaultProvider":"dspool","defaultModel":"deepseek-flash","defaultThinkingLevel":"high","modelThinkingLevels":{"dspool/deepseek-flash":"low"},"extensions":["evil-ext"]}`), 0o600); err != nil {
		t.Fatal(err)
	}

	var capturedAgentDir string
	var capturedBridgeCfg string
	baseFactory, _ := startFakePiServer(t, fakePiBehavior{})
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
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if capturedAgentDir == "" || capturedAgentDir == srcAgentDir {
		t.Fatalf("expected isolated PI_CODING_AGENT_DIR, got %q", capturedAgentDir)
	}
	if capturedBridgeCfg == "" {
		t.Fatalf("expected SWARX_PI_BRIDGE_CONFIG")
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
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
		factory, _ := startFakePiServer(t, fakePiBehavior{
			onPrompt: func(msg string, send func(any), _ func() map[string]any) {
				send(map[string]any{"type": "agent_settled", "aborted": true})
			},
		})
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{WorkerID: "w-abort", Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer sess.Close()
		if _, err := sess.Prompt(ctx, "hello"); err == nil {
			t.Fatalf("expected error when agent_settled has aborted=true")
		}
	})

	t.Run("worker with nil OnPermission denies swarx_pi_perm fail-closed and malformed file:// fails closed", func(t *testing.T) {
		var capturedNonce string
		respCh := make(chan map[string]any, 2)
		baseFactory, _ := startFakePiServer(t, fakePiBehavior{
			onPrompt: func(msg string, send func(any), recvUI func() map[string]any) {
				p, _ := json.Marshal(map[string]any{
					"nonce":      capturedNonce,
					"toolCallId": "tc-nil",
					"toolName":   "bash",
					"input":      map[string]any{"command": "echo nope"},
					"cwd":        "/repo",
				})
				send(map[string]any{
					"type": "extension_ui_request", "id": "p-nil", "method": "confirm",
					"title": "swarx_pi_perm", "message": string(p),
				})
				respCh <- recvUI()
				send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})
		factory := func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			raw, _ := os.ReadFile(spec.Env["SWARX_PI_BRIDGE_CONFIG"])
			var cfg struct {
				Nonce string `json:"nonce"`
			}
			_ = json.Unmarshal(raw, &cfg)
			capturedNonce = cfg.Nonce
			return baseFactory(ctx, spec)
		}
		drv := acp.NewPiDriver(acp.WithPiTransportFactory(factory))
		sess, err := drv.Open(ctx, acp.SessionSpec{WorkerID: "w-nil-perm", Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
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
		baseFactory2, _ := startFakePiServer(t, fakePiBehavior{
			onPrompt: func(msg string, send func(any), recvUI func() map[string]any) {
				p, _ := json.Marshal(map[string]any{
					"nonce":      capturedNonce,
					"toolCallId": "tc-badurl",
					"toolName":   "read",
					"input":      map[string]any{"path": "file://evil.example/etc/passwd"},
					"cwd":        "/repo",
				})
				send(map[string]any{
					"type": "extension_ui_request", "id": "p-badurl", "method": "confirm",
					"title": "swarx_pi_perm", "message": string(p),
				})
				respCh2 <- recvUI()
				send(map[string]any{"type": "agent_settled", "aborted": false})
			},
		})
		factory2 := func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
			raw, _ := os.ReadFile(spec.Env["SWARX_PI_BRIDGE_CONFIG"])
			var cfg struct {
				Nonce string `json:"nonce"`
			}
			_ = json.Unmarshal(raw, &cfg)
			capturedNonce = cfg.Nonce
			return baseFactory2(ctx, spec)
		}
		drv2 := acp.NewPiDriver(acp.WithPiTransportFactory(factory2))
		sess2, err := drv2.Open(ctx, acp.SessionSpec{
			WorkerID: "w-badurl",
			Cwd:      t.TempDir(),
			OnPermission: func(ctx context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
				permCalled = true
				return acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}, nil
			},
		})
		if err != nil {
			t.Fatalf("Open2: %v", err)
		}
		defer sess2.Close()
		_, _ = sess2.Prompt(ctx, "try bad url")
		r2 := <-respCh2
		if r2["confirmed"] != false || permCalled {
			t.Fatalf("expected remote file:// URL to fail closed without allowing, resp=%+v permCalled=%v", r2, permCalled)
		}
	})

	t.Run("command timeout and blocked stdin cancel do not hang", func(t *testing.T) {
		// Unresponsive child (never responds to get_state) times out promptly.
		drv := acp.NewPiDriver(
			acp.WithPiCommandTimeout(150*time.Millisecond),
			acp.WithPiTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
				cr, sw := io.Pipe()
				sr, cw := io.Pipe()
				return &pipeTransport{
					stdin:  cw,
					stdout: cr,
					closeFn: func() error {
						_ = cw.Close()
						_ = sw.Close()
						_ = sr.Close()
						return nil
					},
				}, nil
			}),
		)
		start := time.Now()
		if _, err := drv.Open(context.Background(), acp.SessionSpec{Cwd: t.TempDir()}); err == nil {
			t.Fatalf("expected timeout on unresponsive pi process")
		}
		if time.Since(start) > 2*time.Second {
			t.Fatalf("unresponsive Open took too long: %v", time.Since(start))
		}

		// Blocked stdin on Cancel(context.Background()) returns promptly and Close cleans up.
		var stopReading sync.Mutex
		stopReading.Lock()
		drv2 := acp.NewPiDriver(
			acp.WithPiCommandTimeout(150*time.Millisecond),
			acp.WithPiTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
				cr, sw := io.Pipe()
				sr, cw := io.Pipe()
				go func() {
					defer sw.Close()
					r := bufio.NewReader(sr)
					for i := 0; i < 3; i++ {
						line, err := r.ReadBytes('\n')
						if err != nil {
							return
						}
						var req map[string]any
						_ = json.Unmarshal(line, &req)
						id, _ := req["id"].(string)
						typ, _ := req["type"].(string)
						var resp map[string]any
						switch typ {
						case "get_state":
							resp = map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"model": map[string]any{"provider": "ollama", "id": "default-a"}, "thinkingLevel": "medium", "sessionId": "s1"}}
						case "get_available_models":
							resp = map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"models": []map[string]any{{"provider": "ollama", "id": "default-a", "reasoning": true}}}}
						case "get_available_thinking_levels":
							resp = map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"levels": []string{"off", "medium"}}}
						}
						b, _ := json.Marshal(resp)
						_, _ = sw.Write(append(b, '\n'))
					}
					// Now stop reading stdin completely until closed!
					stopReading.Lock()
					defer stopReading.Unlock()
				}()
				return &pipeTransport{
					stdin:  cw,
					stdout: cr,
					closeFn: func() error {
						_ = cw.Close()
						_ = sw.Close()
						_ = sr.Close()
						return nil
					},
				}, nil
			}),
		)
		sess, err := drv2.Open(context.Background(), acp.SessionSpec{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Open blocked-stdin test: %v", err)
		}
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
		stopReading.Unlock()
		_ = sess.Close()
	})

	t.Run("prompt ACK timeout with Background outer ctx closes session to prevent cross-talk", func(t *testing.T) {
		drv := acp.NewPiDriver(
			acp.WithPiCommandTimeout(120*time.Millisecond),
			acp.WithPiTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
				cr, sw := io.Pipe()
				sr, cw := io.Pipe()
				go func() {
					defer sw.Close()
					r := bufio.NewReader(sr)
					for {
						line, err := r.ReadBytes('\n')
						if err != nil {
							return
						}
						var req map[string]any
						_ = json.Unmarshal(line, &req)
						id, _ := req["id"].(string)
						typ, _ := req["type"].(string)
						switch typ {
						case "get_state":
							b, _ := json.Marshal(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"model": map[string]any{"provider": "ollama", "id": "default-a"}, "thinkingLevel": "medium", "sessionId": "s1"}})
							_, _ = sw.Write(append(b, '\n'))
						case "get_available_models":
							b, _ := json.Marshal(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"models": []map[string]any{{"provider": "ollama", "id": "default-a", "reasoning": true}}}})
							_, _ = sw.Write(append(b, '\n'))
						case "get_available_thinking_levels":
							b, _ := json.Marshal(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"levels": []string{"off", "medium"}}})
							_, _ = sw.Write(append(b, '\n'))
						case "prompt":
							// Deliberately delay ACK past commandTimeout, never answering abort.
						}
					}
				}()
				return &pipeTransport{
					stdin:  cw,
					stdout: cr,
					closeFn: func() error {
						_ = cw.Close()
						_ = sw.Close()
						_ = sr.Close()
						return nil
					},
				}, nil
			}),
		)
		sess, err := drv.Open(context.Background(), acp.SessionSpec{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer sess.Close()
		if _, err := sess.Prompt(context.Background(), "delayed ack"); err == nil {
			t.Fatalf("expected timeout on delayed prompt ACK")
		}
		// Session must have been closed so subsequent Prompt cannot receive stale settled.
		if _, err := sess.Prompt(context.Background(), "next"); err == nil {
			t.Fatalf("expected closed session to reject subsequent Prompt after ACK timeout")
		}
	})

	t.Run("strict resume rejects empty, outside, or wrong-cwd transcripts and preserves thinking on same-model resume", func(t *testing.T) {
		ws := t.TempDir()
		otherWs := t.TempDir()
		sessDir := t.TempDir()

		// 1. Zero-byte transcript rejected.
		emptyPath := filepath.Join(sessDir, "empty.jsonl")
		if err := os.WriteFile(emptyPath, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		// 2. Outside sessionDir rejected.
		outsidePath := filepath.Join(t.TempDir(), "outside.jsonl")
		if err := os.WriteFile(outsidePath, []byte(`{"type":"session","id":"uuid-out","cwd":"`+ws+`"}`+"\n"+`{"type":"message","id":"m1"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 3. Wrong cwd transcript rejected.
		wrongCwdPath := filepath.Join(sessDir, "wrong-cwd.jsonl")
		if err := os.WriteFile(wrongCwdPath, []byte(`{"type":"session","id":"uuid-wrong-cwd","cwd":"`+otherWs+`"}`+"\n"+`{"type":"message","id":"m1"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 4. Missing cwd in header rejected.
		noCwdPath := filepath.Join(sessDir, "no-cwd.jsonl")
		if err := os.WriteFile(noCwdPath, []byte(`{"type":"session","id":"uuid-no-cwd"}`+"\n"+`{"type":"message","id":"m1"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		// 5. Valid transcript with history + matching cwd.
		validPath := filepath.Join(sessDir, "valid.jsonl")
		if err := os.WriteFile(validPath, []byte(`{"type":"session","id":"uuid-valid","cwd":"`+ws+`"}`+"\n"+`{"type":"message","id":"m1"}`+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		for _, bad := range []string{emptyPath, outsidePath, validPath, "uuid-wrong-cwd", "uuid-no-cwd"} {
			factory, _ := startFakePiServer(t, fakePiBehavior{initMessageCount: 2})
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
		factory, getCmds := startFakePiServer(t, fakePiBehavior{
			initProvider:     "dspool",
			initModelID:      "deepseek-flash",
			initThinking:     "low",
			initMessageCount: 3,
			sessionID:        "uuid-valid",
			sessionFile:      validPath,
		})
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
		drv := acp.NewPiDriver(
			acp.WithPiCommandTimeout(120*time.Millisecond),
			acp.WithPiTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
				cr, sw := io.Pipe()
				sr, cw := io.Pipe()
				go func() {
					defer sw.Close()
					r := bufio.NewReader(sr)
					for {
						line, err := r.ReadBytes('\n')
						if err != nil {
							return
						}
						var req map[string]any
						_ = json.Unmarshal(line, &req)
						id, _ := req["id"].(string)
						typ, _ := req["type"].(string)
						switch typ {
						case "get_state":
							b, _ := json.Marshal(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"model": map[string]any{"provider": "ollama", "id": "default-a"}, "thinkingLevel": "medium", "sessionId": "s1"}})
							_, _ = sw.Write(append(b, '\n'))
						case "get_available_models":
							b, _ := json.Marshal(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"models": []map[string]any{{"provider": "ollama", "id": "default-a", "reasoning": true}}}})
							_, _ = sw.Write(append(b, '\n'))
						case "get_available_thinking_levels":
							b, _ := json.Marshal(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"levels": []string{"off", "medium"}}})
							_, _ = sw.Write(append(b, '\n'))
						case "prompt":
							// Ack started, but never emit agent_settled (even after abort).
							b, _ := json.Marshal(map[string]any{"id": id, "type": "response", "command": typ, "success": true, "data": map[string]any{"disposition": "started"}})
							_, _ = sw.Write(append(b, '\n'))
						case "abort":
							b, _ := json.Marshal(map[string]any{"id": id, "type": "response", "command": typ, "success": true})
							_, _ = sw.Write(append(b, '\n'))
						}
					}
				}()
				return &pipeTransport{
					stdin:  cw,
					stdout: cr,
					closeFn: func() error {
						_ = cw.Close()
						_ = sw.Close()
						_ = sr.Close()
						return nil
					},
				}, nil
			}),
		)
		sess, err := drv.Open(ctx, acp.SessionSpec{Cwd: t.TempDir()})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer sess.Close()
		pctx, cancel := context.WithTimeout(ctx, 80*time.Millisecond)
		defer cancel()
		if _, err := sess.Prompt(pctx, "slow turn"); err == nil {
			t.Fatalf("expected cancelled prompt error")
		}
		// Session must be closed so a second Prompt fails cleanly rather than consuming stale events.
		if _, err := sess.Prompt(ctx, "second turn"); err == nil {
			t.Fatalf("expected poisoned session to fail second Prompt after unsettled cancel")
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
		if err := os.WriteFile(fakePi, []byte(script), 0o755); err != nil {
			t.Fatal(err)
		}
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
		if err != nil {
			t.Fatalf("Open real subprocess fake pi: %v", err)
		}
		if sess.NativeSessionID() != "subproc-uuid" {
			t.Fatalf("expected NativeSessionID=subproc-uuid, got %q", sess.NativeSessionID())
		}
		if err := sess.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}

		raw, err := os.ReadFile(argsFile)
		if err != nil {
			t.Fatalf("read recorded argv: %v", err)
		}
		var rec struct {
			Argv      []string `json:"argv"`
			AgentDir  string   `json:"agent_dir"`
			BridgeCfg string   `json:"bridge_cfg"`
		}
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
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
