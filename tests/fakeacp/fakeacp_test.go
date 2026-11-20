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

	"github.com/a1yamino/open-swarm/internal/acp"
	"github.com/a1yamino/open-swarm/internal/protocol"
	"github.com/a1yamino/open-swarm/tests/fakeacp"
)

func buildFakeACPBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "fakeacp-bin")
	cmd := exec.Command("go", "build", "-o", binPath, "./cmd/fakeacp")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("build fakeacp binary: %v\n%s", err, string(out))
	}
	return binPath
}

func openInProcess(t *testing.T, cfg fakeacp.Config, spec acp.SessionSpec) (*fakeacp.Server, acp.Session) {
	t.Helper()
	srv := fakeacp.NewServer(cfg)
	var adapter acp.Adapter
	if cfg.Dialect == fakeacp.DialectCodex {
		adapter = acp.NewCodexAdapter(acp.CodexOptions{})
	} else {
		adapter = acp.NewAntigravityAdapter(acp.AntigravityOptions{})
	}
	driver := acp.NewACPDriver(adapter, acp.WithTransportFactory(func(context.Context, acp.SessionSpec) (acp.Transport, error) {
		return fakeacp.NewPipeTransport(srv), nil
	}))
	if spec.Cwd == "" {
		spec.Cwd = t.TempDir()
	}
	if spec.WorkerID == "" {
		spec.WorkerID = "w-test"
	}
	sess, err := driver.Open(context.Background(), spec)
	if err != nil {
		t.Fatalf("Open in-process fakeacp: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	return srv, sess
}

func TestScenarioNormalFixAppliesFileEdits(t *testing.T) {
	cwd := t.TempDir()
	_, sess := openInProcess(t, fakeacp.Config{
		Dialect:  fakeacp.DialectAntigravity,
		Scenario: fakeacp.ScenarioNormalFix,
		FileEdits: map[string]string{
			"exporter.go": "package csvexport\n// fixed by fakeacp\n",
		},
	}, acp.SessionSpec{Cwd: cwd})

	res, err := sess.Prompt(context.Background(), "fix exporter.go")
	if err != nil {
		t.Fatalf("Prompt: %v", err)
	}
	if !strings.Contains(res.Text, "FIX_APPLIED") {
		t.Fatalf("unexpected response: %+v", res)
	}
	got, err := os.ReadFile(filepath.Join(cwd, "exporter.go"))
	if err != nil || !strings.Contains(string(got), "fixed by fakeacp") {
		t.Fatalf("expected file edit written to cwd, got %q err=%v", string(got), err)
	}
}

func TestScenarioVerifyFailThenPass(t *testing.T) {
	_, sess := openInProcess(t, fakeacp.Config{
		Dialect:    fakeacp.DialectCodex,
		Scenario:   fakeacp.ScenarioVerifyFailThenPass,
		FailRounds: 1,
	}, acp.SessionSpec{})

	r1, err := sess.Prompt(context.Background(), "verify sha=aaa")
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if !strings.Contains(r1.Text, "VERIFY_FAIL") || !strings.Contains(r1.Text, "@fixer") {
		t.Fatalf("expected turn 1 verify failure with @fixer wakeup, got %q", r1.Text)
	}

	r2, err := sess.Prompt(context.Background(), "verify sha=bbb")
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if !strings.Contains(r2.Text, "VERIFY_PASS") {
		t.Fatalf("expected turn 2 verify pass, got %q", r2.Text)
	}
}

func TestScenarioReworkEscalationAfterThreeFailures(t *testing.T) {
	_, sess := openInProcess(t, fakeacp.Config{
		Dialect:    fakeacp.DialectCodex,
		Scenario:   fakeacp.ScenarioReworkEscalation,
		FailRounds: 3,
	}, acp.SessionSpec{})

	for round := 1; round <= 3; round++ {
		res, err := sess.Prompt(context.Background(), "verify round")
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if !strings.Contains(res.Text, "VERIFY_FAIL") {
			t.Fatalf("round %d expected VERIFY_FAIL, got %q", round, res.Text)
		}
		if round < 3 && strings.Contains(res.Text, "REWORK_ESCALATED") {
			t.Fatalf("round %d escalated prematurely: %q", round, res.Text)
		}
		if round == 3 && !strings.Contains(res.Text, "REWORK_ESCALATED") {
			t.Fatalf("round 3 expected REWORK_ESCALATED, got %q", res.Text)
		}
	}
}

func TestScenarioClarificationRoundTrip(t *testing.T) {
	_, sess := openInProcess(t, fakeacp.Config{
		Dialect:               fakeacp.DialectAntigravity,
		Scenario:              fakeacp.ScenarioClarification,
		ClarificationQuestion: "Keep header only on empty orders?",
		ClarificationOptions:  []string{"header-only", "blank-line"},
	}, acp.SessionSpec{})

	r1, err := sess.Prompt(context.Background(), "fix empty orders")
	if err != nil {
		t.Fatalf("turn 1: %v", err)
	}
	if !strings.Contains(r1.Text, "@lead CLARIFICATION_REQUESTED") || !strings.Contains(r1.Text, "Keep header only on empty orders?") {
		t.Fatalf("expected clarification prompt, got %q", r1.Text)
	}

	r2, err := sess.Prompt(context.Background(), "Yes, emit only header row.")
	if err != nil {
		t.Fatalf("turn 2: %v", err)
	}
	if !strings.Contains(r2.Text, "CLARIFICATION_RESOLVED") || !strings.Contains(r2.Text, "emit only header row") {
		t.Fatalf("expected clarification resolved with lead reply, got %q", r2.Text)
	}
}

func TestScenarioQuotaExhaustedOnConfiguredTurn(t *testing.T) {
	_, sess := openInProcess(t, fakeacp.Config{
		Dialect:   fakeacp.DialectAntigravity,
		Scenario:  fakeacp.ScenarioQuotaExhausted,
		QuotaTurn: 2,
	}, acp.SessionSpec{})

	r1, err := sess.Prompt(context.Background(), "step 1")
	if err != nil || !strings.Contains(r1.Text, "PARTIAL_PROGRESS") {
		t.Fatalf("expected turn 1 partial progress, got res=%+v err=%v", r1, err)
	}

	_, err = sess.Prompt(context.Background(), "step 2")
	if !acp.IsQuotaExhausted(err) || !protocol.IsCode(err, protocol.ErrQuotaExhausted) {
		t.Fatalf("expected turn 2 quota_exhausted, got %v", err)
	}
}

func TestScenarioSilentStallCancelledCleanly(t *testing.T) {
	_, sess := openInProcess(t, fakeacp.Config{
		Dialect:  fakeacp.DialectAntigravity,
		Scenario: fakeacp.ScenarioSilentStall,
	}, acp.SessionSpec{})

	done := make(chan acp.PromptResult, 1)
	go func() {
		res, _ := sess.Prompt(context.Background(), "work that stalls")
		done <- res
	}()

	// Verify it actually stalls silently for a bit rather than returning immediately.
	select {
	case res := <-done:
		t.Fatalf("silent stall returned prematurely: %+v", res)
	case <-time.After(80 * time.Millisecond):
	}

	if err := sess.Cancel(context.Background()); err != nil {
		t.Fatalf("Cancel: %v", err)
	}

	select {
	case res := <-done:
		if res.StopReason != "cancelled" {
			t.Fatalf("expected cancelled stop reason, got %+v", res)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for silent stall to cancel")
	}
}

func TestStdioSpawnableCrossProcessSessionLoadAndScript(t *testing.T) {
	binPath := buildFakeACPBinary(t)
	ctx := context.Background()
	cwd := t.TempDir()
	stateFile := filepath.Join(t.TempDir(), "sessions.json")

	// Write a declarative JSON config file to verify `--config` + `--state-file` over real stdio.
	cfgPath := filepath.Join(t.TempDir(), "cfg.json")
	cfgBytes, err := json.Marshal(fakeacp.Config{
		Dialect:   fakeacp.DialectAntigravity,
		Scenario:  fakeacp.ScenarioNormalFix,
		StateFile: stateFile,
	})
	if err != nil {
		t.Fatalf("marshal config: %v", err)
	}
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	driver := acp.NewACPDriver(acp.NewCustomAdapter(acp.CustomAdapterConfig{
		Name:            "fakeacp-stdio",
		Binary:          binPath,
		Args:            []string{"--config", cfgPath},
		ThoughtConfigID: "thought_level",
	}))

	// OS Process 1: create session, configure model, store token, then kill/close process 1 completely.
	sess1, err := driver.Open(ctx, acp.SessionSpec{
		WorkerID: "w-stdio",
		Cwd:      cwd,
		Model:    "gemini-flash",
		Thinking: "high",
	})
	if err != nil {
		t.Fatalf("Process 1 Open: %v", err)
	}
	nativeSID := sess1.NativeSessionID()
	if _, err := sess1.Prompt(ctx, "STDIO_TOKEN_9942"); err != nil {
		_ = sess1.Close()
		t.Fatalf("Process 1 Prompt: %v", err)
	}
	if err := sess1.Close(); err != nil {
		t.Fatalf("Process 1 Close: %v", err)
	}
	<-sess1.Done()

	// OS Process 2: brand new subprocess resumes via ACP `session/load` from stateFile!
	sess2, err := driver.Open(ctx, acp.SessionSpec{
		WorkerID:        "w-stdio",
		Cwd:             cwd,
		ResumeSessionID: nativeSID,
	})
	if err != nil {
		t.Fatalf("Process 2 Open (session/load): %v", err)
	}
	defer sess2.Close()

	res, err := sess2.Prompt(ctx, "recall saved token")
	if err != nil {
		t.Fatalf("Process 2 Prompt: %v", err)
	}
	if !strings.Contains(res.Text, "STDIO_TOKEN_9942") {
		t.Fatalf("expected Process 2 to recall token from Process 1, got %q", res.Text)
	}
	if !strings.Contains(res.Text, "[model=gemini-flash]") {
		t.Fatalf("expected Process 2 to retain model from Process 1, got %q", res.Text)
	}
}

func TestStdioSpawnablePermissionBlockAndConcurrentWorker(t *testing.T) {
	binPath := buildFakeACPBinary(t)
	ctx := context.Background()
	cwd := t.TempDir()

	reg := acp.NewRegistry()
	_ = reg.Register(acp.NewACPDriver(acp.NewCustomAdapter(acp.CustomAdapterConfig{
		Name:   "fake-perm",
		Binary: binPath,
		Args:   []string{"--scenario=permission_block", "--dialect=codex", "--permission-cmd=git push origin main"},
	})))
	_ = reg.Register(acp.NewACPDriver(acp.NewCustomAdapter(acp.CustomAdapterConfig{
		Name:   "fake-fast",
		Binary: binPath,
		Args:   []string{"--scenario=normal_fix", "--dialect=antigravity"},
	})))

	pool := acp.NewClientPool(reg)
	defer pool.CloseAll()

	permCh := make(chan acp.PermissionPrompt, 1)
	unblockCh := make(chan acp.PermissionResolution, 1)

	sessPerm, err := pool.Open(ctx, "fake-perm", acp.SessionSpec{
		WorkerID: "w-perm",
		Cwd:      cwd,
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
	if err != nil {
		t.Fatalf("Open fake-perm: %v", err)
	}

	sessFast, err := pool.Open(ctx, "fake-fast", acp.SessionSpec{
		WorkerID: "w-fast",
		Cwd:      cwd,
	})
	if err != nil {
		t.Fatalf("Open fake-fast: %v", err)
	}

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

	// Concurrent second stdio subprocess finishes without waiting for w-perm.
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

func TestStdioSpawnableScriptScenario(t *testing.T) {
	binPath := buildFakeACPBinary(t)
	ctx := context.Background()
	cwd := t.TempDir()

	cfgPath := filepath.Join(t.TempDir(), "script.json")
	cfgBytes, err := json.Marshal(fakeacp.Config{
		Dialect:  fakeacp.DialectAntigravity,
		Scenario: fakeacp.ScenarioScript,
		Script: []fakeacp.TurnScript{
			{
				ThoughtChunks: []string{"analyzing csv bug"},
				MessageChunks: []string{"SCRIPT_STEP_1"},
				FileEdits:     map[string]string{"fixed.txt": "ok\n"},
			},
			{
				MessageChunks: []string{"SCRIPT_STEP_2 "},
				EchoHistory:   true,
			},
		},
	})
	if err != nil {
		t.Fatalf("marshal script config: %v", err)
	}
	if err := os.WriteFile(cfgPath, cfgBytes, 0o644); err != nil {
		t.Fatalf("write script config: %v", err)
	}

	var thoughts []string
	driver := acp.NewACPDriver(acp.NewCustomAdapter(acp.CustomAdapterConfig{
		Name:   "fake-script",
		Binary: binPath,
		Args:   []string{"--config", cfgPath},
	}))

	sess, err := driver.Open(ctx, acp.SessionSpec{
		WorkerID: "w-script",
		Cwd:      cwd,
		OnEvent: func(ev acp.Event) {
			if ev.Type == acp.EventThoughtChunk {
				thoughts = append(thoughts, ev.Text)
			}
		},
	})
	if err != nil {
		t.Fatalf("Open script: %v", err)
	}
	defer sess.Close()

	r1, err := sess.Prompt(ctx, "first-prompt")
	if err != nil || !strings.Contains(r1.Text, "SCRIPT_STEP_1") {
		t.Fatalf("step 1 unexpected: res=%+v err=%v", r1, err)
	}
	if data, err := os.ReadFile(filepath.Join(cwd, "fixed.txt")); err != nil || string(data) != "ok\n" {
		t.Fatalf("expected scripted file edit, got %q err=%v", string(data), err)
	}
	if len(thoughts) == 0 || thoughts[0] != "analyzing csv bug" {
		t.Fatalf("expected thought chunk streamed, got %v", thoughts)
	}

	r2, err := sess.Prompt(ctx, "second-prompt")
	if err != nil || !strings.Contains(r2.Text, "SCRIPT_STEP_2") || !strings.Contains(r2.Text, "HISTORY:first-prompt") {
		t.Fatalf("step 2 unexpected: res=%+v err=%v", r2, err)
	}
}
