package swarm

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/a1yamino/swarx/internal/profile"
	"github.com/a1yamino/swarx/internal/protocol"
)

type catalogProber interface {
	ProbeCatalog(context.Context, string, string) (protocol.ModelCatalog, error)
}

type catalogKey struct{ cwd, agent string }
type catalogFlight struct {
	done  chan struct{}
	entry protocol.ModelCatalog
	err   error
}
type catalogCache struct {
	mu      sync.Mutex
	entries map[catalogKey]protocol.ModelCatalog
	flights map[catalogKey]*catalogFlight
}

func catalogRestricted(set *profile.ResolvedSet) bool {
	return len(set.RepoAllowlist) > 0 || len(set.TaskAllowlist) > 0
}

func (c *Coordinator) saveCatalog(ctx context.Context, cwd string, entry protocol.ModelCatalog) error {
	c.catalog.mu.Lock()
	defer c.catalog.mu.Unlock()
	key := catalogKey{cwd, entry.Agent}
	if c.catalog.entries[key].ObservedAt.After(entry.ObservedAt) {
		return nil
	}
	if err := c.store.SaveModelCatalog(ctx, cwd, entry); err != nil {
		return err
	}
	c.catalog.entries[key] = entry
	return nil
}

func (c *Coordinator) catalogEntry(ctx context.Context, cwd string, candidate protocol.DetectedCLI, refresh bool) (protocol.ModelCatalog, error) {
	key := catalogKey{filepath.Clean(cwd), candidate.Agent}
	if !candidate.ACPAvailable || candidate.ViaFallback {
		return protocol.ModelCatalog{Agent: key.agent, Error: fmt.Sprintf("install %s locally to discover models", candidate.ACPBinary)}, nil
	}
	rt, ok := c.runtime.(catalogProber)
	if !ok {
		return protocol.ModelCatalog{Agent: key.agent, Error: "runtime does not support ACP model discovery"}, nil
	}
	c.catalog.mu.Lock()
	if flight := c.catalog.flights[key]; flight != nil {
		c.catalog.mu.Unlock()
		select {
		case <-flight.done:
			return flight.entry, flight.err
		case <-ctx.Done():
			return protocol.ModelCatalog{}, ctx.Err()
		}
	}
	cached, found := c.catalog.entries[key]
	if !refresh && !found {
		var err error
		cached, found, err = c.store.ModelCatalog(ctx, key.cwd, key.agent)
		if err != nil {
			c.catalog.mu.Unlock()
			return protocol.ModelCatalog{}, err
		}
		if found {
			c.catalog.entries[key] = cached
		}
	}
	ttl := 30 * time.Minute
	if cached.Error != "" {
		ttl = 30 * time.Second
	}
	if !refresh && found && time.Since(cached.ObservedAt) < ttl {
		c.catalog.mu.Unlock()
		return cached, nil
	}
	flight := &catalogFlight{done: make(chan struct{})}
	c.catalog.flights[key] = flight
	c.catalog.mu.Unlock()

	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	entry, err := rt.ProbeCatalog(probeCtx, key.cwd, key.agent)
	cancel()
	if err != nil {
		// Never publish driver stderr, JSON-RPC data, or account configuration.
		msg := "driver could not report models; check the CLI login and retry with --refresh"
		if protocol.IsCode(err, protocol.ErrUnauthorized) {
			msg = "driver authentication required; log in and retry with --refresh"
		}
		entry = protocol.ModelCatalog{Agent: key.agent, Error: msg, ObservedAt: time.Now().UTC()}
	}
	if ctx.Err() != nil {
		err = ctx.Err()
	} else {
		err = c.saveCatalog(ctx, key.cwd, entry)
	}
	c.catalog.mu.Lock()
	if saved, ok := c.catalog.entries[key]; ok && err == nil {
		entry = saved
	}
	flight.entry, flight.err = entry, err
	delete(c.catalog.flights, key)
	close(flight.done)
	c.catalog.mu.Unlock()
	return entry, err
}

func findChoice(options []protocol.CatalogChoice, id string) (protocol.CatalogChoice, bool) {
	for _, opt := range options {
		if opt.ID == id {
			return opt, true
		}
	}
	return protocol.CatalogChoice{}, false
}

func matchesCatalogPreset(p protocol.ProfileView, agent, model, thinking string) bool {
	return p.Agent == agent && p.Model == model && p.Thinking == thinking
}

func (c *Coordinator) listCatalogs(ctx context.Context, cwd string, set *profile.ResolvedSet, refresh bool) ([]protocol.ModelCatalog, error) {
	if cwd == "" {
		return nil, nil
	}
	var candidates []protocol.DetectedCLI
	for _, candidate := range set.Candidates {
		if !set.CatalogDriverAllowed(candidate.Agent) {
			continue
		}
		candidates = append(candidates, candidate)
	}
	entries := make([]protocol.ModelCatalog, len(candidates))
	errs := make([]error, len(candidates))
	var wg sync.WaitGroup
	for i, candidate := range candidates {
		wg.Go(func() { entries[i], errs[i] = c.catalogEntry(ctx, cwd, candidate, refresh) })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	if !catalogRestricted(set) {
		return entries, nil
	}
	var scoped []protocol.ModelCatalog
	for _, entry := range entries {
		for _, p := range set.Profiles {
			if p.Agent != entry.Agent || p.Model == "" {
				continue
			}
			selected := protocol.ModelCatalog{Agent: p.Agent, ProfileID: p.ID, ObservedAt: entry.ObservedAt, Error: entry.Error}
			if model, ok := findChoice(entry.Models, p.Model); ok {
				selected.Models = []protocol.CatalogChoice{model}
				if entry.DefaultModel == p.Model {
					selected.DefaultModel = p.Model
				}
				if p.Thinking != "" {
					if len(model.ThinkingLevels) > 0 {
						if slices.Contains(model.ThinkingLevels, p.Thinking) {
							selected.Thinking = []protocol.CatalogChoice{{ID: p.Thinking, Name: p.Thinking}}
							if entry.DefaultModel == p.Model && entry.DefaultThinking == p.Thinking {
								selected.DefaultThinking = p.Thinking
							}
						}
					} else if effort, ok := findChoice(entry.Thinking, p.Thinking); ok {
						selected.Thinking = []protocol.CatalogChoice{effort}
						if entry.DefaultThinking == p.Thinking {
							selected.DefaultThinking = p.Thinking
						}
					}
				}
			}
			scoped = append(scoped, selected)
		}
	}
	return scoped, nil
}

func getAuthorizedProfile(set *profile.ResolvedSet, id string) (profile.Profile, error) {
	prof, err := set.Get(id)
	if err != nil {
		return profile.Profile{}, err
	}
	if prof.Source == "synthesized" && !set.AgentAuthorized(prof.Agent) {
		return profile.Profile{}, protocol.Errorf(protocol.ErrProfileNotAllowed, "driver %q requires explicit profile authorization in profiles.yaml", prof.Agent)
	}
	return prof, nil
}

func (c *Coordinator) resolveSelection(ctx context.Context, cwd string, set *profile.ResolvedSet, req protocol.SpawnWorkerRequest) (profile.Profile, error) {
	agent, model, thinking := strings.TrimSpace(req.Agent), strings.TrimSpace(req.Model), strings.TrimSpace(req.Thinking)
	if agent == "" && model == "" && thinking == "" {
		return getAuthorizedProfile(set, req.ProfileID)
	}
	if req.ProfileID != "" || req.ForegroundModel != "" || agent == "" || model == "" {
		return profile.Profile{}, protocol.NewError(protocol.ErrInvalidArgument, "choose profile_id or provide agent and model with optional thinking")
	}
	if !set.CatalogDriverAllowed(agent) {
		return profile.Profile{}, protocol.Errorf(protocol.ErrProfileNotAllowed, "driver %q is not authorized for model discovery", agent)
	}
	prof := profile.Profile{Agent: agent, Model: model, Thinking: thinking, Source: "catalog"}
	if catalogRestricted(set) {
		i := slices.IndexFunc(set.Profiles, func(p protocol.ProfileView) bool { return matchesCatalogPreset(p, agent, model, thinking) })
		if i < 0 {
			return profile.Profile{}, protocol.NewError(protocol.ErrProfileNotAllowed, "the requested model and thinking do not match an allowed preset; use profiles list --task")
		}
		prof = set.ByID[set.Profiles[i].ID]
		prof.Source = "catalog"
	}
	for _, candidate := range set.Candidates {
		if candidate.Agent != agent {
			continue
		}
		entry, err := c.catalogEntry(ctx, cwd, candidate, false)
		if err != nil {
			return profile.Profile{}, err
		}
		if entry.Error != "" {
			return profile.Profile{}, protocol.NewError(protocol.ErrDriverUnavailable, entry.Error)
		}
		chosenModel, ok := findChoice(entry.Models, model)
		if !ok {
			return profile.Profile{}, protocol.Errorf(protocol.ErrInvalidArgument, "unknown model %q for %s; refresh the catalog with profiles list --refresh", model, agent)
		}
		if thinking != "" {
			if len(chosenModel.ThinkingLevels) > 0 {
				if !slices.Contains(chosenModel.ThinkingLevels, thinking) {
					return profile.Profile{}, protocol.Errorf(protocol.ErrInvalidArgument, "unknown thinking level %q for %s", thinking, model)
				}
			} else if model == entry.DefaultModel {
				// Thought options describe the current model when per-model levels are absent.
				if _, ok := findChoice(entry.Thinking, thinking); !ok {
					return profile.Profile{}, protocol.Errorf(protocol.ErrInvalidArgument, "unknown thinking level %q for %s", thinking, model)
				}
			}
		}
		return prof, nil
	}
	return profile.Profile{}, protocol.Errorf(protocol.ErrDriverUnavailable, "driver %q unavailable", agent)
}

func (c *Coordinator) storedSelection(ctx context.Context, cwd string, set *profile.ResolvedSet, w protocol.Worker) (profile.Profile, error) {
	if w.ProfileID != "" || w.Model == "" {
		return getAuthorizedProfile(set, w.ProfileID)
	}
	return c.resolveSelection(ctx, cwd, set, protocol.SpawnWorkerRequest{Agent: w.Driver, Model: w.Model, Thinking: w.Thinking})
}

// Start speculative discovery only once a workspace and its task restrictions are known.
func (c *Coordinator) warmCatalogs(taskID string) {
	if _, ok := c.runtime.(catalogProber); !ok {
		return
	}
	c.mu.Lock()
	if !c.closed {
		c.wg.Go(func() {
			_, _ = c.ListProfiles(c.baseCtx, protocol.ListProfilesRequest{TaskID: taskID, IncludeModels: true})
		})
	}
	c.mu.Unlock()
}
