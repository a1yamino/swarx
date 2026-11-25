// Package sessionhook manages lightweight, idempotent SessionStart hooks for
// external interactive CLIs so they report their session ID to swarxd when run
// inside a Swarx-managed terminal, while staying a zero-overhead no-op outside
// Swarx.
package sessionhook

import (
	"encoding/json"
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

// Adapter describes how a supported external CLI stores its SessionStart hook.
type Adapter struct {
	Provider      string
	Binary        string
	ConfigDir     func(home string, getenv func(string) string) string
	ConfigFile    string
	HookEventKey  string
	TimeoutSec    int
	RequireExists bool // When true, EnsureDetectedOnce only touches existing ConfigDir.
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

var adapters = []Adapter{
	{
		Provider: "codex",
		Binary:   "codex",
		ConfigDir: func(home string, getenv func(string) string) string {
			if v := strings.TrimSpace(getenv("CODEX_HOME")); v != "" {
				return filepath.Clean(v)
			}
			return filepath.Join(home, ".codex")
		},
		ConfigFile:    "hooks.json",
		HookEventKey:  "SessionStart",
		TimeoutSec:    3,
		RequireExists: true,
	},
	{
		Provider: "claude",
		Binary:   "claude",
		ConfigDir: func(home string, getenv func(string) string) string {
			if v := strings.TrimSpace(getenv("CLAUDE_CONFIG_DIR")); v != "" {
				return filepath.Clean(v)
			}
			return filepath.Join(home, ".claude")
		},
		ConfigFile:    "settings.json",
		HookEventKey:  "SessionStart",
		TimeoutSec:    3,
		RequireExists: true,
	},
}

// SupportedProviders returns the ordered list of providers with built-in hook
// configuration adapters.
func SupportedProviders() []string {
	out := make([]string, 0, len(adapters))
	for _, a := range adapters {
		out = append(out, a.Provider)
	}
	return out
}

func findAdapter(provider string) (Adapter, bool) {
	p := strings.ToLower(strings.TrimSpace(provider))
	if p == "claude-code" {
		p = "claude"
	}
	for _, a := range adapters {
		if a.Provider == p {
			return a, true
		}
	}
	return Adapter{}, false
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
	home = strings.TrimSpace(o.HomeDir)
	if home == "" {
		home, err = os.UserHomeDir()
		if err != nil || home == "" {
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

// BuildCommand returns the self-guarding shell command registered for
// SessionStart in external CLI hook files.
func BuildCommand(binaryPath, provider string) string {
	return BuildCommandForEvent(binaryPath, provider, "SessionStart")
}

var lifecycleHookEvents = []string{
	"SessionStart",
	"UserPromptSubmit",
	"PreToolUse",
	"Notification",
	"PermissionRequest",
	"Stop",
	"SessionEnd",
}

// BuildCommandForEvent returns the self-guarding shell command for eventName
// registered in external CLI hook files. Outside a Swarx-managed terminal it
// drains stdin and exits 0 without execing swarx.
func BuildCommandForEvent(binaryPath, provider, eventName string) string {
	quoted := shellQuote(binaryPath)
	eventFlag := ""
	if trimmed := strings.TrimSpace(eventName); trimmed != "" && !strings.EqualFold(trimmed, "SessionStart") {
		eventFlag = " --event " + shellQuote(trimmed)
	}
	return fmt.Sprintf(
		`%s if [ -n "${SWARX_TASK_ID-}${SWARX_TAB_ID-}${SWARX_PTY_SESSION_ID-}" ] && [ -n "${SWARX_SOCKET-}" ] && [ -x %s ]; then %s session hook%s %s || :; else { command -p cat 2>/dev/null || cat; } >/dev/null 2>&1 || :; fi`,
		Marker, quoted, quoted, eventFlag, shellQuote(provider),
	)
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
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
		dir := a.ConfigDir(home, getenv)
		cfgPath := filepath.Join(dir, a.ConfigFile)
		_, binErr := lookPath(a.Binary)
		dirInfo, dirErr := os.Stat(dir)
		st := ProviderStatus{
			Provider:        a.Provider,
			BinaryInstalled: binErr == nil,
			ConfigDirExists: dirErr == nil && dirInfo.IsDir(),
			ConfigPath:      cfgPath,
		}
		if raw, err := os.ReadFile(cfgPath); err == nil && len(strings.TrimSpace(string(raw))) > 0 {
			var doc map[string]any
			if json.Unmarshal(raw, &doc) == nil {
				if cmd, ok := findMarkedHookCommand(doc, a.HookEventKey); ok {
					st.HookInstalled = true
					st.RegisteredBinary = cmd
				}
			}
		}
		out = append(out, st)
	}
	return out, nil
}

// Install registers or updates Swarx's SessionStart hook for provider (or "all").
// Existing hooks and unrelated configuration keys are strictly preserved.
func Install(opts Options, provider string) ([]Result, error) {
	target := strings.ToLower(strings.TrimSpace(provider))
	if target == "" {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "provider is required (%s, or all)", strings.Join(SupportedProviders(), ", "))
	}
	var list []Adapter
	if target == "all" {
		list = adapters
	} else {
		a, ok := findAdapter(target)
		if !ok {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "unsupported hook provider %q (supported: %s, all)", provider, strings.Join(SupportedProviders(), ", "))
		}
		list = []Adapter{a}
	}

	home, getenv, _, err := opts.resolve()
	if err != nil {
		return nil, err
	}
	binPath, err := resolveBinary(opts)
	if err != nil {
		return nil, err
	}

	results := make([]Result, 0, len(list))
	for _, a := range list {
		cfgPath := filepath.Join(a.ConfigDir(home, getenv), a.ConfigFile)
		action := "unchanged"
		for _, eventKey := range lifecycleHookEvents {
			evAction, err := upsertHookFile(cfgPath, eventKey, BuildCommandForEvent(binPath, a.Provider, eventKey), a.TimeoutSec)
			if err != nil {
				return results, err
			}
			if eventKey == a.HookEventKey || (action == "unchanged" && evAction != "unchanged") {
				action = evAction
			}
		}
		results = append(results, Result{
			Provider:   a.Provider,
			ConfigPath: cfgPath,
			Action:     action,
		})
	}
	return results, nil
}

// Uninstall removes Swarx's SessionStart hook for provider (or "all"), leaving
// all other hooks and unrelated settings intact.
func Uninstall(opts Options, provider string) ([]Result, error) {
	target := strings.ToLower(strings.TrimSpace(provider))
	if target == "" {
		return nil, protocol.Errorf(protocol.ErrInvalidArgument, "provider is required (%s, or all)", strings.Join(SupportedProviders(), ", "))
	}
	var list []Adapter
	if target == "all" {
		list = adapters
	} else {
		a, ok := findAdapter(target)
		if !ok {
			return nil, protocol.Errorf(protocol.ErrInvalidArgument, "unsupported hook provider %q (supported: %s, all)", provider, strings.Join(SupportedProviders(), ", "))
		}
		list = []Adapter{a}
	}

	home, getenv, _, err := opts.resolve()
	if err != nil {
		return nil, err
	}

	results := make([]Result, 0, len(list))
	for _, a := range list {
		cfgPath := filepath.Join(a.ConfigDir(home, getenv), a.ConfigFile)
		action := "not_installed"
		for _, eventKey := range lifecycleHookEvents {
			evAction, err := removeHookFile(cfgPath, eventKey)
			if err != nil {
				return results, err
			}
			if eventKey == a.HookEventKey || (action == "not_installed" && evAction == "removed") {
				action = evAction
			}
		}
		results = append(results, Result{
			Provider:   a.Provider,
			ConfigPath: cfgPath,
			Action:     action,
		})
	}
	return results, nil
}

// EnsureDetectedOnce lazily registers Swarx's hook for supported CLIs that are
// already installed on the machine AND already have their configuration
// directory present on disk. It never creates config directories for unused
// tools, and is completely idempotent.
func EnsureDetectedOnce(opts Options) ([]Result, error) {
	home, getenv, lookPath, err := opts.resolve()
	if err != nil {
		return nil, err
	}
	binPath, err := resolveBinary(opts)
	if err != nil {
		return nil, err
	}

	var results []Result
	var firstErr error
	for _, a := range adapters {
		if _, err := lookPath(a.Binary); err != nil {
			continue
		}
		dir := a.ConfigDir(home, getenv)
		info, err := os.Stat(dir)
		if err != nil || !info.IsDir() {
			continue
		}
		cfgPath := filepath.Join(dir, a.ConfigFile)
		action := "unchanged"
		for _, eventKey := range lifecycleHookEvents {
			evAction, err := upsertHookFile(cfgPath, eventKey, BuildCommandForEvent(binPath, a.Provider, eventKey), a.TimeoutSec)
			if err != nil {
				if firstErr == nil {
					firstErr = err
				}
				continue
			}
			if eventKey == a.HookEventKey || (action == "unchanged" && evAction != "unchanged") {
				action = evAction
			}
		}
		results = append(results, Result{
			Provider:   a.Provider,
			ConfigPath: cfgPath,
			Action:     action,
		})
	}
	return results, firstErr
}

func findMarkedHookCommand(doc map[string]any, eventKey string) (string, bool) {
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		return "", false
	}
	groups, ok := hooks[eventKey].([]any)
	if !ok {
		return "", false
	}
	for _, rawGroup := range groups {
		group, ok := rawGroup.(map[string]any)
		if !ok {
			continue
		}
		entries, ok := group["hooks"].([]any)
		if !ok {
			continue
		}
		for _, rawEntry := range entries {
			entry, ok := rawEntry.(map[string]any)
			if !ok {
				continue
			}
			if cmd, ok := entry["command"].(string); ok && strings.Contains(cmd, Marker) {
				return cmd, true
			}
		}
	}
	return "", false
}

func upsertHookFile(path, eventKey, command string, timeoutSec int) (string, error) {
	doc, err := readJSONObject(path)
	if err != nil {
		return "", err
	}

	var hooks map[string]any
	if raw, exists := doc["hooks"]; exists && raw != nil {
		var ok bool
		hooks, ok = raw.(map[string]any)
		if !ok {
			return "", fmt.Errorf("%s: hooks field is not a JSON object", path)
		}
	} else {
		hooks = make(map[string]any)
		doc["hooks"] = hooks
	}

	var groups []any
	if raw, exists := hooks[eventKey]; exists && raw != nil {
		var ok bool
		groups, ok = raw.([]any)
		if !ok {
			return "", fmt.Errorf("%s: hooks.%s is not a JSON array", path, eventKey)
		}
	}

	swarxEntry := map[string]any{
		"type":    "command",
		"command": command,
		"timeout": timeoutSec,
	}

	found := false
	changed := false
	for _, rawGroup := range groups {
		group, ok := rawGroup.(map[string]any)
		if !ok {
			continue
		}
		entries, ok := group["hooks"].([]any)
		if !ok {
			continue
		}
		for i, rawEntry := range entries {
			entry, ok := rawEntry.(map[string]any)
			if !ok {
				continue
			}
			existingCmd, ok := entry["command"].(string)
			if !ok || !strings.Contains(existingCmd, Marker) {
				continue
			}
			found = true
			if existingCmd != command || entry["type"] != "command" {
				entries[i] = swarxEntry
				group["hooks"] = entries
				changed = true
			}
			break
		}
		if found {
			break
		}
	}

	action := "unchanged"
	if !found {
		groups = append(groups, map[string]any{
			"hooks": []any{swarxEntry},
		})
		hooks[eventKey] = groups
		changed = true
		action = "installed"
	} else if changed {
		hooks[eventKey] = groups
		action = "updated"
	}

	if !changed {
		return action, nil
	}
	if err := writeJSONObjectAtomic(path, doc); err != nil {
		return "", err
	}
	return action, nil
}

func removeHookFile(path, eventKey string) (string, error) {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return "not_installed", nil
	}
	doc, err := readJSONObject(path)
	if err != nil {
		return "", err
	}
	hooks, ok := doc["hooks"].(map[string]any)
	if !ok {
		return "not_installed", nil
	}
	groups, ok := hooks[eventKey].([]any)
	if !ok {
		return "not_installed", nil
	}

	removed := false
	keptGroups := make([]any, 0, len(groups))
	for _, rawGroup := range groups {
		group, ok := rawGroup.(map[string]any)
		if !ok {
			keptGroups = append(keptGroups, rawGroup)
			continue
		}
		entries, ok := group["hooks"].([]any)
		if !ok {
			keptGroups = append(keptGroups, rawGroup)
			continue
		}
		keptEntries := make([]any, 0, len(entries))
		for _, rawEntry := range entries {
			entry, ok := rawEntry.(map[string]any)
			if ok {
				if cmd, ok := entry["command"].(string); ok && strings.Contains(cmd, Marker) {
					removed = true
					continue
				}
			}
			keptEntries = append(keptEntries, rawEntry)
		}
		if len(keptEntries) == 0 && len(entries) > 0 {
			// Drop the wrapper group only when it held solely Swarx's entry.
			continue
		}
		group["hooks"] = keptEntries
		keptGroups = append(keptGroups, group)
	}

	if !removed {
		return "not_installed", nil
	}
	if len(keptGroups) == 0 {
		delete(hooks, eventKey)
	} else {
		hooks[eventKey] = keptGroups
	}
	if err := writeJSONObjectAtomic(path, doc); err != nil {
		return "", err
	}
	return "removed", nil
}

func readJSONObject(path string) (map[string]any, error) {
	raw, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return make(map[string]any), nil
	}
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return make(map[string]any), nil
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	if doc == nil {
		doc = make(map[string]any)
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
	encoded = append(encoded, '\n')

	tmp, err := os.CreateTemp(dir, ".swarx-hook-*.tmp")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(encoded); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

// IsSupportedProvider reports whether provider is handled by a built-in adapter.
func IsSupportedProvider(provider string) bool {
	p := strings.ToLower(strings.TrimSpace(provider))
	return p == "all" || slices.Contains(SupportedProviders(), p) || p == "claude-code"
}
