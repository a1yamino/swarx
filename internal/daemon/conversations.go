package daemon

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Server) handleConversationArchive(w http.ResponseWriter, r *http.Request, taskID string) {
	if r.Method != http.MethodPut {
		writeMethodNotAllowed(w, http.MethodPut)
		return
	}
	if err := s.requireConversationUser(r); err != nil {
		writeError(w, err)
		return
	}
	var req protocol.SetTaskArchivedRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		writeError(w, err)
		return
	}
	if req.Archived == nil {
		writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "请用 archived 指定归档或恢复"))
		return
	}
	if err := s.coord.SetTaskArchived(r.Context(), taskID, *req.Archived); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleWorkspaceDeletion(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		writeMethodNotAllowed(w, http.MethodDelete)
		return
	}
	if err := s.requireConversationUser(r); err != nil {
		writeError(w, err)
		return
	}
	path := r.URL.EscapedPath()
	base := protocol.PathWorkspaces + "/"
	projectPath := protocol.PathProjects + "/"
	wholeProject := strings.HasPrefix(path, projectPath)
	if wholeProject {
		base = projectPath
	}
	segment := strings.TrimSuffix(strings.TrimPrefix(path, base), "/")
	id, err := url.PathUnescape(segment)
	if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
		writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "请指定要删除的项目 ID"))
		return
	}
	if err := s.deleteWorkspaces(r.Context(), id, wholeProject); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleConversationDeletion(w http.ResponseWriter, r *http.Request, taskID string) {
	if err := s.requireConversationUser(r); err != nil {
		writeError(w, err)
		return
	}
	if err := s.deleteConversation(r.Context(), taskID); err != nil {
		writeError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) requireConversationUser(r *http.Request) error {
	if err := s.rejectIfWorkerRequest(r); err != nil {
		return err
	}
	if r.Header.Get(protocol.HeaderInteractiveUser) != "1" {
		return protocol.NewError(protocol.ErrForbidden, "请在 Swarx 桌面应用中执行这项管理操作")
	}
	return nil
}

func (s *Server) deleteConversation(ctx context.Context, taskID string) error {
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()

	sessions := s.conversationTerminals()
	if err := s.coord.DeleteTask(ctx, taskID, func(id string) bool {
		return s.taskTerminalBusy(ctx, sessions, id)
	}); err != nil {
		return err
	}
	s.closeDeletedTerminals(sessions, map[string]bool{taskID: true}, nil)
	s.coord.Events().PublishStream(protocol.StreamTaskListUpdated, "", nil)
	return nil
}

func (s *Server) deleteWorkspaces(ctx context.Context, id string, wholeProject bool) error {
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()

	sessions := s.conversationTerminals()
	var targets []protocol.Workspace
	var outside []protocol.PTYSession
	checkWorkspaces := func(workspaces []protocol.Workspace) error {
		targets = workspaces
		outside = outside[:0]
		for _, sess := range sessions {
			if !terminalInWorkspaces(sess, workspaces) {
				outside = append(outside, sess)
			} else if s.terminalBlocksDeletion(ctx, sess) {
				return protocol.NewError(protocol.ErrConflict, "项目有正在使用的终端，请先结束命令或退出终端")
			}
		}
		return nil
	}
	// A terminal in another workspace can still belong to a target task.
	ids, err := s.coord.DeleteWorkspaces(ctx, id, wholeProject, checkWorkspaces, func(taskID string) bool {
		return s.taskTerminalBusy(ctx, outside, taskID)
	})
	if err != nil {
		return err
	}
	tasks := make(map[string]bool, len(ids))
	for _, id := range ids {
		tasks[id] = true
	}
	s.closeDeletedTerminals(sessions, tasks, targets)
	s.coord.Events().PublishStream(protocol.StreamTaskListUpdated, "", nil)
	return nil
}

// The daemon's live PTY manager owns process state. Persisted running rows
// can survive a daemon restart after their processes have exited.
func (s *Server) conversationTerminals() []protocol.PTYSession {
	if s.ptyMgr == nil {
		return nil
	}
	return s.ptyMgr.List()
}

func (s *Server) taskTerminalBusy(ctx context.Context, sessions []protocol.PTYSession, taskID string) bool {
	for _, sess := range sessions {
		if sess.TaskID == taskID && s.terminalBlocksDeletion(ctx, sess) {
			return true
		}
	}
	return false
}

func (s *Server) terminalBlocksDeletion(ctx context.Context, meta protocol.PTYSession) bool {
	if meta.Status == protocol.PTYExited {
		return false
	}
	session, ok := s.ptyMgr.Get(meta.ID)
	return ok && !session.IdleInteractiveShell(ctx)
}

func terminalInWorkspaces(session protocol.PTYSession, workspaces []protocol.Workspace) bool {
	if len(workspaces) == 0 {
		return false
	}
	path := strings.TrimSpace(session.WorkspaceID)
	if path == "" {
		path = session.Cwd
	}
	absolute, err := filepath.Abs(path)
	return slices.ContainsFunc(workspaces, func(ws protocol.Workspace) bool {
		return path == ws.ID || (err == nil && path != "" && absolute == ws.RootPath)
	})
}

func (s *Server) closeDeletedTerminals(sessions []protocol.PTYSession, tasks map[string]bool, workspaces []protocol.Workspace) {
	for _, sess := range sessions {
		if tasks[sess.TaskID] || terminalInWorkspaces(sess, workspaces) {
			_ = s.ptyMgr.CloseSession(sess.ID)
		}
	}
}
