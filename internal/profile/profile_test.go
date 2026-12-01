package profile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
)

func fakeLookPath(bins map[string]string) LookPathFunc {
	return func(file string) (string, error) {
		if p, ok := bins[file]; ok {
			return p, nil
		}
		return "", errors.New("not found in fake PATH: " + file)
	}
}

func TestDefaultSelfSynthesisNeverAuthorizesOtherLocalCLIs(t *testing.T) {
	tmp := t.TempDir()
	globalPath := filepath.Join(tmp, "global", "profiles.yaml") // intentionally absent

	// Host has agy, codex, codex-acp, pi, claude installed in PATH.
	lp := fakeLookPath(map[string]string{
		"agy":       "/opt/homebrew/bin/agy",
		"codex":     "/opt/homebrew/bin/codex",
		"codex-acp": "/opt/homebrew/bin/codex-acp",
		"pi":        "/opt/homebrew/bin/pi",
		"claude":    "/opt/homebrew/bin/claude",
	})

	res, err := Resolve(ResolveOptions{
		GlobalPath: globalPath,
		LeadAgent:  protocol.AgentAntigravity,
		LookPath:   lp,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	// Default catalog drivers do not create persistent or named profiles.
	if len(res.Profiles) != 1 || res.Profiles[0].ID != "self" {
		t.Fatalf("expected only synthesized self profile, got %+v", res.Profiles)
	}
	self := res.Profiles[0]
	if self.Agent != protocol.AgentAntigravity || self.Model != "" || self.Thinking != "" || !self.Available {
		t.Fatalf("expected self inheriting defaults with agy available, got %+v", self)
	}

	// Verify candidates detected via LookPath, and unauthorized CLIs are flagged Authorized=false.
	found := map[string]protocol.DetectedCLI{}
	for _, c := range res.Candidates {
		found[c.Agent] = c
	}
	if !found["agy"].Installed || !found["agy"].Authorized {
		t.Fatalf("expected agy installed+authorized, got %+v", found["agy"])
	}
	if !found["codex"].Authorized || !res.CatalogDriverAllowed("codex") {
		t.Fatalf("expected default Codex catalog authorization")
	}
	for _, unauth := range []string{"pi", "claude"} {
		c := found[unauth]
		if !c.Installed {
			t.Fatalf("expected %s detected as installed candidate", unauth)
		}
		if c.Authorized {
			t.Fatalf("expected %s to NOT be silently authorized", unauth)
		}
	}
}

func TestThreeLayerMergeAndNarrowing(t *testing.T) {
	tmp := t.TempDir()
	globalPath := filepath.Join(tmp, "global", "profiles.yaml")
	repoRoot := filepath.Join(tmp, "repo")
	repoPath := RepoConfigPath(repoRoot)

	// Layer 1 (global): codex + pi_helper
	if err := SetProfile(globalPath, Profile{
		ID:      "codex",
		Agent:   "codex",
		BestFor: "Verification and code review",
	}); err != nil {
		t.Fatalf("SetProfile global codex: %v", err)
	}
	if err := SetProfile(globalPath, Profile{
		ID:      "pi-fast",
		Agent:   "pi",
		BestFor: "Quick scratch scripts",
	}); err != nil {
		t.Fatalf("SetProfile global pi-fast: %v", err)
	}

	// Layer 2 (repo): overrides codex with high thinking, adds repo-verifier, narrows allow_profiles to [self, codex, repo-verifier] (excludes pi-fast).
	if err := SaveFile(repoPath, FileConfig{
		AllowProfiles: []string{"self", "codex", "repo-verifier"},
		Profiles: map[string]Profile{
			"codex": {
				Agent:    "codex",
				Thinking: "high",
				BestFor:  "Repo strict verification",
			},
			"repo-verifier": {
				Agent:    "agy",
				BestFor:  "Repo-specific verifier",
				Fallback: "codex",
			},
		},
	}); err != nil {
		t.Fatalf("SaveFile repo: %v", err)
	}

	lp := fakeLookPath(map[string]string{
		"agy":       "/opt/homebrew/bin/agy",
		"codex":     "/opt/homebrew/bin/codex",
		"codex-acp": "/opt/homebrew/bin/codex-acp",
	})

	// Without task allowlist: self, codex (overridden), repo-verifier are allowed; pi-fast is rejected with ErrProfileNotAllowed.
	res, err := Resolve(ResolveOptions{
		GlobalPath: globalPath,
		RepoRoot:   repoRoot,
		LeadAgent:  "agy",
		LookPath:   lp,
	})
	if err != nil {
		t.Fatalf("Resolve repo layer: %v", err)
	}
	if len(res.ByID) != 3 {
		t.Fatalf("expected 3 authorized profiles, got %+v", res.ByID)
	}
	if res.ByID["codex"].Thinking != "high" || res.ByID["codex"].Source != "repo" {
		t.Fatalf("expected repo override on codex, got %+v", res.ByID["codex"])
	}
	if _, err := res.Get("pi-fast"); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("expected ErrProfileNotAllowed for narrowed-out pi-fast, got %v", err)
	}
	if _, err := res.Get("nonexistent"); !protocol.IsCode(err, protocol.ErrProfileNotFound) {
		t.Fatalf("expected ErrProfileNotFound for unknown profile, got %v", err)
	}

	// Layer 3 (task allowlist): further narrows to [self, codex], and attempting to re-introduce pi-fast cannot widen past repo allow_profiles!
	resTask, err := Resolve(ResolveOptions{
		GlobalPath:    globalPath,
		RepoRoot:      repoRoot,
		LeadAgent:     "agy",
		TaskAllowlist: []string{"self", "codex", "pi-fast"},
		LookPath:      lp,
	})
	if err != nil {
		t.Fatalf("Resolve task layer: %v", err)
	}
	if len(resTask.ByID) != 2 {
		t.Fatalf("expected task allowlist to keep only [self, codex], got %+v", resTask.ByID)
	}
	if _, err := resTask.Get("pi-fast"); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("task allowlist must never widen past repo allow_profiles, got %v", err)
	}
	if _, err := resTask.Get("repo-verifier"); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("expected repo-verifier narrowed out by task allowlist, got %v", err)
	}
}

func TestCodexPathFirstAndNpxFallbackDetection(t *testing.T) {
	// Case 1: codex-acp present in PATH -> preferred over npx.
	lpBoth := fakeLookPath(map[string]string{
		"codex-acp": "/opt/homebrew/bin/codex-acp",
		"npx":       "/opt/homebrew/bin/npx",
	})
	bin, args, fb, err := ResolveACPCommand("codex", lpBoth)
	if err != nil || bin != "/opt/homebrew/bin/codex-acp" || len(args) != 0 || fb {
		t.Fatalf("expected direct codex-acp, got bin=%q args=%v fb=%v err=%v", bin, args, fb, err)
	}

	// Case 2: codex-acp absent, npx present -> npx fallback.
	lpNpxOnly := fakeLookPath(map[string]string{
		"npx": "/usr/local/bin/npx",
	})
	bin, args, fb, err = ResolveACPCommand("codex", lpNpxOnly)
	if err != nil || bin != "/usr/local/bin/npx" || !fb {
		t.Fatalf("expected npx fallback, got bin=%q args=%v fb=%v err=%v", bin, args, fb, err)
	}
	joined := strings.Join(args, " ")
	if !strings.Contains(joined, "@agentclientprotocol/codex-acp") || !strings.Contains(joined, "codex-acp") {
		t.Fatalf("unexpected npx fallback args: %v", args)
	}

	// Case 3: neither codex-acp nor npx present -> ErrDriverUnavailable.
	lpNone := fakeLookPath(map[string]string{})
	if _, _, _, err := ResolveACPCommand("codex", lpNone); !protocol.IsCode(err, protocol.ErrDriverUnavailable) {
		t.Fatalf("expected ErrDriverUnavailable, got %v", err)
	}
}

func TestValidateWarningsAndErrors(t *testing.T) {
	tmp := t.TempDir()
	globalPath := filepath.Join(tmp, "profiles.yaml")

	if err := SaveFile(globalPath, FileConfig{
		Profiles: map[string]Profile{
			"codex-fb": {
				Agent:    "codex",
				Thinking: "high",
				BestFor:  "Verification via npx fallback",
			},
			"claude-thinking": {
				Agent:    "claude",
				Thinking: "high", // claude does not support thinking -> warning!
				BestFor:  "Experiment",
			},
			"pi-thinking": {
				Agent:    "pi",
				Thinking: "high", // native pi supports thinking!
				BestFor:  "Pi native RPC",
			},
			"pi-bad-thinking": {
				Agent:    "pi",
				Thinking: "galaxy-brain", // invalid thinking level -> warning!
				BestFor:  "Pi invalid thinking",
			},
			"bad-fallback": {
				Agent:    "agy",
				Fallback: "missing-profile", // error!
			},
		},
	}); err != nil {
		t.Fatalf("SaveFile: %v", err)
	}

	lp := fakeLookPath(map[string]string{
		"agy":             "/opt/homebrew/bin/agy",
		"npx":             "/opt/homebrew/bin/npx",
		"pi":              "/Users/pluto/.local/bin/pi",
		"claude-code-acp": "/opt/homebrew/bin/claude-code-acp",
	})

	res, err := Resolve(ResolveOptions{
		GlobalPath: globalPath,
		LeadAgent:  "agy",
		LookPath:   lp,
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}

	report := res.Validate()
	if report.Valid {
		t.Fatalf("expected Valid=false due to invalid fallback, got issues=%+v", report.Issues)
	}

	codes := map[string]string{}
	for _, iss := range report.Issues {
		codes[iss.ProfileID+":"+iss.Code] = iss.Severity
	}
	if codes["claude-thinking:thinking_unsupported"] != "warning" {
		t.Fatalf("expected warning for unsupported thinking on claude, got issues=%+v", report.Issues)
	}
	if codes["pi-thinking:thinking_unsupported"] != "" || codes["pi-thinking:driver_unavailable"] != "" {
		t.Fatalf("expected no issues for valid native pi profile, got issues=%+v", report.Issues)
	}
	if codes["pi-bad-thinking:thinking_unknown_level"] != "warning" {
		t.Fatalf("expected warning for unrecognized thinking on pi, got issues=%+v", report.Issues)
	}
	if codes["codex-fb:driver_npx_fallback"] != "warning" {
		t.Fatalf("expected warning for codex npx fallback, got issues=%+v", report.Issues)
	}
	if codes["bad-fallback:invalid_fallback"] != "error" {
		t.Fatalf("expected error for invalid fallback target, got issues=%+v", report.Issues)
	}

	// Remove the broken profile and re-validate -> Valid should be true even with warnings.
	if err := RemoveProfile(globalPath, "bad-fallback"); err != nil {
		t.Fatalf("RemoveProfile: %v", err)
	}
	res2, err := Resolve(ResolveOptions{
		GlobalPath: globalPath,
		LeadAgent:  "agy",
		LookPath:   lp,
	})
	if err != nil {
		t.Fatalf("Resolve 2: %v", err)
	}
	report2 := res2.Validate()
	if !report2.Valid {
		t.Fatalf("expected Valid=true when only warnings remain, got issues=%+v", report2.Issues)
	}
}

func TestYAMLReadWriteRoundTripAndListFormatSupport(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "sub", "profiles.yaml")

	// L1 config update: unset model/thinking stay omitted on disk.
	if err := SetProfile(path, Profile{
		ID:      "codex",
		Agent:   "codex",
		BestFor: "Independent verifier",
	}); err != nil {
		t.Fatalf("SetProfile: %v", err)
	}
	if err := SetAllowProfiles(path, []string{"self", "codex"}); err != nil {
		t.Fatalf("SetAllowProfiles: %v", err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("ReadFile: %v", err)
	}
	if strings.Contains(string(raw), "model:") || strings.Contains(string(raw), "thinking:") {
		t.Fatalf("empty model/thinking should be omitted from YAML, got:\n%s", string(raw))
	}

	loaded, err := LoadFile(path)
	if err != nil {
		t.Fatalf("LoadFile: %v", err)
	}
	if len(loaded.AllowProfiles) != 2 || loaded.Profiles["codex"].Agent != "codex" || loaded.Profiles["codex"].Model != "" {
		t.Fatalf("unexpected round-trip config: %+v", loaded)
	}

	// Also verify list-form YAML is accepted cleanly.
	listPath := filepath.Join(tmp, "list-profiles.yaml")
	listYAML := `
allow_profiles:
  - self
  - verifier
profiles:
  - id: verifier
    agent: codex
    thinking: medium
    best_for: "Verify PRs"
`
	if err := os.WriteFile(listPath, []byte(listYAML), 0o644); err != nil {
		t.Fatalf("write list yaml: %v", err)
	}
	listCfg, err := LoadFile(listPath)
	if err != nil {
		t.Fatalf("LoadFile list format: %v", err)
	}
	if listCfg.Profiles["verifier"].Thinking != "medium" || listCfg.Profiles["verifier"].Agent != "codex" {
		t.Fatalf("unexpected list-form parse: %+v", listCfg)
	}
}

func TestShellLeadDoesNotSynthesizeBrokenSelfProfile(t *testing.T) {
	res, err := Resolve(ResolveOptions{
		DisableGlobal: true,
		LeadAgent:     "shell",
		LookPath:      fakeLookPath(map[string]string{}),
	})
	if err != nil {
		t.Fatalf("Resolve(shell): %v", err)
	}
	if _, hasSelf := res.AllDefined["self"]; hasSelf {
		t.Fatalf("shell lead must not synthesize a self ACP profile, got %+v", res.AllDefined["self"])
	}
	report := res.Validate()
	if !report.Valid || len(report.Issues) != 0 {
		t.Fatalf("shell lead validation should be clean, got valid=%v issues=%+v", report.Valid, report.Issues)
	}
}

func TestPiSelfHiddenWhenExplicitPresetExcludedFromTask(t *testing.T) {
	tmp := t.TempDir()
	globalPath := filepath.Join(tmp, "profiles.yaml")
	if err := SetProfile(globalPath, Profile{
		ID:      "pi-worker",
		Agent:   protocol.AgentPi,
		BestFor: "Pi worker",
	}); err != nil {
		t.Fatalf("SetProfile: %v", err)
	}
	res, err := Resolve(ResolveOptions{
		GlobalPath:    globalPath,
		LeadAgent:     protocol.AgentPi,
		TaskAllowlist: []string{"self"},
		LookPath:      fakeLookPath(map[string]string{"pi": "/Users/pluto/.local/bin/pi"}),
	})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.AgentAuthorized(protocol.AgentPi) {
		t.Fatalf("expected pi NOT authorized when task allowlist excluded pi-worker")
	}
	if _, ok := res.ByID["self"]; ok {
		t.Fatalf("expected synthesized pi self removed from ByID when explicit pi preset was narrowed out, got %+v", res.Profiles)
	}
}
