# Swarx

Swarx 让多个编码智能体在本机协作。你可以从常用的客户端派工，也可以在 macOS 工作台里打开终端、查看进度和处理审批。CLI、工作台与客户端共用一个本地守护进程。

## 安装 macOS 工作台

桌面包要求 macOS 13 或更新版本。从发布页下载与 Mac 芯片对应的 ZIP。Apple 芯片选 `Swarx-macos-arm64.zip`，Intel 芯片选 `Swarx-macos-amd64.zip`。如果发布页还没有稳定版，可以先使用下方的源码安装方式。[GitHub Releases](https://github.com/a1yamino/swarx/releases)

解压后，将 **Swarx.app** 拖入「应用程序」再打开。选择「新对话」和项目目录，即可使用普通终端。工作台自带 CLI、技能文件和终端库。要在终端使用同一份 CLI，可运行以下命令。

```sh
export PATH="/Applications/Swarx.app/Contents/MacOS:$PATH"
swarx version
```

桌面包采用临时签名（ad-hoc）。若首次打开时 macOS 提示无法验证开发者，可先用 `shasum -a 256` 计算 ZIP 的摘要，与同一版本 `SHA256SUMS` 中对应的文件核对，再按照 Apple 的说明打开。[Apple 的 Mac 应用打开说明](https://support.apple.com/zh-cn/102445)

工作台每次启动时会在后台检查一次 GitHub 上的最新稳定版。发现新版时，点窗口中的「查看新版」可打开该版本的发布页。也可以随时从菜单选择 **Swarx → 检查更新…**，查看版本比较结果或重试。下载对应芯片的 ZIP 后，退出工作台，用解压出的应用替换「应用程序」中的 Swarx.app。

## 安装或更新 CLI

预编译包适用于 macOS 和使用 glibc 的 Linux，均提供 x86-64 和 ARM64 两种架构。发布第一个稳定版后，下面的命令会自动选择本机架构、校验安装包，并在替换旧版前运行新版 CLI。安装使用当前用户的目录，无需 Go、Git 或管理员权限。

```sh
swarx_installer=$(mktemp) &&
  curl -fsSL https://github.com/a1yamino/swarx/releases/latest/download/install-cli.sh -o "$swarx_installer" &&
  sh "$swarx_installer" &&
  rm -f "$swarx_installer"
```

命令入口是 `~/.local/bin/swarx`。如果终端尚未找到它，执行 `export PATH="$HOME/.local/bin:$PATH"`。用 `swarx version` 查看版本，用 `swarx doctor --json` 查看运行状态。从源码版切换时，可用 `command -v swarx` 核对终端选中的路径。若客户端仍配置了旧版的路径，`setup` 会指出冲突并保留原配置。

更新 CLI 时重跑安装命令。需要固定版本时，从该版本的发布页下载 `install-cli.sh`，执行 `sh install-cli.sh vX.Y.Z`，把参数换成实际标签。如果诊断中出现 `daemon_stale: true`，请等现有终端和任务结束后再重启守护进程。

## 接入智能体

先安装并登录要使用的客户端，再执行对应命令。普通终端可以直接使用。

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

维护者可以在 GitHub 的 **Actions → Release → Run workflow** 中输入计划发布的版本（如 `v1.2.3`）做预演。四个标准运行器分别构建，并从压缩包里启动 CLI、接入技能、运行普通 Shell。两个 macOS 运行器还会检查桌面包签名与启动结果。预演产物保留一天。

确定发布时，把形如 `vX.Y.Z` 的 Git 标签推送到 GitHub。四个平台的验收全部通过后，工作流才会发布安装包、安装脚本、SHA-256 清单和版本说明。普通分支推送不触发打包。[发布工作流](.github/workflows/release.yml)

在本机复现单个平台的打包和验收，可运行以下命令。将最后的 `darwin-arm64` 换成当前平台对应的 `darwin-amd64`、`linux-amd64` 或 `linux-arm64`。

```sh
release_dir=$(mktemp -d)
scripts/package-release.sh v0.0.0 "$release_dir"
scripts/verify-release.sh v0.0.0 "$release_dir" darwin-arm64
```
