# Swarx 设计方案

Swarx 在本机运行多智能体协作任务。用户在惯用的 Agent 客户端中通过 Skill、MCP 或 CLI 派工、追踪进度、处理审批并收回结果，所有入口共享同一个按需启动的本地守护进程 `swarxd`。分工与返工机制参考 Google Antigravity 的做法。[Swarm 工作原理](docs/google-swarm.md) · [审批与权限配置](docs/policy.md) · [实施计划](docs/implementation-plan.md) · [交互演进需求](docs/interaction-evolution.md)

## 使用形态

CLI 与 MCP 服务共享任务记录与实时事件流（`GET /v1/events` SSE）。

| 层级 | 入口 | 定位与能力 |
| --- | --- | --- |
| 技能与 MCP | `SKILL.md`、`swarx mcp` | 在 Codex 中输入 `$swarx` 或从 `/skills` 选择技能，在 Antigravity 和 Claude Code 中输入 `/swarx`，在 Pi 中输入 `/skill:swarx`。技能默认显式调用。前台负责人使用 15 个 Lead 工具，后台成员使用 7 个 Worker 工具。需要访问守护进程的请求会按需启动 `swarxd`。 |
| 命令行层（内置） | `swarx` CLI | 涵盖任务协作（`create`/`spawn`/`assign`/`wait`/`status`/`board`/`inbox`/`post`/`reply`/`diff`/`approve`/`approve-mode`/`merge`/`stop`/`retry`/`switch`/`complete`/`reopen`/`takeover`）、预设与策略（`profiles`/`models`/`current-model`/`policy`）及运维诊断（`daemon`/`mcp`/`setup`/`doctor`/`version`）。 |

### 在 Codex、Antigravity 或 Claude Code 中启用

从仓库根目录运行 `./install.sh`，安装单二进制 `swarx` CLI，并将仓库技能软链至 Swarx 自有数据目录 `~/.local/share/swarx/skills/swarx` 供 `swarx setup` 跨目录定位；安装过程不改动任何外部客户端配置、不依赖 Python。

- **按需接入客户端技能与 MCP**：
  - Codex：运行 `swarx setup codex`（链接 `~/.agents/skills/swarx`，并在项目目录外校验并注册全局 MCP 服务；若已有冲突的同名配置则提示并保留，可用 `codex mcp get swarx` 检查）。随后在 Codex 中输入 `$swarx 帮我拆分这个任务` 或在 `/skills` 选择 `swarx`。
  - Antigravity CLI：运行 `swarx setup agy` 链接 `~/.gemini/config/skills/swarx`。
  - Claude Code：运行 `swarx setup claude` 链接 `~/.claude/skills/swarx`，随后在前台输入 `/swarx` 和任务。

## 前台对话与后台成员

模型和认证沿用各 Agent CLI 的本地配置。任务以 `lead_owner` 记录负责人来源，例如外部客户端会话（`codex:`/`agy:`/`claude:`/`external:`）、Shell 会话或 MCP 连接。来自其他会话的负责人可以查看进度，接管后才可代表任务派工（执行 `swarx takeover --task <id> --from <当前负责人>`）。

空任务可以原地复用。已完工的任务可以通过 `swarm_reopen`、`swarx reopen` 或 `swarx create-task --reuse-task` 开启新一轮。向已完工任务派出新成员或发送普通消息也可触发重开。系统递增 `round`，按轮次区分同名成员并保留历史。

| 角色 | 运行方式 | 约束与交互行为 |
| --- | --- | --- |
| 前台负责人 | 运行在用户当前客户端或普通终端内（不走 ACP）。 | 负责人通过 `SKILL.md` 引导，调用 Swarx 提供的 MCP 工具或本地 CLI 完成派工、追加指派、等待事件、收件与完工判定。 |
| 后台成员 | 由 `swarxd` 通过统一驱动抽象调度后台会话：内置 Go 原生 ACP Client（`agy acp` 与 `codex-acp`）及原生非 ACP RPC 驱动（`pi --mode rpc`，内嵌 JS 桥接扩展注入 Worker MCP 与工具权限拦截，兼容 `pi-acp` 别名）；另提供自定义 ACP 适配器与非 ACP 接口位（`claude` 等其他本地 CLI 仅作 `exec.LookPath` 候选探测，未经显式授权与配置不执行）。 | 提示词软约束成员不自建子代理，允许成员按需自行完成子任务。每个成员拥有独立会话，使用专属 Worker MCP 工具交付与汇报；支持运维操作（停止、重试、换模型/驱动续跑）以及向成员发送定向消息。待命成员收到指令后可被唤醒。 |

## 可用成员配置（Profiles）

任务可使用本机已授权的驱动。具名预设与项目、任务白名单进一步限定可选模型。

- **前台模型与驱动授权**。前台负责人按分工决定是否派出成员。派出合成的 `self` 成员时可传入前台选中的模型 ID，也可在 CLI 中用 `--foreground-model current` 读取它。省略模型时沿用驱动配置。其他驱动须经授权才能运行。
- **可读结构与默认继承**：每条预设包含具名 `id`、`agent`（必填）、`model`（可选）、`thinking`（可选）、`best_for`（自然语言描述擅长的工作）及 `fallback`（可选，参与预设校验，作为额度耗尽或异常时人工/前台显式切换的参考预设，运行时不会静默自动触发）。前台通过宿主提供的回合信息或本地读取适配（`swarx current-model` / `--foreground-model current`）取得模型 ID，随合成 `self` 的启动请求传递；指定前台模型时，后台驱动在首轮工作前核对生效值，预设文件保持原样。其余未指定的模型和推理档位沿用对应驱动配置；驱动不支持 `thinking` 或档位未知时，`swarx profiles validate` 给出警告。
- **优先自然语言配置**：无需手写配置文件，也不用一次说清所有字段。用户只需在对话里用自然语言表达偏好（如“把 codex 也加进来负责验证”“加个高思考的 codex”），由前台 Agent 理解意图、对未描述项留空沿用默认配置并自动补全简洁描述，通过 `swarx profiles set/allow` 写入 `profiles.yaml` 后调用 `swarx profiles validate` 校验确认；高级用户也可随时手改（支持 map 或 list YAML 形态）。
- **派工授权范围**：配置按“全局（`~/.config/swarx/profiles.yaml`）→ 项目覆盖/白名单（`<repo>/.swarx/profiles.yaml`）→ 单次任务限定”合并。前台通过 `swarm_list_profiles` 或 `swarx models` 获取当前任务已授权且本机可用的成员名册及运行时模型目录（目录查询不发送工作提示，并在 SQLite 缓存、建任务时预热），可用具名预设派工，也可按 `agent`/`model`/`thinking` 临时直选；临时选择随成员保存，重试时重新核对授权。配置了项目或任务白名单时，直选必须精确匹配有效预设。

## 分工、工单、返工与按需工作树

调度与协作遵循确定性优先原则：`SKILL.md` 指导负责人如何拆分与派工，`swarxd` 强制执行收件人路由、工单状态、权限规则与完工门禁。

- **消息板、工单与巡检**：任务内维护追加式消息板，支持通过 `recipients` 定向投递（支持具体成员名或 `lead`/`user`/`all`/`verifiers`/`fixers`/`generals`，正文 `@name` 仅作文本），按成员记录已读与已处理游标，待命成员不消耗 token。除初始 `brief` 外，支持用 `swarm_assign` / `swarx assign` 向已有成员追加实现（`implementation`）或独立复核（`review`）工单；任务未完而全队静默时由 `@monitor` 触发巡检提醒，并跟踪超时未验提交与工作区变更后的审查重检。
- **送验版本**。独立分支以提交 SHA 标识送验版本。共享目录记录工作区或指定路径的内容摘要。多人在同一目录工作时，验证员可用 `worker_integration_snapshot` 记录提交序号和当时的工作区内容摘要，再执行整体验收。报告和结单时会检查内容是否变化。[整体验收实现](internal/swarm/integration_verification.go)
- **返工上限**。单项验证失败会将原因发给原作者。单项验证通过后，该成员的失败计数归零。某成员连续失败达到上限（默认第 3 次）时，任务转为等待负责人确认。整体验收结果直接发给负责人。
- **结单条件**。`swarm_complete` 检查仍在运行或等待处理的成员、未验提交、未完工单及失败的整体验收结果。负责人可说明原因，接受直接发给自己、未指定验证员且未被判失败的提交。要提前结束协作，须显式请求中断。
- **换模型/驱动续跑**：成员遭遇配额耗尽（`quota_exhausted`）或运行失败时，前台或用户可通过 `swarm_worker(action="switch_profile")` 或 `swarx switch` 切换预设续跑；同驱动且会话可加载时优先用 `session/load` / `session/resume` 恢复原上下文，跨驱动或不可加载时新建会话并注入结构化交接上下文（任务目标、约定、失败原因、工单状态、关键消息板与最新 diff）。
- **工作树与合入**。在 Git 仓库中，`auto` 默认让首个写入成员使用共享目录。已有写入成员时，新写入成员使用独立工作树。未单独指定工作树模式的验证员默认使用共享目录。独立分支通过验证后，服务端检查 `allow_lead_merge`、已验证 SHA 和目标工作区状态。缺少授权、分支已移动、工作区有未提交改动或合并冲突时，任务进入 `waiting_merge`。临时工作树在确认已合入或显式丢弃后清理。

## 等待确认与事件回流

守护进程分别处理**权限审批**与**设计/业务澄清**两条路径；仅受影响的工作等待，其他成员继续推进。

| 阻塞类型 | 触发与路由 | 处理方式 |
| --- | --- | --- |
| 权限审批 | ACP 或 Pi RPC 驱动提交命令、路径或工具范围，守护进程按全局与项目策略评估。 | 硬拒绝立即生效并记录审计。需要确认的请求经 `swarm_wait` 和收件箱送达。用户可以手动处理，也可以授权负责人处理可委托请求。`always_allow` 仍执行硬拒绝，标为 `non_delegable` 的待决请求须由用户决定。每项决定记录 `decided_by`（`policy_auto`、`user`、`lead_delegated` 或 `always_allow`）。 |
| 设计/业务类问题 | 后台成员缺少需求依据或面临设计取舍，调用 `worker_ask_lead` 把问题发给负责人。 | 前台若正处于 `swarm_wait` 主动等待态，问题作为工具结果直接回流给前台负责人，由其自行决定拍板或停下来问用户；若前台已空闲，事件进入任务收件箱供前台拉取 `swarm_inbox` 并通过 `swarm_reply` 回填。 |

默认审批模式（`default_approval_mode`）、自动合入开关（`default_allow_lead_merge`）与自定义放行/拦截规则在 `~/.config/swarx/policy.yaml`（全局）或 `<repo>/.swarx/policy.yaml`（项目覆盖）中配置，可用 `swarx policy show` 检查实际生效结果；完整字段说明与高流畅/严格模式模板见 [审批与权限配置](docs/policy.md)。

## 持久化与技术实现

- **工作区与持久化**：`swarxd` 使用纯 Go `modernc.org/sqlite`（WAL 模式，默认 `~/.local/state/swarx/state.db`）持久化 8 张核心表：工作区（`workspaces`）、任务（`tasks`）、成员会话与 worktree 决策（`workers`）、消息板与游标（`board_posts`、`member_cursors`）、权限审批（`permission_requests`）、待合入状态（`waiting_merges`）与模型目录缓存（`model_catalogs`）。完整代码与 Diff 保留在对应工作目录并从 Git/文件系统实时读取，送验记录另存对应版本锚点与差异摘录。
- **常驻运行与事件流**：退出外部客户端后，`swarxd` 继续推进后台在途任务，并提供 `GET /v1/events` SSE 实时事件流供外部观察器订阅。守护进程重启时，原先正在启动、运行或等待权限的后台成员会标记为已停止。
- **纯 Go 单栈**（Go Module：`github.com/stillpluto/swarx`，全量支持 `CGO_ENABLED=0`）：
  - `swarxd`：由 `swarx daemon` 启动的本地守护进程，负责 ACP 客户端（`agy acp` 和 `codex-acp`，后者缺失时回退至 `npx -y --package=@agentclientprotocol/codex-acp -- codex-acp`）、Pi 原生 RPC 驱动、消息板与工单调度、按需 worktree 管理、确定性规则引擎、SSE 事件流与 SQLite 存储。
  - `swarx`：薄 CLI 与内置 MCP Server（Lead / Worker 双模式），供用户命令行运维、后台成员工具调用及外部 Agent 客户端通过 Skill 调用。

## 自动化验证基线

- `tests/e2e/` 在隔离目录中启动守护进程，以测试驱动执行派工、工单交付、验证、返工、审批、合入和结单。「修复 CSV 导出」用例检查独立工作树上的修改和验证结果，并覆盖合入授权及工作区有改动时的暂停行为。Pi RPC 适配由 [daemon 集成测试](internal/daemon/pi_integration_test.go) 单独覆盖。
- `scripts/package-release.sh` 与 `scripts/verify-release.sh` 覆盖单二进制跨平台打包、SHA-256 校验安装、Skill 接入以及真实守护进程任务生命周期冒烟。
