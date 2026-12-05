// Package sessionhook manages lightweight, idempotent SessionStart hooks for
// external interactive CLIs so they report their session ID to swarxd when run
// inside a Swarx-managed terminal, while staying a zero-overhead no-op outside
// Swarx.
package sessionhook

import (
	"bytes"
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

// Marker uniquely identifies Swarx's managed hook command inside external CLI
// hook configuration files so updates and uninstalls never touch user hooks.
const Marker = ": swarx-session-hook-v1;"

// Options configures host paths and lookup functions for hook management.
// All fields are optional and default to the current user's environment.
type Options struct {
	BinaryPath string
	HomeDir    string
	Getenv     func(string) string
	LookPath   func(string) (string, error)
}

type adapter struct {
	Provider string
	HomeEnv  string
	HomeDir  string
	File     string
}

func (a adapter) configPath(home string, getenv func(string) string) string {
	return filepath.Join(cmp.Or(strings.TrimSpace(getenv(a.HomeEnv)), filepath.Join(home, a.HomeDir)), a.File)
}

// Result reports the outcome of an Install or Uninstall operation.
type Result struct {
	Provider   string `json:"provider"`
	ConfigPath string `json:"config_path"`
	Action     string `json:"action"` // "installed", "updated", "unchanged", "removed", "not_installed"
}

// ProviderStatus reports read-only detection and registration state.
type ProviderStatus struct {
	Provider         string `json:"provider"`
	BinaryInstalled  bool   `json:"binary_installed"`
	ConfigDirExists  bool   `json:"config_dir_exists"`
	ConfigPath       string `json:"config_path"`
	HookInstalled    bool   `json:"hook_installed"`
	RegisteredBinary string `json:"registered_binary,omitempty"`
}

var adapters = []adapter{
	{Provider: "codex", HomeEnv: "CODEX_HOME", HomeDir: ".codex", File: "hooks.json"},
	{Provider: "claude", HomeEnv: "CLAUDE_CONFIG_DIR", HomeDir: ".claude", File: "settings.json"},
}

const (
	sessionStart   = "SessionStart"
	hookTimeoutSec = 3
)

var lifecycleHookEvents = []string{
	sessionStart,
	"UserPromptSubmit",
	"PreToolUse",
	"Notification",
	"PermissionRequest",
	"Stop",
	"SessionEnd",
}

// SupportedProviders returns the ordered list of providers with built-in hook
// configuration adapters.
func SupportedProviders() []string {
	out := make([]string, len(adapters))
	for i, a := range adapters {
		out[i] = a.Provider
	}
	return out
}

func (o Options) resolve() (home string, getenv func(string) string, lookPath func(string) (string, error), err error) {
	getenv = o.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	lookPath = o.LookPath
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	if home = strings.TrimSpace(o.HomeDir); home == "" {
		if home, err = os.UserHomeDir(); err != nil || home == "" {
			return "", nil, nil, fmt.Errorf("locate user home directory: %w", err)
		}
	}
	return filepath.Clean(home), getenv, lookPath, nil
}

func resolveBinary(o Options) (string, error) {
	bin := strings.TrimSpace(o.BinaryPath)
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("locate swarx binary: %w", err)
		}
		bin = exe
	}
	abs, err := filepath.Abs(bin)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return resolved, nil
	}
	return abs, nil
}

// BuildCommandForEvent returns the self-guarding shell command for eventName
// registered in external CLI hook files. Outside a Swarx-managed terminal it
// drains stdin and exits 0 without execing swarx.
func BuildCommandForEvent(binaryPath, provider, eventName string) string {
	quoted := shellQuote(binaryPath)
	eventFlag := ""
	if trimmed := strings.TrimSpace(eventName); trimmed != "" && !strings.EqualFold(trimmed, sessionStart) {
		eventFlag = " --event " + shellQuote(trimmed)
	}
	return fmt.Sprintf(
		`%s if [ -n "${SWARX_TASK_ID-}${SWARX_TAB_ID-}${SWARX_PTY_SESSION_ID-}" ] && [ -n "${SWARX_SOCKET-}" ] && [ -x %s ]; then %s session hook%s %s || :; else { command -p cat 2>/dev/null || cat; } >/dev/null 2>&1 || :; fi`,
		Marker, quoted, quoted, eventFlag, shellQuote(provider),
	)
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Status inspects all supported providers without modifying any files on disk.
func Status(opts Options) ([]ProviderStatus, error) {
	home, getenv, lookPath, err := opts.resolve()
	if err != nil {
		return nil, err
	}
	out := make([]ProviderStatus, 0, len(adapters))
	for _, a := range adapters {
		cfgPath := a.configPath(home, getenv)
		_, binErr := lookPath(a.Provider)
		dirInfo, dirErr := os.Stat(filepath.Dir(cfgPath))
		st := ProviderStatus{
			Provider:        a.Provider,
			BinaryInstalled: binErr == nil,
			ConfigDirExists: dirErr == nil && dirInfo.IsDir(),
			ConfigPath:      cfgPath,
		}
		if doc, err := readJSONObject(cfgPath); err == nil {
			st.RegisteredBinary, st.HookInstalled = findMarkedHookCommand(doc, sessionStart)
		}
		out = append(out, st)
	}
	return out, nil
}

// Install registers or updates Swarx's lifecycle hooks for provider (or "all").
// Existing hooks and unrelated configuration keys are preserved.
func Install(opts Options, provider string) ([]Result, error) {
	return editHooks(opts, provider, installHooks)
}

// Uninstall removes Swarx's lifecycle hooks for provider (or "all"), leaving
// all other hooks and unrelated settings intact.
func Uninstall(opts Options, provider string) ([]Result, error) {
	return editHooks(opts, provider, uninstallHooks)
}

// EnsureDetectedOnce lazily registers Swarx's hooks for installed CLIs with
// an existing configuration directory. It never creates those directories.
func EnsureDetectedOnce(opts Options) ([]Result, error) {
	return editHooks(opts, "", installDetectedHooks)
}

type hookEdit uint8

const (
	installHooks hookEdit = iota
	uninstallHooks
	installDetectedHooks
)

func editHooks(opts Options, provider string, edit hookEdit) ([]Result, error) {
	detectedOnly := edit == installDetectedHooks
	targets := adapters
	if !detectedOnly {
		var err error
		if targets, err = selectHookAdapters(provider); err != nil {
			return nil, err
		}
	}

	home, getenv, lookPath, err := opts.resolve()
	if err != nil {
		return nil, err
	}
	noChange := "not_installed"
	var binaryPath string
	if edit != uninstallHooks {
		if binaryPath, err = resolveBinary(opts); err != nil {
			return nil, err
		}
		noChange = "unchanged"
	}

	var results []Result
	if !detectedOnly {
		results = make([]Result, 0, len(targets))
	}
	var firstErr error
	for _, a := range targets {
		cfgPath := a.configPath(home, getenv)
		if detectedOnly {
			if _, err := lookPath(a.Provider); err != nil {
				continue
			}
			if info, err := os.Stat(filepath.Dir(cfgPath)); err != nil || !info.IsDir() {
				continue
			}
		}

		doc, err := readJSONObject(cfgPath)
		if err != nil {
			if !detectedOnly {
				return results, err
			}
			firstErr = cmp.Or(firstErr, err)
			results = append(results, Result{Provider: a.Provider, ConfigPath: cfgPath, Action: noChange})
			continue
		}

		action, dirty := noChange, false
		for _, event := range lifecycleHookEvents {
			cmd := ""
			if edit != uninstallHooks {
				cmd = BuildCommandForEvent(binaryPath, a.Provider, event)
			}
			outcome, changed, err := editEvent(doc, cfgPath, event, cmd)
			if err != nil {
				if !detectedOnly {
					return results, err
				}
				firstErr = cmp.Or(firstErr, err)
				continue
			}
			dirty = dirty || changed
			if event == sessionStart || action == noChange {
				action = outcome
			}
		}
		if dirty {
			if err := writeJSONObjectAtomic(cfgPath, doc); err != nil {
				if !detectedOnly {
					return results, err
				}
				firstErr = cmp.Or(firstErr, err)
				action = noChange
			}
		}
		results = append(results, Result{Provider: a.Provider, ConfigPath: cfgPath, Action: action})
	}
	return results, firstErr
}

func selectHookAdapters(provider string) ([]adapter, error) {
	p := strings.ToLower(strings.TrimSpace(provider))
	switch p {
	case "":
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "provider is required (%s, or all)", strings.Join(SupportedProviders(), ", "))
	case "all":
		return adapters, nil
	case "claude-code":
		p = "claude"
	}
	for _, a := range adapters {
		if a.Provider == p {
			return []adapter{a}, nil
		}
	}
	return nil, protocol.Errorf(protocol.ErrInvalidArgument, "unsupported hook provider %q (supported: %s, all)", provider, strings.Join(SupportedProviders(), ", "))
}

func findMarkedHookCommand(doc map[string]any, eventKey string) (string, bool) {
	hooks, _ := doc["hooks"].(map[string]any)
	groups, _ := hooks[eventKey].([]any)
	_, _, command := findMarkedHookEntry(groups)
	return command, command != ""
}

func findMarkedHookEntry(groups []any) (entries []any, index int, command string) {
	for _, rawGroup := range groups {
		group, _ := rawGroup.(map[string]any)
		entries, _ := group["hooks"].([]any)
		for i, rawEntry := range entries {
			if command := markedHookCommand(rawEntry); command != "" {
				return entries, i, command
			}
		}
	}
	return nil, 0, ""
}

func markedHookCommand(rawEntry any) string {
	entry, _ := rawEntry.(map[string]any)
	if command, _ := entry["command"].(string); strings.Contains(command, Marker) {
		return command
	}
	return ""
}

// editEvent mutates doc in memory for a single hook event. A non-empty command
// upserts Swarx's entry; an empty command removes it.
func editEvent(doc map[string]any, path, eventKey, command string) (action string, changed bool, err error) {
	hooks, _ := doc["hooks"].(map[string]any)
	if command == "" {
		groups, _ := hooks[eventKey].([]any)
		removed := false
		keptGroups := make([]any, 0, len(groups))
		for _, rawGroup := range groups {
			if group, _ := rawGroup.(map[string]any); group != nil {
				if entries, ok := group["hooks"].([]any); ok {
					kept := slices.DeleteFunc(entries, func(rawEntry any) bool {
						return markedHookCommand(rawEntry) != ""
					})
					removed = removed || len(kept) < len(entries)
					if len(kept) == 0 && len(entries) > 0 {
						// Drop the wrapper group only when it held solely Swarx's entry.
						continue
					}
					group["hooks"] = kept
				}
			}
			keptGroups = append(keptGroups, rawGroup)
		}
		if !removed {
			return "not_installed", false, nil
		}
		if len(keptGroups) == 0 {
			delete(hooks, eventKey)
		} else {
			hooks[eventKey] = keptGroups
		}
		return "removed", true, nil
	}

	if hooks == nil {
		if doc["hooks"] != nil {
			return "", false, fmt.Errorf("%s: hooks field is not a JSON object", path)
		}
		hooks = make(map[string]any)
		doc["hooks"] = hooks
	}
	groups, _ := hooks[eventKey].([]any)
	if groups == nil && hooks[eventKey] != nil {
		return "", false, fmt.Errorf("%s: hooks.%s is not a JSON array", path, eventKey)
	}

	swarxEntry := map[string]any{
		"type":    "command",
		"command": command,
		"timeout": hookTimeoutSec,
	}
	entries, index, existing := findMarkedHookEntry(groups)
	if entries == nil {
		hooks[eventKey] = append(groups, map[string]any{"hooks": []any{swarxEntry}})
		return "installed", true, nil
	}
	if existing == command && entries[index].(map[string]any)["type"] == "command" {
		return "unchanged", false, nil
	}
	entries[index] = swarxEntry
	return "updated", true, nil
}

func readJSONObject(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(bytes.TrimSpace(raw)) == 0) {
		return map[string]any{}, nil
	}
	if err != nil {
		return nil, err
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if doc == nil {
		return map[string]any{}, nil
	}
	return doc, nil
}

func writeJSONObjectAtomic(path string, doc map[string]any) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	encoded, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".swarx-hook-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)

	if _, err = tmp.Write(append(encoded, '\n')); err == nil {
		err = tmp.Chmod(mode)
	}
	if err = cmp.Or(err, tmp.Close()); err != nil {
		return err
	}
	return os.Rename(tmpName, path)
}
