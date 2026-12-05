# Swarx 首版实施计划

本计划依据 [DESIGN.md](../DESIGN.md) 与 [Swarm 工作原理](google-swarm.md) 制定，目标是分阶段交付 **Skill-first 基础层**（`swarx` 单二进制 + `SKILL.md`，跑通“修复 CSV 导出”端到端闭环），再交付 **MyGo 原生桌面工作台扩展层**（内嵌 Ghostty + 实时活动流与审批卡片）。

## 一、本机环境与技术基线（已核查）

| 项目 | 本机现状 | 工程含义 |
| --- | --- | --- |
| Go 工具链 | `go1.27.3 darwin/arm64` | 单语言实现 `swarxd`、CLI、MCP Server 与 MyGo GUI；结合 `modernc.org/sqlite` 与 `mygo` 的 `purego` 运行时加载可全程 `CGO_ENABLED=0` |
| Go Module | `github.com/a1yamino/swarx` | 依据当前 `gh auth status` 登录账号 `a1yamino` 确定，便于后续开源发布与 `go install` |
| Git | `git 2.56.0` | 原生支持按需 `git worktree`、独立分支提交与 commit SHA 锚定 |
| Antigravity CLI | `/opt/homebrew/bin/agy` (`1.5.12`) | 内置官方合规 ACP Server：`agy acp --stdio`（支持 `--sandbox`、`--process-per-session`） |
| Codex CLI + ACP | `/opt/homebrew/bin/codex` (`0.169.0`) + `/opt/homebrew/bin/codex-acp` (`@agentclientprotocol/codex-acp@2.8.0`) | 已全局安装 `codex-acp`，同时保留 `npx -y --package=@agentclientprotocol/codex-acp -- codex-acp` 自动回退 |
| 其他本机 CLI | `pi`、`claude` 已安装 | 仅作为候选清单探测目标，**未经用户显式授权绝不自动调用** |
| ACP Go SDK | `github.com/coder/acp-go-sdk@v0.20.0` | 通过 `ConfigOptions`（`SetSessionConfigOption`）与 `Patch[T]` 对接 ACP v1 协议 |
| MyGo + Ghostty | `github.com/egoist/mygo@v0.10.0` + `plugins/terminal` | 底层通过 `purego` 运行时加载 `libghostty-vt`（无需本机安装 Zig），支持自定义 `Conn` 与 `Mirror` 同步终端宿主的 PTY；macOS 原生通知需以 `.app` bundle 形态运行 |

---

## 二、总体架构与工程目录

### 系统拓扑

```mermaid
flowchart LR
  subgraph Clients["客户端层（任意入口共享同一守护进程）"]
    ExtCLI["外部 Agent 客户端（swarx Skill）"]
    CLI["swarx CLI / MCP"]
    GUI["MyGo Native GUI（内嵌 Ghostty + 侧栏）"]
  end

  subgraph Daemon["swarxd（本地常驻守护进程）"]
    API["Unix Socket API（HTTP / SSE / PTY 流）"]
    Coord["Swarm 调度器（消息板 / 游标 / 熔断 / 巡检）"]
    Policy["确定性权限规则引擎（allow / deny / ask + 授权开关）"]
    Prof["Profiles 管理（默认同配置 + 三层收窄）"]
    WT["Git Worktree 管理器（独立分支 / SHA 锚定 / 授权合入）"]
    Store["SQLite（WAL 模式，唯一写权）"]
    ACP["Go 原生 ACP Client 池（coder/acp-go-sdk）"]
  end

  subgraph Workers["后台合规 ACP Server"]
    AGY["agy acp"]
    CDX["codex-acp"]
    More["pi-acp / 其他可配驱动"]
  end

  PTY["独立终端宿主（PTY / 屏幕 / attach）"]
  ExtCLI -->|MCP 或 JSON CLI| CLI
  CLI --> API
  GUI --> API
  API --> Coord
  API --> PTY
  Coord --> Policy
  Coord --> Prof
  Coord --> WT
  Coord --> Store
  Coord --> ACP
  ACP -->|JSON-RPC stdio + 权限回调| AGY
  ACP -->|JSON-RPC stdio + 权限回调| CDX
  ACP -->|JSON-RPC stdio + 权限回调| More
```

### 建议目录结构

```text
swarx/
├── go.mod
├── cmd/
│   ├── swarx/               # 单二进制入口：CLI + 内置 mcp 子命令 + 内置 daemon 子命令
│   └── swarx-gui/           # 扩展层：MyGo Native 桌面工作台（独立二进制，连向 swarxd）
├── internal/
│   ├── protocol/            # 客户端与 daemon 的共享请求/响应/SSE 事件/PTY 帧结构
│   ├── store/               # SQLite schema、迁移、WAL 仓储层
│   ├── profile/             # profiles.yaml 解析、三层合并、本机 CLI 探测与校验
│   ├── policy/              # 确定性权限规则引擎（allow/deny/ask + 不可委托红线 + 委托开关）
│   ├── worktree/            # 按需 Git worktree、独立分支提交、SHA 锚定、授权合入与冲突暂停
│   ├── acp/                 # Go 原生 ACP Client 封装（coder/acp-go-sdk）与驱动适配层
│   ├── swarm/               # 任务/成员状态机、消息板、已读游标、返工熔断、@monitor、换预设续跑
│   ├── ptyhost/             # 前台 PTY 会话托管、服务端 Mirror / 环缓冲与多端 attach/resize
│   ├── daemon/              # Unix Socket HTTP/SSE/WS 服务、生命周期管理与优雅停机
│   └── mcp/                 # 前台与后台 MCP Server（区分负责人工具集与受限成员工具集）
├── skills/
│   └── swarx/
│       └── SKILL.md         # 跨客户端 Skill（触发协作、自然语言配置预设、软约束派工）
└── tests/
    ├── fakeacp/             # 可编程确定性 Fake ACP Server（供快速 CI 与故障注入测试）
    └── e2e/                 # “修复 CSV 导出”夹具仓库与端到端验收测试
```

> [!NOTE]
> 把 `swarx` 做成**单二进制多子命令**（`swarx daemon`、`swarx mcp`、`swarx status/board/...`），基础层用户只需装 1 个二进制 + 1 份 `SKILL.md`；`swarx-gui` 独立在 `cmd/swarx-gui`，避免纯 Skill 用户背上桌面依赖。

---

## 三、核心模块与关键契约

### 1. SQLite 核心表（`~/.local/state/swarx/state.db`）

- `workspaces (id, root_path, project_path, created_at)`：每个执行目录保留独立的 workspace，侧栏按持久化的项目路径归组。
- `tasks (id, workspace_id, title, goal, conventions_json, lead_agent, lead_profile, lead_approval_mode, allow_lead_merge, status, archived, active_worktree_mode, rework_limit, created_at, updated_at)`
  - `archived` 控制对话在侧栏中的分组，默认为否。
  - 任务状态：`active` / `waiting_confirmation` / `waiting_merge` / `completed` / `failed` / `cancelled`。
  - `lead_approval_mode`：`manual` / `lead_delegated` / `always_allow`（随时可开关；控制命中 `ask` 的权限是否允许授权前台 LLM 代为审批或自动持续放行）。
  - `allow_lead_merge`：布尔值（在用户显式授权下允许前台模型调用 `swarm_merge` 代为将已验证的 worktree 分支合入主分支/主工作区）。
- `workers (id, task_id, name, role, profile_id, driver, native_session_id, worktree_path, branch_name, base_sha, head_sha, status, rework_count, last_error, updated_at)`
  - 角色：`fixer` / `verifier` / `general`；成员状态：`starting` / `running` / `idle` / `waiting_permission` / `waiting_clarification` / `failed` / `quota_exhausted` / `stopped`。
- `board_posts (id, task_id, seq, author_id, kind, recipients_json, ref_sha, body, metadata_json, created_at)`
  - `kind`：`brief` / `progress` / `submit_verify` / `verify_pass` / `verify_fail` / `clarification` / `reply` / `escalation` / `monitor_ping`。
- `member_cursors (task_id, member_id, last_read_seq, last_processed_seq, updated_at)`：杜绝重复消费同一批消息。
- `permission_requests (id, task_id, worker_id, tool_name, command_or_path, raw_params_json, matched_rule, decision, decided_by, created_at, resolved_at)`：完整审计谁在何时放行/拒绝了什么操作（`decided_by` 标注 `policy_auto` / `user` / `lead_delegated` / `always_allow`）。
- `pty_sessions (id, workspace_id, task_id, command, cwd, status, created_at)`：桌面端与 `swarx attach` 共享的前台终端记录。

### 2. Profiles 配置与默认策略

- **默认安全策略**：未配置额外预设时，自动合成与当前前台负责人相等的 `self` 预设（预设保留空值；前台派出合成的 `self` 时，随启动请求传递当前回合选中的模型，并在第一轮工作前核对），**绝不静默动用本机其他已装 CLI 的订阅**。
- **合并层级**：`全局 ~/.config/swarx/profiles.yaml` → `项目 <repo>/.swarx/profiles.yaml`（可补充角色或通过 `allow_profiles` 收窄白名单）→ `单次任务白名单`。

要为后台 Codex 成员分开保存会话，在 Swarx 配置目录（默认 `~/.config/swarx`）创建 `worker-codex-home`，文件内容为已存在的 Codex 主目录的绝对路径。可复用已配置登录的独立 CLI 目录。配置应用于之后打开的 Codex ACP 会话和模型探测。恢复旧成员时，Swarx 先按会话 ID 查询配置目录中的 Codex 索引，找不到时沿用守护进程原来的 Codex 主目录。保留配置路径即可在 Swarx 重启后继续恢复分离的会话。
- **校验命令**：`swarx profiles validate` 校验 schema、检查对应驱动二进制/适配可用性（`codex-acp` 优先查 `PATH`，缺失时校验 `npx` 回退可用性），并对不支持 `thinking` 档位的驱动输出明确警告。

### 3. 确定性权限规则引擎与审批委托

- 后台成员经 ACP 发起 `RequestPermission` 时，驱动层按不同驱动的 `ToolCall` 结构提取真实操作类型、命令与目标路径（**不信任模型自报理由**）。
- 规则按顺序匹配（任务开关/规则 → `<repo>/.swarx/policy.yaml` → `~/.config/swarx/policy.yaml` → 内置默认基线），输出三态：`allow` / `deny` / `ask`。
- **内置默认基线（选项 A）**：
  - 工作区/worktree 内的文件读写、本地测试/构建命令与只读 Git 命令默认 `allow`；
  - 越界路径（含符号链接逃逸）、敏感凭证目录（如 `~/.ssh`、`~/.aws`）、`git push`（含 `--force`）、大范围破坏性删除及其他未知高危命令默认 `ask` 或 `deny`。
- **挂起与委托/持续同意开关**：
  - 命中 `ask` 时，ACP 连接内直接阻塞该工具回调；其他成员不受影响继续执行。
  - 若当前任务处于 `always_allow`（“持续同意”模式开启），且操作未触及硬 `deny` 规则，规则引擎直接放行并记 `decided_by = always_allow`（随时可通过 CLI / MCP / 桌面端关闭回退为 `lead_delegated` 或 `manual`）。
  - 处于 `manual` 或 `lead_delegated` 时，挂起事件同步推送给 `swarm_wait` 与任务收件箱：用户可通过 `swarx approve` / 桌面端审批卡片处理；在开启 `lead_delegated` 时，前台负责人也可直接调用 `swarm_approve` 代为放行/拒绝。

### 4. MCP 工具与 JSON CLI 契约

- **前台负责人工具集**（`swarx mcp` 与等价 `swarx --json ...` CLI）：
  - `swarm_list_profiles`：返回当前任务已授权且本机可用的成员名册及描述。
  - `swarm_create_task` 使用 `worktree_mode` 设置任务级工作树策略，审批与合入授权取自用户策略。`swarm_spawn` 通过 `role` 指定成员角色，可用 `worktree` 单独覆盖成员工作树策略。两级策略均支持 `auto|on|off`。
  - `swarm_status` 与 `swarx status --json` 的成员记录包含实际目录 `worktree_path` 和范围 `worktree_scope`（`shared` 或 `isolated`）。`worktree_requested` 记录成员请求中的显式覆盖，`worktree_mode` 记录派工时采用的成员模式或继承的任务模式。准备成功后，`worktree_reason` 给出选择原因。`task_root_git_kind` 和 `task_root_branch` 记录派工时任务根的 Git 类型和分支，任务根处于分离 HEAD 时仅记录类型。`branch_name` 记录成员专属分支。历史记录可能仅有范围和目录。
  - `swarm_wait`：阻塞等待首个需要前台处理或关注的事件（权限挂起 `permission_requested`、设计澄清 `clarification_requested`、返工熔断 `rework_escalated`、合并冲突 `merge_conflict`、验证完成 `ready_for_lead` 或超时心跳），返回结构化事件，避免前台盲轮询。
  - `swarm_inbox` / `swarm_post` / `swarm_assign` / `swarm_reply`：拉取未读事件、发送协调消息、给一名成员追加交付、回复设计澄清。
  - `swarm_approve` / CLI `swarx approve-mode`：在用户授权前台或持续同意开关控制下，执行单次权限放行/拒绝或动态开关 `manual` / `lead_delegated` / `always_allow` 模式。
  - `swarm_merge` / `swarm_worker(action=switch_profile)` / `swarm_complete`：在用户授权前提下由前台代为将通过验证的 worktree 分支合入主分支/主工作区（未授权或遇冲突则暂停于 `waiting_merge`）、换预设续跑失败成员、终审完工。
- **后台成员工具集**（通过 ACP `NewSessionRequest.McpServers` 注入，经 Spike 0.1 实测两个主力驱动均原生支持）：
  - `worker_post`、`worker_submit_verify`（将当前 worktree 改动提交至成员独立分支并采集 `git rev-parse HEAD` / patch 摘要作为版本锚点）、`worker_integration_snapshot`（共享工作区验证员在测试前记录整仓版本与覆盖的送验帖号）、`worker_report_verify`（单项或整体验收的 `pass` / `fail` 与可复查的证据）、`worker_ask_lead`（抛出设计/业务澄清问题）、`worker_read_board`、`worker_diff`。
  - 后台成员**无权**调用 `swarm_complete`、`swarm_approve`、`swarm_merge` 或修改权限规则。

### 5. 状态流转与返工/合入闭环

```mermaid
stateDiagram-v2
  [*] --> Running: 负责人派工
  Running --> WaitingPermission: ACP 权限命中 ask（未开 always_allow）
  WaitingPermission --> Running: 用户或授权前台批准/拒绝继续
  Running --> WaitingClarification: 抛出设计问题 @lead
  WaitingClarification --> Running: 负责人或用户答复
  Running --> Verifying: 提交独立分支 + 锚点 SHA 送验
  Verifying --> Running: 验证失败且返工 < 3 轮（唤回原作者）
  Verifying --> Escalated: 返工达到上限 3 轮（熔断升级）
  Verifying --> Merging: 验证通过且 SHA 未漂移
  Merging --> WaitingMerge: 未授权代合入 / 主工作区脏改动 / 合并冲突
  WaitingMerge --> ReadyForLead: 用户授权或解决冲突后合入
  Merging --> ReadyForLead: 已授权且自动合入成功
  ReadyForLead --> Completed: 负责人终审确认完工
```

---

## 四、分阶段实施路线

### Phase 0：前置技术 Spike（锁定接口假设，实测进展如下）

- **Spike 0.1 — ACP 驱动实测（已完成实测，结果已锁定）**：
  - 使用 `github.com/coder/acp-go-sdk@v0.20.0` 实测 `/opt/homebrew/bin/agy acp --stdio`（`1.5.12`）与 `codex-acp`（`@agentclientprotocol/codex-acp@2.8.0`，同时实测 `npx -y --package=@agentclientprotocol/codex-acp -- codex-acp` 回退初始化约 `10s`），以下全部通过：
    1. **`Initialize` 与能力声明**：双方均返回 `loadSession: true`、`sessionCapabilities.resume`；
    2. **`NewSession` + Stdio `McpServers` 注入**：`agy` 与 `codex-acp` 均成功拉起并初始化 stdio MCP Server、完成 `tools/list` 并在 prompt 驱动下成功调用自定义工具返回结果（注：`agy` 会为注入工具加 `mcp_<server>_<tool>` 前缀且同样受权限回调管控）；
    3. **流式 `SessionUpdate` 与真实参数**：双方均稳定输出 `agent_message_chunk`、`tool_call`、`tool_call_update`；`RequestPermission` 中可不依赖自然语言自述直接读取真实命令/参数，但字段结构有驱动差异（`agy` 的 `rawInput` 使用 `CommandLine`，`codex-acp` 使用 `command` + `cwd`），Phase 2 驱动适配层需统一归一化；
    4. **`RequestPermission` 挂起与拒绝/放行**：`agy` 默认 `default` 模式每次工具均触发 `RequestPermission`；`codex-acp` 默认 `agent` 模式自动放行工作区内操作，在切至严格模式（如 `read-only`）或触发外部操作时回调 `RequestPermission`；挂起 `1.5s` 后返回 `reject_once` / `allow_once` 均被双方准确执行；
    5. **模型与思考档位切换**：`acp-go-sdk@v0.20.0` 通过 `ConfigOptions`（`SetSessionConfigOption`）下发配置（不再使用旧版 `session/set_model`），双方均支持通过 `category: "model"` 与 `category: "thought_level"` 动态切换（`agy` 配置 ID 为 `thought_level`，`codex-acp` 为 `reasoning_effort`）；
    6. **跨进程会话续接**：关闭进程 1 后在新进程 2 调用 `session/load` 传入 `sessionId` 与 `cwd`，双方均成功恢复上下文并准确回忆先前对话 Token。
- **Spike 0.2 — MyGo Native UI + Ghostty 核查（源码已核查，待开工后运行端到端单测）**：
  - **已从 `github.com/egoist/mygo@v0.10.0` 源码确认的事实**：
    1. **中文 IME 支持**：`internal/darwin/surface.go` 与 `surface_input.go` 实现了 macOS `NSTextInputClient`（`setMarkedText:selectedRange:replacementRange:` / `insertText:replacementRange:`），`plugins/terminal/view.go` 与 `paint.go` 实现了 `ui.InputCompose` 与终端光标处 `drawPreedit` 组合文本绘制；
    2. **防 TUI 重连光标错位**：`plugins/terminal` 原生提供 `terminal.NewMirror()` / `m.Frame()`，配合窗口端 `Conn` + `ResizeByConn: true` 可由守护进程维护真实 VT 屏幕并向重连窗口逐单元格同步帧（官方中文文档明确指出单纯靠快照重放字节流会导致相对光标重绘 TUI 错位）；
    3. **macOS 系统通知约束**：`internal/darwin/notify.go` 中 `NotificationsSupported()` 校验进程是否处于带 `CFBundleIdentifier` 的 `.app` bundle 中；裸 CLI 二进制下会返回 `ErrUnsupported`，桌面端使用 `swarx-gui --bundle-app` 生成带该标识的 `.app` 以启用原生 `UNUserNotificationCenter` 通知。
  - **待开工第一步补跑**：在正式开始 Phase 1 之前，运行 `CGO_ENABLED=0 go test` 验证 `libghostty-vt` 自动下载加载、自定义 `Conn` + `Mirror` PTY 断连重连、以及 `ui/markdown` 渲染超长 Diff 与中文文本。

### Phase 1：基础骨架、持久化、配置与规则引擎

- 初始化 Go module（`github.com/a1yamino/swarx`）、基础 CLI 框架与 `internal/protocol`。
- 实现 `internal/store`（SQLite WAL + 自动迁移 + 并发访问测试，含 `lead_approval_mode` 与 `allow_lead_merge` 字段）。
- 实现 `internal/profile`：
  - 默认同配置合成逻辑 + 本机 CLI 候选扫描（`codex-acp` 优先 `PATH`、回退 `npx`）；
  - `profiles.yaml` 三层加载/合并；
  - `swarx profiles list / set / allow / validate`（支持 JSON 输出，方便纯 Skill 场景下前台 Agent 替用户 L1 一句话配置）。
- 实现 `internal/policy`：
  - `policy.yaml` 加载与选项 A 默认基线（工作区内读写/测试放行、越界/凭证/`git push`/大范围删除进 `ask` 或 `deny`）；
  - 路径归属校验（`filepath.EvalSymlinks` 防符号链接逃逸）、三态判定引擎、`manual` / `lead_delegated` / `always_allow` 模式切换与完整审计落库。

### Phase 2：`swarxd` 调度核心 + Go ACP 运行时 + 按需 Worktree

- 实现 `internal/acp`：基于 `coder/acp-go-sdk@v0.20.0` 封装驱动接口与客户端池（内置 `antigravity` 与 `codex` 适配器，归一化 `CommandLine` vs `command`/`cwd`、对齐 `thought_level` vs `reasoning_effort`、统一 `ConfigOptions` 设置、预留 `pi-acp` 与非 ACP 扩展位），识别配额耗尽与驱动异常错误类型。
- 实现 `internal/worktree`：
  - 共享模式 vs 按需 `git worktree add`；
  - **独立分支提交与版本锚定**：worktree 成员提交改动到各自独立分支（`swarm/<task>/<worker>`），记录不可变 commit SHA 并校验验证期间是否漂移；
  - **授权合入**：验证通过后若已获用户授权（`allow_lead_merge=true`），前台/调度器尝试无冲突合入主分支/主工作区；若未授权、存在合并冲突或主工作区有脏改动冲突，立即安全中止并置 `waiting_merge` 保留 worktree 与分支。
- 实现 `internal/swarm`：
  - 追加式消息板 + 显式 `recipients` 路由 + `member_cursors` 已读/已处理推进；
  - 修复 → 验证 → 失败唤回原作者 → 3 轮熔断升级状态机；
  - `@monitor` 静默巡检定时器（任务未完成且无活跃成员时触发提醒）；
  - 换预设续跑（优先同驱动 `session/load`；跨预设或驱动变更时将目标、约定、关键消息板历史与最新失败/Diff 摘要注入新成员会话接力）。
- 实现 `internal/daemon`：Unix Socket 服务、PID/锁文件、客户端触发懒启动、优雅退出与孤儿进程清理。

### Phase 3：Skill-first 闭环（CLI + MCP Server + `SKILL.md`）

- 实现 `internal/mcp`：提供完整前台负责人工具集（含 `swarm_approve`、`swarm_merge`；任务审批模式可在工作台或 CLI `approve-mode` 调整）与受限后台成员工具集；同步暴露等价 `swarx --json` CLI 子命令（兼容不支持 MCP 的客户端）。
- 完善 `swarx` CLI：`status`、`board`、`diff`、`approve`、`approve-mode`、`reply`、`merge`、`switch`、`doctor`、`daemon`。
- 编写 `skills/swarx/SKILL.md`：
  - 指导前台通过 `swarm_list_profiles` 查看授权成员；
  - 引导 L1 自然语言增量配置（未提及项默认沿用官方配置、不擅自启用未授权订阅）；
  - 明确权限授权与合入授权询问话术（用户可授权前台代批或随时开启/关闭“持续同意”，也可授权验证通过后由前台代为合入各自分支）；
  - 软约束不自建子代理、派工后合理使用 `swarm_wait` 接管权限挂起、设计问题回流与冲突通知。
- **里程碑 1（基础路径验收）**：跑通“修复 CSV 导出”纯 Skill + CLI 全流程端到端测试。

### Phase 4：MyGo 原生桌面工作台（扩展层）

- 实现 `internal/ptyhost`：由独立终端宿主持有前台 PTY 和 `terminal.Terminal`，`swarxd` 通过 Unix socket 转发附着与 resize。交互查看使用 Mirror，raw 字节流保留有限回放。正式 CLI 包自带 Ghostty 库。[终端保留](terminal-retention.md)
- 实现 `cmd/swarx-gui`（MyGo Native UI，通过 `swarx-gui --bundle-app` 打包 `Swarx.app`，完整交付步骤见 [本地交付规则](../AGENTS.md)）：
  - **项目与对话**：左侧按项目展开或收起对话。点击对话切换前台终端，项目旁的加号在项目目录直接打开普通终端。右键菜单支持归档、恢复、删除对话，以及删除整个项目的记录。需要用户处理的对话提供直接跳转入口。主区采用 Ghostty，通过守护进程连接独立宿主上的 PTY。
  - **Swarm 面板**：Board 显示协作消息和待处理事项，Members 提供成员列表、控制台和派工入口，Diff 可按文件查看变更并处理合入。普通对话默认收起面板。
  - **常驻体验**：macOS 工作台启动独立的 `Swarx Tray.app`，由它显示状态栏图标和原生系统通知。退出工作台后，托盘仍可查看待办并打开工作台。退出任一界面进程时，`swarxd`、独立终端宿主及在途成员继续运行。
- **里程碑 2（扩展路径验收）**：跑通 MyGo 桌面工作台连接同一 `swarxd` 的完整端到端验收。

---

## 五、测试与验证策略

1. **核心业务逻辑集成测试（每阶段同步交付）**
   - **规则引擎与审批委托**：验证工作区外路径、符号链接逃逸、高危命令红线、项目规则覆盖全局规则，以及 `manual` / `lead_delegated` / `always_allow` 三种审批模式切换与 `decided_by` 审计落库。
   - **消息板与游标**：验证按成员 `last_processed_seq` 精确唤醒，不重复投递已处理帖子。
   - **按需 Worktree 分支与授权合入**：在真实临时 Git 仓库中测试独立分支提交、验证期间 SHA 漂移拒绝合入、未授权时暂停于 `waiting_merge`、获用户授权后无冲突自动合入、主工作区存在未提交冲突改动时安全暂停且不丢用户改动。
   - **调度故障注入（基于 `tests/fakeacp`）**：确定性复现验证失败唤回、3 轮返工自动熔断、`RequestPermission` 阻塞审批期间其他成员并发推进、设计问题经 `swarm_wait` 回流、配额耗尽后换预设带上下文续跑、`@monitor` 静默唤醒。
2. **首版 E2E 验收套件（“修复 CSV 导出”夹具项目）**
   - 在 `tests/e2e/fixtures/csv-export/` 构建一个含真实 Bug（如空订单导出多出空行 / 特殊字符未转义）的小型测试项目与可复现验收脚本：
     - **自动化快速 E2E**（`go test ./tests/e2e/...`）：驱动真实 `swarxd` + `swarx` CLI/MCP + 真实 Git 仓库 + `fakeacp`，每次改动秒级回归，保留 SQLite 快照与消息板日志作为可检视产物。
     - **真机端到端验收**（`AGY` + `codex-acp`）：在 Antigravity 中以 `/swarx` 跑通基础路径，再打开 MyGo 桌面工作台验证同进程接管、关窗后台续跑与重开恢复。

---

## 六、已确认的产品与工程决策

1. **Go Module 路径**：采用 GitHub 路径 `github.com/a1yamino/swarx`（依据当前 `gh auth status` 登录账号 `a1yamino`）。
2. **`codex-acp` 安装与调用策略**：已全局安装 `@agentclientprotocol/codex-acp@2.8.0`；运行时优先查找 `PATH` 中的 `codex-acp`，未找到时自动回退 `npx -y --package=@agentclientprotocol/codex-acp -- codex-acp`。
3. **开工顺序**：先完成 Phase 0 前置技术 Spike（补跑完 Spike 0.2 运行时实测）锁定接口假设后，再推进 Phase 1–4 实施。
4. **纯 Skill 权限确认与持续同意开关**：允许用户显式授权前台负责人 LLM 代为同意权限请求（`swarm_approve`），并支持随时开启/关闭**“持续同意（always-allow）”模式**以保证任务流畅，所有审批动作均完整写入 `permission_requests` 审计日志。
5. **规则引擎默认基线**：采用**选项 A**——工作区/worktree 内文件读写、本地测试/构建命令与只读 Git 命令默认 `allow`；越界路径（含符号链接逃逸）、敏感凭证目录、`git push`、大范围破坏性删除及其他未知高危命令默认 `ask` 或 `deny`。
6. **Worktree 提交与合入策略**：独立 worktree 成员先提交到各自独立分支（作为不可变 SHA 锚点）；在用户显式授权的情况下，验证通过后由前台模型代为合入主分支/主工作区；未授权或遇到冲突时暂停于 `waiting_merge` 保留分支与 worktree。
