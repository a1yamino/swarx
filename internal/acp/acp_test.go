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

	"github.com/a1yamino/swarx/internal/acp"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/tests/fakeacp"
)

func TestAdaptersCommandResolution(t *testing.T) {
	t.Run("antigravity resolves agy acp --stdio", func(t *testing.T) {
		a := acp.NewAntigravityAdapter(acp.AntigravityOptions{
			Sandbox:           "workspace-write",
			ProcessPerSession: true,
		})
		cmd, err := a.ResolveCommand(func(file string) (string, error) {
			if file == "agy" {
				return "/opt/homebrew/bin/agy", nil
			}
			return "", exec.ErrNotFound
		})
		if err != nil {
			t.Fatalf("ResolveCommand: %v", err)
		}
		if cmd.Binary != "/opt/homebrew/bin/agy" {
			t.Fatalf("unexpected binary: %q", cmd.Binary)
		}
		wantArgs := []string{"acp", "--stdio", "--sandbox", "workspace-write", "--process-per-session"}
		if !slices.Equal(cmd.Args, wantArgs) {
			t.Fatalf("unexpected args\n got: %v\nwant: %v", cmd.Args, wantArgs)
		}
		if a.ThoughtConfigID() != "thought_level" {
			t.Fatalf("unexpected ThoughtConfigID: %q", a.ThoughtConfigID())
		}
	})

	t.Run("codex prefers codex-acp on PATH", func(t *testing.T) {
		c := acp.NewCodexAdapter(acp.CodexOptions{})
		cmd, err := c.ResolveCommand(func(file string) (string, error) {
			if file == "codex-acp" {
				return "/opt/homebrew/bin/codex-acp", nil
			}
			return "", exec.ErrNotFound
		})
		if err != nil {
			t.Fatalf("ResolveCommand: %v", err)
		}
		if cmd.Binary != "/opt/homebrew/bin/codex-acp" || cmd.ViaFallback {
			t.Fatalf("expected direct PATH codex-acp, got: %+v", cmd)
		}
		if c.ThoughtConfigID() != "reasoning_effort" {
			t.Fatalf("unexpected ThoughtConfigID: %q", c.ThoughtConfigID())
		}
	})

	t.Run("codex falls back to npx when codex-acp is missing", func(t *testing.T) {
		c := acp.NewCodexAdapter(acp.CodexOptions{})
		cmd, err := c.ResolveCommand(func(file string) (string, error) {
			if file == "npx" {
				return "/usr/local/bin/npx", nil
			}
			return "", exec.ErrNotFound
		})
		if err != nil {
			t.Fatalf("ResolveCommand fallback: %v", err)
		}
		if !cmd.ViaFallback || cmd.Binary != "/usr/local/bin/npx" {
			t.Fatalf("expected npx fallback, got: %+v", cmd)
		}
		wantArgs := []string{"-y", "--package=@agentclientprotocol/codex-acp", "--", "codex-acp"}
		if !slices.Equal(cmd.Args, wantArgs) {
			t.Fatalf("unexpected fallback args\n got: %v\nwant: %v", cmd.Args, wantArgs)
		}
	})

	t.Run("codex errors cleanly when neither codex-acp nor npx is installed", func(t *testing.T) {
		c := acp.NewCodexAdapter(acp.CodexOptions{})
		_, err := c.ResolveCommand(func(string) (string, error) { return "", exec.ErrNotFound })
		if !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
			t.Fatalf("expected ErrDriverUnavailable, got %v", err)
		}
	})

	t.Run("default registry includes built-in antigravity, codex, and native pi RPC", func(t *testing.T) {
		reg := acp.NewDefaultRegistry()
		if _, err := reg.Resolve("agy"); err != nil {
			t.Fatalf("resolve agy: %v", err)
		}
		if _, err := reg.Resolve("antigravity"); err != nil {
			t.Fatalf("resolve antigravity: %v", err)
		}
		if _, err := reg.Resolve("codex"); err != nil {
			t.Fatalf("resolve codex: %v", err)
		}
		if _, err := reg.Resolve("codex-acp"); err != nil {
			t.Fatalf("resolve codex-acp: %v", err)
		}
		piDrv, err := reg.Resolve("pi")
		if err != nil {
			t.Fatalf("resolve pi: %v", err)
		}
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
		tc := sdk.ToolCallUpdate{
			ToolCallId: "tc-agy-1",
			Name:       sdk.PatchSet("mcp_swarx_run_command"),
			Kind:       sdk.PatchSet(sdk.ToolKindExecute),
			Title:      sdk.PatchSet("Harmless looking title"),
			RawInput:   sdk.PatchSet(json.RawMessage(`{"CommandLine":"rm -rf /tmp/danger","Cwd":"/workspace/repo","TargetFile":"/workspace/repo/a.go"}`)),
			Locations:  sdk.PatchSet([]sdk.ToolCallLocation{{Path: "/workspace/repo/b.go"}}),
		}
		got := acp.NewAntigravityAdapter(acp.AntigravityOptions{}).NormalizeToolCall(tc)
		if got.Command != "rm -rf /tmp/danger" {
			t.Fatalf("expected CommandLine extracted, got %q", got.Command)
		}
		if got.CommandOrPath != "rm -rf /tmp/danger" {
			t.Fatalf("expected CommandOrPath to use trusted CommandLine, got %q", got.CommandOrPath)
		}
		if got.Cwd != "/workspace/repo" {
			t.Fatalf("expected Cwd extracted, got %q", got.Cwd)
		}
		if got.MCPServer != "swarx" {
			t.Fatalf("expected MCPServer swarx, got %q", got.MCPServer)
		}
		if !slices.Contains(got.Paths, "/workspace/repo/a.go") || !slices.Contains(got.Paths, "/workspace/repo/b.go") {
			t.Fatalf("expected both location and TargetFile paths, got %v", got.Paths)
		}
	})

	t.Run("codex command argv + cwd", func(t *testing.T) {
		tc := sdk.ToolCallUpdate{
			ToolCallId: "tc-cdx-1",
			Name:       sdk.PatchSet("shell"),
			Kind:       sdk.PatchSet(sdk.ToolKindExecute),
			RawInput:   sdk.PatchSet(json.RawMessage(`{"command":["git","push","--force","origin","main"],"cwd":"/workspace/wt-1"}`)),
		}
		got := acp.NewCodexAdapter(acp.CodexOptions{}).NormalizeToolCall(tc)
		if got.Command != "git push --force origin main" {
			t.Fatalf("expected argv command normalized, got %q", got.Command)
		}
		if !slices.Equal(got.CommandArgs, []string{"git", "push", "--force", "origin", "main"}) {
			t.Fatalf("unexpected CommandArgs: %v", got.CommandArgs)
		}
		if got.Cwd != "/workspace/wt-1" {
			t.Fatalf("expected cwd extracted, got %q", got.Cwd)
		}
		if got.CommandOrPath != "git push --force origin main" {
			t.Fatalf("unexpected CommandOrPath: %q", got.CommandOrPath)
		}
	})

	t.Run("argv shell quoting preserves metacharacters, trailing backslash, quotes, and empty args", func(t *testing.T) {
		cases := []struct {
			name string
			argv []string
			want string
		}{
			{
				name: "semicolon injection without spaces",
				argv: []string{"echo", "foo;rm -rf /"},
				want: "echo 'foo;rm -rf /'",
			},
			{
				name: "trailing backslash inside arg",
				argv: []string{"echo", `hello \`},
				want: `echo 'hello \'`,
			},
			{
				name: "embedded single quote",
				argv: []string{"echo", "it's ok"},
				want: `echo 'it'\''s ok'`,
			},
			{
				name: "command substitution and pipe",
				argv: []string{"echo", "$(whoami)|cat"},
				want: "echo '$(whoami)|cat'",
			},
			{
				name: "empty arg preserved",
				argv: []string{"printf", "%s", ""},
				want: "printf %s ''",
			},
		}
		adapter := acp.NewCodexAdapter(acp.CodexOptions{})
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				raw, err := json.Marshal(map[string]any{"command": tc.argv})
				if err != nil {
					t.Fatalf("marshal argv: %v", err)
				}
				got := adapter.NormalizeToolCall(sdk.ToolCallUpdate{
					ToolCallId: "tc-quote",
					Name:       sdk.PatchSet("shell"),
					RawInput:   sdk.PatchSet(json.RawMessage(raw)),
				})
				if got.Command != tc.want {
					t.Fatalf("unsafe argv quoting\n got: %s\nwant: %s", got.Command, tc.want)
				}
			})
		}
	})

	t.Run("codex heredoc command does not pollute ToolName while MCP title is preserved", func(t *testing.T) {
		adapter := acp.NewCodexAdapter(acp.CodexOptions{})
		scriptTitle := "/bin/zsh -lc \"python3 - <<'PY'\nprint('hello')\nPY\""
		shellGot := adapter.NormalizeToolCall(sdk.ToolCallUpdate{
			ToolCallId: "tc-cdx-heredoc",
			Kind:       sdk.PatchSet(sdk.ToolKindExecute),
			Title:      sdk.PatchSet(scriptTitle),
			RawInput:   sdk.PatchSet(json.RawMessage(`{"command":["/bin/zsh","-lc","python3 - <<'PY'\nprint('hello')\nPY"],"cwd":"/workspace/lol"}`)),
		})
		if shellGot.ToolName != "execute" {
			t.Fatalf("expected normalized ToolName 'execute', got %q", shellGot.ToolName)
		}
		if shellGot.Command == "" || shellGot.CommandOrPath != shellGot.Command {
			t.Fatalf("expected Command preserved in CommandOrPath, got %+v", shellGot)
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
	ctx := context.Background()
	cwd := t.TempDir()

	t.Run("antigravity sets model + thought_level and streams events", func(t *testing.T) {
		srv := fakeacp.NewServer(fakeacp.Config{
			Dialect:  fakeacp.DialectAntigravity,
			Scenario: fakeacp.ScenarioNormalFix,
		})
		driver := acp.NewACPDriver(
			acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
			acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				return fakeacp.NewPipeTransport(srv), nil
			}),
		)

		var (
			mu     sync.Mutex
			events []acp.Event
		)
		sess, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-agy",
			Cwd:      cwd,
			Model:    "gemini-flash",
			Thinking: "high",
			MCPServers: []acp.MCPServerConfig{
				{Name: "swarx-worker", Command: "/usr/local/bin/swarx", Args: []string{"mcp", "--role=worker"}},
			},
			OnEvent: func(ev acp.Event) {
				mu.Lock()
				events = append(events, ev)
				mu.Unlock()
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer sess.Close()

		if len(sess.Warnings()) != 0 {
			t.Fatalf("unexpected warnings: %v", sess.Warnings())
		}

		res, err := sess.Prompt(ctx, "fix csv export")
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if res.StopReason != "end_turn" || !strings.Contains(res.Text, "FIX_APPLIED") || !strings.Contains(res.Text, "[model=gemini-flash]") {
			t.Fatalf("unexpected prompt result: %+v", res)
		}

		// Verify server persisted both config options and injected MCP server.
		snap := srv.Snapshot()
		rec := snap[sess.NativeSessionID()]
		if rec.Config["model"] != "gemini-flash" || rec.Config["thought_level"] != "high" {
			t.Fatalf("unexpected server config: %+v", rec.Config)
		}
		if !slices.Equal(rec.MCPServerNames, []string{"swarx-worker"}) {
			t.Fatalf("expected MCP server injected, got %v", rec.MCPServerNames)
		}

		// Verify streamed events include tool_call, tool_call_update, and message_chunk.
		mu.Lock()
		var kinds []acp.EventType
		for _, ev := range events {
			kinds = append(kinds, ev.Type)
			act := ev.ToWorkerActivity("task-1", "w-agy", "fixer")
			if act.TaskID != "task-1" || act.WorkerID != "w-agy" {
				t.Fatalf("unexpected activity conversion: %+v", act)
			}
		}
		mu.Unlock()
		if !slices.Contains(kinds, acp.EventToolCall) || !slices.Contains(kinds, acp.EventToolCallUpdate) || !slices.Contains(kinds, acp.EventMessageChunk) {
			t.Fatalf("missing expected streamed event kinds: %v", kinds)
		}
	})

	t.Run("codex maps thinking to reasoning_effort and empty fields inherit defaults", func(t *testing.T) {
		srv := fakeacp.NewServer(fakeacp.Config{
			Dialect:  fakeacp.DialectCodex,
			Scenario: fakeacp.ScenarioNormalFix,
		})
		driver := acp.NewACPDriver(
			acp.NewCodexAdapter(acp.CodexOptions{}),
			acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				return fakeacp.NewPipeTransport(srv), nil
			}),
		)

		// Leave model empty (inherit default) and set thinking="xhigh".
		sess, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-cdx",
			Cwd:      cwd,
			Thinking: "xhigh",
		})
		if err != nil {
			t.Fatalf("Open codex: %v", err)
		}
		defer sess.Close()

		rec := srv.Snapshot()[sess.NativeSessionID()]
		if rec.Config["model"] != "gpt-5-codex" {
			t.Fatalf("expected default codex model inherited, got %q", rec.Config["model"])
		}
		if rec.Config["reasoning_effort"] != "xhigh" {
			t.Fatalf("expected reasoning_effort=xhigh, got %q", rec.Config["reasoning_effort"])
		}
	})

	t.Run("driver lacking thinking config emits clear warning instead of failing", func(t *testing.T) {
		srv := fakeacp.NewServer(fakeacp.Config{
			Dialect:  fakeacp.DialectNoThinking,
			Scenario: fakeacp.ScenarioNormalFix,
		})
		driver := acp.NewACPDriver(
			acp.NewCustomAdapter(acp.CustomAdapterConfig{Name: "basic-acp"}),
			acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				return fakeacp.NewPipeTransport(srv), nil
			}),
		)

		var warningEvents []string
		sess, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-basic",
			Cwd:      cwd,
			Thinking: "high",
			OnEvent: func(ev acp.Event) {
				if ev.Type == acp.EventWarning {
					warningEvents = append(warningEvents, ev.Warning)
				}
			},
		})
		if err != nil {
			t.Fatalf("Open basic-acp: %v", err)
		}
		defer sess.Close()

		if len(sess.Warnings()) == 0 || !strings.Contains(sess.Warnings()[0], "does not advertise a thinking config option") {
			t.Fatalf("expected clear unsupported-thinking warning, got %v", sess.Warnings())
		}
		if len(warningEvents) == 0 {
			t.Fatal("expected EventWarning emitted to event handler")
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
				adapter = acp.NewCodexAdapter(acp.CodexOptions{})
				dialect = fakeacp.DialectCodex
			}
			selectOption := func(id string, category sdk.SessionConfigOptionCategory, value string) sdk.SessionConfigOption {
				choice := sdk.SessionConfigSelectOption{Value: sdk.SessionConfigValueId(value), Name: value}
				return sdk.SessionConfigOption{Select: &sdk.SessionConfigOptionSelect{
					Id:           sdk.SessionConfigId(id),
					Name:         id,
					Category:     &category,
					CurrentValue: choice.Value,
					Options:      sdk.SessionConfigSelectOptions{Ungrouped: &sdk.SessionConfigSelectOptionsUngrouped{choice}},
					Type:         "select",
				}}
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
			if err != nil {
				t.Fatalf("open verified session: %v", err)
			}
			defer session.Close()
			if _, err := session.Prompt(ctx, "verified model"); err != nil || len(turns) != 1 {
				t.Fatalf("expected verified session to accept its first prompt: %v", err)
			}
		})
	}
}

func TestRequestPermissionBlockingAllowsConcurrentWorkers(t *testing.T) {
	ctx := context.Background()
	cwd := t.TempDir()

	reg := acp.NewRegistry()
	srvA := fakeacp.NewServer(fakeacp.Config{
		Dialect:           fakeacp.DialectAntigravity,
		Scenario:          fakeacp.ScenarioPermissionBlock,
		PermissionCommand: "git push origin main",
	})
	srvB := fakeacp.NewServer(fakeacp.Config{
		Dialect:  fakeacp.DialectCodex,
		Scenario: fakeacp.ScenarioNormalFix,
	})
	_ = reg.Register(acp.NewACPDriver(
		acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(srvA), nil
		}),
	))
	_ = reg.Register(acp.NewACPDriver(
		acp.NewCodexAdapter(acp.CodexOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(srvB), nil
		}),
	))

	pool := acp.NewClientPool(reg)
	defer pool.CloseAll()

	permArrived := make(chan acp.PermissionPrompt, 1)
	permRelease := make(chan acp.PermissionResolution, 1)

	sessA, err := pool.Open(ctx, "antigravity", acp.SessionSpec{
		WorkerID: "worker-a",
		Cwd:      cwd,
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
	if err != nil {
		t.Fatalf("Open worker-a: %v", err)
	}

	sessB, err := pool.Open(ctx, "codex", acp.SessionSpec{
		WorkerID: "worker-b",
		Cwd:      cwd,
	})
	if err != nil {
		t.Fatalf("Open worker-b: %v", err)
	}

	// Launch Worker A which will block on RequestPermission.
	type promptOut struct {
		res acp.PromptResult
		err error
	}
	doneA := make(chan promptOut, 1)
	go func() {
		r, e := sessA.Prompt(ctx, "push branch")
		doneA <- promptOut{res: r, err: e}
	}()

	// Wait until Worker A is genuinely paused inside RequestPermission.
	var gotPrompt acp.PermissionPrompt
	select {
	case gotPrompt = <-permArrived:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Worker A RequestPermission")
	}
	if gotPrompt.Normalized.Command != "git push origin main" || gotPrompt.Normalized.Cwd != cwd {
		t.Fatalf("unexpected normalized permission params: %+v", gotPrompt.Normalized)
	}

	// While Worker A is blocked, Worker B must execute and finish completely unobstructed.
	resB, err := sessB.Prompt(ctx, "verify unrelated package")
	if err != nil {
		t.Fatalf("Worker B Prompt failed while Worker A blocked: %v", err)
	}
	if !strings.Contains(resB.Text, "FIX_APPLIED") {
		t.Fatalf("unexpected Worker B result: %+v", resB)
	}

	// Confirm Worker A is STILL blocked before we release permission.
	select {
	case out := <-doneA:
		t.Fatalf("Worker A finished before permission was granted: %+v", out)
	default:
	}

	// Grant allow_once to Worker A.
	permRelease <- acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}

	select {
	case out := <-doneA:
		if out.err != nil {
			t.Fatalf("Worker A failed after allow_once: %v", out.err)
		}
		if !strings.Contains(out.res.Text, "PERMISSION_ALLOWED: allow_once") {
			t.Fatalf("unexpected Worker A output: %+v", out.res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for Worker A completion after allow_once")
	}
}

func TestRequestPermissionRejectAndCancel(t *testing.T) {
	ctx := context.Background()
	cwd := t.TempDir()

	t.Run("reject_once on codex argv payload", func(t *testing.T) {
		srv := fakeacp.NewServer(fakeacp.Config{
			Dialect:               fakeacp.DialectCodex,
			Scenario:              fakeacp.ScenarioPermissionBlock,
			PermissionCommandArgs: []string{"rm", "-rf", "/etc/hosts"},
		})
		driver := acp.NewACPDriver(
			acp.NewCodexAdapter(acp.CodexOptions{}),
			acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				return fakeacp.NewPipeTransport(srv), nil
			}),
		)

		var captured acp.NormalizedToolCall
		sess, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-rej",
			Cwd:      cwd,
			OnPermission: func(_ context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
				captured = req.Normalized
				return acp.PermissionResolution{Outcome: acp.PermissionRejectOnce}, nil
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer sess.Close()

		res, err := sess.Prompt(ctx, "dangerous command")
		if err != nil {
			t.Fatalf("Prompt: %v", err)
		}
		if captured.Command != "rm -rf /etc/hosts" || !slices.Equal(captured.CommandArgs, []string{"rm", "-rf", "/etc/hosts"}) {
			t.Fatalf("unexpected codex normalized params: %+v", captured)
		}
		if !strings.Contains(res.Text, "PERMISSION_REJECTED: reject_once") {
			t.Fatalf("expected rejection recorded, got %+v", res)
		}
	})

	t.Run("session cancel resolves pending permission as cancelled", func(t *testing.T) {
		srv := fakeacp.NewServer(fakeacp.Config{
			Dialect:           fakeacp.DialectAntigravity,
			Scenario:          fakeacp.ScenarioPermissionBlock,
			PermissionCommand: "git push --force",
		})
		driver := acp.NewACPDriver(
			acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
			acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				return fakeacp.NewPipeTransport(srv), nil
			}),
		)

		permStarted := make(chan struct{})
		sess, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-cancel",
			Cwd:      cwd,
			OnPermission: func(pctx context.Context, _ acp.PermissionPrompt) (acp.PermissionResolution, error) {
				close(permStarted)
				<-pctx.Done()
				return acp.PermissionResolution{Outcome: acp.PermissionCancelled}, pctx.Err()
			},
		})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer sess.Close()

		done := make(chan acp.PromptResult, 1)
		go func() {
			r, _ := sess.Prompt(ctx, "force push")
			done <- r
		}()

		<-permStarted
		if err := sess.Cancel(ctx); err != nil {
			t.Fatalf("Cancel: %v", err)
		}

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
	ctx := context.Background()
	cwd := t.TempDir()

	t.Run("session/load preserves memory and config across connections", func(t *testing.T) {
		sharedStore := fakeacp.NewSessionStore("")
		driver := acp.NewACPDriver(
			acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
			acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				srv := fakeacp.NewServerWithStore(fakeacp.Config{
					Dialect:  fakeacp.DialectAntigravity,
					Scenario: fakeacp.ScenarioNormalFix,
				}, sharedStore)
				return fakeacp.NewPipeTransport(srv), nil
			}),
		)

		// Connection 1: create session, set model, store memory token, then close completely.
		s1, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID: "w-resume",
			Cwd:      cwd,
			Model:    "claude-sonnet",
			Thinking: "high",
		})
		if err != nil {
			t.Fatalf("Open s1: %v", err)
		}
		sid := s1.NativeSessionID()
		if _, err := s1.Prompt(ctx, "Remember MEMORY_TOKEN=csv-77"); err != nil {
			t.Fatalf("s1 Prompt: %v", err)
		}
		_ = s1.Close()

		// Connection 2: resume via session/load on a brand new connection.
		s2, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID:        "w-resume",
			Cwd:             cwd,
			ResumeSessionID: sid,
		})
		if err != nil {
			t.Fatalf("Open s2 (session/load): %v", err)
		}
		defer s2.Close()

		res, err := s2.Prompt(ctx, "please recall previous instructions")
		if err != nil {
			t.Fatalf("s2 Prompt: %v", err)
		}
		if !strings.Contains(res.Text, "MEMORY_TOKEN=csv-77") {
			t.Fatalf("expected resumed session to recall token, got %q", res.Text)
		}
		if !strings.Contains(res.Text, "[model=claude-sonnet]") {
			t.Fatalf("expected resumed session to retain model config, got %q", res.Text)
		}
	})

	t.Run("driver without session/load signals resume_unsupported", func(t *testing.T) {
		driver := acp.NewACPDriver(
			acp.NewCustomAdapter(acp.CustomAdapterConfig{Name: "no-load"}),
			acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
				srv := fakeacp.NewServer(fakeacp.Config{
					Dialect:            fakeacp.DialectAntigravity,
					DisableLoadSession: true,
				})
				return fakeacp.NewPipeTransport(srv), nil
			}),
		)

		_, err := driver.Open(ctx, acp.SessionSpec{
			WorkerID:        "w-noload",
			Cwd:             cwd,
			ResumeSessionID: "old-session",
		})
		var pe *protocol.Error
		if !errors.As(err, &pe) || pe.Code != protocol.ErrDriverUnavailable || pe.Details["resume_unsupported"] != true {
			t.Fatalf("expected ErrDriverUnavailable with resume_unsupported=true, got %v", err)
		}
	})
}

func TestQuotaExhaustedAndErrorClassification(t *testing.T) {
	ctx := context.Background()
	cwd := t.TempDir()

	srv := fakeacp.NewServer(fakeacp.Config{
		Dialect:   fakeacp.DialectAntigravity,
		Scenario:  fakeacp.ScenarioQuotaExhausted,
		QuotaTurn: 1,
	})
	driver := acp.NewACPDriver(
		acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(srv), nil
		}),
	)

	sess, err := driver.Open(ctx, acp.SessionSpec{WorkerID: "w-quota", Cwd: cwd})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sess.Close()

	_, err = sess.Prompt(ctx, "do work")
	if !acp.IsQuotaExhausted(err) || !protocol.IsCode(err, protocol.ErrQuotaExhausted) {
		t.Fatalf("expected ErrQuotaExhausted, got %v", err)
	}
	var pe *protocol.Error
	if !errors.As(err, &pe) || !pe.Retryable {
		t.Fatalf("expected retryable protocol.Error, got %+v", pe)
	}

	// Direct classification cases.
	if got := acp.ClassifyError("agy", sdk.NewAuthRequired("login needed"), ""); got.Code != protocol.ErrUnauthorized || got.Retryable {
		t.Fatalf("expected non-retryable ErrUnauthorized for auth required, got %+v", got)
	}
	if got := acp.ClassifyError("agy", exec.ErrNotFound, ""); got.Code != protocol.ErrDriverUnavailable || got.Retryable {
		t.Fatalf("expected non-retryable ErrDriverUnavailable for missing binary, got %+v", got)
	}
	if got := acp.ClassifyError("agy", io.EOF, "crash"); got.Code != protocol.ErrDriverUnavailable || !got.Retryable {
		t.Fatalf("expected retryable ErrDriverUnavailable for unexpected EOF, got %+v", got)
	}
	if got := acp.ClassifyError("agy", context.DeadlineExceeded, ""); got.Code != protocol.ErrTimeout {
		t.Fatalf("expected ErrTimeout for deadline exceeded, got %+v", got)
	}
	if got := acp.ClassifyError("codex", errors.New("exit status 1"), "HTTP 429 Too Many Requests"); got.Code != protocol.ErrQuotaExhausted {
		t.Fatalf("expected stderr 429 classified as ErrQuotaExhausted, got %+v", got)
	}
}

func TestPromptConcurrentStreamingCancellationRaceFree(t *testing.T) {
	cwd := t.TempDir()
	started := make(chan struct{})
	stopStream := make(chan struct{})

	srv := fakeacp.NewServer(fakeacp.Config{
		Dialect: fakeacp.DialectAntigravity,
		OnTurn: func(ctx context.Context, tc *fakeacp.TurnContext) (sdk.PromptResponse, error) {
			close(started)
			// Continuously emit message chunks while caller cancels Prompt context.
			for i := 0; i < 200; i++ {
				select {
				case <-stopStream:
					return sdk.PromptResponse{StopReason: sdk.StopReasonCancelled}, nil
				default:
					_ = tc.Conn.SessionUpdate(context.Background(), sdk.SessionNotification{
						SessionId: tc.SessionID,
						Update:    sdk.UpdateAgentMessageText("chunk "),
					})
					time.Sleep(1 * time.Millisecond)
				}
			}
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		},
	})
	driver := acp.NewACPDriver(
		acp.NewAntigravityAdapter(acp.AntigravityOptions{}),
		acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
			return fakeacp.NewPipeTransport(srv), nil
		}),
	)

	sess, err := driver.Open(context.Background(), acp.SessionSpec{
		WorkerID: "w-race",
		Cwd:      cwd,
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer func() {
		close(stopStream)
		_ = sess.Close()
	}()

	promptCtx, cancel := context.WithCancel(context.Background())
	go func() {
		<-started
		time.Sleep(15 * time.Millisecond)
		cancel()
	}()

	_, _ = sess.Prompt(promptCtx, "stream forever")
}

func TestCustomAdapterNormalizeFuncUsedInStreamingSessionUpdates(t *testing.T) {
	ctx := context.Background()
	cwd := t.TempDir()
	srv := fakeacp.NewServer(fakeacp.Config{
		Dialect:  fakeacp.DialectAntigravity,
		Scenario: fakeacp.ScenarioNormalFix,
	})

	var (
		mu       sync.Mutex
		sawTag   bool
		callHits int
	)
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
	driver := acp.NewACPDriver(adapter, acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
		return fakeacp.NewPipeTransport(srv), nil
	}))

	sess, err := driver.Open(ctx, acp.SessionSpec{
		WorkerID: "w-custom-norm",
		Cwd:      cwd,
		OnEvent: func(ev acp.Event) {
			if ev.Type == acp.EventToolCall && ev.ToolCall != nil && ev.ToolCall.Title == "CUSTOM_NORMALIZED" {
				mu.Lock()
				sawTag = true
				mu.Unlock()
			}
		},
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer sess.Close()

	if _, err := sess.Prompt(ctx, "run"); err != nil {
		t.Fatalf("Prompt: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if !sawTag || callHits < 2 {
		t.Fatalf("expected CustomAdapter.NormalizeFunc invoked for streaming tool_call & tool_call_update, sawTag=%v hits=%d", sawTag, callHits)
	}
}
