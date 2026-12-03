# Swarx 本机终端保留方案与验收条件

**用户可以随手开一个终端，离开，过一段时间再从桌面或命令行接着用。** 普通 Shell、Vim、开发服务器、构建命令和交互式 Agent 都适用。用户选一个工作目录就能开始，无需 Git 仓库、协作任务、Agent 配置或预先打开“保留”开关。

新版通过独立的 PTY（伪终端）宿主，**跨 `swarxd` 重启保住原进程**。关掉工作台或重启 daemon 后，未导出的 Shell 变量和 Vim 的未保存缓冲区随原程序保留。旧版曾由守护进程直接持有 PTY，首次升级的处理见下文。[当前关闭流程][shutdown] · [已有附着接口][attach] · [Herdr 重启实测](herdr-core-analysis.md#实测和复核)

## 用户怎样使用

| 用户动作 | 约定行为 |
| --- | --- |
| 从桌面或外部终端开始 | 工作台的“新建终端”与 `swarx term run` 创建同一种托管终端。省略命令时开交互 Shell，`-- 程序 参数` 按原始参数启动指定程序。`--detach` 在成功启动后返回可重新附着的 ID。已经在 Terminal 或 iTerm 里工作的用户可从当前目录调用这个入口。范围是通过 Swarx 启动的程序。 |
| 离开，再回来 | 关闭窗口、退出桌面应用、切换项目或在 CLI 按现有的 `Ctrl-]`，都只离开查看端。工作台侧栏和 `swarx term ls` 能找到该终端。按稳定 ID 再连接，活着的进程优先，期间有界缓冲内的输出可读。 |
| 随时改变“丢失后恢复” | 执行 `swarx term keep <ID>` 和 `--off`，桌面提供同一开关。它决定宿主丢失或电脑重启后是否自动恢复，默认关闭。两个方向都立即生效，切换时程序继续运行。侧栏置顶只影响排序。 |
| 主动结束 | Shell 的 `exit`、程序正常退出或用户明确选择“结束终端”会留下结束状态及可取得的退出码。即使此前打开了“丢失后恢复”，重新打开 Swarx 也不会复活这次已结束的程序。归档维持现有语义，删除继续沿用活跃作业保护。 |

CLI 用 `swarx term attach <ID>` 连接稳定终端，用 `swarx term end <ID>` 明确结束。已有的 `swarx attach --session <PTY实例ID>` 继续服务现有调用方。列表应显示目录、运行状态和可复制的 ID，同一目录开两个 Shell 仍能分别找到。已有的 daemon API 已支持按命令和参数启动 PTY，任务 ID 可省。桌面可复用项目里的“新建标签”，现有“新对话”表单另有创建空目标任务的用途。[现有 CLI 附着][cli-attach] · [创建 PTY 的请求][create] · [桌面两个入口][gui-entry] · [现有删除保护][delete] · [Herdr 运行中切换保留][herdr-keep]

## 不同中断后能接回什么

| 发生的事 | 再次打开时的结果 |
| --- | --- |
| 所有查看端都退出 | 接回同一进程。Shell 变量、当前目录、已送入终端但尚未回车的半行输入，以及 Vim 的未保存内容，都还在原程序里。 |
| `swarxd` 计划重启、升级，或意外崩溃，独立宿主仍存活 | 活终端继续执行。新 daemon 重新发现原实例，客户端重新附着。工作台重建当前屏幕、光标和尺寸。程序恰好在 daemon 离线时退出，重连应看到退出结果。 |
| 宿主确已丢失或电脑重启，“丢失后恢复”已开启 | 保留终端条目。Swarx 已运行并确认丢失时，或下次启动 Swarx 时，自动恢复已标记项。有已绑定且能通过现有核验的原生会话恢复入口时，就启动新的 CLI 进程。普通程序在上次确认的工作目录开新 Shell，未记录目录变更时用启动目录，并明确显示上次进程已结束。目录缺失或恢复核验失败时显示原因，保留用户选择其他目录或重试的机会。 |
| 同样的丢失，开关已关闭，或用户此前正常结束 | 条目显示结束或丢失。启动下一进程需要用户主动操作。 |

关窗和重启控制服务时，普通终端默认保活。进程已经消失时，原内存、未保存的编辑内容和未提交输入随之消失。冷恢复只使用已支持的原生会话绑定或新 Shell，任意启动命令都不会被自动重放。业务任务、后台成员和审批继续遵循各自已有的恢复规则。[Herdr 保留与恢复语义][herdr-restore] · [Swarx 原生会话绑定][binding] · [AGY 恢复前核验][agy]

## 独立终端宿主

从同一个 `swarx` 可执行文件启动**独立的本机 PTY 宿主**，复用现有 Go `internal/ptyhost`。宿主持续持有 PTY 主端、子进程、输出读循环、原始输出缓冲、终端尺寸和 Ghostty 屏幕。最后一个窗口断开、`swarxd` 离线时，宿主仍读取输出并更新屏幕。新 daemon 通过私有本地 socket 重新列举活实例，然后恢复对客户端的服务。程序在 daemon 离线时退出，宿主保留终态和退出码，直到 daemon 接收，才能在空闲时退出。这样桌面可继续使用 Mirror，CLI 可沿用当前附着协议。[现有读循环][pump] · [现有 raw 与 Mirror 首帧][attach] · [daemon 的创建与事件接线][wiring]

```mermaid
flowchart LR
    GUI["macOS 工作台"] <--> D["swarxd<br/>任务、审批、负责人"]
    CLI["swarx CLI"] <--> D
    D <--> DB[("SQLite<br/>标签、绑定、恢复偏好")]
    D <-->|"重新连接、列举、附着"| H["独立终端宿主<br/>PTY、输出缓冲、屏幕"]
    H <--> P["原 Shell、Vim 或其他 CLI"]
```

- **身份沿用现有两层 ID。** 标签 ID 是用户找回终端的地址，PTY 实例 ID 对应一次托管启动。重新附着活实例保留该实例 ID。冷恢复沿用标签、分配新的 PTY 实例 ID，已有任务按现有规则显式接管。仅打开某个终端或在原 Shell 内启动前台子命令，都不转移派工权。[标签与实例][ids] · [负责人校验和接管][owner]
- **屏幕与进程一起验收。** 当前 raw 模式回放有限的原始字节，可能丢掉早先切换全屏或设置光标的指令。交互式 CLI 和桌面重连时，应从活宿主取得可重画的首屏，再按顺序接实时输出。现有 raw 消费方式保留。当前公开创建路径在 Ghostty 加载失败时会结束刚启动的子进程。正式 CLI 包自带终端库，可以在没有桌面应用的环境使用。[缓冲上限][ring] · [GUI 的 Mirror 入口][mirror] · [实施计划][old-plan] · [加载失败路径][load-error] · [发布包检查][release]
- **升级要兼容正在运行的宿主。** 首版要求相邻发布版兼容。新 daemon 可以沿用旧宿主服务既有和新开的终端，宿主空闲后再换版。遇到通信故障时先显示“正在重连”及诊断信息，确认实例已经丢失后才按冷恢复策略处理。同一状态目录接回同一组终端，独立状态目录各自隔离。首次从现有无独立宿主的版本升级时，保留旧 daemon，等旧终端和在途协作任务结束后切换。SQLite 旧行仅存显示用命令串、目录等元数据，不能据此重建原进程。[当前升级说明][upgrade] · [旧 PTY 表][old-db]

采用 Go 宿主，是因为 Swarx 已有终端引擎、桌面协议和负责人身份规则，主要缺口在进程所有权。Herdr 的独立进程 API 是可实测的备选。若 Go 原型无法同时通过全屏交互和跨版本接回，而 Herdr 适配能在同一套用例下通过并保住负责人边界，再改选后者。本机终端保活先交付，跨机器不是这项验收的前置条件。[Herdr 终端流][herdr-stream] · [两条后端路线的对照](herdr-core-analysis.md#本机终端的实现顺序)

## 验收条件

所有场景都用独立状态目录和测试程序。记录终端标签 ID、PTY 实例 ID、宿主和 daemon 的 PID。测试程序每次启动向文件追加一行，在离开前、离线期间和接回后各输出不同标记。**跨 daemon 重启算通过，须同时看到 daemon PID 改变、原程序可继续交互、启动文件始终只有一行。** 旧画面和数据库记录都不能单独证明程序存活。

| 场景 | 操作与通过条件 |
| --- | --- |
| 1. 普通用户开多个终端 | 从非 Git 的临时目录，用桌面和 CLI 各开一个普通 Shell，再从 CLI 启动一个参数含空格的任意程序。没有协作任务或 Agent 配置也能从两个入口列出并接入正确的终端，三个程序各启动一次。 |
| 2. 关窗后接着输入 | 在 Shell 中设一个未导出的变量，输入半行不回车，退出所有查看端。从另一入口接回，补完后只按一次回车，得到原变量的值，命令只执行一次。再把程序放在后台持续输出，离开所有查看端期间仍有进展。 |
| 3. 计划重启和真实版本升级 | 分别做同版重启、从含独立宿主的版本 A 升级到兼容版本 B。用打包后的 CLI 和桌面接回。既有程序的 PID、PTY 实例 ID 和启动次数保持一致，离线期间产生的标记能找回，新开的终端也正常。macOS 桌面至少覆盖一次从 Finder 启动后退出应用再打开。 |
| 4. daemon 意外退出、程序自己结束 | 在隔离环境强制结束 daemon。一个测试程序继续运行并随后接收输入，另一个在离线期间以 `7` 退出。新 daemon 应分别显示原活实例和真实退出码。活实例的三段输出标记各出现一次并保持顺序。两个客户端同时重连同一标签也只得到一个活实例。 |
| 5. 全屏编辑器 | 进 Vim 后写入未保存的两行文字，触发足以超过现有 512 KiB raw 环缓冲的屏幕输出，让最初切换全屏的字节离开缓冲。将光标留在第一行中间，重启 daemon，从相同网格尺寸的新查看端重新接入。检查可见文字和光标，补一个字符后保存，文件内容与预期逐字一致。分别验桌面和交互式 CLI。 |
| 6. 冷恢复和取消保留 | 两个长跑命令都先开启“丢失后恢复”，再关闭其中一个。结束隔离宿主，再启动 Swarx，两项都不手动附着。开启者保有同一标签，自动获得新的 PTY 实例和 Shell。关闭者没有新进程。重复检查有可信原生绑定的终端能恢复其原生会话。两个长跑命令的启动计数始终为一。宣称支持整机重启前，再用可丢弃的虚拟机实际重启一次。 |
| 7. 主动结束与邻居终端 | 对已开启冷恢复的终端分别执行自然退出、显式结束。重启后两者都保持结束状态，同时运行的邻居终端仍可操作。检查归档、置顶和取消置顶都不会暗中打开或关闭冷恢复。 |
| 8. 协作身份 | A、B 两个终端都在运行，先将任务负责人从 A 转给 B，再重启 daemon。从 A 接回能继续编辑草稿，但用 A 派工会被拒，成员数不变。B 能派工。随后让当前负责人 B 的实例丢失并冷恢复，新进程须通过现有接管流程才能派工。[现有接管回归][owner-test] |

可用 [真实进程验收脚本](../scripts/verify-terminal-retention.py) 在独立目录运行默认保活、两种 daemon 重启、离线退出、冷恢复和结束回归。传入 `--candidate` 可在同一轮切换到另一份兼容二进制。脚本保存两代进程标识、启动计数和输出记录。全屏、桌面和整机重启另外使用实际编辑器、macOS 工作台和一次性虚拟机验收。

[shutdown]: ../internal/daemon/daemon.go#L447-L486
[attach]: ../internal/ptyhost/host.go#L1053-L1135
[cli-attach]: ../cmd/swarx/cmd_attach.go#L17-L68
[create]: ../internal/protocol/dto.go#L496-L508
[gui-entry]: ../cmd/swarx-gui/workbench.go#L2167-L2173
[ids]: ../internal/protocol/types.go#L158-L191
[delete]: ../internal/daemon/idle_shell_deletion_test.go#L15-L68
[binding]: ../internal/protocol/types.go#L199-L214
[agy]: ../internal/ptyhost/agy_recovery.go#L52-L76
[pump]: ../internal/ptyhost/host.go#L910-L937
[wiring]: ../internal/daemon/daemon.go#L280-L300
[owner]: ../internal/daemon/lead_owner.go#L28-L72
[ring]: ../internal/ptyhost/ringbuf.go#L5-L18
[mirror]: ../cmd/swarx-gui/ptyconn.go#L228-L245
[release]: ../scripts/verify-release.sh#L92-L111
[old-plan]: implementation-plan.md#L225-L229
[load-error]: ../internal/ptyhost/host.go#L296-L304
[upgrade]: ../README.md#L26-L34
[old-db]: ../internal/store/migrations.go#L117-L130
[owner-test]: ../internal/daemon/lead_owner_test.go#L13-L86
[herdr-keep]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/docs/commands.md#L245-L258
[herdr-restore]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/crates/herdr-core/src/SKILL.md#L288-L305
[herdr-stream]: https://github.com/herdrdev/herdr-core/blob/81a2cb67c8bd6d3bb6cf777ce5eeab457aee8543/schema/README.md#L64-L108
