# Swarx 交互与协作体验演进需求

> [!NOTE]
> 本文沉淀待实施的产品与交互演进需求及方案权衡。当前已实现基线仍以 [DESIGN.md](../DESIGN.md) 与 [实施计划](implementation-plan.md) 为准。

---

## 一、背景与问题总览

结合近期真实多轮协作使用体验与实战复盘（见 [2026-11-25 复盘](../work/run-postmortem-2026-11-25.md#L70-L79)），当前交互与调度模型存在三个相互关联的结构性痛点：

1. **「单轮收尾」与「对话永久死亡」混同**：`complete` 本意是收口当前一轮协作并清理在途成员，但把 `completed`（「已完工」）定义为不可逆终态，导致同一对话结束后无法再继续派工，强迫用户开新对话并丢失前台上下文。
2. **「终端 / 原生对话 / Swarm 任务 / 历史入口」四合一强绑定**：桌面端左侧栏把四个生命周期完全不同的实体绑成 1:1；一旦用户在终端内执行 `/new` 或 `/resume`，列表标题、任务绑定与状态立即错位。
3. **纯 Skill 场景下的人机介入断层**：任务默认 `manual` 审批模式导致频繁打断；且当 Lead 未处于 `swarm_wait` 阻塞态时，后台成员等待用户输入没有系统通知与轻量交互入口，只能等用户主动追问或切回终端敲命令。

### 需求总览

| 编号 | 需求主题 | 核心痛点 | 目标方向 | 建议优先级 |
| :--- | :--- | :--- | :--- | :--- |
| **R1** | 任务「已完工」支持原任务续跑与多轮协作 | 一结单即锁死，无法在同一对话继续下一阶段 | 把 `completed` 改为可重开的「本轮已结单/待命」态，按结单帖划分轮次边界 | P0（建议先做） |
| **R3** | 优先让 Lead 全盘决策（流畅度优先） | 默认 `manual` 导致纯 Skill 频繁卡人切终端审批 | 支持配置级 `default_approval_mode`，常规权限与细节由 Lead 决断，确定性红线兜底 | P0（建议先做） |
| **R4** | 轻量状态栏托盘伴侣与紧凑审批/决策浮窗 | 纯 Skill 下后台卡住无感知、缺少轻量交互入口 | 复用现有 `mygo` 托盘与通知能力，提供静默托盘模式与置顶待办小窗 | P1 |
| **R2** | 桌面端侧栏减负与原生历史检索 | 左侧「对话列表」与终端 `/new` 冲突 | 左栏改为按项目聚合的活跃 Agent 标签，历史靠原生会话只读检索 + 右侧协作历史 | P2 |

---

## 二、R1：任务「已完工」支持原任务续跑与多轮协作

### 1. 现状与问题

- 目前 `protocol.TaskCompleted` 的 `Terminal()` 返回 `true`（[enums.go](../internal/protocol/enums.go#L34-L37)）。
- Lead 调用 `CompleteTask` 后，系统会停掉所有后台 worker 并清理 worktree（[completion.go](../internal/swarm/completion.go#L79-L90)）。此后：
  - `SpawnWorker`、`SubmitVerify` 与消息板自动唤醒 `wakeAddressedWorkers` 均因 `task.Status.Terminal()` 直接拒绝或忽略（[workers.go](../internal/swarm/workers.go#L68-L70)、[workers.go](../internal/swarm/workers.go#L1413-L1416)）；
  - `CreateTask` 对已结单任务拒绝 `reuse_task_id`（[coordinator.go](../internal/swarm/coordinator.go#L682-L684)）；
  - 桌面端右侧栏在终态隐藏策略开关与消息板发帖入口（[side_panel.go](../cmd/swarx-gui/side_panel.go#L129-L164)）。
- 然而前台终端在 `completed` 后仍允许恢复并继续对话（[task_terminal.go](../cmd/swarx-gui/task_terminal.go#L38-L41)、[DESIGN.md](../DESIGN.md#L21)），结果出现**前台能接着聊、后台 Swarm 彻底锁死**的割裂体验。

### 2. 方案权衡

| 方案 | 做法 | 优点 | 需要注意的问题 |
| :--- | :--- | :--- | :--- |
| **方案 A（推荐优先）：单任务可重开 / 轮次收尾** | 保留现有任务容器，将 `completed` 从不可逆终态改为「本轮已结单 / 待命」；同一对话再次派工或显式重开时切回 `active`，以最近一条 `task_completed` 帖子作为轮次分界。 | 改动面可控，完全保留同一对话的连续性与现有侧栏心智；消除前台可聊与后台锁死的割裂。 | 必须以最新 `task_completed` 之后作为新一轮验收边界；需明确旧成员是否允许重新唤醒或禁止重名冲突。 |
| **方案 B（彻底拆层）：对话与协作轮次 1:N** | 左侧只管理长生命周期「对话」，每次派工产生独立的协作轮次（Run 1 → Run 2）。 | 每轮目标、成员、Diff、验收结论天然隔离，历史最干净。 | 数据表、API、`SWARX_TASK_ID` 语义、CLI 与 GUI 全部要拆层，改造成本显著更大。 |

### 3. 目标设计（基于方案 A）

1. **重新界定终态语义**：
   - `complete` 仍承担收口职责：核验待处理提交与集成快照、停掉所有活跃/待命 worker、清理 worktree、停止 `@monitor` 静默巡检、清除侧栏待办告警。
   - `completed` 不再锁死任务，只表示「当前无在途协作的待命态」；真正的不可逆终态仅保留给用户主动结束的任务（如 `cancelled`、`failed` 或归档/删除）。
2. **原地重开 / 续跑路径**：
   - 新增显式重开语义（或允许同一 `lead_owner` 在 `completed` 任务上直接发起新一轮 `spawn` / `create-task --reuse-task` 更新目标并自动恢复为 `active`）。
   - 若请求带有新 `goal` 或 `title`，同步更新任务当前阶段目标并发布 `task_updated` 事件；桌面端右侧栏随状态恢复展示策略控件与消息板操作区。
3. **按结单帖隔离轮次验收**：
   - `findReviewSubmits` 与集成验收（`latestIntegrationReview`）仅扫描**最近一条 `PostTaskCompleted` 帖子之后**的新增送验与快照记录，防止上一轮历史送验或结论阻塞新一轮结单。
4. **旧成员处理边界**：
   - 上一轮 `stopped` 的历史成员保留审计记录，默认不因新轮次群发 `@all` 被意外唤醒；如需继续沿用同一角色，由 Lead 显式调用 `retry` 或按新名字 `spawn`（需在实施前确定同名约束策略）。

### 4. 验收标准

- **UX**：用户在「已完工」对话中继续提出二期改动需求时，无需新开对话即可直接看到后台恢复协作，右侧栏状态回到「进行中」。
- **DX**：第二轮结单校验不会因为第一轮已签收或已结束的板帖触发误阻断；历史消息板保留完整两轮时间线。
- **AX**：Lead 在原终端沿用原 `task_id` 再次调用 `swarm_spawn`（或显式重开命令）可直接成功推进，不再因 `task is completed` 被迫新开会话。

---

## 三、R2：桌面工作台侧栏减负（按 Agent 终端标签）与原生历史检索

### 1. 现状与问题

- 当前桌面端左侧栏把「PTY 终端」「Agent 原生对话」「Swarm 协作任务」「历史查看入口」强绑成同一个列表条目。
- 一旦用户在托管终端内使用原生命令（如 `/new`、`/resume`、或退出后重开不同 Agent），当前标签标题、绑定的 `SWARX_TASK_ID` 与本地原生会话就会与左侧栏条目脱节；如果仅靠把左侧栏浓缩成固定 Agent 标签，又会失去全局查找过往对话的能力。

### 2. 方案权衡

| 方案 | 做法 | 优点 | 取舍与成本 |
| :--- | :--- | :--- | :--- |
| **方案 1（推荐）：左栏只管活跃 Agent 标签 + 原生历史只读检索 + 右侧协作历史** | 左侧栏按项目列出活跃终端/Agent 标签；查找过往对话通过 `Cmd+K` / 历史抽屉只读扫描各 CLI 原生会话库并一键恢复；右侧 Swarm 面板展示当前协作及历史协作切换。 | 左侧永不和 `/new` 打架；且跨 Agent 历史覆盖外部终端聊过的记录，比当前列表更全。 | 需补齐 `claude` 等本地原生历史读取适配，并把右侧 Swarm 面板与固定 `SWARX_TASK_ID` 解耦为跟随当前活跃协作。 |
| **方案 2（极简终端派）：左栏按 Agent 切标签，纯聊天历史交给 CLI `/resume`** | 左侧同方案 1；Swarx 只保留发起过 Swarm 协作的任务历史，纯聊天由各家 CLI 自身 `/resume` 查找。 | 实现最轻、零同步成本。 | 跨 Agent 全局搜纯聊天历史不便，须先切进对应 Agent 再 `/resume`。 |
| **方案 3（保守修补）：继续维护左侧对话列表，靠 hook 监听 `/new` 自动派生条目** | 检测外部 session ID 变化时自动新建左侧条目并换绑任务。 | 表面接近传统聊天侧栏。 | 强依赖各家 CLI 事件稳定性；高频 `/new`、`/resume` 跳转下极易出现列表杂乱或状态漂移。 |

### 3. 目标设计（基于方案 1）

1. **左侧栏重构为「项目 → 活跃 Agent 标签」**：
   - 项目下默认展示当前活跃终端标签（如 `AGY`、`Codex`、`Claude`、`Shell`），支持同一项目按需多开多个标签；
   - 标签仅承载实时运行信号（运行中 / 后台成员数 / 待处理阻塞角标），不再把每次 `/new` 强行映射为一条侧栏记录。
2. **全局原生历史只读检索（不丢查找能力）**：
   - 增加 `Cmd+K` 全局命令面板或侧栏「历史对话」抽屉，直接只读索引本地原生会话存储（复用已有的 [agysession](../internal/agysession/model.go) 与 [codexsession](../internal/codexsession/model.go)，并按需补齐 Claude 会话读取）；
   - 支持按项目路径、Agent 类型、关键词与时间检索历史会话（包括在外部终端发起过的对话），选中后在对应 Agent 标签内用原生恢复参数拉起，并标出该对话曾关联的 Swarm 协作记录。
3. **右侧 Swarm 面板解耦**：
   - 右侧 Swarm 面板动态绑定当前终端最近活跃的协作任务，不再被进程启动时的静态 `SWARX_TASK_ID` 锁死；
   - 面板顶部提供「当前协作 / 本项目历史协作」切换，方便随时复盘以往消息板、Diff 与验收记录。

### 4. 验收标准

- **UX**：用户在终端内连续执行 `/new` 开启新话题时，左侧栏保持整洁不漂移；通过历史抽屉能搜到过去任意 Agent 对话并一键恢复。
- **DX**：Swarx SQLite 不再充当外部聊天会话的镜像副本，原生会话历史以各 CLI 本地存储为单一真相源。
- **AX**：新 `/new` 会话中首次调用 `/swarx` 时，能自然开启新的协作上下文而不污染旧协作记录。

---

## 四、R3：优先让 Lead 全盘决策（流畅度优先 + 确定性红线兜底）

### 1. 现状与问题

- 任务默认以 `manual` 审批模式创建，且协议规定前台 LLM 不得自行切换审批模式；MCP `swarm_approve` 固定以 `lead_delegated` 身份提交，因此在 `manual` 模式下调用会直接被拒绝（[tools_lead.go](../internal/mcp/tools_lead.go#L447-L453)、[policy.go](../internal/policy/policy.go#L283)）。
- 在纯 Skill 场景下没有桌面端审批卡片，一旦发生 `ask` 命中或模糊细节，Lead 只能停下报出 `task_id` 与 `permission_id`，用户必须切去终端手动执行 `swarx approve` 或 `swarx approve-mode`（[cmd_task.go](../cmd/swarx/cmd_task.go#L682-L783)），严重打断流畅度。

### 2. 目标设计

1. **配置级默认委托授权（用户主动声明）**：
   - 在 `~/.config/swarx/policy.yaml` 与 `<repo>/.swarx/policy.yaml` 支持显式配置默认审批模式（例如 `default_approval_mode: lead_delegated`；或按需设 `manual` / `always_allow`）及项目级默认合入开关（如 `default_allow_lead_merge`）。
   - 该默认值严格来自**用户配置文件或用户命令**，依然禁止前台 LLM 在任务中擅自提权；未配置时可保持兼容基线或按用户全局设置生效。
2. **确定性红线继续硬兜底**：
   - 开启 `lead_delegated`（甚至 `always_allow`）后，`swarxd` 的规则引擎依然严格拦截硬性 `deny` 与 `NonDelegable` 操作（如敏感凭证目录 `~/.ssh` / `~/.aws`、`git push`、越界写入、大范围破坏性删除，见 [policy.go](../internal/policy/policy.go#L251-L290)），此类请求任何情况下都不交由 LLM 代批，必须用户本人确认。
3. **明确 Lead 自主拍板原则**：
   - 在 [operations.md](../skills/swarx/references/operations.md#L54) 的基础上进一步明确：局部实现细节、文件归属微调、测试策略取舍由 Lead 直接通过 `swarm_reply` 拍板，并在阶段汇报或结单摘要中向用户透明同步；
   - 仅当涉及不可逆外部动作、核心需求存在明显歧义或缺失关键用户偏好时，才暂停询问用户。

### 3. 验收标准

- **UX**：用户配置好 `default_approval_mode: lead_delegated` 后，常规测试、构建、局部依赖安装等日常审批由 Lead 自动审查放行，不再频繁打断；触及 `git push` 或越界路径等红线时仍可靠拦截并要求人工确认。
- **DX**：`permission_requests` 审计表清晰区分 `policy_auto`、`lead_delegated`、`always_allow` 与 `user`，配置合并顺序与硬红线有单测覆盖。
- **AX**：Lead 调用 `swarm_approve` 时可正常放行可委托请求；面对不可委托红线时收到明确结构化错误码，能准确提示用户接手。

---

## 五、R4：轻量状态栏托盘伴侣、系统通知与紧凑待办审批/决策浮窗

### 1. 现状与问题

- 纯 Skill 模式下（不打开大工作台窗口），当 Lead 已经结束回合停在提示符（未在运行 `swarm_wait`）时，后台 worker 若进入 `waiting_permission`（[permissions.go](../internal/swarm/permissions.go#L160-L188)）或 `waiting_clarification`，用户完全没有感知通道，worker 会一直干等。
- 即使获知阻塞，在命中 `manual` 或不可委托红线时，纯 Skill 场景也缺少比手敲 `swarx approve --id ...` / `swarx reply ...` 更轻量的交互方式。

### 2. 现有底座盘点

[cmd/swarx-gui/main.go](../cmd/swarx-gui/main.go#L139-L256) 已实现大部分原生基础设施：
- `mygo.NewTray` 菜单栏图标与动态待办计数标题 `Swarx (%d)`；
- 带 `CFBundleIdentifier` 的 `.app` bundle 原生 `UNUserNotificationCenter` 通知（`mygo.NewNotification` + `OnNotificationClick`）；
- `OnWindowAllClosed` 保活机制，允许无可见窗口时继续常驻监听同一 `swarxd` 事件流——包括外部终端纯 Skill 发起的任务。

### 3. 目标设计

1. **静默托盘伴侣启动模式**：
   - 为 `swarx-gui` 增加轻量托盘模式（如 `--tray` / 菜单栏伴侣启动选项）：启动后不默认弹出带内嵌 Ghostty 的大工作台主窗，仅驻留系统状态栏并持续订阅 `swarxd`。
2. **后台阻塞即时触达**：
   - 只要任意任务出现待审批权限、待用户澄清提问、合入冲突或 3 轮返工熔断（无论由工作台还是外部纯 Skill 发起），立即触发 macOS 原生系统通知并刷新托盘角标 `Swarx (N)`。
3. **紧凑置顶「待办收件箱浮窗」**：
   - 点击系统通知或菜单栏图标时，默认唤起一个轻量紧凑浮窗（不拉起大终端工作台），只聚焦当前阻塞卡片：
     - **权限审批卡**：展示目标成员、真实命令/路径与命中规则，支持一键「同意 / 拒绝」，并可快捷切换当前任务的审批模式（`manual` / `lead_delegated` / `always_allow`）；
     - **澄清决策卡**：展示成员提问正文与上下文，提供输入框直接提交决策——调用 `ReplyClarification` 以 `user` 身份写回消息板并立即唤醒等待中的 worker，Lead 后续读板可同步获知用户裁决；
     - **合入/熔断卡**：提供快捷确认合入、丢弃或重试动作，需要看大 Diff / 全终端时再点击「打开完整工作台」。
   - 处理完毕后按 `Esc` 或失焦自动收起，不打断用户原本的终端或 IDE 工作流。

### 4. 验收标准

- **UX**：用户在外部终端纯 Skill 模式运行 Swarm 且未停留在 `swarm_wait` 时，一旦有 worker 需要审批或澄清，1 秒内收到系统通知；点开托盘小窗完成审批或输入回复后，浮窗收起、后台立刻恢复推进。
- **DX**：托盘浮窗复用现有待办收集与审批/回复动作逻辑（不复制第二套业务状态机），且在关闭主工作台窗口后保活稳定。
- **AX**：用户通过浮窗回复澄清后，消息板以明确作者（`user`）落库，前台 Lead 下一回合读取 `status` / `board` 时不会对裁决产生冲突或遗漏。

---

## 六、建议实施顺序与待拍板设计点

### 建议分阶段路线

1. **第一阶段（先治卡顿与断流）：R3 + R1**
   - 优先落配置级 `default_approval_mode` 与「已完工任务可重开续跑」，先把纯 Skill 和工作台日常使用中最频繁的“动辄暂停审批”和“一结单就不能继续干”两个断点打通。
2. **第二阶段（补齐纯 Skill 兜底触达）：R4**
   - 在现有 `swarx-gui` 托盘与通知底座上补出 `--tray` 伴侣模式与紧凑待办审批/回复浮窗，解决无人值守等待与红线审批痛点。
3. **第三阶段（桌面端交互重构）：R2**
   - 把桌面工作台左栏重构为项目下活跃 Agent 标签，接入原生会话历史只读检索与右侧协作历史切换。

### 开工前需明确的开放设计点

- **R1 同名成员约束**：原任务重开新一轮后，若新一轮想复用上一轮同名成员（如 `@verifier`），是自动允许覆盖/接续旧成员记录、还是要求优先 `retry` 旧成员或换名 `spawn`？
- **R4 托盘拉起时机与窗口形态**：托盘伴侣是作为独立常驻后台（如登录自启或由 `swarxd` / `swarx` 按配置按需拉起），还是由用户显式启动？紧凑浮窗采用独立小窗还是菜单栏下方弹出面板（Popover）？
- **R2 原生历史读取边界**：历史抽屉扫描原生会话目录时，是否需要限制扫描窗口/条数以保证首屏秒开，以及对敏感项目路径的排除规则。
