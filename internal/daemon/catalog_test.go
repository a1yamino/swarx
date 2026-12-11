package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakeacp"
	sdk "github.com/coder/acp-go-sdk"
)

func TestCatalogDiscoveryAndDirectWorker(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var probes atomic.Int32
	var authFailed atomic.Bool
	turns := make(chan *fakeacp.TurnContext, 4)
	sessions := fakeacp.NewSessionStore("")
	reg := acp.NewRegistry()
	err := reg.Register(acp.NewACPDriver(acp.NewCodexAdapter(acp.CodexOptions{}), acp.WithTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		if spec.WorkerID == "" {
			probes.Add(1)
			if authFailed.Load() {
				return nil, protocol.NewError(protocol.ErrUnauthorized, "private driver diagnostic")
			}
		}
		fake := fakeacp.NewServerWithStore(fakeacp.Config{Dialect: fakeacp.DialectCodex, OnTurn: func(_ context.Context, turn *fakeacp.TurnContext) (sdk.PromptResponse, error) {
			turns <- turn
			return sdk.PromptResponse{StopReason: sdk.StopReasonEndTurn}, nil
		}}, sessions)
		return fakeacp.NewPipeTransport(fake), nil
	})))
	testutil.NoError(t, err)
	srv, cli, repo := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.LookPath = fakeLookPath(map[string]string{"codex": "codex", "codex-acp": "codex-acp", "pi": "pi", "pi-acp": "pi-acp"})
	})
	list := protocol.ListProfilesRequest{WorkspacePath: repo, LeadAgent: "agy", IncludeDetect: true}
	if _, err := cli.ListProfiles(ctx, list); err != nil || probes.Load() != 0 {
		t.Fatalf("passive lookup launched ACP: %d (%v)", probes.Load(), err)
	}
	list.IncludeModels = true
	var wg sync.WaitGroup
	for range 6 {
		wg.Go(func() {
			result, err := cli.ListProfiles(ctx, list)
			if err != nil {
				t.Error(err)
				return
			}
			if len(result.Catalogs) != 2 || result.Catalogs[1].DefaultModel != "gpt-5-codex" || len(result.Catalogs[1].Models) != 3 || result.Catalogs[1].DefaultThinking != "medium" {
				t.Errorf("unexpected discovery %+v", result.Catalogs)
			}
		})
	}
	wg.Wait()
	if probes.Load() != 1 || len(turns) != 0 {
		t.Fatalf("discovery made %d probes, %d prompts", probes.Load(), len(turns))
	}
	stored, ok, err := srv.Coordinator().Store().ModelCatalog(ctx, repo, "codex")
	if !ok || err != nil || stored.DefaultModel != "gpt-5-codex" {
		t.Fatalf("missing persistent catalog: %+v %v", stored, err)
	}
	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{WorkspacePath: repo, Title: "catalog", LeadAgent: "agy", WorktreeMode: protocol.WorktreeOff})
	testutil.NoError(t, err)
	req := protocol.SpawnWorkerRequest{Name: "direct", Agent: "codex", Model: "o4-mini", Thinking: "high", Brief: "inspect"}
	w, err := cli.SpawnWorker(ctx, task.Task.ID, req)
	testutil.NoError(t, err)
	wantTurn := func(model, effort string) {
		t.Helper()
		select {
		case turn := <-turns:
			if turn.Config["model"] != model || turn.Config["reasoning_effort"] != effort {
				t.Fatalf("at prompt: %+v", turn.Config)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	wantTurn("o4-mini", "high")
	if w.Worker.ProfileID != "" || w.Worker.Model != "o4-mini" || w.Worker.Thinking != "high" {
		t.Fatalf("lost direct selection %+v", w.Worker)
	}
	if _, err := cli.RetryWorker(ctx, task.Task.ID, w.Worker.ID, protocol.RetryWorkerRequest{}); err != nil {
		t.Fatal(err)
	}
	wantTurn("o4-mini", "high")
	for _, path := range []string{filepath.Join(repo, ".swarx", "profiles.yaml"), filepath.Join(srv.cfg.ConfigDir, "profiles.yaml")} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("unexpected preset at %s: %v", path, err)
		}
	}
	authFailed.Store(true)
	list.Refresh = true
	result, err := cli.ListProfiles(ctx, list)
	if err != nil || result.Catalogs[1].Error != "driver authentication required; log in and retry with --refresh" || len(result.Catalogs[1].Models) > 0 {
		t.Fatalf("stale models or leaked diagnostic: %+v %v", result, err)
	}
	authFailed.Store(false)
	if _, err = cli.ListProfiles(ctx, list); err != nil {
		t.Fatal(err)
	}
	if _, err = cli.SetProfile(ctx, protocol.SetProfileRequest{Scope: "repo", WorkspacePath: repo, ID: "allowed", Agent: "codex", Model: "gpt-5.4-codex", Thinking: "medium"}); err != nil {
		t.Fatal(err)
	}
	if _, err = cli.AllowProfiles(ctx, protocol.AllowProfilesRequest{WorkspacePath: repo, AllowProfiles: []string{"allowed"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := cli.RetryWorker(ctx, task.Task.ID, w.Worker.ID, protocol.RetryWorkerRequest{}); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("retry after narrowing: %v", err)
	}
	narrowed, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{TaskID: task.Task.ID, WorkspacePath: t.TempDir(), LeadAgent: "pi", IncludeModels: true})
	if err != nil || len(narrowed.Catalogs) != 1 || len(narrowed.Catalogs[0].Models) != 1 || narrowed.Catalogs[0].Models[0].ID != "gpt-5.4-codex" {
		t.Fatalf("catalog escaped task context: %+v %v", narrowed, err)
	}
	if _, err = cli.SpawnWorker(ctx, task.Task.ID, req); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("forbidden combination accepted: %v", err)
	}
	req.Name, req.Model, req.Thinking = "permitted", "gpt-5.4-codex", "medium"
	allowed, err := cli.SpawnWorker(ctx, task.Task.ID, req)
	if err != nil || allowed.Worker.ProfileID != "allowed" {
		t.Fatalf("expected authorized preset: %+v %v", allowed, err)
	}
	wantTurn("gpt-5.4-codex", "medium")
}
