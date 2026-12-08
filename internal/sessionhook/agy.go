package sessionhook

import (
	"fmt"
	"path/filepath"
	"strings"
)

// The suffix keeps the exact original command available for subsequent setup
// runs and for terminals outside Swarx (including when Swarx is uninstalled).
const agyMarker = ": swarx-agy-context-v1;\n"
const originalCommand = "\n# swarx-original-command\n"

func InstallAGYContext(opts Options) (Result, error) {
	home, _, _, err := opts.resolve()
	if err != nil {
		return Result{}, err
	}
	path := filepath.Join(home, ".gemini", "antigravity-cli", "settings.json")
	result := Result{Provider: "agy", ConfigPath: path}
	doc, err := readJSONObject(path)
	if err != nil {
		return result, err
	}
	bin, err := resolveBinary(opts)
	if err != nil {
		return result, err
	}
	key := "title"
	block, ok := doc[key].(map[string]any)
	if doc[key] != nil && !ok {
		return result, fmt.Errorf("expected an object for %s in %s", key, path)
	}
	if block["enabled"] == false {
		// A disabled title is intentional. An existing, enabled HUD receives
		// the same state and can forward it without changing its output.
		key = "statusLine"
		block, _ = doc[key].(map[string]any)
		cmd, _ := block["command"].(string)
		if block["enabled"] == false || strings.TrimSpace(cmd) == "" {
			return result, fmt.Errorf("agy session tracking requires an enabled title or a custom statusLine command in %s", path)
		}
	}
	if block == nil {
		block = map[string]any{}
		doc[key] = block
	}
	prev, ok := block["command"].(string)
	if block["command"] != nil && !ok {
		return result, fmt.Errorf("expected a string for %s.command in %s", key, path)
	}
	original := prev
	if strings.HasPrefix(prev, agyMarker) {
		_, original, ok = strings.Cut(prev, originalCommand)
		if !ok {
			return result, fmt.Errorf("cannot recover original agy %s command in %s", key, path)
		}
	}
	quoted := shellQuote(bin)
	next := agyMarker + fmt.Sprintf(`if [ -n "${SWARX_PTY_SESSION_ID-}" ] && [ -n "${SWARX_SOCKET-}" ] && [ -x %[1]s ]; then
  exec %[1]s session agy-title %s
fi`, quoted, shellQuote(original)) + originalCommand + original
	result.Action = "unchanged"
	if prev == next {
		return result, nil
	}
	block["command"] = next
	result.Action = "installed"
	return result, writeJSONObjectAtomic(path, doc)
}
