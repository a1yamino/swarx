package daemon

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
)

func (s *Server) maybeBindManagedSession(r *http.Request, taskID string) {
	raw := r.Header.Get(protocol.HeaderManagedSession)
	if raw == "" {
		return
	}
	var evidence protocol.ManagedSession
	if len(raw) > 1024 || json.Unmarshal([]byte(raw), &evidence) != nil ||
		(evidence.TaskID != "" && evidence.TaskID != taskID) ||
		r.Header.Get(protocol.HeaderLeadSource) != "pty:"+evidence.PTYID {
		return
	}
	host, err := s.terminalHost(r.Context(), false)
	if err != nil || host == nil {
		return
	}
	if err := host.ObserveManagedBinding(r.Context(), evidence.PTYID, taskID, evidence, func(binding protocol.SessionBinding) (bool, error) {
		stored, err := s.coord.RecordManagedBinding(r.Context(), binding)
		if err == nil && stored {
			tabID := strings.TrimSpace(evidence.TabID)
			if tabID == "" {
				tabID = strings.TrimSpace(r.Header.Get(protocol.HeaderTabID))
			}
			s.syncManagedBindingToTab(r.Context(), tabID, binding)
		}
		return stored, err
	}); err != nil {
		slog.WarnContext(r.Context(), "could not record managed terminal session", "task_id", taskID, "error", err)
	}
}

// maybeBindExternalLeadSession records an external foreground agent session
// mapping only on ownership-establishing actions (task creation or takeover),
// never on read-only status/get requests.
func (s *Server) maybeBindExternalLeadSession(ctx context.Context, source, taskID string) {
	if s.store == nil || taskID == "" {
		return
	}
	binding, ok := store.ExternalLeadSessionBinding(source, taskID)
	if !ok {
		return
	}
	if task, err := s.store.GetTask(ctx, taskID); err == nil {
		if ws, err := s.store.GetWorkspace(ctx, task.WorkspaceID); err == nil && strings.TrimSpace(ws.RootPath) != "" {
			binding.Cwd = ws.RootPath
		}
	}
	if _, err := s.coord.RecordManagedBinding(ctx, binding); err != nil {
		slog.WarnContext(ctx, "could not record external agent session binding", "task_id", taskID, "source", source, "error", err)
	}
}

func (s *Server) syncManagedBindingToTab(ctx context.Context, tabID string, binding protocol.SessionBinding) {
	if s.store == nil || binding.ExternalSessionID == "" {
		return
	}
	updated, err := s.store.SyncManagedTab(ctx, tabID, binding)
	if err == nil && updated.RecoveryPTYID == binding.PTYSessionID {
		s.coord.Events().PublishStream(protocol.StreamTabUpdated, updated.ActiveTaskID, updated)
	}
}

func (s *Server) maybeUpgradeImportedAGYSession(ctx context.Context, meta protocol.PTYSession) {
	if s.store == nil || meta.Recovery == nil || meta.Recovery.State != "imported" ||
		meta.Recovery.ConversationID == "" || meta.Recovery.SourceConversationID == "" {
		return
	}
	resumeArgv := []string{"agy", "--conversation", meta.Recovery.ConversationID}
	tabID := meta.TabID
	if meta.Activity != nil && meta.Activity.AGYContext != nil {
		if meta.Activity.AGYContext.SkipPermissions {
			resumeArgv = append(resumeArgv, "--dangerously-skip-permissions")
		}
		if current := meta.Activity.AGYContext.ConversationID; current != "" && current != meta.Recovery.ConversationID {
			// A recorded import updates its task history without retargeting
			// a foreground chat the user has selected since the import.
			tabID = ""
		}
	} else if host, err := s.terminalHost(ctx, false); err == nil && host != nil {
		if skips, err := host.SkipsPermissions(ctx, meta.ID, meta.TaskID); err == nil && skips {
			resumeArgv = append(resumeArgv, "--dangerously-skip-permissions")
		}
	}
	taskID := defaultStr(meta.Recovery.SourceTaskID, meta.TaskID)
	updatedTab, updatedTask, err := s.store.UpgradeImportedAGYSession(
		ctx, taskID, tabID, meta.ID,
		meta.Recovery.SourceConversationID, meta.Recovery.ConversationID, meta.Cwd, resumeArgv,
	)
	if err != nil {
		slog.WarnContext(ctx, "could not upgrade imported AGY session binding", "pty_id", meta.ID, "error", err)
		return
	}
	if updatedTab != nil {
		s.coord.Events().PublishStream(protocol.StreamTabUpdated, updatedTab.ActiveTaskID, *updatedTab)
	}
	if updatedTask {
		tid := taskID
		if tid == "" && updatedTab != nil {
			tid = updatedTab.ActiveTaskID
		}
		if tid != "" {
			if task, err := s.store.GetTask(ctx, tid); err == nil {
				s.coord.Events().PublishStream(protocol.StreamTaskUpdated, tid, task)
			}
		}
	}
}
