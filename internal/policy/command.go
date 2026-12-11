package policy

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/stillpluto/swarx/internal/protocol"
)

const maxShellEvalDepth = 8

type shellSegment struct {
	args      []string
	redirects []string
	fromPipe  bool
}

var (
	shellBinaries = []string{"sh", "bash", "zsh", "dash", "ksh"}

	verdictSeverity = map[protocol.Verdict]int{
		protocol.VerdictAllow: 1,
		protocol.VerdictAsk:   2,
		protocol.VerdictDeny:  3,
	}

	readOnlyGitGlobalFlags = map[string]bool{
		"--no-pager": true, "-P": true, "--paginate": true, "-p": true, "--bare": true,
		"--no-replace-objects": true, "--literal-pathspecs": true, "--glob-pathspecs": true,
		"--noglob-pathspecs": true, "--icase-pathspecs": true, "--no-optional-locks": true,
		"--version": true, "-v": true, "--help": true, "-h": true,
	}

	readOnlyGitSubcommands = map[string]bool{
		"status": true, "diff": true, "log": true, "show": true, "rev-parse": true,
		"ls-files": true, "ls-tree": true, "merge-base": true, "describe": true,
		"blame": true, "shortlog": true, "cat-file": true, "rev-list": true,
		"show-ref": true, "for-each-ref": true, "name-rev": true, "check-ignore": true,
		"grep": true, "diff-index": true, "diff-tree": true, "diff-files": true,
	}

	readOnlyGitBranchFlags = map[string]bool{
		"-a": true, "--all": true, "-r": true, "--remotes": true, "-v": true, "-vv": true,
		"--verbose": true, "--list": true, "-l": true, "--show-current": true,
		"--merged": true, "--no-merged": true, "--contains": true, "--no-contains": true,
		"--sort": true, "--format": true, "--color": true, "--no-color": true,
	}

	hardDeniedBinaries = map[string]bool{
		"sudo": true, "su": true, "doas": true, "mkfs": true, "fdisk": true,
		"parted": true, "shutdown": true, "reboot": true, "halt": true, "poweroff": true,
	}

	localTestBuildBinaries = map[string]bool{
		"gofmt": true, "goimports": true, "golangci-lint": true, "staticcheck": true,
		"pytest": true, "vitest": true, "jest": true, "tsc": true, "eslint": true,
		"prettier": true, "mypy": true, "flake8": true,
	}

	readOnlyInspectBinaries = map[string]bool{
		"ls": true, "pwd": true, "cat": true, "head": true, "tail": true, "grep": true,
		"rg": true, "fd": true, "wc": true, "sort": true, "uniq": true, "diff": true,
		"stat": true, "file": true, "tree": true, "which": true, "echo": true,
		"true": true, "false": true,
	}

	packageScripts = []string{"test", "build", "lint", "typecheck", "check"}
)

// isSingleCleanCommand reports whether cmd is a single shell command with no
// compound operators, pipes, redirections, subshell substitutions, or
// catastrophic patterns.
func isSingleCleanCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" || strings.Contains(cmd, ":(){") || strings.Contains(cmd, "--no-preserve-root") {
		return false
	}
	segments, hasSubshell, parseErr := parseShellSegments(cmd)
	return parseErr == nil && !hasSubshell && len(segments) == 1 && len(segments[0].redirects) == 0
}

// evaluateBaselineCommand implements the Option A default baseline for shell
// commands.
func (e *Engine) evaluateBaselineCommand(cmd, baseDir string, allowedRoots []string) Evaluation {
	return e.evaluateBaselineCommandDepth(cmd, baseDir, allowedRoots, 0)
}

func (e *Engine) evaluateBaselineCommandDepth(cmd, baseDir string, allowedRoots []string, depth int) Evaluation {
	if depth > maxShellEvalDepth {
		return baseline(protocol.VerdictDeny, "shell-recursion-limit", "nested shell command evaluation exceeded maximum depth")
	}

	cmd = strings.TrimSpace(cmd)
	if strings.Contains(cmd, ":(){") || strings.Contains(cmd, "--no-preserve-root") {
		return baseline(protocol.VerdictDeny, "dangerous-command", "catastrophic shell pattern denied by default baseline")
	}

	segments, hasSubshell, parseErr := parseShellSegments(cmd)
	if parseErr != nil {
		return baseline(protocol.VerdictAsk, "unparseable-command", fmt.Sprintf("could not safely parse command: %v", parseErr))
	}
	if len(segments) == 0 {
		return baseline(protocol.VerdictAsk, "empty-command", "empty shell command requires confirmation")
	}

	var combined Evaluation
	for _, seg := range segments {
		if combined.merge(e.evaluateSingleSegment(seg, baseDir, allowedRoots, depth)) {
			return combined
		}
	}

	if hasSubshell && combined.Verdict == protocol.VerdictAllow {
		combined = baseline(protocol.VerdictAsk, "shell-substitution", "command uses shell substitution ($(...) or backticks)")
	}

	// Ensure the command's working directory itself is inside workspace/worktree.
	if baseDir != "" && len(allowedRoots) > 0 {
		_, ev := e.checkPath(baseDir, "/", allowedRoots, true, false)
		if ev.Verdict == protocol.VerdictDeny || (ev.Verdict != "" && combined.Verdict == protocol.VerdictAllow) {
			return ev
		}
	}

	return combined
}

func (e *Engine) evaluateSingleSegment(seg shellSegment, baseDir string, allowedRoots []string, depth int) Evaluation {
	// Accumulate non-allow verdicts across all checks and return early only on
	// VerdictDeny, so a delegable VerdictAsk can never mask a hard VerdictDeny.
	var accum Evaluation

	// 1) Check all redirection targets.
	for _, redir := range seg.redirects {
		if redir == "" || redir == "/dev/null" {
			continue
		}
		if _, ev := e.checkPath(redir, baseDir, allowedRoots, true, false); accum.merge(ev) {
			return accum
		}
	}

	// 2) Strip leading VAR=VALUE assignments and transparent wrappers.
	args, wrapper := e.unwrapCommandWrappers(seg.args, baseDir, allowedRoots)
	if accum.merge(wrapper) {
		return accum
	}
	if len(args) == 0 {
		if accum.Verdict != "" {
			return accum
		}
		return baseline(protocol.VerdictAllow, "env-assignment", "environment assignment only")
	}

	bin := filepath.Base(args[0])
	rest := args[1:]

	// 3) Pipe directly to a shell (even through env/VAR=VAL wrappers).
	if seg.fromPipe && slices.Contains(shellBinaries, bin) {
		return baseline(protocol.VerdictDeny, "pipe-to-shell", "piping remote or generated output directly to a shell is denied")
	}

	// 4) Scan all tokens for credential directory references or symlink loops.
	for _, arg := range args {
		if candidate := extractPathFromFlagOrArg(arg, baseDir); candidate != "" {
			if _, ev := e.checkPath(candidate, baseDir, nil, false, false); ev.Verdict == protocol.VerdictDeny {
				return ev
			}
		}
	}

	// 5) Dispatch by binary.
	var segEv Evaluation
	switch {
	case isHardDeniedBinary(bin, rest):
		return baseline(protocol.VerdictDeny, "dangerous-command", fmt.Sprintf("dangerous command %q denied by default baseline", bin))
	case slices.Contains(shellBinaries, bin):
		if innerCmd, hasDashC, safeFlags := extractShellDashC(rest); hasDashC {
			segEv = e.evaluateBaselineCommandDepth(innerCmd, baseDir, allowedRoots, depth+1)
			if !safeFlags && segEv.Verdict == protocol.VerdictAllow {
				segEv = baseline(protocol.VerdictAsk, "shell-wrapper", fmt.Sprintf("shell wrapper %q uses non-standard flags", bin))
			}
		} else {
			segEv = baseline(protocol.VerdictAsk, "unknown-command", fmt.Sprintf("shell command %q requires confirmation", bin))
		}
	case bin == "rm":
		segEv = e.evaluateRM(rest, baseDir, allowedRoots)
	case bin == "git":
		segEv = e.evaluateGit(rest, baseDir, allowedRoots)
	default:
		if bin == "go" {
			if ev, handled := e.evaluateGo(rest, baseDir, allowedRoots, depth); handled {
				segEv = ev
			}
		}
		if segEv.Verdict == "" {
			switch {
			case isLocalTestBuildCommand(bin, rest):
				segEv = e.allowIfContained(rest, baseDir, allowedRoots, "local-test-build", fmt.Sprintf("local build/test command %q allowed by Option A baseline", bin))
			case isReadOnlyInspectCommand(bin, rest):
				segEv = e.allowIfContained(rest, baseDir, allowedRoots, "readonly-inspect", fmt.Sprintf("read-only workspace command %q allowed by Option A baseline", bin))
			default:
				segEv = baseline(protocol.VerdictAsk, "unknown-command", fmt.Sprintf("command %q requires confirmation under Option A baseline", bin))
			}
		}
	}

	accum.merge(segEv)
	return accum
}

func (e *Engine) allowIfContained(args []string, baseDir string, allowedRoots []string, rule, reason string) Evaluation {
	if ev := e.checkArgsContainment(args, baseDir, allowedRoots); ev.Verdict != "" {
		return ev
	}
	return baseline(protocol.VerdictAllow, rule, reason)
}

// consumeFlagValue parses args[i] when it matches short (e.g. "-C", supporting
// "-C val", "-C=val", and attached "-Cval" when attachedShort is true) or long
// (e.g. "--chdir", supporting "--chdir val" and "--chdir=val"). Returns the
// extracted value, the next index, and whether a value-bearing flag matched.
func consumeFlagValue(args []string, i int, short, long string, attachedShort bool) (val string, next int, ok bool) {
	a := args[i]
	if (short != "" && a == short) || (long != "" && a == long) {
		if i+1 < len(args) {
			return args[i+1], i + 2, true
		}
		return "", i, false
	}
	if long != "" {
		if v, found := strings.CutPrefix(a, long+"="); found {
			return v, i + 1, true
		}
	}
	if short != "" {
		if v, found := strings.CutPrefix(a, short+"="); found {
			return v, i + 1, true
		}
		if attachedShort && len(a) > len(short) && strings.HasPrefix(a, short) {
			return a[len(short):], i + 1, true
		}
	}
	return "", i, false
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
				if a == "-i" || a == "-" || a == "-0" || a == "--ignore-environment" || a == "--null" || isEnvAssignment(a) {
					i++
					continue
				}
				if _, next, ok := consumeFlagValue(cur, i, "-u", "--unset", false); ok {
					i = next
					continue
				}
				if val, next, ok := consumeFlagValue(cur, i, "-C", "--chdir", false); ok {
					if _, ev := e.checkPath(val, baseDir, allowedRoots, false, false); accum.merge(ev) {
						return nil, accum
					}
					i = next
					continue
				}
				if strings.HasPrefix(a, "-") {
					accum.merge(baseline(protocol.VerdictAsk, "env-flag", fmt.Sprintf("env flag %q requires confirmation", a)))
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
				switch cur[i] {
				case "--":
					i++
					goto doneCommand
				case "-v", "-V":
					isLookup = true
					i++
				case "-p":
					i++
				default:
					goto doneCommand
				}
			}
		doneCommand:
			if isLookup {
				// `command -v foo` is a read-only lookup, stop unwrapping.
				return cur, accum
			}
			cur = cur[i:]
		case "nohup", "exec", "time":
			if bin == "exec" {
				accum.merge(baseline(protocol.VerdictAsk, "exec-wrapper", "exec wrapper requires confirmation"))
			}
			cur = cur[1:]
		default:
			return cur, accum
		}
	}
	return cur, accum
}

func extractShellDashC(args []string) (innerCmd string, hasDashC bool, safeFlags bool) {
	safeFlags = true
	for i := 0; i < len(args); {
		a := args[i]
		if a == "--" {
			return "", false, safeFlags
		}
		if a == "-c" || a == "--command" {
			if val, _, ok := consumeFlagValue(args, i, "-c", "--command", false); ok {
				return val, true, safeFlags
			}
			return "", false, false
		}
		if a == "-o" || a == "+o" {
			val, next, ok := consumeFlagValue(args, i, "-o", "+o", false)
			if !ok {
				return "", false, false
			}
			if !slices.Contains([]string{"pipefail", "errexit", "nounset", "noglob"}, val) {
				safeFlags = false
			}
			i = next
			continue
		}
		if strings.HasPrefix(a, "--") {
			if !slices.Contains([]string{"--login", "--noprofile", "--norc", "--posix"}, a) {
				safeFlags = false
			}
			i++
			continue
		}
		if strings.HasPrefix(a, "-") && len(a) > 1 {
			foundC := false
			for _, r := range a[1:] {
				switch r {
				case 'c':
					foundC = true
				case 'l', 'e', 'u', 'x', 'f', 'p', 's':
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
		return "", false, safeFlags
	}
	return "", false, safeFlags
}

func (e *Engine) evaluateGo(args []string, baseDir string, allowedRoots []string, depth int) (Evaluation, bool) {
	if len(args) == 0 {
		return Evaluation{}, false
	}
	sub, subArgs := args[0], args[1:]

	// `go env -w` / `go env -u` mutate global Go configuration.
	if sub == "env" {
		for _, a := range subArgs {
			if a == "-w" || a == "-u" || strings.HasPrefix(a, "-w=") || strings.HasPrefix(a, "-u=") {
				return baseline(protocol.VerdictAsk, "go-env-write", fmt.Sprintf("go env %s modifies Go configuration and requires confirmation", a)), true
			}
		}
	}

	// `go test -exec=...` and `go build -toolexec=...` execute arbitrary programs.
	for i, a := range subArgs {
		execVal, _, ok := consumeFlagValue(subArgs, i, "-exec", "--exec", false)
		if !ok {
			execVal, _, ok = consumeFlagValue(subArgs, i, "-toolexec", "--toolexec", false)
		}
		if !ok && !slices.Contains([]string{"-exec", "--exec", "-toolexec", "--toolexec"}, a) {
			continue
		}
		if strings.TrimSpace(execVal) != "" {
			if inner := e.evaluateBaselineCommandDepth(execVal, baseDir, allowedRoots, depth+1); inner.Verdict == protocol.VerdictDeny {
				return inner, true
			}
		}
		return baseline(protocol.VerdictAsk, "go-exec-flag", fmt.Sprintf("go %s with %s executes an external program and requires confirmation", sub, a)), true
	}
	return Evaluation{}, false
}

func (e *Engine) evaluateRM(args []string, baseDir string, allowedRoots []string) Evaluation {
	recursive := false
	afterDoubleDash := false
	var targets []string

	for _, a := range args {
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash && strings.HasPrefix(a, "-") {
			if a == "--no-preserve-root" {
				return baseline(protocol.VerdictDeny, "destructive-rm", "rm --no-preserve-root is denied")
			}
			if a == "--recursive" || (!strings.HasPrefix(a, "--") && strings.ContainsAny(a[1:], "rR")) {
				recursive = true
			}
			continue
		}
		targets = append(targets, a)
	}

	var accum Evaluation
	for _, target := range targets {
		raw := strings.TrimSpace(target)
		broad := slices.Contains([]string{"/", "/*", "~", "~/", "$HOME", "${HOME}", "..", ".", "./", "*"}, raw) || strings.HasPrefix(raw, "../")
		if broad && (recursive || slices.Contains([]string{"/", "/*", "~", "$HOME"}, raw)) {
			return baseline(protocol.VerdictDeny, "destructive-rm", fmt.Sprintf("broad destructive rm target %q is denied", raw))
		}

		resolved, ev := e.checkPath(raw, baseDir, allowedRoots, true, false)
		if ev.Verdict == protocol.VerdictDeny {
			return ev
		}
		if recursive && len(allowedRoots) > 0 && !slices.ContainsFunc(allowedRoots, func(r string) bool { return isStrictlyInside(resolved, r) }) {
			return baseline(protocol.VerdictDeny, "destructive-rm", fmt.Sprintf("recursive rm targeting workspace root or outside path %q is denied", resolved)).withPath(resolved)
		}
		if !recursive && ev.Verdict != "" {
			accum.merge(ev)
		}
	}

	if accum.Verdict != "" {
		return accum
	}
	if recursive {
		return baseline(protocol.VerdictAsk, "rm-recursive", "recursive rm inside workspace requires confirmation")
	}
	return baseline(protocol.VerdictAsk, "rm-file", "rm requires confirmation under Option A baseline")
}

func (e *Engine) evaluateGit(args []string, baseDir string, allowedRoots []string) Evaluation {
	// Accumulate non-allow global flag findings and return early only on
	// VerdictDeny so `git -C /tmp push --force` still hits VerdictDeny.
	var accum Evaluation
	i := 0
	for i < len(args) {
		a := args[i]
		if val, next, ok := consumeGitPathFlag(args, i); ok {
			if _, ev := e.checkPath(val, baseDir, allowedRoots, false, false); accum.merge(ev) {
				return accum
			}
			i = next
			continue
		}
		if readOnlyGitGlobalFlags[a] {
			i++
			continue
		}
		if strings.HasPrefix(a, "-") {
			if val, next, ok := consumeFlagValue(args, i, "", "--exec-path", false); ok {
				if _, ev := e.checkPath(val, baseDir, allowedRoots, false, false); accum.merge(ev) {
					return accum
				}
				i = next - 1
			} else if slices.Contains([]string{"-c", "--namespace", "--super-prefix", "--config-env"}, a) && i+1 < len(args) {
				i++
			}
			accum.merge(baseline(protocol.VerdictAsk, "git-unsafe-global-flag", fmt.Sprintf("git global flag %q requires confirmation", a)))
			i++
			continue
		}
		break
	}

	if i >= len(args) {
		accum.merge(baseline(protocol.VerdictAllow, "git-readonly", "bare git invocation allowed"))
		return accum
	}

	sub, subArgs := args[i], args[i+1:]
	var subEv Evaluation
	switch {
	case readOnlyGitSubcommands[sub]:
		subEv = e.allowIfContained(subArgs, baseDir, allowedRoots, "git-readonly", fmt.Sprintf("read-only git %s allowed by Option A baseline", sub))
	case sub == "branch":
		subEv = gitReadOrWrite(isReadOnlyGitBranch(subArgs), "read-only git branch allowed", "mutating git branch operation requires confirmation")
	case sub == "remote":
		ro := len(subArgs) == 0 || slices.Contains([]string{"-v", "--verbose", "show", "get-url"}, subArgs[0])
		subEv = gitReadOrWrite(ro, "read-only git remote allowed", "mutating git remote requires confirmation")
	case sub == "worktree":
		subEv = gitReadOrWrite(len(subArgs) > 0 && subArgs[0] == "list", "read-only git worktree list allowed", "mutating git worktree requires confirmation")
	case sub == "stash":
		ro := len(subArgs) > 0 && (subArgs[0] == "list" || subArgs[0] == "show")
		subEv = gitReadOrWrite(ro, "read-only git stash inspection allowed", "mutating git stash requires confirmation")
	case sub == "push":
		if isForcePushArgs(subArgs) {
			return baseline(protocol.VerdictDeny, "git-force-push", "git force push is denied by default baseline")
		}
		subEv = baseline(protocol.VerdictAsk, "git-push", "git push requires confirmation")
	default:
		subEv = baseline(protocol.VerdictAsk, "git-write", fmt.Sprintf("git %s requires confirmation under Option A baseline", sub))
	}

	accum.merge(subEv)
	return accum
}

func consumeGitPathFlag(args []string, i int) (string, int, bool) {
	if val, next, ok := consumeFlagValue(args, i, "-C", "", true); ok {
		return val, next, true
	}
	if val, next, ok := consumeFlagValue(args, i, "", "--git-dir", false); ok {
		return val, next, true
	}
	return consumeFlagValue(args, i, "", "--work-tree", false)
}

func gitReadOrWrite(readOnly bool, allowReason, askReason string) Evaluation {
	if readOnly {
		return baseline(protocol.VerdictAllow, "git-readonly", allowReason)
	}
	return baseline(protocol.VerdictAsk, "git-write", askReason)
}

func isForcePushArgs(args []string) bool {
	afterDoubleDash := false
	for _, a := range args {
		if !afterDoubleDash && a == "--" {
			afterDoubleDash = true
			continue
		}
		if !afterDoubleDash {
			if a == "-f" || a == "--force" || a == "--force-with-lease" ||
				strings.HasPrefix(a, "--force-with-lease=") || a == "--force-if-includes" ||
				(strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.ContainsRune(a[1:], 'f')) {
				return true
			}
		}
		if strings.HasPrefix(a, "+") {
			return true
		}
	}
	return false
}

func isReadOnlyGitBranch(args []string) bool {
	for _, a := range args {
		if readOnlyGitBranchFlags[a] || strings.HasPrefix(a, "--sort=") || strings.HasPrefix(a, "--format=") || strings.HasPrefix(a, "--color=") {
			continue
		}
		return false
	}
	return true
}

func isHardDeniedBinary(bin string, args []string) bool {
	if hardDeniedBinaries[bin] || strings.HasPrefix(bin, "mkfs.") {
		return true
	}
	if bin == "dd" {
		return slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "of=/dev/") })
	}
	return bin == "diskutil" && len(args) > 0 && strings.HasPrefix(strings.ToLower(args[0]), "erase")
}

func isLocalTestBuildCommand(bin string, args []string) bool {
	if localTestBuildBinaries[bin] {
		return true
	}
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
	case "ruff":
		return first == "check" || first == "format"
	case "python", "python3":
		return first == "-m" && (second == "pytest" || second == "unittest")
	case "npm":
		return first == "test" || (first == "run" && (slices.Contains(packageScripts, second) || second == "format" || second == "fmt"))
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
	if readOnlyInspectBinaries[bin] {
		return true
	}
	switch bin {
	case "command":
		return slices.ContainsFunc(args, func(a string) bool { return a == "-v" || a == "-V" })
	case "find":
		return !slices.ContainsFunc(args, func(a string) bool {
			return a == "-exec" || a == "-execdir" || a == "-ok" || a == "-delete"
		})
	default:
		return false
	}
}

func (e *Engine) checkArgsContainment(args []string, baseDir string, allowedRoots []string) Evaluation {
	if len(allowedRoots) == 0 {
		return Evaluation{}
	}
	var accum Evaluation
	for _, arg := range args {
		if candidate := extractPathFromFlagOrArg(arg, baseDir); candidate != "" {
			if _, ev := e.checkPath(candidate, baseDir, allowedRoots, false, false); accum.merge(ev) {
				return accum
			}
		}
	}
	return accum
}

func extractPathFromFlagOrArg(arg, baseDir string) string {
	arg = strings.TrimSpace(arg)
	if arg == "" {
		return ""
	}
	if strings.HasPrefix(arg, "-") {
		if _, val, ok := strings.Cut(arg, "="); ok && val != "" && (looksLikePath(val) || existsInBaseDir(val, baseDir)) {
			return val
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
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, "~/") || s == "~" ||
		strings.HasPrefix(s, "$HOME") || strings.HasPrefix(s, "${HOME}") ||
		strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../") || s == ".." {
		return true
	}
	return !strings.Contains(s, "://") && strings.Contains(s, "/")
}

func stripEnvAssignments(args []string) []string {
	i := 0
	for i < len(args) && isEnvAssignment(args[i]) {
		i++
	}
	return args[i:]
}

func isEnvAssignment(tok string) bool {
	name, _, ok := strings.Cut(tok, "=")
	if !ok || name == "" {
		return false
	}
	for idx, r := range name {
		isAlpha := (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') || r == '_'
		isDigit := r >= '0' && r <= '9'
		if (idx == 0 && !isAlpha) || (!isAlpha && !isDigit) {
			return false
		}
	}
	return true
}

// parseShellSegments splits a shell command line into pipeline/compound
// segments while respecting quotes, escapes, redirections, pipe-to-shell, and
// subshell substitutions.
func parseShellSegments(input string) ([]shellSegment, bool, error) {
	var segments []shellSegment
	var curTokens, curRedirects []string
	var cur strings.Builder
	var inToken, inSingle, inDouble, escaped, hasSubshell, expectRedirect, prevWasPipe bool

	appendByte := func(ch byte) {
		cur.WriteByte(ch)
		inToken = true
	}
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
			segments = append(segments, shellSegment{
				args:      append([]string(nil), curTokens...),
				redirects: append([]string(nil), curRedirects...),
				fromPipe:  prevWasPipe,
			})
		}
		curTokens, curRedirects, prevWasPipe = nil, nil, nextIsPipe
	}

	for i := 0; i < len(input); i++ {
		ch := input[i]
		if escaped {
			appendByte(ch)
			escaped = false
			continue
		}
		if inSingle {
			if ch == '\'' {
				inSingle = false
			} else {
				appendByte(ch)
			}
			continue
		}
		if inDouble {
			switch ch {
			case '\\':
				escaped = true
			case '"':
				inDouble = false
			default:
				if ch == '`' || (ch == '$' && i+1 < len(input) && input[i+1] == '(') {
					hasSubshell = true
				}
				appendByte(ch)
			}
			continue
		}

		switch ch {
		case '\\':
			escaped = true
		case '\'':
			inSingle, inToken = true, true
		case '"':
			inDouble, inToken = true, true
		case ' ', '\t', '\r':
			flushToken()
		case ';', '\n':
			flushSegment(false)
		case '&':
			if i+1 < len(input) && input[i+1] == '&' {
				i++
			}
			flushSegment(false)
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
			if ch == '`' || (ch == '$' && i+1 < len(input) && input[i+1] == '(') {
				hasSubshell = true
			}
			appendByte(ch)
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
	if verdictSeverity[b.Verdict] > verdictSeverity[a.Verdict] ||
		(b.Verdict == a.Verdict && b.NonDelegable && !a.NonDelegable) {
		return b
	}
	return a
}
