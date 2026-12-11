package profile

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stillpluto/swarx/internal/protocol"
	"github.com/stillpluto/swarx/internal/testutil"
)

func fakeLookPath(bins map[string]string) LookPathFunc {
	return func(file string) (string, error) {
		if p, ok := bins[file]; ok {
			return p, nil
		}
		return "", errors.New("not found in fake PATH: " + file)
	}
}

var defaultLP = fakeLookPath(map[string]string{
	"agy":       "/opt/homebrew/bin/agy",
	"codex":     "/opt/homebrew/bin/codex",
	"codex-acp": "/opt/homebrew/bin/codex-acp",
	"pi":        "/opt/homebrew/bin/pi",
	"claude":    "/opt/homebrew/bin/claude",
})

func TestDefaultSelfSynthesisNeverAuthorizesOtherLocalCLIs(t *testing.T) {
	globalPath := filepath.Join(t.TempDir(), "global", "profiles.yaml") // intentionally absent
	res, err := Resolve(ResolveOptions{
		GlobalPath: globalPath,
		LeadAgent:  protocol.AgentAntigravity,
		LookPath:   defaultLP,
	})
	testutil.NoError(t, err, "Resolve")

	if len(res.Profiles) != 1 || res.Profiles[0].ID != "self" {
		t.Fatalf("expected only synthesized self profile, got %+v", res.Profiles)
	}
	self := res.Profiles[0]
	if self.Agent != protocol.AgentAntigravity || self.Model != "" || self.Thinking != "" || !self.Available {
		t.Fatalf("expected self inheriting defaults with agy available, got %+v", self)
	}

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
		if c := found[unauth]; !c.Installed || c.Authorized {
			t.Fatalf("expected %s installed=true authorized=false, got %+v", unauth, c)
		}
	}
}

func TestThreeLayerMergeAndNarrowing(t *testing.T) {
	tmp := t.TempDir()
	globalPath := filepath.Join(tmp, "global", "profiles.yaml")
	repoRoot := filepath.Join(tmp, "repo")

	testutil.NoError(t, SetProfile(globalPath, Profile{ID: "codex", Agent: "codex", BestFor: "Verification and code review"}), "SetProfile global codex")
	testutil.NoError(t, SetProfile(globalPath, Profile{ID: "pi-fast", Agent: "pi", BestFor: "Quick scratch scripts"}), "SetProfile global pi-fast")

	testutil.NoError(t, SaveFile(RepoConfigPath(repoRoot), FileConfig{
		AllowProfiles: []string{"self", "codex", "repo-verifier"},
		Profiles: map[string]Profile{
			"codex":         {Agent: "codex", Thinking: "high", BestFor: "Repo strict verification"},
			"repo-verifier": {Agent: "agy", BestFor: "Repo-specific verifier", Fallback: "codex"},
		},
	}), "SaveFile repo")

	res, err := Resolve(ResolveOptions{GlobalPath: globalPath, RepoRoot: repoRoot, LeadAgent: "agy", LookPath: defaultLP})
	testutil.NoError(t, err, "Resolve repo layer")
	if len(res.ByID) != 3 || res.ByID["codex"].Thinking != "high" || res.ByID["codex"].Source != "repo" {
		t.Fatalf("unexpected repo layer profiles: %+v", res.ByID)
	}
	if _, err := res.Get("pi-fast"); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
		t.Fatalf("expected ErrProfileNotAllowed for narrowed-out pi-fast, got %v", err)
	}
	if _, err := res.Get("nonexistent"); !protocol.IsCode(err, protocol.ErrProfileNotFound) {
		t.Fatalf("expected ErrProfileNotFound for unknown profile, got %v", err)
	}

	// Task allowlist further narrows and cannot widen past repo allow_profiles.
	resTask, err := Resolve(ResolveOptions{
		GlobalPath:    globalPath,
		RepoRoot:      repoRoot,
		LeadAgent:     "agy",
		TaskAllowlist: []string{"self", "codex", "pi-fast"},
		LookPath:      defaultLP,
	})
	testutil.NoError(t, err, "Resolve task layer")
	if len(resTask.ByID) != 2 {
		t.Fatalf("expected task allowlist to keep only [self, codex], got %+v", resTask.ByID)
	}
	for _, blocked := range []string{"pi-fast", "repo-verifier"} {
		if _, err := resTask.Get(blocked); !protocol.IsCode(err, protocol.ErrProfileNotAllowed) {
			t.Fatalf("expected %s narrowed out by allowlist, got %v", blocked, err)
		}
	}
}

func TestValidateWarningsAndErrors(t *testing.T) {
	globalPath := filepath.Join(t.TempDir(), "profiles.yaml")
	cfg := FileConfig{
		Profiles: map[string]Profile{
			"codex-fb":        {Agent: "codex", Thinking: "high", BestFor: "Verification via npx fallback"},
			"claude-thinking": {Agent: "claude", Thinking: "high", BestFor: "Experiment"},
			"pi-thinking":     {Agent: "pi", Thinking: "high", BestFor: "Pi native RPC"},
			"pi-bad-thinking": {Agent: "pi", Thinking: "galaxy-brain", BestFor: "Pi invalid thinking"},
			"bad-fallback":    {Agent: "agy", Fallback: "missing-profile"},
		},
	}
	testutil.NoError(t, SaveFile(globalPath, cfg), "SaveFile")

	lp := fakeLookPath(map[string]string{
		"agy":             "/opt/homebrew/bin/agy",
		"npx":             "/opt/homebrew/bin/npx",
		"pi":              "/Users/pluto/.local/bin/pi",
		"claude-code-acp": "/opt/homebrew/bin/claude-code-acp",
	})
	res, err := Resolve(ResolveOptions{GlobalPath: globalPath, LeadAgent: "agy", LookPath: lp})
	testutil.NoError(t, err, "Resolve")

	report := res.Validate()
	if report.Valid {
		t.Fatalf("expected Valid=false due to invalid fallback, got issues=%+v", report.Issues)
	}

	codes := map[string]string{}
	for _, iss := range report.Issues {
		codes[iss.ProfileID+":"+iss.Code] = iss.Severity
	}
	for key, want := range map[string]string{
		"claude-thinking:thinking_unsupported":  "warning",
		"pi-thinking:thinking_unsupported":      "",
		"pi-thinking:driver_unavailable":        "",
		"pi-bad-thinking:thinking_unknown_level": "warning",
		"codex-fb:driver_npx_fallback":          "warning",
		"bad-fallback:invalid_fallback":         "error",
	} {
		if codes[key] != want {
			t.Fatalf("issue %s = %q, want %q (all=%+v)", key, codes[key], want, report.Issues)
		}
	}

	// Remove the broken profile and re-validate -> Valid should be true even with warnings.
	delete(cfg.Profiles, "bad-fallback")
	testutil.NoError(t, SaveFile(globalPath, cfg), "SaveFile without bad-fallback")
	res2, err := Resolve(ResolveOptions{GlobalPath: globalPath, LeadAgent: "agy", LookPath: lp})
	testutil.NoError(t, err, "Resolve 2")
	if report2 := res2.Validate(); !report2.Valid {
		t.Fatalf("expected Valid=true when only warnings remain, got issues=%+v", report2.Issues)
	}
}

func TestYAMLReadWriteRoundTripAndListFormatSupport(t *testing.T) {
	tmp := t.TempDir()
	path := filepath.Join(tmp, "sub", "profiles.yaml")

	// L1 config update: unset model/thinking stay omitted on disk.
	testutil.NoError(t, SetProfile(path, Profile{ID: "codex", Agent: "codex", BestFor: "Independent verifier"}), "SetProfile")
	testutil.NoError(t, SetAllowProfiles(path, []string{"self", "codex"}), "SetAllowProfiles")

	raw, err := os.ReadFile(path)
	testutil.NoError(t, err, "ReadFile")
	if strings.Contains(string(raw), "model:") || strings.Contains(string(raw), "thinking:") {
		t.Fatalf("empty model/thinking should be omitted from YAML, got:\n%s", string(raw))
	}

	loaded, err := LoadFile(path)
	testutil.NoError(t, err, "LoadFile")
	if len(loaded.AllowProfiles) != 2 || loaded.Profiles["codex"].Agent != "codex" || loaded.Profiles["codex"].Model != "" {
		t.Fatalf("unexpected round-trip config: %+v", loaded)
	}

	listPath := filepath.Join(tmp, "list-profiles.yaml")
	const listYAML = "allow_profiles:\n  - self\n  - verifier\nprofiles:\n  - id: verifier\n    agent: codex\n    thinking: medium\n    best_for: \"Verify PRs\"\n"
	testutil.NoError(t, os.WriteFile(listPath, []byte(listYAML), 0o644), "write list yaml")
	listCfg, err := LoadFile(listPath)
	testutil.NoError(t, err, "LoadFile list format")
	if listCfg.Profiles["verifier"].Thinking != "medium" || listCfg.Profiles["verifier"].Agent != "codex" {
		t.Fatalf("unexpected list-form parse: %+v", listCfg)
	}
}

func TestShellLeadDoesNotSynthesizeBrokenSelfProfile(t *testing.T) {
	res, err := Resolve(ResolveOptions{DisableGlobal: true, LeadAgent: "shell", LookPath: fakeLookPath(nil)})
	testutil.NoError(t, err, "Resolve(shell)")
	if _, hasSelf := res.AllDefined["self"]; hasSelf {
		t.Fatalf("shell lead must not synthesize a self ACP profile, got %+v", res.AllDefined["self"])
	}
	if report := res.Validate(); !report.Valid || len(report.Issues) != 0 {
		t.Fatalf("shell lead validation should be clean, got valid=%v issues=%+v", report.Valid, report.Issues)
	}
}

func TestPiSelfHiddenWhenExplicitPresetExcludedFromTask(t *testing.T) {
	globalPath := filepath.Join(t.TempDir(), "profiles.yaml")
	testutil.NoError(t, SetProfile(globalPath, Profile{ID: "pi-worker", Agent: protocol.AgentPi, BestFor: "Pi worker"}), "SetProfile")
	res, err := Resolve(ResolveOptions{
		GlobalPath:    globalPath,
		LeadAgent:     protocol.AgentPi,
		TaskAllowlist: []string{"self"},
		LookPath:      defaultLP,
	})
	testutil.NoError(t, err, "Resolve")
	if res.AgentAuthorized(protocol.AgentPi) {
		t.Fatalf("expected pi NOT authorized when task allowlist excluded pi-worker")
	}
	if _, ok := res.ByID["self"]; ok {
		t.Fatalf("expected synthesized pi self removed from ByID when explicit pi preset was narrowed out, got %+v", res.Profiles)
	}
}
