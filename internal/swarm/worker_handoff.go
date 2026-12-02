package swarm

import (
	"fmt"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
)

type handoffAssignment struct {
	assignment protocol.BoardPost
	submission protocol.BoardPost
	checkpoint protocol.BoardPost
	verdict    protocol.BoardPost
}

func writeHandoffBoard(b *strings.Builder, posts []protocol.BoardPost, worker protocol.Worker) {
	const assignmentLimit = 8
	const historyWindow = 50
	const historyLimit = 12

	// Coordination traffic must not evict the requirements or outcome of a formal assignment.
	var assignments []*handoffAssignment
	byAssignment := make(map[int64]*handoffAssignment)
	bySubmission := make(map[int64]*handoffAssignment)
	formalEvidence := make(map[int64]bool)
	var brief protocol.BoardPost
	for _, p := range posts {
		a := byAssignment[metaInt64(p.Metadata, "assignment_seq")]
		switch p.Kind {
		case protocol.PostBrief:
			if p.ID == store.WorkerAssignmentID(worker.ID) {
				brief = p
			}
		case protocol.PostAssignment:
			if metaString(p.Metadata, "target_worker_id") == worker.ID {
				a = &handoffAssignment{assignment: p}
				if isBoundReviewCheckpoint(p) {
					a.checkpoint = p
				}
				assignments = append(assignments, a)
				byAssignment[p.Seq] = a
			}
		case protocol.PostSubmitVerify:
			if a != nil && metaString(p.Metadata, "author_worker_id") == worker.ID {
				a.submission, a.verdict = p, protocol.BoardPost{}
				bySubmission[p.Seq] = a
				formalEvidence[p.Seq] = true
			}
		case protocol.PostVerifyPass, protocol.PostVerifyFail:
			submitSeq := metaInt64(p.Metadata, "submit_post_seq")
			a = bySubmission[submitSeq]
			if a != nil && metaString(p.Metadata, "target_worker_id") == worker.ID {
				formalEvidence[p.Seq] = true
				if a.submission.Seq == submitSeq && p.RefSHA == a.submission.RefSHA {
					a.verdict = p
				}
			}
		case protocol.PostReviewPass, protocol.PostReviewFail:
			if a != nil && metaString(p.Metadata, "author_worker_id") == worker.ID {
				a.verdict = p
			}
		case protocol.PostMonitorPing:
			if a != nil && isBoundReviewCheckpoint(p) {
				a.checkpoint = p
				formalEvidence[p.Seq] = true
			}
		}
	}

	integration := latestIntegrationReview(posts)
	for _, a := range assignments {
		if a.submission.Seq > 0 && integration.resolves(unverifiedSubmit{Post: a.submission, VerdictSeq: a.verdict.Seq}) {
			a.verdict = integration.Verdict
		}
	}
	if brief.Seq > 0 {
		b.WriteString("\nInitial brief:\n")
		writeHandoffPost(b, brief, 1200)
	}
	if len(assignments) > 0 {
		b.WriteString("\nFormal assignments in the current round:\n")
		count := 0
		for _, complete := range []bool{false, true} {
			for _, a := range slices.Backward(assignments) {
				if count == assignmentLimit {
					break
				}
				if a.complete() == complete {
					a.writePrompt(b)
					count++
				}
			}
		}
		if count < len(assignments) {
			fmt.Fprintf(b, "%d further assignments are on the board. Start with worker_read_board(since_seq=%d, limit=50) and advance since_seq to the last post returned.\n", len(assignments)-count, posts[0].Seq-1)
		}
	}
	var history []protocol.BoardPost
	for _, p := range slices.Backward(posts[max(0, len(posts)-historyWindow):]) {
		if p.Seq == brief.Seq || formalEvidence[p.Seq] || !handoffPostRelevant(p, worker) {
			continue
		}
		history = append(history, p)
		if len(history) == historyLimit {
			break
		}
	}
	if len(history) > 0 {
		b.WriteString("\nKey board history:\n")
		for _, p := range slices.Backward(history) {
			writeHandoffPost(b, p, 650)
		}
	}
	if len(posts) > 0 {
		b.WriteString("Read full posts by number with worker_read_board(seqs=[...]).\n")
	}
}

func (a handoffAssignment) complete() bool {
	if isReviewAssignment(a.assignment) {
		return a.verdict.Kind == protocol.PostReviewPass && isReviewVerdictForCheckpoint(a.verdict, a.assignment, a.checkpoint)
	}
	return a.verdict.Kind == protocol.PostVerifyPass
}

func (a handoffAssignment) writePrompt(b *strings.Builder) {
	seq := a.assignment.Seq
	fmt.Fprintf(b, "\nAssignment #%d (assignment_seq=%d, type=%s):\n", seq, seq, metaString(a.assignment.Metadata, "assignment_type"))
	writeHandoffPost(b, a.assignment, 1200)
	if a.submission.Seq > 0 {
		writeHandoffPost(b, a.submission, 900)
	}
	if a.verdict.Seq > 0 {
		writeHandoffPost(b, a.verdict, 900)
	}
	if a.checkpoint.Seq > seq {
		writeHandoffPost(b, a.checkpoint, 900)
	}
	if isReviewAssignment(a.assignment) {
		switch {
		case a.complete():
			b.WriteString("Review passed for the recorded version. If the workspace has changed, ask lead for a new recheck before reporting.\n")
		case a.checkpoint.Seq == 0:
			b.WriteString("Ask lead for a version-bound recheck before reporting.\n")
		default:
			fmt.Fprintf(b, "Review the bound version from #%d and report with worker_post(assignment_seq=%d, review_seq=%d, result=pass|fail, body=...).\n", a.checkpoint.Seq, seq, a.checkpoint.Seq)
		}
		return
	}
	switch {
	case a.complete():
		b.WriteString("Verified implementation.\n")
	case a.verdict.Kind == protocol.PostVerifyFail:
		fmt.Fprintf(b, "For rework on this assignment, address the verification failure and resubmit with worker_submit_verify(assignment_seq=%d, summary=...).\n", seq)
	case a.submission.Seq != 0:
		b.WriteString("Await verification of this submission.\n")
	default:
		fmt.Fprintf(b, "Deliver with worker_submit_verify(assignment_seq=%d, summary=...).\n", seq)
	}
}

func handoffPostRelevant(p protocol.BoardPost, worker protocol.Worker) bool {
	switch p.Kind {
	case protocol.PostBrief, protocol.PostClarification, protocol.PostReply, protocol.PostVerifyFail, protocol.PostSubmitVerify, protocol.PostEscalation, protocol.PostIntegrationSnapshot, protocol.PostMonitorPing:
		return p.AuthorID == worker.Name || metaString(p.Metadata, "target_worker_id") == worker.ID ||
			hasDirectRecipient(p.Recipients, worker.Name) || hasDirectRecipient(p.Recipients, protocol.MemberAll)
	default:
		return false
	}
}

func writeHandoffPost(b *strings.Builder, p protocol.BoardPost, bodyLimit int) {
	fmt.Fprintf(b, "- #%d [%s] from %s", p.Seq, p.Kind, truncatePromptBlock(p.AuthorID, 100))
	if len(p.Recipients) > 0 {
		fmt.Fprintf(b, " to %s", truncatePromptBlock(strings.Join(p.Recipients, ", "), 180))
	}
	if p.RefSHA != "" {
		fmt.Fprintf(b, " (ref_sha=%s)", truncatePromptBlock(p.RefSHA, 128))
	}
	if path := metaString(p.Metadata, "worktree_path"); path != "" {
		fmt.Fprintf(b, " (worktree_path=%s)", truncatePromptBlock(path, 280))
	}
	if seq := metaInt64(p.Metadata, "assignment_seq"); seq > 0 {
		fmt.Fprintf(b, " (assignment_seq=%d)", seq)
	}
	if seq := metaInt64(p.Metadata, "review_seq"); seq > 0 {
		fmt.Fprintf(b, " (review_seq=%d)", seq)
	}
	fmt.Fprintf(b, ": %s\n", truncatePromptBlock(p.Body, bodyLimit))
}
