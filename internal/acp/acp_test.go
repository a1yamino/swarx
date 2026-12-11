package acp_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

func fakeLookPath(bins map[string]string) acp.LookPathFunc {
	return func(file string) (string, error) {
		if path, ok := bins[file]; ok {
			return path, nil
		}
		return "", exec.ErrNotFound
	}
}

func newFakeDriver(adapter acp.Adapter, cfg fakeacp.Config) (*acp.ACPDriver, *fakeacp.Server) {
	srv := fakeacp.NewServer(cfg)
	drv := acp.NewACPDriver(adapter, acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
		return fakeacp.NewPipeTransport(srv), nil
	}))
	return drv, srv
}

func TestAdaptersCommandResolution(t *testing.T) {
	cases := []struct {
		name        string
		adapter     acp.Adapter
		bins        map[string]string
		wantBin     string
		wantArgs    []string
		wantThought string
		wantFall    bool
		wantErrCode protocol.ErrorCode
	}{
		{
			name:        "antigravity resolves agy acp --stdio",
			adapter:     acp.NewAntigravityAdapter(acp.AntigravityOptions{Sandbox: "workspace-write", ProcessPerSession: true}),
			bins:        map[string]string{"agy": "/opt/homebrew/bin/agy"},
			wantBin:     "/opt/homebrew/bin/agy",
			wantArgs:    []string{"acp", "--stdio", "--sandbox", "workspace-write", "--process-per-session"},
			wantThought: "thought_level",
		},
		{
			name:        "codex prefers codex-acp on PATH",
			adapter:     acp.NewCodexAdapter(acp.CodexOptions{}),
			bins:        map[string]string{"codex-acp": "/opt/homebrew/bin/codex-acp"},
			wantBin:     "/opt/homebrew/bin/codex-acp",
			wantThought: "reasoning_effort",
		},
		{
			name:        "codex falls back to npx when codex-acp is missing",
			adapter:     acp.NewCodexAdapter(acp.CodexOptions{}),
			bins:        map[string]string{"npx": "/usr/local/bin/npx"},
			wantBin:     "/usr/local/bin/npx",
			wantArgs:    []string{"-y", "--package=@agentclientprotocol/codex-acp", "--", "codex-acp"},
			wantThought: "reasoning_effort",
			wantFall:    true,
		},
		{
			name:        "codex errors cleanly when neither codex-acp nor npx is installed",
			adapter:     acp.NewCodexAdapter(acp.CodexOptions{}),
			wantErrCode: protocol.ErrDriverUnavailable,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cmd, err := tc.adapter.ResolveCommand(fakeLookPath(tc.bins))
			if tc.wantErrCode != "" {
				if !protocol.IsCode(err, tc.wantErrCode) {
					t.Fatalf("expected %s, got %v", tc.wantErrCode, err)
				}
				return
			}
			testutil.NoError(t, err, "ResolveCommand")
			if cmd.Binary != tc.wantBin || cmd.ViaFallback != tc.wantFall || !slices.Equal(cmd.Args, tc.wantArgs) {
				t.Fatalf("unexpected command: %+v (want bin=%q fall=%v args=%v)", cmd, tc.wantBin, tc.wantFall, tc.wantArgs)
			}
			if tc.adapter.ThoughtConfigID() != tc.wantThought {
				t.Fatalf("ThoughtConfigID=%q, want %q", tc.adapter.ThoughtConfigID(), tc.wantThought)
			}
		})
	}

	t.Run("default registry includes built-in antigravity, codex, and native pi RPC", func(t *testing.T) {
		reg := acp.NewDefaultRegistry()
		for _, alias := range []string{"agy", "antigravity", "codex", "codex-acp"} {
			if _, err := reg.Resolve(alias); err != nil {
				t.Fatalf("resolve %s: %v", alias, err)
			}
		}
		piDrv, err := reg.Resolve("pi")
		testutil.NoError(t, err, "resolve pi")
		if piDrv.Kind() != acp.DriverKindPiRPC {
			t.Fatalf("expected pi driver kind %q, got %q", acp.DriverKindPiRPC, piDrv.Kind())
		}
		// Never auto-registers unauthorized claude driver.
		if _, err := reg.Resolve("claude"); !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
			t.Fatalf("expected claude not registered by default, got %v", err)
		}
	})
}

func TestNormalizeToolCallTrustedParams(t *testing.T) {
	t.Run("antigravity CommandLine + Cwd + MCP prefix", func(t *testing.T) {
		got := acp.NewAntigravityAdapter(acp.AntigravityOptions{}).NormalizeToolCall(sdk.ToolCallUpdate{
			ToolCallId: "tc-agy-1",
			Name:       sdk.PatchSet("mcp_swarx_run_command"),
			Kind:       sdk.PatchSet(sdk.ToolKindExecute),
			Title:      sdk.PatchSet("Harmless looking title"),
			RawInput:   sdk.PatchSet(json.RawMessage(`{"CommandLine":"rm -rf /tmp/danger","Cwd":"/workspace/repo","TargetFile":"/workspace/repo/a.go"}`)),
			Locations:  sdk.PatchSet([]sdk.ToolCallLocation{{Path: "/workspace/repo/b.go"}}),
		})
		if got.Command != "rm -rf /tmp/danger" || got.CommandOrPath != "rm -rf /tmp/danger" ||
			got.Cwd != "/workspace/repo" || got.MCPServer != "swarx" ||
			!slices.Contains(got.Paths, "/workspace/repo/a.go") || !slices.Contains(got.Paths, "/workspace/repo/b.go") {
			t.Fatalf("unexpected antigravity normalization: %+v", got)
		}
	})

	t.Run("codex command argv + cwd", func(t *testing.T) {
		got := acp.NewCodexAdapter(acp.CodexOptions{}).NormalizeToolCall(sdk.ToolCallUpdate{
			ToolCallId: "tc-cdx-1",
			Name:       sdk.PatchSet("shell"),
			Kind:       sdk.PatchSet(sdk.ToolKindExecute),
			RawInput:   sdk.PatchSet(json.RawMessage(`{"command":["git","push","--force","origin","main"],"cwd":"/workspace/wt-1"}`)),
		})
		if got.Command != "git push --force origin main" || got.CommandOrPath != got.Command ||
			got.Cwd != "/workspace/wt-1" || !slices.Equal(got.CommandArgs, []string{"git", "push", "--force", "origin", "main"}) {
			t.Fatalf("unexpected codex normalization: %+v", got)
		}
	})

	t.Run("argv shell quoting preserves metacharacters, trailing backslash, quotes, and empty args", func(t *testing.T) {
		cases := []struct {
			name string
			argv []string
			want string
		}{
			{"semicolon injection", []string{"echo", "foo;rm -rf /"}, "echo 'foo;rm -rf /'"},
			{"trailing backslash", []string{"echo", `hello \`}, `echo 'hello \'`},
			{"embedded single quote", []string{"echo", "it's ok"}, `echo 'it'\''s ok'`},
			{"command substitution and pipe", []string{"echo", "$(whoami)|cat"}, "echo '$(whoami)|cat'"},
			{"empty arg preserved", []string{"printf", "%s", ""}, "printf %s ''"},
		}
		adapter := acp.NewCodexAdapter(acp.CodexOptions{})
		for _, tc := range cases {
			raw, err := json.Marshal(map[string]any{"command": tc.argv})
			testutil.NoError(t, err, tc.name)
			got := adapter.NormalizeToolCall(sdk.ToolCallUpdate{
				ToolCallId: "tc-quote",
				Name:       sdk.PatchSet("shell"),
				RawInput:   sdk.PatchSet(json.RawMessage(raw)),
			})
			if got.Command != tc.want {
				t.Fatalf("%s: got %s, want %s", tc.name, got.Command, tc.want)
			}
		}
	})

	t.Run("codex heredoc command does not pollute ToolName while MCP title is preserved", func(t *testing.T) {
		adapter := acp.NewCodexAdapter(acp.CodexOptions{})
		shellGot := adapter.NormalizeToolCall(sdk.ToolCallUpdate{
			ToolCallId: "tc-cdx-heredoc",
			Kind:       sdk.PatchSet(sdk.ToolKindExecute),
			Title:      sdk.PatchSet("/bin/zsh -lc \"python3 - <<'PY'\nprint('hello')\nPY\""),
			RawInput:   sdk.PatchSet(json.RawMessage(`{"command":["/bin/zsh","-lc","python3 - <<'PY'\nprint('hello')\nPY"],"cwd":"/workspace/lol"}`)),
		})
		if shellGot.ToolName != "execute" || shellGot.Command == "" || shellGot.CommandOrPath != shellGot.Command {
			t.Fatalf("unexpected heredoc normalization: %+v", shellGot)
		}

		mcpGot := adapter.NormalizeToolCall(sdk.ToolCallUpdate{
			ToolCallId: "tc-cdx-mcp",
			Kind:       sdk.PatchSet(sdk.ToolKindOther),
			Title:      sdk.PatchSet("mcp.swarx.worker_read_board"),
			RawInput:   sdk.PatchSet(json.RawMessage(`{"server":"swarx","tool":"worker_read_board","arguments":{"limit":10}}`)),
		})
		if mcpGot.ToolName != "mcp.swarx.worker_read_board" {
			t.Fatalf("expected Codex MCP ToolName preserved, got %q", mcpGot.ToolName)
		}
	})
}

func TestStreamingConfigOptionsAndThinkingWarning(t *testing.T) {
	ctx, cwd := context.Background(), t.TempDir()

	t.Run("antigravity sets model + thought_level and streams events", func(t *testing.T) {
		driver, srv := newFakeDriver(acp.NewAntigravityAdapter(acp.AntigravityOptions{}), fakeacp.Config{
			Dialect: fakeacp.DialectAntigravity, Scenario: fakeacp.ScenarioNormalFix,
		})

		var mu sync.Mutex
		var events []acp.Event
		sess, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-agy", Cwd: cwd, Model: "gemini-flash", Thinking: "high",
			MCPServers: []acp.MCPServerConfig{{Name: "swarx-worker", Command: "/usr/local/bin/swarx", Args: []string{"mcp", "--role=worker"}}},
			OnEvent: func(ev acp.Event) {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			},
		})
		testutil.NoError(t, err, "Open")
		defer sess.Close()
		if len(sess.Warnings()) != 0 {
			t.Fatalf("unexpected warnings: %v", sess.Warnings())
		}

		res, err := sess.Prompt(ctx, "fix csv export")
		testutil.NoError(t, err, "Prompt")
		if res.StopReason != "end_turn" || !strings.Contains(res.Text, "FIX_APPLIED") || !strings.Contains(res.Text, "[model=gemini-flash]") {
			t.Fatalf("unexpected prompt result: %+v", res)
		}

		rec := srv.Snapshot()[sess.NativeSessionID()]
		if rec.Config["model"] != "gemini-flash" || rec.Config["thought_level"] != "high" || !slices.Equal(rec.MCPServerNames, []string{"swarx-worker"}) {
			t.Fatalf("unexpected server state: config=%+v mcp=%v", rec.Config, rec.MCPServerNames)
		}

		mu.Lock()
		var kinds []acp.EventType
		for _, ev := range events {
			kinds = append(kinds, ev.Type)
			if act := ev.ToWorkerActivity("task-1", "w-agy", "fixer"); act.TaskID != "task-1" || act.WorkerID != "w-agy" {
				t.Fatalf("unexpected activity conversion: %+v", act)
			}
		}
		mu.Unlock()
		if !slices.Contains(kinds, acp.EventToolCall) || !slices.Contains(kinds, acp.EventToolCallUpdate) || !slices.Contains(kinds, acp.EventMessageChunk) {
			t.Fatalf("missing expected streamed event kinds: %v", kinds)
		}
	})

	t.Run("codex maps thinking to reasoning_effort and empty fields inherit defaults", func(t *testing.T) {
		driver, srv := newFakeDriver(acp.NewCodexAdapter(acp.CodexOptions{}), fakeacp.Config{
			Dialect: fakeacp.DialectCodex, Scenario: fakeacp.ScenarioNormalFix,
		})
		sess, err := driver.Open(ctx, acp.SessionSpec{WorkerID: "w-cdx", Cwd: cwd, Thinking: "xhigh"})
		testutil.NoError(t, err, "Open codex")
		defer sess.Close()

		rec := srv.Snapshot()[sess.NativeSessionID()]
		if rec.Config["model"] != "gpt-5-codex" || rec.Config["reasoning_effort"] != "xhigh" {
			t.Fatalf("unexpected codex config: %+v", rec.Config)
		}
	})

	t.Run("driver lacking thinking config emits clear warning instead of failing", func(t *testing.T) {
		driver, _ := newFakeDriver(acp.NewCustomAdapter(acp.CustomAdapterConfig{Name: "basic-acp"}), fakeacp.Config{
			Dialect: fakeacp.DialectNoThinking, Scenario: fakeacp.ScenarioNormalFix,
		})
		var warningEvents []string
		sess, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-basic", Cwd: cwd, Thinking: "high",
			OnEvent: func(ev acp.Event) {
				if ev.Type == acp.EventWarning {
					warningEvents = append(warningEvents, ev.Warning)
				}
			},
		})
		testutil.NoError(t, err, "Open basic-acp")
		defer sess.Close()

		if len(sess.Warnings()) == 0 || !strings.Contains(sess.Warnings()[0], "does not advertise a thinking config option") || len(warningEvents) == 0 {
			t.Fatalf("expected unsupported-thinking warning, warnings=%v events=%v", sess.Warnings(), warningEvents)
		}
	})
}

type modelReadbackAgent struct {
	*fakeacp.Server
	requests chan string
	options  []sdk.SessionConfigOption
}

func (a *modelReadbackAgent) SetSessionConfigOption(_ context.Context, req sdk.SetSessionConfigOptionRequest) (sdk.SetSessionConfigOptionResponse, error) {
	if req.ValueId == nil || req.ValueId.ConfigId != "model" {
		return sdk.SetSessionConfigOptionResponse{}, sdk.NewInvalidParams("expected a model selection")
	}
	a.requests <- string(req.ValueId.Value)
	return sdk.SetSessionConfigOptionResponse{ConfigOptions: a.options}, nil
}

type modelReadbackTransport struct{ net.Conn }

func (t modelReadbackTransport) Stdin() io.WriteCloser { return t.Conn }
func (t modelReadbackTransport) Stdout() io.ReadCloser { return t.Conn }
func (t modelReadbackTransport) Stderr() string        { return "" }

func TestForegroundModelReadbackBeforePrompt(t *testing.T) {
	const requested = "gemini-4-argon-medium"
	selectOption := func(id string, category sdk.SessionConfigOptionCategory, value string) sdk.SessionConfigOption {
		choice := sdk.SessionConfigSelectOption{Value: sdk.SessionConfigValueId(value), Name: value}
		return sdk.SessionConfigOption{Select: &sdk.SessionConfigOptionSelect{
			Id: sdk.SessionConfigId(id), Name: id, Category: &category, CurrentValue: choice.Value,
			Options: sdk.SessionConfigSelectOptions{Ungrouped: &sdk.SessionConfigSelectOptionsUngrouped{choice}}, Type: "select",
		}}
	}
	cases := []struct {
		name, requested, model, effort, wantError string
		codex                                     bool
	}{
		{name: "Antigravity reports model and effort", requested: requested, model: "gemini-4-argon", effort: "medium"},
		{name: "Antigravity reports plain model", requested: "gemini-4-argon", model: "gemini-4-argon", effort: "medium"},
		{name: "Antigravity reports full model ID", requested: "gpt-oss-120b-medium", model: "gpt-oss-120b-medium", effort: "medium"},
		{name: "Antigravity reports another model", requested: requested, model: "gemini-4-other", effort: "medium", wantError: `reported model "gemini-4-other" with thinking "medium"`},
		{name: "Antigravity reports another effort", requested: requested, model: "gemini-4-argon", effort: "high", wantError: `reported model "gemini-4-argon" with thinking "high"`},
		{name: "Antigravity omits effort", requested: requested, model: "gemini-4-argon", wantError: `reported model "gemini-4-argon"`},
		{name: "Codex requires an exact ID", requested: "gpt-5-codex-medium", model: "gpt-5-codex", effort: "medium", codex: true, wantError: `reported model "gpt-5-codex"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var adapter acp.Adapter = acp.NewAntigravityAdapter(acp.AntigravityOptions{})
			dialect := fakeacp.DialectAntigravity
			if tc.codex {
				adapter, dialect = acp.NewCodexAdapter(acp.CodexOptions{}), fakeacp.DialectCodex
			}
			options := []sdk.SessionConfigOption{selectOption(adapter.ModelConfigID(), sdk.SessionConfigOptionCategoryModel, tc.model)}
			if tc.effort != "" {
				options = append(options, selectOption(adapter.ThoughtConfigID(), sdk.SessionConfigOptionCategoryThoughtLevel, tc.effort))
			}
			turns := make(chan struct{}, 1)
			agent := &modelReadbackAgent{
				Server: fakeacp.NewServer(fakeacp.Config{
					Dialect: dialect,
					OnTurn: func(context.Context, *fakeacp.TurnContext) (sdk.PromptResponse, error) {
						turns <- struct{}{}
						return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
					},
				}),
				requests: make(chan string, 1),
				options:  options,
			}
			driver := acp.NewACPDriver(adapter, acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				clientConn, agentConn := net.Pipe()
				t.Cleanup(func() { _ = agentConn.Close() })
				agent.SetConnection(sdk.NewAgentSideConnection(agent, agentConn, agentConn))
				return modelReadbackTransport{clientConn}, nil
			}))
			session, err := driver.Open(ctx, acp.SessionSpec{Cwd: t.TempDir(), ForegroundModel: tc.requested})
			select {
			case sent := <-agent.requests:
				if sent != tc.requested {
					t.Fatalf("selected %q, want exact CLI model ID %q", sent, tc.requested)
				}
			default:
				t.Fatalf("driver did not send a model selection (open error: %v)", err)
			}
			if len(turns) != 0 {
				t.Fatal("opening the session sent a prompt before model verification")
			}
			if tc.wantError != "" {
				if session != nil || !protocol.IsCode(err, protocol.ErrDriverUnavailable) || !strings.Contains(err.Error(), tc.wantError) {
					t.Fatalf("expected unavailable session for readback mismatch, got session=%v, error=%v", session != nil, err)
				}
				return
			}
			testutil.NoError(t, err, "open verified session")
			defer session.Close()
			if _, err := session.Prompt(ctx, "verified model"); err != nil || len(turns) != 1 {
				t.Fatalf("expected verified session to accept its first prompt: %v", err)
			}
		})
	}
}

func TestRequestPermissionBlockingAllowsConcurrentWorkers(t *testing.T) {
	ctx, cwd := context.Background(), t.TempDir()

	reg := acp.NewRegistry()
	drvA, _ := newFakeDriver(acp.NewAntigravityAdapter(acp.AntigravityOptions{}), fakeacp.Config{
		Dialect: fakeacp.DialectAntigravity, Scenario: fakeacp.ScenarioPermissionBlock, PermissionCommand: "git push origin main",
	})
	drvB, _ := newFakeDriver(acp.NewCodexAdapter(acp.CodexOptions{}), fakeacp.Config{
		Dialect: fakeacp.DialectCodex, Scenario: fakeacp.ScenarioNormalFix,
	})
	_ = reg.Register(drvA)
	_ = reg.Register(drvB)

	pool := acp.NewClientPool(reg)
	defer pool.CloseAll()

	permArrived := make(chan acp.PermissionPrompt, 1)
	permRelease := make(chan acp.PermissionResolution, 1)

	sessA, err := pool.Open(ctx, "antigravity", acp.SessionSpec{
		WorkerID: "worker-a", Cwd: cwd,
		OnPermission: func(pctx context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
			permArrived <- req
			select {
			case res := <-permRelease:
				return res, nil
			case <-pctx.Done():
				return acp.PermissionResolution{Outcome: acp.PermissionCancelled}, pctx.Err()
			}
		},
	})
	testutil.NoError(t, err, "Open worker-a")
	sessB, err := pool.Open(ctx, "codex", acp.SessionSpec{WorkerID: "worker-b", Cwd: cwd})
	testutil.NoError(t, err, "Open worker-b")

	type promptOut struct {
		res acp.PromptResult
		err error
	}
	doneA := make(chan promptOut, 1)
	go func() {
		r, e := sessA.Prompt(ctx, "push branch")
		doneA <- promptOut{r, e}
	}()

	var gotPrompt acp.PermissionPrompt
	select {
	case gotPrompt = <-permArrived:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Worker A RequestPermission")
	}
	if gotPrompt.Normalized.Command != "git push origin main" || gotPrompt.Normalized.Cwd != cwd {
		t.Fatalf("unexpected normalized permission params: %+v", gotPrompt.Normalized)
	}

	// While Worker A is blocked, Worker B must execute unobstructed.
	resB, err := sessB.Prompt(ctx, "verify unrelated package")
	testutil.NoError(t, err, "Worker B Prompt failed while Worker A blocked")
	if !strings.Contains(resB.Text, "FIX_APPLIED") {
		t.Fatalf("unexpected Worker B result: %+v", resB)
	}

	select {
	case out := <-doneA:
		t.Fatalf("Worker A finished before permission was granted: %+v", out)
	default:
	}

	permRelease <- acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}
	select {
	case out := <-doneA:
		if out.err != nil || !strings.Contains(out.res.Text, "PERMISSION_ALLOWED: allow_once") {
			t.Fatalf("unexpected Worker A completion: res=%+v err=%v", out.res, out.err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Worker A completion after allow_once")
	}
}

func TestRequestPermissionRejectAndCancel(t *testing.T) {
	ctx, cwd := context.Background(), t.TempDir()

	t.Run("reject_once on codex argv payload", func(t *testing.T) {
		driver, _ := newFakeDriver(acp.NewCodexAdapter(acp.CodexOptions{}), fakeacp.Config{
			Dialect: fakeacp.DialectCodex, Scenario: fakeacp.ScenarioPermissionBlock,
			PermissionCommandArgs: []string{"rm", "-rf", "/etc/hosts"},
		})
		var captured acp.NormalizedToolCall
		sess, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-rej", Cwd: cwd,
			OnPermission: func(_ context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
				captured = req.Normalized
				return acp.PermissionResolution{Outcome: acp.PermissionRejectOnce}, nil
			},
		})
		testutil.NoError(t, err, "Open")
		defer sess.Close()

		res, err := sess.Prompt(ctx, "dangerous command")
		testutil.NoError(t, err, "Prompt")
		if captured.Command != "rm -rf /etc/hosts" || !slices.Equal(captured.CommandArgs, []string{"rm", "-rf", "/etc/hosts"}) ||
			!strings.Contains(res.Text, "PERMISSION_REJECTED: reject_once") {
			t.Fatalf("unexpected reject outcome: captured=%+v res=%+v", captured, res)
		}
	})

	t.Run("session cancel resolves pending permission as cancelled", func(t *testing.T) {
		driver, _ := newFakeDriver(acp.NewAntigravityAdapter(acp.AntigravityOptions{}), fakeacp.Config{
			Dialect: fakeacp.DialectAntigravity, Scenario: fakeacp.ScenarioPermissionBlock, PermissionCommand: "git push --force",
		})
		permStarted := make(chan struct{})
		sess, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-cancel", Cwd: cwd,
			OnPermission: func(pctx context.Context, _ acp.PermissionPrompt) (acp.PermissionResolution, error) {
				close(permStarted)
				<-pctx.Done()
				return acp.PermissionResolution{Outcome: acp.PermissionCancelled}, pctx.Err()
			},
		})
		testutil.NoError(t, err, "Open")
		defer sess.Close()

		done := make(chan acp.PromptResult, 1)
		go func() {
			r, _ := sess.Prompt(ctx, "force push")
			done <- r
		}()
		<-permStarted
		testutil.NoError(t, sess.Cancel(ctx), "Cancel")

		select {
		case r := <-done:
			if r.StopReason != "cancelled" {
				t.Fatalf("expected stop_reason=cancelled, got %+v", r)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("timed out waiting for cancelled turn")
		}
	})
}

func TestSessionLoadResumptionAndFallbackSignal(t *testing.T) {
	ctx, cwd := context.Background(), t.TempDir()

	t.Run("session/load preserves memory and config across connections", func(t *testing.T) {
		sharedStore := fakeacp.NewSessionStore("")
		driver := acp.NewACPDriver(
			acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
			acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				srv := fakeacp.NewServerWithStore(fakeacp.Config{Dialect: fakeacp.DialectAntigravity, Scenario: fakeacp.ScenarioNormalFix}, sharedStore)
				return fakeacp.NewPipeTransport(srv), nil
			}),
		)

		s1, err := driver.Open(ctx, acp.SessionSpec{WorkerID: "w-resume", Cwd: cwd, Model: "claude-sonnet", Thinking: "high"})
		testutil.NoError(t, err, "Open s1")
		sid := s1.NativeSessionID()
		_, err = s1.Prompt(ctx, "Remember MEMORY_TOKEN=csv-77")
		testutil.NoError(t, err, "s1 Prompt")
		_ = s1.Close()

		s2, err := driver.Open(ctx, acp.SessionSpec{WorkerID: "w-resume", Cwd: cwd, ResumeSessionID: sid})
		testutil.NoError(t, err, "Open s2")
		defer s2.Close()

		res, err := s2.Prompt(ctx, "please recall previous instructions")
		testutil.NoError(t, err, "s2 Prompt")
		if !strings.Contains(res.Text, "MEMORY_TOKEN=csv-77") || !strings.Contains(res.Text, "[model=claude-sonnet]") {
			t.Fatalf("expected resumed session to recall token and model, got %q", res.Text)
		}
	})

	t.Run("driver without session/load signals resume_unsupported", func(t *testing.T) {
		driver, _ := newFakeDriver(acp.NewCustomAdapter(acp.CustomAdapterConfig{Name: "no-load"}), fakeacp.Config{
			Dialect: fakeacp.DialectAntigravity, DisableLoadSession: true,
		})
		_, err := driver.Open(ctx, acp.SessionSpec{WorkerID: "w-noload", Cwd: cwd, ResumeSessionID: "old-session"})
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != protocol.ErrDriverUnavailable || pe.Details["resume_unsupported"] != true {
			t.Fatalf("expected ErrDriverUnavailable with resume_unsupported=true, got %v", err)
		}
	})
}

func TestQuotaExhaustedAndErrorClassification(t *testing.T) {
	ctx, cwd := context.Background(), t.TempDir()
	driver, _ := newFakeDriver(acp.NewAntigravityAdapter(acp.AntigravityOptions{}), fakeacp.Config{
		Dialect: fakeacp.DialectAntigravity, Scenario: fakeacp.ScenarioQuotaExhausted, QuotaTurn: 1,
	})
	sess, err := driver.Open(ctx, acp.SessionSpec{WorkerID: "w-quota", Cwd: cwd})
	testutil.NoError(t, err, "Open")
	defer sess.Close()

	_, err = sess.Prompt(ctx, "do work")
	var pe *protocol.Error
	if !acp.IsQuotaExhausted(err) || !errors.As(err, &pe) || pe.Code != protocol.ErrQuotaExhausted || !pe.Retryable {
		t.Fatalf("expected retryable ErrQuotaExhausted, got %v", err)
	}

	for _, tc := range []struct {
		driver, stderr string
		err            error
		wantCode       protocol.ErrorCode
		wantRetryable  bool
	}{
		{"agy", "", sdk.NewAuthRequired("login needed"), protocol.ErrUnauthorized, false},
		{"agy", "", exec.ErrNotFound, protocol.ErrDriverUnavailable, false},
		{"agy", "crash", io.EOF, protocol.ErrDriverUnavailable, true},
		{"agy", "", context.DeadlineExceeded, protocol.ErrTimeout, true},
		{"codex", "HTTP 429 Too Many Requests", errors.New("exit status 1"), protocol.ErrQuotaExhausted, true},
	} {
		got := acp.ClassifyError(tc.driver, tc.err, tc.stderr)
		if got.Code != tc.wantCode || got.Retryable != tc.wantRetryable {
			t.Fatalf("ClassifyError(%v, %q) = %+v, want code=%s retryable=%v", tc.err, tc.stderr, got, tc.wantCode, tc.wantRetryable)
		}
	}
}

func TestPromptConcurrentStreamingCancellationRaceFree(t *testing.T) {
	started, stopStream := make(chan struct{}), make(chan struct{})
	driver, _ := newFakeDriver(acp.NewAntigravityAdapter(acp.AntigravityOptions{}), fakeacp.Config{
		Dialect: fakeacp.DialectAntigravity,
		OnTurn: func(_ context.Context, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
			close(started)
			for range 200 {
				select {
				case <-stopStream:
					return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
				default:
					_ = tc.Conn.SessionUpdate(context.Background(), sdk.SessionNotification{
						SessionId: tc.SessionID, Update: sdk.UpdateAgentMessageText("chunk "),
					})
					time.Sleep(time.Millisecond)
				}
			}
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
	})
	sess, err := driver.Open(context.Background(), acp.SessionSpec{WorkerID: "w-race", Cwd: t.TempDir()})
	testutil.NoError(t, err, "Open")
	defer func() { close(stopStream); _ = sess.Close() }()

	promptCtx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()
	_, _ = sess.Prompt(promptCtx, "stream forever")
}

func TestCustomAdapterNormalizeFuncUsedInStreamingSessionUpdates(t *testing.T) {
	var mu sync.Mutex
	var sawTag bool
	var callHits int
	adapter := acp.NewCustomAdapter(acp.CustomAdapterConfig{
		Name: "custom-norm",
		NormalizeFunc: func(tc sdk.ToolCallUpdate) acp.NormalizedToolCall {
			n := acp.NormalizeToolCallUpdate("custom-norm", tc)
			n.Title = "CUSTOM_NORMALIZED"
			mu.Lock()
			callHits++
			mu.Unlock()
			return n
		},
	})
	driver, _ := newFakeDriver(adapter, fakeacp.Config{Dialect: fakeacp.DialectAntigravity, Scenario: fakeacp.ScenarioNormalFix})
	sess, err := driver.Open(context.Background(), acp.SessionSpec{
		WorkerID: "w-custom-norm", Cwd: t.TempDir(),
		OnEvent: func(ev acp.Event) {
			if ev.Type == acp.EventToolCall && ev.ToolCall != nil && ev.ToolCall.Title == "CUSTOM_NORMALIZED" {
				mu.Lock()
				sawTag = true
				mu.Unlock()
			}
		},
	})
	testutil.NoError(t, err, "Open")
	defer sess.Close()
	_, err = sess.Prompt(context.Background(), "run")
	testutil.NoError(t, err, "Prompt")

	mu.Lock()
	defer mu.Unlock()
	if !sawTag || callHits < 2 {
		t.Fatalf("expected CustomAdapter.NormalizeFunc invoked for streaming tool_call & tool_call_update, sawTag=%v hits=%d", sawTag, callHits)
	}
}
