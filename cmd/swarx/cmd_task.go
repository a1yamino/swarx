package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/a1yamino/swarx/internal/agysession"
	"github.com/a1yamino/swarx/internal/client"
	"github.com/a1yamino/swarx/internal/codexsession"
	"github.com/a1yamino/swarx/internal/protocol"
)

func resolveTaskIDFlag(taskID string) string {
	if trimmed := strings.TrimSpace(taskID); trimmed != "" {
		return trimmed
	}
	return strings.TrimSpace(os.Getenv("SWARX_TASK_ID"))
}

func (a *App) cmdCreate(ctx context.Context, g *globalOpts, args []string) int {
	var (
		workspace       string
		title           string
		goal            string
		leadAgent       string
		leadProfile     string
		approvalModeStr string
		allowLeadMerge  bool
		worktreeStr     = string(protocol.WorktreeAuto)
		reworkLimit     int
		reuseTaskID     = strings.TrimSpace(os.Getenv("SWARX_TASK_ID"))
		conventions     repeatStringFlag
		allowedProfiles stringSliceFlag
	)
	fs := a.newFlagSet("create", g)
	fs.StringVar(&workspace, "workspace", "", "Workspace root path (defaults to cwd)")
	fs.StringVar(&title, "title", "", "Task title (required)")
	fs.StringVar(&goal, "goal", "", "Task goal and acceptance criteria (required)")
	fs.StringVar(&leadAgent, "lead-agent", "", "Foreground client identifier (required for new tasks, e.g. codex or agy)")
	fs.StringVar(&leadProfile, "lead-profile", "", "Optional foreground lead profile ID")
	fs.StringVar(&approvalModeStr, "approval-mode", "", "Approval mode override: manual | lead_delegated | always_allow (defaults to policy.yaml)")
	fs.BoolVar(&allowLeadMerge, "allow-lead-merge", false, "Authorize foreground lead to merge verified worktree branches (defaults to policy.yaml)")
	fs.StringVar(&worktreeStr, "worktree", worktreeStr, "Worktree mode: auto | on | off")
	fs.IntVar(&reworkLimit, "rework-limit", 0, "Max verification rework rounds before escalation (default 3)")
	fs.StringVar(&reuseTaskID, "reuse-task", reuseTaskID, "Upgrade an open task with no members in place (defaults to $SWARX_TASK_ID; conflicts do not create a task)")
	fs.Var(&conventions, "convention", "Task convention/constraint (repeatable)")
	fs.Var(&allowedProfiles, "allow-profile", "Task-scoped allowed profile IDs (repeatable or comma-separated)")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	if strings.TrimSpace(title) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--title is required"))
	}
	if strings.TrimSpace(goal) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--goal is required"))
	}
	if strings.TrimSpace(reuseTaskID) == "" && strings.TrimSpace(leadAgent) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--lead-agent is required for a new task; pass the foreground client identifier (e.g. codex or agy)"))
	}
	var approvalMode protocol.ApprovalMode
	if explicit["approval-mode"] {
		approvalMode = protocol.ApprovalMode(approvalModeStr)
		if !approvalMode.Valid() {
			return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --approval-mode %q", approvalModeStr))
		}
	}
	worktreeMode := protocol.WorktreeMode(worktreeStr)
	if !worktreeMode.Valid() {
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --worktree %q", worktreeStr))
	}

	var allowMergeOverride *bool
	if explicit["allow-lead-merge"] {
		v := allowLeadMerge
		allowMergeOverride = &v
	}

	req := protocol.CreateTaskRequest{
		WorkspacePath:          a.defaultWorkspace(workspace),
		Title:                  title,
		Goal:                   goal,
		Conventions:            conventions,
		AllowedProfiles:        allowedProfiles,
		LeadAgent:              leadAgent,
		LeadProfile:            leadProfile,
		LeadApprovalMode:       approvalMode,
		AllowLeadMerge:         explicit["allow-lead-merge"] && allowLeadMerge,
		AllowLeadMergeOverride: allowMergeOverride,
		WorktreeMode:           worktreeMode,
		ReworkLimit:            reworkLimit,
		ReuseTaskID:            strings.TrimSpace(reuseTaskID),
	}
	// When auto-upgrading a hosted session ($SWARX_TASK_ID), avoid overwriting
	// the session's existing policy settings unless explicitly passed.
	if req.ReuseTaskID != "" {
		if !explicit["approval-mode"] {
			req.LeadApprovalMode = ""
		}
		if !explicit["allow-lead-merge"] {
			req.AllowLeadMerge = false
			req.AllowLeadMergeOverride = nil
		}
		if !explicit["worktree"] {
			req.WorktreeMode = ""
		}
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.CreateTask(ctx, req)
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Created task %s: %s (status=%s, approval=%s, allow_lead_merge=%v)\n",
			resp.Task.ID, resp.Task.Title, resp.Task.Status, resp.Task.LeadApprovalMode, resp.Task.AllowLeadMerge)
	})
}

func currentFrontendModel(agent string) (string, error) {
	var model string
	var err error
	switch agent {
	case protocol.AgentCodex:
		model, err = codexsession.CurrentModel()
	case protocol.AgentAntigravity:
		model, err = agysession.CurrentModel()
	default:
		return "", protocol.NewError(protocol.ErrInvalidArgument, "reading the foreground turn requires --lead-agent codex or agy")
	}
	if err != nil {
		return "", protocol.NewError(protocol.ErrInvalidArgument, err.Error())
	}
	return model, nil
}

// MCP clients can read the model inside the foreground shell while routing
// daemon operations through the registered MCP connection.
func (a *App) cmdCurrentModel(g *globalOpts, args []string) int {
	var agent string
	fs := a.newFlagSet("current-model", g)
	fs.StringVar(&agent, "lead-agent", "", "Foreground client identifier (codex or agy)")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	model, err := currentFrontendModel(agent)
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, map[string]string{"model": model}, func(w io.Writer) { fmt.Fprintln(w, model) })
}

// Use the task's self driver since a nested host may inherit environment
// variables from another frontend.
func currentSelfModel(ctx context.Context, cli *client.Client, taskID, profileID string) (string, error) {
	if profileID == "self" {
		roster, err := cli.ListProfiles(ctx, protocol.ListProfilesRequest{TaskID: taskID})
		if err != nil {
			return "", err
		}
		for _, p := range roster.Profiles {
			if p.ID == "self" && p.Source == "synthesized" {
				return currentFrontendModel(p.Agent)
			}
		}
	}
	return "", protocol.NewError(protocol.ErrInvalidArgument, "--foreground-model current requires this task's synthesized self profile")
}

func (a *App) cmdSpawn(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID                 string
		name                   string
		roleStr                = string(protocol.RoleGeneral)
		profileID              string
		agent, model, thinking string
		verifyPaths            []string
		foregroundModel        string
		brief                  string
		worktreeStr            string
		verifier               string
	)
	fs := a.newFlagSet("spawn", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&name, "name", "", "Worker name (required)")
	fs.StringVar(&roleStr, "role", roleStr, "Worker role: fixer | verifier | general")
	fs.StringVar(&profileID, "profile", "", "Allowlisted preset ID (alternative to --agent and --model)")
	fs.StringVar(&agent, "agent", "", "Driver from profiles list; pair with --model")
	fs.StringVar(&model, "model", "", "Exact catalog model ID for this worker")
	fs.StringVar(&thinking, "thinking", "", "Optional ACP thinking level for a catalog model")
	fs.Func("verify-path", "Shared-workspace verification input file or directory, including dependencies (literal, project-relative, repeatable; omit for whole workspace)", func(path string) error {
		verifyPaths = append(verifyPaths, path)
		return nil
	})
	fs.StringVar(&profileID, "profile-id", "", "Alias for --profile")
	fs.StringVar(&brief, "brief", "", "Worker assignment brief (required)")
	fs.StringVar(&foregroundModel, "foreground-model", "", "Model for the synthesized self worker; current reads the active foreground turn")
	fs.StringVar(&worktreeStr, "worktree", "", "Override worktree mode: auto | on | off (omit to inherit the task mode)")
	fs.StringVar(&verifier, "verifier", "", "Optional paired verifier worker name")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}
	if strings.TrimSpace(name) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--name is required"))
	}
	role := protocol.WorkerRole(roleStr)
	if !role.Valid() {
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --role %q", roleStr))
	}
	if strings.TrimSpace(profileID) == "" && (agent == "" || model == "") {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--profile or both --agent and --model are required"))
	}
	if strings.TrimSpace(brief) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--brief is required"))
	}
	var wt protocol.WorktreeMode
	if worktreeStr != "" {
		wt = protocol.WorktreeMode(worktreeStr)
		if !wt.Valid() {
			return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --worktree %q", worktreeStr))
		}
	}

	cli := a.newClient(*g)
	defer cli.Close()

	foregroundModel = strings.TrimSpace(foregroundModel)
	if foregroundModel == "current" {
		model, err := currentSelfModel(ctx, cli, taskID, profileID)
		if err != nil {
			return a.fail(*g, err)
		}
		foregroundModel = model
	}

	resp, err := cli.SpawnWorker(ctx, taskID, protocol.SpawnWorkerRequest{
		Name:            name,
		VerifyPaths:     verifyPaths,
		Role:            role,
		ProfileID:       profileID,
		Agent:           agent,
		Model:           model,
		Thinking:        thinking,
		ForegroundModel: foregroundModel,
		Brief:           brief,
		Worktree:        wt,
		Verifier:        strings.TrimSpace(verifier),
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Spawned worker %s (%s, role=%s, profile=%s, status=%s)\n",
			resp.Worker.ID, resp.Worker.Name, resp.Worker.Role, resp.Worker.SelectionLabel(), resp.Worker.Status)
		printWorkerWorkspace(w, "  ", resp.Worker)
	})
}

func printWorkerWorkspace(w io.Writer, indent string, worker protocol.Worker) {
	var scope, reason string
	switch worker.WorkspaceScope() {
	case protocol.WorktreeShared:
		scope = "shared task directory"
	case protocol.WorktreeIsolated:
		scope = "isolated member worktree"
	case "":
		if worker.WorktreeMode == "" {
			return
		}
		scope = "directory not prepared"
	}
	switch worker.WorktreeReason {
	case protocol.WorktreeReasonModeOn:
		reason = "mode on enables isolation"
	case protocol.WorktreeReasonModeOff:
		reason = "mode off uses the shared directory"
	case protocol.WorktreeReasonAutoVerifier:
		reason = "verifier shares the task directory in inherited auto mode"
	case protocol.WorktreeReasonAutoNoWriters:
		reason = "auto mode found no other active writer"
	case protocol.WorktreeReasonAutoOtherWriter:
		reason = "auto mode found another active writer"
	case protocol.WorktreeReasonGitUnavailable:
		reason = "Git worktree unavailable"
	case protocol.WorktreeReasonSharedOnly:
		reason = "only a shared directory is supported"
	}
	fmt.Fprintf(w, "%sWorkspace: %s", indent, scope)
	if worker.WorktreePath != "" {
		fmt.Fprintf(w, " %q", worker.WorktreePath)
	}
	if worker.WorktreeRequested != "" {
		fmt.Fprintf(w, " · requested %s", worker.WorktreeRequested)
	} else if worker.WorktreeMode != "" {
		fmt.Fprintf(w, " · inherited %s", worker.WorktreeMode)
	}
	if reason != "" {
		fmt.Fprintf(w, " · %s", reason)
	}
	fmt.Fprintln(w)

	var rootKind string
	switch worker.TaskRootGitKind {
	case protocol.TaskRootGitCheckout:
		rootKind = "Git checkout"
	case protocol.TaskRootGitLinkedWorktree:
		rootKind = "linked Git worktree"
	default:
		return
	}
	fmt.Fprintf(w, "%sTask root at spawn: %s", indent, rootKind)
	if worker.TaskRootBranch == "" {
		fmt.Fprintln(w, " · detached HEAD")
	} else {
		fmt.Fprintf(w, " · branch=%q\n", worker.TaskRootBranch)
	}
}

func (a *App) cmdWait(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID   string
		sinceSeq int64
		timeout  = 60
	)
	fs := a.newFlagSet("wait", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.Int64Var(&sinceSeq, "since-seq", 0, "Wait for events after this board sequence")
	fs.IntVar(&timeout, "timeout", timeout, "Timeout in seconds before heartbeat")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.Wait(ctx, taskID, protocol.WaitRequest{
		SinceSeq:       sinceSeq,
		TimeoutSeconds: timeout,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		ev := resp.Event
		fmt.Fprintf(w, "[%s] task=%s seq=%d worker=%s: %s\n", ev.Type, ev.TaskID, ev.Seq, ev.WorkerName, ev.Summary)
	})
}

func (a *App) cmdInbox(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID   string
		memberID = protocol.MemberLead
	)
	fs := a.newFlagSet("inbox", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&memberID, "member", memberID, "Member ID (defaults to lead)")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.Inbox(ctx, taskID, memberID)
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Inbox for %s on task %s (cursor read=%d processed=%d):\n",
			resp.MemberID, resp.TaskID, resp.Cursor.LastReadSeq, resp.Cursor.LastProcessedSeq)
		fmt.Fprintf(w, "  Unread posts: %d | Pending permissions: %d | Waiting merges: %d\n",
			len(resp.UnreadPosts), len(resp.PendingPermissions), len(resp.WaitingMerge))
		for _, p := range resp.UnreadPosts {
			fmt.Fprintf(w, "  #%d [%s] %s: %s\n", p.Seq, p.Kind, p.AuthorID, p.Body)
		}
		for _, perm := range resp.PendingPermissions {
			fmt.Fprintf(w, "  [PERM %s] worker=%s tool=%s target=%q rule=%s\n",
				perm.ID, perm.WorkerID, perm.ToolName, perm.CommandOrPath, perm.MatchedRule)
		}
		for _, m := range resp.WaitingMerge {
			fmt.Fprintf(w, "  [MERGE %s] branch=%s reason=%s %s\n", m.WorkerName, m.BranchName, m.Reason, m.Message)
		}
	})
}

func (a *App) cmdAssign(ctx context.Context, g *globalOpts, args []string) int {
	var taskID, member, assignmentType, refSHA, body string
	fs := a.newFlagSet("assign", g)
	fs.StringVar(&taskID, "task", "", "Task ID (defaults to SWARX_TASK_ID)")
	fs.StringVar(&member, "member", "", "One available member name or ID in the current round (required)")
	fs.StringVar(&assignmentType, "assignment-type", "", "Type of deliverable. Choose implementation or review (required).")
	fs.StringVar(&refSHA, "ref-sha", "", "Optional commit SHA reference for implementation. Swarx records the current workspace version for review.")
	fs.StringVar(&body, "body", "", "Deliverable and acceptance criteria (or positional args)")
	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if body == "" && fs.NArg() > 0 {
		body = strings.Join(fs.Args(), " ")
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}
	if strings.TrimSpace(member) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--member is required"))
	}
	kind := protocol.AssignmentType(assignmentType)
	if !kind.Valid() {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--assignment-type must be implementation or review"))
	}
	if strings.TrimSpace(body) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--body is required"))
	}
	cli := a.newClient(*g)
	defer cli.Close()
	return a.postBoardMessage(ctx, g, cli, taskID, protocol.PostMessageRequest{
		AuthorID:       protocol.MemberLead,
		Kind:           protocol.PostAssignment,
		AssignmentType: kind,
		Recipients:     []string{member},
		RefSHA:         refSHA,
		Body:           body,
	})
}

func (a *App) cmdPost(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID         string
		author         = protocol.MemberLead
		kindStr        = string(protocol.PostProgress)
		assignmentType string
		recipients     stringSliceFlag
		refSHA         string
		body           string
		assignmentSeq  int64
		reviewSeq      int64
		result         string
	)
	fs := a.newFlagSet("post", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&author, "author", author, "Author ID (default lead). For review verdicts, use the assigned worker's name or ID and set SWARX_WORKER_TOKEN.")
	fs.StringVar(&kindStr, "kind", kindStr, "Post kind. Use swarx assign to give an existing member a new deliverable.")
	fs.StringVar(&assignmentType, "assignment-type", "", "Required with --kind assignment (implementation or review)")
	fs.Var(&recipients, "to", "An assignment requires one available current worker name or ID. Review verdicts go to lead automatically. For ordinary posts, repeat or comma-separate recipients, or omit for a board-only note. @names in --body are plain text.")
	fs.StringVar(&refSHA, "ref-sha", "", "Optional commit SHA reference for ordinary posts. For a review verdict, use --review-seq to identify the version you reviewed.")
	fs.StringVar(&body, "body", "", "Message body or review summary (or positional args)")
	fs.Int64Var(&assignmentSeq, "assignment-seq", 0, "Review assignment board sequence (requires --result)")
	fs.Int64Var(&reviewSeq, "review-seq", 0, "Board sequence of the review assignment or recheck notice you used (required after a recheck is requested)")
	fs.StringVar(&result, "result", "", "Review outcome: pass or fail (requires --assignment-seq)")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if body == "" && fs.NArg() > 0 {
		body = strings.Join(fs.Args(), " ")
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}
	if strings.TrimSpace(body) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--body is required"))
	}
	kind := protocol.PostKind(kindStr)
	if !kind.Valid() {
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --kind %q", kindStr))
	}

	cli := a.newClient(*g, func(opts *client.Options) {
		if assignmentSeq != 0 || result != "" || reviewSeq != 0 {
			opts.WorkerID = author
			opts.WorkerToken = os.Getenv(client.EnvWorkerToken)
		}
	})
	defer cli.Close()

	return a.postBoardMessage(ctx, g, cli, taskID, protocol.PostMessageRequest{
		AuthorID:       author,
		Kind:           kind,
		AssignmentType: protocol.AssignmentType(assignmentType),
		Recipients:     recipients,
		RefSHA:         refSHA,
		Body:           body,
		AssignmentSeq:  assignmentSeq,
		ReviewSeq:      reviewSeq,
		Result:         protocol.VerifyResult(result),
	})
}

func (a *App) postBoardMessage(ctx context.Context, g *globalOpts, cli *client.Client, taskID string, req protocol.PostMessageRequest) int {
	resp, err := cli.PostMessage(ctx, taskID, req)
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Posted #%d (%s) to task %s\n", resp.Post.Seq, resp.Post.Kind, resp.Post.TaskID)
	})
}

func (a *App) cmdReply(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID     string
		author     = protocol.MemberLead
		workerID   string
		workerName string
		replyToSeq int64
		body       string
	)
	fs := a.newFlagSet("reply", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&author, "author", author, "Author ID (lead or user)")
	fs.StringVar(&workerID, "worker-id", "", "Target worker ID")
	fs.StringVar(&workerName, "worker", "", "Target worker name")
	fs.Int64Var(&replyToSeq, "reply-to", 0, "Clarification post sequence number")
	fs.StringVar(&body, "body", "", "Reply text (or positional args)")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if body == "" && fs.NArg() > 0 {
		body = strings.Join(fs.Args(), " ")
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}
	if strings.TrimSpace(body) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--body is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.Reply(ctx, taskID, protocol.ReplyRequest{
		AuthorID:   author,
		WorkerID:   workerID,
		WorkerName: workerName,
		ReplyToSeq: replyToSeq,
		Body:       body,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Replied #%d to task %s\n", resp.Post.Seq, taskID)
	})
}

func (a *App) cmdStatus(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID    string
		workspace string
		statusStr string
	)
	fs := a.newFlagSet("status", g)
	fs.StringVar(&taskID, "task", "", "Task ID (omit to list all tasks)")
	fs.StringVar(&workspace, "workspace", "", "Filter task list by workspace root path")
	fs.StringVar(&statusStr, "status", "", "Filter task list by status")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if taskID == "" && fs.NArg() > 0 {
		taskID = fs.Arg(0)
	}
	if taskID == "" && strings.TrimSpace(workspace) == "" && strings.TrimSpace(statusStr) == "" {
		taskID = resolveTaskIDFlag(taskID)
	}

	cli := a.newClient(*g)
	defer cli.Close()

	if taskID != "" {
		snap, err := cli.GetTask(ctx, taskID)
		if err != nil {
			return a.fail(*g, err)
		}
		return a.succeed(*g, snap, func(w io.Writer) {
			fmt.Fprintf(w, "Task %s: %s\n", snap.Task.ID, snap.Task.Title)
			fmt.Fprintf(w, "  Status: %s | Approval: %s | AllowLeadMerge: %v | BoardSeq: %d\n",
				snap.Task.Status, snap.Task.LeadApprovalMode, snap.Task.AllowLeadMerge, snap.LatestBoardSeq)
			if snap.Task.LeadOwner != "" {
				fmt.Fprintf(w, "  Lead owner: %s\n", snap.Task.LeadOwner)
			}
			if len(snap.Workers) > 0 {
				stateByWorker := make(map[string]protocol.WorkerRuntimeState, len(snap.WorkerStates))
				for _, st := range snap.WorkerStates {
					stateByWorker[st.WorkerID] = st
				}
				fmt.Fprintln(w, "  Workers:")
				for _, wk := range snap.Workers {
					fmt.Fprintf(w, "    %-14s id=%-10s role=%-8s profile=%-10s status=%-18s branch=%s sha=%s rework=%d\n",
						wk.Name, wk.ID, wk.Role, wk.SelectionLabel(), wk.Status, wk.BranchName, shortSHA(wk.HeadSHA), wk.ReworkCount)
					printWorkerWorkspace(w, "      ", wk)
					if st, ok := stateByWorker[wk.ID]; ok {
						lastAct := "-"
						if st.LastActivityAt != nil && !st.LastActivityAt.IsZero() {
							lastAct = st.LastActivityAt.UTC().Format(time.RFC3339)
						}
						extras := []string{
							fmt.Sprintf("last_activity=%s", lastAct),
							fmt.Sprintf("cursor=(%d/%d)", st.Cursor.LastReadSeq, st.Cursor.LastProcessedSeq),
						}
						if st.WaitingOn != "" {
							extras = append(extras, fmt.Sprintf("waiting_on=%s", st.WaitingOn))
						}
						if st.UnverifiedSubmitSeq > 0 {
							extras = append(extras, fmt.Sprintf("unverified_submit=#%d", st.UnverifiedSubmitSeq))
						}
						fmt.Fprintf(w, "      %s\n", strings.Join(extras, " "))
					}
				}
			}
			for _, p := range snap.PendingAssignments {
				fmt.Fprintf(w, "  Outstanding assignment #%d (%v) → %s: %s\n", p.Seq, p.Metadata["assignment_type"], strings.Join(p.Recipients, ", "), p.Body)
			}
			if len(snap.PendingPermissions) > 0 {
				fmt.Fprintf(w, "  Pending permissions: %d\n", len(snap.PendingPermissions))
				for _, p := range snap.PendingPermissions {
					fmt.Fprintf(w, "    %s worker=%s tool=%s target=%q\n", p.ID, p.WorkerID, p.ToolName, p.CommandOrPath)
				}
			}
		})
	}

	var status protocol.TaskStatus
	if statusStr != "" {
		status = protocol.TaskStatus(statusStr)
		if !status.Valid() {
			return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --status %q", statusStr))
		}
	}
	list, err := cli.ListTasks(ctx, client.ListTasksFilter{
		WorkspacePath: workspace,
		Status:        status,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, list, func(w io.Writer) {
		if len(list.Tasks) == 0 {
			fmt.Fprintln(w, "No tasks found.")
			return
		}
		for _, t := range list.Tasks {
			fmt.Fprintf(w, "%-14s %-20s %-14s %s\n", t.ID, t.Status, t.LeadApprovalMode, t.Title)
		}
	})
}

func (a *App) cmdBoard(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID   string
		sinceSeq int64
		limit    int
		memberID string
		seqsStr  string
	)
	fs := a.newFlagSet("board", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.Int64Var(&sinceSeq, "since-seq", 0, "Only list posts after this seq")
	fs.IntVar(&limit, "limit", 0, "Maximum posts to return")
	fs.StringVar(&memberID, "member", "", "Optional member filter")
	fs.StringVar(&seqsStr, "seqs", "", "Comma-separated post seqs to fetch (e.g. 1,4)")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	explicit := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})
	if taskID == "" && fs.NArg() > 0 {
		taskID = fs.Arg(0)
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}

	var seqs []int64
	if explicit["seqs"] || strings.TrimSpace(seqsStr) != "" {
		if explicit["since-seq"] || explicit["limit"] || sinceSeq != 0 || limit != 0 {
			return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--seqs cannot be combined with --since-seq or --limit"))
		}
		rawSeqs := strings.TrimSpace(seqsStr)
		if rawSeqs == "" {
			return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--seqs must not be empty"))
		}
		parts := strings.Split(rawSeqs, ",")
		seqs = make([]int64, 0, len(parts))
		for _, part := range parts {
			p := strings.TrimSpace(part)
			if p == "" {
				return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --seqs %q", seqsStr))
			}
			v, err := strconv.ParseInt(p, 10, 64)
			if err != nil || v <= 0 {
				return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid seq %q in --seqs", p))
			}
			seqs = append(seqs, v)
		}
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.ListBoard(ctx, taskID, client.ListBoardOptions{
		SinceSeq: sinceSeq,
		Limit:    limit,
		MemberID: memberID,
		Seqs:     seqs,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		for _, p := range resp.Posts {
			recips := ""
			if len(p.Recipients) > 0 {
				recips = " -> @" + strings.Join(p.Recipients, " @")
			}
			sha := ""
			if p.RefSHA != "" {
				sha = " [" + shortSHA(p.RefSHA) + "]"
			}
			fmt.Fprintf(w, "#%d (%s) %s%s%s: %s\n", p.Seq, p.Kind, p.AuthorID, recips, sha, p.Body)
		}
	})
}

func (a *App) cmdDiff(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID     string
		workerName string
		workerID   string
		statOnly   bool
	)
	fs := a.newFlagSet("diff", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&workerName, "worker", "", "Filter by worker name")
	fs.StringVar(&workerID, "worker-id", "", "Filter by worker ID")
	fs.BoolVar(&statOnly, "stat", false, "Print diff stat only in text mode")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if taskID == "" && fs.NArg() > 0 {
		taskID = fs.Arg(0)
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.Diff(ctx, taskID, client.DiffOptions{
		WorkerID:   workerID,
		WorkerName: workerName,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		if len(resp.Diffs) == 0 {
			fmt.Fprintln(w, "No diffs available.")
			return
		}
		for _, d := range resp.Diffs {
			fmt.Fprintf(w, "=== %s (branch=%s %s..%s) ===\n", d.WorkerName, d.BranchName, shortSHA(d.BaseSHA), shortSHA(d.HeadSHA))
			if d.Stat != "" {
				fmt.Fprintln(w, d.Stat)
			}
			if !statOnly && d.Patch != "" {
				fmt.Fprintln(w, d.Patch)
			}
		}
	})
}

func (a *App) cmdApprove(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID       string
		permID       string
		decisionStr  string
		allowFlag    bool
		denyFlag     bool
		decidedByStr = string(protocol.DecidedByUser)
		asLead       bool
		reason       string
	)
	fs := a.newFlagSet("approve", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&permID, "id", "", "Permission request ID (required)")
	fs.StringVar(&permID, "permission", "", "Alias for --id")
	fs.StringVar(&decisionStr, "decision", "", "Decision: allow | deny")
	fs.BoolVar(&allowFlag, "allow", false, "Shortcut for --decision=allow")
	fs.BoolVar(&denyFlag, "deny", false, "Shortcut for --decision=deny")
	fs.StringVar(&decidedByStr, "decided-by", decidedByStr, "Audit actor: user | lead_delegated")
	fs.BoolVar(&asLead, "as-lead", false, "Set --decided-by=lead_delegated")
	fs.StringVar(&reason, "reason", "", "Optional audit reason")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}
	if strings.TrimSpace(permID) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--id is required"))
	}
	if allowFlag && denyFlag {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "cannot specify both --allow and --deny"))
	}
	if decisionStr == "" {
		switch {
		case allowFlag:
			decisionStr = string(protocol.DecisionAllow)
		case denyFlag:
			decisionStr = string(protocol.DecisionDeny)
		}
	}
	decision := protocol.Decision(decisionStr)
	if !decision.Resolved() {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "specify --allow, --deny, or --decision=allow|deny"))
	}
	if asLead {
		decidedByStr = string(protocol.DecidedByLeadDelegated)
	}
	decidedBy := protocol.DecidedBy(decidedByStr)
	if !decidedBy.Valid() {
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --decided-by %q", decidedByStr))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.ApprovePermission(ctx, taskID, permID, protocol.ApprovePermissionRequest{
		Decision:  decision,
		DecidedBy: decidedBy,
		Reason:    reason,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Permission %s resolved: %s (by %s)\n",
			resp.Permission.ID, resp.Permission.Decision, resp.Permission.DecidedBy)
	})
}

func (a *App) cmdApproveMode(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID    string
		modeStr   string
		updatedBy = protocol.MemberUser
	)
	fs := a.newFlagSet("approve-mode", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&modeStr, "mode", "", "Approval mode: manual | lead_delegated | always_allow")
	fs.StringVar(&updatedBy, "by", updatedBy, "Actor updating approval mode: user | lead")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if modeStr == "" && fs.NArg() > 0 {
		modeStr = fs.Arg(0)
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}
	mode := protocol.ApprovalMode(modeStr)
	if !mode.Valid() {
		return a.fail(*g, protocol.Errorf(protocol.ErrInvalidArgument, "invalid --mode %q (want manual, lead_delegated, or always_allow)", modeStr))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.SetApprovalMode(ctx, taskID, protocol.SetApprovalModeRequest{
		Mode:      mode,
		UpdatedBy: updatedBy,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Task %s approval mode set to %s (auto-resolved %d pending)\n",
			resp.Task.ID, resp.Task.LeadApprovalMode, len(resp.AutoResolved))
	})
}

func (a *App) cmdMerge(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID        string
		workerName    string
		workerID      string
		expectedSHA   string
		actor         = protocol.MemberUser
		cleanupAfter  bool
		authorizeLead optionalBoolFlag
	)
	fs := a.newFlagSet("merge", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&workerName, "worker", "", "Target worker name")
	fs.StringVar(&workerID, "worker-id", "", "Target worker ID")
	fs.StringVar(&expectedSHA, "expected-sha", "", "Expected verified commit SHA")
	fs.StringVar(&actor, "actor", actor, "Merge actor: user | lead")
	fs.BoolVar(&cleanupAfter, "cleanup", false, "Clean up worktree and branch after successful merge")
	fs.Var(&authorizeLead, "authorize-lead", "Explicitly update allow_lead_merge authorization (true/false)")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}

	req := protocol.MergeRequest{
		WorkerID:     workerID,
		WorkerName:   workerName,
		ExpectedSHA:  expectedSHA,
		Actor:        actor,
		CleanupAfter: cleanupAfter,
	}
	if authorizeLead.set {
		v := authorizeLead.value
		req.AllowLeadFlag = &v
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.Merge(ctx, taskID, req)
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		if resp.Merged {
			fmt.Fprintf(w, "Merged branch %s -> %s (task_status=%s)\n", resp.BranchName, shortSHA(resp.MergedSHA), resp.TaskStatus)
		} else {
			fmt.Fprintf(w, "Merge paused (status=%s, reason=%s): %s\n", resp.TaskStatus, resp.WaitingReason, resp.Message)
		}
	})
}

func (a *App) cmdStop(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID   string
		workerID string
		reason   string
	)
	fs := a.newFlagSet("stop", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&workerID, "worker", "", "Worker ID or name (required)")
	fs.StringVar(&workerID, "worker-id", "", "Alias for --worker")
	fs.StringVar(&reason, "reason", "", "Optional reason for stopping the worker")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}
	if strings.TrimSpace(workerID) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--worker is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.StopWorker(ctx, taskID, workerID, protocol.StopWorkerRequest{
		Reason: reason,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Stopped worker %s (status=%s)\n", resp.Worker.ID, resp.Worker.Status)
	})
}

func (a *App) cmdRetry(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID   string
		workerID string
		prompt   string
	)
	fs := a.newFlagSet("retry", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&workerID, "worker", "", "Worker ID or name (required)")
	fs.StringVar(&workerID, "worker-id", "", "Alias for --worker")
	fs.StringVar(&prompt, "prompt", "", "Optional prompt when retrying the worker")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}
	if strings.TrimSpace(workerID) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--worker is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.RetryWorker(ctx, taskID, workerID, protocol.RetryWorkerRequest{
		Prompt: prompt,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Retried worker %s (resumed=%v, status=%s)\n", resp.Worker.ID, resp.Resumed, resp.Worker.Status)
	})
}

func (a *App) cmdSwitch(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID    string
		workerID  string
		profileID string
		reason    string
	)
	fs := a.newFlagSet("switch", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&workerID, "worker", "", "Worker ID (required)")
	fs.StringVar(&workerID, "worker-id", "", "Alias for --worker")
	fs.StringVar(&profileID, "profile", "", "New allowlisted profile ID (required)")
	fs.StringVar(&profileID, "profile-id", "", "Alias for --profile")
	fs.StringVar(&reason, "reason", "", "Reason for switching profile")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}
	if strings.TrimSpace(workerID) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--worker is required"))
	}
	if strings.TrimSpace(profileID) == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--profile is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	resp, err := cli.SwitchProfile(ctx, taskID, workerID, protocol.SwitchProfileRequest{
		ProfileID: profileID,
		Reason:    reason,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, resp, func(w io.Writer) {
		fmt.Fprintf(w, "Switched worker %s to profile %s (handoff=%s, status=%s)\n",
			resp.Worker.ID, resp.Worker.SelectionLabel(), resp.Handoff, resp.Worker.Status)
	})
}

func (a *App) cmdComplete(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID        string
		summary       string
		cleanupForced bool
		acceptSubmits []int64
		interrupt     bool
		reason        string
	)
	fs := a.newFlagSet("complete", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&summary, "summary", "", "Final completion summary")
	fs.Func("accept-submit", "Accept a pending lead-routed board submission by sequence number (repeatable; requires --reason)", func(raw string) error {
		seq, err := strconv.ParseInt(strings.TrimPrefix(strings.TrimSpace(raw), "#"), 10, 64)
		if err != nil || seq <= 0 {
			return fmt.Errorf("expected a positive board sequence number")
		}
		acceptSubmits = append(acceptSubmits, seq)
		return nil
	})
	fs.BoolVar(&interrupt, "interrupt", false, "Explicitly interrupt members or leave submissions unresolved (requires --reason)")
	fs.StringVar(&reason, "reason", "", "Reason for accepting submissions or interrupting completion")
	fs.BoolVar(&cleanupForced, "force-cleanup", false, "Force cleanup of temporary worktrees")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if taskID == "" && fs.NArg() > 0 {
		taskID = fs.Arg(0)
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	task, err := cli.CompleteTask(ctx, taskID, protocol.CompleteTaskRequest{
		Summary:       summary,
		AcceptSubmits: acceptSubmits,
		Interrupt:     interrupt,
		Reason:        reason,
		CleanupForced: cleanupForced,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, task, func(w io.Writer) {
		fmt.Fprintf(w, "Completed task %s (status=%s)\n", task.ID, task.Status)
	})
}

func (a *App) cmdReopen(ctx context.Context, g *globalOpts, args []string) int {
	var (
		taskID      string
		reason      string
		title       string
		goal        string
		conventions repeatStringFlag
	)
	fs := a.newFlagSet("reopen", g)
	fs.StringVar(&taskID, "task", "", "Task ID (required)")
	fs.StringVar(&reason, "reason", "", "Reason for reopening the task into a new collaboration round")
	fs.StringVar(&title, "title", "", "Optional updated task title")
	fs.StringVar(&goal, "goal", "", "Optional updated task goal")
	fs.Var(&conventions, "convention", "Optional updated convention (repeatable)")

	if code, ok := a.parseFlags(fs, args, g); !ok {
		return code
	}
	if taskID == "" && fs.NArg() > 0 {
		taskID = fs.Arg(0)
	}
	taskID = resolveTaskIDFlag(taskID)
	if taskID == "" {
		return a.fail(*g, protocol.NewError(protocol.ErrInvalidArgument, "--task is required"))
	}

	cli := a.newClient(*g)
	defer cli.Close()

	snap, err := cli.ReopenTask(ctx, taskID, protocol.ReopenTaskRequest{
		Title:       title,
		Goal:        goal,
		Conventions: conventions,
		Reason:      reason,
	})
	if err != nil {
		return a.fail(*g, err)
	}
	return a.succeed(*g, snap, func(w io.Writer) {
		fmt.Fprintf(w, "Reopened task %s (status=%s, round=%d)\n", snap.Task.ID, snap.Task.Status, snap.Task.Round)
	})
}

func shortSHA(sha string) string {
	if len(sha) > 7 {
		return sha[:7]
	}
	return sha
}
