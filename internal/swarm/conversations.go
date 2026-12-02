package swarm

import (
	"context"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/store"
	"github.com/a1yamino/swarx/internal/worktree"
)

func (c *Coordinator) SetTaskArchived(ctx context.Context, taskID string, archived bool) error {
	if err := c.store.SetTaskArchived(ctx, taskID, archived); err != nil {
		if protocol.IsCode(err, protocol.ErrNotFound) {
			return protocol.NewError(protocol.ErrNotFound, "对话已不存在，请刷新列表")
		}
		return err
	}
	if task, err := c.store.GetTask(ctx, taskID); err == nil {
		c.events.PublishStream(protocol.StreamTaskUpdated, taskID, task)
	}
	c.events.PublishStream(protocol.StreamTaskListUpdated, "", nil)
	return nil
}

// trackConversationWork keeps deletion from passing its checks while an
// operation is preparing or closing a runner, or modifying its worktree.
// Call before reading the task so a deleted task fails at that read.
func (c *Coordinator) trackConversationWork(taskID string) func() {
	c.conversationMu.Lock()
	c.conversationWork[taskID]++
	c.conversationMu.Unlock()
	return func() {
		c.conversationMu.Lock()
		c.conversationWork[taskID]--
		if c.conversationWork[taskID] == 0 {
			delete(c.conversationWork, taskID)
		}
		c.conversationMu.Unlock()
	}
}

func (c *Coordinator) DeleteTask(ctx context.Context, taskID string, terminalBusy func(string) bool) error {
	_, err := c.deleteConversations(terminalBusy, func(check func(store.TaskDeletionState) error) ([]string, error) {
		return []string{taskID}, c.store.DeleteTask(ctx, taskID, check)
	})
	return err
}

func (c *Coordinator) DeleteWorkspaces(ctx context.Context, workspaceID string, wholeProject bool, checkWorkspaces func([]protocol.Workspace) error, terminalBusy func(string) bool) ([]string, error) {
	return c.deleteConversations(terminalBusy, func(check func(store.TaskDeletionState) error) ([]string, error) {
		return c.store.DeleteWorkspaces(ctx, workspaceID, wholeProject, checkWorkspaces, check)
	})
}

func (c *Coordinator) deleteConversations(terminalBusy func(string) bool, deleteRecords func(func(store.TaskDeletionState) error) ([]string, error)) ([]string, error) {
	c.conversationMu.Lock()
	defer c.conversationMu.Unlock()

	workersByTask := make(map[string][]protocol.Worker)
	taskIDs, err := deleteRecords(func(task store.TaskDeletionState) error {
		if terminalBusy(task.ID) {
			return protocol.Errorf(protocol.ErrConflict, "对话「%s」有正在使用的终端，请先结束命令或退出终端", task.Title)
		}
		if err := c.checkConversationDeletion(task); err != nil {
			return err
		}
		workersByTask[task.ID] = task.Workers
		return nil
	})
	if err != nil {
		return nil, err
	}
	var workerIDs []string
	for _, id := range taskIDs {
		c.clearTaskMemory(id)
		for _, worker := range workersByTask[id] {
			workerIDs = append(workerIDs, worker.ID)
			if worker.VerificationOutputDir != "" {
				_ = worktree.CleanupVerificationOutput(worker.WorktreePath, worker.VerificationOutputDir)
			}
		}
	}
	c.mu.Lock()
	for _, id := range workerIDs {
		delete(c.workerTokens, id)
	}
	c.mu.Unlock()
	return taskIDs, nil
}

func (c *Coordinator) checkConversationDeletion(task store.TaskDeletionState) error {
	if c.conversationWork[task.ID] > 0 {
		return protocol.Errorf(protocol.ErrConflict, "对话「%s」仍在启动、停止成员或处理协作操作，请等待操作完成后重试", task.Title)
	}
	if task.PendingPermission || task.Status == protocol.TaskWaitingConfirmation {
		return protocol.Errorf(protocol.ErrConflict, "对话「%s」有待确认事项，请处理后再删除，或取消该协作任务", task.Title)
	}
	runner := c.conversationRunnerName(task.Workers)
	if runner != "" {
		return protocol.Errorf(protocol.ErrConflict, "对话「%s」的成员 @%s 会话仍在运行，请先停止该成员", task.Title, runner)
	}
	if task.Status.Closed() {
		// History from a completed, failed, or cancelled task is no longer pending work.
		return nil
	}
	for _, worker := range task.Workers {
		if worker.Status.Active() {
			return protocol.Errorf(protocol.ErrConflict, "对话「%s」的成员 @%s 仍在运行，请先停止该成员", task.Title, worker.Name)
		}
		if worker.Status.Blocked() {
			return protocol.Errorf(protocol.ErrConflict, "对话「%s」的成员 @%s 正在等待，请处理待办事项或取消该协作任务", task.Title, worker.Name)
		}
	}
	if task.WaitingMerge || task.Status == protocol.TaskWaitingMerge {
		return protocol.Errorf(protocol.ErrConflict, "对话「%s」有待处理的合入，请处理后再删除，或取消该协作任务", task.Title)
	}
	if len(pendingClarifications(task.Posts)) != 0 {
		return protocol.Errorf(protocol.ErrConflict, "对话「%s」有待回复的澄清，请回复后再删除，或取消该协作任务", task.Title)
	}
	integration := latestIntegrationReview(task.Posts)
	for _, sub := range findReviewSubmits(task.Posts, task.Workers, true) {
		if !integration.resolves(sub) {
			return protocol.Errorf(protocol.ErrConflict, "对话「%s」仍有待处理的验证提交 #%d，请处理后再删除，或取消该协作任务", task.Title, sub.Post.Seq)
		}
	}
	if integration.Verdict.Kind == protocol.PostVerifyFail {
		return protocol.Errorf(protocol.ErrConflict, "对话「%s」的集成验证仍需处理，请处理后再删除，或取消该协作任务", task.Title)
	}
	return nil
}

func (c *Coordinator) conversationRunnerName(workers []protocol.Worker) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, worker := range workers {
		if c.runners[worker.ID] != nil {
			return worker.Name
		}
	}
	return ""
}
