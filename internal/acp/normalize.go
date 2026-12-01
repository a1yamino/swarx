package acp

import (
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/swarx/internal/protocol"
)

// NormalizeToolCallUpdate extracts trusted, structured tool call parameters
// from an ACP ToolCallUpdate according to the adapter dialect (e.g., agy's
// `CommandLine` vs codex-acp's `command` + `cwd`).
//
// It intentionally ignores natural-language justifications and extracts only
// structured tool metadata, rawInput JSON fields, and locations.
func NormalizeToolCallUpdate(adapterName string, tc sdk.ToolCallUpdate) NormalizedToolCall {
	var (
		name      string
		kind      string
		title     string
		rawInput  json.RawMessage
		locations []sdk.ToolCallLocation
	)
	if v, ok := tc.Name.Value(); ok {
		name = v
	}
	if v, ok := tc.Kind.Value(); ok {
		kind = string(v)
	}
	if v, ok := tc.Title.Value(); ok {
		title = v
	}
	if v, ok := tc.RawInput.Value(); ok && len(v) > 0 {
		rawInput = append(json.RawMessage(nil), v...)
	}
	if v, ok := tc.Locations.Value(); ok {
		locations = v
	}

	return normalizeToolCallFields(adapterName, string(tc.ToolCallId), name, kind, title, rawInput, locations)
}

// NormalizeSessionToolCall extracts trusted parameters from a
// SessionUpdateToolCall notification.
func NormalizeSessionToolCall(adapterName string, tc *sdk.SessionUpdateToolCall) NormalizedToolCall {
	if tc == nil {
		return NormalizedToolCall{}
	}
	var name string
	if tc.Name != nil {
		name = *tc.Name
	}
	var rawInput json.RawMessage
	if len(tc.RawInput) > 0 {
		rawInput = append(json.RawMessage(nil), tc.RawInput...)
	}
	return normalizeToolCallFields(adapterName, string(tc.ToolCallId), name, string(tc.Kind), tc.Title, rawInput, tc.Locations)
}

// NormalizeSessionToolCallUpdate extracts trusted parameters from a
// SessionToolCallUpdate notification.
func NormalizeSessionToolCallUpdate(adapterName string, tc *sdk.SessionToolCallUpdate) NormalizedToolCall {
	if tc == nil {
		return NormalizedToolCall{}
	}
	return NormalizeToolCallUpdate(adapterName, sdk.ToolCallUpdate{
		ToolCallId: tc.ToolCallId,
		Name:       tc.Name,
		Kind:       tc.Kind,
		Title:      tc.Title,
		RawInput:   tc.RawInput,
		Locations:  tc.Locations,
	})
}

func normalizeToolCallFields(
	adapterName string,
	toolCallID string,
	name string,
	kind string,
	title string,
	rawInput json.RawMessage,
	locations []sdk.ToolCallLocation,
) NormalizedToolCall {
	out := NormalizedToolCall{
		ToolCallID: toolCallID,
		ToolName:   strings.TrimSpace(name),
		ToolKind:   strings.TrimSpace(kind),
		Title:      strings.TrimSpace(title),
		RawParams:  rawInput,
	}

	var paths []string
	addPath := func(p string) {
		p = strings.TrimSpace(p)
		if p == "" {
			return
		}
		if !slices.Contains(paths, p) {
			paths = append(paths, p)
		}
	}

	for _, loc := range locations {
		addPath(loc.Path)
	}

	if len(rawInput) > 0 {
		var m map[string]any
		if err := json.Unmarshal(rawInput, &m); err == nil && len(m) > 0 {
			extractCommandAndCwd(strings.ToLower(strings.TrimSpace(adapterName)), m, &out)
			extractPaths(m, addPath)
		}
	}

	out.Paths = paths

	if out.ToolName == "" {
		switch {
		case out.Command != "":
			if out.ToolKind != "" {
				out.ToolName = out.ToolKind
			} else {
				out.ToolName = "shell"
			}
		case out.Title != "" && !strings.ContainsAny(out.Title, "\r\n") && len(out.Title) <= 80:
			out.ToolName = out.Title
		case out.ToolKind != "":
			out.ToolName = out.ToolKind
		default:
			out.ToolName = out.Title
		}
	}

	// Spike 0.1: agy prefixes injected MCP tools as `mcp_<server>_<tool>`.
	if srv := extractMCPServerPrefix(out.ToolName); srv != "" {
		out.MCPServer = srv
	}

	switch {
	case out.Command != "":
		out.CommandOrPath = out.Command
	case len(out.Paths) > 0:
		out.CommandOrPath = out.Paths[0]
	case out.Cwd != "":
		out.CommandOrPath = out.Cwd
	default:
		out.CommandOrPath = out.ToolName
	}

	return out
}

func extractCommandAndCwd(adapter string, m map[string]any, out *NormalizedToolCall) {
	// CWD keys across agy (`Cwd`), codex-acp (`cwd`), and generic drivers.
	for _, key := range []string{"cwd", "Cwd", "workdir", "working_directory", "workingDirectory"} {
		if s, ok := asNonEmptyString(m[key]); ok {
			out.Cwd = s
			break
		}
	}

	// Choose key priority by adapter while still handling cross-driver payloads.
	var cmdKeys []string
	switch adapter {
	case "antigravity", "agy":
		cmdKeys = []string{"CommandLine", "command_line", "commandLine", "command", "cmd"}
	case "codex", "codex-acp":
		cmdKeys = []string{"command", "cmd", "CommandLine", "command_line", "commandLine"}
	default:
		cmdKeys = []string{"command", "CommandLine", "command_line", "commandLine", "cmd"}
	}

	for _, key := range cmdKeys {
		raw, exists := m[key]
		if !exists || raw == nil {
			continue
		}
		if s, ok := asNonEmptyString(raw); ok {
			out.Command = s
			// Check optional sibling `args` array if present.
			if args := asArgvSlice(m["args"]); len(args) > 0 {
				out.CommandArgs = append([]string{s}, args...)
				out.Command = formatCommandArgs(out.CommandArgs)
			}
			return
		}
		if argv := asArgvSlice(raw); len(argv) > 0 {
			out.CommandArgs = argv
			out.Command = formatCommandArgs(argv)
			return
		}
	}

	// Fallback: some drivers nest `parsed_cmd` or `input`.
	if nested, ok := m["input"].(map[string]any); ok {
		extractCommandAndCwd(adapter, nested, out)
	}
}

func extractPaths(m map[string]any, addPath func(string)) {
	singleKeys := []string{
		"path", "Path",
		"file_path", "filePath", "FilePath",
		"target_file", "targetFile", "TargetFile",
		"target_path", "targetPath", "TargetPath",
		"absolute_path", "absolutePath", "AbsolutePath",
		"source_path", "dest_path",
		"directory", "DirectoryPath", "SearchPath",
	}
	for _, k := range singleKeys {
		if s, ok := asNonEmptyString(m[k]); ok {
			addPath(s)
		}
	}
	multiKeys := []string{"paths", "files", "file_paths", "TargetFiles"}
	for _, k := range multiKeys {
		for _, s := range asStringSlice(m[k]) {
			addPath(s)
		}
	}
}

func extractMCPServerPrefix(toolName string) string {
	if strings.HasPrefix(toolName, "mcp__") {
		rest := strings.TrimPrefix(toolName, "mcp__")
		idx := strings.Index(rest, "__")
		if idx <= 0 {
			return ""
		}
		return rest[:idx]
	}
	if !strings.HasPrefix(toolName, "mcp_") {
		return ""
	}
	rest := strings.TrimPrefix(toolName, "mcp_")
	idx := strings.IndexByte(rest, '_')
	if idx <= 0 {
		return ""
	}
	return rest[:idx]
}

// normalizePiPath mirrors Pi 1.5.2's dist/utils/paths.js normalizePath rules:
// normalize Pi's exact UNICODE_SPACES set to ASCII spaces without trimming,
// strip a single leading `@`, and decode local `file://` URLs exactly once
// (rejecting encoded path separators %2f/%2F and non-local hosts to match
// Node's fileURLToPath). Returns ok=false for rejected file:// URLs so callers
// fail closed.
func normalizePiPath(raw string) (string, bool) {
	if raw == "" {
		return "", true
	}
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		switch r {
		case '\u00A0', '\u2000', '\u2001', '\u2002', '\u2003',
			'\u2004', '\u2005', '\u2006', '\u2007', '\u2008', '\u2009',
			'\u200A', '\u202F', '\u205F', '\u3000':
			b.WriteByte(' ')
		default:
			b.WriteRune(r)
		}
	}
	s := b.String()
	s = strings.TrimPrefix(s, "@")
	if strings.HasPrefix(s, "file://") {
		rawAfterScheme := strings.TrimPrefix(s, "file://")
		if slashIdx := strings.IndexByte(rawAfterScheme, '/'); slashIdx >= 0 {
			rawPath := rawAfterScheme[slashIdx:]
			if q := strings.IndexAny(rawPath, "?#"); q >= 0 {
				rawPath = rawPath[:q]
			}
			lowerRaw := strings.ToLower(rawPath)
			if strings.Contains(lowerRaw, "%2f") {
				return "", false
			}
		}
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "file" {
			return "", false
		}
		if u.Host != "" && !strings.EqualFold(u.Host, "localhost") {
			return "", false
		}
		if u.Path == "" {
			return "", false
		}
		// url.Parse already percent-decodes u.Path exactly once (matching fileURLToPath).
		return u.Path, true
	}
	return s, true
}

// NormalizePiToolCall maps a native Pi RPC tool call into NormalizedToolCall
// so Pi tool executions pass through the same Swarx policy/audit pipeline as
// ACP drivers.
func NormalizePiToolCall(toolCallID, toolName string, input map[string]any, cwd string) NormalizedToolCall {
	norm, _ := normalizePiToolCallStrict(toolCallID, toolName, input, cwd)
	return norm
}

func normalizePiToolCallStrict(toolCallID, toolName string, input map[string]any, cwd string) (NormalizedToolCall, bool) {
	normCwd, cwdOK := normalizePiPath(cwd)
	out := NormalizedToolCall{
		ToolCallID: strings.TrimSpace(toolCallID),
		ToolName:   strings.TrimSpace(toolName),
		Cwd:        normCwd,
	}
	valid := cwdOK
	if len(input) > 0 {
		if raw, err := json.Marshal(input); err == nil {
			out.RawParams = raw
		}
	}

	lower := strings.ToLower(out.ToolName)
	seenPaths := make(map[string]bool)
	addPath := func(p string) {
		np, ok := normalizePiPath(p)
		if !ok {
			valid = false
			return
		}
		if np == "" || seenPaths[np] {
			return
		}
		seenPaths[np] = true
		out.Paths = append(out.Paths, np)
	}

	if server := extractMCPServerPrefix(out.ToolName); server != "" {
		out.MCPServer = server
		out.ToolKind = "mcp"
	} else {
		switch lower {
		case "bash", "powershell":
			out.ToolKind = "execute"
			extractCommandAndCwd(protocol.AgentPi, input, &out)
		case "read":
			out.ToolKind = "read"
			extractPaths(input, addPath)
		case "edit", "write":
			out.ToolKind = lower
			extractPaths(input, addPath)
		case "grep", "find", "ls":
			out.ToolKind = "search"
			extractPaths(input, addPath)
			if len(out.Paths) == 0 && out.Cwd != "" {
				addPath(out.Cwd)
			}
		case "list_mcp_resources", "list_mcp_resource_templates", "read_mcp_resource":
			out.ToolKind = "mcp"
			if srv, ok := asNonEmptyString(input["server"]); ok {
				out.MCPServer = srv
			} else {
				out.MCPServer = "__mcp_resource__"
			}
		case "codemode":
			out.ToolKind = "execute"
			if code, ok := asNonEmptyString(input["code"]); ok {
				out.Command = code
			}
		default:
			extractCommandAndCwd(protocol.AgentPi, input, &out)
			extractPaths(input, addPath)
		}
	}

	if out.Command != "" {
		out.CommandOrPath = out.Command
	} else if len(out.Paths) > 0 {
		out.CommandOrPath = out.Paths[0]
	} else {
		out.CommandOrPath = out.ToolName
	}
	return out, valid
}

func asNonEmptyString(v any) (string, bool) {
	s, ok := v.(string)
	if !ok {
		return "", false
	}
	s = strings.TrimSpace(s)
	return s, s != ""
}

func asArgvSlice(v any) []string {
	switch tv := v.(type) {
	case []string:
		if len(tv) == 0 {
			return nil
		}
		out := make([]string, len(tv))
		copy(out, tv)
		return out
	case []any:
		if len(tv) == 0 {
			return nil
		}
		out := make([]string, 0, len(tv))
		for _, item := range tv {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func asStringSlice(v any) []string {
	switch tv := v.(type) {
	case []string:
		out := make([]string, 0, len(tv))
		for _, s := range tv {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(tv))
		for _, item := range tv {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return nil
	}
}

func formatCommandArgs(argv []string) string {
	parts := make([]string, 0, len(argv))
	for _, arg := range argv {
		parts = append(parts, shellQuoteArg(arg))
	}
	return strings.Join(parts, " ")
}

// shellQuoteArg renders a single argv element using POSIX-safe single-quoting
// whenever it is empty or contains whitespace or any shell metacharacter.
// Inside single quotes, every character (including `\`, `"`, `$`, `` ` ``, `;`)
// is literal; embedded single quotes are represented as `'\”`.
func shellQuoteArg(arg string) string {
	if arg == "" {
		return "''"
	}
	if !needsShellQuote(arg) {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

func needsShellQuote(s string) bool {
	for _, r := range s {
		if !isSafeShellWordRune(r) {
			return true
		}
	}
	return false
}

func isSafeShellWordRune(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	switch r {
	case '_', '-', '.', '/', ':', '@', '+', '=', ',', '%':
		return true
	default:
		return false
	}
}
