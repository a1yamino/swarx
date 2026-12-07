package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/egoist/mygo"

	"github.com/a1yamino/swarx/internal/desktop"
	"github.com/a1yamino/swarx/internal/protocol"
)

type trayWorkbenchTarget struct {
	TaskID   string                      `json:"task_id"`
	Tab      *int                        `json:"tab,omitempty"`
	WorkerID string                      `json:"worker_id,omitempty"`
	Merge    *protocol.MergeConflictInfo `json:"merge,omitempty"`
}

func decodeTrayTarget(encoded, taskID string) trayWorkbenchTarget {
	if encoded != "" {
		var target trayWorkbenchTarget
		if err := json.Unmarshal([]byte(encoded), &target); err == nil && target.TaskID != "" {
			return target
		}
		log.Print("ignoring invalid --tray-target")
	}
	return trayWorkbenchTarget{TaskID: taskID}
}

func macOSWorkbenchBundle(executable string) (bundle string, isTray bool) {
	if runtime.GOOS != "darwin" {
		return "", false
	}
	macOS := filepath.Dir(executable)
	contents := filepath.Dir(macOS)
	app := filepath.Dir(contents)
	if filepath.Base(macOS) != "MacOS" || filepath.Base(contents) != "Contents" || filepath.Ext(app) != ".app" {
		return "", false
	}
	parent := filepath.Dir(filepath.Dir(filepath.Dir(app)))
	if filepath.Ext(parent) == ".app" && desktop.TrayExecutablePath(parent) == executable {
		return parent, true
	}
	return app, false
}

func openTrayBundle(bundle, socket string) error {
	return runOpen("-g", "-a", bundle, "--args", "--socket", socket)
}

func runOpen(args ...string) error {
	output, err := exec.Command("/usr/bin/open", args...).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (s *guiShell) openWorkbench(ctx context.Context, target trayWorkbenchTarget) {
	if s.workbenchBundle == "" {
		s.closeTrayFlyout()
		s.ensureWindow(ctx)
		s.wb.focusWorkbenchTarget(target)
		return
	}
	go func() {
		// A new invocation forwards the socket/target arguments through mygo's
		// single-instance lock even when Launch Services has a workbench open.
		args := []string{"-n", "-a", s.workbenchBundle, "--args", "--socket", s.wb.client.SocketPath()}
		if target.TaskID != "" {
			encoded, err := json.Marshal(target)
			if err != nil {
				s.wb.setNotice(fmt.Sprintf("无法打开工作台：%v", err))
				return
			}
			args = append(args, "--tray-target", string(encoded))
		}
		if err := runOpen(args...); err != nil {
			s.wb.setNotice(fmt.Sprintf("无法打开工作台：%v", err))
			return
		}
		mygo.RunOnMain(s.closeTrayFlyout)
	}()
}

func (w *Workbench) focusWorkbenchTarget(target trayWorkbenchTarget) {
	taskID := strings.TrimSpace(target.TaskID)
	if taskID == "" {
		return
	}
	target.TaskID = taskID
	w.cmdPalette.open = false
	w.policyPopoverOpen = false
	w.page = pageWorkbench

	applyTargetOverlay := func() {
		if target.Tab != nil && *target.Tab >= sideTabBoard && *target.Tab <= sideTabDiff {
			w.sideTab = *target.Tab
		} else if target.Merge != nil {
			w.sideTab = sideTabDiff
		} else {
			w.sideTab = sideTabBoard
		}
		w.inspectorOverride[taskID] = true
		w.focusedWorkerID = target.WorkerID
		if target.Merge != nil {
			w.showMergeDiff(taskID, *target.Merge)
		}
	}

	w.mu.Lock()
	var task protocol.Task
	foundTask := false
	for _, tk := range w.store.tasks {
		if tk.ID == taskID {
			task = tk
			foundTask = true
			break
		}
	}
	binding := w.store.bindingForTaskLocked(taskID)
	existing := w.store.openTabForTaskOrSessionLocked(taskID, binding)
	wsPath := w.resolveTaskWorkspacePathLocked(task, binding)
	w.mu.Unlock()

	if existing != nil {
		w.selectTab(existing.ID)
		applyTargetOverlay()
		w.focusTerminal = true
		w.requestRedraw()
		return
	}

	// Select task for right-side inspector review without adding a sidebar row
	// or spawning a plain shell. If the task has a recorded resumable agent
	// session, also launch its resumed terminal asynchronously.
	w.mu.Lock()
	w.store.activeTabID = ""
	w.store.reviewTaskID = taskID
	w.store.activeTaskID = taskID
	if !foundTask {
		w.store.tasks = append([]protocol.Task{{ID: taskID}}, w.store.tasks...)
	}
	w.store.bump()
	w.mu.Unlock()
	w.resetTaskView()
	applyTargetOverlay()
	w.requestRedraw()

	if binding != nil && len(binding.ResumeArgv) > 0 && w.client != nil {
		targetCopy := target
		if !foundTask {
			task.ID = taskID
		}
		w.resumeTaskInNewTab(task, *binding, wsPath, true, &targetCopy)
		return
	}
	if w.client != nil {
		w.runAction(func(ctx context.Context) {
			_ = w.RefreshTask(ctx, taskID)
		})
	}
}

// Update the status item from the daemon snapshot even with no flyout rendered.
func (s *guiShell) refreshTrayChrome() {
	mygo.RunOnMain(func() {
		items := s.wb.trayAttention()
		s.mu.Lock()
		tray := s.tray
		countChanged := s.lastAttnCount != len(items)
		s.lastAttnCount = len(items)
		s.lastTopItems = items[:min(len(items), 3)]
		s.mu.Unlock()
		if tray != nil && countChanged {
			title := ""
			if len(items) > 0 {
				title = fmt.Sprintf(" %d", len(items))
			}
			tray.SetTitle(title)
		}
	})
}

func (w *Workbench) trayAttention() []AttentionItem {
	w.mu.Lock()
	defer w.mu.Unlock()
	var items []AttentionItem
	for _, task := range w.store.tasks {
		if task.Archived {
			continue
		}
		var snapshot *protocol.TaskSnapshot
		if snap, ok := w.store.snapshots[task.ID]; ok {
			snapshot = &snap
		}
		seq, escalated := w.store.escalations[task.ID]
		if item := EvaluateTaskAttention(task, snapshot, w.store.inboxes[task.ID], w.store.boards[task.ID], escalated, seq); item != nil {
			items = append(items, *item)
		}
	}
	slices.SortStableFunc(items, compareAttentionItems)
	return items
}
