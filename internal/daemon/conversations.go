package daemon

import (
	"context"
	"net/http"
	"net/url"
	"path/filepath"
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
	segment := strings.TrimSuffix(strings.TrimPrefix(r.URL.EscapedPath(), protocol.PathWorkspaces+"/"), "/")
	id, err := url.PathUnescape(segment)
	if err != nil || strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
		writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "请指定要删除的项目 ID"))
		return
	}
	if err := s.deleteWorkspace(r.Context(), id); err != nil {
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
	if err := s.coord.DeleteTask(ctx, taskID, s.terminalBlocker(ctx, sessions)); err != nil {
		return err
	}
	s.closeDeletedTerminals(sessions, map[string]bool{taskID: true}, nil)
	s.coord.Events().PublishStream(protocol.StreamTaskListUpdated, "", nil)
	return nil
}

func (s *Server) deleteWorkspace(ctx context.Context, id string) error {
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()

	ws, err := s.store.GetWorkspace(ctx, id)
	if err != nil {
		if protocol.IsCode(err, protocol.ErrNotFound) {
			return protocol.NewError(protocol.ErrNotFound, "项目已不存在，请刷新列表")
		}
		return err
	}
	sessions := s.conversationTerminals()
	// Also check unbound terminals in this workspace. Let the coordinator
	// match terminals in other directories by their owning task.
	var outside []protocol.PTYSession
	for _, sess := range sessions {
		if !terminalInWorkspace(sess, ws) {
			outside = append(outside, sess)
		} else if s.terminalBlocksDeletion(ctx, sess) {
			return protocol.NewError(protocol.ErrConflict, "项目有正在使用的终端，请先结束命令或退出终端")
		}
	}
	ids, err := s.coord.DeleteWorkspace(ctx, id, s.terminalBlocker(ctx, outside))
	if err != nil {
		return err
	}
	tasks := make(map[string]bool, len(ids))
	for _, id := range ids {
		tasks[id] = true
	}
	s.closeDeletedTerminals(sessions, tasks, &ws)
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

func (s *Server) terminalBlocker(ctx context.Context, sessions []protocol.PTYSession) func(string) bool {
	return func(taskID string) bool {
		for _, sess := range sessions {
			if sess.TaskID == taskID && s.terminalBlocksDeletion(ctx, sess) {
				return true
			}
		}
		return false
	}
}

func (s *Server) terminalBlocksDeletion(ctx context.Context, meta protocol.PTYSession) bool {
	if meta.Status == protocol.PTYExited {
		return false
	}
	session, ok := s.ptyMgr.Get(meta.ID)
	return ok && !session.IdleInteractiveShell(ctx)
}

func terminalInWorkspace(session protocol.PTYSession, ws protocol.Workspace) bool {
	path := strings.TrimSpace(session.WorkspaceID)
	if path == "" {
		path = session.Cwd
	}
	absolute, err := filepath.Abs(path)
	return path == ws.ID || (err == nil && path != "" && absolute == ws.RootPath)
}

func (s *Server) closeDeletedTerminals(sessions []protocol.PTYSession, tasks map[string]bool, ws *protocol.Workspace) {
	for _, sess := range sessions {
		if tasks[sess.TaskID] || (ws != nil && terminalInWorkspace(sess, *ws)) {
			_ = s.ptyMgr.CloseSession(sess.ID)
		}
	}
}
