package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/protocol"
)

func (s *Server) registerWorkerTools() {
	s.registerTool(Tool{
		Name:        "worker_post",
		Description: "Post a coordination update or report the verdict on your review assignment.",
		InputSchema: objectSchema(map[string]any{
			"body":           strProp("Message body. For a review verdict, summarize findings and any checks you ran."),
			"recipients":     strArrayProp("For ordinary posts, recipients control routing and wakeups. Use current worker names/IDs, lead, user, all, verifiers, fixers or generals. Omit or pass [] for a board-only note. Body @names are plain text. Review verdicts automatically go to lead."),
			"kind":           enumProp("Ordinary post kind (defaults to 'progress'). Omit for a review verdict.", "progress", "reply"),
			"ref_sha":        strProp("Optional Git commit SHA reference for ordinary posts. For a review verdict, use review_seq to identify the version you reviewed."),
			"metadata":       map[string]any{"type": "object", "description": "Optional structured metadata."},
			"assignment_seq": intProp("Board sequence of your review assignment. Supply together with result."),
			"review_seq":     intProp("Board sequence of the review assignment or recheck notice you used. Required after a recheck is requested."),
			"result":         enumProp("Review verdict. Supply together with assignment_seq.", "pass", "fail"),
		}, []string{"body"}),
	}, s.handleWorkerPost)

	s.registerTool(Tool{
		Name:        "worker_submit_verify",
		Description: "Commit current worktree changes to this worker's independent branch, anchor HEAD SHA, and submit for independent verification.",
		InputSchema: objectSchema(map[string]any{
			"summary":         strProp("Summary of changes made and tests run."),
			"assignment_seq":  intProp("For a formally assigned implementation, use its board sequence. Reuse that sequence when resubmitting fixes."),
			"commit_message":  strProp("Optional commit message for the worker's branch."),
			"verifiers":       strArrayProp("Optional explicit submission recipients (such as verifier names/IDs, verifiers, or lead). Omit for automatic selection. Formal implementation assignments always use automatic routing."),
			"ref_sha":         strProp("Optional pre-committed HEAD SHA anchor."),
			"patch_summary":   strProp("Optional patch summary when running in shared workspace."),
			"sample_paths":    strArrayProp("Optional key file paths for verifiers to inspect."),
			"verify_commands": strArrayProp("Optional verification commands run or recommended."),
		}, []string{"summary"}),
	}, s.handleWorkerSubmitVerify)

	s.registerTool(Tool{
		Name:        "worker_integration_snapshot",
		Description: "Record the whole shared Git workspace before integration tests. Requires a verifier working in that workspace.",
		InputSchema: objectSchema(map[string]any{
			"covered_submit_seqs": intArrayProp("Explicit submit_verify board sequences covered by the integration test. Every sequence must be a shared-workspace submission."),
			"verify_paths":        strArrayProp("Additional project-relative test inputs such as Git-ignored dependencies. Paths declared at spawn by covered workers are included automatically."),
		}, []string{"covered_submit_seqs"}),
	}, s.handleWorkerIntegrationSnapshot)

	s.registerTool(Tool{
		Name:        "worker_report_verify",
		Description: "Report an independent verdict on a member submission or a shared-workspace integration snapshot. For integration, supply integration_snapshot_seq in place of target_id, ref_sha, and submit_post_seq.",
		InputSchema: objectSchema(map[string]any{
			"target_id":                strProp("Author worker ID whose changes were verified."),
			"ref_sha":                  strProp("Optional immutable commit SHA that was verified (required for branch/anchored workers)."),
			"result":                   enumProp("Verification outcome.", "pass", "fail"),
			"summary":                  strProp("Summary of verification findings and test evidence."),
			"failed_tests":             strArrayProp("Names of failed test cases (when result is 'fail')."),
			"repro_steps":              strProp("Concrete reproduction steps for failures."),
			"submit_post_seq":          intProp("Optional submit_verify board post sequence number."),
			"integration_snapshot_seq": intProp("Integration snapshot board sequence returned before running integration tests."),
		}, []string{"result", "summary"}),
	}, s.handleWorkerReportVerify)

	s.registerTool(Tool{
		Name:        "worker_ask_lead",
		Description: "Raise a design or requirements clarification question to @lead.",
		InputSchema: objectSchema(map[string]any{
			"question": strProp("Clear, concrete clarification question for the lead."),
			"options":  strArrayProp("Optional candidate approaches or trade-offs."),
			"context":  strProp("Relevant file paths or background context."),
		}, []string{"question"}),
	}, s.handleWorkerAskLead)

	s.registerTool(Tool{
		Name:        "worker_read_board",
		Description: "Read append-only message board posts for the current task.",
		InputSchema: objectSchema(map[string]any{
			"since_seq": intProp("Return only posts with seq greater than since_seq."),
			"seqs":      intArrayProp("Optional list of specific board sequence numbers to fetch (cannot be combined with since_seq)."),
			"limit":     intProp("Maximum number of posts to return."),
		}, nil),
	}, s.handleWorkerReadBoard)

	s.registerTool(Tool{
		Name:        "worker_diff",
		Description: "Fetch branch or workspace diffs for the current task (optionally filtered by target worker ID or name).",
		InputSchema: objectSchema(map[string]any{
			"target_id":   strProp("Optional target worker ID to diff."),
			"target_name": strProp("Optional target worker name to diff."),
		}, nil),
	}, s.handleWorkerDiff)
}

func (s *Server) handleWorkerPost(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Body          string                `json:"body"`
		Recipients    []string              `json:"recipients"`
		Kind          protocol.PostKind     `json:"kind"`
		RefSHA        string                `json:"ref_sha"`
		Metadata      map[string]any        `json:"metadata"`
		AssignmentSeq int64                 `json:"assignment_seq"`
		ReviewSeq     int64                 `json:"review_seq"`
		Result        protocol.VerifyResult `json:"result"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Body) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "body is required")
	}
	kind := args.Kind
	if kind == "" {
		kind = protocol.PostProgress
	}
	if kind != protocol.PostProgress && kind != protocol.PostReply {
		return nil, &forbiddenError{msg: "forbidden: worker_post only permits 'progress' or 'reply' post kinds"}
	}
	return s.backend.PostMessage(ctx, s.cfg.TaskID, protocol.PostMessageRequest{
		AuthorID:      s.cfg.WorkerID,
		Kind:          kind,
		Recipients:    args.Recipients,
		RefSHA:        args.RefSHA,
		Body:          args.Body,
		Metadata:      args.Metadata,
		AssignmentSeq: args.AssignmentSeq,
		ReviewSeq:     args.ReviewSeq,
		Result:        args.Result,
	})
}

func (s *Server) handleWorkerSubmitVerify(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Summary        string   `json:"summary"`
		AssignmentSeq  int64    `json:"assignment_seq"`
		CommitMessage  string   `json:"commit_message"`
		Verifiers      []string `json:"verifiers"`
		RefSHA         string   `json:"ref_sha"`
		PatchSummary   string   `json:"patch_summary"`
		SamplePaths    []string `json:"sample_paths"`
		VerifyCommands []string `json:"verify_commands"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Summary) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "summary is required")
	}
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
}

func (s *Server) handleWorkerIntegrationSnapshot(ctx context.Context, raw json.RawMessage) (any, error) {
	var args protocol.IntegrationSnapshotRequest
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	return s.backend.IntegrationSnapshot(ctx, s.cfg.TaskID, args)
}

func (s *Server) handleWorkerReportVerify(ctx context.Context, raw json.RawMessage) (any, error) {
	var args protocol.ReportVerifyRequest
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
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
	return s.backend.ReportVerify(ctx, s.cfg.TaskID, args)
}

func (s *Server) handleWorkerAskLead(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		Question string   `json:"question"`
		Options  []string `json:"options"`
		Context  string   `json:"context"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if strings.TrimSpace(args.Question) == "" {
		return nil, protocol.NewError(protocol.ErrInvalidArgument, "question is required")
	}
	return s.backend.AskLead(ctx, s.cfg.TaskID, protocol.AskLeadRequest{
		WorkerID: s.cfg.WorkerID,
		Question: args.Question,
		Options:  args.Options,
		Context:  args.Context,
	})
}

func (s *Server) handleWorkerReadBoard(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		SinceSeq int64   `json:"since_seq"`
		Seqs     []int64 `json:"seqs"`
		Limit    int     `json:"limit"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	if err := validateBoardSeqs(args.Seqs, args.SinceSeq); err != nil {
		return nil, err
	}
	return s.backend.ListBoard(ctx, s.cfg.TaskID, client.ListBoardOptions{
		SinceSeq: args.SinceSeq,
		Seqs:     args.Seqs,
		Limit:    args.Limit,
		MemberID: s.cfg.WorkerID,
	})
}

func (s *Server) handleWorkerDiff(ctx context.Context, raw json.RawMessage) (any, error) {
	var args struct {
		TargetID   string `json:"target_id"`
		TargetName string `json:"target_name"`
	}
	if err := decodeArgs(raw, &args); err != nil {
		return nil, err
	}
	return s.backend.Diff(ctx, s.cfg.TaskID, client.DiffOptions{
		WorkerID:   strings.TrimSpace(args.TargetID),
		WorkerName: strings.TrimSpace(args.TargetName),
	})
}
