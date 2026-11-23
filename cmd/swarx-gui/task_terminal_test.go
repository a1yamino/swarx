package main

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestHostedLeadReceivesExistingTask(t *testing.T) {
	d := startTestDaemonServer(t)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	// Record the official CLI's argument boundary and environment as seen
	// from a real hosted process, without opening a model session.
	script := "#!/bin/sh\nprintf '%s\\0' \"$PWD\" \"$SWARX_TASK_ID\" \"$SWARX_SOCKET\" \"$@\" > \"$SWARX_TASK_ID.call\"\nexec /bin/cat\n"
	for _, agent := range []string{protocol.AgentCodex, protocol.AgentAntigravity} {
		if err := os.WriteFile(filepath.Join(binDir, agent), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}
	w := NewWorkbench(newDaemonClient(d.sockPath), "", "")
	defer w.DetachPTY()
	for _, tc := range []struct{ taskID, agent string }{{"task_csv", protocol.AgentAntigravity}, {"task_bench", protocol.AgentCodex}} {
		t.Run(tc.agent, func(t *testing.T) {
			d.mu.Lock()
			snap := d.snapshots[tc.taskID]
			snap.Task.LeadAgent = tc.agent
			d.snapshots[tc.taskID] = snap
			d.mu.Unlock()
			if err := w.openCreatedTask(context.Background(), snap.Task); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(snap.Workspace.RootPath, tc.taskID+".call")
			deadline := time.Now().Add(3 * time.Second)
			var raw []byte
			for time.Now().Before(deadline) {
				raw, _ = os.ReadFile(out)
				if len(raw) != 0 && raw[len(raw)-1] == 0 {
					break
				}
				time.Sleep(time.Millisecond * 10)
			}
			record := strings.Split(string(bytes.TrimSuffix(raw, []byte{0})), "\x00")
			// macOS exposes /var through /private/var. Both identify the same cwd.
			wantDir, err := filepath.EvalSymlinks(snap.Workspace.RootPath)
			if err != nil {
				t.Fatal(err)
			}
			gotDir, err := filepath.EvalSymlinks(record[0])
			if err != nil || len(record) < 4 || gotDir != wantDir || record[1] != tc.taskID || record[2] != d.sockPath {
				t.Fatalf("wrong project, task or socket in new lead: %q", record)
			}
			args := record[3:]
			if tc.agent == protocol.AgentAntigravity {
				if len(args) != 2 || args[0] != "--prompt-interactive" {
					t.Fatalf("Antigravity requires an interactive first prompt, got %q", args)
				}
				args = args[1:]
			}
			if len(args) != 1 || !strings.Contains(args[0], tc.taskID) || !strings.Contains(args[0], snap.Task.Goal) {
				t.Fatalf("lead must receive the existing task and its goal in one prompt: %q", args)
			}
		})
	}
}

func TestQuickLaunchEmptyGoalStartsCleanInteractiveCLI(t *testing.T) {
	d := startTestDaemonServer(t)
	binDir := t.TempDir()
	t.Setenv("PATH", binDir)
	script := "#!/bin/sh\nprintf '%s\\0' \"$PWD\" \"$SWARX_TASK_ID\" \"$SWARX_SOCKET\" \"$@\" > \"$SWARX_TASK_ID.clean\"\nexec /bin/cat\n"
	for _, agent := range []string{protocol.AgentCodex, protocol.AgentAntigravity} {
		if err := os.WriteFile(filepath.Join(binDir, agent), []byte(script), 0755); err != nil {
			t.Fatal(err)
		}
	}

	w := NewWorkbench(newDaemonClient(d.sockPath), "", "")
	defer w.DetachPTY()

	for _, tc := range []struct{ taskID, agent string }{{"task_csv", protocol.AgentAntigravity}, {"task_bench", protocol.AgentCodex}} {
		t.Run(tc.agent, func(t *testing.T) {
			d.mu.Lock()
			snap := d.snapshots[tc.taskID]
			snap.Task.LeadAgent = tc.agent
			snap.Task.Goal = ""
			d.snapshots[tc.taskID] = snap
			d.mu.Unlock()

			if err := w.openCreatedTask(context.Background(), snap.Task); err != nil {
				t.Fatal(err)
			}
			out := filepath.Join(snap.Workspace.RootPath, tc.taskID+".clean")
			deadline := time.Now().Add(3 * time.Second)
			var raw []byte
			for time.Now().Before(deadline) {
				raw, _ = os.ReadFile(out)
				if len(raw) != 0 && raw[len(raw)-1] == 0 {
					break
				}
				time.Sleep(10 * time.Millisecond)
			}
			record := strings.Split(string(bytes.TrimSuffix(raw, []byte{0})), "\x00")
			wantDir, err := filepath.EvalSymlinks(snap.Workspace.RootPath)
			if err != nil {
				t.Fatal(err)
			}
			gotDir, err := filepath.EvalSymlinks(record[0])
			if err != nil || len(record) != 3 || gotDir != wantDir || record[1] != tc.taskID || record[2] != d.sockPath {
				t.Fatalf("clean quick-launch must pass zero argv prompts and keep cwd/env, got %q", record)
			}
		})
	}
}

func TestExtensibleLeadTerminalSupportsShellAndCustomCommands(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":/bin:/usr/bin")
	customBin := filepath.Join(binDir, "myagent")
	if err := os.WriteFile(customBin, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	shellBin := filepath.Join(binDir, "myzsh")
	if err := os.WriteFile(shellBin, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SHELL", shellBin)

	wsDir := t.TempDir()
	w := NewWorkbench(newDaemonClient("/tmp/unused.sock"), wsDir, "")

	shellReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "t_sh", LeadAgent: "shell"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	}, false)
	if err != nil {
		t.Fatalf("shell leadTerminalRequest failed: %v", err)
	}
	if shellReq.Command != shellBin || len(shellReq.Args) != 1 || shellReq.Args[0] != "-l" {
		t.Fatalf("unexpected shell request: cmd=%q args=%q", shellReq.Command, shellReq.Args)
	}

	customCleanReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "t_custom", LeadAgent: "myagent --model foo"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	}, false)
	if err != nil {
		t.Fatalf("custom leadTerminalRequest failed: %v", err)
	}
	if customCleanReq.Command != customBin || len(customCleanReq.Args) != 2 ||
		customCleanReq.Args[0] != "--model" || customCleanReq.Args[1] != "foo" {
		t.Fatalf("unexpected custom clean request: cmd=%q args=%q", customCleanReq.Command, customCleanReq.Args)
	}

	customGoalReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "t_custom_goal", LeadAgent: "myagent --fast", Goal: "Inspect bug"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	}, false)
	if err != nil {
		t.Fatalf("custom with goal leadTerminalRequest failed: %v", err)
	}
	if customGoalReq.Command != customBin || len(customGoalReq.Args) != 2 ||
		customGoalReq.Args[0] != "--fast" || !strings.Contains(customGoalReq.Args[1], "Inspect bug") {
		t.Fatalf("unexpected custom goal request: cmd=%q args=%q", customGoalReq.Command, customGoalReq.Args)
	}
}

func TestResumeLeadTerminalMatchesCodexSessionAndAgyContinue(t *testing.T) {
	binDir := t.TempDir()
	t.Setenv("PATH", binDir+":/bin:/usr/bin")
	codexBin := filepath.Join(binDir, protocol.AgentCodex)
	agyBin := filepath.Join(binDir, protocol.AgentAntigravity)
	for _, b := range []string{codexBin, agyBin} {
		if err := os.WriteFile(b, []byte("#!/bin/sh\nexit 0\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}

	codexHome := t.TempDir()
	t.Setenv("CODEX_HOME", codexHome)
	wsDir := t.TempDir()
	now := time.Now().UTC()

	sessDir := filepath.Join(codexHome, "sessions", "2026", "11", "21")
	if err := os.MkdirAll(sessDir, 0o755); err != nil {
		t.Fatal(err)
	}
	leadRollout := filepath.Join(sessDir, "rollout-lead.jsonl")
	leadContent := `{"timestamp":"` + now.Format(time.RFC3339Nano) + `","type":"session_meta","payload":{"id":"sess-lead-123","session_id":"sess-lead-123","timestamp":"` + now.Format(time.RFC3339Nano) + `","cwd":"` + wsDir + `"}}` + "\n" +
		`{"timestamp":"` + now.Format(time.RFC3339Nano) + `","type":"response_item","payload":{"text":"creating task_resume_1"}}` + "\n"
	if err := os.WriteFile(leadRollout, []byte(leadContent), 0o644); err != nil {
		t.Fatal(err)
	}
	// Subagent rollout mentioning the same task must be ignored.
	subRollout := filepath.Join(sessDir, "rollout-sub.jsonl")
	subContent := `{"timestamp":"` + now.Add(time.Second).Format(time.RFC3339Nano) + `","type":"session_meta","payload":{"id":"sess-sub-999","session_id":"sess-lead-123","parent_thread_id":"sess-lead-123","timestamp":"` + now.Add(time.Second).Format(time.RFC3339Nano) + `","cwd":"` + wsDir + `"}}` + "\n" +
		`{"timestamp":"` + now.Add(time.Second).Format(time.RFC3339Nano) + `","type":"response_item","payload":{"text":"task_resume_1"}}` + "\n"
	if err := os.WriteFile(subRollout, []byte(subContent), 0o644); err != nil {
		t.Fatal(err)
	}

	w := NewWorkbench(newDaemonClient("/tmp/unused.sock"), wsDir, "")

	codexReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "task_resume_1", LeadAgent: protocol.AgentCodex, CreatedAt: now},
		Workspace: protocol.Workspace{RootPath: "/tmp/deleted-nonexistent-dir"},
	}, true)
	if err != nil {
		t.Fatalf("resume codex leadTerminalRequest failed: %v", err)
	}
	if codexReq.Command != codexBin || len(codexReq.Args) != 2 || codexReq.Args[0] != "resume" || codexReq.Args[1] != "sess-lead-123" {
		t.Fatalf("expected codex resume sess-lead-123, got cmd=%q args=%q", codexReq.Command, codexReq.Args)
	}
	if codexReq.Cwd != wsDir {
		t.Fatalf("expected missing task workspace to fall back to session cwd %q, got %q", wsDir, codexReq.Cwd)
	}

	agyReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "task_resume_2", LeadAgent: protocol.AgentAntigravity, CreatedAt: now},
		Workspace: protocol.Workspace{RootPath: wsDir},
	}, true)
	if err != nil {
		t.Fatalf("resume agy leadTerminalRequest failed: %v", err)
	}
	if agyReq.Command != agyBin || len(agyReq.Args) != 1 || agyReq.Args[0] != "--continue" {
		t.Fatalf("expected agy --continue, got cmd=%q args=%q", agyReq.Command, agyReq.Args)
	}
}
