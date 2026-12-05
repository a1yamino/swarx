package swarm

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"sync"
	"time"

	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	defaultStreamHistoryCap = 256
	defaultWaitHistoryCap   = 256
)

type streamSubscriber struct {
	id     uint64
	taskID string // empty subscribes to all tasks
	ch     chan protocol.StreamEvent
}

type taskWaitQueue struct {
	events  []protocol.WaitEvent
	lastSeq int64
	notify  chan struct{}
}

// EventBus fans out real-time SSE StreamEvents (with Last-Event-ID replay) and
// maintains ordered per-task WaitEvent streams for blocking swarm_wait calls.
type EventBus struct {
	mu           sync.Mutex
	nextStreamID uint64
	nextSubID    uint64
	history      []protocol.StreamEvent
	historyCap   int
	subs         map[uint64]*streamSubscriber
	waitQueues   map[string]*taskWaitQueue
	closed       bool
}

// NewEventBus constructs an EventBus.
func NewEventBus() *EventBus {
	return &EventBus{
		historyCap: defaultStreamHistoryCap,
		subs:       make(map[uint64]*streamSubscriber),
		waitQueues: make(map[string]*taskWaitQueue),
	}
}

// PublishStream serializes payload and broadcasts a StreamEvent to all matching
// SSE subscribers, retaining it in the bounded replay buffer.
func (b *EventBus) PublishStream(evType protocol.StreamEventType, taskID string, payload any) protocol.StreamEvent {
	var raw json.RawMessage
	if payload != nil {
		if bts, err := json.Marshal(payload); err == nil {
			raw = bts
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return protocol.StreamEvent{}
	}

	b.nextStreamID++
	ev := protocol.StreamEvent{
		ID:        strconv.FormatUint(b.nextStreamID, 10),
		Type:      evType,
		TaskID:    taskID,
		Timestamp: time.Now().UTC(),
		Payload:   raw,
	}

	b.history = append(b.history, ev)
	if len(b.history) > b.historyCap {
		b.history = b.history[len(b.history)-b.historyCap:]
	}

	for _, sub := range b.subs {
		if sub.taskID != "" && sub.taskID != taskID {
			continue
		}
		select {
		case sub.ch <- ev:
		default:
			// Drop oldest queued event for slow consumer rather than blocking coordinator.
			select {
			case <-sub.ch:
			default:
			}
			select {
			case sub.ch <- ev:
			default:
			}
		}
	}
	return ev
}

// Subscribe registers an SSE subscriber for taskID (empty for all tasks).
// If lastEventID is numeric, any buffered matching events with ID > lastEventID
// are returned immediately for replay before reading from ch.
func (b *EventBus) Subscribe(taskID string, lastEventID string, bufSize int) (ch <-chan protocol.StreamEvent, replay []protocol.StreamEvent, unsubscribe func()) {
	if bufSize <= 0 {
		bufSize = 64
	}
	var afterID uint64
	if lastEventID != "" {
		if v, err := strconv.ParseUint(lastEventID, 10, 64); err == nil {
			afterID = v
		}
	}

	b.mu.Lock()
	if afterID > 0 {
		for _, ev := range b.history {
			id, err := strconv.ParseUint(ev.ID, 10, 64)
			if err != nil || id <= afterID {
				continue
			}
			if taskID != "" && ev.TaskID != taskID {
				continue
			}
			replay = append(replay, ev)
		}
	}

	subCh := make(chan protocol.StreamEvent, bufSize)
	if b.closed {
		close(subCh)
		b.mu.Unlock()
		return subCh, replay, func() {}
	}

	b.nextSubID++
	subID := b.nextSubID
	b.subs[subID] = &streamSubscriber{
		id:     subID,
		taskID: taskID,
		ch:     subCh,
	}
	b.mu.Unlock()

	var once sync.Once
	unsub := func() {
		once.Do(func() {
			b.mu.Lock()
			if s, ok := b.subs[subID]; ok {
				delete(b.subs, subID)
				close(s.ch)
			}
			b.mu.Unlock()
		})
	}
	return subCh, replay, unsub
}

// PublishWaitEvent records an actionable WaitEvent for taskID with a strictly
// monotonic per-task Seq, wakes any blocked Wait() callers, and also publishes
// a StreamWaitEvent SSE notification.
func (b *EventBus) PublishWaitEvent(ev protocol.WaitEvent) protocol.WaitEvent {
	if ev.Timestamp.IsZero() {
		ev.Timestamp = time.Now().UTC()
	}

	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return ev
	}
	q := b.ensureWaitQueueLocked(ev.TaskID)
	if ev.Seq <= q.lastSeq {
		ev.Seq = q.lastSeq + 1
	}
	q.lastSeq = ev.Seq
	q.events = append(q.events, ev)
	if len(q.events) > defaultWaitHistoryCap {
		q.events = q.events[len(q.events)-defaultWaitHistoryCap:]
	}
	close(q.notify)
	q.notify = make(chan struct{})
	b.mu.Unlock()

	b.PublishStream(protocol.StreamWaitEvent, ev.TaskID, ev)
	return ev
}

// SetMinSeq advances the per-task wait queue's lastSeq floor without emitting
// an event (used during daemon restart rehydration so newly published events
// strictly exceed persisted lead_wait_seq).
func (b *EventBus) SetMinSeq(taskID string, minSeq int64) {
	if taskID == "" || minSeq <= 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	q := b.ensureWaitQueueLocked(taskID)
	if minSeq > q.lastSeq {
		q.lastSeq = minSeq
	}
}

// Wait blocks until an actionable WaitEvent with Seq > sinceSeq exists for
// taskID, timeout expires (returning EventHeartbeat), ctx is cancelled, or the
// bus is closed.
func (b *EventBus) Wait(ctx context.Context, taskID string, sinceSeq int64, timeout time.Duration) (protocol.WaitEvent, error) {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return protocol.WaitEvent{}, context.Canceled
		}
		q := b.ensureWaitQueueLocked(taskID)
		for _, ev := range q.events {
			if ev.Seq > sinceSeq && ev.Type.NeedsLead() {
				b.mu.Unlock()
				return ev, nil
			}
		}
		notifyCh := q.notify
		lastSeq := q.lastSeq
		b.mu.Unlock()

		select {
		case <-notifyCh:
			continue
		case <-timer.C:
			seq := sinceSeq
			if lastSeq > seq {
				seq = lastSeq
			}
			return protocol.WaitEvent{
				Type:      protocol.EventHeartbeat,
				TaskID:    taskID,
				Seq:       seq,
				Timestamp: time.Now().UTC(),
				Summary:   "heartbeat: no actionable swarm events within timeout",
			}, nil
		case <-ctx.Done():
			return protocol.WaitEvent{}, ctx.Err()
		}
	}
}

// Close closes all active SSE subscriber channels and unblocks waiting callers.
func (b *EventBus) Close() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return
	}
	b.closed = true
	for id, sub := range b.subs {
		delete(b.subs, id)
		close(sub.ch)
	}
	for _, q := range b.waitQueues {
		close(q.notify)
	}
}

func (b *EventBus) ensureWaitQueueLocked(taskID string) *taskWaitQueue {
	q, ok := b.waitQueues[taskID]
	if !ok {
		q = &taskWaitQueue{notify: make(chan struct{})}
		b.waitQueues[taskID] = q
	}
	return q
}

// Board-backed wait events share their persisted identity and replay timestamp.
func postWaitEvent(post protocol.BoardPost, kind protocol.WaitEventType, workerID, workerName, summary string) protocol.WaitEvent {
	return protocol.WaitEvent{
		Type: kind, TaskID: post.TaskID, Seq: post.Seq, Timestamp: post.CreatedAt,
		Summary: summary, WorkerID: workerID, WorkerName: workerName, Post: &post,
	}
}

func boardMessageWaitEvent(post protocol.BoardPost, workerID string) protocol.WaitEvent {
	summary := fmt.Sprintf("%s -> @lead: %s", post.AuthorID, truncateOneLine(post.Body, 120))
	return postWaitEvent(post, protocol.EventBoardMessage, workerID, post.AuthorID, summary)
}

func clarificationWaitEvent(post protocol.BoardPost, workerID, workerName, question string) protocol.WaitEvent {
	summary := fmt.Sprintf("worker %s asked @lead: %s", workerName, truncateOneLine(question, 100))
	return postWaitEvent(post, protocol.EventClarificationRequested, workerID, workerName, summary)
}

func reworkWaitEvent(post protocol.BoardPost, workerID, workerName, failure string, count, limit int) protocol.WaitEvent {
	summary := fmt.Sprintf("worker %s hit rework limit (%d/%d); escalated to lead", nonEmpty(workerName, "worker"), count, limit)
	ev := postWaitEvent(post, protocol.EventReworkEscalated, workerID, workerName, summary)
	ev.Rework = &protocol.ReworkEscalationInfo{
		WorkerID: workerID, WorkerName: workerName, ReworkCount: count, ReworkLimit: limit,
		LastRefSHA: post.RefSHA, LastFailure: failure, VerifierName: post.AuthorID, EscalationPost: post.Seq,
	}
	return ev
}

func submissionWaitEvent(post protocol.BoardPost, workerID, workerName, branch, summary string, changed []string) protocol.WaitEvent {
	message := fmt.Sprintf("worker %s submitted changes (no dedicated verifier); ready for lead review", workerName)
	return readyWaitEvent(post, message, protocol.ReadyForLeadInfo{
		WorkerID: workerID, WorkerName: workerName, BranchName: branch,
		HeadSHA: post.RefSHA, Merged: branch == "", Summary: summary, Changed: changed,
	})
}

func verifiedWaitEvent(post protocol.BoardPost, workerID, workerName, branch, summary string) protocol.WaitEvent {
	message := fmt.Sprintf("verification passed for %s (%s); ready for lead final review", nonEmpty(workerName, "worker"), nonEmpty(post.RefSHA, "shared workspace"))
	return readyWaitEvent(post, message, protocol.ReadyForLeadInfo{
		WorkerID: workerID, WorkerName: workerName, BranchName: branch,
		HeadSHA: post.RefSHA, Merged: true, Summary: summary,
	})
}

func readyWaitEvent(post protocol.BoardPost, message string, ready protocol.ReadyForLeadInfo) protocol.WaitEvent {
	ev := postWaitEvent(post, protocol.EventReadyForLead, ready.WorkerID, ready.WorkerName, message)
	ev.Ready = &ready
	return ev
}

func permissionWaitEvent(perm protocol.PermissionRequest, workerName string) protocol.WaitEvent {
	return protocol.WaitEvent{
		Type: protocol.EventPermissionRequested, TaskID: perm.TaskID, Timestamp: perm.CreatedAt,
		Summary:  fmt.Sprintf("worker %s requested permission for %s (%s)", workerName, perm.ToolName, perm.CommandOrPath),
		WorkerID: perm.WorkerID, WorkerName: workerName, Permission: &perm,
	}
}

func mergePauseWaitEvent(taskID, workerID, workerName, branch string, conflict *protocol.MergeConflictInfo) protocol.WaitEvent {
	return protocol.WaitEvent{
		Type: protocol.EventMergeConflict, TaskID: taskID, Timestamp: time.Now().UTC(),
		Summary:  fmt.Sprintf("merge paused (%s) for worker %s branch %s", conflict.Reason, workerName, branch),
		WorkerID: workerID, WorkerName: workerName, Merge: conflict,
	}
}
