# Open Swarm 设计方案

Open Swarm 是一个本地多智能体协作运行时与工作台。核心采用 **Skill-first + 本地守护进程（`open-swarmd`）** 架构：用户可以直接在顺手的 Agent 客户端里安装 Skill，通过 `/openswarm` 启动后台协作；也可以在此基础上启用独立的 **MyGo 原生桌面工作台**（内嵌 Ghostty 终端、实时活动流、审批卡片与系统通知）获得完整的多任务管理体验。分工与返工机制参考 Google Antigravity 的做法。[Swarm 工作原理](docs/google-swarm.md) · [实施计划](docs/implementation-plan.md)

## 使用形态（渐进式分层）

所有形态共享同一个本地守护进程 `open-swarmd` 与同一份 SQLite 状态库，任务在任意入口启动后都可跨端无缝接续。

| 层级 | 入口 | 定位与能力 |
| --- | --- | --- |
| 基础层（必选） | `SKILL.md` + `open-swarm` 单二进制（内置 `open-swarmd`、CLI 与 MCP Server） | 在用户常用的 Agent 客户端（Antigravity / Codex / Pi / Claude Code 等）里通过 `/openswarm` 或自然语言触发协作。前台客户端通过 MCP 或 JSON 输出的 CLI 子命令驱动后台，首次调用自动懒启动 `open-swarmd`。 |
| 命令行层（内置） | `open-swarm` CLI | 查看进度（`status` / `board`）、审批待确认项、查看 Diff、或重新附着到由守护进程托管的前台终端（`attach`）。 |
| 工作台层（扩展） | MyGo Native 桌面应用 | 独立轻量原生客户端：左侧提供带 Git 分支/worktree 徽章与**阻塞注意力高亮环**的垂直任务栏，主视图通过 `libghostty-vt` 内嵌 Ghostty 终端运行官方 CLI，右侧栏提供只读成员活动流、消息板、Diff 预览、权限审批卡片，支持一键跳达待处理阻塞项，以及系统托盘与原生通知。 |

## 前台对话与后台成员

认证方式、Provider 与默认模型沿用各官方 Agent CLI 的本地合规配置，不做反代，不在首版维护独立的模型/鉴权矩阵。1 个任务对话对应 1 个前台负责人（首版不提供中途换负责人；需要其他 Agent 负责新任务时，直接新开对话）。

| 角色 | 运行方式 | 约束与交互行为 |
| --- | --- | --- |
| 前台负责人 | 直接运行官方交互式 CLI（不走 ACP）。纯 Skill 模式下运行在用户当前客户端内；桌面端由 `open-swarmd` 托管 PTY 并映射到内嵌 Ghostty，关窗不中断。 | 绝不向 PTY 盲注字符，也不抓取终端输出。负责人通过 `SKILL.md` 引导，调用 Open Swarm 提供的 MCP 工具或本地 CLI 完成派工、等待事件、收件与完工判定。 |
| 后台成员 | 由 `open-swarmd` 通过 Go 原生 ACP Client 统一驱动合规的官方/社区 ACP Server（首版打透 `agy acp` 与 `codex-acp`，按配置扩展 `pi-acp`、`claude-code-acp` 等；保留非 ACP / `acpx` 兼容适配位）。 | 提示词软约束成员不自建子代理，但允许成员按需自行完成其子任务。每个成员拥有独立会话；活动视图为**只读**（展示当前任务、工具调用、改动、测试结果与阻塞原因），开放运维操作：停止、重试、以及配额耗尽或驱动异常时在保留任务上下文的前提下切换模型/驱动续跑。 |

## 可用成员配置（Profiles）

当前任务允许拉起哪些 Agent 与模型，通过可读的具名预设文件 `profiles.yaml` 管理，并遵循**显式授权**原则：

- **默认同配置，绝不静默动用其他订阅**：未额外配置时，默认仅拉起与当前前台负责人相等的 Agent 与默认配置（开箱即用且不产生预期外消耗）；`open-swarmd` 虽可探测本机其他官方 CLI 作为候选，但绝不会未经用户确认就自动调用其他 Agent 的订阅或配额。
- **可读结构与默认继承**：每条预设包含具名 `id`、`agent`（必填）、`model`（可选）、`thinking`（可选）、`best_for`（自然语言描述擅长的工作）及 `fallback`（可选，供额度耗尽或异常时换模型续跑）。用户未指定的 `model` 和 `thinking` 保持留空，直接沿用对应官方 CLI 的默认配置；驱动不支持 `thinking` 档位时，加载校验阶段给出明确提示。
- **纯 Skill 场景优先自然语言配置**：无需手写配置文件，也不用一次说清所有字段。用户只需在对话里用自然语言表达偏好（如“把 codex 也加进来负责验证”“加个高思考的 codex”），由前台 Agent 理解意图、对未描述项留空沿用默认配置并自动补全简洁描述，写入 `profiles.yaml` 后调用 `open-swarm profiles validate` 校验确认；桌面工作台设置页直接读写同一份文件，高级用户也可随时手改。
- **三层收窄与防幻觉派工**：配置按“全局（`~/.config/open-swarm/profiles.yaml`）→ 项目覆盖/白名单（`<repo>/.open-swarm/profiles.yaml`）→ 单次任务限定”合并。前台通过 `swarm_list_profiles` 获取当前任务已授权且本机可用的成员名册及描述，按需选择并仅凭具名 `profile` ID 派工，由 `open-swarmd` 负责白名单校验与底层参数映射。

## 分工、返工与按需工作树

调度与协作遵循确定性优先原则：`SKILL.md` 指导负责人如何拆分与派工，`open-swarmd` 强制执行收件人路由、权限规则与状态流转。

- **消息板与巡检**：任务内维护追加式消息板，支持 `@mention` 定向点名，按成员记录已读/已处理游标，避免重复唤醒；待命成员不消耗 token；任务未完而全队静默时由 `@monitor` 触发巡检提醒。
- **版本锚定与返工熔断**：成员提交改动送验时绑定不可变版本锚点（commit SHA / patch 摘要），确保验证针对当前版本生效。验证失败时，失败用例与复现步骤自动回到原作者会话；同一项返工超过上限（默认 3 轮）自动熔断，升级给前台负责人或用户裁决。验证通过后回报负责人，由负责人做最终完工判定。
- **按需 Git worktree**：默认共享工作区；当存在并行写入或构建冲突风险时，按需为成员创建独立 Git worktree。独立 worktree 中的改动先提交到各自独立分支（作为不可变 commit SHA 锚点）；验证通过且版本锚点未漂移后，在**用户显式授权**的前提下，前台负责人模型可代为合入主分支/主工作区。若未获授权、遇到合并冲突或主工作区存在未提交冲突改动，立即暂停合入（`waiting_merge`）并通知用户处理；临时 worktree 与分支仅在确认合入或显式丢弃后清理。

## 等待确认与事件回流

首版取消独立的“审批 LLM 模型”，将阻塞明确拆分为**权限审批**与**设计/业务澄清**两条路径；仅受影响的工作等待，其他成员继续推进。

| 阻塞类型 | 触发与路由 | 处理方式 |
| --- | --- | --- |
| 权限类阻塞 | 后台成员经 ACP 发起 `session/request_permission`，由驱动层提取可信操作参数（命令、路径、范围），不采信成员自述。 | 直接进入 `open-swarmd` 确定性规则引擎（`allow` / `deny` / `ask`，规则位于 `~/.config/open-swarm/policy.yaml` 与 `<repo>/.open-swarm/policy.yaml`）。默认基线：工作区/worktree 内文件读写、本地测试/构建命令与只读 Git 命令默认 `allow`；越界路径（含符号链接逃逸）、敏感凭证目录（如 `~/.ssh`、`~/.aws`）、`git push`、大范围破坏性删除及其他未知高危命令默认 `ask` 或 `deny`。命中 `ask` 或不可委托红线时挂起，待确认事件同时经 `swarm_wait` 与任务收件箱上报；除用户经 CLI 或桌面端审批卡片手动处理外，支持用户显式授权前台负责人 LLM 代为同意（`swarm_approve`），且为保障任务流畅支持随时开启/关闭**“持续同意（always-allow）”模式**。所有放行/拒绝均留存审计记录（标注来源：规则自动 / 用户本人 / 授权前台 / 持续同意模式）。若未来接入非挂起式 CLI 且原回合已结束，获批后续接原会话重试被阻塞步骤。 |
| 设计/业务类问题 | 后台成员缺少需求依据或面临设计取舍，在消息板 `@lead` 向上抛出，优先检索任务记录。 | 前台若正处于 `swarm_wait` 主动等待态，问题作为工具结果直接回流给前台负责人，由其自行决定拍板或停下来问用户；若前台已空闲停在提示符，事件进入任务收件箱并触发通知（桌面端可在侧栏直接答复或交回前台拉取 `swarm_inbox`；纯 Skill 模式下由负责人收件后向用户确认并回填）。 |

## 持久化与首版技术实现

- **工作区与持久化**：一个工作区对应一个项目目录，可容纳多项任务。每项任务保存目标、用户约定、负责人信息、成员会话、worktree 映射、消息板与成员游标、改动、验证证据及审批记录，统一存入 `open-swarmd` 管理的 SQLite；代码与产物保留在对应工作目录。
- **常驻运行**：关闭桌面窗口或退出外部客户端后，`open-swarmd` 继续推进后台在途任务，并保持由其托管的前台 PTY 存活；重开客户端自动接回进度、收件箱与待确认队列。
- **纯 Go 单栈**（Go Module：`github.com/a1yamino/open-swarm`）：
  - `open-swarmd`：独立守护进程，负责 Go 原生 ACP Client（`codex-acp` 优先调用 `PATH` 中已安装版本，缺失时自动回退 `npx -y --package=@agentclientprotocol/codex-acp -- codex-acp`）、PTY 会话托管、消息板调度、按需 worktree 管理、确定性规则引擎与 SQLite 存储。
  - `open-swarm`：薄 CLI 与内置 MCP Server，供用户命令行运维及外部 Agent 客户端通过 Skill 调用。
  - MyGo Native GUI：基于 `egoist/mygo` 原生 GPU UI（`plugins/terminal` 通过自定义 `Conn` / `Mirror` 同步画面防光标错位，对接 `open-swarmd` 托管的 PTY 实现内嵌 Ghostty；`ui/markdown` 渲染活动流与 Diff；配合系统托盘，macOS 原生系统通知需以 `.app` bundle 形态发布启用）。

## 首版前置验证与验收

### 前置技术验证（Spike）

1. **MyGo + Ghostty 链路**：验证 `mygo/plugins/terminal`（`libghostty-vt`）在 macOS 下的编译配置、通过自定义 `Conn` / `Mirror` 对接 `open-swarmd` PTY 的缩放、断连重连与中文 IME 输入体验，以及 `ui/markdown` 展示长日志与 Diff 的可读性与 `.app` 通知能力。
2. **ACP 驱动兼容性**：实测 `agy acp` 与 `codex-acp` 的会话创建、`session/load` 续接、流式工具事件和 `session/request_permission` 挂起审批行为。

### 首版验收（“修复 CSV 导出”）

1. **基础路径（Skill-first + CLI）**：在顺手的客户端中通过 `/openswarm` 发起任务，默认沿用前台自身同配置（`agy`），再经自然语言显式启用 `codex` 预设（未授权的本地 CLI 不会被静默调用）；由 Antigravity（`agy`）担任负责人并按预设描述派出后台成员修复、Codex（`codex-acp`）担任验证员。验收项包括：验证失败自动唤回原作者；连续失败达 3 轮触发熔断升级；规则引擎对权限请求执行默认基线判定，支持用户手动审批、授权前台代为同意以及随时开关“持续同意（always-allow）”模式并留存审计记录；设计问题通过 `swarm_wait` 上浮给前台负责人决定是否问用户；按需启用 worktree 后成员先提交到各自独立分支，验证通过后在用户显式授权下可由前台代为合入主分支/主工作区，未授权或主工作区存在冲突改动时安全暂停；模拟成员配额耗尽或异常时保留上下文切换模型/驱动续跑。
2. **扩展路径（MyGo 桌面工作台）**：连接同一 `open-swarmd`，在原生窗口内通过内嵌 Ghostty 操控前台 CLI，侧栏实时观察只读活动流、消息板与待确认卡片；关闭桌面窗口后确认后台任务继续推进，重开窗口无缝接回前台终端与任务状态。
