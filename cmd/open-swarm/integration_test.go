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

	"github.com/a1yamino/open-swarm/internal/client"
	"github.com/a1yamino/open-swarm/internal/mcp"
	"github.com/a1yamino/open-swarm/internal/protocol"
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
	binPath := filepath.Join(tmpRoot, "open-swarm")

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
		t.Fatalf("go build open-swarm failed: %v\n%s", err, string(out))
	}

	env := append(os.Environ(),
		"OPEN_SWARM_SOCKET="+sockPath,
		"OPEN_SWARM_STATE_DIR="+stateDir,
		"OPEN_SWARM_CONFIG_DIR="+cfgDir,
	)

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

	runCLI := func(args ...string) protocol.CLIResponse {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binPath, args...)
		cmd.Dir = repoDir
		cmd.Env = env
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("open-swarm %v failed: %v\nstdout: %s\nstderr: %s", args, err, stdout.String(), stderr.String())
		}
		var resp protocol.CLIResponse
		if err := json.Unmarshal(stdout.Bytes(), &resp); err != nil {
			t.Fatalf("unmarshal CLIResponse from %v (%q): %v", args, stdout.String(), err)
		}
		if !resp.OK {
			t.Fatalf("open-swarm %v returned ok=false: %+v", args, resp)
		}
		return resp
	}

	// 1. First CLI invocation (`status --json`) must lazy-start open-swarmd and succeed.
	statusResp := runCLI("status", "--json")
	statusBytes, _ := json.Marshal(statusResp.Data)
	var listTasks protocol.ListTasksResponse
	if err := json.Unmarshal(statusBytes, &listTasks); err != nil {
		t.Fatalf("decode status tasks: %v", err)
	}

	// Verify SQLite state.db was created inside the isolated OPEN_SWARM_STATE_DIR.
	if _, err := os.Stat(filepath.Join(stateDir, "state.db")); err != nil {
		t.Fatalf("expected isolated state.db inside %s: %v", stateDir, err)
	}

	// 2. Verify `doctor --json` sees the running lazy-started daemon and its DBPath.
	docResp := runCLI("doctor", "--json")
	docBytes, _ := json.Marshal(docResp.Data)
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

	// 3. Verify `profiles list --json` synthesizes `self` profile cleanly.
	profResp := runCLI("profiles", "list", "--json", "--workspace", repoDir, "--lead-agent", protocol.AgentAntigravity)
	profBytes, _ := json.Marshal(profResp.Data)
	var profList protocol.ListProfilesResponse
	if err := json.Unmarshal(profBytes, &profList); err != nil {
		t.Fatalf("decode profiles list: %v", err)
	}
	if len(profList.Profiles) == 0 || profList.Profiles[0].ID != "self" {
		t.Fatalf("expected synthesized self profile, got %+v", profList)
	}

	// 4. Verify `open-swarm mcp` stdio JSON-RPC 2.0 handshake & tool call against the live daemon.
	mcpCtx, mcpCancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer mcpCancel()
	mcpCmd := exec.CommandContext(mcpCtx, binPath, "mcp", "--mode=lead", "--workspace", repoDir, "--lead-agent", protocol.AgentAntigravity)
	mcpCmd.Dir = repoDir
	mcpCmd.Env = env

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
		t.Fatalf("start open-swarm mcp: %v", err)
	}

	reader := bufio.NewReader(stdoutPipe)
	sendRPC := func(msg string) {
		t.Helper()
		if _, err := stdinPipe.Write([]byte(msg + "\n")); err != nil {
			t.Fatalf("write mcp stdin: %v", err)
		}
	}
	recvRPC := func() mcp.Response {
		t.Helper()
		line, err := reader.ReadBytes('\n')
		if err != nil {
			t.Fatalf("read mcp stdout: %v (stderr=%s)", err, mcpStderr.String())
		}
		var r mcp.Response
		if err := json.Unmarshal(line, &r); err != nil {
			t.Fatalf("unmarshal mcp response %q: %v", string(line), err)
		}
		return r
	}

	sendRPC(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2024-11-05","clientInfo":{"name":"e2e-test","version":"1.0"}}}`)
	initR := recvRPC()
	if initR.Error != nil {
		t.Fatalf("mcp initialize error: %+v", initR.Error)
	}
	sendRPC(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)
	sendRPC(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	listR := recvRPC()
	if listR.Error != nil {
		t.Fatalf("mcp tools/list error: %+v", listR.Error)
	}
	sendRPC(`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"swarm_list_profiles","arguments":{}}}`)
	callR := recvRPC()
	if callR.Error != nil {
		t.Fatalf("mcp swarm_list_profiles error: %+v", callR.Error)
	}
	callBytes, _ := json.Marshal(callR.Result)
	var toolRes mcp.CallToolResult
	_ = json.Unmarshal(callBytes, &toolRes)
	if toolRes.IsError || len(toolRes.Content) == 0 || !strings.Contains(toolRes.Content[0].Text, `"profiles"`) {
		t.Fatalf("unexpected swarm_list_profiles result: %+v", toolRes)
	}

	_ = stdinPipe.Close()
	if err := mcpCmd.Wait(); err != nil {
		t.Fatalf("open-swarm mcp wait failed: %v (stderr=%s)", err, mcpStderr.String())
	}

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
