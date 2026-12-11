package fakeacp_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakeacp"
)

func buildFakeACPBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "fakeacp-bin")
	cmd := exec.Command("go", "build", "-o", binPath, "./cmd/fakeacp")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build fakeacp binary: %v\n%s", err, string(out))
	}
	return binPath
}

func TestScenarioQuotaExhaustedOnConfiguredTurn(t *testing.T) {
	srv := fakeacp.NewServer(fakeacp.Config{
		Dialect:   fakeacp.DialectAntigravity,
		Scenario:  fakeacp.ScenarioQuotaExhausted,
		QuotaTurn: 2,
	})
	driver := acp.NewACPDriver(acp.NewAntigravityAdapter(acp.AntigravityOptions{}), acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
		return fakeacp.NewPipeTransport(srv), nil
	}))
	sess, err := driver.Open(context.Background(), acp.SessionSpec{WorkerID: "w-test", Cwd: t.TempDir()})
	testutil.NoError(t, err, "Open")
	defer sess.Close()

	r1, err := sess.Prompt(context.Background(), "step 1")
	if err != nil || !strings.Contains(r1.Text, "PARTIAL_PROGRESS") {
		t.Fatalf("expected turn 1 partial progress, got res=%+v err=%v", r1, err)
	}
	if _, err := sess.Prompt(context.Background(), "step 2"); !acp.IsQuotaExhausted(err) || !protocol.IsCode(err, protocol.ErrQuotaExhausted) {
		t.Fatalf("expected turn 2 quota_exhausted, got %v", err)
	}
}

func TestStdioSpawnableCrossProcessSessionLoad(t *testing.T) {
	binPath := buildFakeACPBinary(t)
	ctx := context.Background()
	cwd := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "cfg.json")
	cfgBytes, err := json.Marshal(fakeacp.Config{
		Dialect:   fakeacp.DialectAntigravity,
		Scenario:  fakeacp.ScenarioNormalFix,
		StateFile: filepath.Join(t.TempDir(), "sessions.json"),
	})
	testutil.NoError(t, err, "marshal config")
	testutil.NoError(t, os.WriteFile(cfgPath, cfgBytes, 0o644), "write config")

	driver := acp.NewACPDriver(acp.NewCustomAdapter(acp.CustomAdapterConfig{
		Name: "fakeacp-stdio", Binary: binPath, Args: []string{"--config", cfgPath}, ThoughtConfigID: "thought_level",
	}))

	sess1, err := driver.Open(ctx, acp.SessionSpec{WorkerID: "w-stdio", Cwd: cwd, Model: "gemini-flash", Thinking: "high"})
	testutil.NoError(t, err, "Process 1 Open")
	nativeSID := sess1.NativeSessionID()
	_, err = sess1.Prompt(ctx, "STDIO_TOKEN_9942")
	testutil.NoError(t, err, "Process 1 Prompt")
	testutil.NoError(t, sess1.Close(), "Process 1 Close")
	<-sess1.Done()

	sess2, err := driver.Open(ctx, acp.SessionSpec{WorkerID: "w-stdio", Cwd: cwd, ResumeSessionID: nativeSID})
	testutil.NoError(t, err, "Process 2 Open (session/load)")
	defer sess2.Close()

	res, err := sess2.Prompt(ctx, "recall saved token")
	testutil.NoError(t, err, "Process 2 Prompt")
	if !strings.Contains(res.Text, "STDIO_TOKEN_9942") || !strings.Contains(res.Text, "[model=gemini-flash]") {
		t.Fatalf("expected Process 2 to recall token and model, got %q", res.Text)
	}
}

func TestStdioSpawnablePermissionBlockAndConcurrentWorker(t *testing.T) {
	binPath := buildFakeACPBinary(t)
	ctx := context.Background()
	cwd := t.TempDir()

	reg := acp.NewRegistry()
	_ = reg.Register(acp.NewACPDriver(acp.NewCustomAdapter(acp.CustomAdapterConfig{
		Name: "fake-perm", Binary: binPath,
		Args: []string{"--scenario=permission_block", "--dialect=codex", "--permission-cmd=git push origin main"},
	})))
	_ = reg.Register(acp.NewACPDriver(acp.NewCustomAdapter(acp.CustomAdapterConfig{
		Name: "fake-fast", Binary: binPath,
		Args: []string{"--scenario=normal_fix", "--dialect=antigravity"},
	})))

	pool := acp.NewClientPool(reg)
	defer pool.CloseAll()

	permCh := make(chan acp.PermissionPrompt, 1)
	unblockCh := make(chan acp.PermissionResolution, 1)

	sessPerm, err := pool.Open(ctx, "fake-perm", acp.SessionSpec{
		WorkerID: "w-perm", Cwd: cwd,
		OnPermission: func(pctx context.Context, req acp.PermissionPrompt) (acp.PermissionResolution, error) {
			permCh <- req
			select {
			case res := <-unblockCh:
				return res, nil
			case <-pctx.Done():
				return acp.PermissionResolution{Outcome: acp.PermissionCancelled}, pctx.Err()
			}
		},
	})
	testutil.NoError(t, err, "Open fake-perm")
	sessFast, err := pool.Open(ctx, "fake-fast", acp.SessionSpec{WorkerID: "w-fast", Cwd: cwd})
	testutil.NoError(t, err, "Open fake-fast")

	donePerm := make(chan acp.PromptResult, 1)
	go func() {
		res, _ := sessPerm.Prompt(ctx, "push commit")
		donePerm <- res
	}()

	select {
	case req := <-permCh:
		if req.Normalized.Command != "git push origin main" {
			t.Fatalf("unexpected stdio permission command: %+v", req.Normalized)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stdio RequestPermission")
	}

	resFast, err := sessFast.Prompt(ctx, "run independent work")
	if err != nil || !strings.Contains(resFast.Text, "FIX_APPLIED") {
		t.Fatalf("concurrent stdio worker failed: res=%+v err=%v", resFast, err)
	}

	unblockCh <- acp.PermissionResolution{Outcome: acp.PermissionAllowOnce}
	select {
	case res := <-donePerm:
		if !strings.Contains(res.Text, "PERMISSION_ALLOWED: allow_once") {
			t.Fatalf("unexpected permission worker result: %+v", res)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stdio permission worker")
	}
}
