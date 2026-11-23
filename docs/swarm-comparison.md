# Swarx 与 Antigravity Swarm 的协作机制对比

作者公开提交证据，验证员用同一份样本复测，失败时直接找原作者。Antigravity 用这条路径排查了 PDF 导出乱码；Swarx 的 CSV 端到端测试也覆盖了这条路径，并在合入时核对送验版本。下一项最值得补的是让验证员只凭送验帖就能找到正确的工作副本、样本和复验命令。[PDF 案例](https://x.com/i/article/2122991361402228736) · [Antigravity 实现调查](antigravity-swarm-plugin.md) · [CSV 端到端测试](../tests/e2e/csv_export_e2e_test.go)

## 一次交接如何完成

| 环节 | Antigravity Swarm | Swarx |
| --- | --- | --- |
| 派工 | 协调者为成员创建独立会话。任务书同时进入成员首轮消息和公共黑板。 | 负责人通过 CLI 或 MCP 派工。守护进程启动 ACP 成员会话，把任务目标、约定、工作区和带楼层号的任务书交给成员。[派工与首轮提示](../internal/swarm/workers.go) |
| 发帖与取证 | 黑板按序追加。成员可按楼层读旧帖；点名个人或频道用于交接，其他成员仍可按可见范围回查。 | SQLite 为每项任务保存追加帖子和成员游标。可点名个人、角色组或全体。成员读板支持起始楼层和条数；取几条不相邻的旧帖需分别查询。[消息板存储](../internal/store/board_permissions.go) · [成员工具](../internal/mcp/tools_worker.go) |
| 等待与唤醒 | 成员通常只因点名而醒；等待时传自己实际读到的楼层。面板结合会话执行记录判断成员是否在工作。 | 成员等待期间不调用模型；收到通知后，按已处理游标补读定向帖子。等需求澄清时，普通点名和广播留在板上，待该成员的问题全部答完再继续。[回合调度](../internal/swarm/workers.go) · [澄清记录](../internal/swarm/clarifications.go) |
| 返工与合入 | 验证员引用失败样本并点名作者。用户可以沿帖子回看修复、复验和完成说明。 | 验证员提交通过或失败结论。失败回到作者，连续失败达到上限后升级给负责人。独立工作树送验时记录 Git 提交 SHA。用户授予负责人合入权限后，负责人仍须满足当前验收条件。[验收处理](../internal/swarm/workers.go) · [合入判定](../internal/swarm/coordinator.go) |
| 观察与恢复 | 只读侧车展示黑板、名册和执行活动。内置概览用计划描述目标和分工，从帖子取进度；另保留 narrator 视图。 | 桌面从守护进程读取任务、成员、审批、帖子和差异。黑板可在重启后回查；最近工具活动只保存在有上限的内存缓冲区。切换预设时可恢复原会话，或向新会话补充任务上下文。[工作台](../cmd/swarx-gui/workbench.go) · [任务快照](../internal/swarm/coordinator.go) |

## 两条回归边界

- **同一版本的验收结论可以被推翻。** 独立工作树的同一 SHA 先通过、后被打回，即使随后取得用户授权，负责人也不能沿用早先的通过记录合入。回归测试核对合入结果和主仓的实际 HEAD，还覆盖了重启后读取旧记录的情形。同一 SHA 重新通过验收后，可以按授权正常合入。[真实 Git 合入测试](../internal/daemon/verification_merge_test.go)
- **待澄清成员可以收帖，答完问题后再行动。** 直接点名一个仍有未答问题的成员，或在两个问题只答了一个时发送广播，都会把帖子留在板上。回归测试记录在线成员收到的模型输入。最后一个问题答完，下一回合应同时收到答案和积压的普通帖子。[在线成员回合测试](../internal/swarm/live_clarification_test.go)

在仓库根目录运行这两组回归测试：

```sh
CGO_ENABLED=0 go test -count=1 -run '^(TestDaemonLatestVerificationControlsLeadMerge|TestLiveWorkerWaitsForAllClarifications)$' ./internal/daemon ./internal/swarm
```

## 现有实现还差什么

### P0-1：让送验交接仅凭消息板即可复验

- **送验元数据缺少工作副本与复验凭据。** `SubmitVerify` 目前只记录 `author_worker_id`、`author_worker_name`、`branch_name`、`changed_files`、`stat` 与 `patch_summary`，未写入 `worktree_path`，也没有样本路径和复验命令字段；在 `WorktreeAuto` 下未显式指定工作树的 `verifier` 会留在主工作区，无法仅凭送验帖定位作者的隔离工作树。这也是现有 CSV 端到端测试仍通过测试进程共享变量 `fixerWorktree` 传递目录的原因。[送验处理](../internal/swarm/workers.go) · [CSV 端到端测试](../tests/e2e/csv_export_e2e_test.go)
- **唤醒提示词丢弃了帖子元数据。** `formatPostsForPrompt` 只拼装 `#seq`、`kind`、`author`、`ref_sha` 和正文，未带出 `author_worker_id`、`branch_name`、`worktree_path`、`changed_files` 等结构化元数据。验证员被唤醒时在首轮拿不到 `worker_report_verify` 所需的 `target_id`，只能额外多跑一次 `worker_read_board`。[唤醒提示拼装](../internal/swarm/workers.go)
- **成员工具缺少 Diff 入口、精准楼层回查与非 Git 兼容性对齐。** 守护进程 `diff` 路由已放行成员凭证访问，但成员 MCP 未暴露 `worker_diff`；`worker_read_board` 仅支持 `since_seq` 与 `limit`，缺少 Antigravity `read_board` 按不相邻 `seqs` 列表取证的能力。此外，`worker_report_verify` 在工具层强检 `ref_sha` 非空，而服务端 `CommitAndAnchor` 在非 Git 共享目录下会返回空 `HeadSHA`（`ReportVerify` 仅对带分支或锚定 SHA 的成员要求 `ref_sha`），两者契约尚未对齐。[成员工具](../internal/mcp/tools_worker.go) · [Diff 路由](../internal/daemon/routes.go) · [验收处理](../internal/swarm/workers.go)
- **验收结论缺少原送验帖关联与桌面回跳。** `ReportVerifyRequest` 没有关联原送验楼层的字段（如 `submit_post_seq`）；桌面消息板主列表 `renderBoardPosts` 未渲染 `#seq` 楼层号，Diff 视图中的 `renderBranchVerification` 也只做纯文本展示，无法点击跳回对应的送验或验收帖。[请求定义](../internal/protocol/dto.go) · [桌面消息板](../cmd/swarx-gui/workbench.go) · [验证展示](../cmd/swarx-gui/review_actions.go)

### P0-2：按成员粒度定位停滞与修复巡检盲区

- **单人忙碌导致整项任务跳过巡检。** `checkIdleTasks` 中只要任意一名成员处于 `Active()`（`starting`/`running`）或 `Blocked()`（`waiting_permission`/`waiting_clarification`），就会刷新全任务活动时间并跳过整项任务。只要另一名成员仍在运行，已静默等待验收的 `submit_verify`（`findUnverifiedSubmitTarget`）就不会触发催办。[静默巡检](../internal/swarm/coordinator.go)
- **成员态缺少真实活动与等待关系。** `Worker` 结构体只有状态变更时更新的 `updated_at`，`TaskSnapshot` 也未附带各成员的 `last_activity_at`、最近工具动作、`member_cursors` 已读/已处理游标，以及“正在等谁 / 未验收送验帖”状态。[协议类型](../internal/protocol/types.go) · [任务快照](../internal/swarm/coordinator.go)
- **活动缓冲区会被单个成员的流式文本刷爆。** `OnActivity` 把高频的 `message_chunk` / `thought_chunk` 与 `tool_call` 一并写入按任务共享、上限 100 条（`maxTaskRecentActivities`）的内存切片 `recentActivities[taskID]`；一个成员连续吐出文本就会挤掉同任务其他成员的工具调用，且守护进程重启即丢失。[活动回调](../internal/swarm/workers.go) · [活动缓冲](../internal/swarm/coordinator.go)

### P0-3：提示词成本纪律、路由边界与授权收口

- **成员提示词缺少成本纪律与角色规范。** Antigravity 实践表明“每次 `@` 都花掉对方一个回合”的提示词纪律最能压住 token 消耗；当前 `buildInitialWorkerPrompt` 只列出 5 个工具名，缺少“禁止用 `@all` 报进度、不要客套确认、只 `@` 下一个行动者、交付或阻塞才 `@lead`”、按 `fixer`/`verifier` 区分的标准交接流程以及初始团队名册。[首轮提示拼装](../internal/swarm/workers.go) · [Antigravity 实现调查](antigravity-swarm-plugin.md)
- **`@mention` 正则缺少词首边界。** `mentionRe`（`@([a-zA-Z0-9][a-zA-Z0-9._-]*)`）未要求 `@` 位于词首或非字母数字之后，邮件地址或带作用域包版本（如 `foo@all`、`pkg@fixer`）会被误识别为点名唤醒。[提及解析](../internal/swarm/coordinator.go)
- **未拦截保留成员名，新成员游标未从板头起步。** `SpawnWorker` 未禁止创建与 `lead`、`all`、`user`、`monitor`、`verifiers`、`fixers`、`generals` 冲突的成员名；同时新成员 `member_cursors` 默认从 `0` 开始，若建人前板上发过 `@all`，首轮会把历史广播一起拼进 `Additional messages`。[派工与回合](../internal/swarm/workers.go) · [存储校验](../internal/store/entities.go)
- **审批模式切换缺少用户授权校验。** `SetApprovalMode` 接收 `req.UpdatedBy` 但未做校验，且 `swarm_set_approval_mode` 直接暴露给前台 LLM（固定写入 `UpdatedBy: "lead"`）。对比 `MergeWorker` 严格限制仅 `user` 可开关 `allow_lead_merge`，当前前台 LLM 可自行把任务从 `manual` 切到 `always_allow`，与操作规范冲突。[审批模式](../internal/swarm/permissions.go) · [负责人工具](../internal/mcp/tools_lead.go) · [协作操作](../skills/swarx/references/operations.md)

### 明确延后或不做（不照搬 Antigravity）

- **Channels（多频道）与 Narrator（独立画页成员 + `view.html` iframe）：** 本机 4 场 Antigravity 真实任务共 119 条帖子、0 条频道控制记录，且开启内置概览后也不再起 narrator；Swarx 现有单板加个人/角色组点名与原生桌面直读已够用。
- **多机 Spanner 后端、成员自建 helper、蜜蜂动画与关系图：** Spanner 超出本地单机定位；禁止后台成员自建子代理是 Swarx 的隔离边界；关系图等可视化在交接复验与停滞定位补齐后再按使用情况评估。
- **跨客户端会话 `fork`：** Swarx 面向异构外部 CLI（ACP），标准 ACP 协议不支持从前台交互会话直接 fork 上下文，强做会引入脆弱耦合。

## 多做了或可精简清理的内容

- **桌面端重复实现了 `DaemonClient` 与简化 SSE 解析器。** `internal/client` 已提供完整的 Unix socket REST、懒启动与带 `Last-Event-ID` 断点续传的 `SubscribeEvents`，但桌面端仍自建一套 `DaemonClient`（且其 SSE 解析未传 `Last-Event-ID`），导致 `internal/client/sse.go` 在生产代码零调用，同时迫使服务端为 `/v1/profiles` 并存 `GET` 查询与 `POST` JSON 两套接口。为 `internal/client` 补上 `SyncPTYTheme` 即可淘汰重复客户端。[标准客户端](../internal/client/client.go) · [SSE 客户端](../internal/client/sse.go) · [桌面客户端](../cmd/swarx-gui/client.go) · [预设请求扩展](../cmd/swarx-gui/profiles_view.go) · [服务端路由](../internal/daemon/routes.go)
- **桌面端精简侧栏后残留的生产零调用死代码：**
  - `sideTabStream`、`sideTabActivity`、`sideTabPermissions`、`sideTabInbox` 均已合并进 `sideTabBoard`，但仍作为独立分支留在 [工作台](../cmd/swarx-gui/workbench.go)、[关注度计算](../cmd/swarx-gui/attention.go) 与 [导航路由](../cmd/swarx-gui/navigation.go) 中；[导航路由](../cmd/swarx-gui/navigation.go) 中的 `wait-perm-` / `wait-clarify-` / `wait-rework-` / `wait-merge-` / `wait-ready-` 通知前缀也已无发送方。
  - [标签与阶段辅助](../cmd/swarx-gui/labels.go) 中的 `railFilter*` 常量与 `taskStageProgress`，以及 [关注度计算](../cmd/swarx-gui/attention.go) 中的 `ActiveWorkerToolSummary`、`ActiveTaskToolSummary`、`RecentWorkerActivities`、`LatestWorkerBoardSummary`、`LatestTaskBoardSummary` 在生产 UI 均无调用点。
- **后端无真实入口消费的接口与超前抽象：**
  - `AckCursor`（`POST /v1/tasks/{id}/cursor`）与 `/v1/workspaces`（`ListWorkspaces` / `EnsureWorkspace`）已打通路由、协调器与客户端，但 CLI、MCP 和桌面端均未调用（`Wait` 与 `workerRunner` 内部已自动推进游标，创建任务/PTY 时内部已自动调用 `store.EnsureWorkspace`）。[服务端路由](../internal/daemon/routes.go) · [协调器](../internal/swarm/coordinator.go) · [标准客户端](../internal/client/client.go)
  - 改造原子 `AppendVerificationReport` 后，[存储实体层](../internal/store/entities.go) 中的 `IncrementWorkerRework`、`ResetWorkerRework`、`UpdateWorker`、`UpdateTaskAllowedProfiles` 与 `ListPTYSessions` 在生产代码已无调用。
  - ACP 层预留的 `DriverKindNonACP` 与 `CustomAdapter` 目前无配置入口可启用；`EventUsageUpdate` 仅发射不含用量数据的空事件且前端未消费。[ACP 类型](../internal/acp/types.go) · [ACP 适配](../internal/acp/adapters.go) · [ACP 驱动](../internal/acp/driver.go)
- **Lead MCP 工具面偏碎。** 目前向前台暴露 16 个工具（Antigravity 为 4 个），占较多 schema 上下文；后续可在保留强校验的前提下，评估合并重叠的查询与运维动作（并收口 `swarm_set_approval_mode`）。[负责人工具](../internal/mcp/tools_lead.go)

## 比 Antigravity 更重但必须保留的能力

- **`swarxd` 常驻守护进程 + SQLite 事务 + Unix Socket：** 负责跨 Codex CLI、Antigravity CLI 与桌面工作台共享状态、客户端关闭后继续推进，并用 SQLite 事务保证楼层号、验收通过/打回撤销与合并锁的原子一致，同时使 UI 崩溃不拖垮运行时。[服务端路由](../internal/daemon/routes.go) · [消息板存储](../internal/store/board_permissions.go)
- **确定性权限策略引擎 + `decided_by` 审计 + Worker MCP 硬隔离：** Swarx 驱动外部异构 ACP 进程，缺少单宿主沙箱兜底；凭据目录硬拒绝、符号链接防逃逸、`decided_by` 审计与 `ModeWorker` 隔离（worker token 鉴权、禁止调 `swarm_*` 及伪造身份）是核心安全底线。[策略引擎](../internal/policy/policy.go) · [权限流转](../internal/swarm/permissions.go) · [MCP 隔离](../internal/mcp/server.go)
- **三层授权预设 + `LookPath` 只探测不执行 + 前台模型继承：** 防止跨 CLI 场景静默消耗未授权订阅配额，并让合成 `self` 成员准确跟随前台当前回合模型。[预设解析](../internal/profile/profile.go) · [Antigravity 回合读取](../internal/agysession/model.go) · [Codex 回合读取](../internal/codexsession/model.go)
- **不可变 SHA 锚定 + 可推翻验证结论 + 合入安全门禁 + 返工熔断：** 用代码硬门禁替代纯提示词约定，保证送验版本防漂移、打回后撤销旧通过状态、未授权或冲突/脏主工作区时暂停在 `waiting_merge` 保护用户现场、连续失败达上限自动升级。[工作树管理](../internal/worktree/worktree.go) · [合入判定](../internal/swarm/coordinator.go) · [验收处理](../internal/swarm/workers.go)
- **澄清阻塞状态机与服务端 `lead_wait_seq` 游标：** 确保待澄清成员在问题全部答完前不被普通帖子误唤醒，负责人 `swarm_wait` 也不会重放已消费事件。[澄清记录](../internal/swarm/clarifications.go) · [等待游标](../internal/swarm/coordinator.go)
- **守护进程托管 PTY 与原生桌面工作台：** 通过无头 Ghostty `Mirror` 帧同步避免缩放/重连光标错位，承载终端与协作审阅一体的桌面工作台体验。[PTY 托管](../internal/ptyhost/host.go) · [工作台](../cmd/swarx-gui/workbench.go)

## 建议推进顺序

1. **补齐可独立复验的交接闭环：** `SubmitVerify` 写入 `worktree_path` 与复验凭据 → `formatPostsForPrompt` 带出关键元数据 → 暴露 `worker_diff` 与 `worker_read_board(seqs)` 并对齐非 Git `ref_sha` 校验 → `ReportVerify` 关联原送验 `#seq` 并在桌面支持跳回 → 移除 CSV 端到端测试里的 `fixerWorktree` 共享变量捷径。
2. **补齐成员级停滞可见性与修复巡检盲区：** 拆分按成员隔离的活动历史（过滤或折叠高频流式文本块）并持久化成员 `last_activity_at` → 在 `TaskSnapshot` 暴露成员游标与当前等待对象 → 修复 `checkIdleTasks` 单人忙碌屏蔽全任务的问题。
3. **修补内核成本纪律与安全边界：** 补全 `buildInitialWorkerPrompt` 成本纪律与角色规范、为 `mentionRe` 加词首边界、拦截保留成员名、新成员游标从板头起步，并为 `SetApprovalMode` 补齐 `user` 授权校验。
4. **做一次减法重构：** 桌面端迁移到 `internal/client` 并删除重复客户端及废弃侧栏/汇总死代码，同步清理无生产入口的后端接口与废弃 store 方法，并评估收敛 Lead MCP 工具面。
