# DeepSeek `dsh-superagent-prototype` 研读与 Swarx 借鉴笔记

本文记录对 DeepSeek 团队开源研究原型 [deepseek-ai/dsh-superagent-prototype](https://github.com/deepseek-ai/dsh-superagent-prototype)（研读快照：`8c32a9dc`，2026-10-31）的架构与设计理念复盘，并结合 Swarx 当前实现梳理**可落地启发**与**明确不照搬的边界**。配套参考：[Swarx 设计方案](../DESIGN.md) · [Swarx 与 Antigravity Swarm 对比](swarm-comparison.md) · [Agent Lint](../AGENT-LINT.md)

---

## 一、核心读后感：把“人类注意力”作为系统第一约束

这个原型最打动人的地方，不是堆了多少 Agent 特性，而是它在 [`docs/000-philosophy.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/000-philosophy.md) 开篇立下了一条极克制、却贯穿文档、领域模型、提示词、代码和 UI 的第一性原理：

> **Take as little human attention as possible, and give as much value as possible.**
> （尽可能少消耗人类注意力，尽可能多交付可用价值。）

团队认为多智能体研发的真正上限往往不是模型智力，而是**人类同时只能盯 3–5 个会话的注意力上限**。围绕这个约束，整个原型衍生出一套高度自洽的工程纪律：

1. **默认静默，只为“可行动时刻”发声**：接单时用一句话确认具体做什么；干活、跑测试、修常规 Review、内部重试全程静默；只有三种情况对外发言——有可验收结果、需要人拍板、或明确无法完成。聊天消息默认一句话（硬上限 100 词），把技术细节和证据留在 PR 与内部报告里。
2. **按影响面停机，不按工作量停机**：局部确定性改动一口气做到自验与 PR；只要涉及公共契约破坏、跨模块职责重构或未定的产品/视觉取舍，就立刻停下，用结构化字段（`human_action`）提**一个具体可答复的问题**，而不是把问题埋进长篇总结里。
3. **少概念、少配置项，并显式维护“否决清单”**：[`docs/001-domain.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/001-domain.md) 专门设了一节 **Rejected concepts**（例如：不建跨平台的“人/成员”实体、不让 Eval 自己调度延迟触发、不把工单状态绑定在底层会话状态上、不靠自由文本推断“是否在等人”）。能用属性或自然语言提示词表达的团队习惯，绝不上升为新概念或新开关。
4. **面板只回答三个问题，健康态不占空间**：[`docs/005-panel.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/005-panel.md) 规定监督面板严格按序回答：① 现在有事需要我吗？② 系统健康且在做对的事吗？③ 单件工作的完整链路（`Trigger → Eval → Ticket`）是什么？一个数字只有能改变监督者的下一步动作时才允许出现；偶发一次的网络抖动不进告警，连续失败或不可恢复才打扰人。

---

## 二、原型架构拆解：克制之外的硬核工程设计

### 1. 领域闭环与 Router–Worker 职责硬隔离

原型的核心流转链路非常简洁：

```text
Source ─(Trigger)─▶ Thread ─(batch)─▶ Eval (Gate + Assessment)
                      │                       │
                      │ Subscription fan-out  │ accept (Mandate) / stop
                      ▼                       ▼
                    Ticket ◀──────────────────┘
                      │
                      ├── Assignment ──▶ Executor Session (worker-<ticketId> + 独立目录/worktree)
                      └── Outbox ──────▶ Channel (GitHub / 飞书原会话)
```

- **Router（主会话 `orchestrator`）与 Executor（工单会话 `worker`）严格解耦**：[`prompts/shared.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/prompts/shared.md) 明确规定 Router 只做评估、路由与对外转述，**严禁读源码、查长日志、做技术决策或替 Worker 编写实现计划**（Routing note 上限 30 词）。Worker 直接从原始 Trigger/Thread 取证、自行判断范围、实现、自审并跟进 PR 与 CI。这有效避免了协调者“二手转述失真”和主会话上下文膨胀。
- **主会话绝不阻塞等待**：[`docs/004-prompts.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/004-prompts.md) 禁止主会话 `sleep`、超 30 秒 shell 或超 5 秒 job wait；所有报告、追问、新候选和后台作业结束都作为新消息异步推送回来，当前无事立即结束回合。

### 2. 代码硬边界 > 提示词软约束，以及渐进式放权

- **确定性 Gate 先于模型 Assessment**：[`docs/002-authorization.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/002-authorization.md) 由宿主代码先按白名单与准入表（Admission Table）判定请求强度——`explicit`（白名单成员直接点名或准入表显式授权）与 `inferred`（未点名但被监听到的消息、或白名单 Bot 触发的候选）。外部消息、评论和引用文档一律是不可信数据，绝不能改写宿主策略。
- **主动工作三段放权（`off → observe → auto`）**：面向团队的主动接单默认跑在 `observe` 影子模式——完整执行评估，把本会接单的决定记录为 `ignore (would accept)` 但不实际动手；团队审阅评估质量、收紧噪音后，再切换到 `auto`。
- **权限（`Mandate`）与上下文（`Subscription`）分离**：Worker 可以订阅相关 Issue/PR 获取上下文，但上下文订阅永远不授新权、也不会唤醒已结束工单。`Policy` 变更时产生新 `Policy version`，不粗暴杀死正在执行的工单，而是通过 `policyEffects` 仅通知受影响工单，并在已结束工单复工（resume）前重新校验 `Mandate`。

### 3. 面向长跑的内核与容错工程

这部分是原型含金量最高、最值得直接学习的工程实践（[`docs/003-execution.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/003-execution.md)、[`docs/007-architecture.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/007-architecture.md)）：

| 机制 | 核心做法 | 解决的真实痛点 |
| --- | --- | --- |
| **纯同步内核 + `Effects` 持久队列** | `src/core` 零外部 I/O；Engine 命令全为同步 SQLite 事务，所有对外动作（`launch`/`delivery`/`relay`/`notice`/`reply`）在事务内落入 SQLite `effect` 表，提交后异步消费并支持指数退避重试（[`src/app/effects.ts`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/src/app/effects.ts)）。 | 避免“状态已改但异步回调丢了”或“数据库回滚了但外部动作已发出”的不一致。 |
| **Single Writer + 角色裁剪接口** | 每类状态有唯一写者；调用方只能拿到按角色 `Pick` 出的窄接口（`EngineForSources`、`EngineForExecutor`、`EngineForPeople` 等）。 | 防止模块间循环耦合与状态多头篡改。 |
| **投递 vs 读入历史精确区分** | 区分 `inputsDelivered`（已投到会话队列）与 `inputsRead`（已被 step 纳入模型历史并伴随报告或回合结束）。取消/崩溃时只重放未被模型真正读走的输入。 | 避免崩溃丢消息，也避免重复喂入已处理指令。 |
| **瞬时故障自动退避重试** | 区分瞬时错误（408/429/5xx、网络断连超时）与硬错误（如 prepare 脚本失败），前者自动 3 次递增退避续跑，不立即报错扰人（[`src/executor/dsh.ts`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/src/executor/dsh.ts)）。 | 防止模型接口偶发抖动导致后台大面积停摆。 |
| **重启自动续跑 + Recovery Note** | 重启时区分“执行中被打断”与“已稳定在 waiting/blocked”；前者按最老工单优先新建 Assignment 续跑，并注入标准恢复提示（先查目录、git 历史、外部状态，禁止重复外部动作）。 | 解决守护进程升级/崩溃后在途任务“半死不活”的问题。 |
| **并发槽位 + 人类 `+1` 优先槽** | `WorkerSlots` 限制全局并发 Worker 数量，超额排队；但专门为人类追问/状态查询预留 `+1` 优先槽，且唤醒优先于新启动。 | 防止批量新任务把人类正在交互的工单饿死。 |
| **全局 `Pause processing`** | 暂停新评估、新派工、自动投递与外发回复，但不打断正在执行的回合，同时继续记录新事件；恢复时自动顺延评估超时截止时间。 | 提供安全的运维应急与升级窗口。 |
| **提示词版本化与 `Default updated`** | 用户覆写内置提示词时记录原始默认基线 `base`；系统升级修改了内置默认文案时，自动保留用户修改并标出 `Default updated`，展示新旧默认三向对比。 | 解决自定义提示词在版本升级后“悄悄漂移”或“覆盖丢失”的两难。 |
| **四态健康退出码** | 运维脚本返回 `0`（正常）、`1`（运行时故障，重启可能恢复）、`2`（外部源/策略同步异常，重启无效需人工）、`3`（待配置）。 | 让外部定时巡检脚本能准确决策“静默 / 自动重启 / 通知人类”。 |

---

## 三、与 Swarx 的定位差异：先划清边界

借鉴之前必须先认清两者的产品象限差异，避免把“团队常驻单仓 Bot”的解法生搬到“个人本地多智能体工作台”上：

| 维度 | DeepSeek `dsh-superagent` | Swarx（当前定位） |
| --- | --- | --- |
| **核心场景** | **团队常驻单仓自动化成员**：持续监听 GitHub / 飞书，在人不在场时主动/被动接单交 PR | **个人本地多智能体协作运行时与原生桌面工作台**：开发者在终端/桌面主动拆工，多成员协同交付本地代码 |
| **并行维度** | **跨工单并行**：1 工单 = 1 独立 Worker 跑完闭环，工单间弱耦合 | **任务内协同 + 跨任务并行**：1 任务内前台 Lead 拆工、多 Fixer 并行、独立 Verifier 交叉复验并受控合入 |
| **安全模型** | Worker 跑 `danger-full-access`，靠专用 OS 用户和独立机器人账号隔离；命令 shim 明确声明**不是安全边界** | 运行在开发者个人本机并驱动异构外部 ACP CLI，依赖内核级确定性规则引擎（[policy.go](../internal/policy/policy.go)）、凭据目录硬拒绝、软链防逃逸、`decided_by` 审计与 Worker MCP 鉴权隔离 |
| **质量闭环** | 单 Worker 自审 + 依赖仓库 CI 与人类/Bot PR Review | 独立 `verifier` 角色 + 不可变 `ref_sha` 锚定 + 可推翻验收结论 + 返工 3 轮熔断 + 合入安全门禁 |
| **交互重心** | 外部 IM / GitHub 线程为主，Web 面板为监督后台 | Skill-first（Codex / Agy 前台）+ 内嵌 Ghostty 的原生桌面工作台 |

**必须坚持的 Swarx 优势**：强权限策略引擎、独立 Verifier 交叉复验、不可变 SHA 锚定合入、三层预设白名单防静默消耗其他订阅，以及原生 PTY 工作台。

---

## 四、对 Swarx 的可落地启发（按优先级分层）

### P0：近期高收益、低侵入，直击当前实现缺口

#### 1. 接通已有 `Retryable` 错误分类做自动退避重试，并补齐 `WorkerFailed` 注意力告警
- **现状核对**：
  - [internal/acp/errors.go](../internal/acp/errors.go) 的 `ClassifyError` 已经细致区分了 `Retryable: true/false`（超时、429、-32603、意外 EOF 为可重试；未认证、二进制缺失为不可重试）。
  - 但 [internal/swarm/workers.go](../internal/swarm/workers.go) 的 `handleTurnError` 并未消费 `Retryable`，一旦单次 ACP 调用遭遇网络抖动或服务端 5xx 就直接将成员置为 `WorkerFailed` 并终止 runner。
  - 同时 [cmd/swarx-gui/attention.go](../cmd/swarx-gui/attention.go) 的 `EvaluateWorkerAttention` 仅对 `WorkerQuotaExhausted` 生成 Attention Ring，漏掉了 `WorkerFailed`（尽管 Members 面板里给了重试按钮），普通失败在侧栏容易被静默忽略。
- **落地建议**：
  - 在 `workerRunner` 回合循环中消费 `protocol.Error.Retryable`：对非配额耗尽类的瞬时故障自动做 2–3 次有界指数退避续跑，期间保持运行/重试态而不立刻打扰用户；
  - 只有重试耗尽或遇到不可重试错误时才落入 `WorkerFailed`，并在 `EvaluateWorkerAttention` 中点亮对应的 Attention Ring；
  - 若命中 `ErrQuotaExhausted` 且预设已配置显式 `fallback`（在当前任务已授权白名单内），可评估是否支持可控的自动切换降级。

#### 2. 把互斥穷尽的“待人工阶段”推导下沉为领域层单一真相源
- **现状核对**：目前 `AttentionItem` 优先级判断只存在于桌面端 [cmd/swarx-gui/attention.go](../cmd/swarx-gui/attention.go)；CLI `swarx status`、MCP `swarm_status` 与桌面端各自拼装摘要，且未统一覆盖“成员失败”和“所有送验均已通过/待 Lead 或用户最终收口”的阶段。
- **落地建议**：
  - 借鉴 [`src/core/stage.ts`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/src/core/stage.ts) 的纯函数查表模式，在 `internal/protocol` / `internal/swarm` 定义互斥、穷尽、有明确优先级的 Task/Worker `Stage` 与 `Attention` 推导，并在 `TaskSnapshot` 中输出，让桌面端、CLI、MCP 与系统通知消费同一真相源（契合 [AGENT-LINT.md](../AGENT-LINT.md) L3/L5）；
  - 贯彻 DS 的面板减法：健康态不占空间、数字只在改变用户行动时出现。

#### 3. 完善守护进程重启恢复：区分中断类型 + 注入防重复副作用的 `Recovery Note`
- **现状核对**：
  - [internal/swarm/coordinator.go](../internal/swarm/coordinator.go) 的 `rehydrate` 在守护进程重启时，会把原本处于 `starting`/`running`/`waiting_permission` 的 Worker 一律归为 `WorkerStopped`（`"daemon restarted"`），必须靠后续人工或前台再次 `@name` 点名才会 revive。
  - 虽然 [internal/swarm/workers.go](../internal/swarm/workers.go) 已经通过 `MarkRead` 与 `MarkProcessed` 分离保证了异常回合不丢失未处理帖子，但重启后缺乏自动续跑策略，且 `buildHandoffPrompt` 缺少“先核对工作树、git log 与已有产物，避免重复执行外部副作用”的显式恢复指令。
- **落地建议**：
  - 在 `buildHandoffPrompt` 中补入标准 Recovery Note（先查 `git status`/`git log`/已改动文件再续作，禁止盲目重做已完成动作）；
  - 区分“用户手动 `stop`”与“守护进程重启中断”，至少支持在桌面/CLI 一键恢复所有重启中断的成员，并可按配置开启非权限阻塞在途成员的重启自动续跑。

---

### P1：中期演进，提升多任务规模化稳定性与协作质量

#### 4. 引入 `WorkerSlots` 并发槽位（含人类优先槽）与全局 `Pause` 运维闸门
- **背景**：随着一个 `swarxd` 同时承载多个项目与多项后台任务，缺乏全局并发上限会导致本机 CPU、构建目录与模型限流同时被打爆。
- **落地建议**：
  - 增加全局 `max_concurrent_workers` 配置与 `WorkerQueued` 排队态；
  - 借鉴 `WorkerSlots` 的 `+1` 优先槽策略：用户的澄清答复、审批放行后的唤醒、手动重试优先获得槽位，绝不被新派工饿死；
  - 提供 `swarx pause / resume`（不中断当前正在跑的回合，只冻结新派工与自动唤醒），方便用户做本地大构建、切网络或升级 `swarxd`。

#### 5. 吸收经实战打磨的提示词与交接纪律
可直接反哺 [skills/swarx/SKILL.md](../skills/swarx/SKILL.md) 与 [internal/swarm/workers.go](../internal/swarm/workers.go) 中的 `buildInitialWorkerPrompt` / `formatPostsForPrompt`：
- **防转述失真与按指针读大块文本**：引导 Lead 派工时保留用户原始约束和文件/问题指针，少写冗长的二手猜测；`formatPostsForPrompt` 对 `stat`/`patch_summary` 截断时，直接附上对应的 `#seq` 或 `worker_diff` 精确读取指引。
- **按影响面停机、诚实区分草案与就绪**：明确告知 Worker 局部实现直接跑完测试送验；遇公共契约变化或未决设计取舍时，用 `worker_ask_lead` 提一个具体可拍板的问题，而非在普通帖子中模糊描述；禁止把未完成草案或缺少必要证据（如 UI 改动缺少前后对比）的改动调用 `worker_submit_verify`。
- **未来若支持项目级协作提示词定制**：可借鉴 DS 的“覆写记录原始默认基线 `base` + 升级时标记 `Default updated` 三向比对”机制，避免升级 `swarx` 后用户项目自定义规则与内置新规范静默冲突。

#### 6. 渐进解耦 `Coordinator`：持久化 `Effects` 队列与按角色收窄接口
- **现状核对**：[internal/swarm/coordinator.go](../internal/swarm/coordinator.go)（2300+ 行）与 [internal/swarm/workers.go](../internal/swarm/workers.go)（1600+ 行）同时承担领域状态机、goroutine 调度、ACP 进程控制与 SSE 推送；如 `reviveWorkerAsync` 仍是内存里的裸 `go func()`，重启或瞬时失败时缺少持久化补偿。
- **落地建议**：无需推倒重写，但在引入自动重试、并发排队或未来外部触发源时，可逐步引入一张轻量的 SQLite `effects` 表承接“事务内入队、提交后重试消费”的异步动作，并按 Lead / Worker / GUI / Daemon 角色收窄 `Coordinator` 暴露面。

---

### P2：远期演进方向（若探索常驻值守或外部触发源）

如果 Swarx 未来希望从“人工在终端/桌面显式启动任务”扩展到“常驻值守模式”（例如监听 GitHub Issue/PR Review、飞书群聊或本地 CI 失败自动起任务），`dsh-superagent` 提供了一套已趟过主要深坑的参考蓝图：

1. **先影子、再自动（`off → observe → auto`）**：任何自动建任务规则上线时必须默认走 `observe` 记录评估日志，确认误触发可控后再开启自动派工。
2. **`SourceKind` 声明式接入协议**：参考 [`docs/008-cookbook.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/008-cookbook.md)，将事件拉取、游标提交（先存 Trigger 再推游标）、作用域过滤、翻页读上下文、幂等回复（区分可重试失败与永久失效 `gone`）和组件级健康上报抽象为统一接口。
3. **四态运维退出码（也可先行增强 `swarx doctor`）**：当前 [cmd/swarx/cmd_doctor.go](../cmd/swarx/cmd_doctor.go) 的 `cmdDoctor` 无论 `swarxd` 是否存活或配置是否有效，均通过 `a.succeed` 返回退出码 `0`。引入类似 `0 正常 / 1 守护进程异常可重启 / 2 外部依赖或驱动异常勿盲目重启 / 3 缺少配置` 的机器可判定退出码（可由 `--strict` 或独立状态子命令暴露，保持现有兼容），将大幅提升脚本化与自动化巡检体验。

---

## 五、明确不照搬的部分（避坑清单）

1. **不照搬 `danger-full-access` + 命令 shim 替代安全边界**：Swarx 运行在开发者日常主力机上，凭据目录硬拒绝、符号链接解析、`decided_by` 审计与 Worker MCP Token 隔离是底线，绝不放松。
2. **不取消独立 `verifier` 退回单 Worker 闭环**：本地深度开发场景下，独立 Verifier 复验 + 不可变 SHA 锚定 + 返工熔断比单 Worker 自审可靠得多。
3. **不强行把前台 Lead 改造成纯 Router**：Swarx 的前台就是用户正在交互的官方 CLI，能直接干的小活当场干完、需要并行或独立复验时再派工，这种渐进式体验是 Swarx 的核心优势。
4. **当前阶段不引入跨平台多人准入表与 Bot 白名单**：在 Swarx 仍是个人本地工作台定位时，引入复杂的团队成员同步与准入矩阵只会徒增概念与维护成本，反倒违背了 DS 自己推崇的“少概念、少配置”原则。

---

## 六、参考索引

- DeepSeek 原型仓库：[deepseek-ai/dsh-superagent-prototype](https://github.com/deepseek-ai/dsh-superagent-prototype)（commit `8c32a9dc`）
  - 理念与领域：[`docs/000-philosophy.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/000-philosophy.md) · [`docs/001-domain.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/001-domain.md) · [`docs/002-authorization.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/002-authorization.md)
  - 执行、提示词与面板：[`docs/003-execution.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/003-execution.md) · [`docs/004-prompts.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/004-prompts.md) · [`docs/005-panel.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/005-panel.md) · [`docs/006-deployment.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/006-deployment.md) · [`docs/007-architecture.md`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/docs/007-architecture.md)
  - 关键实现：[`src/core/stage.ts`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/src/core/stage.ts) · [`src/app/effects.ts`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/src/app/effects.ts) · [`src/executor/dsh.ts`](https://github.com/deepseek-ai/dsh-superagent-prototype/blob/main/src/executor/dsh.ts)
- Swarx 对照源码：
  - 错误分类与成员运行：[internal/acp/errors.go](../internal/acp/errors.go) · [internal/swarm/workers.go](../internal/swarm/workers.go) · [internal/swarm/coordinator.go](../internal/swarm/coordinator.go)
  - 安全策略与诊断：[internal/policy/policy.go](../internal/policy/policy.go) · [cmd/swarx/cmd_doctor.go](../cmd/swarx/cmd_doctor.go)
  - 桌面注意力与 Skill：[cmd/swarx-gui/attention.go](../cmd/swarx-gui/attention.go) · [skills/swarx/SKILL.md](../skills/swarx/SKILL.md)
