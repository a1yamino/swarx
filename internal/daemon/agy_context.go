package daemon

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Server) reportAGYActivityContext(w http.ResponseWriter, r *http.Request, id string, host terminalHost) {
	type titleReport struct {
		PID               int     `json:"pid"`
		Revision          uint64  `json:"revision"`
		ConversationID    *string `json:"conversation_id"`
		ConversationTitle string  `json:"conversation_title"`
	}
	err := serveJSON(w, r, http.StatusOK, false, func(ctx context.Context, req titleReport) (protocol.PTYSession, error) {
		if req.ConversationID == nil {
			return protocol.PTYSession{}, protocol.NewError(protocol.ErrInvalidArgument, "conversation_id is required for an AGY active conversation report")
		}
		s.ptyLifecycle.Lock()
		defer s.ptyLifecycle.Unlock()
		report := protocol.AGYActivityContext{PID: req.PID, Revision: req.Revision, ConversationID: *req.ConversationID, ConversationTitle: req.ConversationTitle}
		meta, err := host.ReportAGYActivityContext(ctx, id, report)
		if err != nil {
			return protocol.PTYSession{}, err
		}
		if err := s.syncAGYActivityContext(ctx, host, &meta); err != nil {
			return protocol.PTYSession{}, err
		}
		if meta.Activity != nil && meta.Activity.AGYContext != nil && meta.Activity.AGYContext.Revision == report.Revision {
			s.coord.Events().PublishStream(protocol.StreamPTYActivity, meta.ID, *meta.Activity)
		}
		return meta, nil
	})
	if err != nil {
		writeError(w, err)
	}
}

func (s *Server) getLiveTerminal(ctx context.Context, host terminalHost, id string) (protocol.PTYSession, error) {
	meta, err := host.SessionMetadata(ctx, id)
	if err != nil {
		return protocol.PTYSession{}, err
	}
	if err := s.syncAGYActivityContext(ctx, host, &meta); err != nil {
		return protocol.PTYSession{}, err
	}
	return meta, nil
}

// Live context gets resolved before task creation. An AGY tool request carrying
// the previous conversation cannot attach a task to its replacement.
func (s *Server) callerAGYContext(r *http.Request, tabID string) (terminalHost, protocol.PTYSession, error) {
	ctx := r.Context()
	source := leadSource(r)
	var id string
	if strings.HasPrefix(source, "pty:") {
		id = strings.TrimPrefix(source, "pty:")
	} else {
		tab, err := s.store.GetAgentTab(ctx, tabID)
		if err != nil {
			if protocol.IsCode(err, protocol.ErrNotFound) {
				return nil, protocol.PTYSession{}, nil
			}
			return nil, protocol.PTYSession{}, err
		}
		id = tab.PTYSessionID
	}
	if id == "" {
		return nil, protocol.PTYSession{}, nil
	}
	var evidence protocol.ManagedSession
	raw := r.Header.Get(protocol.HeaderManagedSession)
	hasAGYEvidence := source == "pty:"+id && raw != "" && len(raw) <= 1024 && json.Unmarshal([]byte(raw), &evidence) == nil &&
		evidence.PTYID == id && evidence.HasAGYContext && evidence.AGYID != ""
	otherwise := func() (terminalHost, protocol.PTYSession, error) {
		if hasAGYEvidence {
			reported, err := s.store.HasAGYActivityContext(ctx, id)
			if err != nil {
				return nil, protocol.PTYSession{}, err
			}
			if reported {
				return nil, protocol.PTYSession{}, protocol.NewError(protocol.ErrConflict, "AGY conversation is no longer active in this terminal")
			}
		}
		return nil, protocol.PTYSession{}, nil
	}
	host, err := s.terminalHost(ctx, false)
	if err != nil {
		return nil, protocol.PTYSession{}, err
	}
	if host == nil {
		return otherwise()
	}
	meta, err := s.getLiveTerminal(ctx, host, id)
	if protocol.IsCode(err, protocol.ErrNotFound) {
		return otherwise()
	}
	if err != nil {
		return nil, protocol.PTYSession{}, err
	}
	if meta.Status != protocol.PTYRunning || meta.Activity == nil || meta.Activity.AGYContext == nil {
		return otherwise()
	}
	if tabID != "" && meta.TabID == "" {
		if tab, err := s.store.GetAgentTab(ctx, tabID); err == nil && tab.PTYSessionID == meta.ID {
			meta.TabID = tabID
		}
	}
	if tabID != "" && meta.TabID != tabID {
		return nil, protocol.PTYSession{}, protocol.NewError(protocol.ErrConflict, "task tab is no longer the caller's AGY terminal")
	}
	if hasAGYEvidence && evidence.AGYID != meta.Activity.AGYContext.ConversationID {
		return nil, protocol.PTYSession{}, protocol.NewError(protocol.ErrConflict, "AGY conversation changed before task creation")
	}
	return host, meta, nil
}

// The caller holds the terminal lifecycle lock, so the applied snapshot and
// the hosted task association advance in the same order.
func (s *Server) syncAGYActivityContext(ctx context.Context, host terminalHost, meta *protocol.PTYSession) error {
	if meta.Status != protocol.PTYRunning || meta.Activity == nil || meta.Activity.AGYContext == nil {
		return nil
	}
	tab, taskID, createdBinding, err := s.store.ApplyAGYActivityContext(ctx, *meta)
	if err != nil {
		return err
	}
	if tab.ID != "" {
		s.coord.Events().PublishStream(protocol.StreamTabUpdated, tab.ActiveTaskID, tab)
	}
	if createdBinding {
		if task, err := s.store.GetTask(ctx, taskID); err == nil {
			s.coord.Events().PublishStream(protocol.StreamTaskUpdated, taskID, task)
		}
	}
	if meta.TaskID != taskID {
		if err := host.SetSessionTask(ctx, meta.ID, taskID); err != nil {
			return err
		}
		meta.TaskID = taskID
		s.coord.Events().PublishStream(protocol.StreamPTYUpdated, taskID, *meta)
	}
	return nil
}
