package acp

import (
	"fmt"
	"os/exec"
	"strings"

	sdk "github.com/coder/acp-go-sdk"

	"github.com/a1yamino/open-swarm/internal/protocol"
)

// LookPathFunc abstracts exec.LookPath for deterministic testing without
// mutating process PATH or invoking external CLIs.
type LookPathFunc func(file string) (string, error)

// CommandSpec is the resolved executable invocation for an ACP server.
type CommandSpec struct {
	Binary      string            `json:"binary"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	ViaFallback bool              `json:"via_fallback,omitempty"`
}

// Adapter captures driver-specific command resolution, config option IDs, and
// trusted ToolCall parameter normalization for an ACP server.
type Adapter interface {
	Name() string
	Aliases() []string
	ModelConfigID() string
	ThoughtConfigID() string
	ResolveCommand(lookPath LookPathFunc) (CommandSpec, error)
	NormalizeToolCall(tc sdk.ToolCallUpdate) NormalizedToolCall
}

// AntigravityOptions customizes the built-in Antigravity (`agy acp`) adapter.
type AntigravityOptions struct {
	Binary            string // defaults to "agy"
	Sandbox           string // optional --sandbox value
	ProcessPerSession bool   // optional --process-per-session flag
	ExtraArgs         []string
}

// AntigravityAdapter drives the official `agy acp --stdio` ACP server.
type AntigravityAdapter struct {
	opts AntigravityOptions
}

// NewAntigravityAdapter creates the built-in Antigravity ACP adapter.
func NewAntigravityAdapter(opts AntigravityOptions) *AntigravityAdapter {
	return &AntigravityAdapter{opts: opts}
}

func (a *AntigravityAdapter) Name() string            { return "antigravity" }
func (a *AntigravityAdapter) Aliases() []string       { return []string{protocol.AgentAntigravity} }
func (a *AntigravityAdapter) ModelConfigID() string   { return "model" }
func (a *AntigravityAdapter) ThoughtConfigID() string { return "thought_level" }

func (a *AntigravityAdapter) ResolveCommand(lookPath LookPathFunc) (CommandSpec, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	bin := strings.TrimSpace(a.opts.Binary)
	if bin == "" {
		bin = protocol.AgentAntigravity
	}
	resolved, err := lookPath(bin)
	if err != nil {
		return CommandSpec{}, protocol.WrapError(protocol.ErrDriverUnavailable, fmt.Sprintf("antigravity CLI %q not found in PATH", bin), err)
	}
	args := []string{"acp", "--stdio"}
	if s := strings.TrimSpace(a.opts.Sandbox); s != "" {
		args = append(args, "--sandbox", s)
	}
	if a.opts.ProcessPerSession {
		args = append(args, "--process-per-session")
	}
	args = append(args, a.opts.ExtraArgs...)
	return CommandSpec{Binary: resolved, Args: args}, nil
}

func (a *AntigravityAdapter) NormalizeToolCall(tc sdk.ToolCallUpdate) NormalizedToolCall {
	return NormalizeToolCallUpdate(a.Name(), tc)
}

// CodexOptions customizes the built-in Codex (`codex-acp`) adapter.
type CodexOptions struct {
	Binary          string // defaults to "codex-acp"
	NPXBinary       string // defaults to "npx"
	FallbackPackage string // defaults to "@agentclientprotocol/codex-acp"
	ExtraArgs       []string
}

// CodexAdapter drives `codex-acp` on PATH first, automatically falling back to
// `npx -y --package=@agentclientprotocol/codex-acp -- codex-acp` when missing.
type CodexAdapter struct {
	opts CodexOptions
}

// NewCodexAdapter creates the built-in Codex ACP adapter.
func NewCodexAdapter(opts CodexOptions) *CodexAdapter {
	return &CodexAdapter{opts: opts}
}

func (c *CodexAdapter) Name() string            { return protocol.AgentCodex }
func (c *CodexAdapter) Aliases() []string       { return []string{"codex-acp"} }
func (c *CodexAdapter) ModelConfigID() string   { return "model" }
func (c *CodexAdapter) ThoughtConfigID() string { return "reasoning_effort" }

func (c *CodexAdapter) ResolveCommand(lookPath LookPathFunc) (CommandSpec, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	bin := strings.TrimSpace(c.opts.Binary)
	if bin == "" {
		bin = "codex-acp"
	}
	if resolved, err := lookPath(bin); err == nil {
		args := append([]string(nil), c.opts.ExtraArgs...)
		return CommandSpec{
			Binary:      resolved,
			Args:        args,
			ViaFallback: false,
		}, nil
	}

	npxBin := strings.TrimSpace(c.opts.NPXBinary)
	if npxBin == "" {
		npxBin = "npx"
	}
	npxPath, err := lookPath(npxBin)
	if err != nil {
		return CommandSpec{}, protocol.WrapError(
			protocol.ErrDriverUnavailable,
			"neither codex-acp nor npx found in PATH",
			err,
		)
	}
	pkg := strings.TrimSpace(c.opts.FallbackPackage)
	if pkg == "" {
		pkg = "@agentclientprotocol/codex-acp"
	}
	args := []string{"-y", "--package=" + pkg, "--", "codex-acp"}
	args = append(args, c.opts.ExtraArgs...)
	return CommandSpec{
		Binary:      npxPath,
		Args:        args,
		ViaFallback: true,
	}, nil
}

func (c *CodexAdapter) NormalizeToolCall(tc sdk.ToolCallUpdate) NormalizedToolCall {
	return NormalizeToolCallUpdate(c.Name(), tc)
}

// CustomAdapterConfig defines an extension point for user-configured ACP
// servers (such as pi-acp, claude-code-acp, or local test servers).
type CustomAdapterConfig struct {
	Name            string
	Aliases         []string
	Binary          string
	Args            []string
	Env             map[string]string
	ModelConfigID   string
	ThoughtConfigID string
	NormalizeFunc   func(tc sdk.ToolCallUpdate) NormalizedToolCall
}

// CustomAdapter adapts any configurable ACP server binary.
type CustomAdapter struct {
	cfg CustomAdapterConfig
}

// NewCustomAdapter creates an extensible ACP adapter from CustomAdapterConfig.
func NewCustomAdapter(cfg CustomAdapterConfig) *CustomAdapter {
	return &CustomAdapter{cfg: cfg}
}

func (a *CustomAdapter) Name() string      { return strings.TrimSpace(a.cfg.Name) }
func (a *CustomAdapter) Aliases() []string { return append([]string(nil), a.cfg.Aliases...) }
func (a *CustomAdapter) ModelConfigID() string {
	if strings.TrimSpace(a.cfg.ModelConfigID) != "" {
		return strings.TrimSpace(a.cfg.ModelConfigID)
	}
	return "model"
}
func (a *CustomAdapter) ThoughtConfigID() string {
	if strings.TrimSpace(a.cfg.ThoughtConfigID) != "" {
		return strings.TrimSpace(a.cfg.ThoughtConfigID)
	}
	return "thought_level"
}

func (a *CustomAdapter) ResolveCommand(lookPath LookPathFunc) (CommandSpec, error) {
	if lookPath == nil {
		lookPath = exec.LookPath
	}
	bin := strings.TrimSpace(a.cfg.Binary)
	if bin == "" {
		return CommandSpec{}, protocol.Errorf(protocol.ErrDriverUnavailable, "custom adapter %q has no binary configured", a.Name())
	}
	resolved, err := lookPath(bin)
	if err != nil {
		return CommandSpec{}, protocol.WrapError(protocol.ErrDriverUnavailable, fmt.Sprintf("custom adapter %q binary %q not found", a.Name(), bin), err)
	}
	return CommandSpec{
		Binary: resolved,
		Args:   append([]string(nil), a.cfg.Args...),
		Env:    cloneStringMap(a.cfg.Env),
	}, nil
}

func (a *CustomAdapter) NormalizeToolCall(tc sdk.ToolCallUpdate) NormalizedToolCall {
	if a.cfg.NormalizeFunc != nil {
		return a.cfg.NormalizeFunc(tc)
	}
	return NormalizeToolCallUpdate(a.Name(), tc)
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}
