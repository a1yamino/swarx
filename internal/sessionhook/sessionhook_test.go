package sessionhook

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
)

func TestInstallUpdateAndUninstallPreserveExistingHooks(t *testing.T) {
	home := t.TempDir()
	bin1 := filepath.Join(t.TempDir(), "swarx-v1")
	bin2 := filepath.Join(t.TempDir(), "swarx-v2")
	for _, b := range []string{bin1, bin2} {
		if err := os.WriteFile(b, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	codexDir := filepath.Join(home, ".codex")
	if err := os.MkdirAll(codexDir, 0o755); err != nil {
		t.Fatal(err)
	}
	hooksPath := filepath.Join(codexDir, "hooks.json")
	original := `{
  "customTopLevel": true,
  "hooks": {
    "SessionStart": [
      {
        "matcher": "startup",
        "hooks": [{"type": "command", "command": "/usr/bin/python3 /tmp/user-title.py"}]
      },
      {
        "hooks": [{"type": "command", "command": ": orca-agent-hook-form=1; true"}]
      }
    ],
    "Stop": [
      {
        "hooks": [{"type": "command", "command": "echo keep-stop"}]
      }
    ]
  }
}
`
	if err := os.WriteFile(hooksPath, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		BinaryPath: bin1,
		HomeDir:    home,
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "", errors.New("unused") },
	}

	// 1. Install appends Swarx hook without touching existing hooks or top-level keys.
	res, err := Install(opts, "codex")
	if err != nil {
		t.Fatalf("Install(codex): %v", err)
	}
	if len(res) != 1 || res[0].Action != "installed" || res[0].ConfigPath != hooksPath {
		t.Fatalf("unexpected install result: %+v", res)
	}

	doc, err := readJSONObject(hooksPath)
	if err != nil {
		t.Fatalf("readJSONObject: %v", err)
	}
	if doc["customTopLevel"] != true {
		t.Fatalf("unrelated top-level key was lost: %+v", doc)
	}
	hooks := doc["hooks"].(map[string]any)
	ss := hooks["SessionStart"].([]any)
	if len(ss) != 3 {
		t.Fatalf("expected 3 SessionStart groups, got %d", len(ss))
	}
	if _, ok := hooks["Stop"]; !ok {
		t.Fatalf("unrelated Stop hook was lost: %+v", hooks)
	}

	// 2. Re-installing with the same binary is a no-op ("unchanged").
	res2, err := Install(opts, "codex")
	if err != nil || len(res2) != 1 || res2[0].Action != "unchanged" {
		t.Fatalf("expected unchanged on second install, got %+v (%v)", res2, err)
	}

	// 3. Updating to a new binary path replaces in place without duplicating.
	opts.BinaryPath = bin2
	res3, err := Install(opts, "codex")
	if err != nil || len(res3) != 1 || res3[0].Action != "updated" {
		t.Fatalf("expected updated when binary path changes, got %+v (%v)", res3, err)
	}
	raw, _ := os.ReadFile(hooksPath)
	if !strings.Contains(string(raw), bin2) || strings.Contains(string(raw), bin1) {
		t.Fatalf("expected binary path updated to %s, got:\n%s", bin2, string(raw))
	}

	// 4. Uninstall removes ONLY Swarx's entry and leaves existing hooks intact.
	unres, err := Uninstall(opts, "codex")
	if err != nil || len(unres) != 1 || unres[0].Action != "removed" {
		t.Fatalf("expected removed on uninstall, got %+v (%v)", unres, err)
	}
	docAfter, err := readJSONObject(hooksPath)
	if err != nil {
		t.Fatalf("readJSONObject after uninstall: %v", err)
	}
	ssAfter := docAfter["hooks"].(map[string]any)["SessionStart"].([]any)
	if len(ssAfter) != 2 {
		t.Fatalf("expected 2 original SessionStart groups preserved after uninstall, got %d", len(ssAfter))
	}
	rawAfter, _ := os.ReadFile(hooksPath)
	if strings.Contains(string(rawAfter), Marker) {
		t.Fatalf("Swarx marker remained after uninstall:\n%s", string(rawAfter))
	}
	if !strings.Contains(string(rawAfter), "orca-agent-hook-form=1") || !strings.Contains(string(rawAfter), "user-title.py") {
		t.Fatalf("existing user hooks were damaged after uninstall:\n%s", string(rawAfter))
	}

	// 5. Second uninstall is idempotent ("not_installed").
	unres2, err := Uninstall(opts, "codex")
	if err != nil || len(unres2) != 1 || unres2[0].Action != "not_installed" {
		t.Fatalf("expected not_installed on repeat uninstall, got %+v (%v)", unres2, err)
	}
}

func TestEnsureDetectedOnceOnlyTouchesInstalledAndExistingConfigDirs(t *testing.T) {
	home := t.TempDir()
	bin := filepath.Join(t.TempDir(), "swarx")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Only ~/.claude exists; ~/.codex does NOT exist even though codex is in PATH.
	claudeDir := filepath.Join(home, ".claude")
	if err := os.MkdirAll(claudeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{"theme":"dark"}`), 0o644); err != nil {
		t.Fatal(err)
	}

	opts := Options{
		BinaryPath: bin,
		HomeDir:    home,
		Getenv:     func(string) string { return "" },
		LookPath: func(name string) (string, error) {
			if name == "codex" || name == "claude" {
				return "/usr/local/bin/" + name, nil
			}
			return "", errors.New("not found")
		},
	}

	res, err := EnsureDetectedOnce(opts)
	if err != nil {
		t.Fatalf("EnsureDetectedOnce: %v", err)
	}
	if len(res) != 1 || res[0].Provider != "claude" || res[0].Action != "installed" {
		t.Fatalf("expected only claude installed, got %+v", res)
	}
	if _, err := os.Stat(filepath.Join(home, ".codex")); !os.IsNotExist(err) {
		t.Fatalf("EnsureDetectedOnce must not create missing ~/.codex directory")
	}

	// Verify existing claude settings key ("theme") is preserved.
	raw, err := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	if err != nil {
		t.Fatalf("ReadFile settings.json: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc["theme"] != "dark" {
		t.Fatalf("expected claude settings.json theme preserved, got %s (%v)", string(raw), err)
	}

	// Status reports read-only accuracy.
	statuses, err := Status(opts)
	if err != nil || len(statuses) != 2 {
		t.Fatalf("Status: %+v (%v)", statuses, err)
	}
	if statuses[0].Provider != "codex" || statuses[0].HookInstalled || statuses[0].ConfigDirExists {
		t.Fatalf("unexpected codex status: %+v", statuses[0])
	}
	if statuses[1].Provider != "claude" || !statuses[1].HookInstalled || !statuses[1].ConfigDirExists {
		t.Fatalf("unexpected claude status: %+v", statuses[1])
	}

	// Missing or invalid provider fails explicitly (L1).
	if _, err := Install(opts, ""); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for empty provider, got %v", err)
	}
	if _, err := Install(opts, "unknown-cli"); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for unknown provider, got %v", err)
	}
}
