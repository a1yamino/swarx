package daemon

import (
	"net/http"
	"strings"
	"sync"

	"github.com/stillpluto/swarx/internal/protocol"
)

func leadSource(r *http.Request) string {
	return strings.TrimSpace(r.Header.Get(protocol.HeaderLeadSource))
}

func (s *Server) lockLead(id string) func() {
	v, _ := s.leadLocks.LoadOrStore(id, &sync.Mutex{})
	mu := v.(*sync.Mutex)
	mu.Lock()
	return mu.Unlock
}

// checkLead runs while the request holds the task handoff lock.
func (s *Server) checkLead(r *http.Request, taskID string, claim bool) error {
	task, err := s.store.GetTask(r.Context(), taskID)
	if err != nil {
		return err
	}
	source := leadSource(r)
	if task.LeadOwner != "" && task.LeadOwner != source {
		return protocol.Errorf(protocol.ErrConflict, "task %s is held by %s; use status to view it, or explicitly take over from that owner", taskID, task.LeadOwner)
	}
	if claim && task.LeadOwner == "" && !task.Status.Terminal() {
		if source == "" {
			return protocol.NewError(protocol.ErrInvalidArgument, "a foreground lead source is required; use the current swarx CLI or MCP server")
		}
		if err := s.store.ChangeLeadOwner(r.Context(), taskID, "", source); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) handleTakeover(w http.ResponseWriter, r *http.Request) error {
	id := r.PathValue("taskID")
	var req protocol.TakeoverRequest
	if err := decodeJSONBody(r, &req, false); err != nil {
		return err
	}
	source := leadSource(r)
	if source == "" || req.ExpectedOwner == nil {
		return protocol.NewError(protocol.ErrInvalidArgument, "expected_owner and a new lead source are required")
	}
	unlock := s.lockLead(id)
	defer unlock()
	if err := s.store.ChangeLeadOwner(r.Context(), id, *req.ExpectedOwner, source); err != nil {
		return err
	}
	task, err := s.store.GetTask(r.Context(), id)
	if err != nil {
		return err
	}
	s.coord.Events().PublishStream(protocol.StreamTaskUpdated, id, task)
	writeJSON(w, http.StatusOK, task)
	return nil
}
