package daemon

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestSharedVerificationUsesSpawnInputs(t *testing.T) {
	ctx := t.Context()
	srv, cli, repo := startTestDaemon(t, nil)
	initGitRepo(t, repo)
	write := func(name, data string) {
		t.Helper()
		file := filepath.Join(repo, name)
		if err := os.MkdirAll(filepath.Dir(file), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	write("src/logic.go", "first version")
	write("deps/[lib]:1", "input")
	write(".gitignore", "deps/\n")
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "shared verification", LeadAgent: "agy", WorktreeMode: protocol.WorktreeOff})
	if err != nil {
		t.Fatal(err)
	}
	id := task.Task.ID
	spawn := func(name string, role protocol.WorkerRole, paths []string) protocol.Worker {
		t.Helper()
		resp, err := cli.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{Name: name, Role: role, ProfileID: "self", VerifyPaths: paths})
		if err != nil {
			t.Fatal(err)
		}
		return resp.Worker
	}
	if _, err := cli.SpawnWorker(ctx, id, protocol.SpawnWorkerRequest{Name: "outside", ProfileID: "self", VerifyPaths: []string{"../other"}}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected invalid relative input: %v", err)
	}
	fixer := spawn("fixer", protocol.RoleFixer, []string{"src", "deps/[lib]:1", "future"})
	verifier := spawn("review", protocol.RoleVerifier, nil)
	submit := func() *protocol.SubmitVerifyResponse {
		t.Helper()
		r, err := cli.SubmitVerify(ctx, id, protocol.SubmitVerifyRequest{WorkerID: fixer.ID, Summary: "check", SamplePaths: []string{"qa/screen.png"}})
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(r.RefSHA, "scope:") {
			t.Fatalf("unexpected scoped anchor %q", r.RefSHA)
		}
		return r
	}
	verify := func(r *protocol.SubmitVerifyResponse, want protocol.ErrorCode) {
		t.Helper()
		_, err := cli.ReportVerify(ctx, id, protocol.ReportVerifyRequest{VerifierID: verifier.ID, TargetID: fixer.ID, RefSHA: r.RefSHA, SubmitPostSeq: r.Post.Seq, Result: protocol.VerifyPass})
		if want != "" && !protocol.IsCode(err, want) || want == "" && err != nil {
			t.Fatalf("expected %s, got %v", want, err)
		}
	}
	r := submit()
	write("qa/screen.png", "independent")
	write("src-other/logic.go", "another member")
	write("deps/l:1", "literal pathspec decoy")
	runGitInDir(t, repo, "add", "src-other")
	runGitInDir(t, repo, "commit", "-m", "unrelated scoped verification fixture")
	verify(r, "")
	write("src/logic.go", "second version")
	verify(r, protocol.ErrSHADrift)
	r = submit()
	write("deps/[lib]:1", "changed ignored dependency")
	verify(r, protocol.ErrSHADrift)
	r = submit()
	write("future/nested/file", "newly present")
	verify(r, protocol.ErrSHADrift)
	// Reconstruct the worker after retry. General messages cannot replace its spawn brief.
	if _, err := cli.PostMessage(ctx, id, protocol.PostMessageRequest{Kind: protocol.PostBrief, Recipients: []string{"fixer"}, Body: "follow-up", Metadata: map[string]any{"verify_paths": []string{"other"}}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.RetryWorker(ctx, id, fixer.ID, protocol.RetryWorkerRequest{}); err != nil {
		t.Fatal(err)
	}
	paths, err := srv.Coordinator().Store().WorkerVerifyPaths(ctx, id, fixer.ID)
	if err != nil || !slices.Equal(paths, []string{"deps/[lib]:1", "future", "src"}) {
		t.Fatalf("retry lost assignment: %q, %v", paths, err)
	}
	r = submit()
	write("future/nested/file", "changed after retry")
	verify(r, protocol.ErrSHADrift)
}
