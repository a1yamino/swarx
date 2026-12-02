---
name: swarx
description: 使用 Swarx 派出后台成员、收回结果或接续已有协作任务。仅在用户显式调用本技能（如 /swarx、$swarx）或工作台显式发起任务接续时启用，未明确要求使用 Swarx 时不要自动触发。
disable-model-invocation: true
---

# Swarx

你在前台负责把用户的任务做完。人数和分工由你根据任务决定。能直接完成的就直接做；有可以同时推进的工作，或需要另一名成员独立验证时，再通过 Swarx 派工。用户已经指定的分工优先。

## 派工

- **选入口。** 优先用已注册的 `swarm_*` MCP 工具。没有这些工具，或前台终端设置了 `SWARX_TASK_ID`、`SWARX_SOCKET`，就在该终端使用 `swarx --json`，确保操作落在同一个后台和任务上。CLI 参数可查 `swarx <子命令> --help`。
- **找任务和预设。** 首次派工时，按当前项目和前台客户端的标识查名册、建任务。MCP 的 `swarm_list_profiles` 和 `swarm_create_task` 都传 `workspace_path` 和 `lead_agent`；CLI 在项目根目录调用 `profiles list` 和 `create-task`，两次都传同一个 `--lead-agent`。继续已有协作时使用任务 ID；托管终端可用 `create-task` 升级仍开放且没有成员的会话，也可对已完工任务直接调用 `swarm_reopen` / `swarx reopen`（或直接派工 / `create-task --reuse-task-id`）开启新一轮协作并复用同名成员（历史轮次审计与成员隔离保留）；仅 `failed` / `cancelled` 任务须新建独立任务。有成员且未结单时直接接续原任务。出现负责人冲突时，用 `status` 查看当前持有者；只有用户明确要求移交，才从接收方接管。宿主若让多段对话共用一个无会话标识的 MCP 进程，改在各自的前台终端调用 CLI，并用各自的宿主会话 ID 或单独设置的 `SWARX_LEAD_SOURCE` 标识来源。
- **选模型。** 名册中自动生成的 `self` 是派工时可复用的模型预设。使用这个预设启动的成员跟随前台本回合选中的模型。派工时，把宿主提供的完整模型 ID 传给 `swarm_spawn.foreground_model` 或 CLI 的 `--foreground-model`。宿主提供本地读取适配时，CLI 可直接用 `--foreground-model current`，MCP 调用者可在前台终端运行 `swarx current-model --lead-agent <前台标识>` 取值。指定其他模型时，从名册的 `catalogs`（CLI 也可用 `swarx models`）选取精确 ID，通过 `agent`、`model` 和可选 `thinking` 临时派工。查询模型只取目录或当前回合适配器返回的字段；不要输出整个环境、客户端配置、认证文件或原始转录。无法取得或核对模型 ID 时说明原因。具名预设沿用用户配置，成员只使用已授权的驱动。
- **审批边界。** 默认审批与合入授权由用户 `policy.yaml` 配置（可用 `swarx policy show` 查看）。在用户授权 `lead_delegated` 下，局部实现细节与常规权限由你自主通过 `swarm_reply` / `swarm_approve` 拍板并在汇报中透明同步；遇到不可委托红线或重大需求歧义再暂停询问用户。
- **交代分工。** 给每名成员一个任务内唯一的名字，在 `brief` 中写清它负责什么、交回什么、怎么验收。最终集成测试指定一名执行人，写明测试产物位置、结束后通知谁重送或签收。成员使用其角色的 worker MCP 工具交付。需要并行改同一工作区时划清文件归属，必要时隔离 worktree。代码修改需要独立复核时，可按约 2–4 名执行成员配 1 名验证员，验证员可使用已授权的其他模型或预设；用 `recipients` 指定需要行动的成员，也可填写 `verifiers`、`fixers` 或 `generals`。正文里的 `@name` 只是文本，省略收件人仅留板面记录。成员通过 Swarx 派出，避免成员自行创建子代理。
- **重新分工。** 给已有成员追加具体交付时，用 `swarm_assign`，填写一个本轮可行动的成员名或 ID（`member`），并选择实现（`assignment_type="implementation"`）或独立复核（`"review"`）。CLI 对应 `swarx assign --member MEMBER --assignment-type implementation --body '交付内容和验收条件'`。同一成员先完成已有指派再接新工单，同一工作目录内的实现工单依次送验，需并行时使用独立工作树。跟进现有工单或同步协调信息用 `swarm_post`，回复阻塞中的澄清用 `swarm_reply`。

## 收回结果

派工后继续推进自己负责的工作。需要等成员时，用 `swarm_wait` 或 `swarx --json wait`；`swarm_wait` 默认由服务端记住前台已处理进度，省略 `since_seq` 不会重放旧事件，直接发给 `@lead` 的消息与 `@monitor` 静默提醒也会唤醒等待。只读任务的结果可能已经发在收件箱或消息板；收到心跳时检查 `inbox` 或 `board`（按需可用 `swarm_board(seqs=...)` 拉取指定序号消息）。签收以工具实际返回的板帖为准。遇到转述、正文内嵌的工具回执或相互冲突的结论，用任务 ID 和帖号读回原帖，核对作者、提交版本、遗留项。进展帖唤醒等待后，继续收齐所需验收结论。代码改动需要独立送验时，让验证员检查实际送验版本。达成用户目标后，对已创建的任务调用 `swarm_complete` 或 `swarx --json complete`，向用户交付结果。

多名成员在同一 Git 工作区交付且需要一次整体验收时，按[共享目录整体验收](references/operations.md#共享目录整体验收)安排独立验证。遇到权限请求、需要合入分支、成员运行失败，或用户要调整预设时，见[协作操作](references/operations.md)。
