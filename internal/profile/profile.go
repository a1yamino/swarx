// Package profile manages Swarx's explicit-authorization member profiles
// (`profiles.yaml`), three-layer narrowing (global -> repo -> task allowlist),
// automatic `self` profile synthesis, PATH-only local CLI discovery (never
// executing unauthorized CLIs), and schema/capability validation.
package profile

import (
	"fmt"
	"maps"
	"os/exec"
	"slices"
	"sort"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

// LookPathFunc matches exec.LookPath and can be injected for deterministic tests.
// Candidate discovery must NEVER execute binaries; it only inspects PATH.
type LookPathFunc func(file string) (string, error)

// Profile defines a named background member preset in profiles.yaml.
// Unspecified Model and Thinking remain empty so the underlying official CLI
// uses its own configured defaults.
type Profile struct {
	ID       string `yaml:"id,omitempty" json:"id"`
	Agent    string `yaml:"agent" json:"agent"`
	Model    string `yaml:"model,omitempty" json:"model,omitempty"`
	Thinking string `yaml:"thinking,omitempty" json:"thinking,omitempty"`
	BestFor  string `yaml:"best_for,omitempty" json:"best_for,omitempty"`
	Fallback string `yaml:"fallback,omitempty" json:"fallback,omitempty"`
	Source   string `yaml:"-" json:"source,omitempty"`
}

// FileConfig is the on-disk representation of a profiles.yaml file.
type FileConfig struct {
	AllowProfiles []string           `yaml:"allow_profiles,omitempty" json:"allow_profiles,omitempty"`
	Profiles      map[string]Profile `yaml:"profiles,omitempty" json:"profiles,omitempty"`
}

// DriverCapability describes how an agent identifier maps to local CLI and ACP
// server binaries and whether it supports thinking-level configuration.
type DriverCapability struct {
	Agent            string
	CLIBinary        string
	ACPBinary        string
	ACPArgs          []string
	FallbackBinary   string
	FallbackArgs     []string
	DefaultCatalog   bool // explicitly authorized for discovery without a preset
	SupportsThinking bool
	ThinkingLevels   map[string]bool
}

var knownDrivers = map[string]DriverCapability{
	protocol.AgentAntigravity: {
		Agent:            protocol.AgentAntigravity,
		CLIBinary:        "agy",
		ACPBinary:        "agy",
		ACPArgs:          []string{"acp", "--stdio"},
		DefaultCatalog:   true,
		SupportsThinking: true,
		ThinkingLevels: map[string]bool{
			"minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
		},
	},
	protocol.AgentCodex: {
		Agent:            protocol.AgentCodex,
		CLIBinary:        "codex",
		ACPBinary:        "codex-acp",
		DefaultCatalog:   true,
		FallbackBinary:   "npx",
		FallbackArgs:     []string{"-y", "--package=@agentclientprotocol/codex-acp", "--", "codex-acp"},
		SupportsThinking: true,
		ThinkingLevels: map[string]bool{
			"minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
		},
	},
	protocol.AgentPi: {
		Agent:            protocol.AgentPi,
		CLIBinary:        "pi",
		ACPBinary:        "pi",
		ACPArgs:          []string{"--mode", "rpc"},
		DefaultCatalog:   false,
		SupportsThinking: true,
		ThinkingLevels: map[string]bool{
			"off": true, "minimal": true, "low": true, "medium": true, "high": true, "xhigh": true, "max": true,
		},
	},
	protocol.AgentClaude: {
		Agent:            protocol.AgentClaude,
		CLIBinary:        "claude",
		ACPBinary:        "claude-code-acp",
		SupportsThinking: false,
	},
}

var candidateOrder = []string{
	protocol.AgentAntigravity,
	protocol.AgentCodex,
	protocol.AgentPi,
	protocol.AgentClaude,
}

func normalizeAgent(agent string) string {
	a := strings.ToLower(strings.TrimSpace(agent))
	switch a {
	case "antigravity":
		return protocol.AgentAntigravity
	case "codex-acp":
		return protocol.AgentCodex
	case "pi-acp":
		return protocol.AgentPi
	case "claude-code", "claude-code-acp":
		return protocol.AgentClaude
	default:
		return a
	}
}

// ResolveOptions configures 3-layer profile loading and narrowing.
type ResolveOptions struct {
	// GlobalPath overrides ~/.config/swarx/profiles.yaml when non-empty.
	GlobalPath string
	// DisableGlobal skips loading the user's global profiles.yaml (useful in tests).
	DisableGlobal bool
	// RepoRoot is the repository root; loads <RepoRoot>/.swarx/profiles.yaml.
	RepoRoot string
	// RepoPath overrides <RepoRoot>/.swarx/profiles.yaml directly when non-empty.
	RepoPath string
	// LeadAgent is the foreground lead CLI agent (e.g. "agy" or "codex").
	// When set, a `self` profile with empty model/thinking is synthesized unless
	// explicitly overridden by config.
	LeadAgent string
	// TaskAllowlist optionally narrows authorized profiles for a single task.
	TaskAllowlist []string
	// LookPath overrides exec.LookPath for deterministic testing.
	LookPath LookPathFunc
}

// ResolvedSet holds the merged, narrowed profiles, lookup helpers, and local
// CLI discovery metadata.
type ResolvedSet struct {
	Profiles      []protocol.ProfileView
	ByID          map[string]Profile
	AllDefined    map[string]Profile
	Candidates    []protocol.DetectedCLI
	RepoAllowlist []string
	TaskAllowlist []string
	lookPath      LookPathFunc
}

// Resolve loads global and repo profiles.yaml, synthesizes the default `self`
// profile when LeadAgent is provided, applies 3-layer narrowing, and detects
// local CLI availability strictly via LookPath.
func Resolve(opts ResolveOptions) (*ResolvedSet, error) {
	lookPath := opts.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	defined := make(map[string]Profile)
	load := func(path, source string) (FileConfig, error) {
		cfg, err := LoadFile(path)
		if err != nil {
			return FileConfig{}, fmt.Errorf("load %s profiles %q: %w", source, path, err)
		}
		for id, p := range cfg.Profiles {
			p.ID, p.Agent, p.Source = id, normalizeAgent(p.Agent), source
			defined[id] = p
		}
		return cfg, nil
	}

	// 1) Load Layer 1: Global ~/.config/swarx/profiles.yaml
	if !opts.DisableGlobal {
		globalPath := opts.GlobalPath
		if globalPath == "" {
			var err error
			globalPath, err = DefaultGlobalPath()
			if err != nil {
				return nil, err
			}
		}
		if _, err := load(globalPath, "global"); err != nil {
			return nil, err
		}
	}

	// 2) Layer 2: Repo <repo>/.swarx/profiles.yaml (override + optional allow_profiles narrowing)
	var repoAllow []string
	repoPath := opts.RepoPath
	if repoPath == "" && strings.TrimSpace(opts.RepoRoot) != "" {
		repoPath = RepoConfigPath(opts.RepoRoot)
	}
	if repoPath != "" {
		rCfg, err := load(repoPath, "repo")
		if err != nil {
			return nil, err
		}
		repoAllow = normalizeIDList(rCfg.AllowProfiles)
	}

	// 3) Synthesize default `self` profile matching foreground lead CLI with
	// empty model/thinking so official CLI defaults are inherited automatically.
	// Plain shell sessions ("shell") are interactive terminals rather than
	// background drivers, and opt-in drivers (DefaultCatalog=false, e.g. pi or
	// claude) are only synthesized when an explicit user profile already
	// authorizes that agent.
	if lead := normalizeAgent(opts.LeadAgent); lead != "" && lead != "shell" && lead != "终端" && !strings.ContainsAny(lead, " \t") {
		if _, explicitSelf := defined["self"]; !explicitSelf {
			spec, known := knownDrivers[lead]
			if !known || spec.DefaultCatalog || hasAgent(defined, lead, true) {
				defined["self"] = Profile{
					ID:      "self",
					Agent:   lead,
					BestFor: fmt.Sprintf("Default profile matching foreground lead CLI (%s)", lead),
					Source:  "synthesized",
				}
			}
		}
	}

	taskAllow := normalizeIDList(opts.TaskAllowlist)
	effective := maps.Clone(defined)
	for _, allow := range [][]string{repoAllow, taskAllow} {
		if len(allow) > 0 {
			allowed := toSet(allow)
			maps.DeleteFunc(effective, func(id string, _ Profile) bool { return !allowed[id] })
		}
	}

	// A synthesized profile for an opt-in driver needs an explicit profile
	// that survived both allowlists.
	if p := effective["self"]; p.Source == "synthesized" {
		if spec, known := knownDrivers[p.Agent]; known && !spec.DefaultCatalog && !hasAgent(effective, p.Agent, true) {
			delete(effective, "self")
		}
	}

	resolved := &ResolvedSet{
		ByID:          effective,
		AllDefined:    defined,
		RepoAllowlist: repoAllow,
		TaskAllowlist: taskAllow,
		lookPath:      lookPath,
	}
	authorized := make(map[string]bool, len(knownDrivers))
	for agent := range knownDrivers {
		authorized[agent] = resolved.AgentAuthorized(agent)
	}
	resolved.Candidates = DetectCandidates(lookPath, authorized)
	resolved.Profiles = buildProfileViews(effective, lookPath)
	return resolved, nil
}

func hasAgent(profiles map[string]Profile, agent string, explicit bool) bool {
	for _, p := range profiles {
		if p.Agent == agent && (!explicit || p.Source != "synthesized") {
			return true
		}
	}
	return false
}

// AgentAuthorized reports whether the resolved profile set authorizes running
// the driver. Opt-in drivers require an explicit profile within the allowlists.
func (r *ResolvedSet) AgentAuthorized(agent string) bool {
	norm := normalizeAgent(agent)
	spec, known := knownDrivers[norm]
	if spec.DefaultCatalog && len(r.RepoAllowlist) == 0 && len(r.TaskAllowlist) == 0 {
		return true
	}
	return hasAgent(r.ByID, norm, known && !spec.DefaultCatalog)
}

// CatalogDriverAllowed enforces runtime driver authorization and both allowlists
// before discovery. A synthesized lead does not authorize a new executable.
func (r *ResolvedSet) CatalogDriverAllowed(agent string) bool {
	restricted := len(r.RepoAllowlist) > 0 || len(r.TaskAllowlist) > 0
	if !restricted && knownDrivers[agent].DefaultCatalog {
		return true
	}
	for _, p := range r.ByID {
		if p.Agent == agent && p.Source != "synthesized" && (!restricted || p.Model != "") {
			return true
		}
	}
	return false
}

// Get returns an authorized profile by ID, distinguishing between an unknown
// profile (ErrProfileNotFound) and a defined profile blocked by repo/task
// narrowing (ErrProfileNotAllowed).
func (r *ResolvedSet) Get(id string) (Profile, error) {
	id = strings.TrimSpace(id)
	if p, ok := r.ByID[id]; ok {
		return p, nil
	}
	if _, existed := r.AllDefined[id]; existed {
		return Profile{}, protocol.Errorf(protocol.ErrProfileNotAllowed, "profile %q is not allowed by repo or task allowlist", id)
	}
	return Profile{}, protocol.Errorf(protocol.ErrProfileNotFound, "profile %q is not configured", id)
}

// DetectCandidates scans PATH via lookPath ONLY (never executing any binary)
// for known official CLIs and their ACP drivers.
func DetectCandidates(lookPath LookPathFunc, authorizedAgents map[string]bool) []protocol.DetectedCLI {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	out := make([]protocol.DetectedCLI, 0, len(candidateOrder))
	for _, agent := range candidateOrder {
		spec := knownDrivers[agent]
		cliPath, cliErr := lookPath(spec.CLIBinary)
		acpAvailable, acpPath, viaFallback, _ := probeDriver(spec, lookPath)

		out = append(out, protocol.DetectedCLI{
			Agent:        agent,
			Binary:       spec.CLIBinary,
			Path:         cliPath,
			Installed:    cliErr == nil && cliPath != "",
			ACPBinary:    spec.ACPBinary,
			ACPPath:      acpPath,
			ACPAvailable: acpAvailable,
			ViaFallback:  viaFallback,
			Authorized:   authorizedAgents[agent],
		})
	}
	return out
}

// Validate checks schema integrity, fallback references/cycles, driver
// availability (PATH-first + codex-acp npx fallback), and thinking-level
// compatibility warnings.
func (r *ResolvedSet) Validate() protocol.ValidateProfilesResponse {
	lookPath := r.lookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}

	var issues []protocol.ProfileIssue
	report := func(id, severity, code, message string) {
		issues = append(issues, protocol.ProfileIssue{ProfileID: id, Severity: severity, Code: code, Message: message})
	}
	for _, id := range r.RepoAllowlist {
		if _, ok := r.AllDefined[id]; !ok {
			report(id, "warning", "allowlist_unknown_profile", fmt.Sprintf("repo allow_profiles references undefined profile %q", id))
		}
	}
	for _, id := range r.TaskAllowlist {
		if _, ok := r.AllDefined[id]; !ok {
			report(id, "warning", "task_allowlist_unknown_profile", fmt.Sprintf("task allowlist references undefined profile %q", id))
		}
	}

	for _, id := range sortedProfileIDs(r.ByID) {
		p := r.ByID[id]
		if strings.TrimSpace(p.Agent) == "" {
			report(id, "error", "missing_agent", fmt.Sprintf("profile %q must specify a non-empty agent", id))
			continue
		}

		if p.Fallback != "" {
			_, allowed := r.ByID[p.Fallback]
			switch {
			case p.Fallback == id:
				report(id, "error", "fallback_self_loop", fmt.Sprintf("profile %q cannot reference itself as fallback", id))
			case !allowed:
				report(id, "error", "invalid_fallback", fmt.Sprintf("profile %q fallback %q is not an authorized profile", id, p.Fallback))
			case hasFallbackCycle(r.ByID, id):
				report(id, "error", "fallback_cycle", fmt.Sprintf("profile %q fallback chain contains a cycle", id))
			}
		}

		spec, known := knownDrivers[p.Agent]
		thinking := strings.ToLower(strings.TrimSpace(p.Thinking))
		if !known {
			if _, err := lookPath(p.Agent); err != nil {
				report(id, "error", "driver_unavailable", fmt.Sprintf("profile %q references unknown agent %q not found in PATH", id, p.Agent))
			}
			if thinking != "" {
				report(id, "warning", "thinking_unsupported", fmt.Sprintf("profile %q sets thinking=%q, but driver %q does not declare thinking support", id, p.Thinking, p.Agent))
			}
			continue
		}

		avail, _, viaFallback, _ := probeDriver(spec, lookPath)
		if !avail {
			msg := fmt.Sprintf("driver %q (%s) not found in PATH", p.Agent, spec.ACPBinary)
			if spec.FallbackBinary != "" {
				msg = fmt.Sprintf("driver %q (%s) and fallback (%s) not found in PATH", p.Agent, spec.ACPBinary, spec.FallbackBinary)
			}
			report(id, "error", "driver_unavailable", msg)
		} else if viaFallback {
			report(id, "warning", "driver_npx_fallback", fmt.Sprintf("%s not found in PATH; will fall back to `%s %s` (slower cold start)", spec.ACPBinary, spec.FallbackBinary, strings.Join(spec.FallbackArgs, " ")))
		}

		if thinking != "" {
			if !spec.SupportsThinking {
				report(id, "warning", "thinking_unsupported", fmt.Sprintf("profile %q sets thinking=%q, which is not supported by driver %q and will be ignored", id, p.Thinking, p.Agent))
			} else if len(spec.ThinkingLevels) > 0 && !spec.ThinkingLevels[thinking] {
				report(id, "warning", "thinking_unknown_level", fmt.Sprintf("profile %q sets unrecognized thinking level %q for driver %q", id, p.Thinking, p.Agent))
			}
		}
	}

	return protocol.ValidateProfilesResponse{
		Valid:    !slices.ContainsFunc(issues, func(issue protocol.ProfileIssue) bool { return issue.Severity == "error" }),
		Profiles: buildProfileViews(r.ByID, lookPath),
		Issues:   issues,
	}
}

// ResolveACPCommand returns the binary and arguments needed to launch the ACP
// server for an agent using PATH-first detection and codex-acp npx fallback.
func ResolveACPCommand(agent string, lookPath LookPathFunc) (bin string, args []string, viaFallback bool, err error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	norm := normalizeAgent(agent)
	spec, ok := knownDrivers[norm]
	if !ok {
		p, lpErr := lookPath(norm)
		if lpErr != nil {
			return "", nil, false, protocol.Errorf(protocol.ErrDriverUnavailable, "agent binary %q not found in PATH", agent)
		}
		return p, nil, false, nil
	}

	avail, foundPath, fb, _ := probeDriver(spec, lookPath)
	if !avail {
		if spec.FallbackBinary != "" {
			return "", nil, false, protocol.Errorf(protocol.ErrDriverUnavailable, "neither %q nor fallback %q found in PATH", spec.ACPBinary, spec.FallbackBinary)
		}
		return "", nil, false, protocol.Errorf(protocol.ErrDriverUnavailable, "%q not found in PATH", spec.ACPBinary)
	}
	if fb {
		return foundPath, append([]string(nil), spec.FallbackArgs...), true, nil
	}
	return foundPath, append([]string(nil), spec.ACPArgs...), false, nil
}

func probeDriver(spec DriverCapability, lookPath LookPathFunc) (available bool, path string, viaFallback bool, hint string) {
	if p, err := lookPath(spec.ACPBinary); err == nil && p != "" {
		cmdHint := p
		if len(spec.ACPArgs) > 0 {
			cmdHint += " " + strings.Join(spec.ACPArgs, " ")
		}
		return true, p, false, cmdHint
	}
	if spec.FallbackBinary != "" {
		if p, err := lookPath(spec.FallbackBinary); err == nil && p != "" {
			cmdHint := p
			if len(spec.FallbackArgs) > 0 {
				cmdHint += " " + strings.Join(spec.FallbackArgs, " ")
			}
			return true, p, true, cmdHint
		}
	}
	return false, "", false, ""
}

func buildProfileViews(profiles map[string]Profile, lookPath LookPathFunc) []protocol.ProfileView {
	ids := sortedProfileIDs(profiles)
	views := make([]protocol.ProfileView, 0, len(ids))
	for _, id := range ids {
		p := profiles[id]
		view := protocol.ProfileView{
			ID:       p.ID,
			Agent:    p.Agent,
			Model:    p.Model,
			Thinking: p.Thinking,
			BestFor:  p.BestFor,
			Fallback: p.Fallback,
			Source:   p.Source,
		}
		if spec, ok := knownDrivers[p.Agent]; ok {
			avail, _, viaFB, hint := probeDriver(spec, lookPath)
			view.Available = avail
			view.CommandHint = hint
			if viaFB {
				view.Warnings = append(view.Warnings, fmt.Sprintf("using %s fallback for %s", spec.FallbackBinary, spec.ACPBinary))
			}
			if thinking := strings.ToLower(strings.TrimSpace(p.Thinking)); thinking != "" {
				if !spec.SupportsThinking {
					view.Warnings = append(view.Warnings, fmt.Sprintf("driver %q does not support thinking=%q", p.Agent, p.Thinking))
				} else if len(spec.ThinkingLevels) > 0 && !spec.ThinkingLevels[thinking] {
					view.Warnings = append(view.Warnings, fmt.Sprintf("unrecognized thinking level %q", p.Thinking))
				}
			}
		} else if p.Agent != "" {
			if found, err := lookPath(p.Agent); err == nil && found != "" {
				view.Available = true
				view.CommandHint = found
			}
			if strings.TrimSpace(p.Thinking) != "" {
				view.Warnings = append(view.Warnings, fmt.Sprintf("driver %q does not declare thinking support", p.Agent))
			}
		}
		views = append(views, view)
	}
	return views
}

func hasFallbackCycle(profiles map[string]Profile, start string) bool {
	seen := map[string]bool{start: true}
	cur := profiles[start].Fallback
	for cur != "" {
		if seen[cur] {
			return true
		}
		seen[cur] = true
		next, ok := profiles[cur]
		if !ok {
			return false
		}
		cur = next.Fallback
	}
	return false
}

func sortedProfileIDs(m map[string]Profile) []string {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if ids[i] == "self" {
			return true
		}
		if ids[j] == "self" {
			return false
		}
		return ids[i] < ids[j]
	})
	return ids
}

func normalizeIDList(items []string) []string {
	seen := make(map[string]bool, len(items))
	var out []string
	for _, it := range items {
		it = strings.TrimSpace(it)
		if it == "" || seen[it] {
			continue
		}
		seen[it] = true
		out = append(out, it)
	}
	return out
}

func toSet(items []string) map[string]bool {
	s := make(map[string]bool, len(items))
	for _, it := range items {
		s[it] = true
	}
	return s
}
