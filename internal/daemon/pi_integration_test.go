package daemon

import (
	"context"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
	"github.com/stillpluto/swarx/tests/fakepi"
)

type piTurnObserved struct {
	Model          string
	Thinking       string
	ResumeID       string
	SSHReadAllowed *bool
}

func TestPiNativeDriverAuthorizationCatalogPolicyAndSwitch(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	var opens atomic.Int32
	turnsCh := make(chan piTurnObserved, 8)
	fakeHome := t.TempDir()
	sshKey := filepath.Join(fakeHome, ".ssh", "id_rsa")
	testutil.NoError(t, os.MkdirAll(filepath.Dir(sshKey), 0o700))
	testutil.NoError(t, os.WriteFile(sshKey, []byte("PRIVATE"), 0o600))

	piDrv := acp.NewPiDriver(acp.WithPiTransportFactory(func(ctx context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		sessID := "pi-sess-" + string(rune('0'+opens.Add(1)))
		return (fakepi.Config{
			InitialState: fakepi.State{
				Model:    fakepi.Model{Provider: "ollama", ID: "default-a", Name: "ollama/default-a", Reasoning: true},
				Thinking: "medium", SessionID: sessID,
				SessionFile: filepath.Join(spec.Env["SWARX_PI_SESSION_DIR"], sessID+".jsonl"),
			},
			Models: []fakepi.Model{
				{Provider: "ollama", ID: "default-a", Name: "Default A", Reasoning: true},
				{Provider: "dspool", ID: "deepseek-flash", Name: "DeepSeek Flash", Reasoning: true},
			},
			IgnoreCommands: []string{"abort"},
			OnPrompt: func(turn fakepi.Turn) {
				obs := piTurnObserved{
					Model: turn.Model.Provider + "/" + turn.Model.ID, Thinking: turn.Thinking,
					ResumeID: spec.ResumeSessionID,
				}
				if turn.Nonce != "" && turn.Model.Provider == "dspool" {
					// Trigger a hard-deny read of ~/.ssh/id_rsa through the permission bridge.
					turn.BridgePermission("perm-ssh", "tc-ssh", "read", spec.Cwd, map[string]any{"path": sshKey})
					allowed, _ := turn.ReceiveUI()["confirmed"].(bool)
					obs.SSHReadAllowed = &allowed
				}
				turnsCh <- obs
				turn.Complete("done")
			},
		}).Open(ctx, spec)
	}))

	reg := acp.NewRegistry()
	testutil.NoError(t, reg.Register(piDrv))

	_, cli, repo := startTestDaemon(t, func(cfg *Config) {
		cfg.Runtime = nil
		cfg.ACPPool = acp.NewClientPool(reg)
		cfg.HomeDir = fakeHome
		cfg.LookPath = fakeLookPath(map[string]string{"pi": "/Users/pluto/.local/bin/pi"})
	})

	// 1. Before authorization: passive list, model discovery, ad-hoc spawn, and synthesized self MUST invoke pi 0 times.
	listResp, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: repo,
		LeadAgent:     "pi",
		IncludeDetect: true,
		IncludeModels: true,
	})
	testutil.NoError(t, err, "ListProfiles unauthorized")
	if opens.Load() != 0 {
		t.Fatalf("unauthorized pi was executed %d times during ListProfiles", opens.Load())
	}
	for _, c := range listResp.Candidates {
		if c.Agent == protocol.AgentPi && c.Authorized {
			t.Fatalf("expected pi candidate authorized=false before explicit profile, got %+v", c)
		}
	}
	for _, p := range listResp.Profiles {
		if p.ID == "self" && p.Agent == protocol.AgentPi {
			t.Fatalf("expected unauthorized pi self NOT to be exposed in Profiles, got %+v", listResp.Profiles)
		}
	}

	task, err := cli.CreateTask(ctx, protocol.CreateTaskRequest{
		WorkspacePath: repo,
		Title:         "Pi driver integration",
		Goal:          "Verify native pi driver lifecycle",
		LeadAgent:     "pi",
	})
	testutil.NoError(t, err, "CreateTask")
	if _, err := cli.SetApprovalMode(ctx, task.Task.ID, protocol.SetApprovalModeRequest{
		Mode:      protocol.ApprovalAlwaysAllow,
		UpdatedBy: protocol.MemberUser,
	}); err != nil {
		t.Fatalf("SetApprovalMode: %v", err)
	}
	if _, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name:      "unauth-self",
		ProfileID: "self",
		Brief:     "should fail without explicit pi authorization",
	}); !protocol.IsCode(err, protocol.ErrProfileNotFound) && !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("expected ErrProfileNotFound/ErrProfileNotAllowed for unauthorized pi self, got %v", err)
	}
	if _, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name:  "unauth-adhoc",
		Agent: "pi",
		Model: "dspool/deepseek-flash",
		Brief: "should fail without explicit pi authorization",
	}); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("expected ErrProfileNotAllowed for unauthorized ad-hoc pi, got %v", err)
	}
	if opens.Load() != 0 {
		t.Fatalf("unauthorized pi was executed %d times", opens.Load())
	}

	// 2. Explicitly authorize pi via profiles.yaml (default preset + explicit preset).
	if _, err := cli.SetProfile(ctx, protocol.SetProfileRequest{
		Scope: "global",
		ID:    "pi-default",
		Agent: "pi",
	}); err != nil {
		t.Fatalf("SetProfile pi-default: %v", err)
	}

	authList, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{
		WorkspacePath: repo,
		LeadAgent:     "agy",
		IncludeDetect: true,
		IncludeModels: true,
	})
	testutil.NoError(t, err, "ListProfiles authorized")
	var piCat *protocol.ModelCatalog
	for i := range authList.Catalogs {
		if authList.Catalogs[i].Agent == protocol.AgentPi {
			piCat = &authList.Catalogs[i]
		}
	}
	if piCat == nil || len(piCat.Models) != 2 || piCat.DefaultModel != "ollama/default-a" {
		t.Fatalf("unexpected pi catalog: %+v", authList.Catalogs)
	}

	// 3. Per-model thinking validation rejects unsupported xhigh for dspool/deepseek-flash.
	if _, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name:     "bad-think",
		Agent:    "pi",
		Model:    "dspool/deepseek-flash",
		Thinking: "xhigh",
		Brief:    "invalid thinking",
	}); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected invalid_argument for unsupported thinking xhigh, got %v", err)
	}

	// 4. Spawn ad-hoc dspool/deepseek-flash + high thinking; verify hard-deny ~/.ssh read under always_allow.
	spawned, err := cli.SpawnWorker(ctx, task.Task.ID, protocol.SpawnWorkerRequest{
		Name:     "pi-bee",
		Agent:    "pi",
		Model:    "dspool/deepseek-flash",
		Thinking: "high",
		Brief:    "do work",
	})
	testutil.NoError(t, err, "SpawnWorker pi-bee")
	obs1 := <-turnsCh
	if obs1.Model != "dspool/deepseek-flash" || obs1.Thinking != "high" {
		t.Fatalf("expected dspool/deepseek-flash high, got %+v", obs1)
	}
	if obs1.SSHReadAllowed == nil || *obs1.SSHReadAllowed {
		t.Fatalf("expected ~/.ssh/id_rsa read to be hard-denied under always_allow, got %+v", obs1)
	}
	// Verify permission audit recorded policy_auto deny.
	permsResp, err := cli.ListPermissions(ctx, task.Task.ID, false)
	testutil.NoError(t, err, "ListPermissions")
	foundDenyAudit := false
	for _, perm := range permsResp.Permissions {
		if perm.WorkerID == spawned.Worker.ID && perm.Decision == protocol.DecisionDeny && perm.DecidedBy == protocol.DecidedByPolicyAuto {
			foundDenyAudit = true
		}
	}
	if !foundDenyAudit {
		t.Fatalf("expected policy_auto deny audit entry for ~/.ssh read, got %+v", permsResp.Permissions)
	}

	// 5. Switch from explicit dspool/deepseek-flash to pi-default (omitted model/thinking):
	// must NOT resume stale session carrying dspool/deepseek-flash (C05).
	switched, err := cli.SwitchProfile(ctx, task.Task.ID, spawned.Worker.ID, protocol.SwitchProfileRequest{
		ProfileID: "pi-default",
		Reason:    "revert to pi default",
	})
	testutil.NoError(t, err, "SwitchWorkerProfile pi-default")
	if switched.Handoff != "context_injection" {
		t.Fatalf("expected fresh context_injection handoff when reverting to default, got %q", switched.Handoff)
	}
	obs2 := <-turnsCh
	if obs2.ResumeID != "" || obs2.Model != "ollama/default-a" || obs2.Thinking != "medium" {
		t.Fatalf("expected reverted pi-default to run fresh with driver defaults, got %+v", obs2)
	}
}
