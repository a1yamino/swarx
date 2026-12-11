package main

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func TestPostReviewCLIForwardsWorkerIdentityAndEvidence(t *testing.T) {
	const token = "review-cli-test-worker-token"
	t.Setenv(client.EnvWorkerToken, token)
	type received struct {
		workerID, token string
		post            protocol.PostMessageRequest
	}
	requests := make(chan received, 2)
	daemon := startCLIMockDaemon(t, func(w http.ResponseWriter, r *http.Request, body []byte) {
		if r.Method == http.MethodGet && r.URL.Path == protocol.PathHealth {
			testutil.WriteJSON(w, http.StatusOK, protocol.HealthResponse{AssignmentWorkflowSupported: true, ReviewCheckpointSupported: true})
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/tasks/task-1/board" {
			http.NotFound(w, r)
			return
		}
		got := received{workerID: r.Header.Get(client.HeaderWorkerID), token: r.Header.Get(client.HeaderWorkerToken)}
		if err := json.Unmarshal(body, &got.post); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		requests <- got
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(protocol.PostMessageResponse{Post: protocol.BoardPost{Seq: 18}})
	})
	run := func(args ...string) received {
		t.Helper()
		app, _, stderr := newTestApp(daemon.sock, nil)
		if code := app.Run(context.Background(), append([]string{"--no-auto-start", "post", "--task", "task-1", "--body", "exercised the malformed input path"}, args...)); code != 0 {
			t.Fatalf("post failed: %d %s", code, stderr)
		}
		return <-requests
	}
	review := run("--author", "worker-7", "--assignment-seq", "17", "--review-seq", "19", "--result", "pass")
	if review.workerID != "worker-7" || review.token != token || review.post.AssignmentSeq != 17 || review.post.ReviewSeq != 19 || review.post.Result != protocol.VerifyPass || review.post.Body != "exercised the malformed input path" {
		t.Fatalf("CLI did not forward the review verdict and worker authentication: %+v, worker=%q, has token=%t", review.post, review.workerID, review.token != "")
	}
	note := run()
	if note.workerID != "" || note.token != "" || note.post.AssignmentSeq != 0 || note.post.ReviewSeq != 0 || note.post.Result != "" {
		t.Fatalf("ordinary post acquired review fields or worker authentication: %+v, worker=%q, has token=%t", note.post, note.workerID, note.token != "")
	}
}
