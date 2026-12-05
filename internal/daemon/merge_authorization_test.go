package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func TestTaskMergeAuthorizationCanBeChangedWithoutAMerge(t *testing.T) {
	srv, cli, repoDir := startTestDaemon(t, nil)
	ctx := context.Background()
	created, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repoDir, LeadAgent: protocol.AgentAntigravity, Title: "Review", Goal: "Check the review workflow",
	})
	testutil.NoError(t, err)
	taskID := created.Task.ID
	update := func(body string, worker bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, protocol.PathTasks+"/"+taskID+"/merge-authorization", strings.NewReader(body))
		if worker {
			req.Header.Set(headerWorkerID, "worker")
		}
		resp := httptest.NewRecorder()
		srv.Handler().ServeHTTP(resp, req)
		return resp
	}
	if resp := update(`{"allow_lead_merge":true}`, true); resp.Code != http.StatusForbidden {
		t.Fatalf("worker authorization status %d, want %d", resp.Code, http.StatusForbidden)
	}
	if resp := update(`{}`, false); resp.Code != http.StatusBadRequest {
		t.Fatalf("missing authorization status %d, want %d", resp.Code, http.StatusBadRequest)
	}
	for _, item := range []struct {
		body string
		want bool
	}{
		{`{"allow_lead_merge":true}`, true},
		{`{"allow_lead_merge":false}`, false},
	} {
		resp := update(item.body, false)
		var task protocol.Task
		if err := json.Unmarshal(resp.Body.Bytes(), &task); err != nil || resp.Code != http.StatusOK || task.AllowLeadMerge != item.want {
			t.Fatalf("update authorization to %v returned %d, %s (%v)", item.want, resp.Code, resp.Body.String(), err)
		}
		snap, err := cli.GetTask(ctx, taskID)
		if err != nil || snap.Task.AllowLeadMerge != item.want || snap.Task.Status != protocol.TaskActive {
			t.Fatalf("snapshot not updated independently of merging: %+v (%v)", snap, err)
		}
	}
}
