package main

import (
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

// AttentionKind classifies a blocking or high-attention condition that triggers
// a high-contrast Attention Ring on the left vertical task/worker rail and
// enables one-click jumping to the matching right-side action panel.
type AttentionKind string

const (
	AttentionNone          AttentionKind = ""
	AttentionPermission    AttentionKind = "waiting_permission"
	AttentionCircuitBroken AttentionKind = "circuit_broken"
	AttentionQuota         AttentionKind = "quota_exhausted"
	AttentionClarification AttentionKind = "waiting_clarification"
	AttentionWaitingMerge  AttentionKind = "waiting_merge"
)

// AttentionSeverity drives the high-contrast ring palette (danger vs warning).
type AttentionSeverity string

const (
	SeverityWarning AttentionSeverity = "warning"
	SeverityDanger  AttentionSeverity = "danger"
)

// AttentionItem describes the highest-priority attention state for a task or
// worker, including which right-side panel tab handles it.
type AttentionItem struct {
	TaskID      string
	TaskTitle   string
	WorkerID    string
	WorkerName  string
	Kind        AttentionKind
	Severity    AttentionSeverity
	Badge       string
	Summary     string
	ActionLabel string
	TargetTab   int
	Priority    int // lower is higher urgency
}

// DiffLineStats aggregates added and deleted lines across one or more diffs.
type DiffLineStats struct {
	Added   int
	Deleted int
}

func (d DiffLineStats) Empty() bool {
	return d.Added == 0 && d.Deleted == 0
}

func (d DiffLineStats) Format() string {
	return fmt.Sprintf("+%d / -%d", d.Added, d.Deleted)
}

var (
	reInsertions = regexp.MustCompile(`(\d+)\s+insertion`)
	reDeletions  = regexp.MustCompile(`(\d+)\s+deletion`)
)

// ComputeDiffStats calculates total added and deleted lines from unified patch
// contents, falling back to git diff --stat summaries when Patch is empty.
func ComputeDiffStats(diffs []protocol.BranchDiff) DiffLineStats {
	var total DiffLineStats
	for _, d := range diffs {
		st := computeSingleDiffStats(d)
		total.Added += st.Added
		total.Deleted += st.Deleted
	}
	return total
}

func computeSingleDiffStats(d protocol.BranchDiff) DiffLineStats {
	if strings.TrimSpace(d.Patch) != "" {
		var st DiffLineStats
		for _, line := range strings.Split(d.Patch, "\n") {
			if line == "" {
				continue
			}
			if strings.HasPrefix(line, "+++") || strings.HasPrefix(line, "---") ||
				strings.HasPrefix(line, "diff --git ") || strings.HasPrefix(line, "index ") ||
				strings.HasPrefix(line, "@@") {
				continue
			}
			switch line[0] {
			case '+':
				st.Added++
			case '-':
				st.Deleted++
			}
		}
		return st
	}
	return parseStatSummary(d.Stat)
}

func parseStatSummary(stat string) DiffLineStats {
	var st DiffLineStats
	if strings.TrimSpace(stat) == "" {
		return st
	}
	foundSummary := false
	if m := reInsertions.FindStringSubmatch(stat); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			st.Added = n
			foundSummary = true
		}
	}
	if m := reDeletions.FindStringSubmatch(stat); len(m) == 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			st.Deleted = n
			foundSummary = true
		}
	}
	if foundSummary {
		return st
	}
	// Fallback: count '+' and '-' histogram markers on git --stat file lines
	// (e.g. " exporter.go | 6 ++++--").
	for _, line := range strings.Split(stat, "\n") {
		_, rhs, ok := strings.Cut(line, "|")
		if !ok {
			continue
		}
		st.Added += strings.Count(rhs, "+")
		st.Deleted += strings.Count(rhs, "-")
	}
	return st
}

// WorkerDiffStats computes line stats for a specific worker from task diffs.
func WorkerDiffStats(worker protocol.Worker, diffs []protocol.BranchDiff) DiffLineStats {
	var matched []protocol.BranchDiff
	for _, d := range diffs {
		if (d.WorkerID != "" && d.WorkerID == worker.ID) ||
			(d.WorkerName != "" && d.WorkerName == worker.Name) ||
			(d.BranchName != "" && worker.BranchName != "" && d.BranchName == worker.BranchName) {
			matched = append(matched, d)
		}
	}
	return ComputeDiffStats(matched)
}

// IsWorktreeWorker reports whether a worker runs in an isolated git worktree.
func IsWorktreeWorker(w protocol.Worker) bool {
	return strings.TrimSpace(w.WorktreePath) != "" || strings.TrimSpace(w.BranchName) != ""
}

// TaskWorkspaceEnv returns the environment badge ("worktree" vs "shared") and
// primary git branch display string for a task.
func TaskWorkspaceEnv(task protocol.Task, snap *protocol.TaskSnapshot, diffs []protocol.BranchDiff) (envBadge string, branch string) {
	hasWorktree := task.ActiveWorktreeMode == protocol.WorktreeOn
	if snap != nil {
		for _, wk := range snap.Workers {
			if IsWorktreeWorker(wk) {
				hasWorktree = true
				if branch == "" && wk.BranchName != "" {
					branch = wk.BranchName
				}
			}
		}
	}
	if branch == "" {
		for _, d := range diffs {
			if d.BranchName != "" {
				branch = d.BranchName
				hasWorktree = true
				break
			}
		}
	}
	if hasWorktree {
		return "worktree", branch
	}
	return "shared", branch
}

// EvaluateWorkerAttention returns the active AttentionItem for a single worker,
// or nil when the worker is operating normally without blocking attention.
func EvaluateWorkerAttention(
	task protocol.Task,
	worker protocol.Worker,
	pendingPerms []protocol.PermissionRequest,
	inbox protocol.InboxResponse,
) *AttentionItem {
	// 1. Waiting permission (explicit status or matching pending request).
	for _, p := range pendingPerms {
		if p.Decision == protocol.DecisionPending && p.WorkerID == worker.ID {
			sev := SeverityWarning
			if p.NonDelegable {
				sev = SeverityDanger
			}
			return &AttentionItem{
				TaskID:      task.ID,
				TaskTitle:   task.Title,
				WorkerID:    worker.ID,
				WorkerName:  worker.Name,
				Kind:        AttentionPermission,
				Severity:    sev,
				Badge:       "等待权限",
				Summary:     fmt.Sprintf("%s: %s", p.ToolName, truncateRunes(p.CommandOrPath, 32)),
				ActionLabel: "去审批",
				TargetTab:   sideTabPermissions,
				Priority:    1,
			}
		}
	}
	if worker.Status == protocol.WorkerWaitingPermission {
		return &AttentionItem{
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			WorkerID:    worker.ID,
			WorkerName:  worker.Name,
			Kind:        AttentionPermission,
			Severity:    SeverityWarning,
			Badge:       "等待权限",
			Summary:     "权限确认挂起中",
			ActionLabel: "去审批",
			TargetTab:   sideTabPermissions,
			Priority:    1,
		}
	}

	// 2. Rework circuit-breaker escalation.
	limit := task.ReworkLimit
	if limit <= 0 {
		limit = protocol.DefaultReworkLimit
	}
	if worker.ReworkCount >= limit {
		return &AttentionItem{
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			WorkerID:    worker.ID,
			WorkerName:  worker.Name,
			Kind:        AttentionCircuitBroken,
			Severity:    SeverityDanger,
			Badge:       "返工熔断",
			Summary:     fmt.Sprintf("返工已达 %d/%d 轮上限", worker.ReworkCount, limit),
			ActionLabel: "处理熔断",
			TargetTab:   sideTabActivity,
			Priority:    2,
		}
	}

	// 3. Quota exhausted (or failed worker needing retry / profile switch).
	if worker.Status == protocol.WorkerQuotaExhausted {
		summary := "配额耗尽，建议换预设续跑"
		if worker.LastError != "" {
			summary = truncateRunes(worker.LastError, 32)
		}
		return &AttentionItem{
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			WorkerID:    worker.ID,
			WorkerName:  worker.Name,
			Kind:        AttentionQuota,
			Severity:    SeverityDanger,
			Badge:       "配额耗尽",
			Summary:     summary,
			ActionLabel: "换预设续跑",
			TargetTab:   sideTabActivity,
			Priority:    3,
		}
	}

	// 4. Waiting clarification.
	for _, post := range inboxClarificationPosts(inbox) {
		if post.AuthorID == worker.Name || post.AuthorID == worker.ID {
			return &AttentionItem{
				TaskID:      task.ID,
				TaskTitle:   task.Title,
				WorkerID:    worker.ID,
				WorkerName:  worker.Name,
				Kind:        AttentionClarification,
				Severity:    SeverityWarning,
				Badge:       "待答复",
				Summary:     truncateRunes(post.Body, 32),
				ActionLabel: "答复澄清",
				TargetTab:   sideTabInbox,
				Priority:    4,
			}
		}
	}
	if inbox.PendingClarifications == nil && worker.Status == protocol.WorkerWaitingClarification {
		return &AttentionItem{
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			WorkerID:    worker.ID,
			WorkerName:  worker.Name,
			Kind:        AttentionClarification,
			Severity:    SeverityWarning,
			Badge:       "待答复",
			Summary:     "等待负责人或用户澄清",
			ActionLabel: "答复澄清",
			TargetTab:   sideTabInbox,
			Priority:    4,
		}
	}

	// 5. Waiting merge for this worker's branch.
	for _, wm := range inbox.WaitingMerge {
		if (wm.WorkerID != "" && wm.WorkerID == worker.ID) ||
			(wm.WorkerName != "" && wm.WorkerName == worker.Name) ||
			(wm.BranchName != "" && worker.BranchName != "" && wm.BranchName == worker.BranchName) {
			sev := SeverityWarning
			if wm.Reason == "merge_conflict" || wm.Reason == "dirty_worktree" || wm.Reason == "sha_drift" {
				sev = SeverityDanger
			}
			return &AttentionItem{
				TaskID:      task.ID,
				TaskTitle:   task.Title,
				WorkerID:    worker.ID,
				WorkerName:  worker.Name,
				Kind:        AttentionWaitingMerge,
				Severity:    sev,
				Badge:       "等待合入",
				Summary:     fmt.Sprintf("%s · %s", wm.BranchName, mergeReasonLabel(wm.Reason)),
				ActionLabel: "处理合入",
				TargetTab:   sideTabInbox,
				Priority:    5,
			}
		}
	}

	return nil
}

// boardEscalationState inspects an ordered board timeline (oldest -> newest)
// and reports whether an unresolved PostEscalation is currently active, or the
// newest PostReply/PostVerifyPass seq that superseded an earlier escalation.
func boardEscalationState(board []protocol.BoardPost) (active bool, escSeq int64, escBody string, resolved bool, resolvedSeq int64) {
	for i := len(board) - 1; i >= 0; i-- {
		p := board[i]
		switch p.Kind {
		case protocol.PostEscalation:
			return true, p.Seq, p.Body, false, 0
		case protocol.PostReply, protocol.PostVerifyPass:
			return false, 0, "", true, p.Seq
		}
	}
	return false, 0, "", false, 0
}

// EvaluateTaskAttention returns the highest-priority AttentionItem across a
// task, its workers, pending permissions, board escalations, and inbox items.
//
// flaggedEscalation / flaggedSeq represent a live SSE EventReworkEscalated or
// PostEscalation notice that may arrive ahead of a board refresh. A newer
// PostReply or PostVerifyPass on board supersedes the escalation flag.
func EvaluateTaskAttention(
	task protocol.Task,
	snap *protocol.TaskSnapshot,
	inbox protocol.InboxResponse,
	board []protocol.BoardPost,
	flaggedEscalation bool,
	flaggedSeq ...int64,
) *AttentionItem {
	if task.Status.Terminal() {
		return nil
	}

	var sseSeq int64
	if len(flaggedSeq) > 0 {
		sseSeq = flaggedSeq[0]
	}

	var best *AttentionItem
	consider := func(cand *AttentionItem) {
		if cand == nil {
			return
		}
		if best == nil || cand.Priority < best.Priority {
			best = cand
		}
	}

	pendingPerms := collectPendingPerms(snap, inbox)
	if snap != nil {
		for _, wk := range snap.Workers {
			consider(EvaluateWorkerAttention(task, wk, pendingPerms, inbox))
		}
	}

	// Task-level pending permissions (even if worker record not loaded yet).
	if len(pendingPerms) > 0 {
		p := pendingPerms[0]
		sev := SeverityWarning
		for _, item := range pendingPerms {
			if item.NonDelegable {
				sev = SeverityDanger
				break
			}
		}
		consider(&AttentionItem{
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			WorkerID:    p.WorkerID,
			Kind:        AttentionPermission,
			Severity:    sev,
			Badge:       fmt.Sprintf("等待权限(%d)", len(pendingPerms)),
			Summary:     fmt.Sprintf("%s: %s", p.ToolName, truncateRunes(p.CommandOrPath, 30)),
			ActionLabel: "去审批",
			TargetTab:   sideTabPermissions,
			Priority:    1,
		})
	}

	// Task-level rework escalation post or live SSE rework_escalated event.
	// Always inspect board even when flaggedEscalation is true so a newer
	// PostReply or PostVerifyPass supersedes a stale SSE escalation flag.
	boardEsc, _, escBody, boardResolved, resolvedSeq := boardEscalationState(board)
	hasEscalationPost := boardEsc
	if !hasEscalationPost && flaggedEscalation {
		if !boardResolved {
			hasEscalationPost = true
		} else if sseSeq > 0 && resolvedSeq > 0 && sseSeq > resolvedSeq {
			// A newer SSE escalation arrived after the latest resolved board post.
			hasEscalationPost = true
		}
	}
	if hasEscalationPost {
		summary := "返工达到熔断上限，等待裁决"
		if escBody != "" {
			summary = truncateRunes(escBody, 32)
		}
		consider(&AttentionItem{
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			Kind:        AttentionCircuitBroken,
			Severity:    SeverityDanger,
			Badge:       "返工熔断",
			Summary:     summary,
			ActionLabel: "处理熔断",
			TargetTab:   sideTabActivity,
			Priority:    2,
		})
	}

	// Pending clarification posts at task level.
	if posts := inboxClarificationPosts(inbox); len(posts) > 0 {
		post := posts[0]
		consider(&AttentionItem{
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			WorkerName:  post.AuthorID,
			Kind:        AttentionClarification,
			Severity:    SeverityWarning,
			Badge:       "待答复",
			Summary:     fmt.Sprintf("@%s: %s", post.AuthorID, truncateRunes(post.Body, 26)),
			ActionLabel: "答复澄清",
			TargetTab:   sideTabInbox,
			Priority:    4,
		})
	}

	// Waiting merge at task level.
	if len(inbox.WaitingMerge) > 0 {
		wm := inbox.WaitingMerge[0]
		sev := SeverityWarning
		if wm.Reason == "merge_conflict" || wm.Reason == "dirty_worktree" || wm.Reason == "sha_drift" {
			sev = SeverityDanger
		}
		consider(&AttentionItem{
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			WorkerID:    wm.WorkerID,
			WorkerName:  wm.WorkerName,
			Kind:        AttentionWaitingMerge,
			Severity:    sev,
			Badge:       "等待合入",
			Summary:     fmt.Sprintf("%s · %s", wm.BranchName, mergeReasonLabel(wm.Reason)),
			ActionLabel: "处理合入",
			TargetTab:   sideTabInbox,
			Priority:    5,
		})
	} else if task.Status == protocol.TaskWaitingMerge {
		consider(&AttentionItem{
			TaskID:      task.ID,
			TaskTitle:   task.Title,
			Kind:        AttentionWaitingMerge,
			Severity:    SeverityWarning,
			Badge:       "等待合入",
			Summary:     "分支等待用户授权合入",
			ActionLabel: "处理合入",
			TargetTab:   sideTabInbox,
			Priority:    5,
		})
	}

	return best
}

func collectPendingPerms(snap *protocol.TaskSnapshot, inbox protocol.InboxResponse) []protocol.PermissionRequest {
	seen := make(map[string]struct{})
	var out []protocol.PermissionRequest
	add := func(list []protocol.PermissionRequest) {
		for _, p := range list {
			if p.Decision != protocol.DecisionPending {
				continue
			}
			if _, ok := seen[p.ID]; ok {
				continue
			}
			seen[p.ID] = struct{}{}
			out = append(out, p)
		}
	}
	if snap != nil {
		add(snap.PendingPermissions)
	}
	add(inbox.PendingPermissions)
	return out
}

// ActiveWorkerToolSummary returns a concise live tool action string for a
// worker from SSE WorkerActivityEvent history or fallback snapshot state.
func ActiveWorkerToolSummary(
	worker protocol.Worker,
	activities []protocol.WorkerActivityEvent,
	pendingPerms []protocol.PermissionRequest,
) string {
	for i := len(activities) - 1; i >= 0; i-- {
		act := activities[i]
		if (act.WorkerID != "" && act.WorkerID == worker.ID) ||
			(act.WorkerName != "" && act.WorkerName == worker.Name) {
			return formatActivitySummary(act)
		}
	}
	for _, p := range pendingPerms {
		if p.Decision == protocol.DecisionPending && p.WorkerID == worker.ID {
			return fmt.Sprintf("请求 %s: %s", p.ToolName, truncateRunes(p.CommandOrPath, 24))
		}
	}
	switch worker.Status {
	case protocol.WorkerWaitingPermission:
		return "等待权限审批"
	case protocol.WorkerWaitingClarification:
		return "等待澄清答复"
	case protocol.WorkerQuotaExhausted:
		return "配额耗尽 · 需换预设"
	case protocol.WorkerFailed:
		if worker.LastError != "" {
			return "失败: " + truncateRunes(worker.LastError, 24)
		}
		return "执行失败"
	case protocol.WorkerRunning:
		return "执行中"
	case protocol.WorkerStarting:
		return "启动中"
	case protocol.WorkerStopped:
		return "已停止"
	default:
		return "待命"
	}
}

// ActiveTaskToolSummary returns the most relevant active tool action string
// across all workers in a task for display on the task rail card.
func ActiveTaskToolSummary(
	snap *protocol.TaskSnapshot,
	activities []protocol.WorkerActivityEvent,
	pendingPerms []protocol.PermissionRequest,
) string {
	if len(activities) > 0 {
		act := activities[len(activities)-1]
		prefix := ""
		if act.WorkerName != "" {
			prefix = "@" + act.WorkerName + " "
		}
		return prefix + formatActivitySummary(act)
	}
	if len(pendingPerms) > 0 {
		p := pendingPerms[0]
		return fmt.Sprintf("权限: %s (%s)", p.ToolName, truncateRunes(p.CommandOrPath, 22))
	}
	if snap != nil {
		for _, wk := range snap.Workers {
			if wk.Status == protocol.WorkerRunning || wk.Status.Blocked() || wk.Status == protocol.WorkerQuotaExhausted {
				return "@" + wk.Name + " " + ActiveWorkerToolSummary(wk, nil, pendingPerms)
			}
		}
		if len(snap.Workers) > 0 {
			return fmt.Sprintf("%d 名成员待命", len(snap.Workers))
		}
	}
	return "前台待命"
}

func formatActivitySummary(act protocol.WorkerActivityEvent) string {
	switch {
	case act.ToolName != "" && act.Text != "":
		return fmt.Sprintf("%s · %s", act.ToolName, truncateRunes(act.Text, 24))
	case act.ToolName != "":
		return "工具: " + act.ToolName
	case act.Text != "":
		return truncateRunes(act.Text, 30)
	case act.Kind != "":
		return act.Kind
	default:
		return "活动中"
	}
}

// RecentWorkerActivities returns up to limit most recent activities (newest first)
// belonging to worker.
func RecentWorkerActivities(worker protocol.Worker, activities []protocol.WorkerActivityEvent, limit int) []protocol.WorkerActivityEvent {
	if limit <= 0 || len(activities) == 0 {
		return nil
	}
	var out []protocol.WorkerActivityEvent
	for i := len(activities) - 1; i >= 0 && len(out) < limit; i-- {
		act := activities[i]
		if (act.WorkerID != "" && act.WorkerID == worker.ID) ||
			(act.WorkerName != "" && act.WorkerName == worker.Name) {
			out = append(out, act)
		}
	}
	return out
}

// LatestWorkerFailureSummary extracts the most recent escalation or verification
// failure summary relevant to worker from the board, falling back to LastError.
func LatestWorkerFailureSummary(worker protocol.Worker, board []protocol.BoardPost) string {
	for i := len(board) - 1; i >= 0; i-- {
		p := board[i]
		if p.Kind != protocol.PostEscalation && p.Kind != protocol.PostVerifyFail {
			continue
		}
		targetID, _ := p.Metadata["target_worker_id"].(string)
		matches := targetID == worker.ID ||
			p.AuthorID == worker.Name ||
			p.AuthorID == worker.ID
		if !matches {
			for _, r := range p.Recipients {
				if r == worker.Name || r == worker.ID {
					matches = true
					break
				}
			}
		}
		if matches && strings.TrimSpace(p.Body) != "" {
			return strings.TrimSpace(p.Body)
		}
	}
	if strings.TrimSpace(worker.LastError) != "" {
		return strings.TrimSpace(worker.LastError)
	}
	return ""
}

// LatestWorkerBoardSummary returns the most recent non-empty message body posted
// by worker on the task board, formatted as a concise single-line preview.
func LatestWorkerBoardSummary(worker protocol.Worker, board []protocol.BoardPost) string {
	for i := len(board) - 1; i >= 0; i-- {
		p := board[i]
		if p.AuthorID == "" {
			continue
		}
		if p.AuthorID == worker.Name || p.AuthorID == worker.ID ||
			(worker.Name != "" && strings.EqualFold(p.AuthorID, worker.Name)) {
			if body := truncateRunes(p.Body, 32); body != "" {
				return "💬 " + body
			}
		}
	}
	return ""
}

// LatestTaskBoardSummary returns the most recent non-empty board post body as a
// concise single-line preview.
func LatestTaskBoardSummary(board []protocol.BoardPost) string {
	for i := len(board) - 1; i >= 0; i-- {
		if body := truncateRunes(board[i].Body, 32); body != "" {
			if board[i].AuthorID != "" {
				return fmt.Sprintf("💬 @%s: %s", board[i].AuthorID, body)
			}
			return "💬 " + body
		}
	}
	return ""
}

func truncateRunes(s string, maxLen int) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	if maxLen <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= maxLen {
		return s
	}
	if maxLen <= 1 {
		return string(r[:maxLen])
	}
	return string(r[:maxLen-1]) + "…"
}
