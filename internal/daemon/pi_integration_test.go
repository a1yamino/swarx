package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/acp"
	"github.com/a1yamino/swarx/internal/protocol"
)

type daemonPipeTransport struct {
	stdin   io.WriteCloser
	stdout  io.ReadCloser
	closeFn func() error
}

func (p *daemonPipeTransport) Stdin() io.WriteCloser { return p.stdin }
func (p *daemonPipeTransport) Stdout() io.ReadCloser { return p.stdout }
func (p *daemonPipeTransport) Stderr() string        { return "" }
func (p *daemonPipeTransport) Close() error          { return p.closeFn() }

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
	if err := os.MkdirAll(filepath.Dir(sshKey), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(sshKey, []byte("PRIVATE"), 0o600); err != nil {
		t.Fatal(err)
	}

	piDrv := acp.NewPiDriver(acp.WithPiTransportFactory(func(_ context.Context, spec acp.SessionSpec) (acp.Transport, error) {
		n := opens.Add(1)
		clientRead, serverWrite := io.Pipe()
		serverRead, clientWrite := io.Pipe()

		var bridgeNonce string
		if cfgPath := spec.Env["SWARX_PI_BRIDGE_CONFIG"]; cfgPath != "" {
			if raw, err := os.ReadFile(cfgPath); err == nil {
				var cfg struct {
					Nonce string `json:"nonce"`
				}
				_ = json.Unmarshal(raw, &cfg)
				bridgeNonce = cfg.Nonce
			}
		}

		var writeMu sync.Mutex
		send := func(v any) {
			data, _ := json.Marshal(v)
			writeMu.Lock()
			defer writeMu.Unlock()
			_, _ = serverWrite.Write(append(data, '\n'))
		}
		uiRespCh := make(chan map[string]any, 4)

		curProvider := "ollama"
		curModel := "default-a"
		curThinking := "medium"
		sessID := "pi-sess-" + string(rune('0'+n))
		sessFile := filepath.Join(spec.Env["SWARX_PI_SESSION_DIR"], sessID+".jsonl")

		go func() {
			defer serverWrite.Close()
			if bridgeNonce != "" {
				readyMsg, _ := json.Marshal(map[string]any{"kind": "swarx_pi_bridge_ready", "nonce": bridgeNonce})
				send(map[string]any{
					"type":       "extension_ui_request",
					"id":         "ready-1",
					"method":     "notify",
					"message":    string(readyMsg),
					"notifyType": "info",
				})
			}
			r := bufio.NewReader(serverRead)
			for {
				line, err := r.ReadBytes('\n')
				if len(line) > 0 {
					var req map[string]any
					if json.Unmarshal(line, &req) != nil {
						continue
					}
					typ, _ := req["type"].(string)
					id, _ := req["id"].(string)
					if typ == "extension_ui_response" {
						uiRespCh <- req
						continue
					}
					switch typ {
					case "get_state":
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "get_state",
							"success": true,
							"data": map[string]any{
								"model":         map[string]any{"provider": curProvider, "id": curModel, "name": curProvider + "/" + curModel, "reasoning": true},
								"thinkingLevel": curThinking,
								"sessionId":     sessID,
								"sessionFile":   sessFile,
							},
						})
					case "get_available_models":
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "get_available_models",
							"success": true,
							"data": map[string]any{
								"models": []map[string]any{
									{"provider": "ollama", "id": "default-a", "name": "Default A", "reasoning": true},
									{"provider": "dspool", "id": "deepseek-flash", "name": "DeepSeek Flash", "reasoning": true},
								},
							},
						})
					case "get_available_thinking_levels":
						send(map[string]any{
							"id":      id,
							"type":    "response",
							"command": "get_available_thinking_levels",
							"success": true,
							"data":    map[string]any{"levels": []string{"off", "minimal", "low", "medium", "high"}},
						})
					case "set_model":
						curProvider, _ = req["provider"].(string)
						curModel, _ = req["modelId"].(string)
						send(map[string]any{"id": id, "type": "response", "command": "set_model", "success": true, "data": map[string]any{"provider": curProvider, "id": curModel}})
					case "set_thinking_level":
						curThinking, _ = req["level"].(string)
						send(map[string]any{"id": id, "type": "response", "command": "set_thinking_level", "success": true})
					case "prompt":
						send(map[string]any{"id": id, "type": "response", "command": "prompt", "success": true, "data": map[string]any{"disposition": "started"}})
						pModel := curProvider + "/" + curModel
						pThink := curThinking
						pProv := curProvider
						go func() {
							obs := piTurnObserved{
								Model:    pModel,
								Thinking: pThink,
								ResumeID: spec.ResumeSessionID,
							}
							if bridgeNonce != "" && pProv == "dspool" {
								// Trigger a hard-deny read of ~/.ssh/id_rsa through the permission bridge.
								permPayload, _ := json.Marshal(map[string]any{
									"nonce":      bridgeNonce,
									"toolCallId": "tc-ssh",
									"toolName":   "read",
									"input":      map[string]any{"path": sshKey},
									"cwd":        spec.Cwd,
								})
								send(map[string]any{
									"type":    "extension_ui_request",
									"id":      "perm-ssh",
									"method":  "confirm",
									"title":   "swarx_pi_perm",
									"message": string(permPayload),
								})
								resp := <-uiRespCh
								allowed, _ := resp["confirmed"].(bool)
								obs.SSHReadAllowed = &allowed
							}
							turnsCh <- obs
							send(map[string]any{
								"type": "message_end",
								"message": map[string]any{
									"role":       "assistant",
									"stopReason": "stop",
									"content":    []map[string]any{{"type": "text", "text": "done"}},
								},
							})
							send(map[string]any{"type": "agent_settled", "aborted": false})
						}()
					}
				}
				if err != nil {
					return
				}
			}
		}()

		return &daemonPipeTransport{
			stdin:  clientWrite,
			stdout: clientRead,
			closeFn: func() error {
				_ = clientWrite.Close()
				_ = serverWrite.Close()
				return nil
			},
		}, nil
	}))

	reg := acp.NewRegistry()
	if err := reg.Register(piDrv); err != nil {
		t.Fatal(err)
	}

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
	if err != nil {
		t.Fatalf("ListProfiles unauthorized: %v", err)
	}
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
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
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
	if err != nil {
		t.Fatalf("ListProfiles authorized: %v", err)
	}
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
	if err != nil {
		t.Fatalf("SpawnWorker pi-bee: %v", err)
	}
	obs1 := <-turnsCh
	if obs1.Model != "dspool/deepseek-flash" || obs1.Thinking != "high" {
		t.Fatalf("expected dspool/deepseek-flash high, got %+v", obs1)
	}
	if obs1.SSHReadAllowed == nil || *obs1.SSHReadAllowed {
		t.Fatalf("expected ~/.ssh/id_rsa read to be hard-denied under always_allow, got %+v", obs1)
	}
	// Verify permission audit recorded policy_auto deny.
	permsResp, err := cli.ListPermissions(ctx, task.Task.ID, false)
	if err != nil {
		t.Fatalf("ListPermissions: %v", err)
	}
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
	if err != nil {
		t.Fatalf("SwitchWorkerProfile pi-default: %v", err)
	}
	if switched.Handoff != "context_injection" {
		t.Fatalf("expected fresh context_injection handoff when reverting to default, got %q", switched.Handoff)
	}
	obs2 := <-turnsCh
	if obs2.ResumeID != "" || obs2.Model != "ollama/default-a" || obs2.Thinking != "medium" {
		t.Fatalf("expected reverted pi-default to run fresh with driver defaults, got %+v", obs2)
	}
}
