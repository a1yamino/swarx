package acp

import (
	"cmp"
	"encoding/json"
	"net/url"
	"slices"
	"strings"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/stillpluto/swarx/internal/protocol"
)

var (
	cwdKeys         = []string{"cwd", "Cwd", "workdir", "working_directory", "workingDirectory"}
	defaultCmdKeys  = []string{"command", "CommandLine", "command_line", "commandLine", "cmd"}
	adapterCmdKeys  = map[string][]string{
		"antigravity": {"CommandLine", "command_line", "commandLine", "command", "cmd"},
		"agy":         {"CommandLine", "command_line", "commandLine", "command", "cmd"},
		"codex":       {"command", "cmd", "CommandLine", "command_line", "commandLine"},
		"codex-acp":   {"command", "cmd", "CommandLine", "command_line", "commandLine"},
	}
	singlePathKeys = []string{
		"path", "Path", "file_path", "filePath", "FilePath",
		"target_file", "targetFile", "TargetFile", "target_path", "targetPath", "TargetPath",
		"absolute_path", "absolutePath", "AbsolutePath", "source_path", "dest_path",
		"directory", "DirectoryPath", "SearchPath",
	}
	multiPathKeys = []string{"paths", "files", "file_paths", "TargetFiles"}
)

// NormalizeToolCallUpdate extracts trusted, structured tool call parameters
// from an ACP ToolCallUpdate according to the adapter dialect (e.g., agy's
// `CommandLine` vs codex-acp's `command` + `cwd`).
//
// It intentionally ignores natural-language justifications and extracts only
// structured tool metadata, rawInput JSON fields, and locations.
func NormalizeToolCallUpdate(adapterName string, tc sdk.ToolCallUpdate) NormalizedToolCall {
	name, _ := tc.Name.Value()
	kind, _ := tc.Kind.Value()
	title, _ := tc.Title.Value()
	raw, _ := tc.RawInput.Value()
	locations, _ := tc.Locations.Value()
	return normalizeToolCallFields(adapterName, string(tc.ToolCallId), name, string(kind), title,
		slices.Clone(raw), locations)
}

func normalizeToolCallFields(
	adapterName, toolCallID, name, kind, title string,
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

	addPath := func(p string) {
		if p = strings.TrimSpace(p); p != "" && !slices.Contains(out.Paths, p) {
			out.Paths = append(out.Paths, p)
		}
	}
	for _, loc := range locations {
		addPath(loc.Path)
	}
	if len(rawInput) > 0 {
		var m map[string]any
		if json.Unmarshal(rawInput, &m) == nil && len(m) > 0 {
			extractCommandAndCwd(strings.ToLower(strings.TrimSpace(adapterName)), m, &out)
			extractPaths(m, addPath)
		}
	}

	if out.ToolName == "" {
		switch {
		case out.Command != "":
			out.ToolName = cmp.Or(out.ToolKind, "shell")
		case out.Title != "" && !strings.ContainsAny(out.Title, "\r\n") && len(out.Title) <= 80:
			out.ToolName = out.Title
		default:
			out.ToolName = cmp.Or(out.ToolKind, out.Title)
		}
	}

	// Spike 0.1: agy prefixes injected MCP tools as `mcp_<server>_<tool>`.
	out.MCPServer = extractMCPServerPrefix(out.ToolName)
	out.CommandOrPath = resolveCommandOrPath(&out, true)
	return out
}

func resolveCommandOrPath(out *NormalizedToolCall, includeCwd bool) string {
	var firstPath, cwd string
	if len(out.Paths) > 0 {
		firstPath = out.Paths[0]
	}
	if includeCwd {
		cwd = out.Cwd
	}
	return cmp.Or(out.Command, firstPath, cwd, out.ToolName)
}

func extractCommandAndCwd(adapter string, m map[string]any, out *NormalizedToolCall) {
	// CWD keys across agy (`Cwd`), codex-acp (`cwd`), and generic drivers.
	for _, key := range cwdKeys {
		if s, ok := asNonEmptyString(m[key]); ok {
			out.Cwd = s
			break
		}
	}

	cmdKeys := adapterCmdKeys[adapter]
	if cmdKeys == nil {
		cmdKeys = defaultCmdKeys
	}
	for _, key := range cmdKeys {
		raw := m[key]
		if raw == nil {
			continue
		}
		if s, ok := asNonEmptyString(raw); ok {
			out.Command = s
			if args := stringItems(m["args"]); len(args) > 0 {
				out.CommandArgs = append([]string{s}, args...)
				out.Command = formatCommandArgs(out.CommandArgs)
			}
			return
		}
		if argv := stringItems(raw); len(argv) > 0 {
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
	for _, k := range singlePathKeys {
		if s, ok := asNonEmptyString(m[k]); ok {
			addPath(s)
		}
	}
	for _, k := range multiPathKeys {
		for _, s := range stringItems(m[k]) {
			addPath(s)
		}
	}
}

func extractMCPServerPrefix(toolName string) string {
	rest, ok := strings.CutPrefix(toolName, "mcp_")
	if !ok {
		return ""
	}
	separator := "_"
	if after, double := strings.CutPrefix(rest, "_"); double {
		rest, separator = after, "__"
	}
	if server, _, found := strings.Cut(rest, separator); found {
		return server
	}
	return ""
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
	s := strings.Map(func(r rune) rune {
		switch r {
		case '\u00A0', '\u2000', '\u2001', '\u2002', '\u2003',
			'\u2004', '\u2005', '\u2006', '\u2007', '\u2008', '\u2009',
			'\u200A', '\u202F', '\u205F', '\u3000':
			return ' '
		default:
			return r
		}
	}, raw)
	s = strings.TrimPrefix(s, "@")
	if after, isFile := strings.CutPrefix(s, "file://"); isFile {
		if slashIdx := strings.IndexByte(after, '/'); slashIdx >= 0 {
			rawPath := after[slashIdx:]
			if q := strings.IndexAny(rawPath, "?#"); q >= 0 {
				rawPath = rawPath[:q]
			}
			if strings.Contains(strings.ToLower(rawPath), "%2f") {
				return "", false
			}
		}
		u, err := url.Parse(s)
		if err != nil || u.Scheme != "file" || u.Path == "" || (u.Host != "" && !strings.EqualFold(u.Host, "localhost")) {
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
	normCwd, valid := normalizePiPath(cwd)
	out := NormalizedToolCall{
		ToolCallID: strings.TrimSpace(toolCallID),
		ToolName:   strings.TrimSpace(toolName),
		Cwd:        normCwd,
	}
	if len(input) > 0 {
		if raw, err := json.Marshal(input); err == nil {
			out.RawParams = raw
		}
	}

	addPath := func(p string) {
		np, ok := normalizePiPath(p)
		if !ok {
			valid = false
			return
		}
		if np != "" && !slices.Contains(out.Paths, np) {
			out.Paths = append(out.Paths, np)
		}
	}

	if server := extractMCPServerPrefix(out.ToolName); server != "" {
		out.MCPServer = server
		out.ToolKind = "mcp"
	} else {
		switch lower := strings.ToLower(out.ToolName); lower {
		case "bash", "powershell":
			out.ToolKind = "execute"
			extractCommandAndCwd(protocol.AgentPi, input, &out)
		case "read", "edit", "write":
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
			srv, _ := asNonEmptyString(input["server"])
			out.MCPServer = cmp.Or(srv, "__mcp_resource__")
		case "codemode":
			out.ToolKind = "execute"
			out.Command, _ = asNonEmptyString(input["code"])
		default:
			extractCommandAndCwd(protocol.AgentPi, input, &out)
			extractPaths(input, addPath)
		}
	}

	out.CommandOrPath = resolveCommandOrPath(&out, false)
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

// stringItems preserves empty arguments and ignores non-string JSON values.
// The returned slice can be kept by the caller independently of the input.
func stringItems(v any) []string {
	switch items := v.(type) {
	case []string:
		return slices.Clone(items)
	case []any:
		var out []string
		for _, item := range items {
			if value, ok := item.(string); ok {
				out = append(out, value)
			}
		}
		return out
	default:
		return nil
	}
}

func formatCommandArgs(argv []string) string {
	parts := make([]string, len(argv))
	for i, arg := range argv {
		parts[i] = shellQuoteArg(arg)
	}
	return strings.Join(parts, " ")
}

// shellQuoteArg renders a single argv element using POSIX-safe single-quoting
// whenever it is empty or contains whitespace or any shell metacharacter.
// Inside single quotes, every character (including `\`, `"`, `$`, “ ` “, `;`)
// is literal; embedded single quotes are represented as `'\''`.
func shellQuoteArg(arg string) string {
	if arg == "" {
		return "''"
	}
	if strings.IndexFunc(arg, func(r rune) bool { return !isSafeShellWordRune(r) }) < 0 {
		return arg
	}
	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

func isSafeShellWordRune(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	return strings.ContainsRune("_-./:@+=,%", r)
}
