//go:build darwin || linux

package ptyhost

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestShellReportsLastLocalWorkingDirectory(t *testing.T) {
	start, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	next := filepath.Join(start, "next directory")
	if err := os.Mkdir(next, 0o700); err != nil {
		t.Fatal(err)
	}
	updates := make(chan protocol.PTYSession, 8)
	mgr := NewManager(WithSessionCallback(func(meta protocol.PTYSession) {
		updates <- meta
	}))
	defer mgr.Shutdown()
	shell, err := mgr.Start(StartOptions{
		Command: "/bin/sh", Args: []string{"-i"}, Cwd: start,
		Env: map[string]string{"CWD_TEST_DEST": next}, DisableMirror: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := shell.WriteInput([]byte("cd \"$CWD_TEST_DEST\"\n")); err != nil {
		t.Fatal(err)
	}
	timeout := time.After(4 * time.Second)
	for {
		select {
		case update := <-updates:
			if update.LastLocalCwd != next {
				continue
			}
			if update.Cwd != start || shell.Metadata().LastLocalCwd != next {
				t.Fatalf("shell metadata lost its startup or current directory: %+v", update)
			}
			return
		case <-timeout:
			t.Fatalf("no directory update for %q, last snapshot: %+v", next, shell.Metadata())
		}
	}
}

func TestShellForegroundAGYActivity(t *testing.T) {
	dir := t.TempDir()
	agy := filepath.Join(dir, "agy")
	// A quiet launcher can take the foreground before any terminal output.
	if err := os.WriteFile(agy, []byte(`#!/bin/sh
while [ ! -e "$AGY_TEST_CONTROL/output" ]; do sleep 0.05; done
printf 'AGY_OUTPUT\n'
while [ ! -e "$AGY_TEST_CONTROL/exit" ]; do sleep 0.05; done
`), 0o755); err != nil {
		t.Fatal(err)
	}
	unblock := func(dir, stage string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, stage), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	events := make(chan protocol.PTYActivity, 100)
	mgr := NewManager(
		WithSilenceDuration(120*time.Millisecond),
		WithActivityCallback(func(activity protocol.PTYActivity) {
			events <- activity
		}),
	)
	defer mgr.Shutdown()
	start := func(command, control string) *Session {
		t.Helper()
		if err := os.Mkdir(control, 0o700); err != nil {
			t.Fatal(err)
		}
		session, err := mgr.Start(StartOptions{
			Command:       command,
			Env:           map[string]string{"AGY_TEST_CONTROL": control, "PS1": "FOREGROUND_PROMPT> "},
			DisableMirror: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return session
	}
	waitActivity := func(session *Session, provider string, state protocol.AgentTabStatus, hookDriven bool) {
		t.Helper()
		timer := time.NewTimer(4 * time.Second)
		defer timer.Stop()
		for {
			select {
			case event := <-events:
				if event.SessionID == session.ID() && event.ForegroundProvider == provider &&
					event.State == state && event.HookDriven == hookDriven {
					return
				}
			case <-timer.C:
				t.Fatalf("no event for provider %q, state %s, hook-driven %t; last snapshot: %+v",
					provider, state, hookDriven, session.Metadata().Activity)
			}
		}
	}
	input := func(session *Session, command string) {
		t.Helper()
		if _, err := session.WriteInput([]byte(command + "\n")); err != nil {
			t.Fatal(err)
		}
	}

	directControl := filepath.Join(dir, "direct")
	direct := start(agy, directControl)
	if activity := direct.Metadata().Activity; activity.ForegroundProvider != protocol.AgentAntigravity || activity.State != protocol.AgentTabIdle {
		t.Fatalf("direct start activity = %+v", activity)
	}
	unblock(directControl, "output")
	waitActivity(direct, protocol.AgentAntigravity, protocol.AgentTabWorking, false)
	waitActivity(direct, protocol.AgentAntigravity, protocol.AgentTabIdle, false)
	unblock(directControl, "exit")

	manualControl := filepath.Join(dir, "manual")
	shell := start("/bin/sh", manualControl)
	input(shell, "/bin/stty -echo; printf 'QUIET_%s\n' READY")
	waitUntil(t, 3*time.Second, "shell disabled tty echo", func() bool {
		return strings.Contains(string(shell.ring.Bytes()), "QUIET_READY")
	})
	waitActivity(shell, "shell", protocol.AgentTabIdle, false)
	input(shell, strconv.Quote(agy))
	// Idle remains idle. The SSE callback still needs the provider change.
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabIdle, false)
	if activity := shell.Metadata().Activity; activity.ForegroundProvider != protocol.AgentAntigravity {
		t.Fatalf("activity read after the manual launch = %+v", activity)
	}
	unblock(manualControl, "output")
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabWorking, false)
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabIdle, false)
	if _, err := mgr.ReportActivity(shell.ID(), protocol.AgentTabWaiting, "agy:PermissionRequest"); err != nil {
		t.Fatal(err)
	}
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabWaiting, true)
	unblock(manualControl, "exit")
	waitActivity(shell, "shell", protocol.AgentTabIdle, false)
	act, err := mgr.ReportActivity(shell.ID(), protocol.AgentTabWaiting, "agy:PermissionRequest")
	if err != nil {
		t.Fatal(err)
	}
	if act.ForegroundProvider != "shell" || act.State != protocol.AgentTabIdle || act.HookDriven {
		t.Fatalf("late AGY hook affected the recovered shell: %+v", act)
	}
	if activity := shell.Metadata().Activity; activity.ForegroundProvider != "shell" || activity.HookDriven {
		t.Fatalf("activity read after AGY exit = %+v", activity)
	}

	// A separate foreground job can mention "agy" in an ordinary argument.
	input(shell, "/bin/sh -c 'sleep 1' "+strconv.Quote(agy))
	waitActivity(shell, "", protocol.AgentTabIdle, false)
	waitActivity(shell, "shell", protocol.AgentTabIdle, false)

	if _, err := mgr.ReportActivity(shell.ID(), protocol.AgentTabWaiting, "codex:PermissionRequest"); err != nil {
		t.Fatal(err)
	}
	waitActivity(shell, "shell", protocol.AgentTabWaiting, true)
	secondControl := filepath.Join(dir, "second-manual")
	if err := os.Mkdir(secondControl, 0o700); err != nil {
		t.Fatal(err)
	}
	input(shell, "AGY_TEST_CONTROL="+strconv.Quote(secondControl)+" "+strconv.Quote(agy))
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabIdle, false)
	unblock(secondControl, "output")
	unblock(secondControl, "exit")
}
