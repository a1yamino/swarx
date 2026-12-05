package mcp

import (
	"context"
	"strings"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Server) registerWorkerTools() {
	registerTool(s, "worker_post", "Post a coordination update or report the verdict on your review assignment.",
		func(ctx context.Context, args struct {
			postArgs
			AssignmentSeq int64                 `json:"assignment_seq" mcp:"Board sequence of your review assignment. Supply together with result."`
			ReviewSeq     int64                 `json:"review_seq" mcp:"Board sequence of the review assignment or recheck notice you used. Required after a recheck is requested."`
			Result        protocol.VerifyResult `json:"result" mcp:"Review verdict. Supply together with assignment_seq." enum:"pass,fail"`
		}) (any, error) {
			req := args.message(s.cfg.WorkerID)
			if req.Kind != protocol.PostProgress && req.Kind != protocol.PostReply {
				return nil, &forbiddenError{msg: "forbidden: worker_post only permits 'progress' or 'reply' post kinds"}
			}
			req.AssignmentSeq = args.AssignmentSeq
			req.ReviewSeq = args.ReviewSeq
			req.Result = args.Result
			return s.backend.PostMessage(ctx, s.cfg.TaskID, req)
		})

	registerTool(s, "worker_submit_verify", "Commit current worktree changes to this worker's independent branch, anchor HEAD SHA, and submit for independent verification.",
		func(ctx context.Context, args struct {
			Summary        string   `json:"summary" mcp:"Summary of changes made and tests run." required:"nonblank"`
			AssignmentSeq  int64    `json:"assignment_seq" mcp:"For a formally assigned implementation, use its board sequence. Reuse that sequence when resubmitting fixes."`
			CommitMessage  string   `json:"commit_message" mcp:"Optional commit message for the worker's branch."`
			Verifiers      []string `json:"verifiers" mcp:"Optional explicit submission recipients (such as verifier names/IDs, verifiers, or lead). Omit for automatic selection. Formal implementation assignments always use automatic routing."`
			RefSHA         string   `json:"ref_sha" mcp:"Optional pre-committed HEAD SHA anchor."`
			PatchSummary   string   `json:"patch_summary" mcp:"Optional patch summary when running in shared workspace."`
			SamplePaths    []string `json:"sample_paths" mcp:"Optional key file paths for verifiers to inspect."`
			VerifyCommands []string `json:"verify_commands" mcp:"Optional verification commands run or recommended."`
		}) (any, error) {
			return s.backend.SubmitVerify(ctx, s.cfg.TaskID, protocol.SubmitVerifyRequest{
				WorkerID:       s.cfg.WorkerID,
				Summary:        args.Summary,
				AssignmentSeq:  args.AssignmentSeq,
				CommitMessage:  args.CommitMessage,
				Verifiers:      args.Verifiers,
				RefSHA:         args.RefSHA,
				PatchSummary:   args.PatchSummary,
				SamplePaths:    args.SamplePaths,
				VerifyCommands: args.VerifyCommands,
			})
		})

	registerTool(s, "worker_integration_snapshot", "Record the whole shared Git workspace before integration tests. Requires a verifier working in that workspace.",
		func(ctx context.Context, args struct {
			CoveredSubmitSeqs []int64  `json:"covered_submit_seqs" mcp:"Explicit submit_verify board sequences covered by the integration test. Every sequence must be a shared-workspace submission." required:"true"`
			VerifyPaths       []string `json:"verify_paths,omitempty" mcp:"Additional project-relative test inputs such as Git-ignored dependencies. Paths declared at spawn by covered workers are included automatically."`
		}) (any, error) {
			return s.backend.IntegrationSnapshot(ctx, s.cfg.TaskID, protocol.IntegrationSnapshotRequest(args))
		})

	registerTool(s, "worker_report_verify", "Report an independent verdict on a member submission or a shared-workspace integration snapshot. For integration, supply integration_snapshot_seq in place of target_id, ref_sha, and submit_post_seq.",
		func(ctx context.Context, args struct {
			VerifierID             string                `json:"verifier_id"`
			TargetID               string                `json:"target_id,omitempty" mcp:"Author worker ID whose changes were verified."`
			RefSHA                 string                `json:"ref_sha,omitempty" mcp:"Optional immutable commit SHA that was verified (required for branch/anchored workers)."`
			Result                 protocol.VerifyResult `json:"result" mcp:"Verification outcome." required:"true" enum:"pass,fail"`
			Summary                string                `json:"summary" mcp:"Summary of verification findings and test evidence." required:"true"`
			FailedTests            []string              `json:"failed_tests,omitempty" mcp:"Names of failed test cases (when result is 'fail')."`
			ReproSteps             string                `json:"repro_steps,omitempty" mcp:"Concrete reproduction steps for failures."`
			SubmitPostSeq          int64                 `json:"submit_post_seq,omitempty" mcp:"Optional submit_verify board post sequence number."`
			IntegrationSnapshotSeq int64                 `json:"integration_snapshot_seq,omitempty" mcp:"Integration snapshot board sequence returned before running integration tests."`
		}) (any, error) {
			if args.IntegrationSnapshotSeq == 0 && strings.TrimSpace(args.TargetID) == "" {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "target_id is required")
			}
			if !args.Result.Valid() {
				return nil, protocol.Errorf(protocol.ErrInvalidArgument, "result must be 'pass' or 'fail', got %q", args.Result)
			}
			if strings.TrimSpace(args.Summary) == "" {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "summary is required")
			}
			if args.SubmitPostSeq < 0 {
				return nil, protocol.NewError(protocol.ErrInvalidArgument, "submit_post_seq must be non-negative")
			}
			args.VerifierID = s.cfg.WorkerID
			return s.backend.ReportVerify(ctx, s.cfg.TaskID, protocol.ReportVerifyRequest(args))
		})

	registerTool(s, "worker_ask_lead", "Raise a design or requirements clarification question to @lead.",
		func(ctx context.Context, args struct {
			Question string   `json:"question" mcp:"Clear, concrete clarification question for the lead." required:"nonblank"`
			Options  []string `json:"options" mcp:"Optional candidate approaches or trade-offs."`
			Context  string   `json:"context" mcp:"Relevant file paths or background context."`
		}) (any, error) {
			return s.backend.AskLead(ctx, s.cfg.TaskID, protocol.AskLeadRequest{
				WorkerID: s.cfg.WorkerID,
				Question: args.Question,
				Options:  args.Options,
				Context:  args.Context,
			})
		})

	registerTool(s, "worker_read_board", "Read append-only message board posts for the current task.",
		func(ctx context.Context, query boardQuery) (any, error) {
			return s.listBoard(ctx, s.cfg.TaskID, s.cfg.WorkerID, query)
		})

	registerTool(s, "worker_diff", "Fetch branch or workspace diffs for the current task (optionally filtered by target worker ID or name).",
		func(ctx context.Context, args struct {
			TargetID   string `json:"target_id" mcp:"Optional target worker ID to diff."`
			TargetName string `json:"target_name" mcp:"Optional target worker name to diff."`
		}) (any, error) {
			return s.backend.Diff(ctx, s.cfg.TaskID, client.DiffOptions{
				WorkerID:   strings.TrimSpace(args.TargetID),
				WorkerName: strings.TrimSpace(args.TargetName),
			})
		})
}
