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
	w := NewWorkbench(NewDaemonClient(d.sockPath), "", "")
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

	w := NewWorkbench(NewDaemonClient(d.sockPath), "", "")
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
	w := NewWorkbench(NewDaemonClient("/tmp/unused.sock"), wsDir, "")

	shellReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "t_sh", LeadAgent: "shell"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	})
	if err != nil {
		t.Fatalf("shell leadTerminalRequest failed: %v", err)
	}
	if shellReq.Command != shellBin || len(shellReq.Args) != 1 || shellReq.Args[0] != "-l" {
		t.Fatalf("unexpected shell request: cmd=%q args=%q", shellReq.Command, shellReq.Args)
	}

	customCleanReq, err := w.leadTerminalRequest(protocol.TaskSnapshot{
		Task:      protocol.Task{ID: "t_custom", LeadAgent: "myagent --model foo"},
		Workspace: protocol.Workspace{RootPath: wsDir},
	})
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
	})
	if err != nil {
		t.Fatalf("custom with goal leadTerminalRequest failed: %v", err)
	}
	if customGoalReq.Command != customBin || len(customGoalReq.Args) != 2 ||
		customGoalReq.Args[0] != "--fast" || !strings.Contains(customGoalReq.Args[1], "Inspect bug") {
		t.Fatalf("unexpected custom goal request: cmd=%q args=%q", customGoalReq.Command, customGoalReq.Args)
	}
}
