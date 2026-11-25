package swarm

import (
	"context"

	"github.com/a1yamino/swarx/internal/protocol"
)

func (c *Coordinator) RecordManagedBinding(ctx context.Context, binding protocol.SessionBinding) (bool, error) {
	stored, err := c.store.RecordManagedBinding(ctx, binding)
	if err != nil || !stored {
		return stored, err
	}
	task, err := c.store.GetTask(ctx, binding.TaskID)
	if err == nil {
		c.events.PublishStream(protocol.StreamTaskUpdated, task.ID, task)
	}
	return true, err
}
