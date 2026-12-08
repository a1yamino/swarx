package daemon

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"reflect"
	"slices"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/ptyhost"
)

func (s *Server) wakeTerminals() {
	select {
	case s.terminalWake <- struct{}{}:
	default:
	}
}

func (s *Server) watchTerminals(ctx context.Context) {
	defer close(s.terminalDone)
	tick := time.NewTicker(750 * time.Millisecond)
	defer tick.Stop()
	for {
		force := false
		select {
		case <-ctx.Done():
			return
		case <-s.terminalWake:
			force = true
		case <-tick.C:
		}
		s.syncRetainedTerminals(ctx, force)
	}
}

func (s *Server) syncRetainedTerminals(ctx context.Context, force bool) {
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	if err := s.reconcileTerminals(ctx, force); err != nil && ctx.Err() == nil {
		slog.Warn("terminal host reconciliation failed", "error", err)
	}
}

// The host's complete inventory is authoritative only after a successful
// handshake. A timeout or incompatible host must never trigger new processes.
func (s *Server) reconcileTerminals(ctx context.Context, force bool) error {
	host, sessions, err := s.liveTerminals(ctx)
	if err != nil {
		return err
	}
	instance := ""
	remote, _ := host.(*ptyhost.Remote)
	if remote != nil {
		instance = remote.InstanceID
	}
	full := force || s.lastTerminals == nil || instance != s.lastHolderID || len(sessions) != len(s.lastTerminals)
	current := make(map[string]protocol.PTYSession, len(sessions))
	var exited []string
	for _, meta := range sessions {
		current[meta.ID] = meta
		prev, known := s.lastTerminals[meta.ID]
		if !known || prev.Status != meta.Status {
			full = true
		}
		if !known || prev.Status != meta.Status || prev.Rows != meta.Rows || prev.Cols != meta.Cols || prev.LastLocalCwd != meta.LastLocalCwd || exitCodeChanged(prev, meta) {
			err := s.store.RecordTerminalState(ctx, meta)
			if protocol.IsCode(err, protocol.ErrNotFound) {
				// A process may have started just before the old daemon stopped.
				// Conversely a deliberate deletion can have committed before its
				// final host event. Acknowledge that exit without recreating history.
				removed, checkErr := s.terminalParentRemoved(ctx, meta)
				if checkErr != nil {
					return checkErr
				}
				if removed {
					if meta.Status == protocol.PTYExited {
						exited = append(exited, meta.ID)
					}
					continue
				}
				err = s.registerPTYSession(ctx, meta, meta.WorkspaceID)
			}
			if err != nil {
				return err
			}
			s.coord.Events().PublishStream(protocol.StreamPTYUpdated, meta.TaskID, meta)
			s.publishTerminalTab(ctx, meta.ID)
		} else if !reflect.DeepEqual(prev.Recovery, meta.Recovery) {
			s.coord.Events().PublishStream(protocol.StreamPTYUpdated, meta.TaskID, meta)
		}
		if meta.Recovery != nil && meta.Recovery.State == "imported" &&
			(!known || !reflect.DeepEqual(prev.Recovery, meta.Recovery)) {
			s.maybeUpgradeImportedAGYSession(ctx, meta)
		}
		if err := s.syncAGYActivityContext(ctx, host, &meta); err != nil {
			return err
		}
		current[meta.ID] = meta
		if meta.Activity != nil && !sameTerminalActivity(prev.Activity, meta.Activity) {
			s.coord.Events().PublishStream(protocol.StreamPTYActivity, meta.ID, *meta.Activity)
		}
		if meta.Status == protocol.PTYExited && (!known || full || exitCodeChanged(prev, meta)) {
			exited = append(exited, meta.ID)
		}
	}
	if full {
		if err := s.reconcileMissingTerminals(ctx, current); err != nil {
			return err
		}
	}
	if len(exited) > 0 {
		if err := remote.Acknowledge(ctx, exited); err != nil {
			return err
		}
	}
	s.lastHolderID = instance
	s.lastTerminals = current
	return nil
}

func (s *Server) terminalParentRemoved(ctx context.Context, meta protocol.PTYSession) (bool, error) {
	_, err := s.store.GetWorkspace(ctx, meta.WorkspaceID)
	if err == nil && meta.TaskID != "" {
		_, err = s.store.GetTask(ctx, meta.TaskID)
	}
	if err == nil && meta.TabID != "" {
		_, err = s.store.GetAgentTab(ctx, meta.TabID)
	}
	if protocol.IsCode(err, protocol.ErrNotFound) {
		return true, nil
	}
	return false, err
}

func sameTerminalActivity(a, b *protocol.PTYActivity) bool {
	if a == nil || b == nil {
		return a == b
	}
	// PTY output timestamps may advance on every read even when the visible
	// activity is unchanged. Never publish one desktop event per buffer read.
	return a.State == b.State && a.Source == b.Source && a.HookDriven == b.HookDriven &&
		a.ForegroundProvider == b.ForegroundProvider && a.ForegroundSessionID == b.ForegroundSessionID &&
		reflect.DeepEqual(a.AGYContext, b.AGYContext) &&
		reflect.DeepEqual(a.ExitCode, b.ExitCode)
}

func exitCodeChanged(a, b protocol.PTYSession) bool {
	return b.Activity != nil && b.Activity.ExitCode != nil &&
		(a.Activity == nil || !reflect.DeepEqual(a.Activity.ExitCode, b.Activity.ExitCode))
}

func (s *Server) publishTerminalTab(ctx context.Context, id string) {
	if tab, err := s.store.GetAgentTabByPTYSession(ctx, id); err == nil {
		if tab.TerminalStatus == protocol.PTYExited {
			s.recoveryErrors.Delete(tab.ID)
		}
		s.withRecoveryError(&tab)
		s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
	}
}

func (s *Server) withRecoveryError(tab *protocol.AgentTab) {
	if msg, ok := s.recoveryErrors.Load(tab.ID); ok && tab.TerminalStatus == protocol.PTYLost {
		tab.RecoveryError = msg.(string)
	}
}

func (s *Server) queueTerminalRecovery(tabID string) {
	s.recoveryErrors.Delete(tabID)
	s.wakeTerminals()
}

func (s *Server) reconcileMissingTerminals(ctx context.Context, current map[string]protocol.PTYSession) error {
	tracked, err := s.store.ListTrackedPTYs(ctx)
	if err != nil {
		return err
	}
	for _, old := range tracked {
		if _, alive := current[old.ID]; alive || old.Status == protocol.PTYLost {
			continue
		}
		old.Status, old.Activity = protocol.PTYLost, nil
		if err := s.store.RecordTerminalState(ctx, old); err != nil {
			return err
		}
		s.coord.Events().PublishStream(protocol.StreamPTYUpdated, old.TaskID, old)
		s.publishTerminalTab(ctx, old.ID)
	}
	tabs, err := s.store.ListAgentTabs(ctx, "", true)
	if err != nil {
		return err
	}
	// Prefer the latest start if the daemon went away between process creation
	// and recording the tab pointer. An older retained instance must never
	// reclaim a tab that already points at a newer one.
	newest := make(map[string]protocol.PTYSession)
	for _, meta := range current {
		prev := newest[meta.TabID]
		if meta.TabID != "" && (prev.ID == "" || meta.CreatedAt.After(prev.CreatedAt)) {
			newest[meta.TabID] = meta
		}
	}
	for _, tab := range tabs {
		if candidate, ok := newest[tab.ID]; ok && candidate.ID != tab.PTYSessionID {
			prev, err := s.store.GetPTYSession(ctx, tab.PTYSessionID)
			if err != nil && !protocol.IsCode(err, protocol.ErrNotFound) {
				return err
			}
			if prev.ID == "" || candidate.CreatedAt.After(prev.CreatedAt) {
				if _, err := s.store.SetStartedTabPTY(ctx, tab.ID, candidate); err != nil {
					return err
				}
				s.recoveryErrors.Delete(tab.ID)
				s.publishTerminalTab(ctx, candidate.ID)
				continue
			}
		}
		if tab.TerminalStatus != protocol.PTYLost || current[tab.PTYSessionID].Status == protocol.PTYRunning {
			continue
		}
		if _, failed := s.recoveryErrors.Load(tab.ID); failed {
			continue
		}
		if err := s.restoreTerminal(ctx, tab); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			s.recoveryErrors.Store(tab.ID, err.Error())
			s.publishTerminalTab(ctx, tab.PTYSessionID)
		}
	}
	return nil
}

func (s *Server) restoreTerminal(ctx context.Context, tab protocol.AgentTab) error {
	old, err := s.store.GetPTYSession(ctx, tab.PTYSessionID)
	if err != nil {
		return err
	}
	argv, err := nativeRecoveryArgv(tab)
	if err != nil {
		return err
	}
	cwd := old.Cwd
	if len(argv) == 0 {
		if old.LastLocalCwd != "" {
			cwd = old.LastLocalCwd
		}
	} else if tab.Cwd != "" {
		cwd = tab.Cwd
	}
	if stat, err := os.Stat(cwd); err != nil || !stat.IsDir() {
		return fmt.Errorf("恢复目录不可用：%s", cwd)
	}
	req := protocol.CreatePTYRequest{
		TabID: tab.ID, TaskID: tab.ActiveTaskID, Cwd: cwd,
		Cols: old.Cols, Rows: old.Rows, Argv: argv,
		Env: map[string]string{"SWARX_SOCKET": s.socketPath},
	}
	host, err := s.terminalHost(ctx, true)
	if err != nil {
		return err
	}
	newID := ptyhost.NewSessionID()
	meta, err := host.StartSession(ctx, req, newID, old.WorkspaceID)
	if err != nil {
		return err
	}
	if err := s.registerPTYSession(ctx, meta, old.WorkspaceID); err != nil {
		return err
	}
	if err := s.store.SetTabPTY(ctx, tab.ID, old.ID, newID); err != nil {
		// The selected instance is no longer eligible for this replacement.
		if endErr := host.EndSession(ctx, newID); endErr != nil {
			return fmt.Errorf("%w (end replacement: %v)", err, endErr)
		}
		return err
	}
	s.publishTerminalTab(ctx, newID)
	return nil
}

// Only an explicit native session binding can authorize automatic program
// recovery. Never replay the original command or an arbitrary resume template.
func nativeRecoveryArgv(tab protocol.AgentTab) ([]string, error) {
	if tab.PTYSessionID == "" || tab.RecoveryPTYID != tab.PTYSessionID {
		return nil, nil
	}
	if tab.ExternalSessionID == "" || protocol.NativeResumeID(tab.ResumeArgv) != tab.ExternalSessionID {
		return nil, fmt.Errorf("无法自动核验已绑定的恢复命令，请在工作台手动恢复")
	}
	return slices.Clone(tab.ResumeArgv), nil
}

func (s *Server) listTerminals(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	workspace, task := r.URL.Query().Get("workspace_id"), r.URL.Query().Get("task_id")
	_, sessions, err := s.liveTerminals(ctx)
	if err != nil {
		writeError(w, err)
		return
	}
	if s.holder != nil {
		history, err := s.store.ListRecentPTYs(ctx, workspace, task, 100)
		if err != nil {
			writeError(w, err)
			return
		}
		seen := make(map[string]bool, len(sessions))
		for _, meta := range sessions {
			seen[meta.ID] = true
		}
		for _, meta := range history {
			if !seen[meta.ID] {
				sessions = append(sessions, meta)
			}
		}
	}
	filtered := make([]protocol.PTYSession, 0, len(sessions))
	for _, meta := range sessions {
		if (workspace == "" || meta.WorkspaceID == workspace) && (task == "" || meta.TaskID == task) {
			filtered = append(filtered, meta)
		}
	}
	writeJSON(w, http.StatusOK, protocol.ListPTYResponse{Sessions: filtered})
}

// Caller serializes this with creation, reconciliation and deletion.
func (s *Server) endTerminal(ctx context.Context, id string) error {
	host, err := s.terminalHost(ctx, false)
	if err != nil {
		return err
	}
	if host != nil {
		if err := host.EndSession(ctx, id); err != nil && !protocol.IsCode(err, protocol.ErrNotFound) {
			return err
		}
	}
	if err := s.store.RecordTerminalState(ctx, protocol.PTYSession{ID: id, Status: protocol.PTYExited}); err != nil {
		return err
	}
	s.publishTerminalTab(ctx, id)
	s.wakeTerminals()
	return nil
}
