package daemon

import (
	"context"
	"time"

	"github.com/stillpluto/swarx/internal/acp"
	"github.com/stillpluto/swarx/internal/protocol"
)

// A probe opens a fresh ACP session without worker tools and never sends a prompt.
func (a *acpRuntimeAdapter) ProbeCatalog(ctx context.Context, cwd, agent string) (protocol.ModelCatalog, error) {
	driver, err := a.pool.Registry().Resolve(agent)
	if err != nil {
		return protocol.ModelCatalog{}, err
	}
	env, err := a.workerEnv(agent, "", nil)
	if err != nil {
		return protocol.ModelCatalog{}, err
	}
	sess, err := driver.Open(ctx, acp.SessionSpec{Cwd: cwd, Env: env})
	if err != nil {
		return protocol.ModelCatalog{}, err
	}
	entry := catalogFromOptions(agent, sess.ConfigOptions())
	if err := sess.Close(); err != nil {
		return protocol.ModelCatalog{}, err
	}
	return entry, nil
}

func catalogFromOptions(agent string, options []acp.ConfigOption) protocol.ModelCatalog {
	result := protocol.ModelCatalog{Agent: agent, ObservedAt: time.Now().UTC()}
	for _, opt := range options {
		var choices *[]protocol.CatalogChoice
		switch {
		case opt.Category == "model" || opt.ID == "model":
			choices = &result.Models
			result.DefaultModel = opt.CurrentValue
		case opt.Category == "thought_level" || opt.ID == "reasoning_effort" || opt.ID == "thought_level":
			choices = &result.Thinking
			result.DefaultThinking = opt.CurrentValue
		default:
			continue
		}
		for _, ch := range opt.Choices {
			*choices = append(*choices, protocol.CatalogChoice{
				ID:             ch.Value,
				Name:           ch.Name,
				ThinkingLevels: append([]string(nil), ch.ThinkingLevels...),
			})
		}
	}
	return result
}
