# Swarx development and delivery guidelines

Swarx uses Go for its local multi-agent runtime and native desktop workbench. See the [design](DESIGN.md), [implementation plan](docs/implementation-plan.md), and [guide to how Swarm works](docs/google-swarm.md) for the architecture and implementation baseline.

## Agent lint

Use [AGENT-LINT.md](AGENT-LINT.md) at both ends of a task—before writing code or tests to avoid known failure classes up front, and before delivery to falsify "looks right" conclusions. Each entry pairs the mistaken judgment behind a class of bugs with preventive rules and a concrete counterexample.

- **Before implementing or writing tests**, match the planned change against the trigger table in [AGENT-LINT.md](AGENT-LINT.md). Shape defaults, scope boundaries, state reversals, shared enforcement layers, instructions, and test fixtures from the applicable entries before writing code.
- **Before reporting a task as done, and again before each authorized commit**, run the falsification checks for every triggered entry and name the observable evidence (commands run, consumer-side runtime state, inverse-path outcomes) that distinguishes a working change from a broken one that still passes superficial checks. Mark non-applicable entries with a concrete reason; "looks right" is not a result. Report the outcome in one or two lines naming the entries that applied and their evidence, not a restatement of the checklist.
- For each default introduced or changed, check what happens when the caller omits the value. The choice must follow from the product contract, user configuration, or the current context. If a required choice cannot be determined, report the missing input before acting. Leave optional choices unset when appropriate. (L1)
- When a user or reviewer identifies an error, or you hit a pitfall yourself, upgrade the matching entry in [AGENT-LINT.md](AGENT-LINT.md) before finishing: abstract the mistaken judgment without leaking project-specific nouns into the rule body, add the red flags, preventive rule, and falsification check, and append the concrete case with links under the case index. Extend an existing entry rather than adding a new rule number when the lesson fits. Mark unknown causes explicitly and separate verified fixes from open work.

## Linear Git history

Keep `main` linear, including changes from agent worktrees. Every commit after the root must have exactly one parent.

- If a task branch has diverged, rebase it onto the current `main` under the Git authorization rules below.
- In the task worktree, record the tip with `verified_sha=$(git rev-parse HEAD)` and verify that commit.
- From `main`, confirm the task branch still points to `$verified_sha` and that `git rev-list --count --merges "main..$verified_sha"` returns `0`. Only then run `git merge --ff-only "$verified_sha"`. If either check or the fast-forward fails, preserve the branch and worktree for correction and fresh verification.
- In each checkout, set `git config --local merge.ff only` and `git config --local pull.ff only`. Check the history with `git rev-list --count --merges main`. The expected result is `0`.

## Local delivery during development

After executable changes to the CLI, daemon, MCP server, or desktop app pass final validation, the agent responsible for final delivery installs the standalone binaries and desktop app once from that same worktree. Users must be able to run the installed tools directly without `go run` or temporary development scripts.

1. Build and install both binaries with `CGO_ENABLED=0`. The installation directory is `$(go env GOBIN)`, or `$(go env GOPATH)/bin` when `GOBIN` is empty. Keep it on `PATH`. On this machine it is `/Users/pluto/go/bin`.
2. Install the self-contained desktop app at `/Applications/Swarx.app`. Generate the bundle in a temporary staging directory with `swarx-gui --bundle-app`. Include the full, matching-architecture CLI at `Contents/MacOS/swarx` so the app can start `swarxd` on demand when opened from Finder.
3. Include `Contents/Resources/libghostty-vt.dylib` and an `Info.plist` under `Contents` with a `CFBundleIdentifier` for native macOS notifications. Apply a deep ad-hoc signature before replacing the installed app. Keep built binaries and app bundles outside the repository.

### Install and verify

```bash
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"
./install.sh
# Client integrations (skills, MCP, hooks) are configured on demand via `swarx setup <codex|agy|claude>`.

# Verify the installed binaries, startup, and signature.
which swarx swarx-gui
swarx doctor --json
/Applications/Swarx.app/Contents/MacOS/swarx doctor --json
/Applications/Swarx.app/Contents/MacOS/swarx-gui --verify-startup
codesign --verify --deep --strict /Applications/Swarx.app
```

## Build and test commands

```bash
# Static analysis with CGO disabled
CGO_ENABLED=0 go vet ./...

# Unit and automated end-to-end tests
CGO_ENABLED=0 go test -count=1 ./...

# Race detection across all packages
go test -count=1 -race ./...
```

## Architecture and safety requirements

- **CGO-free builds.** Use `modernc.org/sqlite` for SQLite and the `purego` runtime loading provided by `egoist/mygo`. All packages, unit tests, and release builds must work with `CGO_ENABLED=0`.
- **Local CLI authorization.** Only `agy` and `codex-acp` are authorized as drivers by default on this machine. Limit discovery of other candidates such as `pi` and `claude` to `exec.LookPath`. Running them requires explicit user authorization.
- **MyGo lifecycle.** Call native backend functions, including `mygo.NotificationsSupported`, `mygo.NewTray`, and `mygo.NewWindow`, inside the `mygo.App.WhenReady(...)` callback. Enable `UNUserNotificationCenter` only in an app bundle with a `CFBundleIdentifier`.
- **Permissions and auditing.** Merge configuration in order from global settings to project settings to per-task overrides. Enforce hard `deny` rules in every mode, including `always_allow`. These rules protect credential directories such as `~/.ssh`, `~/.aws`, and `~/.gnupg` and cover high-risk forced operations. Record `decided_by` for every approval decision using `policy_auto`, `user`, `lead_delegated`, or `always_allow`.
- **Worktrees and merges.** When a member uses an isolated worktree, commit its changes on its own branch before verification to establish an immutable commit SHA. Pause and preserve the worktree if the SHA changes during verification, the main worktree has conflicting uncommitted changes, or the lead lacks `allow_lead_merge` authorization. Preserve the user's uncommitted work.
- **Git operations.** Committing, pushing, and rewriting history require an explicit user instruction.
