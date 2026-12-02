# 协作操作

## 前台标识和模型读取

使用当前客户端在 Swarx 中的标识。例如，内置的 Codex 读取适配使用 `codex`，Antigravity 使用 `agy`。其他已接入的宿主若能直接提供本回合模型 ID，可在派工请求中传入该值，无需调用本地读取命令。后台执行仍需相应的可用驱动。

## CLI 派工速查

首次派工时在项目目录查询名册。将示例中的任务 ID、成员名、模型、档位和职责替换为实际值；模型和档位使用该驱动返回的精确 ID。已设置 `SWARX_TASK_ID` 的托管终端会沿用当前任务。

```sh
swarx --json profiles list --lead-agent agy
swarx --json create-task --lead-agent agy --title "任务标题" --goal "验收目标"
swarx --json spawn --task TASK_ID --name MEMBER --agent codex --model MODEL_ID --thinking LEVEL --brief "负责范围、产物及验收条件"
swarx --json wait --task TASK_ID
swarx --json board --task TASK_ID --seqs 16
```

名册包含已授权的预设和驱动报告的模型选项。一次性选择可通过 `--agent`、`--model` 和可选的 `--thinking` 派工；MCP 的对应字段是 `agent`、`model`、`thinking`。用户需要刷新驱动目录时使用 `swarx models --refresh`。项目或任务限定预设时，直选也须符合该限制。查询失败时按返回的驱动和错误处理，避免将配置全文写入日志。

共享目录默认核对整仓版本。若本次验收只涉及明确的源码、目录和依赖，可在派工时重复传 `--verify-path`（MCP 使用 `verify_paths`）列出全部验收输入。临时脚本、截图和日志写入验证员首轮提示提供的证据目录。需要交付的测试脚本应作为送验版本的一部分。

## 共享目录整体验收

多名成员在同一共享工作区（Git 仓库或普通目录）交付、且需要一次整体验收时，先收齐各自的 `submit_verify` 帖，再派一名在共享目录中的独立验证员。派工说明应给出需覆盖的送验序号和验收条件。验证员在共享目录运行时，临时验证脚本、截图和日志只写入证据目录（正常结单时会自动清理），需要交付的测试代码应由执行成员或负责人纳入送验版本。

1. 验证员读取送验帖，在测试前调用 `worker_integration_snapshot(covered_submit_seqs=[...])`。Git 目录默认覆盖整仓并纳入各项送验声明的验证路径；非 Git 目录汇总各项送验与 `verify_paths` 指定的路径（未指定时覆盖整个工作区，自动排除 `.swarx-verify-*`）。若整体验收还依赖其他被 Git 忽略或新生成的集成产物，可以通过 `verify_paths` 补充。
2. 在回执中的 `worktree_path` 运行验收。用 `worker_report_verify` 提交 `integration_snapshot_seq`（快照帖序号）、`result` 和 `summary`。失败时提供 `failed_tests` 和 `repro_steps`。
3. 负责人收到整体验收通过的正式 `verify_pass` 后，使用普通 `swarm_complete` 或 `swarx complete`。Swarx 会重新核对测试使用的工作区版本，按序号核销已列出的共享送验，并在结单帖记录被较新送验替代的覆盖项。未覆盖的最新送验和隔离分支仍各自走验收。工作区发生变化时，取新快照并重新验证。

## 成员预设

用户要求新增或调整预设时，用 `swarx profiles set`；需要收窄项目白名单时，用 `swarx profiles allow`。只填写用户指定的模型和推理档位。运行 `swarx profiles validate`，说明不兼容的档位，再查名册确认结果。发现本机装有某个 CLI 不代表用户已授权使用它的订阅。

## 审批和合入

- 默认审批模式与自动合入开关由用户在 `~/.config/swarx/policy.yaml` 或 `<repo>/.swarx/policy.yaml` 的 `default_approval_mode`、`default_allow_lead_merge` 配置（优先级：项目 > 全局 > 基线 `manual` / `false`；可用 `swarx policy show` 查看）。前台 LLM 不得通过 MCP 传入审批提权参数，也不得自行切换审批模式；在未配置全局/项目默认委托时保持 `manual` 兜底。
- 在用户启用 `lead_delegated` 后，常规测试、构建、局部实现细节、文件归属微调与测试策略取舍由 Lead 直接通过 `swarm_approve` / `swarm_reply` 拍板，并在阶段汇报或结单摘要向用户透明同步；仅当涉及不可逆外部动作、核心需求存在明显歧义或缺失关键用户偏好时，才暂停询问用户。
- 硬性拒绝规则与不可委托红线（如 `~/.ssh` / `~/.aws` / `~/.gnupg`、`git push`、越界写入、大范围破坏性删除）在 `lead_delegated` 与 `always_allow` 下始终由 `swarxd` 确定性拦截（返回 `non_delegable_permission`），任何情况下都不交由 LLM 代批，必须交由用户本人确认。
- 多人改动有冲突风险时，可用 `worktree=auto` 或 `on`。独立 worktree 的改动送验时用成员分支的提交 SHA 标识版本，遵守项目的提交授权。合入前核对送验 SHA、验证结论和用户的合入授权。缺少授权、版本变化或发生冲突时，保留分支和现场供用户处理。
- 用 `swarm_approve`、`swarm_merge` 处理审批与合入（CLI 对应 `approve`、`merge`）。审批模式只能由用户配置或通过桌面端 / 托盘浮窗 / `swarx approve-mode` CLI 切换。使用消息板或 API 沟通，勿向 PTY 注入输入或抓取终端画面。

前台 CLI 连接本地 Swarx socket 时也要遵守宿主的沙箱权限。若出现连接权限错误，按宿主的正常授权流程处理。

Codex 驱动支持时，Swarx 将默认自动复核模式切至同等沙箱的用户审批模式，使驱动转交的请求进入任务策略和审计。沙箱内可直接执行的动作仍由驱动处理。扩大沙箱权限（`request_permissions`）默认及项目级配置下须由用户决定，仅当用户在全局 `~/.config/swarx/policy.yaml` 显式配置放行规则（且未被项目级规则拒绝）时自动放行。有明确项目或全局规则的第三方 MCP 工具遵从有效策略（`rules` 不得绕过后台成员禁止调用 `swarm_*` 的限制）；没有匹配规则时，需用户审批。完整配置项与示例见 `docs/policy.md`；诊断应检查实际生效模式、工具调用结果及权限记录。

## 查看与运维控制

- 查看任务快照与成员状态用 `swarm_status`（CLI 对应 `status`）；只读消息板用 `swarm_board`（CLI 对应 `board`，支持传 `seqs` 拉取指定序号帖子），不会推进前台阅读游标。
- 成员运维统一使用 `swarm_worker`（`action` 取 `stop`、`retry` 或 `switch_profile`）：停止异常或不再需要的成员传 `action="stop"`（CLI 对应 `stop`）；对失败、已停止或配额恢复后的成员续跑传 `action="retry"`（CLI 对应 `retry`）；切换成员预设传 `action="switch_profile"` 并附 `profile_id`（CLI 对应 `switch-profile`）。

## 等待事件

- 普通的 `swarm_post` 和 `worker_post` 消息按 `recipients` 投递，CLI 对应 `swarx post --to`。普通消息支持本轮成员名或 ID、`lead`、`user`、`all` 及角色组。省略或传空列表仅留记录，正文中的 `@name` 不会唤醒成员。负责人追加交付时使用 `swarm_assign`（CLI 对应 `swarx assign`），指定一名本轮可行动的成员，并填写 `assignment_type="implementation"` 或 `"review"`。
- 实施成员送验时，将工单序号传给 `worker_submit_verify(assignment_seq=...)`。Swarx 自动选择验证员，缺少验证员时交负责人签收。验证员打回时，原成员按原工单号复交；专人验收或返工期间，同一共享目录的下一份正式实施须等复验通过。
- 复核工单发布时记录任务目录及工作区指纹。复核成员检查该目录，通过 `worker_post(assignment_seq=..., result="pass"|"fail", body=...)` 提交结论和证据，回执自动通知负责人。如果收到重查通知，按通知绑定的版本重新检查，使用原 `assignment_seq`，并传 `review_seq` 指明该通知的消息板序号（CLI 对应 `swarx post --assignment-seq SEQ --review-seq RECHECK_SEQ --result pass|fail`）。
- `swarm_status` 的 `pending_assignments` 列出未交付的实施工单和未通过的复核工单。提交回执和普通完工都会核对工作区指纹。如果版本已变化，系统拒绝将旧复核用于当前工作区，并向原复核成员发布重查通知。重复尝试会复用仍有效的通知。
- `board_message`：收到直接发给 `@lead` 的消息板新帖，核对发件人、内容和关联 SHA，按需回复、调度成员或直接采纳结果。
- `monitor_ping`：来自 `@monitor` 的静默提醒，通常提示全队长时间无进展或某成员可能卡住；先用 `swarm_status` 和 `swarm_board` 检查现场，再决定催办，或通过 `swarm_worker` 执行 `stop`、`retry` 或 `switch_profile`。
- `clarification_requested`：依据已有约定用 `swarm_reply` 回复；需要用户取舍时再询问。
- `rework_escalated` 或 `merge_conflict`：查看消息板、失败记录和 diff，保留送验版本，向用户说明需要决定的事项。
- `heartbeat`：检查成员状态、收件箱和消息板。配额耗尽或驱动出错时，可按预设的已授权 fallback，或经用户同意，用 `swarm_worker(action="switch_profile", ...)` 续跑。
- `ready_for_lead`：核对任务目标、变更、验证结果和合入状态；原交付需要修订时用 `swarm_post` 通知原成员，并保留原工单号；独立的后续交付用 `swarm_assign` 派工。只读任务可根据成员回帖直接验收。

## 处理结单冲突

`complete` 返回仍在工作的成员或待验帖时，先按序号读取原帖及之后的正式回执。指定给验证员的送验由验证员完成。直接路由给负责人的送验，经实际核验可用 `--accept-submit SEQ --reason "依据"` 签收，多份可重复传参。同一共享目录连续送验时，逐条签收已核验的交付。较新的全仓送验可作为最终版本依据，结单记录保留它覆盖的送验序号；旧交付声明的输入范围单独校验。存在遗留且明确决定中断时，用 `--interrupt --reason "中断原因与遗留事项"` 并向用户披露。`--force-cleanup` 独立控制工作树清理。正常任务结单后可以继续使用前台终端。

## 重开已完工任务（第 N 轮协作）

用户在同一会话对已完工任务追加需求时，无需放弃原任务：

- 使用 `swarm_reopen`（CLI 对应 `swarx reopen --task TASK_ID [--reason ...] [--goal ...]`）开启下一轮协作，`task.round` 递增并在消息板写入 `task_reopened` 分隔帖；也可对已完工任务直接执行 `swarm_spawn` / 普通 `swarm_post` / `retry` 或 `reuse_task_id`，系统会自动重开进入新轮次。调用 `swarm_assign` 前，先让收件人成为当前轮成员。
- 新轮次允许重新派出与上一轮同名的成员（如 `@fixer`、`@verifier`），上一轮历史记录与已停止成员保留在原轮次，不会被 `@all`、收件箱或送验签名交叉污染。
- 失败（`failed`）或已取消（`cancelled`）的任务属于不可逆终态，须另建新任务。
