package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/mcp"
	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func startAGYTaskContextDaemon(t *testing.T) (*cliMockDaemon, func(string, string)) {
	t.Helper()
	const ptyID, tabID = "pty-agy", "tab-agy"
	var live atomic.Pointer[protocol.PTYSession]
	var revision uint64
	selectConversation := func(conversationID, taskID string) {
		revision++
		live.Store(&protocol.PTYSession{
			ID: ptyID, TabID: tabID, TaskID: taskID, Status: protocol.PTYRunning,
			Activity: &protocol.PTYActivity{
				ForegroundProvider:  protocol.AgentAntigravity,
				ForegroundSessionID: conversationID,
				AGYContext: &protocol.AGYActivityContext{
					PID: 42, Revision: revision, ConversationID: conversationID,
				},
			},
		})
	}
	selectConversation("conv-a", "task-a")
	md := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, _ []byte) {
		switch r.URL.Path {
		case protocol.PathHealth:
			testutil.WriteJSON(w, http.StatusOK, protocol.HealthResponse{LeadOwnershipSupported: true})
		case protocol.PathPTYSessions + "/" + ptyID:
			testutil.WriteJSON(w, http.StatusOK, live.Load())
		case protocol.PathTasks + "/task-a", protocol.PathTasks + "/task-b", protocol.PathTasks + "/explicit":
			taskID := strings.TrimPrefix(r.URL.Path, protocol.PathTasks+"/")
			testutil.WriteJSON(w, http.StatusOK, protocol.TaskSnapshot{Task: protocol.Task{ID: taskID}})
		case protocol.PathTasks:
			testutil.WriteJSON(w, http.StatusCreated, protocol.CreateTaskResponse{Task: protocol.Task{ID: "created"}})
		default:
			testutil.WriteJSON(w, http.StatusNotFound, protocol.ErrorEnvelope{Error: protocol.NewError(protocol.ErrNotFound, r.URL.Path)})
		}
	})
	t.Setenv("SWARX_SOCKET", md.sock)
	t.Setenv("SWARX_PTY_SESSION_ID", ptyID)
	t.Setenv("SWARX_TAB_ID", tabID)
	t.Setenv("SWARX_TASK_ID", "task-a")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-a")
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", "")
	return md, selectConversation
}

func TestHostedAGYCLIImplicitTaskFollowsConversation(t *testing.T) {
	md, selectConversation := startAGYTaskContextDaemon(t)
	selectConversation("conv-b", "task-b")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-b")
	snap := runAppJSON[protocol.TaskSnapshot](t, md.sock, "--json", "status")
	if snap.Task.ID != "task-b" {
		t.Fatalf("implicit status reached %q, want task-b", snap.Task.ID)
	}
	runAppOK(t, md.sock, "--json", "create", "--title", "Reuse B", "--goal", "Continue the current conversation")
	if req := md.Last(); req.Path != protocol.PathTasks || req.Body["reuse_task_id"] != "task-b" {
		t.Fatalf("implicit create request did not reuse task-b: %+v", req)
	}
	requestCount := md.Count()
	runAppErr(t, md.sock, protocol.ErrConflict, "--json", "--socket", md.sock+".other", "status")
	if md.Count() != requestCount {
		t.Fatal("implicitly looking up a task on another socket contacted the original daemon")
	}

	selectConversation("conv-new", "")
	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "conv-new")
	runAppOK(t, md.sock, "--json", "create", "--title", "New", "--goal", "Start a task", "--lead-agent", "agy")
	if req := md.Last(); req.Path != protocol.PathTasks || req.Body["reuse_task_id"] != nil {
		t.Fatalf("new conversation inherited a task: %+v", req)
	}

	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", `{"tool":{"conversationId":"conv-a"}}`)
	runAppErr(t, md.sock, protocol.ErrInvalidArgument, "--json", "create", "--title", "Rejected", "--goal", "Do not bind", "--lead-agent", "agy")
	if req := md.Last(); req.Path != protocol.PathPTYSessions+"/pty-agy" {
		t.Fatalf("contradictory metadata reached create: %+v", req)
	}

	t.Setenv("ANTIGRAVITY_CONVERSATION_ID", "")
	t.Setenv("ANTIGRAVITY_SOURCE_METADATA", "")
	runAppErr(t, md.sock, protocol.ErrInvalidArgument, "--json", "status")
	if req := md.Last(); req.Path != protocol.PathPTYSessions+"/pty-agy" {
		t.Fatalf("missing metadata used a default task: %+v", req)
	}
	snap = runAppJSON[protocol.TaskSnapshot](t, md.sock, "--json", "status", "--task", "explicit")
	if snap.Task.ID != "explicit" {
		t.Fatalf("explicit status reached %q", snap.Task.ID)
	}
}

func TestHostedAGYMCPEachToolCallUsesItsOwnMetadata(t *testing.T) {
	md, selectConversation := startAGYTaskContextDaemon(t)
	peer := testutil.StartRPC[mcp.Response](t, func(ctx context.Context, stdin io.Reader, stdout io.Writer) error {
		app, _, stderr := newTestApp(md.sock, stdin)
		app.Stdout = stdout
		if code := app.Run(ctx, []string{"mcp", "--lead-agent", "agy"}); code != 0 {
			return fmt.Errorf("mcp exited %d: %s", code, stderr)
		}
		return nil
	}, 2*time.Second)
	t.Cleanup(peer.Close)

	peer.Send(map[string]any{"jsonrpc": "2.0", "id": 0, "method": "tools/list"})
	list := peer.Receive()
	if list.Error != nil {
		t.Fatalf("tools/list failed: %+v", list.Error)
	}
	schema, err := json.Marshal(list.Result)
	testutil.NoError(t, err, "encode tools")
	var tools struct {
		Tools []struct {
			Name        string `json:"name"`
			InputSchema struct {
				Required []string `json:"required"`
			} `json:"inputSchema"`
		} `json:"tools"`
	}
	testutil.NoError(t, json.Unmarshal(schema, &tools), "decode tools")
	for _, tool := range tools.Tools {
		for _, field := range tool.InputSchema.Required {
			if field == "task_id" {
				t.Fatalf("hosted tool %s advertises task_id as required", tool.Name)
			}
		}
	}

	var requestID int
	callTool := func(name string, args, meta map[string]any) mcp.CallToolResult {
		t.Helper()
		requestID++
		params := map[string]any{"name": name, "arguments": args}
		if meta != nil {
			params["_meta"] = meta
		}
		peer.Send(map[string]any{"jsonrpc": "2.0", "id": requestID, "method": "tools/call", "params": params})
		reply := peer.Receive()
		if reply.Error != nil {
			t.Fatalf("unexpected tools/call error for %s: %+v", name, reply.Error)
		}
		raw, err := json.Marshal(reply.Result)
		testutil.NoError(t, err, "encode tool result")
		var result mcp.CallToolResult
		testutil.NoError(t, json.Unmarshal(raw, &result), "decode tool result")
		return result
	}
	meta := func(id string) map[string]any { return map[string]any{"antigravity.google/root_conversation_id": id} }

	if res := callTool("swarm_status", nil, meta("conv-a")); res.IsError || md.Last().Path != protocol.PathTasks+"/task-a" {
		t.Fatalf("first call did not reach task-a: %+v", res)
	}
	selectConversation("conv-b", "task-b")
	if res := callTool("swarm_status", nil, meta("conv-b")); res.IsError || md.Last().Path != protocol.PathTasks+"/task-b" {
		t.Fatalf("same server did not switch to task-b: %+v", res)
	}
	if res := callTool("swarm_status", nil, nil); !res.IsError || md.Last().Path != protocol.PathPTYSessions+"/pty-agy" {
		t.Fatalf("metadata-free call inherited identity: %+v", res)
	}
	if res := callTool("swarm_status", nil, meta("conv-a")); !res.IsError || md.Last().Path != protocol.PathPTYSessions+"/pty-agy" {
		t.Fatalf("old conversation reached a task: %+v", res)
	}
	if res := callTool("swarm_status", map[string]any{"task_id": "explicit"}, nil); res.IsError || md.Last().Path != protocol.PathTasks+"/explicit" {
		t.Fatalf("explicit call did not reach its target: %+v", res)
	}
	if res := callTool("swarm_create_task", map[string]any{"title": "Reuse B", "goal": "Continue B"}, meta("conv-b")); res.IsError {
		t.Fatalf("create failed: %+v", res)
	}
	req := md.Last()
	var evidence protocol.ManagedSession
	testutil.NoError(t, json.Unmarshal([]byte(req.Headers.Get(protocol.HeaderManagedSession)), &evidence), "decode managed evidence")
	if req.Path != protocol.PathTasks || req.Body["reuse_task_id"] != "task-b" || evidence.AGYID != "conv-b" || evidence.TaskID != "" {
		t.Fatalf("create reused a startup identity: body=%+v evidence=%+v", req.Body, evidence)
	}
}
