# herdr-core 对 Swarx 的架构与产品启示

**Swarx 的前台终端应优先做到让用户随时留下任意托管程序，回来继续操作原进程。** Herdr 把终端交给独立的 holder，因此控制进程重启时，Shell、编辑器或 Agent 仍可继续。建议 Swarx 先把前台 PTY 的生命周期移出 `swarxd`，用普通 Shell 和全屏编辑器验收。后台任务仍由现有协作内核处理，它已能记录谁验证了哪个版本、后来的失败是否推翻旧结论，以及谁有权合入。[终端保留方案与验收条件](terminal-retention.md) · [Herdr 终端所有权][h-holder] · [Swarx 产品设计][s-design] · [Swarx 合入回归][s-verdict]

用户可以只把 Swarx 当终端使用。需要协作时，再由惯用的编码 CLI 派工，后台成员修复并独立复验，需要人裁决时从 CLI 或 macOS 工作台接手。分析基线为 2026 年 12 月 3 日的 Herdr 源码 `81a2cb6` 和本地 Swarx `a676713`。下文的 Herdr 实测使用单独发布的 macOS arm64 版 `0.1.23`。[Herdr 源码快照][h-tree] · [Herdr 发布版本][h-release] · [Swarx 的 CSV 验收场景][s-goal]

## 关闭窗口、重启服务和重启机器，各能留住什么

Herdr 把一个终端分给三个角色。**holder** 是程序的父进程，持有伪终端（PTY），负责读写、调整尺寸和回收进程。**Core** 可以更换，它解析终端输出、维护屏幕与程序状态，通过本地 API 接待客户端。**查看端** 可以是交互终端、Herdr 桌面应用或第三方工具。普通控制请求用 JSON-RPC，附着后通过独立的二进制通道传输终端字节。Core 用 Ghostty 维护终端状态，界面布局属于客户端。[holder][h-holder] · [运行时与屏幕恢复][h-adopt] · [API 和终端流][h-stream] · [Herdr 产品说明][h-site]

| 用户遇到的情况 | herdr-core | 当前 Swarx |
| --- | --- | --- |
| 关掉窗口，再从另一入口打开 | 重新 attach，先取当前画面，再接实时输出。 | 已能接回同一个托管进程。桌面接 Ghostty Mirror，CLI 接原始输出缓冲和实时字节。 |
| 控制服务正常重启 | holder 继续持有 PTY，新 Core 接管。计划交接时用屏幕快照和后续输出衔接。升级可让旧 holder 照看旧终端，新终端使用新 holder。 | `swarxd` 正常关闭时会结束它托管的 PTY。新 daemon 创建空的 PTY 管理器。有可用的会话绑定时，工作台可以用 `ResumeArgv` 启动新的 CLI 进程。 |
| 控制服务意外崩溃 | holder 若仍在，程序可继续。缺少可衔接的快照时，Core 依靠每个终端最多 1 MiB 的原始输出尾部重建画面，可标为 `inexact`。 | 当前没有重新认领旧 PTY 的协议。SQLite 保存的任务、负责人和会话绑定可供接续，原有终端画面及未提交输入没有同等保证。 |
| holder 丢失或机器重启 | 原进程结束。启用 `--keep` 的终端可按程序登记的 OSC 7577 指令启动新进程，否则回到 Shell。普通退出或显式结束有自己的终态。 | 从任务记录和受支持的客户端历史恢复。比如 AGY 会在恢复前核对历史，疑似被空库遮蔽时可拦下启动。 |

这解释了为什么已有“关窗重连”仍值得研究 Herdr。关掉查看窗口，Swarx 今天就能满足需求。若用户正编辑一段还没发送的指令，此时要升级守护进程，重开同一段聊天历史仍可能丢掉草稿。只有进程和 PTY 都保留下来，才有机会原样继续输入。即使 PID 保住，崩溃后重建的可见画面也可能不完整。[Herdr 正常与异常交接测试][h-restart-test] · [旧 holder 排空][h-drain] · [程序恢复选择][h-keep] · [Swarx 关闭流程][s-shutdown] · [Swarx 的两种附着方式][s-attach] · [AGY 历史核对][s-agy]

## 从派工到完工，两套系统分别能证明什么

**Herdr 用终端地址组织协作。** 在托管终端内启动 helper，默认会形成父子关系。父端用 `hc run` 派活，子端通过 `hc send` 回报，父端用 `hc wait` 等待并用 `hc read` 读取输出。子终端默认随父终端退出，可显式选择独立存活。模板把启动命令、角色说明和首条任务放在一起。Core 默认等程序首次上报状态后才输入首条消息，超时会报告首条消息未送出，留给人处理可能出现的信任提示。一个新的交互程序即使没有专用驱动，也可以先作为普通终端使用。[父子终端][h-family] · [模板投递实现][h-template] · [模板首条消息回归][h-template-test]

**Herdr 分别记录终端是否存活、程序自报状态和回合变化。** 程序可以用终端控制序列 OSC 7501 上报 `working`、`blocked`、`done` 等状态。普通程序没有上报时，状态留空。根记录和子项分开，根记录离开 `working` 才推进回合计数。直接发送走 PTY，返回结果描述 Core 观察到的进展。上游测试让程序延迟处理消息。`send --wait` 已经返回 `not_started`，程序稍晚仍处理了原来的消息，随后报 `done`。如果调度器据此自动重发，就有重复执行的可能。[状态模型][h-status] · [发送时序回归][h-send-test]

**Swarx 用任务、收件人和具体交付物组织协作。** 一个 Herdr 模板可以表达“用什么命令启动审阅者”，Swarx 的成员预设还要回答“当前项目和任务授权调用哪个驱动、模型和思考档位”。派工之后，消息板保存有序帖子和各成员的已读、已处理位置。正常结单会检查活跃或阻塞的成员、未交付分工与未解决的送验。配置独立验证员时，验收可以绑定送验楼层和版本。没有专属验证员且交给负责人的送验，可以由负责人显式接受。对于按需隔离的 Git 工作树，还要检查版本和合入授权。[成员预设][s-profiles] · [消息与成员游标][s-cursor] · [负责人检查][s-owner] · [结单条件][s-complete] · [工作树合入][s-merge]

以仓库里的 **CSV 导出修复** 为例，两者差别出现在第一版修复之后。Herdr 可以启动作者和审阅者，让他们互传复现步骤、测试日志和提交编号。把“审阅结论只对这个版本有效”写成产品承诺，则需要上层保存、检查这层关系。Swarx 的端到端用例已经让验证员从送验帖找到工作树，运行测试，因 CSV 转义错误打回，再唤醒原作者的同一会话，产生第二个提交。另一条回归覆盖更容易误判的情况。同一个 SHA 先通过、后打回，即使负责人已获合入授权，主仓 HEAD 也保持原值。Herdr 确实提供带版本的通用 JSON 文档存储，上层可以自行实现这些约束，Core 对文档内容没有业务解释。[验证员的取证与复测][s-csv] · [原作者会话与两个提交][s-csv-return] · [旧通过记录失效][s-verdict] · [Herdr 版本化文档][h-docs]

## 终端保留之后的三个改进

| 设计 | Swarx 今天的起点 | 可以独立验收的改进 |
| --- | --- | --- |
| **让状态带上依据** | 已有 Hook、PTY 输出、前台进程组和任务收件箱。未接 Hook 时，一次重绘产生的字节也可触发 `pty_output → working`。GUI 还会汇总真实审批与成员失败。 | 在状态详情区分“程序自报”“近期有终端输出”“任务有待审批”。让普通 TUI 重绘、已上报 `blocked` 的程序保持安静、后台成员等待审批，三种情况分别显示正确原因。已有 Hook 可先取得这个收益，OSC 7501 适合后续有接入意愿的程序。 |
| **让旁观窗口不干扰主窗口** | 桌面 Mirror 和 CLI raw 已能共享终端。当前附着端的输入、清屏和 resize 都会传给同一个 PTY。用户打开第二个窗口时，终端控制与任务负责人的权限转移是两件事。 | 借 Herdr 的 `observe` 做服务端只读附着。主窗口正在编辑时，小窗口能看，按键、清屏和改变窗口大小都不影响主窗口。用户仍可在需要操作时显式进入交互。任务派工权继续经已有接管流程迁移。 |
| **告诉客户端何时需要重取快照** | Swarx 的实时事件流支持 `Last-Event-ID` 和有限回放。连接断开后桌面已有全量刷新。连接仍在但订阅者处理过慢时，队列会丢掉最早的事件。 | 借 Herdr 的 `missed + snapshot` 明示缺口，让客户端重读状态和收件箱。验收重点是慢客户端最终仍显示那条待审批，以及审计记录可从数据库复查。实时事件适合唤醒界面，持久化任务记录负责回答“发生过什么”。 |

Herdr 的旁观端没有输入权和尺寸决定权，多个交互端可共同写入，最近活跃者决定终端网格。慢查看端积压超过 4 MiB 时，Core 发一次新的画面来替代积压。订阅序号随 Core 进程重置，过慢或重连的订阅者用快照重新同步。对 Swarx，看现场允许跳过中间画面，一次人工批准及其针对的操作则要能事后查回。[Herdr 附着与流控][h-stream] · [事件缺口][h-events] · [Swarx 状态采集][s-activity] · [附着写入通道][s-input] · [实时事件缓冲][s-events] · [桌面重连刷新][s-refresh]

两者都支持从 Skill 接入。Herdr 安装到 Agent 的 Skill 只引导它执行 `hc --skill`，实际操作手册随当前二进制提供。面向程序的 `hc schema` 也从 Rust 类型生成，并与上一发布版的 OpenRPC 描述比对。Swarx 的 `setup` 已能找到并链接技能文件。若用户同时使用工作台内置 CLI 和独立安装版本，从实际调用的二进制查到它支持哪些动作，会更容易诊断版本差异。[Herdr 手册入口测试][h-skill] · [API 兼容约定][h-schema] · [Swarx 技能来源选择][s-setup]

## 本机终端的实现顺序

**先把同一个终端保下来。** 首选复用 Swarx 现有的 Go PTY 宿主代码，把子进程、PTY 和屏幕交给生命周期独立的本机进程。关窗和重启 daemon 默认保活，普通终端也能被列出和接回。用已编辑到一半的 Vim 做第一个验收。重启 daemon，从另一入口接回，在原光标处继续输入后保存，文件应与预期逐字一致。Herdr 进程 API 可用同一组验收作备选。[具体方案与八个验收场景](terminal-retention.md#验收条件) · [Herdr 计划重启测试][h-restart-test] · [Swarx 附着入口][s-attach-test] · [打包约束][s-guidelines]

**进程已经结束时，再走历史恢复。** 工作台应能区分“接回原进程”“用原生历史启动新进程”“换负责人后从任务记录继续”。Swarx 已有这三条路径的一部分。已有负责人指向失效的托管 PTY 且绑定可恢复时，桌面提供“恢复并接管”。原负责人来自外部客户端时，入口走“接管并自动接续”。后者能继续派工，能否接回原客户端的聊天要看原生会话绑定和实际启动路径。[接管入口选择][s-action] · [恢复与启动][s-start] · [换负责人后的权限回归][s-owner-test]

**原型最容易踩错的是负责人身份。** 在 Herdr 中，一个启用 `--keep` 的终端地址可以先后承载两个不同的进程。Swarx 则用托管 PTY 的 ID 标识负责人来源。如果简单地让 `t1` 代表负责人，老 Agent 退出后，在同一地址出现的新 Shell 就可能误继承派工权。接入时要能区分“同一进程重新附着”和“同一地址启动新进程”，后者沿用已有的接管确认。在界面侧，Herdr 给查看端的是首屏和后续字节，当前 Swarx 桌面请求的是 Mirror 帧。地址和帧格式都需要适配。[Herdr 终端记录][h-record] · [Herdr 终端流][h-stream] · [Swarx 负责人边界][s-owner] · [前台注入的会话身份][s-env] · [桌面附着入口][s-gui-attach]

**若产品转向“一处操作多台机器上的任意 CLI”，Herdr 作为可选前台后端会更有吸引力。** 本地 Core 可经 SSH 运行 `hc connect`，把远端终端汇入同一列表，返回类似 `box/t3` 的地址。程序、文件及终端历史归执行机器，远端使用本机的模板。Herdr 采用 Apache-2.0 许可，提供 Linux、macOS 和 Windows 构建，当前接口标为预览版。采用它可省去实现终端中继和重连。Swarx 仍须解决远端改动如何绑定到送验版本、谁批准远端动作，以及 macOS 工作台如何打包、签名和升级第二个运行时。通过进程间 API 调用可保留 Go 的 CGO-free 构建。[发行与许可][h-site] · [协议版本][h-schema] · [机器与地址][h-machines] · [远端模板][h-template-remote] · [Swarx 安装约束][s-guidelines]

取舍还有一条权限边界。Herdr 的本地 API 面向受信的同一系统账户，连接者可按该账户权限运行命令、读写文件和控制终端。SSH 承担远端认证和传输保护。Swarx 本身也信任本机账户，同时在正规的后台成员调用链上约束成员身份、任务、操作范围和审批来源。若接入 Herdr，建议把它接在前台终端适配层，后台成员继续走现有受控工具。屏幕上的 `blocked` 可提醒人，放行仍要留下审批决定。直接向受限成员提供完整 Herdr 接口会改变现有授权含义。[Herdr 信任模型][h-trust] · [Swarx 成员工具边界][s-worker] · [审批归属][s-policy]

## 实测和复核

**Herdr 发布版，macOS arm64。** 实验使用校验过官方 SHA-256 的 `hc 0.1.23`、独立的 `HC_SESSION` 和临时 XDG 状态、配置、socket 目录。一个 Shell 输出自己的 PID 并上报 `working`。执行 `hc server restart` 后，让原脚本继续，打印 PID 并上报 `done`，最后让它以退出码 `7` 结束。观测值如下。[官方发布清单][h-manifest]

| 观察 | 本次结果 |
| --- | --- |
| 重启前后 | Core PID 从 `22822` 变为 `22840`。同一终端 `t1` 的程序 PID 两次都是 `22828`，读回有 `before 22828` 和 `after 22828` 两行。 |
| 程序上报完成时 | 同时观测到终端 `live`、程序状态 `done`、画面 `exact`。 |
| 程序实际退出后 | 原因为 `exited`，退出码为 `7`，程序状态为空。 |

复现输入为以下 `probe.sh`。在空的临时目录中，将 `XDG_STATE_HOME`、`XDG_CONFIG_HOME` 和 `XDG_RUNTIME_DIR` 分别指向私有子目录，设置 `HC_SESSION=sxlab` 并清除自定义的 `HC_SOCKET`。从该目录执行 `hc server start` 和 `hc run --bg --name probe --cwd "$PWD" /bin/sh "$PWD/probe.sh"`。用 `hc --json get probe` 看到 `working` 后执行 `hc server restart`、`touch continue`。再次查询并读取 `hc read probe --lines 50`，再执行 `touch finish`，查询退出码，最后用 `hc server stop` 结束实验会话。

```sh
printf 'before %s\n' "$$"
printf '\033]7501;state=working:app=probe\007'
while [ ! -f continue ]; do sleep 0.1; done
printf 'after %s\n' "$$"
printf '\033]7501;state=done:app=probe\007'
while [ ! -f finish ]; do sleep 0.1; done
exit 7
```

复核同 PID 与画面交接可在上述 Herdr 源码、配置好其 Rust、Zig 和 Ghostty 子模块后运行以下上游用例。异常崩溃、主机重启、跨机和 Windows 部分依据实现与上游测试阅读，本次实机实验只覆盖 macOS 单机计划重启。[构建要求][h-build] · [计划重启测试][h-restart-test]

```sh
cargo test --locked -p herdr-core --test m1 planned_restart_restores_the_exact_screen -- --exact
```

**Swarx 本地版本。** 以下五项用例均已运行通过，覆盖 CSV 修复、旧验证被推翻后拒绝合入、负责人迁移后旧入口被拒、Unix socket 附着和两层活动状态。CSV 用例用脚本化 ACP 成员驱动真实 MCP、Git 工作树和样本测试，因而可以验证协作机制。真实模型的修复质量、原生 GUI 手动体验以及相对性能未作测量。[CSV 测试夹具][s-fixture] · [合入回归][s-verdict] · [负责人接管][s-owner-test] · [终端附着][s-attach-test] · [活动状态][s-activity-test]

```sh
CGO_ENABLED=0 go test -count=1 -run '^(TestE2ECSVExportFullLifecycleAndSafeMerge|TestDaemonLatestVerificationControlsLeadMerge)$' ./tests/e2e ./internal/daemon
CGO_ENABLED=0 go test -count=1 -run '^(TestLeadHandoffFencesDispatchAndSurvivesRestart|TestUnixSocketHTTPUpgradeAttachEndToEnd|TestSessionActivityTwoLayerStateMachine)$' ./internal/daemon ./internal/ptyhost
```

## 会影响判断的文档差异

下列“当前行为”均按固定版本的实现判断。

| 文档中的表述 | 当前行为与依据 |
| --- | --- |
| Herdr 的 README 和部分 API 说明将 `--keep` 丢失程序后的行为概括为启动 Shell。 | 符合条件的 OSC 7577 恢复登记优先，Shell 是回退。两者都会启动新进程。[README][h-keep-doc] · [API 说明][h-keep-schema] · [实现][h-keep] |
| Herdr 的模板指南写首条状态默认等 30 秒。 | 本次源码默认 60 秒，可通过 `HC_READY_MS` 覆盖。[模板指南][h-template-doc] · [超时实现][h-template] |
| Swarx 设计写前台“不抓取终端输出”，并把后台成员概括为 ACP 驱动。 | 前台托管代码会读取字节供绘制、回放及活动估计。派工和验收走结构化接口。AGY、Codex 采用 ACP，已实现的 Pi 驱动采用原生 JSONL RPC，实际启用仍受授权约束。[设计][s-roles] · [读取输出][s-pump] · [驱动注册][s-drivers] · [Pi 驱动][s-pi] |
| Swarx 交互设计写输入会解除等待，无 Hook 的 TUI 只凭提交后持续且排除重绘的输出变绿。 | 当前 `WriteInput` 转发字节，状态更新来自后续事件。无 Hook 时读到输出即可标记活动，重绘也可触发。这两点影响状态灯的解释。[交互设计][s-lights-doc] · [输入实现][s-write] · [活动回退][s-activity] |
| Swarx 设计将“新阶段”描述为新对话，交互设计则要求完工后可原地重开，并覆盖外部发起的原生历史。 | 代码已有显式重开同一任务的路径。恢复聊天和重开协作是独立动作。历史检索也受来源限制，例如 AGY 历史面板扫描 `antigravity/brain`，托管 AGY CLI 恢复核对的是 `antigravity-cli`。[前台设计][s-roles] · [重开设计][s-reopen-doc] · [重开实现][s-reopen] · [历史范围][s-history-doc] · [历史扫描][s-history] · [AGY 恢复路径][s-agy] |

[h-tree]: https://github.com/herdrdev/herdr-core/tree/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543
[h-release]: https://github.com/herdrdev/herdr-core/tree/v0.1.23
[h-manifest]: https://releases.herdr.dev/core/0.1.23/manifest.json
[h-site]: https://herdr.dev/core/
[h-build]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/README.md#L176-L190
[h-holder]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/holder.rs#L1-L24
[h-adopt]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/runtime.rs#L514-L604
[h-drain]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/runtime.rs#L408-L450
[h-stream]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L40-L108
[h-restart-test]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/tests/m1.rs#L311-L351
[h-keep]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/kept.rs#L97-L127
[h-keep-doc]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/README.md#L58-L72
[h-keep-schema]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L150-L165
[h-family]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/README.md#L113-L136
[h-template]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/templates.rs#L127-L193
[h-template-test]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/tests/m7.rs#L375-L414
[h-template-doc]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/docs/templates.md#L62-L69
[h-template-remote]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/docs/templates.md#L83-L88
[h-status]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/status.rs#L12-L135
[h-send-test]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/tests/m5.rs#L179-L195
[h-docs]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L181-L195
[h-events]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L173-L179
[h-schema]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L1-L26
[h-skill]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/tests/skill.rs#L1-L13
[h-record]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/terminals.rs#L13-L37
[h-machines]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/docs/machines.md#L111-L129
[h-trust]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/docs/security.md#L1-L56
[s-design]: ../DESIGN.md#L3-L21
[s-roles]: ../DESIGN.md#L36-L43
[s-profiles]: ../DESIGN.md#L45-L52
[s-setup]: ../cmd/swarx/cmd_setup.go#L228-L259
[s-env]: ../internal/ptyhost/host.go#L208-L231
[s-gui-attach]: ../cmd/swarx-gui/ptyconn.go#L228-L245
[s-goal]: ../DESIGN.md#L89-L92
[s-guidelines]: ../AGENTS.md
[s-shutdown]: ../internal/daemon/daemon.go#L405-L449
[s-attach]: ../internal/ptyhost/host.go#L34-L43
[s-agy]: ../internal/ptyhost/agy_recovery.go#L52-L76
[s-cursor]: ../internal/store/board_permissions.go#L373-L448
[s-owner]: ../internal/daemon/lead_owner.go#L28-L73
[s-complete]: ../internal/swarm/completion.go#L281-L351
[s-merge]: ../internal/worktree/worktree.go#L578-L700
[s-csv]: ../tests/e2e/csv_export_e2e_test.go#L716-L764
[s-csv-return]: ../tests/e2e/csv_export_e2e_test.go#L949-L966
[s-fixture]: ../tests/e2e/csv_export_e2e_test.go#L85-L170
[s-verdict]: ../internal/daemon/verification_merge_test.go#L85-L160
[s-action]: ../cmd/swarx-gui/navigation.go#L205-L227
[s-start]: ../cmd/swarx-gui/task_terminal.go#L714-L789
[s-owner-test]: ../internal/daemon/lead_owner_test.go#L13-L86
[s-attach-test]: ../internal/ptyhost/ptyhost_test.go#L469-L617
[s-activity-test]: ../internal/ptyhost/ptyhost_test.go#L694-L778
[s-worker]: ../internal/mcp/server.go#L96-L119
[s-policy]: ../internal/policy/policy.go#L338-L378
[s-activity]: ../internal/ptyhost/host.go#L659-L710
[s-input]: ../internal/ptyhost/stream.go#L112-L145
[s-events]: ../internal/swarm/events.go#L68-L118
[s-refresh]: ../cmd/swarx-gui/workbench.go#L803-L845
[s-pump]: ../internal/ptyhost/host.go#L892-L915
[s-drivers]: ../internal/acp/pool.go#L30-L38
[s-pi]: ../internal/acp/pi_driver.go#L90-L104
[s-lights-doc]: interaction-evolution.md#L185-L203
[s-write]: ../internal/ptyhost/host.go#L757-L779
[s-reopen-doc]: interaction-evolution.md#L39-L72
[s-reopen]: ../internal/swarm/coordinator.go#L1113-L1140
[s-history-doc]: interaction-evolution.md#L93-L101
[s-history]: ../cmd/swarx-gui/native_history.go#L72-L96
