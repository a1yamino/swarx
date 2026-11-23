package daemon

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func TestDaemonLatestVerificationControlsLeadMerge(t *testing.T) {
	for _, mode := range []string{"live_report", "legacy_record_after_restart"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			srv, lead, repoDir := startTestDaemon(t, nil)
			initGitRepo(t, repoDir)

			task, err := lead.CreateTask(ctx, protocol.CreateTaskRequest{
				WorkspacePath: repoDir, Title: "Review current verdict", Goal: "Merge only approved changes",
				LeadAgent: protocol.AgentAntigravity, WorktreeMode: protocol.WorktreeOn,
			})
			if err != nil {
				t.Fatal(err)
			}
			taskID := task.Task.ID
			spawn := func(name string, role protocol.WorkerRole, worktree protocol.WorktreeMode) protocol.Worker {
				t.Helper()
				resp, err := lead.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
					Name: name, Role: role, ProfileID: "self", Brief: name, Worktree: worktree,
				})
				if err != nil {
					t.Fatal(err)
				}
				return resp.Worker
			}
			workerClient := func(worker protocol.Worker) *client.Client {
				t.Helper()
				token, ok := srv.Coordinator().WorkerToken(worker.ID)
				if !ok {
					t.Fatalf("expected token for %s", worker.Name)
				}
				cli := client.New(client.Options{
					SocketPath: srv.SocketPath(), DisableAutoStart: true, WorkerID: worker.ID, WorkerToken: token,
				})
				t.Cleanup(func() { _ = cli.Close() })
				return cli
			}
			head := func() string {
				t.Helper()
				cmd := exec.Command("git", "rev-parse", "HEAD")
				cmd.Dir = repoDir
				out, err := cmd.Output()
				if err != nil {
					t.Fatal(err)
				}
				return strings.TrimSpace(string(out))
			}
			base := head()
			verifier := spawn("verifier", protocol.RoleVerifier, protocol.WorktreeOff)
			verify := workerClient(verifier)
			fixer := spawn("fixer", protocol.RoleFixer, protocol.WorktreeOn)
			author := workerClient(fixer)

			const filename = "verified.txt"
			const contents = "verified work\n"
			if err := os.WriteFile(filepath.Join(fixer.WorktreePath, filename), []byte(contents), 0o644); err != nil {
				t.Fatal(err)
			}
			sub, err := author.SubmitVerify(ctx, taskID, protocol.SubmitVerifyRequest{Summary: "add verified file"})
			if err != nil || sub.RefSHA == "" {
				t.Fatalf("submit: %+v (%v)", sub, err)
			}
			report := func(result protocol.VerifyResult) *protocol.ReportVerifyResponse {
				t.Helper()
				resp, err := verify.ReportVerify(ctx, taskID, protocol.ReportVerifyRequest{
					TargetID: fixer.ID, RefSHA: sub.RefSHA, Result: result, Summary: string(result),
				})
				if err != nil {
					t.Fatal(err)
				}
				return resp
			}
			if pass := report(protocol.VerifyPass); pass.TaskStatus != protocol.TaskWaitingMerge {
				t.Fatalf("first pass should wait for merge authorization: %+v", pass)
			}

			if mode == "legacy_record_after_restart" {
				// Older versions recorded the failure while retaining the prior approval and merge pause.
				if _, err := srv.store.AppendBoardPost(ctx, protocol.BoardPost{
					TaskID: taskID, Kind: protocol.PostVerifyFail, RefSHA: sub.RefSHA, AuthorID: verifier.Name,
					Recipients: []string{fixer.Name}, Body: "later check failed",
					Metadata: map[string]any{"target_worker_id": fixer.ID, "target_worker_name": fixer.Name},
				}); err != nil {
					t.Fatal(err)
				}
				cfg := srv.cfg
				if err := srv.Shutdown(ctx); err != nil {
					t.Fatal(err)
				}
				srv, err = NewServer(cfg)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = srv.Shutdown(ctx) })
				if err := srv.Start(ctx); err != nil {
					t.Fatal(err)
				}
			} else if fail := report(protocol.VerifyFail); fail.Post.Kind != protocol.PostVerifyFail {
				t.Fatalf("expected recorded failure: %+v", fail)
			}

			authorization := httptest.NewRecorder()
			path := protocol.PathTasks + "/" + taskID + "/merge-authorization"
			req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"allow_lead_merge":true}`))
			srv.Handler().ServeHTTP(authorization, req)
			if authorization.Code != http.StatusOK {
				t.Fatalf("authorize lead: %d %s", authorization.Code, authorization.Body)
			}
			merge, err := lead.Merge(ctx, taskID, protocol.MergeRequest{
				WorkerID: fixer.ID, ExpectedSHA: sub.RefSHA, Actor: protocol.MemberLead,
			})
			if !protocol.IsCode(err, protocol.ErrConflict) {
				t.Fatalf("lead merge after later failure should be rejected: %+v (%v)", merge, err)
			}
			if got := head(); got != base {
				t.Fatalf("rejected merge changed HEAD from %s to %s", base, got)
			}
			if _, err := os.Stat(filepath.Join(repoDir, filename)); !os.IsNotExist(err) {
				t.Fatalf("rejected commit affected main workspace: %v", err)
			}
			updated, err := srv.store.GetWorker(ctx, fixer.ID)
			if err != nil || updated.VerifiedSHA != "" {
				t.Fatalf("rejected SHA still marks worker verified: %+v (%v)", updated, err)
			}
			inbox, err := lead.Inbox(ctx, taskID, protocol.MemberLead)
			if err != nil || len(inbox.WaitingMerge) != 0 {
				t.Fatalf("outdated merge pause remains: %+v (%v)", inbox, err)
			}
			snapshot, err := lead.GetTask(ctx, taskID)
			if err != nil || snapshot.Task.Status != protocol.TaskActive {
				t.Fatalf("task should be active for rework: %+v (%v)", snapshot, err)
			}
			if mode == "legacy_record_after_restart" {
				// A new verdict can be submitted after reopening the verifier session.
				// The rejected SHA is the only prior actionable event for the lead.
				wait, err := lead.Wait(ctx, taskID, protocol.WaitRequest{TimeoutSeconds: 1})
				if err != nil || wait.Event.Type != protocol.EventHeartbeat {
					t.Fatalf("restart resurfaced the rejected verification: %+v (%v)", wait, err)
				}
				return
			}
			if pass := report(protocol.VerifyPass); pass.TaskStatus != protocol.TaskActive {
				t.Fatalf("new pass for the same SHA should merge: %+v", pass)
			}
			got, err := os.ReadFile(filepath.Join(repoDir, filename))
			if err != nil || string(got) != contents {
				t.Fatalf("new pass did not merge the verified work: %q (%v)", got, err)
			}
		})
	}
}
