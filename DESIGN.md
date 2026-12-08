# Swarx 设计方案

Swarx 在本机运行多智能体协作任务。用户可以在现有 Agent 客户端中调用 Swarx 技能来派工，也可以在 MyGo 桌面工作台中打开 Ghostty 终端、查看消息板和处理审批。两种入口都由本地守护进程 `swarxd` 提供服务。分工与返工机制参考 Google Antigravity 的做法。[Swarm 工作原理](docs/google-swarm.md) · [审批与权限配置](docs/policy.md) · [终端保留](docs/terminal-retention.md) · [实施计划](docs/implementation-plan.md) · [交互演进需求](docs/interaction-evolution.md)

## 使用形态（渐进式分层）

CLI、MCP 服务和桌面工作台共享任务记录。用户可以切换入口查看进度，也可以从 CLI 或桌面工作台重新附着到仍在运行的托管终端。

| 层级 | 入口 | 定位与能力 |
| --- | --- | --- |
| 技能与 MCP | `SKILL.md`、`swarx mcp` | 在 Codex 中输入 `$swarx` 或从 `/skills` 选择技能，在 Antigravity 和 Claude Code 中输入 `/swarx`，在 Pi 中输入 `/skill:swarx`。技能默认显式调用。前台负责人使用 15 个 Lead 工具，后台成员使用 7 个 Worker 工具。需要访问守护进程的请求会按需启动 `swarxd`。 |
| 命令行层（内置） | `swarx` CLI | 涵盖任务协作（`create`/`spawn`/`assign`/`wait`/`status`/`board`/`inbox`/`post`/`reply`/`diff`/`approve`/`approve-mode`/`merge`/`stop`/`retry`/`switch`/`complete`/`reopen`/`takeover`）、预设与策略（`profiles`/`models`/`current-model`/`policy`）、终端与会话（`attach`/`term`/`session`）及运维诊断（`daemon`/`mcp`/`setup`/`open`/`tray`/`doctor`/`version`）。 |
| 桌面工作台 | MyGo 应用和 macOS 菜单栏伴侣 | 左侧按 Needs You、Working、Idle 列出终端。主视图通过 Ghostty 运行官方 CLI 或 Shell，支持 `⌘F` 搜索。右上角的「文件」「改动」打开当前工作区的文件树和 Git Diff。当前终端关联任务时，「协作」打开 Board 消息板和 Members 成员页。菜单栏伴侣可独立于主窗口处理待办。 |

### 在桌面工作台开始

侧栏加号和 `⌘N` 会在当前终端目录或工作区打开普通 Shell。没有可用目录时使用用户主目录。要指定目录，可在空工作台点「选择目录」，或在 `⌘K` 命令面板选择「选择目录打开终端…」。需要自定义启动命令时，选择「新建对话…」。

`⌘K` 也可以查找待办、历史任务和最近 30 天的 Codex、Antigravity CLI 和 Claude Code 原生会话。扫描时按已知工作目录应用凭证目录和全局 `history_exclude_paths` 过滤。重新打开历史任务时，工作台优先连接仍在运行的终端。已有标签的终端主动退出后，用户可以手动恢复会话或打开新 Shell。宿主丢失时，守护进程按标签的恢复记录冷启动。进入终端不会转移派工权，接管已有负责人需单独确认。

在普通 Shell 中运行 Codex 或 AGY 时，侧栏会反映前台程序。程序退出或挂起、控制权交还 Shell 后，侧栏恢复 Shell 状态。

右键点击终端可以在 Finder 中打开目录或复制终端连接命令。「结束终端」停止进程并保留标签，「移除终端」从列表移除标签并保留关联任务的协作历史。

恢复已绑定的 AGY 会话时，工作台先检查旧历史。空 SQLite 库与同一会话的原生存档、用户输入记录同时存在时，会暂停启动并提示备份与核验。首次核对超时后，PTY 宿主 会继续观察仍在运行的 AGY 进程；同一进程稍后报告目标会话重绘时，工作台自动更新结果。若观测到疑似空历史，终端上方会弹出提示；渲染项数、核对进度及未确认状态可在「终端操作」中查看。恢复失败时，排除原因后可点「重试恢复」。任务完工后仍可恢复前台会话。

如果历史来自 Antigravity 桌面端或 IDE，工作台会提示来源。点击「打开 AGY（通过 /resume 导入）」启动 CLI，在终端运行 `/resume` 并选中原会话。Swarx 在当前进程的日志中核对原会话 ID 和导入后的 CLI 会话 ID，再更新终端标签及自动管理的任务绑定。用户通过 `swarx session bind` 设置的绑定优先。

通过侧栏「设置」（`⌘,`）中的「成员预设」或派工表单的「管理预设」，可新增或编辑全局与项目预设，保存后可查看驱动是否可用；项目已有派工白名单时，通过「加入项目派工白名单」单独授权。在协作面板的 Members 页点击「派出成员」，选择本任务可用的预设，填写成员名、角色和分工；点击任一成员可进入成员专属控制台。协作面板顶部的「策略」弹层集中管理审批模式、「验证通过自动合入」开关以及「标记完工」「取消协作」，已完工任务可点「重开协作」开启新一轮。合入卡上可选择「仅本次合入」或「合入并开启持续代合入」。工作台亦支持应用内检查 GitHub 发行版更新。

### 在 Codex、Antigravity 或 Claude Code 中启用

从仓库根目录运行 `./install.sh`，安装 `swarx` CLI（在 macOS 上同时安装 `swarx-gui` 与内置 `Swarx Tray.app` 的 `/Applications/Swarx.app`），并将仓库技能软链至 Swarx 自有数据目录 `~/.local/share/swarx/skills/swarx` 供 `swarx setup` 跨目录定位；安装过程不改动任何外部客户端配置、不依赖 Python。

- 首次打开托管 Shell 时，工作台会为已安装且已有配置目录的 Codex 和 Claude Code 尝试注册 Hook。`SessionStart` 用于记录会话。当前版本生成的其他活动 Hook 命令无法解析提供方参数，因此这些事件无法更新侧栏状态。用 `swarx session hook-status` 查看注册状态，用 `swarx session hook-install <provider|all>` 或 `swarx session hook-uninstall <provider|all>` 管理。设置 `SWARX_NO_AUTO_HOOKS=1` 可关闭自动注册。
- 托管终端中的 AGY 和 Codex 可以通过带终端上下文的 CLI 或 Lead MCP 请求记录恢复命令。守护进程核对前台进程与会话 ID，这种自动识别保留用户设置的任务绑定。外部负责人的会话映射在创建或接管任务时写入。
- **按需接入客户端技能、MCP 与菜单栏**：
  - Codex：运行 `swarx setup codex`（链接 `~/.agents/skills/swarx`、在项目目录外校验并注册全局 MCP 服务并安装 Codex Hook；若已有冲突的同名配置则提示并保留，可用 `codex mcp get swarx` 检查）。随后在 Codex 中输入 `$swarx 帮我拆分这个任务` 或在 `/skills` 选择 `swarx`。
  - Antigravity CLI：运行 `swarx setup agy` 链接 `~/.gemini/config/skills/swarx` 并接入活动会话回调。重新启动 agy 后，工作台、CLI 和 Lead MCP 根据该终端的当前会话选择任务。切换会话会保留各自的任务绑定。
  - Claude Code：运行 `swarx setup claude` 链接 `~/.claude/skills/swarx` 并注册 Claude Hook，随后在前台输入 `/swarx` 和任务。
  - macOS 菜单栏常驻伴侣：运行 `swarx setup tray --enable|--disable|--status` 管理 LaunchAgent 自启。

## 前台对话与后台成员

模型和认证沿用各 Agent CLI 的本地配置。任务以 `lead_owner` 记录负责人来源，例如托管终端的 `pty:<id>`、外部客户端会话或 MCP 连接。来自其他会话的负责人可以查看进度，接管后才可代表任务派工。在工作台确认接管，或在接收方执行 `swarx takeover --task <id> --from <当前负责人>`。

空任务可以原地复用。已完工的任务可以通过 `swarm_reopen`、`swarx reopen` 或 `swarx create-task --reuse-task` 开启新一轮。向已完工任务派出新成员会触发重开。负责人或用户发送普通消息也可触发重开。系统递增 `round`，按轮次区分同名成员并保留历史。

| 角色 | 运行方式 | 约束与交互行为 |
| --- | --- | --- |
| 前台负责人 | 直接运行官方交互式 CLI（不走 ACP）。纯 Skill 模式下运行在用户当前客户端内；桌面端经 `swarxd` 连接独立宿主持有的 PTY，并映射到内嵌 Ghostty。关窗或重启 daemon 后可接回原进程。 | 终端宿主读取输出用于显示、附着和活动提示。负责人通过 `SKILL.md` 引导，调用 Swarx 提供的 MCP 工具或本地 CLI 完成派工、追加指派、等待事件、收件与完工判定。 |
| 后台成员 | 由 `swarxd` 通过统一驱动抽象调度后台会话：内置 Go 原生 ACP Client（`agy acp` 与 `codex-acp`）及原生非 ACP RPC 驱动（`pi --mode rpc`，内嵌 JS 桥接扩展注入 Worker MCP 与工具权限拦截，兼容 `pi-acp` 别名）；另提供自定义 ACP 适配器与非 ACP 接口位（`claude` 等其他本地 CLI 仅作 `exec.LookPath` 候选探测，未经显式授权与配置不执行）。 | 提示词软约束成员不自建子代理，允许成员按需自行完成子任务。每个成员拥有独立会话，使用专属 Worker MCP 工具交付与汇报；成员专属控制台展示运行详情、结构化工具流与消息板往来，支持运维操作（停止、重试、换模型/驱动续跑）以及向成员发送定向消息。待命成员收到指令后可被唤醒。 |

## 可用成员配置（Profiles）

任务可使用本机已授权的驱动。具名预设与项目、任务白名单进一步限定可选模型。

- **前台模型与驱动授权**。前台负责人按分工决定是否派出成员。派出合成的 `self` 成员时可传入前台选中的模型 ID，也可在 CLI 中用 `--foreground-model current` 读取它。省略模型时沿用驱动配置。其他驱动须经授权才能运行。
- **可读结构与默认继承**：每条预设包含具名 `id`、`agent`（必填）、`model`（可选）、`thinking`（可选）、`best_for`（自然语言描述擅长的工作）及 `fallback`（可选，参与预设校验，作为额度耗尽或异常时人工/前台显式切换的参考预设，运行时不会静默自动触发）。前台通过宿主提供的回合信息或本地读取适配（`swarx current-model` / `--foreground-model current`）取得模型 ID，随合成 `self` 的启动请求传递；指定前台模型时，后台驱动在首轮工作前核对生效值，预设文件保持原样。其余未指定的模型和推理档位沿用对应驱动配置；驱动不支持 `thinking` 或档位未知时，`swarx profiles validate` 给出警告。
- **纯 Skill 场景优先自然语言配置**：无需手写配置文件，也不用一次说清所有字段。用户只需在对话里用自然语言表达偏好（如“把 codex 也加进来负责验证”“加个高思考的 codex”），由前台 Agent 理解意图、对未描述项留空沿用默认配置并自动补全简洁描述，通过 `swarx profiles set/allow` 写入 `profiles.yaml` 后调用 `swarx profiles validate` 校验确认；桌面工作台「设置 → 成员预设」直接读写同一份文件，高级用户也可随时手改（支持 map 或 list YAML 形态）。
- **派工授权范围**：配置按“全局（`~/.config/swarx/profiles.yaml`）→ 项目覆盖/白名单（`<repo>/.swarx/profiles.yaml`）→ 单次任务限定”合并。前台通过 `swarm_list_profiles` 或 `swarx models` 获取当前任务已授权且本机可用的成员名册及运行时模型目录（目录查询不发送工作提示，并在 SQLite 缓存、建任务时预热），可用具名预设派工，也可按 `agent`/`model`/`thinking` 临时直选；临时选择随成员保存，重试时重新核对授权。配置了项目或任务白名单时，直选必须精确匹配有效预设。

## 分工、工单、返工与按需工作树

调度与协作遵循确定性优先原则：`SKILL.md` 指导负责人如何拆分与派工，`swarxd` 强制执行收件人路由、工单状态、权限规则与完工门禁。

- **消息板、工单与巡检**：任务内维护追加式消息板，支持通过 `recipients` 定向投递（支持具体成员名或 `lead`/`user`/`all`/`verifiers`/`fixers`/`generals`，正文 `@name` 仅作文本），按成员记录已读与已处理游标，待命成员不消耗 token。除初始 `brief` 外，支持用 `swarm_assign` / `swarx assign` 向已有成员追加实现（`implementation`）或独立复核（`review`）工单；任务未完而全队静默时由 `@monitor` 触发巡检提醒，并跟踪超时未验提交与工作区变更后的审查重检。
- **送验版本**。独立分支以提交 SHA 标识送验版本。共享目录记录工作区或指定路径的内容摘要。多人在同一目录工作时，验证员可用 `worker_integration_snapshot` 记录提交序号和当时的工作区内容摘要，再执行整体验收。报告和结单时会检查内容是否变化。[整体验收实现](internal/swarm/integration_verification.go)
- **返工上限**。单项验证失败会将原因发给原作者。单项验证通过后，该成员的失败计数归零。某成员连续失败达到上限（默认第 3 次）时，任务转为等待负责人确认。整体验收结果直接发给负责人。
- **结单条件**。`swarm_complete` 检查仍在运行或等待处理的成员、未验提交、未完工单及失败的整体验收结果。负责人可说明原因，接受直接发给自己、未指定验证员且未被判失败的提交。要提前结束协作，须显式请求中断。
- **换模型/驱动续跑**：成员遭遇配额耗尽（`quota_exhausted`）或运行失败时，前台或用户可通过 `swarm_worker(action="switch_profile")`、`swarx switch` 或桌面端操作切换预设续跑；同驱动且会话可加载时优先用 `session/load` / `session/resume` 恢复原上下文，跨驱动或不可加载时新建会话并注入结构化交接上下文（任务目标、约定、失败原因、工单状态、关键消息板与最新 diff）。
- **工作树与合入**。在 Git 仓库中，`auto` 默认让首个写入成员使用共享目录。已有写入成员时，新写入成员使用独立工作树。未单独指定工作树模式的验证员默认使用共享目录。独立分支通过验证后，服务端检查 `allow_lead_merge`、已验证 SHA 和目标工作区状态。缺少授权、分支已移动、工作区有未提交改动或合并冲突时，任务进入 `waiting_merge`。临时工作树在确认已合入或显式丢弃后清理。

## 等待确认与事件回流

守护进程分别处理**权限审批**与**设计/业务澄清**两条路径；仅受影响的工作等待，其他成员继续推进。

| 阻塞类型 | 触发与路由 | 处理方式 |
| --- | --- | --- |
| 权限审批 | ACP 或 Pi RPC 驱动提交命令、路径或工具范围，守护进程按全局与项目策略评估。 | 硬拒绝立即生效并记录审计。需要确认的请求经 `swarm_wait` 和收件箱送达。用户可以手动处理，也可以授权负责人处理可委托请求。`always_allow` 仍执行硬拒绝，标为 `non_delegable` 的待决请求须由用户决定。每项决定记录 `decided_by`（`policy_auto`、`user`、`lead_delegated` 或 `always_allow`）。 |
| 设计/业务类问题 | 后台成员缺少需求依据或面临设计取舍，调用 `worker_ask_lead` 把问题发给负责人。 | 前台若正处于 `swarm_wait` 主动等待态，问题作为工具结果直接回流给前台负责人，由其自行决定拍板或停下来问用户；若前台已空闲停在提示符，事件进入任务收件箱并触发通知（桌面端或菜单栏浮层可直接答复，或交回前台拉取 `swarm_inbox` 并通过 `swarm_reply` 回填）。 |

默认审批模式（`default_approval_mode`）、自动合入开关（`default_allow_lead_merge`）与自定义放行/拦截规则在 `~/.config/swarx/policy.yaml`（全局）或 `<repo>/.swarx/policy.yaml`（项目覆盖）中配置，可用 `swarx policy show` 检查实际生效结果；完整字段说明与高流畅/严格模式模板见 [审批与权限配置](docs/policy.md)。

## 持久化与技术实现

- **工作区与持久化**：每个工作区保留自己的实际目录，并记录所属项目路径，可容纳多项任务与独立终端标签。`swarxd` 使用纯 Go `modernc.org/sqlite`（WAL 模式，默认 `~/.local/state/swarx/state.db`）持久化工作区、任务、成员会话与 worktree 决策、消息板与游标、权限审批、待合入状态（`waiting_merges`）、PTY 会话、会话绑定、终端标签（`agent_tabs`）与模型目录缓存（`model_catalogs`）。完整代码与 Diff 保留在对应工作目录并从 Git/文件系统实时读取，送验记录另存对应版本锚点与差异摘录。
- **常驻运行**：关闭桌面窗口或退出外部客户端后，`swarxd` 继续推进后台在途任务，macOS 独立菜单栏伴侣继续承载系统通知与快捷审批。前台 PTY 由独立进程（`__pty-holder`）托管，重启 daemon 后能接回仍在运行的 Shell、编辑器或 Agent；所有终端自动保留，宿主确已丢失时在原标签恢复经过核验的原生会话或打开新 Shell，已经退出的终端保持结束。守护进程重启时，原先正在启动、运行或等待权限的后台成员会标记为已停止。[终端保留](docs/terminal-retention.md)
- **纯 Go 单栈**（Go Module：`github.com/a1yamino/swarx`，全量支持 `CGO_ENABLED=0`）：
  - `swarxd`：由 `swarx daemon` 启动的本地守护进程，负责 ACP 客户端（`agy acp` 和 `codex-acp`，后者缺失时回退至 `npx -y --package=@agentclientprotocol/codex-acp -- codex-acp`）、Pi 原生 RPC 驱动、独立 PTY 宿主连接、消息板与工单调度、按需 worktree 管理、确定性规则引擎与 SQLite 存储。
  - `swarx`：薄 CLI 与内置 MCP Server（Lead / Worker 双模式），供用户命令行运维、后台成员工具调用及外部 Agent 客户端通过 Skill 调用。
  - MyGo Native GUI：基于 `egoist/mygo` 原生 GPU UI（`plugins/terminal` 通过自定义 `remotePTYConn` 经守护进程与 PTY 宿主的 `terminal.Mirror` 同步画面防光标错位，经 `swarxd` 连接独立宿主的 PTY 实现内嵌 Ghostty；`ui/markdown` 渲染消息板正文与完整 Diff 弹窗，成员活动流与常规 Diff 面板采用原生结构化行级组件，文件预览采用 `mygo/ui/editor`；macOS 打包为含 `CFBundleIdentifier` 与独立 `Swarx Tray.app` 伴侣的 `.app` bundle 以启用原生系统通知与常驻托盘）。

## 自动化验证基线

- `tests/e2e/` 在隔离目录中启动守护进程，以测试驱动执行派工、工单交付、验证、返工、审批、合入和结单。「修复 CSV 导出」用例检查独立工作树上的修改和验证结果，并覆盖合入授权及工作区有改动时的暂停行为。Pi RPC 适配由 [daemon 集成测试](internal/daemon/pi_integration_test.go) 单独覆盖。
- [工作台测试](cmd/swarx-gui/rail_status_test.go)覆盖终端状态分组和消息板的时间顺序。[AGY 导入测试](cmd/swarx-gui/task_terminal_test.go)从命令面板打开已完工的桌面端任务，经手动导入后核对标签和任务使用的新会话 ID。[终端保留进程测试](scripts/verify-terminal-retention.py)覆盖宿主跨守护进程重启、离线退出和宿主丢失后的冷恢复。
