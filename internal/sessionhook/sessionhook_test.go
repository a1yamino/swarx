package sessionhook

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/a1yamino/swarx/internal/protocol"
	"github.com/a1yamino/swarx/internal/testutil"
)

func assertSingleAction(t *testing.T, res []Result, err error, wantProvider, wantAction, wantPath string) {
	t.Helper()
	testutil.NoError(t, err)
	if len(res) != 1 || res[0].Provider != wantProvider || res[0].Action != wantAction || (wantPath != "" && res[0].ConfigPath != wantPath) {
		t.Fatalf("got %+v, want provider=%q action=%q path=%q", res, wantProvider, wantAction, wantPath)
	}
}

func writeFakeBin(t *testing.T, name string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	testutil.NoError(t, os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	return p
}

func TestInstallUpdateAndUninstallPreserveExistingHooks(t *testing.T) {
	home := t.TempDir()
	bin1, bin2 := writeFakeBin(t, "swarx-v1"), writeFakeBin(t, "swarx-v2")

	codexDir := filepath.Join(home, ".codex")
	testutil.NoError(t, os.MkdirAll(codexDir, 0o755))
	hooksPath := filepath.Join(codexDir, "hooks.json")
	original := `{
  "customTopLevel": true,
  "hooks": {
    "SessionStart": [
      {"matcher": "startup", "hooks": [{"type": "command", "command": "/usr/bin/python3 /tmp/user-title.py"}]},
      {"hooks": [{"type": "command", "command": ": orca-agent-hook-form=1; true"}]}
    ],
    "Stop": [{"hooks": [{"type": "command", "command": "echo keep-stop"}]}]
  }
}
`
	testutil.NoError(t, os.WriteFile(hooksPath, []byte(original), 0o600))

	opts := Options{
		BinaryPath: bin1,
		HomeDir:    home,
		Getenv:     func(string) string { return "" },
		LookPath:   func(string) (string, error) { return "", errors.New("unused") },
	}

	// 1. Install appends Swarx hook without touching existing hooks or top-level keys.
	res, err := Install(opts, "codex")
	assertSingleAction(t, res, err, "codex", "installed", hooksPath)

	doc, err := readJSONObject(hooksPath)
	testutil.NoError(t, err, "readJSONObject")
	if doc["customTopLevel"] != true {
		t.Fatalf("unrelated top-level key was lost: %+v", doc)
	}
	hooks := doc["hooks"].(map[string]any)
	if ss := hooks["SessionStart"].([]any); len(ss) != 3 {
		t.Fatalf("expected 3 SessionStart groups, got %d", len(ss))
	}
	if _, ok := hooks["Stop"]; !ok {
		t.Fatalf("unrelated Stop hook was lost: %+v", hooks)
	}

	// 2. Re-installing with the same binary is a no-op ("unchanged").
	res, err = Install(opts, "codex")
	assertSingleAction(t, res, err, "codex", "unchanged", hooksPath)

	// 3. Updating to a new binary path replaces in place without duplicating.
	opts.BinaryPath = bin2
	res, err = Install(opts, "codex")
	assertSingleAction(t, res, err, "codex", "updated", hooksPath)
	raw, _ := os.ReadFile(hooksPath)
	if !strings.Contains(string(raw), bin2) || strings.Contains(string(raw), bin1) {
		t.Fatalf("expected binary path updated to %s, got:\n%s", bin2, string(raw))
	}

	// 4. Uninstall removes ONLY Swarx's entry and leaves existing hooks intact.
	res, err = Uninstall(opts, "codex")
	assertSingleAction(t, res, err, "codex", "removed", hooksPath)
	docAfter, err := readJSONObject(hooksPath)
	testutil.NoError(t, err, "readJSONObject after uninstall")
	if ss := docAfter["hooks"].(map[string]any)["SessionStart"].([]any); len(ss) != 2 {
		t.Fatalf("expected 2 original SessionStart groups preserved after uninstall, got %d", len(ss))
	}
	rawAfter, _ := os.ReadFile(hooksPath)
	if strings.Contains(string(rawAfter), Marker) {
		t.Fatalf("Swarx marker remained after uninstall:\n%s", string(rawAfter))
	}
	if !strings.Contains(string(rawAfter), "orca-agent-hook-form=1") || !strings.Contains(string(rawAfter), "user-title.py") {
		t.Fatalf("existing user hooks were damaged after uninstall:\n%s", string(rawAfter))
	}

	// 5. Second uninstall is idempotent ("not_installed").
	res, err = Uninstall(opts, "codex")
	assertSingleAction(t, res, err, "codex", "not_installed", hooksPath)
}

func TestEnsureDetectedOnceOnlyTouchesInstalledAndExistingConfigDirs(t *testing.T) {
	home := t.TempDir()
	claudeDir := filepath.Join(home, ".claude")
	testutil.NoError(t, os.MkdirAll(claudeDir, 0o755))
	testutil.NoError(t, os.WriteFile(filepath.Join(claudeDir, "settings.json"), []byte(`{"theme":"dark"}`), 0o644))

	opts := Options{
		BinaryPath: writeFakeBin(t, "swarx"),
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
	assertSingleAction(t, res, err, "claude", "installed", "")
	if _, err := os.Stat(filepath.Join(home, ".codex")); !os.IsNotExist(err) {
		t.Fatalf("EnsureDetectedOnce must not create missing ~/.codex directory")
	}

	raw, err := os.ReadFile(filepath.Join(claudeDir, "settings.json"))
	testutil.NoError(t, err, "ReadFile settings.json")
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil || doc["theme"] != "dark" {
		t.Fatalf("expected claude settings.json theme preserved, got %s (%v)", string(raw), err)
	}

	statuses, err := Status(opts)
	testutil.NoError(t, err, "Status")
	if len(statuses) != 2 || statuses[0].Provider != "codex" || statuses[0].HookInstalled || statuses[0].ConfigDirExists ||
		statuses[1].Provider != "claude" || !statuses[1].HookInstalled || !statuses[1].ConfigDirExists {
		t.Fatalf("unexpected statuses: %+v", statuses)
	}

	// Missing or invalid provider fails explicitly (L1).
	for _, bad := range []string{"", "unknown-cli"} {
		if _, err := Install(opts, bad); !protocol.IsCode(err, protocol.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for provider %q, got %v", bad, err)
		}
	}
}
