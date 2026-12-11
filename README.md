# Swarx

[简体中文](README.zh-CN.md)

**Give your coding agent a teammate from another provider.** From Antigravity CLI, Codex, or Claude Code, ask one agent to make a change and another to verify it. If the verifier reports a failure, Swarx sends the evidence back to the original author for another pass.

Here’s an example request in Antigravity CLI.

> /swarx Ask Codex to fix the CSV export bug. Assign a separate Antigravity worker to test names containing commas and quotes. Send any failing case back to Codex, then retest the fix. Leave the merge to me.

Swarx starts a local daemon on demand to coordinate the team. The agents share a task board with assignments, test results, and the revision each reviewer checked. You can follow the work from your original conversation or the CLI. Each agent still uses its own provider account, permissions, and quota.

## Quick start

Try a read-only review first. This example uses **Antigravity CLI** as the lead and **Codex** as a background worker. Install and sign in to both clients. The Codex worker needs `codex-acp` on your path or `npx` to launch `@agentclientprotocol/codex-acp`.

### 1. Install the CLI

The installer selects the latest stable CLI for macOS or Linux (glibc) on x86-64 or ARM64. It checks the archive’s SHA-256 digest and installs to your home directory. The CLI works without the desktop app.

```sh
installer=$(mktemp) &&
  curl -fsSL https://raw.githubusercontent.com/stillpluto/swarx/main/scripts/install-cli.sh -o "$installer" &&
  sh "$installer" &&
  rm -f "$installer"
```

```sh
export PATH="$HOME/.local/bin:$PATH"
swarx version
swarx setup agy
```

### 2. Ask for a second opinion

Start a new Antigravity CLI session in a Git repository with an uncommitted change. Pick a change you can share with both providers.

> /swarx Ask Codex to review my uncommitted changes without editing files. Check each finding against the code yourself. Report only reproducible issues with file paths and line numbers, or tell me what you checked if none were found.

The lead should return the review in the same conversation. To see the handoff, run `swarx status` in another terminal, then use the task ID in `swarx board --task <id>`. Check who reviewed the change and what evidence they posted.

## Start from another client

Run setup for the client where you **start** a task. Reopen the client after setup. You can skip setup for clients used only as background workers.

| Start in | Run once | Example prompt |
| --- | --- | --- |
| Antigravity CLI | `swarx setup agy` | `/swarx Ask Codex to review my diff.` |
| Codex | `swarx setup codex` | `$swarx Ask Antigravity to reproduce the failing test.` |
| Claude Code | `swarx setup claude` | `/swarx Ask Codex to trace this error to its source.` |

Setup links the Swarx skill. Codex setup also registers a global MCP server. In v0.1.0, Codex and Claude Code setup additionally install a session hook by default. Run `swarx setup --help` for version-specific options.

Background workers use separate drivers. Antigravity uses `agy acp`. Codex uses `codex-acp`. Other drivers require explicit configuration and authorization. Run `swarx doctor --json` to check the installation and `swarx models` in your project to see available choices.

## What happens when a fix fails review?

The [CSV export test](tests/e2e/csv_export_e2e_test.go) exercises this sequence with scripted agent turns, a real Git repository, and real tests.

1. **Submit.** The author fixes a blank line in exports with no orders, then submits the commit, sample file, and test command.
2. **Verify.** The verifier runs the tests on that revision. Names with special characters still break the export. The failing case goes back to the original author’s session.
3. **Retest.** The author switches to a CSV writer and submits a new commit. The verifier checks the new revision.
4. **Merge.** For an isolated branch with a verifier, Swarx checks the verified commit before a lead-driven merge. Missing authorization, a moved branch, or uncommitted changes in the target worktree pause the merge.

The task board is shared. Addressing a message to a worker controls who wakes up. Other members can still read the message.

## Install from source or update

For the current development version, install the Go version in [go.mod](go.mod), then run the installer from the checkout.

```sh
git clone https://github.com/stillpluto/swarx.git
cd swarx
./install.sh
```

Keep the checkout because the source install links to its skill files. To update, rerun the installer. To pin a [release](https://github.com/stillpluto/swarx/releases), change `sh "$installer"` in the install command to `sh "$installer" v0.1.0` or use another stable tag. Use `command -v swarx` to check which binary is active. If Codex setup reports a conflicting MCP registration, inspect it with `codex mcp get swarx`. Setup leaves the existing entry intact. If `swarx doctor --json` reports `daemon_stale: true`, let active tasks finish before restarting `swarxd`.

<details>
<summary>Maintainers · Package and verify a release</summary>

Use **Actions → Release → Run workflow** with a version such as `v1.2.3` for a dry run. The [release workflow](.github/workflows/release.yml) builds on four runners and checks the packaged CLI, skill setup, and a task lifecycle against the daemon. Dry-run artifacts expire after one day. Pushing a `vX.Y.Z` tag publishes the archives, installer, checksums, and release notes after all four checks pass.

On Apple silicon, run these commands to reproduce the checks locally.

```sh
release_dir=$(mktemp -d)
scripts/package-release.sh v0.0.0 "$release_dir"
scripts/verify-release.sh v0.0.0 "$release_dir" darwin-arm64
```

</details>

## Further reading (in Chinese)

[Architecture](DESIGN.md) · [Permissions and approvals](docs/policy.md) · [Agent operations](skills/swarx/references/operations.md) · [Collaboration experiments and open questions](docs/agent-communication.md)
