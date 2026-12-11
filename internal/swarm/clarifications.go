package swarm

import (
	"context"
	"slices"

	"github.com/stillpluto/swarx/internal/protocol"
)

func (c *Coordinator) listPendingClarifications(ctx context.Context, taskID string) ([]protocol.BoardPost, error) {
	posts, err := c.store.ListClarificationHistory(ctx, taskID)
	if err != nil {
		return nil, err
	}
	pending := pendingClarifications(posts)
	questions := make([]protocol.BoardPost, 0, len(pending))
	for _, post := range posts {
		if _, ok := pending[post.Seq]; ok {
			questions = append(questions, post)
		}
	}
	return questions, nil
}

func (c *Coordinator) workerHasPendingClarifications(ctx context.Context, taskID, workerID, name string) (bool, error) {
	pending, err := c.listPendingClarifications(ctx, taskID)
	if err != nil {
		return false, err
	}
	return slices.ContainsFunc(pending, func(p protocol.BoardPost) bool {
		return clarificationMatchesWorker(p, workerID, name)
	}), nil
}

// pendingClarifications folds the ordered board history. Existing replies that
// identify only a worker answer that worker's latest pending question at the
// time of the reply. An explicit reference always takes precedence.
func pendingClarifications(posts []protocol.BoardPost) map[int64]protocol.BoardPost {
	posts = currentRoundPosts(posts)
	pending := make(map[int64]protocol.BoardPost)
	for _, post := range posts {
		switch post.Kind {
		case protocol.PostClarification:
			pending[post.Seq] = post
		case protocol.PostReply:
			if post.AuthorID != protocol.MemberLead && post.AuthorID != protocol.MemberUser {
				continue
			}
			workerID := post.MetaString("target_worker_id")
			workerName := post.MetaString("target_worker_name")
			if raw, ok := post.Metadata["reply_to_seq"]; ok {
				seq := post.MetaInt64("reply_to_seq")
				if f, ok := raw.(float64); ok && f != float64(seq) {
					continue
				}
				if seq > 0 {
					if question, ok := pending[seq]; ok && clarificationMatchesWorker(question, workerID, workerName) {
						delete(pending, question.Seq)
					}
				}
				continue
			}
			delete(pending, latestClarificationForWorker(pending, workerID, workerName))
		}
	}
	return pending
}

func latestClarificationForWorker(pending map[int64]protocol.BoardPost, workerID, workerName string) int64 {
	var latest int64
	for seq, post := range pending {
		if seq > latest && clarificationMatchesWorker(post, workerID, workerName) {
			latest = seq
		}
	}
	return latest
}

func clarificationMatchesWorker(post protocol.BoardPost, workerID, workerName string) bool {
	if questionWorkerID := post.MetaString("worker_id"); questionWorkerID != "" && workerID != "" && questionWorkerID != workerID {
		return false
	}
	return (workerID != "" && post.AuthorID == workerID) || (workerName != "" && post.AuthorID == workerName)
}
