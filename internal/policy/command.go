package policy

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

const maxShellEvalDepth = 8

type shellSegment struct {
	args         []string
	redirects    []string
	pipedToShell bool
}

// isSingleCleanCommand reports whether cmd is a single shell command with no
// compound operators, pipes, redirections, subshell substitutions, or
// catastrophic patterns. Used to prevent policy.yaml `allow` command_prefix /
// command_pattern rules from being bypassed via `cmd && evil` or `cmd > /etc`.
func isSingleCleanCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || strings.Contains(cmd, ":(){") || strings.Contains(cmd, "--no-preserve-root") {
		return false
	}
	segments, hasSubshell, parseErr := parseShellSegments(cmd)
	if parseErr != nil || hasSubshell || len(segments) != 1 {
		return false
	}
	if len(segments[0].redirects) > 0 || segments[0].pipedToShell {
		return false
	}
	return true
}

// evaluateBaselineCommand implements the Option A default baseline for shell
// commands:
//   - Local test/build/lint commands, read-only git, and read-only inspection
//     confined to workspace/worktree => allow
//   - Credential dir access, symlink loops, broad/outside-workspace `rm -rf`,
//     `git push -f`, pipe-to-shell, or catastrophic system commands => deny
//     (non-delegable; never bypassed by always_allow)
//   - `git push`, in-workspace `rm -rf`, out-of-workspace path arguments,
//     subshells, unsafe git/go flags, and unknown/mutating commands => ask
func (e *Engine) evaluateBaselineCommand(cmd string, baseDir string, allowedRoots []string) Evaluation {
	return e.evaluateBaselineCommandDepth(cmd, baseDir, allowedRoots, 0)
}

func (e *Engine) evaluateBaselineCommandDepth(cmd string, baseDir string, allowedRoots []string, depth int) Evaluation {
	if depth > maxShellEvalDepth {
		return baselineDeny("shell-recursion-limit", "nested shell command evaluation exceeded maximum depth")
	}

	cmd = strings.TrimSpace(cmd)
	// Quick detection of fork bomb or catastrophic raw patterns.
	if strings.Contains(cmd, ":(){") || strings.Contains(cmd, "--no-preserve-root") {
		return baselineDeny("dangerous-command", "catastrophic shell pattern denied by default baseline")
	}

	segments, hasSubshell, parseErr := parseShellSegments(cmd)
	if parseErr != nil {
		return baselineAsk("unparseable-command", fmt.Sprintf("could not safely parse command: %v", parseErr))
	}
	if len(segments) == 0 {
		return baselineAsk("empty-command", "empty shell command requires confirmation")
	}

	// Evaluate every segment and combine using strictest verdict: deny > ask > allow.
	var combined Evaluation
	for _, seg := range segments {
		combined = strictestEvaluation(combined, e.evaluateSingleSegment(seg, baseDir, allowedRoots, depth))
		if combined.Verdict == protocol.VerdictDeny {
			return combined
		}
	}

	if hasSubshell && combined.Verdict == protocol.VerdictAllow {
		combined = baselineAsk("shell-substitution", "command uses shell substitution ($(...) or backticks)")
	}

	// Also ensure the command's working directory itself is inside workspace/worktree.
	if baseDir != "" && len(allowedRoots) > 0 {
		resolvedCwd, err := ResolvePath(baseDir, "/", e.homeDir)
		if err != nil {
			return baselineDeny("unresolvable-cwd", fmt.Sprintf("cannot resolve command cwd %q: %v", baseDir, err))
		}
		if cred, label := isCredentialPath(resolvedCwd, e.homeDir); cred {
			return baselineDeny("credential-dir", fmt.Sprintf("command cwd targets credential directory %s", label)).withPath(resolvedCwd)
		}
		if combined.Verdict == protocol.VerdictAllow && !isWithinAnyRoot(resolvedCwd, allowedRoots) {
			return baselineAsk("out-of-workspace-cwd", fmt.Sprintf("command cwd %q is outside workspace/worktree", resolvedCwd)).withPath(resolvedCwd)
		}
	}

	return combined
}

func (e *Engine) evaluateSingleSegment(seg shellSegment, baseDir string, allowedRoots []string, depth int) Evaluation {
	if seg.pipedToShell {
		return baselineDeny("pipe-to-shell", "piping remote or generated output directly to a shell is denied")
	}

	// Accumulate non-allow verdicts across ALL checks and return early ONLY on
	// VerdictDeny, so a delegable VerdictAsk (e.g. `> /tmp/out`) can NEVER mask
	// a hard VerdictDeny (e.g. `cat ~/.ssh/id_rsa > /tmp/out`).
	var accum Evaluation

	// 1) Check ALL redirection targets (e.g. `echo x > /tmp/out 2> ~/.ssh/authorized_keys`).
	for _, redir := range seg.redirects {
		if redir == "" || redir == "/dev/null" {
			continue
		}
		if accum.merge(e.checkCommandPathArg(redir, baseDir, allowedRoots, true)) {
			return accum
		}
	}

	// 2) Strip leading VAR=VALUE assignments and transparent wrappers
	// (`env`, `command`, `nohup`, `exec`, `time`).
	args, wrapper := e.unwrapCommandWrappers(seg.args, baseDir, allowedRoots)
	if accum.merge(wrapper) {
		return accum
	}
	if len(args) == 0 {
		if accum.Verdict != "" {
			return accum
		}
		return baselineAllow("env-assignment", "environment assignment only")
	}

	// 3) Scan ALL tokens for credential directory references or symlink loops
	// regardless of command!
	for _, arg := range args {
		if ev, bad := e.checkArgForCredentialOrLoop(arg, baseDir); bad {
			return ev
		}
	}

	bin := filepath.Base(args[0])
	rest := args[1:]

	// 4) Hard-denied dangerous binaries.
	if isHardDeniedBinary(bin, rest) {
		return baselineDeny("dangerous-command", fmt.Sprintf("dangerous command %q denied by default baseline", bin))
	}

	// 5) Shell wrappers (`sh -c`, `bash -lc`, `zsh -lc`, etc.): recursively
	// evaluate the inner command string so hard-denied commands cannot hide
	// behind a shell wrapper (and safe `zsh -lc "go test ./..."` works cleanly).
	if isShellBinary(bin) {
		if innerCmd, hasDashC, safeFlags := extractShellDashC(rest); hasDashC {
			innerEv := e.evaluateBaselineCommandDepth(innerCmd, baseDir, allowedRoots, depth+1)
			if innerEv.Verdict == protocol.VerdictDeny {
				return innerEv
			}
			if !safeFlags && innerEv.Verdict == protocol.VerdictAllow {
				innerEv = baselineAsk("shell-wrapper", fmt.Sprintf("shell wrapper %q uses non-standard flags", bin))
			}
			accum.merge(innerEv)
			return accum
		}
		accum.merge(baselineAsk("unknown-command", fmt.Sprintf("shell command %q requires confirmation", bin)))
		return accum
	}

	// 6) rm handling (broad/outside recursive rm => deny; scoped in-workspace rm => ask).
	if bin == "rm" {
		accum.merge(e.evaluateRM(rest, baseDir, allowedRoots))
		return accum
	}

	// 7) git handling (read-only => allow; force push => deny; push/write/unsafe flags => ask).
	if bin == "git" {
		accum.merge(e.evaluateGit(rest, baseDir, allowedRoots))
		return accum
	}

	// 8) go handling (check -exec / -toolexec / env -w before local-test-build allow).
	if bin == "go" {
		if ev, handled := e.evaluateGo(rest, baseDir, allowedRoots, depth); handled {
			accum.merge(ev)
			return accum
		}
	}

	// 9) Local test / build / lint / format commands (must stay inside workspace).
	if isLocalTestBuildCommand(bin, rest) {
		if ev := e.checkArgsContainment(rest, baseDir, allowedRoots); ev.Verdict != "" {
			accum.merge(ev)
			return accum
		}
		accum.merge(baselineAllow("local-test-build", fmt.Sprintf("local build/test command %q allowed by Option A baseline", bin)))
		return accum
	}

	// 10) Read-only filesystem inspection inside workspace/worktree.
	if isReadOnlyInspectCommand(bin, rest) {
		if ev := e.checkArgsContainment(rest, baseDir, allowedRoots); ev.Verdict != "" {
			accum.merge(ev)
			return accum
		}
		accum.merge(baselineAllow("readonly-inspect", fmt.Sprintf("read-only workspace command %q allowed by Option A baseline", bin)))
		return accum
	}

	// 11) Everything else defaults to ask.
	accum.merge(baselineAsk("unknown-command", fmt.Sprintf("command %q requires confirmation under Option A baseline", bin)))
	return accum
}

func (e *Engine) unwrapCommandWrappers(args []string, baseDir string, allowedRoots []string) ([]string, Evaluation) {
	cur := args
	var accum Evaluation

	for len(cur) > 0 {
		cur = stripEnvAssignments(cur)
		if len(cur) == 0 {
			break
		}
		bin := filepath.Base(cur[0])
		switch bin {
		case "env":
			i := 1
			for i < len(cur) {
				a := cur[i]
				if a == "--" {
					i++
					break
				}
				if a == "-i" || a == "-" || a == "-0" || a == "--ignore-environment" || a == "--null" {
					i++
					continue
				}
				if (a == "-u" || a == "--unset") && i+1 < len(cur) {
					i += 2
					continue
				}
				if strings.HasPrefix(a, "--unset=") {
					i++
					continue
				}
				if (a == "-C" || a == "--chdir") && i+1 < len(cur) {
					if accum.merge(e.checkCommandPathArg(cur[i+1], baseDir, allowedRoots, false)) {
						return nil, accum
					}
					i += 2
					continue
				}
				if strings.HasPrefix(a, "--chdir=") {
					val := strings.TrimPrefix(a, "--chdir=")
					if accum.merge(e.checkCommandPathArg(val, baseDir, allowedRoots, false)) {
						return nil, accum
					}
					i++
					continue
				}
				if strings.HasPrefix(a, "-") {
					// Unknown env flag (e.g. -S) cannot be auto-allowed, but keep scanning.
					accum.merge(baselineAsk("env-flag", fmt.Sprintf("env flag %q requires confirmation", a)))
					i++
					continue
				}
				if isEnvAssignment(a) {
					i++
					continue
				}
				break
			}
			cur = cur[i:]
		case "command":
			i := 1
			isLookup := false
			for i < len(cur) {
				a := cur[i]
				if a == "--" {
					i++
					break
				}
				if a == "-v" || a == "-V" {
					isLookup = true
					i++
					continue
				}
				if a == "-p" {
					i++
					continue
				}
				break
			}
			if isLookup {
				// `command -v foo` is a read-only lookup, stop unwrapping.
				return cur, accum
			}
			cur = cur[i:]
		case "nohup", "exec", "time":
			if bin == "exec" {
				accum.merge(baselineAsk("exec-wrapper", "exec wrapper requires confirmation"))
			}
			cur = cur[1:]
		default:
			return cur, accum
		}
	}
	return cur, accum
}

func isShellBinary(bin string) bool {
	switch bin {
	case "sh", "bash", "zsh", "dash", "ksh":
		return true
	default:
		return false
	}
}

func extractShellDashC(args []string) (innerCmd string, hasDashC bool, safeFlags bool) {
	safeFlags = true
	i := 0
	for i < len(args) {
		a := args[i]
		if a == "--" {
			return "", false, safeFlags
		}
		if a == "-c" || a == "--command" {
			if i+1 < len(args) {
				return args[i+1], true, safeFlags
			}
			return "", false, false
		}
		if a == "-o" || a == "+o" {
			if i+1 < len(args) {
				opt := args[i+1]
				if opt != "pipefail" && opt != "errexit" && opt != "nounset" && opt != "noglob" {
					safeFlags = false
				}
				i += 2
				continue
			}
			return "", false, false
		}
		if strings.HasPrefix(a, "--") {
			switch a {
			case "--login", "--noprofile", "--norc", "--posix":
				i++
				continue
			default:
				safeFlags = false
				i++
				continue
			}
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			flags := a[1:]
			foundC := false
			for _, r := range flags {
				switch r {
				case 'c':
					foundC = true
				case 'l', 'e', 'u', 'x', 'f', 'p', 's':
					// standard shell flags
				default:
					safeFlags = false
				}
			}
			if foundC {
				if i+1 < len(args) {
					return args[i+1], true, safeFlags
				}
				return "", false, false
			}
			i++
			continue
		}
		// Hit positional script filename before any -c flag.
		return "", false, safeFlags
	}
	return "", false, safeFlags
}

func (e *Engine) evaluateGo(args []string, baseDir string, allowedRoots []string, depth int) (Evaluation, bool) {
	if len(args) == 0 {
		return Evaluation{}, false
	}
	sub := args[0]
	subArgs := args[1:]

	// `go env -w` / `go env -u` mutate global Go configuration!
	if sub == "env" {
		for _, a := range subArgs {
			if a == "-w" || a == "-u" || strings.HasPrefix(a, "-w=") || strings.HasPrefix(a, "-u=") {
				return baselineAsk("go-env-write", fmt.Sprintf("go env %s modifies Go configuration and requires confirmation", a)), true
			}
		}
	}

	// `go test -exec=...` and `go build -toolexec=...` execute arbitrary programs!
	for i, a := range subArgs {
		flag, execVal, attached := strings.Cut(a, "=")
		switch flag {
		case "-exec", "--exec", "-toolexec", "--toolexec":
			if !attached && i+1 < len(subArgs) {
				execVal = subArgs[i+1]
			}
		default:
			continue
		}
		if strings.TrimSpace(execVal) != "" {
			inner := e.evaluateBaselineCommandDepth(execVal, baseDir, allowedRoots, depth+1)
			if inner.Verdict == protocol.VerdictDeny {
				return inner, true
			}
		}
		return baselineAsk("go-exec-flag", fmt.Sprintf("go %s with %s executes an external program and requires confirmation", sub, a)), true
	}

	return Evaluation{}, false
}

func (e *Engine) evaluateRM(args []string, baseDir string, allowedRoots []string) Evaluation {
	recursive := false
	var targets []string
	afterDoubleDash := false

	for _, a := range args {
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") {
			if a == "--recursive" || a == "-r" || a == "-R" {
				recursive = true
			} else if !strings.HasPrefix(a, "--") && (strings.ContainsRune(a, 'r') || strings.ContainsRune(a, 'R')) {
				recursive = true
			}
			if a == "--no-preserve-root" {
				return baselineDeny("destructive-rm", "rm --no-preserve-root is denied")
			}
			continue
		}
		targets = append(targets, a)
	}

	var accum Evaluation

	for _, target := range targets {
		raw := strings.TrimSpace(target)
		if raw == "/" || raw == "/*" || raw == "~" || raw == "~/" || raw == "$HOME" || raw == "${HOME}" || raw == ".." || strings.HasPrefix(raw, "../") || raw == "." || raw == "./" || raw == "*" {
			if recursive || raw == "/" || raw == "/*" || raw == "~" || raw == "$HOME" {
				return baselineDeny("destructive-rm", fmt.Sprintf("broad destructive rm target %q is denied", raw))
			}
		}

		resolved, err := ResolvePath(raw, baseDir, e.homeDir)
		if err != nil {
			return baselineDeny("destructive-rm", fmt.Sprintf("unresolvable rm target %q: %v", raw, err))
		}
		if cred, label := isCredentialPath(resolved, e.homeDir); cred {
			return baselineDeny("credential-dir", fmt.Sprintf("rm targets credential path %s", label)).withPath(resolved)
		}
		if recursive && len(allowedRoots) > 0 && !isStrictlyInsideAnyRoot(resolved, allowedRoots) {
			return baselineDeny("destructive-rm", fmt.Sprintf("recursive rm targeting workspace root or outside path %q is denied", resolved)).withPath(resolved)
		}
		if !recursive && len(allowedRoots) > 0 && !isWithinAnyRoot(resolved, allowedRoots) {
			accum.merge(baselineAsk("out-of-workspace-path", fmt.Sprintf("rm targets path %q outside workspace", resolved)).withPath(resolved))
		}
	}

	if accum.Verdict != "" {
		return accum
	}
	if recursive {
		return baselineAsk("rm-recursive", "recursive rm inside workspace requires confirmation")
	}
	return baselineAsk("rm-file", "rm requires confirmation under Option A baseline")
}

func (e *Engine) evaluateGit(args []string, baseDir string, allowedRoots []string) Evaluation {
	// Accumulate non-allow global flag findings and return early ONLY on
	// VerdictDeny so `git -C /tmp push --force` still hits VerdictDeny.
	var accum Evaluation

	i := 0
	for i < len(args) {
		a := args[i]
		if a == "-C" && i+1 < len(args) {
			if accum.merge(e.checkCommandPathArg(args[i+1], baseDir, allowedRoots, false)) {
				return accum
			}
			i += 2
			continue
		}
		if strings.HasPrefix(a, "-C") && len(a) > 2 {
			if accum.merge(e.checkCommandPathArg(a[2:], baseDir, allowedRoots, false)) {
				return accum
			}
			i++
			continue
		}
		if (a == "--git-dir" || a == "--work-tree") && i+1 < len(args) {
			if accum.merge(e.checkCommandPathArg(args[i+1], baseDir, allowedRoots, false)) {
				return accum
			}
			i += 2
			continue
		}
		if strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree=") {
			val := a[strings.IndexByte(a, '=')+1:]
			if accum.merge(e.checkCommandPathArg(val, baseDir, allowedRoots, false)) {
				return accum
			}
			i++
			continue
		}
		if isReadOnlyGitGlobalFlag(a) {
			i++
			continue
		}
		// Unsafe or unknown global git flags (e.g. `-c core.fsmonitor=...`,
		// `--exec-path=/evil`, `--config-env=...`): escalate to ask and keep
		// parsing to reach the subcommand.
		if strings.HasPrefix(a, "-") {
			if a == "-c" || a == "--exec-path" || a == "--namespace" || a == "--super-prefix" || a == "--config-env" {
				if i+1 < len(args) {
					if a == "--exec-path" {
						if accum.merge(e.checkCommandPathArg(args[i+1], baseDir, allowedRoots, false)) {
							return accum
						}
					}
					i++
				}
			} else if strings.HasPrefix(a, "--exec-path=") {
				val := strings.TrimPrefix(a, "--exec-path=")
				if accum.merge(e.checkCommandPathArg(val, baseDir, allowedRoots, false)) {
					return accum
				}
			}
			accum.merge(baselineAsk("git-unsafe-global-flag", fmt.Sprintf("git global flag %q requires confirmation", a)))
			i++
			continue
		}
		break
	}

	if i >= len(args) {
		accum.merge(baselineAllow("git-readonly", "bare git invocation allowed"))
		return accum
	}

	sub := args[i]
	subArgs := args[i+1:]

	var subEv Evaluation
	switch sub {
	case "status", "diff", "log", "show", "rev-parse", "ls-files", "ls-tree",
		"merge-base", "describe", "blame", "shortlog", "cat-file", "rev-list",
		"show-ref", "for-each-ref", "name-rev", "check-ignore", "grep",
		"diff-index", "diff-tree", "diff-files":
		if ev := e.checkArgsContainment(subArgs, baseDir, allowedRoots); ev.Verdict != "" {
			subEv = ev
		} else {
			subEv = baselineAllow("git-readonly", fmt.Sprintf("read-only git %s allowed by Option A baseline", sub))
		}

	case "branch":
		if isReadOnlyGitBranch(subArgs) {
			subEv = baselineAllow("git-readonly", "read-only git branch allowed")
		} else {
			subEv = baselineAsk("git-write", "mutating git branch operation requires confirmation")
		}

	case "remote":
		if len(subArgs) == 0 || subArgs[0] == "-v" || subArgs[0] == "--verbose" || subArgs[0] == "show" || subArgs[0] == "get-url" {
			subEv = baselineAllow("git-readonly", "read-only git remote allowed")
		} else {
			subEv = baselineAsk("git-write", "mutating git remote requires confirmation")
		}

	case "worktree":
		if len(subArgs) > 0 && subArgs[0] == "list" {
			subEv = baselineAllow("git-readonly", "read-only git worktree list allowed")
		} else {
			subEv = baselineAsk("git-write", "mutating git worktree requires confirmation")
		}

	case "stash":
		if len(subArgs) > 0 && (subArgs[0] == "list" || subArgs[0] == "show") {
			subEv = baselineAllow("git-readonly", "read-only git stash inspection allowed")
		} else {
			subEv = baselineAsk("git-write", "mutating git stash requires confirmation")
		}

	case "push":
		if isForcePushArgs(subArgs) {
			return baselineDeny("git-force-push", "git force push is denied by default baseline")
		}
		subEv = baselineAsk("git-push", "git push requires confirmation")

	default:
		subEv = baselineAsk("git-write", fmt.Sprintf("git %s requires confirmation under Option A baseline", sub))
	}

	accum.merge(subEv)
	return accum
}

func isReadOnlyGitGlobalFlag(flag string) bool {
	switch flag {
	case "--no-pager", "-P", "--paginate", "-p", "--bare",
		"--no-replace-objects", "--literal-pathspecs", "--glob-pathspecs",
		"--noglob-pathspecs", "--icase-pathspecs", "--no-optional-locks",
		"--version", "-v", "--help", "-h":
		return true
	default:
		return false
	}
}

func isForcePushArgs(args []string) bool {
	afterDoubleDash := false
	for _, a := range args {
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash {
			if a == "-f" || a == "--force" ||
				a == "--force-with-lease" || strings.HasPrefix(a, "--force-with-lease=") ||
				a == "--force-if-includes" {
				return true
			}
			// Combined short flags like `-uf`, `-fu`, `-fv`.
			if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'f') {
				return true
			}
		}
		// Force refspec syntax `+src:dst` or `+branch`.
		if strings.HasPrefix(a, "+") {
			return true
		}
	}
	return false
}

func isReadOnlyGitBranch(args []string) bool {
	if len(args) == 0 {
		return true
	}
	for _, a := range args {
		switch a {
		case "-a", "--all", "-r", "--remotes", "-v", "-vv", "--verbose",
			"--list", "-l", "--show-current", "--merged", "--no-merged",
			"--contains", "--no-contains", "--sort", "--format", "--color", "--no-color":
			continue
		default:
			if strings.HasPrefix(a, "--sort=") || strings.HasPrefix(a, "--format=") || strings.HasPrefix(a, "--color=") {
				continue
			}
			return false
		}
	}
	return true
}

func isHardDeniedBinary(bin string, args []string) bool {
	switch bin {
	case "sudo", "su", "doas", "mkfs", "fdisk", "parted", "shutdown", "reboot", "halt", "poweroff":
		return true
	}
	if strings.HasPrefix(bin, "mkfs.") {
		return true
	}
	if bin == "dd" {
		for _, a := range args {
			if strings.HasPrefix(a, "of=/dev/") {
				return true
			}
		}
	}
	if bin == "diskutil" && len(args) > 0 && strings.HasPrefix(strings.ToLower(args[0]), "erase") {
		return true
	}
	return false
}

var packageScripts = []string{"test", "build", "lint", "typecheck", "check"}

func isLocalTestBuildCommand(bin string, args []string) bool {
	first, second := "", ""
	if len(args) > 0 {
		first = args[0]
	}
	if len(args) > 1 {
		second = args[1]
	}
	switch bin {
	case "go":
		if first == "mod" {
			return slices.Contains([]string{"verify", "graph", "why"}, second)
		}
		return slices.Contains([]string{"test", "build", "vet", "fmt", "doc", "list", "version", "env"}, first)
	case "gofmt", "goimports", "golangci-lint", "staticcheck", "pytest", "vitest", "jest", "tsc", "eslint", "prettier", "mypy", "flake8":
		return true
	case "ruff":
		return first == "check" || first == "format"
	case "python", "python3":
		return first == "-m" && (second == "pytest" || second == "unittest")
	case "npm":
		return first == "test" || first == "run" && (slices.Contains(packageScripts, second) || second == "format" || second == "fmt")
	case "pnpm", "yarn", "bun":
		return slices.Contains(packageScripts, first)
	case "cargo":
		return slices.Contains([]string{"test", "build", "check", "clippy", "fmt"}, first)
	case "make":
		for _, a := range args {
			if strings.HasPrefix(a, "-") || strings.Contains(a, "=") {
				continue
			}
			if !slices.Contains([]string{"test", "build", "check", "lint", "vet", "fmt"}, a) {
				return false
			}
		}
		return len(args) > 0
	default:
		return false
	}
}

func isReadOnlyInspectCommand(bin string, args []string) bool {
	switch bin {
	case "ls", "pwd", "cat", "head", "tail", "grep", "rg", "fd", "wc", "sort", "uniq", "diff", "stat", "file", "tree", "which", "echo", "true", "false":
		return true
	case "command":
		for _, a := range args {
			if a == "-v" || a == "-V" {
				return true
			}
		}
		return false
	case "find":
		for _, a := range args {
			if a == "-exec" || a == "-execdir" || a == "-ok" || a == "-delete" {
				return false
			}
		}
		return true
	default:
		return false
	}
}

func (e *Engine) checkArgForCredentialOrLoop(arg, baseDir string) (Evaluation, bool) {
	candidate := extractPathFromFlagOrArg(arg, baseDir)
	if candidate == "" {
		return Evaluation{}, false
	}
	resolved, err := ResolvePath(candidate, baseDir, e.homeDir)
	if err != nil {
		if errors.Is(err, ErrSymlinkLoop) {
			return baselineDeny("unresolvable-path", fmt.Sprintf("command argument %q triggers symlink loop: %v", arg, err)), true
		}
		return Evaluation{}, false
	}
	if cred, label := isCredentialPath(resolved, e.homeDir); cred {
		return baselineDeny("credential-dir", fmt.Sprintf("command argument %q targets sensitive credential path %s", arg, label)).withPath(resolved), true
	}
	return Evaluation{}, false
}

func (e *Engine) checkArgsContainment(args []string, baseDir string, allowedRoots []string) Evaluation {
	if len(allowedRoots) == 0 {
		return Evaluation{}
	}
	var accum Evaluation
	for _, arg := range args {
		candidate := extractPathFromFlagOrArg(arg, baseDir)
		if candidate == "" {
			continue
		}
		if accum.merge(e.checkCommandPathArg(candidate, baseDir, allowedRoots, false)) {
			return accum
		}
	}
	return accum
}

func (e *Engine) checkCommandPathArg(rawPath, baseDir string, allowedRoots []string, strictMissing bool) Evaluation {
	resolved, err := ResolvePath(rawPath, baseDir, e.homeDir)
	if err != nil {
		if strictMissing || errors.Is(err, ErrSymlinkLoop) {
			return baselineDeny("unresolvable-path", fmt.Sprintf("cannot resolve path %q: %v", rawPath, err))
		}
		return Evaluation{}
	}
	if cred, label := isCredentialPath(resolved, e.homeDir); cred {
		return baselineDeny("credential-dir", fmt.Sprintf("path %q resolves into credential directory %s", rawPath, label)).withPath(resolved)
	}
	if len(allowedRoots) > 0 && !isWithinAnyRoot(resolved, allowedRoots) {
		return baselineAsk("out-of-workspace-path", fmt.Sprintf("path %q resolves to %q outside workspace/worktree", rawPath, resolved)).withPath(resolved)
	}
	return Evaluation{}
}

func extractPathFromFlagOrArg(arg, baseDir string) string {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return ""
	}
	if strings.HasPrefix(arg, "-") {
		if idx := strings.IndexByte(arg, '='); idx >= 0 && idx+1 < len(arg) {
			val := arg[idx+1:]
			if looksLikePath(val) || existsInBaseDir(val, baseDir) {
				return val
			}
		}
		return ""
	}
	if looksLikePath(arg) || existsInBaseDir(arg, baseDir) {
		return arg
	}
	return ""
}

// existsInBaseDir detects bare filenames (without slashes) that actually exist
// as files or symlinks inside baseDir — e.g. `cat symlink_to_ssh_key`.
func existsInBaseDir(name, baseDir string) bool {
	if baseDir == "" || name == "" || strings.Contains(name, "://") {
		return false
	}
	_, err := os.Lstat(filepath.Join(baseDir, name))
	return err == nil
}

func looksLikePath(s string) bool {
	if s == "" {
		return false
	}
	if strings.HasPrefix(s, "/") ||
		strings.HasPrefix(s, "~/") || s == "~" ||
		strings.HasPrefix(s, "$HOME") || strings.HasPrefix(s, "${HOME}") ||
		strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || s == ".." {
		return true
	}
	if strings.Contains(s, "://") {
		return false
	}
	return strings.Contains(s, "/")
}

func stripEnvAssignments(args []string) []string {
	i := 0
	for i < len(args) {
		if isEnvAssignment(args[i]) {
			i++
			continue
		}
		break
	}
	return args[i:]
}

func isEnvAssignment(tok string) bool {
	eq := strings.IndexByte(tok, '=')
	if eq <= 0 {
		return false
	}
	name := tok[:eq]
	for idx, r := range name {
		if idx == 0 && !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_') {
			return false
		}
		if !((r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

func effectivePipedBinary(tokens []string) string {
	cur := stripEnvAssignments(tokens)
	for len(cur) > 0 {
		b := filepath.Base(cur[0])
		switch b {
		case "env":
			i := 1
			for i < len(cur) && (strings.HasPrefix(cur[i], "-") || isEnvAssignment(cur[i])) {
				if (cur[i] == "-u" || cur[i] == "-C" || cur[i] == "--unset" || cur[i] == "--chdir") && i+1 < len(cur) {
					i += 2
					continue
				}
				i++
			}
			cur = cur[i:]
		case "command", "nohup", "exec", "time":
			cur = cur[1:]
		default:
			return b
		}
	}
	return ""
}

// parseShellSegments splits a shell command line into pipeline/compound
// segments while respecting quotes, escapes, redirections, pipe-to-shell, and
// subshell substitutions.
func parseShellSegments(input string) ([]shellSegment, bool, error) {
	var segments []shellSegment
	var curTokens []string
	var curRedirects []string
	var cur strings.Builder
	inToken := false
	inSingle := false
	inDouble := false
	escaped := false
	hasSubshell := false
	expectRedirect := false
	prevWasPipe := false

	flushToken := func() {
		if !inToken {
			return
		}
		tok := cur.String()
		cur.Reset()
		inToken = false
		if expectRedirect {
			curRedirects = append(curRedirects, tok)
			expectRedirect = false
			return
		}
		curTokens = append(curTokens, tok)
	}

	flushSegment := func(nextIsPipe bool) {
		flushToken()
		if len(curTokens) > 0 || len(curRedirects) > 0 {
			seg := shellSegment{
				args:      append([]string(nil), curTokens...),
				redirects: append([]string(nil), curRedirects...),
			}
			if prevWasPipe && len(curTokens) > 0 {
				if isShellBinary(effectivePipedBinary(curTokens)) {
					seg.pipedToShell = true
				}
			}
			segments = append(segments, seg)
		}
		curTokens = nil
		curRedirects = nil
		prevWasPipe = nextIsPipe
	}

	for i := 0; i < len(input); i++ {
		ch := input[i]
		if escaped {
			cur.WriteByte(ch)
			inToken = true
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				cur.WriteByte(ch)
				inToken = true
			}
			continue
		}
		if inDouble {
			switch ch {
			case '\\':
				escaped = true
			case '"':
				inDouble = false
			case '`':
				hasSubshell = true
				cur.WriteByte(ch)
				inToken = true
			case '$':
				if i+1 < len(input) && input[i+1] == '(' {
					hasSubshell = true
				}
				cur.WriteByte(ch)
				inToken = true
			default:
				cur.WriteByte(ch)
				inToken = true
			}
			continue
		}

		switch ch {
		case '\\':
			escaped = true
		case '\'':
			inSingle = true
			inToken = true
		case '"':
			inDouble = true
			inToken = true
		case '`':
			hasSubshell = true
			cur.WriteByte(ch)
			inToken = true
		case '$':
			if i+1 < len(input) && input[i+1] == '(' {
				hasSubshell = true
			}
			cur.WriteByte(ch)
			inToken = true
		case ' ', '\t', '\r':
			flushToken()
		case ';', '\n':
			flushSegment(false)
		case '&':
			if i+1 < len(input) && input[i+1] == '&' {
				i++
				flushSegment(false)
			} else {
				flushSegment(false)
			}
		case '|':
			if i+1 < len(input) && input[i+1] == '|' {
				i++
				flushSegment(false)
			} else {
				flushSegment(true)
			}
		case '>', '<':
			flushToken()
			if ch == '>' && i+1 < len(input) && input[i+1] == '>' {
				i++
			}
			// Handle fd redirections like `2>&1` without treating `&1` as a file path.
			if i+1 < len(input) && input[i+1] == '&' {
				i++
				for i+1 < len(input) && input[i+1] >= '0' && input[i+1] <= '9' {
					i++
				}
				continue
			}
			if ch == '>' {
				expectRedirect = true
			}
		default:
			cur.WriteByte(ch)
			inToken = true
		}
	}

	if inSingle || inDouble {
		return nil, hasSubshell, fmt.Errorf("unterminated quote in command")
	}
	flushSegment(false)
	return segments, hasSubshell, nil
}

// merge keeps the first equally strict verdict, including its audit reason.
// Only a hard denial can end a scan before all remaining arguments have been checked.
func (accum *Evaluation) merge(ev Evaluation) bool {
	*accum = strictestEvaluation(*accum, ev)
	return accum.Verdict == protocol.VerdictDeny
}

func strictestEvaluation(a, b Evaluation) Evaluation {
	if verdictSeverity(b.Verdict) > verdictSeverity(a.Verdict) {
		return b
	}
	if b.Verdict == a.Verdict && b.NonDelegable && !a.NonDelegable {
		return b
	}
	return a
}

func verdictSeverity(v protocol.Verdict) int {
	switch v {
	case protocol.VerdictDeny:
		return 3
	case protocol.VerdictAsk:
		return 2
	case protocol.VerdictAllow:
		return 1
	default:
		return 0
	}
}
