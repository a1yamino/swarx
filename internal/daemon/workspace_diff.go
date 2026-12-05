package daemon

import (
	"net/http"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/worktree"
)

func (s *Server) handleWorkspaceDiff(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		writeMethodNotAllowed(w, http.MethodGet)
		return
	}
	if err := s.rejectIfWorkerRequest(r); err != nil {
		writeError(w, err)
		return
	}
	id := r.PathValue("workspaceID")
	if strings.TrimSpace(id) == "" || strings.Contains(id, "/") {
		writeError(w, protocol.NewError(protocol.ErrInvalidArgument, "请指定项目 ID"))
		return
	}
	ws, err := s.store.GetWorkspace(r.Context(), id)
	if err != nil {
		writeError(w, err)
		return
	}
	resp, err := worktree.WorkspaceDiff(r.Context(), ws.RootPath)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}
