# Swarx

Swarx 让多个编码智能体在本机协作。你可以从惯用的客户端（Codex、Antigravity CLI、Claude Code 等）通过 Skill、MCP 或 CLI 派工、验收和收回结果；所有入口共用同一个按需启动的本地守护进程 `swarxd`。

## 安装或更新 CLI

预编译包适用于 macOS 和使用 glibc 的 Linux，均提供 x86-64 和 ARM64 两种架构。发布稳定版后，下面的命令会自动选择本机架构、校验安装包，并在替换旧版前验证新版 CLI。安装使用当前用户的目录，无需 Go、Git 或管理员权限。

```sh
swarx_installer=$(mktemp) &&
  curl -fsSL https://github.com/a1yamino/swarx/releases/latest/download/install-cli.sh -o "$swarx_installer" &&
  sh "$swarx_installer" &&
  rm -f "$swarx_installer"
```

命令入口是 `~/.local/bin/swarx`。如果终端尚未找到它，执行 `export PATH="$HOME/.local/bin:$PATH"`。用 `swarx version` 查看版本，用 `swarx doctor --json` 查看运行状态。从源码版切换时，可用 `command -v swarx` 核对终端选中的路径。若客户端仍配置了旧版的路径，`setup` 会指出冲突并保留原配置。

更新 CLI 时重跑安装命令。需要固定版本时，从该版本的发布页下载 `install-cli.sh`，执行 `sh install-cli.sh vX.Y.Z`，把参数换成实际标签。若诊断出现 `daemon_stale: true`，请在在途协作任务结束后重启 `swarxd`。

## 接入智能体

先安装并登录要使用的客户端，再执行对应命令按需接入：

| 客户端 | 接入命令 | 在客户端中发起任务 |
| --- | --- | --- |
| Codex | `swarx setup codex` | `$swarx 帮我拆分这个任务` |
| Antigravity CLI | `swarx setup agy` | `/swarx 帮我拆分这个任务` |
| Claude Code | `swarx setup claude` | `/swarx 帮我拆分这个任务` |

## 从源码安装

安装仓库指定版本的 Go，然后在终端执行以下命令。源码安装会将技能链接到当前仓库，请保留克隆目录。[Go 版本](go.mod)

```sh
git clone https://github.com/a1yamino/swarx.git
cd swarx
./install.sh
```

## 发布版本

维护者可以在 GitHub 的 **Actions → Release → Run workflow** 中输入计划发布的版本（如 `v1.2.3`）做预演。四个标准运行器分别构建，并从压缩包里启动 CLI、接入技能、运行守护进程并完成一次真实任务冒烟。预演产物保留一天。

确定发布时，把形如 `vX.Y.Z` 的 Git 标签推送到 GitHub。四个平台的验收全部通过后，工作流才会发布安装包、安装脚本、SHA-256 清单和版本说明。普通分支推送不触发打包。[发布工作流](.github/workflows/release.yml)

在本机复现单个平台的打包和验收，可运行以下命令。将最后的 `darwin-arm64` 换成当前平台对应的 `darwin-amd64`、`linux-amd64` 或 `linux-arm64`。

```sh
release_dir=$(mktemp -d)
scripts/package-release.sh v0.0.0 "$release_dir"
scripts/verify-release.sh v0.0.0 "$release_dir" darwin-arm64
```
