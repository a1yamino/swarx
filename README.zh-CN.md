# Swarx

[English](README.md)

**让不同厂商的编码智能体在同一个任务里协作。** 在 Antigravity CLI、Codex 或 Claude Code 的当前对话里，你可以让一个智能体改代码，请另一个验证。验证员报告失败时，Swarx 会把失败证据发回原作者，让它继续修复。

比如，在 Antigravity CLI 里发出这条请求。

> /swarx 让 Codex 修复 CSV 导出问题，再派一个独立的 Antigravity 成员测试姓名中含逗号和双引号的情况。如果测试失败，把用例发回 Codex，修完后重新验证。最后由我合入。

Swarx 按需启动本地守护进程来协调任务。成员共用一块消息板，记录分工、测试结果和每次验收对应的代码版本。你可以在原对话里跟进，也可以用命令行查看。每个智能体仍使用各自厂商的账号、权限和额度。

## 快速上手

第一次可以先做一次只读审查。下面用 **Antigravity CLI** 发起任务，让 **Codex** 在后台审查代码。请先安装并登录这两个客户端。后台运行 Codex 还需要在 `PATH` 中找到 `codex-acp`，或通过 `npx` 启动 `@agentclientprotocol/codex-acp`。

### 1. 安装 CLI

安装脚本会为 macOS 或 Linux（glibc）选择最新稳定版 CLI，支持 x86-64 和 ARM64。脚本会核对压缩包的 SHA-256 摘要，再将程序安装到当前用户的主目录。使用 CLI 无需安装桌面应用。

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

### 2. 请另一个智能体复核

在有未提交改动的 Git 仓库中，新开一个 Antigravity CLI 会话。请选择允许这两家模型服务访问的代码。

> /swarx 请 Codex 只读审查我尚未提交的改动，不要修改文件。你再对照代码逐项核实。只报告能复现的问题，附上文件路径和行号。如果没有发现问题，告诉我检查了什么。

审查结果会回到原对话。想看两者如何交接，可以在另一个终端运行 `swarx status`，找到任务 ID，再运行 `swarx board --task <id>`，查看谁做了审查、提交了哪些证据。

## 从其他客户端发起任务

只需为**发起任务的客户端**运行对应的接入命令，完成后重新打开客户端。仅用于后台执行的客户端可以跳过这一步。

| 发起任务的客户端 | 接入命令 | 示例请求 |
| --- | --- | --- |
| Antigravity CLI | `swarx setup agy` | `/swarx 请 Codex 审查我的改动。` |
| Codex | `swarx setup codex` | `$swarx 请 Antigravity 复现这个失败用例。` |
| Claude Code | `swarx setup claude` | `/swarx 请 Codex 追查这个错误的来源。` |

接入命令会链接 Swarx 技能。接入 Codex 时还会注册全局 MCP 服务。v0.1.0 在接入 Codex 和 Claude Code 时，默认还会安装会话启动钩子。运行 `swarx setup --help` 可查看当前版本的选项。

后台成员使用独立的驱动。Antigravity 使用 `agy acp`，Codex 使用 `codex-acp`，其他驱动需要显式配置和授权。用 `swarx doctor --json` 检查安装情况，在项目目录运行 `swarx models` 查看可用选项。

## 修复没有通过验收时会发生什么？

仓库的 [CSV 导出端到端测试](tests/e2e/csv_export_e2e_test.go) 用脚本模拟智能体的操作，在真实的 Git 仓库中运行测试，覆盖以下过程。

1. **送验。** 作者修复了订单为空时多导出一行的问题，提交代码版本、样本文件和测试命令。
2. **打回。** 验证员在送验版本上运行测试，发现姓名含特殊字符时仍会导出错误。失败用例回到原作者的会话。
3. **复验。** 作者改用 CSV 写入器，提交修复。验证员检查新版本。
4. **合入。** 对于有验证员的独立分支，负责人代为合入前，Swarx 会核对已验证的提交。如果缺少授权、分支已移动，或目标工作区有未提交改动，合入会暂停。

团队成员可以回查消息板。指定收件人会决定唤醒谁，其他成员仍然能读到消息。

## 源码安装与更新

如需使用当前开发版，请安装 [go.mod](go.mod) 指定的 Go 版本，再从源码安装。

```sh
git clone https://github.com/stillpluto/swarx.git
cd swarx
./install.sh
```

源码安装会链接仓库中的技能文件，请保留克隆目录。更新预编译版时，重新运行安装脚本即可。要指定[发布版本](https://github.com/stillpluto/swarx/releases)，将安装命令中的 `sh "$installer"` 换成 `sh "$installer" v0.1.0` 或其他稳定版标签。用 `command -v swarx` 核对当前使用的程序路径。接入 Codex 时若提示 MCP 注册冲突，原配置会保留，可用 `codex mcp get swarx` 查看。如果 `swarx doctor --json` 显示 `daemon_stale: true`，等在途任务完成后再重启 `swarxd`。

<details>
<summary>维护者 · 打包与发布验收</summary>

在 **Actions → Release → Run workflow** 中输入版本号（如 `v1.2.3`）进行预演。[发布工作流](.github/workflows/release.yml) 在四个运行器上构建，检查包内 CLI、技能接入和守护进程的任务生命周期。预演产物保留一天。推送 `vX.Y.Z` 标签后，四个平台全部通过验收才会发布压缩包、安装脚本、校验清单和版本说明。

在 Apple 芯片的 Mac 上，可以用以下命令复现验收。

```sh
release_dir=$(mktemp -d)
scripts/package-release.sh v0.0.0 "$release_dir"
scripts/verify-release.sh v0.0.0 "$release_dir" darwin-arm64
```

</details>

## 延伸阅读

[设计方案](DESIGN.md) · [权限与审批](docs/policy.md) · [智能体操作指南](skills/swarx/references/operations.md) · [协作实验与待验证问题](docs/agent-communication.md)
