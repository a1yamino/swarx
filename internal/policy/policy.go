// Package policy implements Swarx's deterministic permission rule engine:
// 2-layer YAML loading (`~/.config/swarx/policy.yaml` ->
// `<repo>/.swarx/policy.yaml`), Option A default baseline, symlink-escape
// protection via EvalSymlinks (including non-existent leaf paths and dangling
// symlinks), and integration with task approval modes (`manual`,
// `lead_delegated`, `always_allow`) where hard `deny` rules are never bypassed.
package policy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/a1yamino/swarx/internal/protocol"
)

// ActionKind classifies the normalized operation extracted by the ACP driver
// from trusted tool call parameters (never from agent prose).
type ActionKind string

const (
	ActionFileRead  ActionKind = "file_read"
	ActionFileWrite ActionKind = "file_write"
	ActionCommand   ActionKind = "command"
	ActionMCPTool   ActionKind = "mcp_tool"
	ActionUnknown   ActionKind = "unknown"
)

// Request carries the trusted, normalized parameters of an ACP permission
// callback to evaluate.
type Request struct {
	ToolName      string
	Action        ActionKind
	Command       string
	Path          string
	Paths         []string
	Cwd           string
	WorkspaceRoot string
	WorktreePath  string
	RawParams     map[string]any
	// DefaultUserApprovalReason applies only when no repo or global rule
	// matches and the baseline does not hard-deny the request.
	DefaultUserApprovalReason string
}

// Evaluation is the deterministic output of the policy engine.
type Evaluation struct {
	Verdict      protocol.Verdict
	Decision     protocol.Decision
	DecidedBy    protocol.DecidedBy
	MatchedRule  string
	RuleSource   string
	Reason       string
	NonDelegable bool
	ResolvedPath string
}

// Rule defines a single policy entry in policy.yaml.
type Rule struct {
	ID             string           `yaml:"id" json:"id"`
	Action         ActionKind       `yaml:"action,omitempty" json:"action,omitempty"`
	Tool           string           `yaml:"tool,omitempty" json:"tool,omitempty"`
	CommandPrefix  string           `yaml:"command_prefix,omitempty" json:"command_prefix,omitempty"`
	CommandPattern string           `yaml:"command_pattern,omitempty" json:"command_pattern,omitempty"`
	PathPrefix     string           `yaml:"path_prefix,omitempty" json:"path_prefix,omitempty"`
	PathGlob       string           `yaml:"path_glob,omitempty" json:"path_glob,omitempty"`
	Verdict        protocol.Verdict `yaml:"verdict" json:"verdict"`
	NonDelegable   bool             `yaml:"non_delegable,omitempty" json:"non_delegable,omitempty"`
	Reason         string           `yaml:"reason,omitempty" json:"reason,omitempty"`

	source string
	cmdRe  *regexp.Regexp
}

// PolicyDefaults describes the effective configuration defaults resolved across
// repo policy -> global policy -> baseline (`manual`, `false`).
type PolicyDefaults struct {
	ApprovalMode         protocol.ApprovalMode `json:"approval_mode"`
	ApprovalModeSource   string                `json:"approval_mode_source"`
	AllowLeadMerge       bool                  `json:"allow_lead_merge"`
	AllowLeadMergeSource string                `json:"allow_lead_merge_source"`
}

func defaultPolicyDefaults() PolicyDefaults {
	return PolicyDefaults{
		ApprovalMode:         protocol.ApprovalManual,
		ApprovalModeSource:   "baseline",
		AllowLeadMerge:       false,
		AllowLeadMergeSource: "baseline",
	}
}

// PolicyFile is the on-disk schema for policy.yaml.
type PolicyFile struct {
	DefaultApprovalMode   *protocol.ApprovalMode `yaml:"default_approval_mode,omitempty" json:"default_approval_mode,omitempty"`
	DefaultAllowLeadMerge *bool                  `yaml:"default_allow_lead_merge,omitempty" json:"default_allow_lead_merge,omitempty"`
	HistoryExcludePaths   []string               `yaml:"history_exclude_paths,omitempty" json:"history_exclude_paths,omitempty"`
	Rules                 []Rule                 `yaml:"rules,omitempty" json:"rules,omitempty"`
}

// LoadOptions configures 2-layer policy loading.
type LoadOptions struct {
	GlobalPath    string
	DisableGlobal bool
	RepoRoot      string
	RepoPath      string
	HomeDir       string // injectable for deterministic tests
}

// Engine evaluates permission requests deterministically against repo rules,
// global rules, and the Option A default baseline.
type Engine struct {
	repoRules           []Rule
	globalRules         []Rule
	homeDir             string
	defaults            PolicyDefaults
	historyExcludePaths []string
}

// DefaultGlobalPath returns `~/.config/swarx/policy.yaml` (honoring
// SWARX_CONFIG_DIR if set).
func DefaultGlobalPath() (string, error) {
	if dir := strings.TrimSpace(os.Getenv("SWARX_CONFIG_DIR")); dir != "" {
		return filepath.Join(dir, "policy.yaml"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".config", "swarx", "policy.yaml"), nil
}

// RepoConfigPath returns `<repoRoot>/.swarx/policy.yaml`.
func RepoConfigPath(repoRoot string) string {
	return filepath.Join(filepath.Clean(repoRoot), ".swarx", "policy.yaml")
}

// Load loads global and repo policy.yaml layers and constructs an Engine.
// Missing policy files are treated as empty rule sets (falling through to the
// Option A baseline).
func Load(opts LoadOptions) (*Engine, error) {
	homeDir := opts.HomeDir
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	defaults := defaultPolicyDefaults()
	var historyExcludes []string

	var globalRules []Rule
	if !opts.DisableGlobal {
		gp := opts.GlobalPath
		if gp == "" {
			var err error
			gp, err = DefaultGlobalPath()
			if err != nil {
				return nil, err
			}
		}
		pf, err := LoadFile(gp, "global")
		if err != nil {
			return nil, fmt.Errorf("load global policy %q: %w", gp, err)
		}
		globalRules = pf.Rules
		historyExcludes = append(historyExcludes, pf.HistoryExcludePaths...)
		if pf.DefaultApprovalMode != nil {
			defaults.ApprovalMode = *pf.DefaultApprovalMode
			defaults.ApprovalModeSource = "global"
		}
		if pf.DefaultAllowLeadMerge != nil {
			defaults.AllowLeadMerge = *pf.DefaultAllowLeadMerge
			defaults.AllowLeadMergeSource = "global"
		}
	}

	var repoRules []Rule
	rp := opts.RepoPath
	if rp == "" && strings.TrimSpace(opts.RepoRoot) != "" {
		rp = RepoConfigPath(opts.RepoRoot)
	}
	if rp != "" {
		pf, err := LoadFile(rp, "repo")
		if err != nil {
			return nil, fmt.Errorf("load repo policy %q: %w", rp, err)
		}
		repoRules = pf.Rules
		historyExcludes = append(historyExcludes, pf.HistoryExcludePaths...)
		if pf.DefaultApprovalMode != nil {
			defaults.ApprovalMode = *pf.DefaultApprovalMode
			defaults.ApprovalModeSource = "repo"
		}
		if pf.DefaultAllowLeadMerge != nil {
			defaults.AllowLeadMerge = *pf.DefaultAllowLeadMerge
			defaults.AllowLeadMergeSource = "repo"
		}
	}

	return &Engine{
		repoRules:           repoRules,
		globalRules:         globalRules,
		homeDir:             homeDir,
		defaults:            defaults,
		historyExcludePaths: historyExcludes,
	}, nil
}

// NewDefault returns an Engine using only the Option A default baseline.
func NewDefault(homeDir string) *Engine {
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	return &Engine{homeDir: homeDir, defaults: defaultPolicyDefaults()}
}

// EffectiveDefaults returns the resolved task approval and merge defaults along
// with their provenance ("repo", "global", or "baseline").
func (e *Engine) EffectiveDefaults() PolicyDefaults {
	if e == nil || !e.defaults.ApprovalMode.Valid() {
		return defaultPolicyDefaults()
	}
	return e.defaults
}

// HistoryExcludePaths returns configured path exclusions for local native
// history indexing.
func (e *Engine) HistoryExcludePaths() []string {
	if e == nil || len(e.historyExcludePaths) == 0 {
		return nil
	}
	out := make([]string, 0, len(e.historyExcludePaths))
	for _, p := range e.historyExcludePaths {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

// LoadFile parses and compiles a single policy.yaml file. Missing files return
// an empty PolicyFile without error.
func LoadFile(path string, source string) (PolicyFile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return PolicyFile{}, nil
		}
		return PolicyFile{}, err
	}
	if strings.TrimSpace(string(data)) == "" {
		return PolicyFile{}, nil
	}
	var pf PolicyFile
	if err := yaml.Unmarshal(data, &pf); err != nil {
		return PolicyFile{}, fmt.Errorf("parse %s: %w", path, err)
	}
	if pf.DefaultApprovalMode != nil && !pf.DefaultApprovalMode.Valid() {
		return PolicyFile{}, protocol.Errorf(protocol.ErrInvalidArgument, "policy %s has invalid default_approval_mode %q", path, *pf.DefaultApprovalMode)
	}
	for i := range pf.Rules {
		r := &pf.Rules[i]
		r.source = source
		if r.ID == "" {
			r.ID = fmt.Sprintf("%s:rule-%d", source, i+1)
		}
		if !r.Verdict.Valid() {
			return PolicyFile{}, protocol.Errorf(protocol.ErrInvalidArgument, "policy rule %q has invalid verdict %q", r.ID, r.Verdict)
		}
		if strings.HasPrefix(r.CommandPattern, "re:") {
			re, err := regexp.Compile(strings.TrimPrefix(r.CommandPattern, "re:"))
			if err != nil {
				return PolicyFile{}, fmt.Errorf("compile regex in rule %q: %w", r.ID, err)
			}
			r.cmdRe = re
		}
	}
	return pf, nil
}

// Evaluate returns the pure deterministic verdict (`allow`, `deny`, or `ask`)
// for req using rule precedence: repo policy -> global policy -> Option A
// default baseline.
func (e *Engine) Evaluate(req Request) Evaluation {
	baseDir := req.Cwd
	if baseDir == "" {
		if req.WorktreePath != "" {
			baseDir = req.WorktreePath
		} else {
			baseDir = req.WorkspaceRoot
		}
	}

	allowedRoots := e.resolveAllowedRoots(req.WorkspaceRoot, req.WorktreePath)

	// Invariant: background workers may never invoke foreground swarm_* tools,
	// even when repo or global policy.yaml defines broad MCP allow rules.
	if req.Action == ActionMCPTool {
		if ev, forbidden := checkForbiddenWorkerMCPTool(req.ToolName); forbidden {
			return ev
		}
	}

	// 1) Repo rules (highest priority).
	if ev, ok := e.matchRules(e.repoRules, req, baseDir); ok {
		return ev
	}
	// 2) Global rules.
	if ev, ok := e.matchRules(e.globalRules, req, baseDir); ok {
		return ev
	}
	// 3) Option A default baseline.
	baseline := e.evaluateBaseline(req, baseDir, allowedRoots)
	if req.DefaultUserApprovalReason == "" || baseline.Verdict == protocol.VerdictDeny {
		return baseline
	}
	return Evaluation{
		Verdict:      protocol.VerdictAsk,
		MatchedRule:  "runtime:user-approval-required",
		Reason:       req.DefaultUserApprovalReason,
		NonDelegable: true,
	}
}

// EvaluateWithMode combines the deterministic policy verdict with the task's
// current ApprovalMode (`manual`, `lead_delegated`, `always_allow`).
//
// Invariant: Hard `deny` verdicts are NEVER bypassed by `always_allow` or
// `lead_delegated`.
func (e *Engine) EvaluateWithMode(req Request, mode protocol.ApprovalMode) Evaluation {
	ev := e.Evaluate(req)
	if !mode.Valid() {
		mode = protocol.ApprovalManual
	}

	switch ev.Verdict {
	case protocol.VerdictAllow:
		ev.Decision = protocol.DecisionAllow
		ev.DecidedBy = protocol.DecidedByPolicyAuto
	case protocol.VerdictDeny:
		// Hard deny is NEVER bypassed, even in always_allow mode!
		ev.Decision = protocol.DecisionDeny
		ev.DecidedBy = protocol.DecidedByPolicyAuto
		ev.NonDelegable = true
	case protocol.VerdictAsk:
		if mode == protocol.ApprovalAlwaysAllow && !ev.NonDelegable {
			ev.Decision = protocol.DecisionAllow
			ev.DecidedBy = protocol.DecidedByAlwaysAllow
		} else {
			ev.Decision = protocol.DecisionPending
			ev.DecidedBy = ""
		}
	default:
		ev.Decision = protocol.DecisionPending
	}
	return ev
}

// CanResolvePending validates whether actor ("user" or "lead") is authorized
// to resolve a pending permission request under the task's ApprovalMode and
// returns the audit DecidedBy attribution.
func CanResolvePending(actor string, mode protocol.ApprovalMode, nonDelegable bool) (protocol.DecidedBy, error) {
	switch strings.ToLower(strings.TrimSpace(actor)) {
	case "user":
		return protocol.DecidedByUser, nil
	case "lead":
		if nonDelegable {
			return "", protocol.NewError(protocol.ErrNonDelegablePermission, "this permission request is non-delegable and must be resolved by the user")
		}
		if !mode.LeadMayApprove() {
			return "", protocol.Errorf(protocol.ErrApprovalNotDelegated, "lead approval is not authorized in %q mode", mode)
		}
		return protocol.DecidedByLeadDelegated, nil
	default:
		return "", protocol.Errorf(protocol.ErrForbidden, "actor %q is not authorized to approve permission requests", actor)
	}
}

func (e *Engine) matchRules(rules []Rule, req Request, baseDir string) (Evaluation, bool) {
	for _, r := range rules {
		matched, resolvedPath := e.ruleMatches(r, req, baseDir)
		if !matched {
			continue
		}
		ruleName := r.ID
		if r.source != "" && !strings.HasPrefix(ruleName, r.source+":") {
			ruleName = r.source + ":" + ruleName
		}
		nonDelegable := r.NonDelegable || r.Verdict == protocol.VerdictDeny
		reason := r.Reason
		if reason == "" {
			reason = fmt.Sprintf("matched rule %s (%s)", ruleName, r.Verdict)
		}
		return Evaluation{
			Verdict:      r.Verdict,
			MatchedRule:  ruleName,
			RuleSource:   r.source,
			Reason:       reason,
			NonDelegable: nonDelegable,
			ResolvedPath: resolvedPath,
		}, true
	}
	return Evaluation{}, false
}

func (e *Engine) ruleMatches(r Rule, req Request, baseDir string) (bool, string) {
	if r.Action != "" && r.Action != "*" && r.Action != req.Action {
		return false, ""
	}
	if r.Tool != "" && !matchGlobOrExact(r.Tool, req.ToolName) {
		return false, ""
	}
	if r.CommandPrefix != "" {
		cmd := strings.TrimSpace(req.Command)
		if cmd == "" || (cmd != r.CommandPrefix && !strings.HasPrefix(cmd, r.CommandPrefix+" ") && !strings.HasPrefix(cmd, r.CommandPrefix+"\t")) {
			return false, ""
		}
		if r.Verdict == protocol.VerdictAllow && !isSingleCleanCommand(cmd) {
			return false, ""
		}
	}
	if r.CommandPattern != "" {
		cmd := strings.TrimSpace(req.Command)
		if cmd == "" {
			return false, ""
		}
		if r.cmdRe != nil {
			if !r.cmdRe.MatchString(cmd) {
				return false, ""
			}
		} else if !matchGlobOrExact(r.CommandPattern, cmd) {
			return false, ""
		}
		if r.Verdict == protocol.VerdictAllow && !isSingleCleanCommand(cmd) {
			return false, ""
		}
	}

	var matchedResolvedPath string
	if r.PathPrefix != "" || r.PathGlob != "" {
		paths := collectRequestPaths(req)
		if len(paths) == 0 {
			return false, ""
		}
		anyMatched := false
		for _, p := range paths {
			resolved, err := ResolvePath(p, baseDir, e.homeDir)
			if err != nil {
				continue
			}
			if r.PathPrefix != "" {
				prefixBase := req.WorkspaceRoot
				if prefixBase == "" {
					prefixBase = baseDir
				}
				resolvedPrefix, err := ResolvePath(r.PathPrefix, prefixBase, e.homeDir)
				if err != nil || !isWithinPath(resolved, resolvedPrefix) {
					continue
				}
			}
			if r.PathGlob != "" {
				if !matchGlobOrExact(r.PathGlob, resolved) && !matchGlobOrExact(r.PathGlob, p) {
					continue
				}
			}
			anyMatched = true
			matchedResolvedPath = resolved
			break
		}
		if !anyMatched {
			return false, ""
		}
	}

	return true, matchedResolvedPath
}

func (e *Engine) evaluateBaseline(req Request, baseDir string, allowedRoots []string) Evaluation {
	switch req.Action {
	case ActionFileRead, ActionFileWrite:
		return e.evaluateBaselineFile(req, baseDir, allowedRoots)
	case ActionCommand:
		return e.evaluateBaselineCommand(req.Command, baseDir, allowedRoots)
	case ActionMCPTool:
		return evaluateBaselineMCPTool(req.ToolName)
	default:
		// If a command or path was provided despite unknown ActionKind, still
		// inspect it defensively so credential dirs and destructive ops are caught.
		if strings.TrimSpace(req.Command) != "" {
			return e.evaluateBaselineCommand(req.Command, baseDir, allowedRoots)
		}
		if len(collectRequestPaths(req)) > 0 {
			return e.evaluateBaselineFile(req, baseDir, allowedRoots)
		}
		return Evaluation{
			Verdict:     protocol.VerdictAsk,
			MatchedRule: "baseline:unknown-action",
			Reason:      fmt.Sprintf("unknown tool action %q requires confirmation", req.ToolName),
		}
	}
}

func (e *Engine) evaluateBaselineFile(req Request, baseDir string, allowedRoots []string) Evaluation {
	paths := collectRequestPaths(req)
	if len(paths) == 0 {
		return Evaluation{
			Verdict:     protocol.VerdictAsk,
			MatchedRule: "baseline:missing-path",
			Reason:      "file operation without target path requires confirmation",
		}
	}

	combined := Evaluation{
		Verdict:     protocol.VerdictAllow,
		MatchedRule: "baseline:workspace-file-rw",
		Reason:      "file operation confined to workspace/worktree",
	}

	for _, p := range paths {
		resolved, err := ResolvePath(p, baseDir, e.homeDir)
		if err != nil {
			return Evaluation{
				Verdict:      protocol.VerdictDeny,
				MatchedRule:  "baseline:unresolvable-path",
				Reason:       fmt.Sprintf("cannot safely resolve path %q: %v", p, err),
				NonDelegable: true,
			}
		}

		if cred, label := isCredentialPath(resolved, e.homeDir); cred {
			return Evaluation{
				Verdict:      protocol.VerdictDeny,
				MatchedRule:  "baseline:credential-dir",
				Reason:       fmt.Sprintf("path %q resolves into sensitive credential directory %s", p, label),
				NonDelegable: true,
				ResolvedPath: resolved,
			}
		}

		if len(allowedRoots) == 0 || !isWithinAnyRoot(resolved, allowedRoots) {
			ev := Evaluation{
				Verdict:      protocol.VerdictAsk,
				MatchedRule:  "baseline:out-of-workspace-path",
				Reason:       fmt.Sprintf("path %q resolves to %q outside workspace/worktree", p, resolved),
				ResolvedPath: resolved,
			}
			combined = strictestEvaluation(combined, ev)
			continue
		}
		if combined.Verdict == protocol.VerdictAllow {
			combined.ResolvedPath = resolved
		}
	}

	return combined
}

var allowedWorkerMCPTools = map[string]bool{
	"worker_post":                 true,
	"worker_submit_verify":        true,
	"worker_report_verify":        true,
	"worker_integration_snapshot": true,
	"worker_ask_lead":             true,
	"worker_read_board":           true,
	"worker_diff":                 true,
}

func checkForbiddenWorkerMCPTool(toolName string) (Evaluation, bool) {
	name := strings.ToLower(strings.TrimSpace(toolName))
	if strings.HasPrefix(name, "swarm_") || strings.Contains(name, "_swarm_") || strings.Contains(name, ".swarm_") {
		return Evaluation{
			Verdict:      protocol.VerdictDeny,
			MatchedRule:  "baseline:forbidden-worker-tool",
			Reason:       fmt.Sprintf("background workers are not allowed to invoke %q", toolName),
			NonDelegable: true,
		}, true
	}
	return Evaluation{}, false
}

func evaluateBaselineMCPTool(toolName string) Evaluation {
	if ev, forbidden := checkForbiddenWorkerMCPTool(toolName); forbidden {
		return ev
	}
	name := strings.ToLower(strings.TrimSpace(toolName))
	for _, prefix := range []string{"mcp__swarx__", "mcp_swarx_", "mcp.swarx."} {
		if tool, ok := strings.CutPrefix(name, prefix); ok {
			name = tool
			break
		}
	}
	if allowedWorkerMCPTools[name] {
		return Evaluation{
			Verdict:     protocol.VerdictAllow,
			MatchedRule: "baseline:worker-mcp-tool",
			Reason:      fmt.Sprintf("worker coordination tool %q allowed", toolName),
		}
	}
	return Evaluation{
		Verdict:     protocol.VerdictAsk,
		MatchedRule: "baseline:unknown-mcp-tool",
		Reason:      fmt.Sprintf("MCP tool %q requires confirmation", toolName),
	}
}

func (e *Engine) resolveAllowedRoots(workspaceRoot, worktreePath string) []string {
	var roots []string
	for _, raw := range []string{workspaceRoot, worktreePath} {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			continue
		}
		if r, err := ResolvePath(raw, "/", e.homeDir); err == nil {
			roots = append(roots, r)
		} else {
			roots = append(roots, filepath.Clean(raw))
		}
	}
	return roots
}

func isWithinAnyRoot(resolved string, roots []string) bool {
	for _, r := range roots {
		if isWithinPath(resolved, r) {
			return true
		}
	}
	return false
}

func isStrictlyInsideAnyRoot(resolved string, roots []string) bool {
	for _, r := range roots {
		if isStrictlyInside(resolved, r) {
			return true
		}
	}
	return false
}

func collectRequestPaths(req Request) []string {
	var out []string
	if strings.TrimSpace(req.Path) != "" {
		out = append(out, req.Path)
	}
	for _, p := range req.Paths {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return out
}

func matchGlobOrExact(pattern, value string) bool {
	if pattern == value {
		return true
	}
	ok, err := filepath.Match(pattern, value)
	return err == nil && ok
}
