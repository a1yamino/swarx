# Swarx 与 Antigravity Swarm 的协作机制对比

作者公开提交证据，验证员用同一份样本复测，失败时直接找原作者。Antigravity 用这条路径排查了 PDF 导出乱码；Swarx 的 CSV 端到端测试也覆盖了这条路径，并在合入时核对送验版本。目前 Swarx 已完成从送验独立复验交接、成员级停滞巡检到内核安全边界与桌面客户端减法重构的收口。[PDF 案例](https://x.com/i/article/2122991361402228736) · [Antigravity 实现调查](antigravity-swarm-plugin.md) · [CSV 端到端测试](../tests/e2e/csv_export_e2e_test.go)

## 一次交接如何完成

| 环节 | Antigravity Swarm | Swarx |
| --- | --- | --- |
| 派工 | 协调者为成员创建独立会话。任务书同时进入成员首轮消息和公共黑板。 | 负责人通过 CLI 或 MCP 派工。守护进程启动 ACP 成员会话，把任务目标、约定、工作区、团队名册、成本/交接规范和带楼层号的任务书交给成员。[派工与首轮提示](../internal/swarm/workers.go) |
| 发帖与取证 | 黑板按序追加。成员可按楼层读旧帖；点名个人或频道用于交接，其他成员仍可按可见范围回查。 | SQLite 为每项任务保存追加帖子和成员游标。可点名个人、角色组或全体。成员与负责人均支持按 `since_seq`/`limit` 或不相邻 `seqs` 列表取证（`worker_read_board(seqs)`、`swarm_board(seqs)`），成员端还提供 `worker_diff` 直接查看变更。[消息板存储](../internal/store/board_permissions.go) · [成员工具](../internal/mcp/tools_worker.go) · [负责人工具](../internal/mcp/tools_lead.go) |
| 等待与唤醒 | 成员通常只因点名而醒；等待时传自己实际读到的楼层。面板结合会话执行记录判断成员是否在工作。 | 成员等待期间不调用模型；收到通知后，按已处理游标补读定向帖子（新成员游标默认从建人时的板头起步）。等需求澄清时，普通点名和广播留在板上，待该成员的问题全部答完再继续。[回合调度](../internal/swarm/workers.go) · [澄清记录](../internal/swarm/clarifications.go) |
| 返工与合入 | 验证员引用失败样本并点名作者。用户可以沿帖子回看修复、复验和完成说明。 | `SubmitVerify` 写入 `worktree_path`、`sample_paths`、`verify_commands` 等结构化元数据并在唤醒提示词中直出；`ReportVerify` 关联 `submit_post_seq` 且与非 Git 共享目录空 `ref_sha` 对齐。失败回到作者，连续失败达到上限后升级给负责人；独立工作树送验记录 Git 提交 SHA，负责人合入时须满足当前验收条件。[验收处理](../internal/swarm/workers.go) · [合入判定](../internal/swarm/coordinator.go) |
| 观察与恢复 | 只读侧车展示黑板、名册和执行活动。内置概览用计划描述目标和分工，从帖子取进度；另保留 narrator 视图。 | 桌面统一复用 `internal/client`（支持 `Last-Event-ID` SSE 断点续传）读取任务、成员、审批、帖子与差异。消息板渲染 `#seq` 楼层并支持从 Diff/验证记录点击回跳；SQLite 持久化成员 `last_activity_at`（v4 迁移），按成员隔离并折叠流式文本的活动缓冲，`TaskSnapshot` 暴露 `WorkerStates` 与 `MemberCursors`。[工作台](../cmd/swarx-gui/workbench.go) · [任务快照](../internal/swarm/coordinator.go) |

## 两条回归边界

- **同一版本的验收结论可以被推翻。** 独立工作树的同一 SHA 先通过、后被打回，即使随后取得用户授权，负责人也不能沿用早先的通过记录合入。回归测试核对合入结果和主仓的实际 HEAD，还覆盖了重启后读取旧记录的情形。同一 SHA 重新通过验收后，可以按授权正常合入。[真实 Git 合入测试](../internal/daemon/verification_merge_test.go)
- **待澄清成员可以收帖，答完问题后再行动。** 直接点名一个仍有未答问题的成员，或在两个问题只答了一个时发送广播，都会把帖子留在板上。回归测试记录在线成员收到的模型输入。最后一个问题答完，下一回合应同时收到答案和积压的普通帖子。[在线成员回合测试](../internal/swarm/live_clarification_test.go)

CSV 端到端测试也已移除 `fixerWorktree` 测试进程共享变量捷径，改为仅凭送验帖元数据独立定位作者工作副本并复验；同时补齐了非 Git 共享目录、成员级静默催办、活动缓冲隔离、保留成员名、正文与结构化收件人隔离与建人前历史广播隔离等回归。[交接与停滞回归](../internal/swarm/handoff_stall_test.go) · [CSV 端到端测试](../tests/e2e/csv_export_e2e_test.go)

在仓库根目录运行核心边界回归测试：

```sh
CGO_ENABLED=0 go test -count=1 -run '^(TestDaemonLatestVerificationControlsLeadMerge|TestLiveWorkerWaitsForAllClarifications)$' ./internal/daemon ./internal/swarm
```

## 已收口的协作补齐与减法重构

对照 Antigravity Swarm 实践梳理的四组改进已在主线完成收口：

1. **独立复验交接闭环**：`SubmitVerify` 补充 `worktree_path`、`sample_paths` 与 `verify_commands`；`formatPostsForPrompt` 带出结构化送验元数据；新增 `worker_diff` 与 `worker_read_board(seqs)` / `swarm_board(seqs)`；`worker_report_verify` 放开非 Git 共享目录空 `ref_sha` 并支持关联 `submit_post_seq`；桌面消息板显示 `#seq` 楼层且 Diff 验证记录支持点击跳回对应楼层；移除 CSV 端到端测试中的 `fixerWorktree` 共享变量捷径。[验收处理](../internal/swarm/workers.go) · [成员工具](../internal/mcp/tools_worker.go) · [验证展示](../cmd/swarx-gui/review_actions.go)
2. **成员级停滞可见性与巡检修复**：持久化成员 `last_activity_at`（SQLite migration v4），按成员隔离内存活动缓冲并折叠高频流式文本块，在 `TaskSnapshot` 中暴露 `WorkerStates` 与 `MemberCursors`；修复 `checkIdleTasks` 因其他成员忙碌而跳过未验收 `submit_verify` 催办的盲区。[迁移脚本](../internal/store/migrations.go) · [协议类型](../internal/protocol/types.go) · [任务快照与巡检](../internal/swarm/coordinator.go)
3. **成本纪律与内核安全边界**：`buildInitialWorkerPrompt` 补齐防 `@all` 报进度、禁止客套确认、按 `fixer`/`verifier` 区分的交接规范及初始团队名册；发帖仅按 `recipients` 路由，并按当前轮次校验收件人；`SpawnWorker` 拦截保留成员名；新成员 `member_cursors` 默认从建人时的板头起步；`SetApprovalMode` 严格限制仅 `user` 可切换。[首轮提示拼装](../internal/swarm/workers.go) · [收件人校验与游标](../internal/swarm/coordinator.go) · [审批模式](../internal/swarm/permissions.go)
4. **客户端合并与减法清理**：删除桌面端重复的 HTTP/SSE 客户端并统一迁移至 `internal/client`（启用 `Last-Event-ID` 断点续传）；清理精简侧栏后残留的 `sideTab*` 别名、`wait-*` 通知前缀与未用汇总辅助；移除无消费的 `/workspaces`、`/cursor`、旧 `GET /v1/profiles` 分支与废弃 store 方法；移除 ACP 层未使用的 `DriverKindNonACP` 与空 `EventUsageUpdate`；Lead MCP 工具面由 16 个收口为 13 个（移除 `swarm_set_approval_mode`，将 `stop`/`retry`/`switch_profile` 合并为 `swarm_worker`，新增 `swarm_board(seqs)`）。[标准客户端](../internal/client/client.go) · [服务端路由](../internal/daemon/routes.go) · [负责人工具](../internal/mcp/tools_lead.go)

## 明确延后或不做（不照搬 Antigravity）

- **Channels（多频道）与 Narrator（独立画页成员 + `view.html` iframe）：** 本机 4 场 Antigravity 真实任务共 119 条帖子、0 条频道控制记录，且开启内置概览后也不再起 narrator；Swarx 现有单板加个人/角色组点名与原生桌面直读已够用。
- **多机 Spanner 后端、成员自建 helper、蜜蜂动画与关系图：** Spanner 超出本地单机定位；禁止后台成员自建子代理是 Swarx 的隔离边界；关系图等可视化在交接复验与停滞定位补齐后再按使用情况评估。
- **跨客户端会话 `fork`：** Swarx 面向异构外部 CLI（ACP），标准 ACP 协议不支持从前台交互会话直接 fork 上下文，强做会引入脆弱耦合。

## 比 Antigravity 更重但必须保留的能力

- **`swarxd` 常驻守护进程 + SQLite 事务 + Unix Socket：** 负责跨 Codex CLI、Antigravity CLI 与桌面工作台共享状态、客户端关闭后继续推进，并用 SQLite 事务保证楼层号、验收通过/打回撤销与合并锁的原子一致，同时使 UI 崩溃不拖垮运行时。[服务端路由](../internal/daemon/routes.go) · [消息板存储](../internal/store/board_permissions.go)
- **确定性权限策略引擎 + `decided_by` 审计 + Worker MCP 硬隔离：** Swarx 驱动外部异构 ACP 进程，缺少单宿主沙箱兜底；凭据目录硬拒绝、符号链接防逃逸、`decided_by` 审计与 `ModeWorker` 隔离（worker token 鉴权、禁止调 `swarm_*` 及伪造身份）是核心安全底线。[策略引擎](../internal/policy/policy.go) · [权限流转](../internal/swarm/permissions.go) · [MCP 隔离](../internal/mcp/server.go)
- **三层授权预设 + `LookPath` 只探测不执行 + 前台模型继承：** 防止跨 CLI 场景静默消耗未授权订阅配额，并让合成 `self` 成员准确跟随前台当前回合模型。[预设解析](../internal/profile/profile.go) · [Antigravity 回合读取](../internal/agysession/model.go) · [Codex 回合读取](../internal/codexsession/model.go)
- **不可变 SHA 锚定 + 可推翻验证结论 + 合入安全门禁 + 返工熔断：** 用代码硬门禁替代纯提示词约定，保证送验版本防漂移、打回后撤销旧通过状态、未授权或冲突/脏主工作区时暂停在 `waiting_merge` 保护用户现场、连续失败达上限自动升级。[工作树管理](../internal/worktree/worktree.go) · [合入判定](../internal/swarm/coordinator.go) · [验收处理](../internal/swarm/workers.go)
- **澄清阻塞状态机与服务端 `lead_wait_seq` 游标：** 确保待澄清成员在问题全部答完前不被普通帖子误唤醒，负责人 `swarm_wait` 也不会重放已消费事件。[澄清记录](../internal/swarm/clarifications.go) · [等待游标](../internal/swarm/coordinator.go)
- **守护进程托管 PTY 与原生桌面工作台：** 通过无头 Ghostty `Mirror` 帧同步避免缩放/重连光标错位，承载终端与协作审阅一体的桌面工作台体验。[PTY 托管](../internal/ptyhost/host.go) · [工作台](../cmd/swarx-gui/workbench.go)

## 当前保留的扩展位

- **`CustomAdapter` 可编程适配位**：[ACP 适配层](../internal/acp/adapters.go) 仍保留 `CustomAdapter` 作为代码级扩展位（目前仅由单元测试覆盖，尚未接出用户级 YAML 配置入口）。
- **Lead MCP 工具面**：当前向前台暴露 15 个工具（`swarm_list_profiles`、`swarm_create_task`、`swarm_spawn`、`swarm_assign`、`swarm_wait`、`swarm_status`、`swarm_board`、`swarm_inbox`、`swarm_post`、`swarm_reply`、`swarm_approve`、`swarm_merge`、`swarm_worker`、`swarm_complete`、`swarm_reopen`），后续可视模型上下文开销再评估是否进一步收口。[负责人工具](../internal/mcp/tools_lead.go)
