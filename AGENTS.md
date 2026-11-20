# Open Swarm 开发与交付规范（AGENTS.md）

本项目采用纯 Go 单栈实现本地多智能体协作运行时与原生桌面工作台。详细架构与实施基线见 [DESIGN.md](DESIGN.md)、[实施计划](docs/implementation-plan.md) 与 [Swarm 工作原理](docs/google-swarm.md)。

---

## 一、开发阶段默认本地交付规则

在每次修改并验证通过任何可运行代码（CLI、守护进程、MCP 或桌面端）后，**默认必须交付完整、自包含的独立二进制到本机可直接使用的位置**（严禁要求用户依赖 `go run` 或临时开发脚本运行）：

1. **构建完整独立二进制（全程 `CGO_ENABLED=0`）并默认把 CLI 加入 `PATH`**：
   - 使用 `CGO_ENABLED=0 go install ./cmd/open-swarm ./cmd/open-swarm-gui` 将完整的独立二进制 `open-swarm` 与 `open-swarm-gui` 安装到 `$(go env GOBIN)`（若 `GOBIN` 为空则为 `$(go env GOPATH)/bin`，本机默认为 `/Users/pluto/go/bin`，已在 `$PATH` 中）。
2. **默认将完整自包含的桌面 App 安装到 `/Applications/OpenSwarm.app`**：
   - 在临时 staging 目录使用 `open-swarm-gui --bundle-app` 生成 macOS `.app` bundle；
   - 必须把同架构完整 `open-swarm` 二进制一并拷入 `OpenSwarm.app/Contents/MacOS/open-swarm`（使 `.app` 双击启动即可自动懒启动 `open-swarmd`，不依赖外部环境）；
   - 确保 `Contents/Resources/libghostty-vt.dylib` 与 `Contents/Info.plist`（含 `CFBundleIdentifier` 以启用 macOS 原生系统通知）齐全；
   - 执行 `codesign --force --deep --sign -` 完成 ad-hoc 深度签名后，覆盖安装到 `/Applications/OpenSwarm.app`；
   - 使用临时目录 staging，不在仓库内残留编译出的二进制或 `.app` 目录。

### 标准一键安装与自检命令

```bash
set -euo pipefail
cd /Users/pluto/open-swarm

# 1. 构建并安装完整独立二进制到 PATH
CGO_ENABLED=0 go install ./cmd/open-swarm ./cmd/open-swarm-gui

BIN_DIR="$(go env GOBIN)"
if [ -z "$BIN_DIR" ]; then
  BIN_DIR="$(go env GOPATH)/bin"
fi

# 2. 在临时目录打包自包含的完整 OpenSwarm.app 并签章安装到 /Applications
STAGE="$(mktemp -d /tmp/open-swarm-app-stage.XXXXXX)"
trap 'rm -rf "$STAGE"' EXIT

"$BIN_DIR/open-swarm-gui" --bundle-app "$STAGE/OpenSwarm.app"
cp "$BIN_DIR/open-swarm" "$STAGE/OpenSwarm.app/Contents/MacOS/open-swarm"
chmod 0755 "$STAGE/OpenSwarm.app/Contents/MacOS/open-swarm"
codesign --force --deep --sign - "$STAGE/OpenSwarm.app"

rm -rf /Applications/OpenSwarm.app
cp -R "$STAGE/OpenSwarm.app" /Applications/OpenSwarm.app

# 3. 交付后必查
which open-swarm open-swarm-gui
open-swarm doctor --json
/Applications/OpenSwarm.app/Contents/MacOS/open-swarm doctor --json
/Applications/OpenSwarm.app/Contents/MacOS/open-swarm-gui --verify-startup
codesign --verify --deep --strict /Applications/OpenSwarm.app
```

---

## 二、构建与测试命令

```bash
# 静态检查（零 CGO）
CGO_ENABLED=0 go vet ./...

# 全仓单测与自动化 E2E
CGO_ENABLED=0 go test -count=1 ./...

# 全仓竞态检查
go test -count=1 -race ./...
```

---

## 三、关键架构与安全红线

- **全程零 CGO**：依赖 `modernc.org/sqlite` 与 `egoist/mygo` 的 `purego` 运行时加载，所有包、单测与产物构建均需保持 `CGO_ENABLED=0` 可用。
- **绝不擅自调用未授权本机 CLI**：本机仅 `agy` 与 `codex-acp` 为默认可接入驱动；对未授权本地 CLI（如 `pi`、`claude`）的候选探测**仅允许使用 `exec.LookPath`**，未经用户显式授权严禁执行。
- **MyGo 生命周期约束**：所有涉及原生后端的调用（`mygo.NotificationsSupported`、`mygo.NewTray`、`mygo.NewWindow`）必须放在 `mygo.App.WhenReady(...)` 回调内执行；`UNUserNotificationCenter` 仅在带 `CFBundleIdentifier` 的 `.app` bundle 中启用。
- **权限规则引擎与审计边界**：配置分层合并（全局 → 项目 → 单次任务开关），硬 `deny` 规则（如敏感凭证目录 `~/.ssh`/`~/.aws`/`~/.gnupg`、高危强制操作）**绝不可**被 `always_allow` 模式绕过；所有审批决定必须完整记录 `decided_by`（`policy_auto` / `user` / `lead_delegated` / `always_allow`）。
- **Git Worktree 与合并边界**：按需隔离 worktree 时，成员改动必须先提交至各自独立分支以形成不可变 commit SHA 锚点；验证期间发生 SHA 漂移、主工作区存在未提交冲突改动、或未获 `allow_lead_merge` 授权时安全暂停并保留 worktree，绝不丢失用户未提交修改。
- **Git 操作规范**：未经用户明确指令，不自动执行 `git commit`、`git push` 或修改提交历史。
