//go:build darwin || linux

package ptyhost

import (
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func waitRing(t *testing.T, sess *Session, marker string) {
	t.Helper()
	waitUntil(t, 4*time.Second, marker, func() bool {
		return strings.Contains(string(sess.ring.Bytes()), marker)
	})
}

func TestShellReportsLastLocalWorkingDirectory(t *testing.T) {
	start, err := filepath.EvalSymlinks(t.TempDir())
	testutil.NoError(t, err)
	next := filepath.Join(start, "next directory")
	testutil.NoError(t, os.Mkdir(next, 0o700))
	updates := make(chan protocol.PTYSession, 8)
	mgr := NewManager(WithSessionCallback(func(meta protocol.PTYSession) { updates <- meta }))
	defer mgr.Shutdown()
	shell := startTestShell(t, mgr, "", StartOptions{
		Args: []string{"-i"}, Cwd: start, Env: map[string]string{"CWD_TEST_DEST": next}, DisableMirror: true,
	})
	writeInput(t, shell, "cd \"$CWD_TEST_DEST\"\n")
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
	testutil.NoError(t, os.WriteFile(agy, []byte(`#!/bin/sh
while [ ! -e "$AGY_TEST_CONTROL/output" ]; do sleep 0.05; done
printf 'AGY_OUTPUT\n'
while [ ! -e "$AGY_TEST_CONTROL/exit" ]; do sleep 0.05; done
`), 0o755))
	unblock := func(dir, stage string) {
		t.Helper()
		testutil.NoError(t, os.WriteFile(filepath.Join(dir, stage), nil, 0o600))
	}

	events := make(chan protocol.PTYActivity, 100)
	mgr := NewManager(WithActivityCallback(func(activity protocol.PTYActivity) { events <- activity }))
	mgr.silenceDuration = 120 * time.Millisecond
	defer mgr.Shutdown()

	start := func(command, control string) *Session {
		t.Helper()
		testutil.NoError(t, os.Mkdir(control, 0o700))
		return startTestShell(t, mgr, "", StartOptions{
			Command: command, Env: map[string]string{"AGY_TEST_CONTROL": control, "PS1": "FOREGROUND_PROMPT> "}, DisableMirror: true,
		})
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
	writeInput(t, shell, "/bin/stty -echo; printf 'QUIET_%s\\n' READY\n")
	waitRing(t, shell, "QUIET_READY")
	waitActivity(shell, "shell", protocol.AgentTabIdle, false)
	writeInput(t, shell, strconv.Quote(agy)+"\n")
	// Idle remains idle. The SSE callback still needs the provider change.
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabIdle, false)
	firstPID, _ := shell.foregroundProgram()
	_, err := shell.ReportAGYActivityContext(protocol.AGYActivityContext{
		PID: firstPID, Revision: 1, ConversationID: "first-job",
	})
	testutil.NoError(t, err)
	if activity := shell.Metadata().Activity; activity.ForegroundProvider != protocol.AgentAntigravity {
		t.Fatalf("activity read after the manual launch = %+v", activity)
	}
	unblock(manualControl, "output")
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabWorking, false)
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabIdle, false)
	_, err = mgr.ReportActivity(shell.ID(), protocol.AgentTabWaiting, "agy:PermissionRequest")
	testutil.NoError(t, err)
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabWaiting, true)
	unblock(manualControl, "exit")
	waitActivity(shell, "shell", protocol.AgentTabIdle, false)
	act, err := mgr.ReportActivity(shell.ID(), protocol.AgentTabWaiting, "agy:PermissionRequest")
	testutil.NoError(t, err)
	if act.ForegroundProvider != "shell" || act.State != protocol.AgentTabIdle || act.HookDriven {
		t.Fatalf("late AGY hook affected the recovered shell: %+v", act)
	}
	if activity := shell.Metadata().Activity; activity.ForegroundProvider != "shell" || activity.HookDriven {
		t.Fatalf("activity read after AGY exit = %+v", activity)
	}

	// A separate foreground job can mention "agy" in an ordinary argument.
	// Keep that job quiet and alive until the watcher reports its own provider.
	writeInput(t, shell, "/bin/sh -c 'IFS= read -r release' "+strconv.Quote(agy)+"\n")
	waitActivity(shell, "", protocol.AgentTabIdle, false)
	writeInput(t, shell, ":\n")
	waitActivity(shell, "shell", protocol.AgentTabIdle, false)

	_, err = mgr.ReportActivity(shell.ID(), protocol.AgentTabWaiting, "claude:PermissionRequest")
	testutil.NoError(t, err)
	waitActivity(shell, "shell", protocol.AgentTabWaiting, true)
	secondControl := filepath.Join(dir, "second-manual")
	testutil.NoError(t, os.Mkdir(secondControl, 0o700))
	writeInput(t, shell, "AGY_TEST_CONTROL="+strconv.Quote(secondControl)+" "+strconv.Quote(agy)+"\n")
	waitActivity(shell, protocol.AgentAntigravity, protocol.AgentTabIdle, false)
	secondPID, _ := shell.foregroundProgram()
	if firstPID == secondPID {
		t.Fatalf("two AGY jobs had the same foreground PID %d", firstPID)
	}
	_, err = shell.ReportAGYActivityContext(protocol.AGYActivityContext{
		PID: secondPID, Revision: 2, ConversationID: "second-job",
	})
	testutil.NoError(t, err)
	_, err = shell.ReportAGYActivityContext(protocol.AGYActivityContext{
		PID: firstPID, Revision: 3, ConversationID: "first-job",
	})
	if !protocol.IsCode(err, protocol.ErrConflict) || shell.Metadata().Activity.ForegroundSessionID != "second-job" {
		t.Fatalf("old job changed its replacement's conversation: %v", err)
	}
	unblock(secondControl, "output")
	unblock(secondControl, "exit")
}

func TestCodexForegroundProgram(t *testing.T) {
	for _, tc := range []struct {
		name       string
		argv       []string
		foreground bool
		resumeArgs []string
	}{
		{name: "native", argv: []string{"/opt/bin/codex", "resume", "native"}, foreground: true, resumeArgs: []string{"resume", "native"}},
		{name: "npm script", argv: []string{"node", "/opt/lib/node_modules/@openai/codex/bin/codex.js", "resume", "npm"}, foreground: true, resumeArgs: []string{"resume", "npm"}},
		{name: "npm symlink", argv: []string{"node", "/opt/bin/codex", "resume", "npm"}, foreground: true},
		{name: "node option", argv: []string{"node", "--require=/tmp/codex.js", "other.js"}},
		{name: "node argument", argv: []string{"node", "other.js", "/opt/bin/codex"}},
		{name: "shell argument", argv: []string{"/bin/sh", "-c", "sleep 1", "/opt/bin/codex"}},
		{name: "acp", argv: []string{"codex-acp", "codex"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isCodexProgram(tc.argv); got != tc.foreground {
				t.Fatalf("isCodexProgram(%q) = %t, want %t", tc.argv, got, tc.foreground)
			}
			if tc.foreground {
				args, ok := codexProgramArgs(tc.argv)
				if ok != (tc.resumeArgs != nil) || !slices.Equal(args, tc.resumeArgs) {
					t.Fatalf("codexProgramArgs(%q) = %q, %t; want %q, %t", tc.argv, args, ok, tc.resumeArgs, tc.resumeArgs != nil)
				}
			}
		})
	}
}

func TestShellForegroundCodexActivity(t *testing.T) {
	codex := filepath.Join(t.TempDir(), "codex")
	testutil.NoError(t, os.Symlink("/bin/sleep", codex))
	// This deliberately uses the holder's callback-free configuration.
	mgr := NewManager()
	mgr.silenceDuration = 120 * time.Millisecond
	defer mgr.Shutdown()
	shell := startTestShell(t, mgr, "", StartOptions{
		Args: []string{"-i"}, Env: map[string]string{"PS1": "FOREGROUND_PROMPT> "}, DisableMirror: true,
	})
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("terminal output: %q", shell.ring.Bytes())
		}
	})
	waitProvider := func(provider string, state protocol.AgentTabStatus) {
		t.Helper()
		waitUntil(t, 4*time.Second, "provider "+strconv.Quote(provider)+" in state "+string(state), func() bool {
			activity := mgr.List()[0].Activity
			return activity.ForegroundProvider == provider && activity.State == state && !activity.HookDriven
		})
	}
	report := func(source, provider string, state protocol.AgentTabStatus, hookDriven bool) {
		t.Helper()
		activity, err := mgr.ReportActivity(shell.ID(), protocol.AgentTabWaiting, source+":PermissionRequest")
		if err != nil || activity.ForegroundProvider != provider || activity.State != state || activity.HookDriven != hookDriven {
			t.Fatalf("hook from %s changed activity to %+v (%v), want provider %s, state %s, hook driven %t",
				source, activity, err, provider, state, hookDriven)
		}
	}

	writeInput(t, shell, "/bin/stty -echo; printf 'QUIET_%s\\n' READY\n")
	waitRing(t, shell, "QUIET_READY")
	waitProvider("shell", protocol.AgentTabIdle)
	writeInput(t, shell, "printf 'CODEX_%s\\n' STARTED; "+strconv.Quote(codex)+" 6\n")
	waitRing(t, shell, "CODEX_STARTED")
	waitProvider(protocol.AgentCodex, protocol.AgentTabIdle)
	report(protocol.AgentAntigravity, protocol.AgentCodex, protocol.AgentTabIdle, false)
	report(protocol.AgentCodex, protocol.AgentCodex, protocol.AgentTabWaiting, true)
	writeInput(t, shell, "\x03")
	waitProvider("shell", protocol.AgentTabIdle)
	report(protocol.AgentCodex, "shell", protocol.AgentTabIdle, false)

	writeInput(t, shell, "/bin/sh -c '/bin/sleep 1; :' "+strconv.Quote(codex)+"\n")
	waitProvider("", protocol.AgentTabIdle)
	waitProvider("shell", protocol.AgentTabIdle)

	// Quote the assignment to keep interactive Bash from expanding "!".
	writeInput(t, shell, strconv.Quote(codex)+" 6 & eval 'bg=$!'; kill -0 \"$bg\" && printf 'BACKGROUND_%s\\n' READY\n")
	waitRing(t, shell, "BACKGROUND_READY")
	waitProvider("shell", protocol.AgentTabIdle)
	report(protocol.AgentCodex, "shell", protocol.AgentTabIdle, false)
	writeInput(t, shell, "kill \"$bg\"\n")
}

func TestSetForegroundSessionUpdatesAgentNotShell(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("foreground process detection uses macOS proc_pidinfo")
	}
	dir := t.TempDir()
	codex := filepath.Join(dir, "codex")
	testutil.NoError(t, os.WriteFile(codex, []byte("#!/bin/sh\nexec /bin/sleep 6\n"), 0o755))

	mgr := NewManager()
	defer mgr.Shutdown()

	// Directly launched resumed agent starts with launch-argv session A, then hook updates to B.
	agent, err := mgr.Start(StartOptions{
		ID: "agent-direct", Command: codex, Args: []string{"resume", "sess-a"}, Cwd: dir, DisableMirror: true,
	})
	testutil.NoError(t, err)
	defer func() { _ = agent.Close() }()
	if got := agent.Metadata().Activity.ForegroundSessionID; got != "sess-a" {
		t.Fatalf("initial ForegroundSessionID = %q, want sess-a", got)
	}
	agent.SetForegroundSession(protocol.AgentCodex, "sess-b")
	if got := agent.Metadata().Activity.ForegroundSessionID; got != "sess-b" {
		t.Fatalf("after hook ForegroundSessionID = %q, want sess-b", got)
	}

	// Shell in foreground must ignore agent session updates so stale hooks cannot spoof foreground provider.
	shell, err := mgr.Start(StartOptions{
		ID: "shell-fg", Command: "/bin/sh", Args: []string{"-i"}, Cwd: dir, DisableMirror: true,
	})
	testutil.NoError(t, err)
	defer func() { _ = shell.Close() }()
	shell.SetForegroundSession(protocol.AgentCodex, "stale-sess")
	meta := shell.Metadata()
	if meta.Activity == nil || meta.Activity.ForegroundProvider != "shell" || meta.Activity.ForegroundSessionID != "" {
		t.Fatalf("shell foreground spoofed by hook: %+v", meta.Activity)
	}
}
