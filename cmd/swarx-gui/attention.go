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

func compareAttentionItems(a, b AttentionItem) int {
	if a.Priority != b.Priority {
		return a.Priority - b.Priority
	}
	return strings.Compare(a.TaskID, b.TaskID)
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

func taskBranch(snap *protocol.TaskSnapshot, diffs []protocol.BranchDiff) string {
	if snap != nil {
		for _, wk := range snap.Workers {
			if wk.WorkspaceScope() == protocol.WorktreeIsolated && wk.BranchName != "" {
				return wk.BranchName
			}
		}
	}
	for _, d := range diffs {
		if d.BranchName != "" {
			return d.BranchName
		}
	}
	return ""
}

func taskReworkLimit(task protocol.Task) int {
	if task.ReworkLimit <= 0 {
		return protocol.DefaultReworkLimit
	}
	return task.ReworkLimit
}

func workerNeedsIntervention(worker protocol.Worker, reworkLimit int) bool {
	return worker.ReworkCount >= reworkLimit || worker.Status == protocol.WorkerQuotaExhausted || worker.Status == protocol.WorkerFailed
}

var attentionPresentation = map[AttentionKind]struct {
	badge, action string
	priority      int
}{
	AttentionPermission:    {"等待权限", "去审批", 1},
	AttentionCircuitBroken: {"返工熔断", "处理熔断", 2},
	AttentionQuota:         {"配额耗尽", "换预设续跑", 3},
	AttentionClarification: {"待答复", "答复澄清", 4},
	AttentionWaitingMerge:  {"等待合入", "处理合入", 5},
}

func taskAttention(task protocol.Task, kind AttentionKind, severity AttentionSeverity, summary string) *AttentionItem {
	status := attentionPresentation[kind]
	return &AttentionItem{
		TaskID: task.ID, TaskTitle: task.Title, Kind: kind, Severity: severity,
		Badge: status.badge, Summary: summary, ActionLabel: status.action,
		TargetTab: sideTabBoard, Priority: status.priority,
	}
}

func mergeAttention(task protocol.Task, merge protocol.MergeConflictInfo) *AttentionItem {
	severity := SeverityWarning
	switch merge.Reason {
	case "merge_conflict", "dirty_worktree", "sha_drift":
		severity = SeverityDanger
	}
	item := taskAttention(task, AttentionWaitingMerge, severity,
		fmt.Sprintf("%s · %s", merge.BranchName, mergeReasonLabel(merge.Reason)))
	item.WorkerID, item.WorkerName = merge.WorkerID, merge.WorkerName
	return item
}

// EvaluateWorkerAttention returns the active AttentionItem for a single worker,
// or nil when the worker is operating normally without blocking attention.
func EvaluateWorkerAttention(
	task protocol.Task,
	worker protocol.Worker,
	pendingPerms []protocol.PermissionRequest,
	inbox protocol.InboxResponse,
) *AttentionItem {
	workerAttention := func(kind AttentionKind, severity AttentionSeverity, summary string) *AttentionItem {
		item := taskAttention(task, kind, severity, summary)
		item.WorkerID, item.WorkerName = worker.ID, worker.Name
		return item
	}

	// 1. Waiting permission (explicit status or matching pending request).
	for _, p := range pendingPerms {
		if p.Decision == protocol.DecisionPending && p.WorkerID == worker.ID {
			sev := SeverityWarning
			if p.NonDelegable {
				sev = SeverityDanger
			}
			return workerAttention(AttentionPermission, sev, fmt.Sprintf("%s: %s", p.ToolName, truncateRunes(p.CommandOrPath, 32)))
		}
	}
	if worker.Status == protocol.WorkerWaitingPermission {
		return workerAttention(AttentionPermission, SeverityWarning, "权限确认挂起中")
	}

	// 2. Rework circuit-breaker escalation.
	limit := taskReworkLimit(task)
	if worker.ReworkCount >= limit {
		return workerAttention(AttentionCircuitBroken, SeverityDanger, fmt.Sprintf("返工已达 %d/%d 轮上限", worker.ReworkCount, limit))
	}

	// 3. Quota exhausted (or failed worker needing retry / profile switch).
	if worker.Status == protocol.WorkerQuotaExhausted {
		summary := "配额耗尽，建议换预设续跑"
		if worker.LastError != "" {
			summary = truncateRunes(worker.LastError, 32)
		}
		return workerAttention(AttentionQuota, SeverityDanger, summary)
	}

	// 4. Waiting clarification.
	for _, post := range inboxClarificationPosts(inbox) {
		if post.AuthorID == worker.Name || post.AuthorID == worker.ID {
			return workerAttention(AttentionClarification, SeverityWarning, truncateRunes(post.Body, 32))
		}
	}
	if inbox.PendingClarifications == nil && worker.Status == protocol.WorkerWaitingClarification {
		return workerAttention(AttentionClarification, SeverityWarning, "等待负责人或用户澄清")
	}

	// 5. Waiting merge for this worker's branch.
	for _, wm := range inbox.WaitingMerge {
		if (wm.WorkerID != "" && wm.WorkerID == worker.ID) ||
			(wm.WorkerName != "" && wm.WorkerName == worker.Name) ||
			(wm.BranchName != "" && worker.BranchName != "" && wm.BranchName == worker.BranchName) {
			item := mergeAttention(task, wm)
			item.WorkerID, item.WorkerName = worker.ID, worker.Name
			return item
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

// A newer board reply or passing verification clears an older live escalation.
func activeBoardEscalation(board []protocol.BoardPost, flagged bool, seq int64) (string, bool) {
	active, _, body, resolved, resolvedSeq := boardEscalationState(board)
	return body, active || (flagged && (!resolved || (seq > 0 && resolvedSeq > 0 && seq > resolvedSeq)))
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
	if task.Status.Closed() {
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
		item := taskAttention(task, AttentionPermission, sev, fmt.Sprintf("%s: %s", p.ToolName, truncateRunes(p.CommandOrPath, 30)))
		item.WorkerID = p.WorkerID
		item.Badge = fmt.Sprintf("等待权限(%d)", len(pendingPerms))
		consider(item)
	}

	escBody, hasEscalationPost := activeBoardEscalation(board, flaggedEscalation, sseSeq)
	if hasEscalationPost {
		summary := "返工达到熔断上限，等待裁决"
		if escBody != "" {
			summary = truncateRunes(escBody, 32)
		}
		consider(taskAttention(task, AttentionCircuitBroken, SeverityDanger, summary))
	}

	// Pending clarification posts at task level.
	if posts := inboxClarificationPosts(inbox); len(posts) > 0 {
		post := posts[0]
		item := taskAttention(task, AttentionClarification, SeverityWarning, fmt.Sprintf("@%s: %s", post.AuthorID, truncateRunes(post.Body, 26)))
		item.WorkerName = post.AuthorID
		consider(item)
	}

	// Waiting merge at task level.
	if len(inbox.WaitingMerge) > 0 {
		wm := inbox.WaitingMerge[0]
		consider(mergeAttention(task, wm))
	} else if task.Status == protocol.TaskWaitingMerge {
		consider(taskAttention(task, AttentionWaitingMerge, SeverityWarning, "分支等待用户授权合入"))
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
