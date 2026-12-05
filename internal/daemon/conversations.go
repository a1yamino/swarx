package daemon

import (
	"context"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/worktree"
)

func (s *Server) handleConversationArchive(w http.ResponseWriter, r *http.Request) error {
	var req protocol.SetTaskArchivedRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	if req.Archived == nil {
		return protocol.NewError(protocol.ErrInvalidArgument, "请用 archived 指定归档或恢复")
	}
	if err := s.coord.SetTaskArchived(r.Context(), r.PathValue("taskID"), *req.Archived); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) handleEnsureWorkspace(w http.ResponseWriter, r *http.Request) error {
	var req protocol.EnsureWorkspaceRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	path := filepath.Clean(strings.TrimSpace(req.WorkspacePath))
	if !filepath.IsAbs(path) {
		return protocol.NewError(protocol.ErrInvalidArgument, "请指定项目目录的绝对路径")
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return protocol.NewError(protocol.ErrInvalidArgument, "请选择存在且可访问的项目目录")
	}
	ws, err := s.store.EnsureWorkspace(r.Context(), path)
	if err != nil {
		return err
	}
	s.coord.Events().PublishStream(protocol.StreamTaskListUpdated, "", nil)
	writeJSON(w, http.StatusOK, ws)
	return nil
}

func (s *Server) handleWorkspaceDiff(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("workspaceID")
	if strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
		return protocol.NewError(protocol.ErrInvalidArgument, "请指定项目 ID")
	}
	ws, err := s.store.GetWorkspace(r.Context(), id)
	if err != nil {
		return err
	}
	resp, err := worktree.WorkspaceDiff(r.Context(), ws.RootPath)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (s *Server) deleteWorkspaceRoute(scope sidebarDeletionScope) apiFunc {
	return func(w http.ResponseWriter, r *http.Request) error {
		id := r.PathValue("workspaceID")
		if strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
			return protocol.NewError(protocol.ErrInvalidArgument, "请指定要删除的项目 ID")
		}
		if err := s.deleteSidebarItem(r.Context(), id, scope); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *Server) handleConversationDeletion(w http.ResponseWriter, r *http.Request) error {
	if err := s.deleteSidebarItem(r.Context(), r.PathValue("taskID"), deleteConversationScope); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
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

type sidebarDeletionScope int

const (
	deleteConversationScope sidebarDeletionScope = iota
	deleteWorkspaceScope
	deleteProjectScope
)

// The host inventory and the subsequent cleanup share the lifecycle lock for
// all sidebar deletions. Busy checks run inside the coordinator's transaction.
func (s *Server) deleteSidebarItem(ctx context.Context, id string, scope sidebarDeletionScope) error {
	s.ptyLifecycle.Lock()
	defer s.ptyLifecycle.Unlock()

	host, sessions, err := s.liveTerminals(ctx)
	if err != nil {
		return err
	}
	taskSessions := sessions
	taskBusy := func(taskID string) bool {
		return s.taskTerminalBusy(ctx, host, taskSessions, taskID)
	}
	var deletedTasks []string
	var targets []protocol.Workspace
	if scope == deleteConversationScope {
		err = s.coord.DeleteTask(ctx, id, taskBusy)
		deletedTasks = []string{id}
	} else {
		var outside []protocol.PTYSession
		checkWorkspaces := func(workspaces []protocol.Workspace) error {
			targets = workspaces
			outside = outside[:0]
			for _, sess := range sessions {
				if !terminalInWorkspaces(sess, workspaces) {
					outside = append(outside, sess)
				} else if s.terminalBlocksDeletion(ctx, host, sess) {
					return protocol.NewError(protocol.ErrConflict, "项目有正在使用的终端，请先结束命令或退出终端")
				}
			}
			// A terminal in another workspace can still belong to a target task.
			taskSessions = outside
			return nil
		}
		deletedTasks, err = s.coord.DeleteWorkspaces(ctx, id, scope == deleteProjectScope, checkWorkspaces, taskBusy)
	}
	if err != nil {
		return err
	}
	tasks := make(map[string]bool, len(deletedTasks))
	for _, taskID := range deletedTasks {
		tasks[taskID] = true
	}
	s.closeDeletedTerminals(ctx, host, sessions, tasks, targets)
	s.coord.Events().PublishStream(protocol.StreamTaskListUpdated, "", nil)
	return nil
}

func (s *Server) taskTerminalBusy(ctx context.Context, host terminalHost, sessions []protocol.PTYSession, taskID string) bool {
	for _, sess := range sessions {
		if sess.TaskID == taskID && s.terminalBlocksDeletion(ctx, host, sess) {
			return true
		}
	}
	return false
}

func (s *Server) terminalBlocksDeletion(ctx context.Context, host terminalHost, meta protocol.PTYSession) bool {
	if meta.Status == protocol.PTYExited {
		return false
	}
	idle, err := host.IdleShell(ctx, meta.ID)
	return err != nil || !idle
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

func (s *Server) closeDeletedTerminals(ctx context.Context, host terminalHost, sessions []protocol.PTYSession, tasks map[string]bool, workspaces []protocol.Workspace) {
	for _, sess := range sessions {
		if tasks[sess.TaskID] || terminalInWorkspaces(sess, workspaces) {
			_ = host.EndSession(ctx, sess.ID)
		}
	}
}
