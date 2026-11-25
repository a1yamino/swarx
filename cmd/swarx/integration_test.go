package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestCLILazyStartsRealDaemonE2E(t *testing.T) {
	// Unix socket paths on macOS have a ~104-byte limit, so use /tmp directly.
	tmpRoot, err := os.MkdirTemp("/tmp", "osw-e2e-*")
	if err != nil {
		t.Fatalf("mkdtemp: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmpRoot) })

	sockPath := filepath.Join(tmpRoot, "d.sock")
	stateDir := filepath.Join(tmpRoot, "state")
	cfgDir := filepath.Join(tmpRoot, "cfg")
	repoDir := filepath.Join(tmpRoot, "repo")
	binPath := filepath.Join(tmpRoot, "swarx")

	for _, dir := range []string{stateDir, cfgDir, repoDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", dir, err)
		}
	}

	buildCtx, buildCancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer buildCancel()
	buildCmd := exec.CommandContext(buildCtx, "go", "build", "-mod=readonly", "-o", binPath, ".")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build swarx failed: %v\n%s", err, string(out))
	}

	env := append(os.Environ(),
		"SWARX_SOCKET="+sockPath,
		"SWARX_STATE_DIR="+stateDir,
		"SWARX_CONFIG_DIR="+cfgDir,
		"SWARX_LEAD_SOURCE=e2e-foreground",
	)
	command := func(ctx context.Context, taskID string, args ...string) *exec.Cmd {
		cmd := exec.CommandContext(ctx, binPath, args...)
		cmd.Dir = repoDir
		cmd.Env = append(env, "SWARX_TASK_ID="+taskID)
		return cmd
	}

	// Ensure cleanup shuts down any lazy-started daemon cleanly via SIGTERM.
	t.Cleanup(func() {
		pidBytes, err := os.ReadFile(sockPath + ".pid")
		if err != nil {
			return
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(pidBytes)))
		if err != nil || pid <= 0 {
			return
		}
		_ = syscall.Kill(pid, syscall.SIGTERM)
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			if err := syscall.Kill(pid, 0); err != nil {
				break
			}
			time.Sleep(25 * time.Millisecond)
		}
	})

	runCLI := func(taskID string, wantError protocol.ErrorCode, args ...string) json.RawMessage {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := command(ctx, taskID, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		var resp struct {
			OK    bool            `json:"ok"`
			Data  json.RawMessage `json:"data"`
			Error *protocol.Error `json:"error"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("swarx %v: run=%v decode=%v\nstdout: %s\nstderr: %s", args, runErr, err, stdout.String(), stderr.String())
		}
		if wantError == "" {
			if runErr != nil || !resp.OK {
				t.Fatalf("swarx %v: run=%v response=%s stderr=%s", args, runErr, stdout.String(), stderr.String())
			}
		} else if cmd.ProcessState.ExitCode() != 1 || resp.OK || resp.Error == nil || resp.Error.Code != wantError {
			t.Fatalf("swarx %v: want %s, got run=%v response=%s", args, wantError, runErr, stdout.String())
		}
		return resp.Data
	}

	// 1. First CLI invocation (`status --json`) must lazy-start swarxd and succeed.
	statusBytes := runCLI("", "", "status", "--json")
	var listTasks protocol.ListTasksResponse
	if err := json.Unmarshal(statusBytes, &listTasks); err != nil {
		t.Fatalf("decode status tasks: %v", err)
	}

	// Verify SQLite state.db was created inside the isolated SWARX_STATE_DIR.
	if _, err := os.Stat(filepath.Join(stateDir, "state.db")); err != nil {
		t.Fatalf("expected isolated state.db inside %s: %v", stateDir, err)
	}

	// 2. Verify `doctor --json` sees the running lazy-started daemon and its DBPath.
	docBytes := runCLI("", "", "doctor", "--json")
	var doc DoctorReport
	if err := json.Unmarshal(docBytes, &doc); err != nil {
		t.Fatalf("decode doctor report: %v", err)
	}
	if !doc.DaemonRunning || doc.DaemonHealth == nil || doc.DaemonHealth.PID <= 0 {
		t.Fatalf("expected running daemon in doctor report, got %+v", doc)
	}
	if doc.DaemonHealth.DBPath != filepath.Join(stateDir, "state.db") {
		t.Fatalf("expected daemon DBPath %q, got %q", filepath.Join(stateDir, "state.db"), doc.DaemonHealth.DBPath)
	}

	assertCodexProfiles := func(raw json.RawMessage) {
		t.Helper()
		var list protocol.ListProfilesResponse
		if err := json.Unmarshal(raw, &list); err != nil {
			t.Fatalf("decode profiles list: %v", err)
		}
		if len(list.Profiles) != 1 || list.Profiles[0].ID != "self" || list.Profiles[0].Agent != protocol.AgentCodex {
			t.Fatalf("expected only self/codex, got %+v", list.Profiles)
		}
	}
	assertCodexTask := func(raw json.RawMessage, reusedID string) string {
		t.Helper()
		var created protocol.CreateTaskResponse
		if err := json.Unmarshal(raw, &created); err != nil {
			t.Fatalf("decode created task: %v", err)
		}
		if created.Task.ID == "" || created.Task.LeadAgent != protocol.AgentCodex {
			t.Fatalf("expected task with Codex lead, got %+v", created.Task)
		}
		if reusedID != "" && created.Task.ID != reusedID {
			t.Fatalf("expected task %q to be reused, got %q", reusedID, created.Task.ID)
		}
		return created.Task.ID
	}

	// 3. With empty configuration, unmanaged CLI calls identify the lead explicitly.
	assertCodexProfiles(runCLI("", "", "profiles", "list", "--json", "--lead-agent", protocol.AgentCodex))
	runCLI("", protocol.ErrInvalidArgument, "create", "--json", "--title", "Missing lead", "--goal", "Check validation")
	cliTaskID := assertCodexTask(runCLI("", "", "create", "--json", "--title", "Unmanaged CLI", "--goal", "Check explicit lead", "--lead-agent", protocol.AgentCodex), "")
	assertCodexProfiles(runCLI(cliTaskID, "", "profiles", "list", "--json"))
	assertCodexTask(runCLI(cliTaskID, "", "create", "--json", "--title", "Managed CLI", "--goal", "Check inherited lead"), cliTaskID)

	// 4. Exercise the same identity paths through the stdio MCP server.
	runMCP := func(taskID string, serverArgs []string, listArgs, createArgs string) (json.RawMessage, json.RawMessage) {
		t.Helper()
		mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer mcpCancel()
		args := append([]string{"mcp", "--mode=lead", "--workspace", repoDir}, serverArgs...)
		mcpCmd := command(mcpCtx, taskID, args...)
		stdinPipe, err := mcpCmd.StdinPipe()
		if err != nil {
			t.Fatalf("mcp StdinPipe: %v", err)
		}
		stdoutPipe, err := mcpCmd.StdoutPipe()
		if err != nil {
			t.Fatalf("mcp StdoutPipe: %v", err)
		}
		var mcpStderr bytes.Buffer
		mcpCmd.Stderr = &mcpStderr
		if err := mcpCmd.Start(); err != nil {
			t.Fatalf("start swarx mcp: %v", err)
		}
		defer func() {
			_ = stdinPipe.Close()
			if err := mcpCmd.Wait(); err != nil {
				t.Errorf("swarx mcp wait failed: %v (stderr=%s)", err, mcpStderr.String())
			}
		}()

		reader := bufio.NewReader(stdoutPipe)
		sendRPC := func(msg string) {
			t.Helper()
			if _, err := stdinPipe.Write([]byte(msg + "\n")); err != nil {
				t.Fatalf("write mcp stdin: %v", err)
			}
		}
		requestRPC := func(msg string) any {
			t.Helper()
			sendRPC(msg)
			line, err := reader.ReadBytes('\n')
			if err != nil {
				t.Fatalf("read mcp stdout: %v", err)
			}
			var response mcp.Response
			if err := json.Unmarshal(line, &response); err != nil {
				t.Fatalf("unmarshal mcp response %q: %v", line, err)
			}
			if response.Error != nil {
				t.Fatalf("mcp request %s: %+v", msg, response.Error)
			}
			return response.Result
		}
		callTool := func(id, name, args string) json.RawMessage {
			t.Helper()
			result := requestRPC(`{"jsonrpc":"2.0","id":` + id + `,"method":"tools/call","params":{"name":"` + name + `","arguments":` + args + `}}`)
			raw, _ := json.Marshal(result)
			var tool mcp.CallToolResult
			if err := json.Unmarshal(raw, &tool); err != nil {
				t.Fatalf("decode %s result: %v", name, err)
			}
			if tool.IsError || len(tool.Content) != 1 {
				t.Fatalf("unexpected %s result: %+v", name, tool)
			}
			return json.RawMessage(tool.Content[0].Text)
		}

		requestRPC(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"e2e-test","version":"1.0"}}}`)
		sendRPC(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
		requestRPC(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
		return callTool("3", "swarm_list_profiles", listArgs), callTool("4", "swarm_create_task", createArgs)
	}
	profiles, created := runMCP("", nil, `{"lead_agent":"codex"}`, `{"lead_agent":"codex","title":"Unmanaged MCP","goal":"Check explicit lead"}`)
	assertCodexProfiles(profiles)
	mcpTaskID := assertCodexTask(created, "")
	profiles, created = runMCP(mcpTaskID, []string{"--lead-agent", protocol.AgentAntigravity}, `{}`, `{"title":"Managed MCP","goal":"Check inherited lead"}`)
	assertCodexProfiles(profiles)
	assertCodexTask(created, mcpTaskID)

	// 5. Explicitly verify clean daemon shutdown removes socket & PID file.
	cli := client.New(client.Options{SocketPath: sockPath, DisableAutoStart: true})
	defer cli.Close()
	h, err := cli.Health(context.Background())
	if err != nil || h.PID <= 0 {
		t.Fatalf("Health before shutdown failed: %+v err=%v", h, err)
	}
	if err := syscall.Kill(h.PID, syscall.SIGTERM); err != nil {
		t.Fatalf("SIGTERM daemon pid %d: %v", h.PID, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(sockPath); os.IsNotExist(err) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if _, err := os.Stat(sockPath); !os.IsNotExist(err) {
		t.Fatalf("expected daemon socket %s to be cleaned up after SIGTERM", sockPath)
	}
}
