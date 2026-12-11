package mcp

import (
	"context"
	"strings"

	"github.com/stillpluto/swarx/internal/client"
	"github.com/stillpluto/swarx/internal/protocol"
)

func (s *Server) registerWorkerTools() {
	registerTool(s, "worker_post", "Post a coordination update or report the verdict on your review assignment.",
		func(ctx context.Context, req protocol.PostMessageRequest) (*protocol.PostMessageResponse, error) {
			if req.Kind == "" {
				req.Kind = protocol.PostProgress
			}
			if req.Kind != protocol.PostProgress && req.Kind != protocol.PostReply {
				return nil, &forbiddenError{msg: "forbidden: worker_post only permits 'progress' or 'reply' post kinds"}
			}
			req.AuthorID = s.cfg.WorkerID
			req.AssignmentType = ""
			return s.backend.PostMessage(ctx, s.cfg.TaskID, req)
		})

	registerTool(s, "worker_submit_verify", "Commit current worktree changes to this worker's independent branch, anchor HEAD SHA, and submit for independent verification.",
		func(ctx context.Context, req protocol.SubmitVerifyRequest) (*protocol.SubmitVerifyResponse, error) {
			req.WorkerID = s.cfg.WorkerID
			return s.backend.SubmitVerify(ctx, s.cfg.TaskID, req)
		})

	registerTool(s, "worker_integration_snapshot", "Record the whole shared Git workspace before integration tests. Requires a verifier working in that workspace.",
		func(ctx context.Context, req protocol.IntegrationSnapshotRequest) (*protocol.PostMessageResponse, error) {
			return s.backend.IntegrationSnapshot(ctx, s.cfg.TaskID, req)
		})

	registerTool(s, "worker_report_verify", "Report an independent verdict on a member submission or a shared-workspace integration snapshot. For integration, supply integration_snapshot_seq in place of target_id, ref_sha, and submit_post_seq.",
		func(ctx context.Context, req protocol.ReportVerifyRequest) (*protocol.ReportVerifyResponse, error) {
			if req.IntegrationSnapshotSeq == 0 && strings.TrimSpace(req.TargetID) == "" {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "target_id is required")
			}
			if !req.Result.Valid() {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "result must be 'pass' or 'fail', got %q", req.Result)
			}
			if req.SubmitPostSeq < 0 {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "submit_post_seq must be non-negative")
			}
			req.VerifierID = s.cfg.WorkerID
			return s.backend.ReportVerify(ctx, s.cfg.TaskID, req)
		})

	registerTool(s, "worker_ask_lead", "Raise a design or requirements clarification question to @lead.",
		func(ctx context.Context, req protocol.AskLeadRequest) (*protocol.PostMessageResponse, error) {
			req.WorkerID = s.cfg.WorkerID
			return s.backend.AskLead(ctx, s.cfg.TaskID, req)
		})

	registerTool(s, "worker_read_board", "Read append-only message board posts for the current task.",
		func(ctx context.Context, query boardQuery) (*protocol.ListBoardResponse, error) {
			return s.listBoard(ctx, s.cfg.TaskID, s.cfg.WorkerID, query)
		})

	registerTool(s, "worker_diff", "Fetch branch or workspace diffs for the current task (optionally filtered by target worker ID or name).",
		func(ctx context.Context, args struct {
			TargetID   string `json:"target_id" mcp:"Optional target worker ID to diff."`
			TargetName string `json:"target_name" mcp:"Optional target worker name to diff."`
		}) (*protocol.DiffResponse, error) {
			return s.backend.Diff(ctx, s.cfg.TaskID, client.DiffOptions{
				WorkerID:   strings.TrimSpace(args.TargetID),
				WorkerName: strings.TrimSpace(args.TargetName),
			})
		})
}
