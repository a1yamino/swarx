package main

import (
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

// AgentTabVisualState summarizes the resolved 4-state indicator light and
// offline cue for an Agent tab.
type AgentTabVisualState struct {
	Status  protocol.AgentTabStatus
	Offline bool
}

// EvaluateAgentTabStatus resolves the deterministic 4-state indicator light for
// an Agent tab or fallback task row. Priority is strictly:
// error > waiting > working > idle.
//
// Non-delegable redline permission requests stay in `waiting` (yellow) so
// approval gates stay distinct from crashes/failures (`error`), which matches
// the Swarm triage card where the redline badge lives.
func EvaluateAgentTabStatus(
	tab *protocol.AgentTab,
	pty *protocol.PTYSession,
	activity *protocol.PTYActivity,
	snap *protocol.TaskSnapshot,
	inbox *protocol.InboxResponse,
) AgentTabVisualState {
	_ = tab
	if activity == nil && pty != nil && pty.Activity != nil {
		activity = pty.Activity
	}
	var exitCode *int
	if activity != nil && activity.ExitCode != nil {
		exitCode = activity.ExitCode
	} else if pty != nil && pty.Activity != nil && pty.Activity.ExitCode != nil {
		exitCode = pty.Activity.ExitCode
	}
	runningPTY := pty != nil && pty.Status == protocol.PTYRunning
	exitedPTY := pty != nil && pty.Status == protocol.PTYExited
	cleanExit := exitedPTY && (exitCode == nil || *exitCode == 0)
	nonZeroExit := exitedPTY && exitCode != nil && *exitCode != 0
	offline := pty == nil || !runningPTY

	// 1. Error (Red): non-zero exit, failed/quota-exhausted worker, rework
	// escalation, failed task, merge conflict, or explicit error activity.
	if nonZeroExit {
		return AgentTabVisualState{Status: protocol.AgentTabError, Offline: true}
	}
	if activity != nil && activity.State == protocol.AgentTabError && !cleanExit {
		return AgentTabVisualState{Status: protocol.AgentTabError, Offline: offline}
	}
	if snap != nil {
		if snap.Task.Status == protocol.TaskFailed {
			return AgentTabVisualState{Status: protocol.AgentTabError, Offline: offline}
		}
		if !snap.Task.Status.Closed() {
			reworkLimit := snap.Task.ReworkLimit
			if reworkLimit <= 0 {
				reworkLimit = protocol.DefaultReworkLimit
			}
			for _, wk := range activeRoundWorkers(snap) {
				if wk.Status == protocol.WorkerFailed ||
					wk.Status == protocol.WorkerQuotaExhausted ||
					wk.ReworkCount >= reworkLimit {
					return AgentTabVisualState{Status: protocol.AgentTabError, Offline: offline}
				}
			}
		}
	}
	if inbox != nil {
		for _, m := range inbox.WaitingMerge {
			if strings.EqualFold(strings.TrimSpace(m.Reason), "merge_conflict") {
				return AgentTabVisualState{Status: protocol.AgentTabError, Offline: offline}
			}
		}
	}

	// 2. Waiting (Yellow): pending permission (including NonDelegable redline),
	// clarification, waiting confirmation/merge, blocked worker, or hook wait.
	if activity != nil && activity.State == protocol.AgentTabWaiting && !cleanExit {
		return AgentTabVisualState{Status: protocol.AgentTabWaiting, Offline: offline}
	}
	if snap != nil {
		if snap.Task.Status == protocol.TaskWaitingConfirmation || snap.Task.Status == protocol.TaskWaitingMerge {
			return AgentTabVisualState{Status: protocol.AgentTabWaiting, Offline: offline}
		}
		for _, perm := range snap.PendingPermissions {
			if perm.Decision == "" || perm.Decision == protocol.DecisionPending {
				return AgentTabVisualState{Status: protocol.AgentTabWaiting, Offline: offline}
			}
		}
		if !snap.Task.Status.Closed() {
			for _, wk := range activeRoundWorkers(snap) {
				if wk.Status.Blocked() {
					return AgentTabVisualState{Status: protocol.AgentTabWaiting, Offline: offline}
				}
			}
		}
	}
	if inbox != nil {
		if len(inbox.PendingPermissions) > 0 || len(inbox.PendingClarifications) > 0 || len(inbox.WaitingMerge) > 0 {
			return AgentTabVisualState{Status: protocol.AgentTabWaiting, Offline: offline}
		}
	}

	// 3. Working (Green): active PTY burst/hook turn or active round worker.
	if activity != nil && activity.State == protocol.AgentTabWorking && runningPTY {
		return AgentTabVisualState{Status: protocol.AgentTabWorking, Offline: false}
	}
	if snap != nil && !snap.Task.Status.Closed() {
		for _, wk := range activeRoundWorkers(snap) {
			if wk.Status.Active() {
				return AgentTabVisualState{Status: protocol.AgentTabWorking, Offline: offline}
			}
		}
	}

	// 4. Idle (Blue): live & idle -> solid blue; unstarted or exit 0 -> ring + muted.
	return AgentTabVisualState{Status: protocol.AgentTabIdle, Offline: offline}
}

func activeRoundWorkers(snap *protocol.TaskSnapshot) []protocol.Worker {
	if snap == nil {
		return nil
	}
	if snap.Task.Round <= 0 {
		return snap.Workers
	}
	out := make([]protocol.Worker, 0, len(snap.Workers))
	for _, wk := range snap.Workers {
		if wk.Round <= 0 || wk.Round == snap.Task.Round {
			out = append(out, wk)
		}
	}
	return out
}
