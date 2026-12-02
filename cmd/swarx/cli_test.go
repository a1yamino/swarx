package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/protocol"
)

type cliMockDaemon struct {
	sock string
	mu   sync.Mutex
	reqs []struct {
		Method string
		Path   string
		Query  string
		Body   map[string]any
	}
}

func startCLIMockDaemon(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body []byte)) *cliMockDaemon {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "osw-cmd-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")

	md := &cliMockDaemon{sock: sock}
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/attach") {
			// Do not read body before hijack for PTY upgrade requests.
			handler(w, r, nil)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		if len(bytes.TrimSpace(body)) > 0 {
			_ = json.Unmarshal(body, &m)
		}
		md.mu.Lock()
		md.reqs = append(md.reqs, struct {
			Method string
			Path   string
			Query  string
			Body   map[string]any
		}{Method: r.Method, Path: r.URL.Path, Query: r.URL.RawQuery, Body: m})
		md.mu.Unlock()
		handler(w, r, body)
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(ctx)
		_ = ln.Close()
	})
	return md
}

func (m *cliMockDaemon) last() (method, path, query string, body map[string]any) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := m.reqs[len(m.reqs)-1]
	return r.Method, r.Path, r.Query, r.Body
}

func writeJSONResp(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func newTestApp(sock string, stdin io.Reader) (*App, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	app := &App{
		Stdin:  stdin,
		Stdout: &stdout,
		Stderr: &stderr,
		ClientFactory: func(opts client.Options) *client.Client {
			if opts.SocketPath == "" {
				opts.SocketPath = sock
			}
			opts.DisableAutoStart = true
			return client.New(opts)
		},
		Getwd: func() (string, error) { return "/repo", nil },
		LookPath: func(file string) (string, error) {
			switch file {
			case "git":
				return "/usr/bin/git", nil
			case "agy":
				return "/opt/homebrew/bin/agy", nil
			case "codex":
				return "/opt/homebrew/bin/codex", nil
			case "npx":
				return "/opt/homebrew/bin/npx", nil
			default:
				return "", errors.New("not found")
			}
		},
	}
	return app, &stdout, &stderr
}

func decodeCLIEnvelope(t *testing.T, out []byte) protocol.CLIResponse {
	t.Helper()
	var env protocol.CLIResponse
	if err := json.Unmarshal(out, &env); err != nil {
		t.Fatalf("unmarshal CLIResponse %q: %v", string(out), err)
	}
	return env
}

func TestDaemonRunnerHookAndMissingRunner(t *testing.T) {
	if DefaultDaemonRunner == nil {
		t.Fatal("expected DefaultDaemonRunner to be wired by daemon_wire.go init()")
	}
	origDefault := DefaultDaemonRunner
	DefaultDaemonRunner = nil
	t.Cleanup(func() { DefaultDaemonRunner = origDefault })

	app, stdout, stderr := newTestApp("/tmp/unused.sock", nil)

	// Without runner registered, returns structured daemon_unavailable error.
	code := app.Run(context.Background(), []string{"--json", "daemon", "--socket", "/tmp/x.sock"})
	if code != 1 {
		t.Fatalf("expected exit 1 without runner, got %d (stderr=%s)", code, stderr.String())
	}
	env := decodeCLIEnvelope(t, stdout.Bytes())
	if env.OK || env.Error == nil || env.Error.Code != protocol.ErrDaemonUnavailable {
		t.Fatalf("unexpected missing runner envelope: %+v", env)
	}

	// With injected DaemonRunner hook, receives parsed DaemonConfig cleanly.
	var gotCfg DaemonConfig
	app.DaemonRunner = func(ctx context.Context, cfg DaemonConfig) error {
		gotCfg = cfg
		return nil
	}
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{
		"daemon",
		"--socket", "/tmp/osw-test.sock",
		"--db", "/tmp/osw-test.db",
		"--config-dir", "/tmp/osw-cfg",
		"--state-dir", "/tmp/osw-state",
	})
	if code != 0 {
		t.Fatalf("expected exit 0 with DaemonRunner, got %d (stderr=%s)", code, stderr.String())
	}
	if gotCfg.SocketPath != "/tmp/osw-test.sock" || gotCfg.DBPath != "/tmp/osw-test.db" || gotCfg.ConfigDir != "/tmp/osw-cfg" || gotCfg.StateDir != "/tmp/osw-state" {
		t.Fatalf("unexpected DaemonConfig: %+v", gotCfg)
	}

	// When --db is omitted, cfg.DBPath stays empty so daemon.NewServer derives <stateDir>/state.db.
	t.Setenv("SWARX_STATE_DIR", "/tmp/env-state")
	t.Setenv("SWARX_CONFIG_DIR", "/tmp/env-cfg")
	gotCfg = DaemonConfig{}
	stdout.Reset()
	stderr.Reset()
	code = app.Run(context.Background(), []string{"daemon", "--socket", "/tmp/sock-only/d.sock"})
	if code != 0 {
		t.Fatalf("expected exit 0, got %d (stderr=%s)", code, stderr.String())
	}
	if gotCfg.DBPath != "" || gotCfg.StateDir != "/tmp/env-state" || gotCfg.ConfigDir != "/tmp/env-cfg" || gotCfg.SocketPath != "/tmp/sock-only/d.sock" {
		t.Fatalf("unexpected derived DaemonConfig: %+v", gotCfg)
	}

	// When neither --state-dir nor SWARX_STATE_DIR is set, StateDir also stays empty
	// so daemon.NewServer derives stateDir from --socket's parent directory.
	t.Setenv("SWARX_STATE_DIR", "")
	gotCfg = DaemonConfig{}
	code = app.Run(context.Background(), []string{"daemon", "--socket", "/tmp/sock-only/d.sock"})
	if code != 0 {
		t.Fatalf("expected exit 0, got %d", code)
	}
	if gotCfg.DBPath != "" || gotCfg.StateDir != "" || gotCfg.SocketPath != "/tmp/sock-only/d.sock" {
		t.Fatalf("expected empty DBPath & StateDir for socket-only override, got %+v", gotCfg)
	}
}

func TestProfilesAndTaskSubcommandsJSONAndHuman(t *testing.T) {
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathProfiles:
			writeJSONResp(w, http.StatusOK, protocol.ListProfilesResponse{
				Profiles:   []protocol.ProfileView{{ID: "self", Agent: "agy", Available: true, BestFor: "general"}},
				Candidates: []protocol.DetectedCLI{{Agent: "codex", Binary: "codex", Installed: true, ACPAvailable: true}},
			})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathProfilesSet:
			writeJSONResp(w, http.StatusOK, protocol.ProfileView{ID: "codex-v", Agent: "codex", BestFor: "verify", Available: true})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathProfilesAllow:
			writeJSONResp(w, http.StatusOK, protocol.ListProfilesResponse{
				Profiles: []protocol.ProfileView{{ID: "self", Agent: "agy"}, {ID: "codex-v", Agent: "codex"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathProfilesValidate:
			writeJSONResp(w, http.StatusOK, protocol.ValidateProfilesResponse{
				Valid:    true,
				Profiles: []protocol.ProfileView{{ID: "self", Agent: "agy", Available: true}},
				Issues:   []protocol.ProfileIssue{{ProfileID: "codex-v", Severity: "warning", Code: "thinking_unsupported", Message: "ignored"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathTasks:
			writeJSONResp(w, http.StatusCreated, protocol.CreateTaskResponse{
				Task: protocol.Task{ID: "t-1", Title: "Fix CSV", Status: protocol.TaskActive, LeadApprovalMode: protocol.ApprovalLeadDelegated, AllowLeadMerge: true},
			})
		case r.Method == http.MethodGet && r.URL.Path == protocol.PathTasks:
			writeJSONResp(w, http.StatusOK, protocol.ListTasksResponse{
				Tasks: []protocol.Task{{ID: "t-1", Title: "Fix CSV", Status: protocol.TaskActive, LeadApprovalMode: protocol.ApprovalManual}},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1":
			writeJSONResp(w, http.StatusOK, protocol.TaskSnapshot{
				Task:           protocol.Task{ID: "t-1", Title: "Fix CSV", Status: protocol.TaskActive},
				Workers:        []protocol.Worker{{ID: "w-1", Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Status: protocol.WorkerRunning, BranchName: "swarm/t-1/fixer", HeadSHA: "abcdef123456"}},
				LatestBoardSeq: 3,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers":
			writeJSONResp(w, http.StatusCreated, protocol.SpawnWorkerResponse{
				Worker: protocol.Worker{ID: "w-1", Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Status: protocol.WorkerRunning},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/wait":
			writeJSONResp(w, http.StatusOK, protocol.WaitResponse{
				Event: protocol.WaitEvent{Type: protocol.EventReadyForLead, TaskID: "t-1", Seq: 4, WorkerName: "fixer", Summary: "ready"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/inbox":
			writeJSONResp(w, http.StatusOK, protocol.InboxResponse{
				TaskID:      "t-1",
				MemberID:    "lead",
				UnreadPosts: []protocol.BoardPost{{Seq: 4, AuthorID: "w-1", Kind: protocol.PostClarification, Body: "quote empty?"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/board":
			writeJSONResp(w, http.StatusCreated, protocol.PostMessageResponse{
				Post: protocol.BoardPost{Seq: 5, TaskID: "t-1", Kind: protocol.PostProgress, Body: "yes"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/board":
			writeJSONResp(w, http.StatusOK, protocol.ListBoardResponse{
				TaskID: "t-1",
				Posts:  []protocol.BoardPost{{Seq: 5, AuthorID: "lead", Recipients: []string{"fixer"}, Kind: protocol.PostProgress, Body: "yes"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/reply":
			writeJSONResp(w, http.StatusOK, protocol.PostMessageResponse{
				Post: protocol.BoardPost{Seq: 6, TaskID: "t-1", Kind: protocol.PostReply, Body: "use RFC 4180"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/diff":
			writeJSONResp(w, http.StatusOK, protocol.DiffResponse{
				TaskID: "t-1",
				Diffs:  []protocol.BranchDiff{{WorkerName: "fixer", BranchName: "swarm/t-1/fixer", BaseSHA: "1111111", HeadSHA: "2222222", Stat: "1 file", Patch: "+csv"}},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/permissions/perm-1/approve":
			writeJSONResp(w, http.StatusOK, protocol.ApprovePermissionResponse{
				Permission: protocol.PermissionRequest{ID: "perm-1", Decision: protocol.DecisionAllow, DecidedBy: protocol.DecidedByUser},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/approval-mode":
			writeJSONResp(w, http.StatusOK, protocol.SetApprovalModeResponse{
				Task: protocol.Task{ID: "t-1", LeadApprovalMode: protocol.ApprovalAlwaysAllow},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/merge":
			writeJSONResp(w, http.StatusOK, protocol.MergeResponse{
				Merged: true, TaskStatus: protocol.TaskActive, BranchName: "swarm/t-1/fixer", MergedSHA: "9999999",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers/w-1/switch-profile":
			writeJSONResp(w, http.StatusOK, protocol.WorkerActionResponse{
				Worker: protocol.Worker{ID: "w-1", ProfileID: "codex-v", Status: protocol.WorkerRunning}, Handoff: "context_injection",
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/complete":
			writeJSONResp(w, http.StatusOK, protocol.Task{ID: "t-1", Status: protocol.TaskCompleted})
		default:
			writeJSONResp(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})

	runJSON := func(args ...string) protocol.CLIResponse {
		t.Helper()
		app, stdout, stderr := newTestApp(md.sock, nil)
		code := app.Run(context.Background(), args)
		if code != 0 {
			t.Fatalf("cmd %v failed (code=%d) stdout=%s stderr=%s", args, code, stdout.String(), stderr.String())
		}
		env := decodeCLIEnvelope(t, stdout.Bytes())
		if !env.OK {
			t.Fatalf("cmd %v returned ok=false: %+v", args, env)
		}
		return env
	}

	// Global --json works BOTH before and after subcommand.
	runJSON("--json", "profiles", "list", "--detect")
	runJSON("profiles", "set", "--json", "--id", "codex-v", "--agent", "codex", "--best-for", "verify")
	_, _, _, setBody := md.last()
	if setBody["model"] != nil || setBody["thinking"] != nil {
		t.Fatalf("unspecified model/thinking must remain omitted/empty, got %+v", setBody)
	}
	runJSON("--json", "profiles", "allow", "self", "codex-v")
	runJSON("--json", "profiles", "validate")

	// Both `create` and `create-task` (from SKILL.md) work.
	runJSON("--json", "create", "--title", "Fix CSV", "--goal", "Fix export", "--lead-agent", "codex", "--approval-mode", "lead_delegated", "--allow-lead-merge")
	_, _, _, explicitCreateBody := md.last()
	if explicitCreateBody["lead_approval_mode"] != "lead_delegated" || explicitCreateBody["allow_lead_merge"] != true || explicitCreateBody["allow_lead_merge_override"] != true {
		t.Fatalf("expected explicit flags forwarded in create body, got %+v", explicitCreateBody)
	}
	runJSON("--json", "create", "--title", "Fix CSV", "--goal", "Fix export", "--lead-agent", "codex", "--allow-lead-merge=false")
	_, _, _, explicitFalseBody := md.last()
	if explicitFalseBody["allow_lead_merge_override"] != false {
		t.Fatalf("expected explicit --allow-lead-merge=false override in create body, got %+v", explicitFalseBody)
	}
	runJSON("--json", "create-task", "--title", "Fix CSV", "--goal", "Fix export", "--lead-agent", "codex")
	_, _, _, omittedCreateBody := md.last()
	if _, hasMode := omittedCreateBody["lead_approval_mode"]; hasMode {
		t.Fatalf("expected omitted --approval-mode to stay unset so policy.yaml governs, got %+v", omittedCreateBody)
	}
	if _, hasOverride := omittedCreateBody["allow_lead_merge_override"]; hasOverride {
		t.Fatalf("expected omitted --allow-lead-merge to stay unset, got %+v", omittedCreateBody)
	}

	runJSON("--json", "spawn", "--task", "t-1", "--name", "fixer", "--role", "fixer", "--profile", "self", "--verifier", "verifier-1", "--brief", "fix exporter.go")
	_, _, _, spawnBody := md.last()
	if spawnBody["verifier"] != "verifier-1" {
		t.Fatalf("expected --verifier verifier-1 in spawn request, got %+v", spawnBody)
	}
	runJSON("--json", "wait", "--task", "t-1", "--since-seq", "1", "--timeout", "5")
	runJSON("--json", "inbox", "--task", "t-1")
	runJSON("--json", "post", "--task", "t-1", "--to", "fixer", "--body", "check empty rows")
	runJSON("--json", "reply", "--task", "t-1", "--worker", "fixer", "--reply-to", "4", "--body", "use RFC 4180")
	runJSON("--json", "status", "--task", "t-1")
	runJSON("--json", "status")
	runJSON("--json", "board", "--task", "t-1")
	runJSON("--json", "diff", "--task", "t-1", "--worker", "fixer")
	runJSON("--json", "approve", "--task", "t-1", "--id", "perm-1", "--allow", "--reason", "approved")
	runJSON("--json", "approve-mode", "--task", "t-1", "always_allow")
	runJSON("--json", "merge", "--task", "t-1", "--worker", "fixer", "--cleanup", "--authorize-lead=true")
	_, _, _, mergeBody := md.last()
	if mergeBody["allow_lead_merge"] != true {
		t.Fatalf("expected --authorize-lead=true to set allow_lead_merge, got %+v", mergeBody)
	}
	runJSON("--json", "switch", "--task", "t-1", "--worker", "w-1", "--profile", "codex-v", "--reason", "quota")
	runJSON("--json", "complete", "--task", "t-1", "--summary", "done")

	// Also verify human-readable output works cleanly on status & board & diff.
	app, stdout, stderr := newTestApp(md.sock, nil)
	if code := app.Run(context.Background(), []string{"status", "--task", "t-1"}); code != 0 || !strings.Contains(stdout.String(), "Fix CSV") {
		t.Fatalf("human status failed: code=%d out=%q err=%q", code, stdout.String(), stderr.String())
	}
}

func TestMCPSubcommandModesAndWorkerIsolation(t *testing.T) {
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.URL.Path == "/v1/tasks/t-5/board" {
			writeJSONResp(w, http.StatusOK, protocol.ListBoardResponse{TaskID: "t-5", LatestSeq: 1})
			return
		}
		writeJSONResp(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
	})

	// Worker mode without --task/--worker fails cleanly.
	appBad, stdoutBad, _ := newTestApp(md.sock, strings.NewReader(""))
	if code := appBad.Run(context.Background(), []string{"--json", "mcp", "--mode=worker"}); code != 1 {
		t.Fatalf("expected worker mode without --task/--worker to fail, got code=%d", code)
	}
	if env := decodeCLIEnvelope(t, stdoutBad.Bytes()); env.OK || env.Error.Code != protocol.ErrInvalidArgument {
		t.Fatalf("unexpected envelope: %+v", env)
	}

	// Worker mode via `swarx mcp --mode=worker --task t-5 --worker w-5`:
	// rejects swarm_complete and permits worker_read_board over stdio.
	input := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"swarm_complete","arguments":{"task_id":"t-5"}}}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"worker_read_board","arguments":{}}}`,
	}, "\n") + "\n"

	app, stdout, stderr := newTestApp(md.sock, strings.NewReader(input))
	code := app.Run(context.Background(), []string{"mcp", "--mode=worker", "--task", "t-5", "--worker", "w-5", "--token", "secret"})
	if code != 0 {
		t.Fatalf("mcp worker exited %d (stderr=%s)", code, stderr.String())
	}

	lines := strings.Split(strings.TrimSpace(stdout.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 JSON-RPC responses, got %d: %q", len(lines), stdout.String())
	}

	byID := make(map[string]mcp.Response)
	for _, line := range lines {
		var r mcp.Response
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("unmarshal mcp response %q: %v", line, err)
		}
		byID[string(r.ID)] = r
	}
	if r1 := byID["1"]; r1.Error == nil || r1.Error.Code != mcp.CodeForbidden {
		t.Fatalf("expected swarm_complete forbidden in worker mcp, got %+v", r1)
	}
	if r2 := byID["2"]; r2.Error != nil {
		t.Fatalf("expected worker_read_board success, got %+v", r2)
	}
}

func TestAttachSubcommandStreamAndDetach(t *testing.T) {
	var serverSawInput bytes.Buffer
	var serverMu sync.Mutex

	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case protocol.PathPTYSessions:
			writeJSONResp(w, http.StatusOK, protocol.ListPTYResponse{
				Sessions: []protocol.PTYSession{{ID: "pty-9", TaskID: "t-1", Status: protocol.PTYRunning}},
			})
		case "/v1/pty/sessions/pty-9/attach":
			hj := w.(http.Hijacker)
			conn, rw, err := hj.Hijack()
			if err != nil {
				return
			}
			defer conn.Close()
			_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: swarx-pty\r\n\r\n")
			_ = rw.Flush()

			enc := json.NewEncoder(conn)
			dec := json.NewDecoder(bufio.NewReader(rw))

			_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameOutput, Data: []byte("welcome>")})
			_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameClear})

			for {
				var f protocol.PTYFrame
				if err := dec.Decode(&f); err != nil {
					return
				}
				if f.Type == protocol.PTYFrameInput {
					serverMu.Lock()
					serverSawInput.Write(f.Data)
					serverMu.Unlock()
					_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameOutput, Data: f.Data})
				}
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})

	// Send "hello" followed by Ctrl-] (0x1d) detach byte over stdin pipe.
	inR, inW := io.Pipe()
	app, stdout, stderr := newTestApp(md.sock, inR)

	done := make(chan int, 1)
	go func() {
		done <- app.Run(context.Background(), []string{"attach", "--task", "t-1"})
	}()

	_, _ = inW.Write([]byte("hello"))
	time.Sleep(40 * time.Millisecond)
	_, _ = inW.Write([]byte{0x1d}) // Ctrl-] detach
	_ = inW.Close()

	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("attach exited %d (stderr=%s)", code, stderr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("attach did not detach cleanly on Ctrl-]")
	}

	out := stdout.String()
	if !strings.Contains(out, "welcome>") || !strings.Contains(out, "\x1b[2J\x1b[H") {
		t.Fatalf("unexpected attach output: %q", out)
	}
	serverMu.Lock()
	gotIn := serverSawInput.String()
	serverMu.Unlock()
	if gotIn != "hello" {
		t.Fatalf("expected server to receive 'hello' before detach byte, got %q", gotIn)
	}
}

func TestAttachSubcommandPropagatesRemoteExitCode(t *testing.T) {
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.URL.Path != "/v1/pty/sessions/pty-exit/attach" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		hj := w.(http.Hijacker)
		conn, rw, err := hj.Hijack()
		if err != nil {
			return
		}
		defer conn.Close()
		_, _ = rw.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: swarx-pty\r\n\r\n")
		_ = rw.Flush()

		enc := json.NewEncoder(conn)
		_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameOutput, Data: []byte("bye\n")})
		exitCode := 42
		_ = enc.Encode(protocol.PTYFrame{Type: protocol.PTYFrameExited, ExitCode: &exitCode})
	})

	app, stdout, _ := newTestApp(md.sock, strings.NewReader(""))
	code := app.Run(context.Background(), []string{"attach", "--session", "pty-exit"})
	if code != 42 {
		t.Fatalf("expected remote exit code 42, got %d", code)
	}
	if stdout.String() != "bye\n" {
		t.Fatalf("expected 'bye\\n' on stdout, got %q", stdout.String())
	}
}

func TestNativeDriverInDoctorAndProfiles(t *testing.T) {
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case protocol.PathHealth:
			writeJSONResp(w, http.StatusOK, protocol.HealthResponse{Status: "ok"})
		case protocol.PathProfiles:
			writeJSONResp(w, http.StatusOK, protocol.ListProfilesResponse{Candidates: []protocol.DetectedCLI{{
				Agent: protocol.AgentPi, Binary: "pi", Installed: true, ACPBinary: "pi", ACPAvailable: true,
			}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	for _, args := range [][]string{{"doctor"}, {"profiles", "list", "--detect"}} {
		app, stdout, stderr := newTestApp(md.sock, nil)
		if code := app.Run(context.Background(), args); code != 0 || !strings.Contains(stdout.String(), "driver=pi authorized=false") {
			t.Fatalf("%v did not report the available, unauthorized Pi driver: code=%d stdout=%q stderr=%q", args, code, stdout, stderr)
		}
		stdout.Reset()
		if code := app.Run(context.Background(), append([]string{"--json"}, args...)); code != 0 ||
			!strings.Contains(stdout.String(), `"acp_binary":"pi"`) || !strings.Contains(stdout.String(), `"acp_available":true`) {
			t.Fatalf("%v lost existing JSON driver fields: code=%d stdout=%q", args, code, stdout)
		}
	}
}

func TestDoctorSubcommandRunningAndStoppedDaemon(t *testing.T) {
	// 1. Stopped daemon: must NOT auto-start, reports daemon_running=false and detected CLIs via LookPath only.
	appStopped, stdoutStopped, _ := newTestApp("/tmp/definitely-missing-osw.sock", nil)
	if code := appStopped.Run(context.Background(), []string{"--json", "doctor", "--lead-agent", "codex"}); code != 0 {
		t.Fatalf("doctor with stopped daemon should exit 0, got %d", code)
	}
	envStopped := decodeCLIEnvelope(t, stdoutStopped.Bytes())
	if !envStopped.OK {
		t.Fatalf("expected ok=true from doctor: %+v", envStopped)
	}
	dataBytes, _ := json.Marshal(envStopped.Data)
	var rep DoctorReport
	_ = json.Unmarshal(dataBytes, &rep)
	if rep.DaemonRunning || !rep.GitAvailable || len(rep.DetectedCLIs) != 4 {
		t.Fatalf("unexpected stopped doctor report: %+v", rep)
	}
	// Verify codex detected npx fallback when codex-acp not in fake LookPath.
	var codexFound bool
	for _, c := range rep.DetectedCLIs {
		if c.Agent == protocol.AgentCodex {
			codexFound = true
			if !c.Authorized || !c.ACPAvailable || !c.ViaFallback {
				t.Fatalf("expected codex npx fallback in doctor report, got %+v", c)
			}
		}
	}
	if !codexFound {
		t.Fatal("expected codex entry in doctor DetectedCLIs")
	}

	// 2. Running daemon: includes daemon health & profile validation.
	origBuildID := doctorBuildID
	doctorBuildID = func() string { return "cli-build-new" }
	t.Cleanup(func() { doctorBuildID = origBuildID })

	daemonBuild := "daemon-build-old"
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case protocol.PathHealth:
			writeJSONResp(w, http.StatusOK, protocol.HealthResponse{
				Status: "ok", PID: 777, BuildID: daemonBuild, ForegroundProviderSupported: true,
			})
		case protocol.PathProfilesValidate:
			writeJSONResp(w, http.StatusOK, protocol.ValidateProfilesResponse{Valid: true, Profiles: []protocol.ProfileView{{ID: "self"}}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
	appUp, stdoutUp, _ := newTestApp(md.sock, nil)
	if code := appUp.Run(context.Background(), []string{"--json", "doctor"}); code != 0 {
		t.Fatalf("doctor with running daemon failed: %d", code)
	}
	envUp := decodeCLIEnvelope(t, stdoutUp.Bytes())
	dataUp, _ := json.Marshal(envUp.Data)
	var repUp DoctorReport
	_ = json.Unmarshal(dataUp, &repUp)
	if !repUp.DaemonRunning || !repUp.DaemonStale || repUp.DaemonHealth == nil || repUp.DaemonHealth.PID != 777 || !repUp.DaemonHealth.ForegroundProviderSupported || repUp.Validation == nil || !repUp.Validation.Valid {
		t.Fatalf("unexpected stale running doctor report: %+v", repUp)
	}

	// 3. Matching build_id clears daemon_stale.
	daemonBuild = "cli-build-new"
	appFresh, stdoutFresh, _ := newTestApp(md.sock, nil)
	if code := appFresh.Run(context.Background(), []string{"--json", "doctor"}); code != 0 {
		t.Fatalf("doctor with fresh daemon failed: %d", code)
	}
	envFresh := decodeCLIEnvelope(t, stdoutFresh.Bytes())
	dataFresh, _ := json.Marshal(envFresh.Data)
	var repFresh DoctorReport
	_ = json.Unmarshal(dataFresh, &repFresh)
	if repFresh.DaemonStale {
		t.Fatalf("expected daemon_stale=false when build_id matches, got %+v", repFresh)
	}
}

func TestSwarxTaskIDEnvFallbackInCLI(t *testing.T) {
	var seenPaths []string
	var createBody map[string]any
	var postBody protocol.PostMessageRequest
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.URL.Path == protocol.PathHealth {
			writeJSONResp(w, http.StatusOK, protocol.HealthResponse{LeadOwnershipSupported: true, AssignmentWorkflowSupported: true, ReviewCheckpointSupported: true})
			return
		}
		seenPaths = append(seenPaths, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == protocol.PathTasks:
			_ = json.Unmarshal(body, &createBody)
			writeJSONResp(w, http.StatusCreated, protocol.CreateTaskResponse{
				Task: protocol.Task{ID: "t-env-9", Title: "Upgraded"},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-env-9/spawn":
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-env-9/workers":
			writeJSONResp(w, http.StatusCreated, protocol.SpawnWorkerResponse{
				Worker: protocol.Worker{ID: "w-9", Name: "alice", Status: protocol.WorkerRunning},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-env-9/board":
			_ = json.Unmarshal(body, &postBody)
			writeJSONResp(w, http.StatusCreated, protocol.PostMessageResponse{
				Post: protocol.BoardPost{Seq: 2, TaskID: "t-env-9", Kind: protocol.PostProgress, Body: "ping"},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-env-9":
			writeJSONResp(w, http.StatusOK, protocol.TaskSnapshot{
				Task: protocol.Task{ID: "t-env-9", Title: "Upgraded", Status: protocol.TaskActive},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-env-9/complete":
			writeJSONResp(w, http.StatusOK, protocol.Task{ID: "t-env-9", Status: protocol.TaskCompleted})
		default:
			writeJSONResp(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})

	t.Setenv("SWARX_TASK_ID", "t-env-9")

	runJSON := func(args ...string) {
		t.Helper()
		app, stdout, stderr := newTestApp(md.sock, nil)
		code := app.Run(context.Background(), args)
		if code != 0 {
			t.Fatalf("cmd %v failed (code=%d) stdout=%s stderr=%s", args, code, stdout.String(), stderr.String())
		}
	}

	// create-task omits --lead-agent and --approval-mode -> preserves hosted defaults via reuse_task_id.
	runJSON("--json", "create-task", "--title", "Upgraded", "--goal", "Test reuse")
	if createBody["reuse_task_id"] != "t-env-9" {
		t.Fatalf("expected reuse_task_id=t-env-9 in create-task body, got %+v", createBody)
	}
	if lead, _ := createBody["lead_agent"].(string); lead != "" {
		t.Fatalf("expected unpassed lead_agent to stay empty during auto-reuse, got %+v", createBody)
	}
	if _, hasMode := createBody["lead_approval_mode"]; hasMode {
		t.Fatalf("expected unpassed lead_approval_mode to be omitted during auto-reuse, got %+v", createBody)
	}

	// Subsequent task-scoped commands work seamlessly without --task.
	runJSON("--json", "spawn", "--name", "alice", "--role", "general", "--profile", "self", "--brief", "hi")
	runJSON("--json", "post", "--body", "ping")
	if postBody.Kind != protocol.PostProgress || postBody.AssignmentType != "" {
		t.Fatalf("ordinary post got assignment parameters: %+v", postBody)
	}
	runJSON("--json", "post", "--kind", "assignment", "--assignment-type", "review", "--to", "alice", "--body", "Review the integration")
	if postBody.Kind != protocol.PostAssignment || postBody.AssignmentType != protocol.AssignmentReview ||
		len(postBody.Recipients) != 1 || postBody.Recipients[0] != "alice" {
		t.Fatalf("post did not send the assignment fields: %+v", postBody)
	}
	runJSON("--json", "assign", "--assignment-type", "implementation", "--member", "w-9", "--body", "Fix the export")
	if postBody.Kind != protocol.PostAssignment || postBody.AssignmentType != protocol.AssignmentImplementation ||
		len(postBody.Recipients) != 1 || postBody.Recipients[0] != "w-9" {
		t.Fatalf("assign did not send the assignment fields: %+v", postBody)
	}
	runJSON("--json", "status")
	runJSON("--json", "complete", "--summary", "done")
	if len(seenPaths) != 7 {
		t.Fatalf("unexpected CLI paths hit: %+v", seenPaths)
	}
}

func TestResolveGUILaunchCommand(t *testing.T) {
	tmp := t.TempDir()
	appDir := filepath.Join(tmp, "Swarx.app")
	if err := os.MkdirAll(appDir, 0o755); err != nil {
		t.Fatal(err)
	}
	appInfo, err := os.Stat(appDir)
	if err != nil {
		t.Fatal(err)
	}
	binFile := filepath.Join(tmp, "swarx-gui")
	if err := os.WriteFile(binFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	binInfo, err := os.Stat(binFile)
	if err != nil {
		t.Fatal(err)
	}

	// macOS prefers installed /Applications/Swarx.app and forwards --socket & --task.
	cmd, args, err := resolveGUILaunchCommand(
		"darwin",
		"/usr/local/bin/swarx",
		"/tmp/swarxd.sock",
		"task_42",
		func(p string) (os.FileInfo, error) {
			if p == macOSAppBundlePath {
				return appInfo, nil
			}
			return nil, os.ErrNotExist
		},
		nil,
	)
	if err != nil {
		t.Fatalf("resolveGUILaunchCommand darwin app: %v", err)
	}
	wantArgs := []string{"-a", macOSAppBundlePath, "--args", "--socket", "/tmp/swarxd.sock", "--task", "task_42"}
	if cmd != "open" || strings.Join(args, "|") != strings.Join(wantArgs, "|") {
		t.Fatalf("unexpected macOS app launch: cmd=%q args=%v (want %v)", cmd, args, wantArgs)
	}

	// Falls back to sibling swarx-gui executable when bundle is absent.
	cmd, args, err = resolveGUILaunchCommand(
		"darwin",
		filepath.Join(tmp, "swarx"),
		"",
		"task_sibling",
		func(p string) (os.FileInfo, error) {
			if p == binFile {
				return binInfo, nil
			}
			return nil, os.ErrNotExist
		},
		nil,
	)
	if err != nil {
		t.Fatalf("resolveGUILaunchCommand sibling: %v", err)
	}
	if cmd != binFile || strings.Join(args, "|") != "--task|task_sibling" {
		t.Fatalf("unexpected sibling launch: cmd=%q args=%v", cmd, args)
	}

	// Falls back to LookPath("swarx-gui"), and fails cleanly when missing.
	cmd, args, err = resolveGUILaunchCommand(
		"linux",
		"/nonexistent/swarx",
		"/tmp/s.sock",
		"",
		func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		func(name string) (string, error) {
			if name == "swarx-gui" {
				return "/opt/bin/swarx-gui", nil
			}
			return "", os.ErrNotExist
		},
	)
	if err != nil || cmd != "/opt/bin/swarx-gui" || strings.Join(args, "|") != "--socket|/tmp/s.sock" {
		t.Fatalf("unexpected LookPath launch: cmd=%q args=%v err=%v", cmd, args, err)
	}

	_, _, err = resolveGUILaunchCommand(
		"linux",
		"/nonexistent/swarx",
		"",
		"",
		func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		func(string) (string, error) { return "", os.ErrNotExist },
	)
	if err == nil {
		t.Fatal("expected error when neither bundle nor swarx-gui exists")
	}
}

func TestStopAndRetryCLI(t *testing.T) {
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers/w-1/stop":
			writeJSONResp(w, http.StatusOK, protocol.WorkerActionResponse{
				Worker: protocol.Worker{ID: "w-1", Name: "alice", Status: protocol.WorkerStopped},
			})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tasks/t-1/workers/w-1/retry":
			writeJSONResp(w, http.StatusOK, protocol.WorkerActionResponse{
				Worker:  protocol.Worker{ID: "w-1", Name: "alice", Status: protocol.WorkerRunning},
				Resumed: true,
			})
		default:
			writeJSONResp(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})

	// 1. Missing required flags validation (must fail with ErrInvalidArgument and 0 HTTP calls).
	for _, args := range [][]string{
		{"--json", "stop", "--worker", "w-1"},
		{"--json", "stop", "--task", "t-1"},
		{"--json", "retry", "--worker", "w-1"},
		{"--json", "retry", "--task", "t-1"},
	} {
		app, stdout, _ := newTestApp(md.sock, nil)
		if code := app.Run(context.Background(), args); code != 1 {
			t.Fatalf("expected exit 1 for %v, got %d", args, code)
		}
		env := decodeCLIEnvelope(t, stdout.Bytes())
		if env.OK || env.Error == nil || env.Error.Code != protocol.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument for %v, got %+v", args, env)
		}
	}

	// 2. swarx --json stop
	app, stdout, stderr := newTestApp(md.sock, nil)
	if code := app.Run(context.Background(), []string{"--json", "stop", "--task", "t-1", "--worker", "w-1", "--reason", "stuck"}); code != 0 {
		t.Fatalf("stop --json failed: code=%d stderr=%s", code, stderr.String())
	}
	env := decodeCLIEnvelope(t, stdout.Bytes())
	if !env.OK {
		t.Fatalf("stop --json envelope not OK: %+v", env)
	}
	method, path, _, body := md.last()
	if method != http.MethodPost || path != "/v1/tasks/t-1/workers/w-1/stop" || body["reason"] != "stuck" {
		t.Fatalf("unexpected stop request: method=%s path=%s body=%+v", method, path, body)
	}

	// 3. swarx stop (human text)
	app, stdout, stderr = newTestApp(md.sock, nil)
	if code := app.Run(context.Background(), []string{"stop", "--task", "t-1", "--worker", "w-1"}); code != 0 {
		t.Fatalf("stop text failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Stopped worker w-1 (status=stopped)") {
		t.Fatalf("unexpected stop text output: %q", stdout.String())
	}

	// 4. swarx --json retry
	app, stdout, stderr = newTestApp(md.sock, nil)
	if code := app.Run(context.Background(), []string{"--json", "retry", "--task", "t-1", "--worker", "w-1", "--prompt", "continue"}); code != 0 {
		t.Fatalf("retry --json failed: code=%d stderr=%s", code, stderr.String())
	}
	env = decodeCLIEnvelope(t, stdout.Bytes())
	if !env.OK {
		t.Fatalf("retry --json envelope not OK: %+v", env)
	}
	method, path, _, body = md.last()
	if method != http.MethodPost || path != "/v1/tasks/t-1/workers/w-1/retry" || body["prompt"] != "continue" {
		t.Fatalf("unexpected retry request: method=%s path=%s body=%+v", method, path, body)
	}

	// 5. swarx retry (human text)
	app, stdout, stderr = newTestApp(md.sock, nil)
	if code := app.Run(context.Background(), []string{"retry", "--task", "t-1", "--worker", "w-1"}); code != 0 {
		t.Fatalf("retry text failed: code=%d stderr=%s", code, stderr.String())
	}
	if !strings.Contains(stdout.String(), "Retried worker w-1 (resumed=true, status=running)") {
		t.Fatalf("unexpected retry text output: %q", stdout.String())
	}
}

func TestCLIBoardSeqsAndStatusWorkerStates(t *testing.T) {
	lastAct := time.Date(2026, 11, 23, 10, 15, 30, 0, time.UTC)
	var gotSeqsQuery string

	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1/board":
			gotSeqsQuery = r.URL.Query().Get("seqs")
			writeJSONResp(w, http.StatusOK, protocol.ListBoardResponse{
				TaskID:    "t-1",
				LatestSeq: 4,
				Posts: []protocol.BoardPost{
					{Seq: 1, AuthorID: "lead", Kind: protocol.PostProgress, Body: "first"},
					{Seq: 4, AuthorID: "w-1", Kind: protocol.PostSubmitVerify, Body: "ready"},
				},
			})
		case r.Method == http.MethodGet && r.URL.Path == "/v1/tasks/t-1":
			writeJSONResp(w, http.StatusOK, protocol.TaskSnapshot{
				Task:           protocol.Task{ID: "t-1", Title: "Fix CSV", Status: protocol.TaskActive},
				LatestBoardSeq: 7,
				Workers: []protocol.Worker{
					{ID: "w-1", Name: "fixer", Role: protocol.RoleFixer, ProfileID: "self", Status: protocol.WorkerRunning,
						BranchName: "swarm/t-1/fixer", HeadSHA: "abcdef123456", WorktreePath: "/member worktrees/fixer",
						TaskRootGitKind: protocol.TaskRootGitLinkedWorktree,
						WorktreeMode:    protocol.WorktreeOn, WorktreeRequested: protocol.WorktreeOn, WorktreeScope: protocol.WorktreeIsolated, WorktreeReason: protocol.WorktreeReasonModeOn},
					{ID: "w-2", Name: "verifier-1", WorktreePath: "/linked task", WorktreeMode: protocol.WorktreeAuto,
						TaskRootGitKind: protocol.TaskRootGitLinkedWorktree, TaskRootBranch: "task-base",
						WorktreeScope: protocol.WorktreeShared, WorktreeReason: protocol.WorktreeReasonAutoVerifier},
					{ID: "w-3", Name: "legacy", WorktreePath: "/legacy"},
				},
				WorkerStates: []protocol.WorkerRuntimeState{
					{
						WorkerID:            "w-1",
						WorkerName:          "fixer",
						LastActivityAt:      &lastAct,
						Cursor:              protocol.MemberCursor{MemberID: "w-1", LastReadSeq: 6, LastProcessedSeq: 5},
						WaitingOn:           "verifier-1",
						UnverifiedSubmitSeq: 4,
					},
				},
			})
		default:
			writeJSONResp(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})

	// 1. board --seqs 1,4
	app, stdout, stderr := newTestApp(md.sock, nil)
	if code := app.Run(context.Background(), []string{"board", "--task", "t-1", "--seqs", "1, 4"}); code != 0 {
		t.Fatalf("board --seqs failed: code=%d stderr=%s", code, stderr.String())
	}
	if gotSeqsQuery != "1,4" {
		t.Fatalf("expected seqs=1,4 query param, got %q", gotSeqsQuery)
	}
	if !strings.Contains(stdout.String(), "#1 (progress)") || !strings.Contains(stdout.String(), "#4 (submit_verify)") {
		t.Fatalf("unexpected board --seqs output: %q", stdout.String())
	}

	// 2. Invalid --seqs flags
	for _, badArgs := range [][]string{
		{"--json", "board", "--task", "t-1", "--seqs", ""},
		{"--json", "board", "--task", "t-1", "--seqs", "0"},
		{"--json", "board", "--task", "t-1", "--seqs", "1,abc"},
		{"--json", "board", "--task", "t-1", "--seqs", "1", "--since-seq", "1"},
		{"--json", "board", "--task", "t-1", "--seqs", "1", "--limit", "5"},
	} {
		appBad, outBad, _ := newTestApp(md.sock, nil)
		if code := appBad.Run(context.Background(), badArgs); code != 1 {
			t.Fatalf("expected error exit for %v, got %d", badArgs, code)
		}
		if env := decodeCLIEnvelope(t, outBad.Bytes()); env.OK || env.Error.Code != protocol.ErrInvalidArgument {
			t.Fatalf("expected ErrInvalidArgument for %v, got %+v", badArgs, env)
		}
	}

	// 3. status shows WorkerStates visibility fields
	appSt, outSt, errSt := newTestApp(md.sock, nil)
	if code := appSt.Run(context.Background(), []string{"status", "--task", "t-1"}); code != 0 {
		t.Fatalf("status failed: code=%d stderr=%s", code, errSt.String())
	}
	stText := outSt.String()
	for _, want := range []string{
		"last_activity=2026-11-23T10:15:30Z",
		"cursor=(6/5)",
		"waiting_on=verifier-1",
		"unverified_submit=#4",
		`Workspace: isolated member worktree "/member worktrees/fixer" · requested on · mode on enables isolation`,
		`Workspace: shared task directory "/linked task" · inherited auto · verifier shares the task directory in inherited auto mode`,
		"Workspace: shared task directory \"/legacy\"\n",
		`Task root at spawn: linked Git worktree · branch="task-base"`,
		`Task root at spawn: linked Git worktree · detached HEAD`,
	} {
		if !strings.Contains(stText, want) {
			t.Fatalf("expected status output to contain %q, got:\n%s", want, stText)
		}
	}

	appJSON, outJSON, errJSON := newTestApp(md.sock, nil)
	if code := appJSON.Run(context.Background(), []string{"status", "--json", "--task", "t-1"}); code != 0 {
		t.Fatalf("status --json failed: code=%d stderr=%s", code, errJSON.String())
	}
	var envelope struct {
		Data struct {
			Workers []map[string]any `json:"workers"`
		} `json:"data"`
	}
	if err := json.Unmarshal(outJSON.Bytes(), &envelope); err != nil || len(envelope.Data.Workers) != 3 {
		t.Fatalf("invalid status JSON: %s (%v)", outJSON.String(), err)
	}
	isolated, shared, legacy := envelope.Data.Workers[0], envelope.Data.Workers[1], envelope.Data.Workers[2]
	if isolated["worktree_scope"] != "isolated" || isolated["worktree_requested"] != "on" ||
		isolated["branch_name"] != "swarm/t-1/fixer" || isolated["task_root_git_kind"] != "linked_worktree" ||
		isolated["task_root_branch"] != nil ||
		shared["worktree_scope"] != "shared" || shared["worktree_mode"] != "auto" ||
		shared["worktree_requested"] != nil || shared["worktree_reason"] != "auto_verifier" ||
		shared["task_root_git_kind"] != "linked_worktree" || shared["task_root_branch"] != "task-base" || shared["branch_name"] != nil ||
		legacy["worktree_reason"] != nil || legacy["task_root_git_kind"] != nil || legacy["task_root_branch"] != nil {
		t.Fatalf("invalid worktree selection in status JSON: %s", outJSON.String())
	}
}

func TestPolicyShowSubcommand(t *testing.T) {
	var seenWorkspace string
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		if r.Method == http.MethodGet && r.URL.Path == protocol.PathPolicyDefaults {
			seenWorkspace = r.URL.Query().Get("workspace_path")
			writeJSONResp(w, http.StatusOK, protocol.PolicyDefaultsResponse{
				WorkspacePath:        seenWorkspace,
				ApprovalMode:         protocol.ApprovalLeadDelegated,
				ApprovalModeSource:   "repo",
				AllowLeadMerge:       true,
				AllowLeadMergeSource: "global",
			})
			return
		}
		writeJSONResp(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
	})

	app, stdout, stderr := newTestApp(md.sock, nil)
	if code := app.Run(context.Background(), []string{"--json", "policy", "show", "--workspace", "/tmp/ws-x"}); code != 0 {
		t.Fatalf("policy show --json failed: code=%d stderr=%s", code, stderr.String())
	}
	if seenWorkspace != "/tmp/ws-x" {
		t.Fatalf("expected workspace_path=/tmp/ws-x, got %q", seenWorkspace)
	}
	env := decodeCLIEnvelope(t, stdout.Bytes())
	if !env.OK {
		t.Fatalf("unexpected envelope: %+v", env)
	}

	appH, outH, errH := newTestApp(md.sock, nil)
	if code := appH.Run(context.Background(), []string{"policy", "show"}); code != 0 {
		t.Fatalf("policy show human failed: code=%d stderr=%s", code, errH.String())
	}
	if !strings.Contains(outH.String(), "lead_delegated (source=repo)") || !strings.Contains(outH.String(), "true (source=global)") {
		t.Fatalf("unexpected policy show human output:\n%s", outH.String())
	}
}

func TestTrayLaunchCommandAndSetupTrayPlist(t *testing.T) {
	tmp := t.TempDir()
	guiBin := filepath.Join(tmp, "swarx-gui")
	if err := os.WriteFile(guiBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	guiInfo, err := os.Stat(guiBin)
	if err != nil {
		t.Fatal(err)
	}
	cmd, args, err := resolveGUILaunchCommandWithFlags(
		"darwin",
		filepath.Join(tmp, "swarx"),
		"/tmp/tray.sock",
		"",
		true,
		func(p string) (os.FileInfo, error) {
			if p == guiBin {
				return guiInfo, nil
			}
			return nil, os.ErrNotExist
		},
		nil,
	)
	if err != nil {
		t.Fatalf("resolveGUILaunchCommandWithFlags tray: %v", err)
	}
	if cmd != guiBin || strings.Join(args, "|") != "--tray|--socket|/tmp/tray.sock" {
		t.Fatalf("unexpected tray launch args: cmd=%q args=%v", cmd, args)
	}

	appBundle := filepath.Join(tmp, "Swarx.app")
	bundledCLI := filepath.Join(appBundle, "Contents", "MacOS", "swarx")
	trayBin := filepath.Join(appBundle, "Contents", "Helpers", "Swarx Tray.app", "Contents", "MacOS", "swarx-gui")
	if err := os.MkdirAll(filepath.Dir(trayBin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(trayBin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd, args, err = resolveGUILaunchCommandWithFlags("darwin", bundledCLI, "/tmp/tray.sock", "", true, os.Stat, nil)
	if err != nil || cmd != trayBin || strings.Join(args, "|") != "--tray|--socket|/tmp/tray.sock" {
		t.Fatalf("unexpected bundled tray launch: cmd=%q args=%v err=%v", cmd, args, err)
	}
	if got := resolveTrayBinaryForPlist("darwin", bundledCLI, nil); got != trayBin {
		t.Fatalf("resolved LaunchAgent executable = %q, want %q", got, trayBin)
	}
	appInfo, err := os.Stat(appBundle)
	if err != nil {
		t.Fatal(err)
	}
	cmd, args, err = resolveGUILaunchCommandWithFlags("darwin", bundledCLI, "/tmp/tray.sock", "", true, func(path string) (os.FileInfo, error) {
		if path == macOSAppBundlePath {
			return appInfo, nil
		}
		return nil, os.ErrNotExist
	}, nil)
	if err != nil || cmd != "open" || strings.Join(args, "|") != "-a|"+macOSAppBundlePath+"|--hide|--args|--tray|--socket|/tmp/tray.sock" {
		t.Fatalf("unexpected legacy tray launch: cmd=%q args=%v err=%v", cmd, args, err)
	}

	plistDir := filepath.Join(tmp, "LaunchAgents")
	app1, out1, err1 := newTestApp("", nil)
	if code := app1.Run(context.Background(), []string{"--json", "setup", "tray", "--enable", "--plist-dir", plistDir, "--gui-bin", guiBin}); code != 0 {
		t.Fatalf("setup tray --enable failed: code=%d stderr=%s", code, err1.String())
	}
	env1 := decodeCLIEnvelope(t, out1.Bytes())
	if !env1.OK {
		t.Fatalf("expected ok envelope, got %+v", env1)
	}
	plistPath := filepath.Join(plistDir, "io.swarx.tray.plist")
	rawPlist, err := os.ReadFile(plistPath)
	if err != nil {
		t.Fatalf("read generated plist: %v", err)
	}
	if !strings.Contains(string(rawPlist), guiBin) || !strings.Contains(string(rawPlist), "<string>--tray</string>") || !strings.Contains(string(rawPlist), "<key>RunAtLoad</key>") {
		t.Fatalf("unexpected LaunchAgent plist:\n%s", string(rawPlist))
	}

	app2, out2, err2 := newTestApp("", nil)
	if code := app2.Run(context.Background(), []string{"--json", "setup", "tray", "--status", "--plist-dir", plistDir}); code != 0 {
		t.Fatalf("setup tray --status failed: code=%d stderr=%s", code, err2.String())
	}
	if !strings.Contains(out2.String(), `"enabled":true`) {
		t.Fatalf("expected enabled=true in status output: %s", out2.String())
	}

	app3, out3, err3 := newTestApp("", nil)
	if code := app3.Run(context.Background(), []string{"--json", "setup", "tray", "--disable", "--plist-dir", plistDir}); code != 0 {
		t.Fatalf("setup tray --disable failed: code=%d stderr=%s", code, err3.String())
	}
	if !strings.Contains(out3.String(), `"enabled":false`) {
		t.Fatalf("expected enabled=false after disable: %s", out3.String())
	}
	if _, statErr := os.Stat(plistPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected plist removed after disable, stat err=%v", statErr)
	}
}

func TestPostRoutesOnlyExplicitCLIRecipients(t *testing.T) {
	ctx := context.Background()
	sock, cli, repo := startSessionTestDaemon(t)
	t.Setenv("SWARX_SOCKET", sock)
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "CLI routing", LeadAgent: "shell"})
	if err != nil {
		t.Fatal(err)
	}
	body := "@oai/sky @codex @lead @all"
	post := func(to ...string) (int, string, string) {
		return runCLI(t, "", append([]string{"--json", "--no-auto-start", "post", "--task", task.Task.ID, "--body", body}, to...)...)
	}
	for _, args := range [][]string{nil, {"--to", " @user ,lead", "--to", "user"}} {
		if code, out, stderr := post(args...); code != 0 {
			t.Fatalf("post %v: %d %s %s", args, code, out, stderr)
		}
	}
	code, out, _ := post("--to", "user,oai")
	if code == 0 {
		t.Fatalf("invalid recipient accepted: %s", out)
	}
	env := decodeCLIEnvelope(t, []byte(out))
	if env.Error == nil || env.Error.Code != protocol.ErrInvalidArgument || !strings.Contains(env.Error.Message, "oai") || !strings.Contains(env.Error.Message, "available recipients") {
		t.Fatalf("invalid recipient response: %s", out)
	}
	board, err := cli.ListBoard(ctx, task.Task.ID, client.ListBoardOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if board.LatestSeq != 2 || len(board.Posts) != 2 || board.Posts[0].Body != body || len(board.Posts[0].Recipients) != 0 || strings.Join(board.Posts[1].Recipients, ",") != "user,lead" {
		t.Fatalf("unexpected persisted board: %+v", board)
	}
}
