# Antigravity 内置 Swarm 插件实现原理

本文根据本机已安装的版本（`agy` 及其内置资源、配置与运行记录）整理 **内置 `swarm` 插件的实现原理**：
它由什么组成、如何被发现和启动、一个 swarm 从 `/swarm` 到成员对话再到看板页面的完整链路、
磁盘上的数据格式，以及宿主（Language Server / CLI 内核）给它注入的契约。

文中区分两种说法：**直接可见的**（本机文件、日志、内置资源里读到的）与标注 **“推断”** 的
（由提示词、报错文案与行为一致性推出来的）。两种情况都没有的地方直接写“未知”。

数据按产品分根：桌面/Hub 用 `~/.gemini/antigravity`，`agy` CLI 用
`~/.gemini/antigravity-cli`，同一套内核、不同的数据目录。

---

## 0. 结论摘要

1. **"Swarm 插件"不是一个 JS 扩展，而是三层拼起来的一个内置特性**：
   - Go 内核里的原生 swarm 实现（`google3/third_party/jetski/cortex/core/native_swarm/*`，见 §2、§7）；
   - 4 个内置技能（`native_swarm` = `/swarm` 命令本身，`swarm_pane`、`swarm_narrator`、`swarm_monitor`）；
   - 一个内置插件目录 `builtin/plugins/swarm`，里面**只有** `plugin.json` 和一个 Node **sidecar**
     （`sidecars/swarm_board`），负责 Swarm 面板的 Web UI。
2. **协调者（你正在对话的 agent）通过 4 个工具驱动 swarm**：`swarm`、`post_message`、
   `read_board`、`swarm_wait`。成员不是子代理（subagent），**每个成员是一个独立会话**
   （`brain/<conversation-id>`），靠一块磁盘上的消息板（`board.jsonl`）互相通信。
3. **swarm 的状态全在磁盘上**：`<appData>/brain/<协调者会话 id>/.system_generated/swarm/`
   下的 `swarm.json`（本地库锚点 `{version,backend:"local",swarm_id,created_at}`，多机时换 backend 并带 `db`）、
   `board.jsonl`（只追加日志）、`members.json`（名册缓存）、`plan.json` / `view.json` /
   `view.html`（看板 Overview）。`appData` 按产品分根：桌面/Hub = `~/.gemini/antigravity`，
   CLI = `~/.gemini/antigravity-cli`。
4. **面板 UI 是宿主托管的 Node 侧车**：`node --import <sdk>/register_loader.js main.mjs`，
   只监听 `127.0.0.1`，用一次性 token + 平台网关鉴权，通过 `sidecar://swarm/swarm_board/?...`
   深链打开；侧车**只读**，不写任何文件、不给 agent 发消息。
5. 本机有 **4 个真实跑过的 swarm**（`~/.gemini/antigravity/brain/*/.system_generated/swarm/`，
   最多 48 条板帖、8 个成员），侧车日志里有 33 次启动记录。数据格式、成员字段、唤醒状态
   都能对着真实文件核对（§13）；只有工具 schema 全字段与沙箱策略仍是未知（§14）。

---

## 1. 版本与环境

| 项 | 值 | 来源 |
|---|---|---|
| 可执行文件 | `/opt/homebrew/bin/agy`（另有 `~/.gemini/bin/agy`） | `ls -la` |
| 大小 / 类型 | 229,152,672 B，Mach-O 64-bit arm64 | `file`, `ls` |
| 构建 | `go1.28-20261102-RC01 cl/1012564305 +298f53e483`，`X:fieldtrack,boringcrypto,nogolistexportnewformat` | `go version -m` |
| MD5 | `ab61a7e194234b252ab6996bad898449` | `md5` |
| CLI 数据目录 | `~/.gemini/antigravity-cli`（`server.go: product=antigravity appDataDir=…`） | `log/cli-*.log` |
| 桌面/Hub 数据目录 | `~/.gemini/antigravity`（真实 swarm 都在这里） | `brain/*/.system_generated/swarm/` |
| 内置资产落盘 | `~/.gemini/antigravity-cli/builtin/{plugins,skills}` + `.manifest` / `.checksum` | 安装目录 |
| 节点运行时 | `node v26.13.0`（宿主还会找 `agy-node` / `node_basic`，见 §8） | `node -v`，启动报错文案 |
| 用户级插件 | 仅 `gdrive`（`agy plugin list`），**内置插件不在该列表里** | 命令输出 |

> 注意：`agy plugin list` 只列 install/marketplace 插件；`swarm` 属 builtin，只在
> `GetAllPlugins` RPC 与 Customizations 页面里出现。

---

## 2. 架构分层

```
用户 / IDE / TUI
   │  /swarm <task>   |   /swarm board (alt+s)   |   sidecar://swarm/swarm_board/
   ▼
┌─────────────────────────── agy（Go，单个可执行文件）──────────────────────────┐
│ ① CLI/TUI 层        cli/swarm/{swarm,live,tui,bee}   看板 TUI、"蜜蜂"动画     │
│ ② 原生 swarm 内核   cortex/core/native_swarm/                                 │
│      · nativeswarm  4 个工具 + 提示词注入（workerSection）                     │
│      · board        名册/消息/@提及/通道/状态机（纯逻辑）                      │
│      · board/filestore 本地实现：board.jsonl 追加日志 + members.json 缓存      │
│      · registry     本地 / Spanner 后端选择（多机 swarm）                      │
│      · wake         休眠-唤醒引擎（swarm_wait 的底座）                         │
│ ③ 侧车宿主          cortex/sidecars：进程管理、网关、鉴权、沙箱、日志、重启策略 │
│ ④ 插件/技能系统      customizations + plugin.json + flags（Mendel）            │
└───────────────┬───────────────────────────────────────┬──────────────────────┘
                │ 数据（文件，单机）                      │ 进程（Node）
                ▼                                       ▼
   brain/<conv>/.system_generated/swarm/          sidecars/swarm_board
     board.jsonl / members.json / plan.json         main.mjs + app.js + hive.js
     view.json / view.html / swarm.json             只读 HTTP + Web UI
                │                                       │
                └────────── 只读读取（无写、无消息）─────┘
```

关键点：**swarm 的"智能"不在侧车里**。侧车只读文件、渲染；协作与调度全在 ② 里，
数据全在 ① 的磁盘路径里。侧车挂了不影响 swarm 运行，只影响面板显示。

---

## 3. 静态组成清单

### 3.1 内置插件目录

`~/.gemini/antigravity-cli/builtin/plugins/swarm/`

```
plugin.json
README.md                     # 只有一行 "# Swarm Plugin"
assets/logo.svg
sidecars/swarm_board/         # 唯一的 sidecar
    sidecar.json              # 侧车契约（宿主解析）
    main.mjs                  # 后端：SidecarApp + /api/*
    board_cache.mjs           # 增量读取 board.jsonl / transcript.jsonl
    channels.mjs              # 通道、@提及、可见性
    app.js                    # 前端逻辑（3253 行）
    index.html / styles.css
    hive.js / hive.css        # 名册"蜂巢"视图
    gif.js                    # Graph 回放导出 GIF
    narrator_bootstrap.js     # 沙箱 iframe 里的 view.html 运行时 API
    package.json              # {"name":"swarm_board","type":"module"}
```

`plugin.json` 全文：

```json
{
  "name": "swarm",
  "displayName": "Swarm",
  "description": "Unlock the power of agent swarms.",
  "logo": "assets/logo.svg"
}
```

注意它**没有** `skills/`、`rules/`、`mcp_config.json`、`hooks.json`——swarm 的能力来自内核与
全局内置技能，不来自插件目录。

### 3.2 内置技能（Frontmatter 决定入口）

| 技能 | 文件 | Frontmatter 关键位 | 作用 |
|---|---|---|---|
| `swarm`（目录名 `native_swarm`） | `builtin/skills/native_swarm/SKILL.md` | `name: swarm`、`disable-model-invocation: true` | **只由用户输入 `/swarm` 触发**，是协调者的作业手册（375 行） |
| `swarm_pane` | `builtin/skills/swarm_pane/SKILL.md` | `disable-slash-command: true` | 协调者写 `plan.json` + 让成员在帖子里标 `Screenshot:` |
| `swarm_narrator` | `builtin/skills/swarm_narrator/SKILL.md` | `disable-slash-command: true` | narrator 成员维护 `view.json` / `view.html` |
| `swarm_monitor` | `builtin/skills/swarm_monitor/SKILL.md` | `disable-slash-command: true` | monitor 成员定时检查"全员静默但活没干完" |

`native_swarm` 的技能名就是 `swarm`，所以 **`/swarm <任务>` 既是一个 slash command，也是
"加载协调者手册"**（`disable-model-invocation` 禁止模型自己主动吃这个技能）。

### 3.3 内置资产如何落盘

安装目录与内置资源的组织方式一致：`assets/shared/plugins/swarm/plugin.json`、
`assets/shared/plugins/swarm/sidecars/swarm_board/{sidecar.json,main.mjs,channels.mjs,package.json}`、
`assets/shared/skills/native_swarm/`、`assets/external/skills/agy-customizations/docs/mcp_servers.md`
都能在 `~/.gemini/<product>/builtin/` 下找到对应文件，并配有 `.manifest`（文件清单）与
`.checksum`（校验和）；安装/升级时会清理过期文件（报错文案 `failed to remove stale builtin asset`）。
**推断**：这些资源打包在可执行文件里，启动或升级时同步到 `~/.gemini/<product>/builtin/`，
宿主把这里当作用户可读的落盘副本，加载也以这些路径为准。

---

## 4. 加载链路：发现 → 启用 → 侧车启动

1. **发现**：`builtin/plugins/` + `~/.gemini/config/plugins/` + 工作区 `.agents/plugins/`
   （`agy-customizations/docs/plugins.md`：manifest 是 `plugin.json`，也可用
   `.antigravity-plugin/plugin.json`、`.gemini-plugin/plugin.json` 或 `plugins.json` 显式注册）。
2. **启用状态**：`~/.gemini/config/config.json` 的 `plugins` 映射优先于 `plugin.json` 的
   `disabled` 字段；目录名（不是 manifest 的 `name`）是唯一标识。禁用插件会连带停掉它的侧车
   （对应实现里有 `plugin.json.disabled` 与侧车包的 `applyPluginDisabledState`）。
3. **总开关**：Mendel flag **`enable-native-swarm`**。sidecar README 原文：
   "The plugin is enabled by default wherever native swarm is (`enable-native-swarm`); without it,
   the Language Server neither runs this sidecar nor lists the plugin."
4. **侧车开关**：`enable-sidecars`、`enable-ui-sidecars`、`enable-sidecar-sdk`
   控制 sidecar 体系 / UI 侧车 / SDK 注入；插件只在 `has_web_ui` + `AUX_PANE` 视图存在时才显示面板。
5. **RPC 面**（`exa.language_server_pb.LanguageServerService`，本机会话内可用）：
   `GetAllPlugins`、`GetPlugin`、`SubscribeToPlugins`、`GetSidecars`、`SubscribeToSidecars`、
   `ManageSidecar`（建/改/删/重启/启停）、`ResolveSidecarConfig`、`GetSidecarEvents`、
   `RecordSidecarEvent`、`ListSidecarLogFiles`、`GetSidecarLogs`、`GetAllSkills`、
   `ScanSkillsConfigFile`、`InstallCustomization`、`DeleteSkill` / `DeletePlugin`（后者对
   `run_command` 子进程受限，见 `plugin` 技能）。
6. **侧车启动**（实现由 `SidecarManager.Start / CreateSidecar / WaitForReady / Reload /
   RestartSidecar` 这几步组成）：读 `sidecar.json` → 展开模板（`${flag:…}` /
   `${PLUGIN_ROOT}` / `${PLUGIN_DATA}` / 环境变量）→ 组装命令 → 启动本地进程 →
   监听回环端口 → 等就绪 → 推事件流。`restart_policy: "always"` 时按退避间隔重启；
   端口是动态分配的，再经平台网关暴露。

---

## 5. 一次 `/swarm` 的完整时序

下面的每一步，都能在内置提示词、工具定义或技能文档里找到对应描述。

### 5.1 创建

1. 用户输入 `/swarm 重构把 parser 的三处失败用例修好`。
2. 技能 `native_swarm` 进上下文 → 模型获得"你是协调者，你的手只有四件工具"的角色约束，
   并被告知：**不要自己干活**、先按文件/目标/问题切分、每人一块、2–4 个执行配 1 个验证。
3. 模型调 `swarm{action:"title", title:"…"}` 命名。
4. 模型调 `swarm{action:"add", name:"parser", brief:"…"}`：
   - 内核 `registry.Create` 在**协调者会话**的 swarm 目录里建库（本地 = `filestore`）；
   - `board.NewCoordinatorRow` + `board.NewMemberRow` 写名册；
   - `ValidateAddLocal` / `ValidateName` / `ValidateCoordinator` 校验名字（`all`、`coordinator`
     保留；名字小写、唯一、被杀后不可复用）；
   - 成员会话被创建（`brain/<新 conversation-id>`），系统提示注入 `workerSection`
     （`nativeswarm.(*workerSection).Content/ShouldInclude`），首条用户消息就是 brief；
   - brief 同时以 `@parser <brief>` **发到板上**（"brief is public"），成员的读游标被推到
     板头之后（"A new worker starts at the current board head"）；
   - 若 `workspace:"share"|"branch"`，宿主为该成员准备独立工作副本。
5. **同回合**再加 `narrator`（若技能列表里有 `swarm_narrator`）和 `monitor`（若有
   `swarm_monitor`），然后**结束回合**。
6. 回合结束后 `post_message` / `read_board` / `swarm_wait` 才会出现 —— 提示词原文：
   "post_message, read_board and swarm_wait are not available until your next turn;
   end your turn, and a post that names @parser wakes you."

### 5.2 看板链接（`open_board`）

工具结果的 JSON 有 `open_board` 字段（`json:"open_board,omitempty"`）。两种渲染：

- CLI / TUI：`` `/swarm board`（默认快捷键 alt+s） ``
- IDE / 有侧车的宿主：`[Open the Swarm UI](sidecar://swarm/swarm_board/?auto_open=false)`

协调者被要求"把 `open_board` 原样单独一行写给用户，绝不自己编链接"。

### 5.3 运行循环

- 成员被 `@name` 叫醒 → 跑一个回合 → 回帖 → 再次休眠（`wake` 引擎的 `Park`）。
- 协调者 `swarm_wait{since:N}` 睡眠，内核 `wake.Nudge` / `MarkSeen` / `MarkRead` 记账；
  `board.StateOf` 把每个成员判成 `waiting` / `working` / `stopped` / `killed`。
- 配额耗尽时内核直接返回类似
  `model %s is out of quota until %s; pick another from swarm{action:"models"}` 的文本，
  协调者用 `swarm{action:"model"}` 换模型（成员保留会话继续）。

### 5.4 结束

`kill` 永久；`swarm{action:"status"}` 收尾；协调者回帖 `[done] …` 让 monitor 安静。

---

## 6. 模型可见的工具面

四个工具全部由 `nativeswarm` 实现（`manageSwarmTool` / `postMessageTool` / `readBoardTool` /
`swarmWaitTool`，各含 `Name/Description/ParameterSchema/Execute`）。
它们还各自带有“板头读取 / 等待检查 / 休眠守卫”等内部步骤，对应
`contrib:swarm_board_head`、`contrib:swarm_wait_check`、`contrib:swarm_park_guard`，
以及按工具统计的 `contrib:swarm_manage`、`contrib:swarm_post_message`、
`contrib:swarm_read_board`、`contrib:swarm_wait`、`contrib:native_swarm`、`contrib:swarm_worker`。

| 工具 | 主要参数 | 行为 |
|---|---|---|
| `swarm` | `action`: `status` \| `models` \| `add` \| `model` \| `kill` \| `title` \| `channel`；`add` 可带 `brief`、`model`、`fork`（`<member>`/`coordinator`）、`workspace`（`inherit`/`share`/`branch`）、`tasks`、`n`、`channels` | 唯一能改建名册的入口；返回 `open_board`、`note`、每成员状态 |
| `post_message` | `text`、`channel` | 向板子发帖；`@name`/`@all`/`@#channel` 决定唤醒谁 |
| `read_board` | `since`、`seqs`、`channel`（`*` = 全部） | 顺序读取；`since:0` 读全史；按 `#seq` 引用旧帖 |
| `swarm_wait` | `since`、`mentions_only`（默认 true） | 睡到有人发帖；返回值含 `DONE`（被唤醒/停止） |

权限模型（实际会返回的拒绝信息）：

- 只有协调者能起 swarm：`no swarm yet; only the coordinator can start one`；
- 一个会话只能属于一个 swarm：`this conversation already has swarm %s; start a new conversation to join %s`；
- 成员的 `kill`/`model` 权限受限：只能杀/换自己添加的 helper，以及自己。

注入给成员的规则（`workerSection`）在 brief 里被称作 "your `<swarm_worker>` posting rules"：
成员被要求"只 @ 下一个该行动的人；交付/阻塞才 @coordinator"，因为**每次 @ 都会花掉对方一个回合**。

---

## 7. 磁盘数据模型（swarm 的"真相"）

### 7.1 路径

```
<appData>/brain/<coordinator-conversation-id>/.system_generated/swarm/
├── swarm.json       # 本地库锚点（每盘实际都有）：{"version":1,"backend":"local",
│                    #   "swarm_id":"<coordinator conv>","created_at":"…Z"}；多机时 backend 换掉并带 "db"
├── board.jsonl      # 只追加：{"seq","agent","text","time"} + 可选 "kind"、"request_id"、"channel"、"control"
├── members.json     # 名册缓存（日志才是真相，"members.json is only a cache of the log"）
├── plan.json        # 协调者的目标/任务/分组（swarm_pane 技能写；较老的 swarm 没有这个文件）
├── view.json        # narrator 的 Overview 数据（64 KB 上限）
├── view.html        # narrator 的自定义模板（64 KB 上限）
└── (members' own) brain/<member-conv>/.system_generated/logs/transcript.jsonl

<appData>/brain/<member-conversation-id>/swarm_view/   # narrator 的备用目录
```

`appData` 按产品名分根：`agy` CLI = `~/.gemini/antigravity-cli`，
桌面/Hub = `~/.gemini/antigravity`。**读数据前先确认是哪个客户端跑的。**

`members.json` 实际字段（本机文件里读到的，比 README 列表多）：
`title`（swarm 标题）、`members.<name>.{conversation_id, role, model, desired_model,
applied_model, desired_state, phase, workspace_mode, wake_mode, wait_since, last_read_seq,
last_nudged_seq, last_park_blocked_seq, killed}`。
其中 `desired_*` 是期望值、`applied_*` / `phase` 是内核协调后的实际值
（本机可见 `RUNNING` / `KILLED`），`workspace_mode` 是 `inherit` / `share` / `branch`。
`wake_mode` 实际出现 `mentions`、`anything`、`working` 三种值。

`board.jsonl` 的 `control` 行承载通道控制（创建/订阅/归档），由 `board.ApplyControl`
回放；板子的"重写纪元"（rewrite epoch）与名册形状一起构成侧车的 `rosterKey`。

### 7.2 状态机与提及

- `board.StateOf`：`killed` → `killed`；无运行中回合 → `waiting`；否则 `working`。
  "运行中"由最新 transcript 判定：以"无工具调用的回复"结束，或"含 `swarm_wait` 且其结果为
  `DONE` 的工具批"结束 → 视为停止（同批里发到后台的工具记 `RUNNING`，不算停）。
- 提及解析（`board/mentions.go` 同款，sidecar 里是 `channels.mjs`）：`@name` / `@all`
  必须在词首、大小写不敏感、后面不能再接名字字符。
- 未读数 = 板头 − `last_read_seq`；`@all` 会唤醒所有成员，所以"状态汇报不要用 @all"。

### 7.3 唤醒引擎（`wake.Engine`）

实现由一组操作组成：`Park`、`ParkOnStop`、`Nudge`、`MarkSeen`、`MarkRead`、`CheckStop`、
`HasConcerning`、`Flush`、`Close`。
**推断**：成员结束回合即“停靠”（park）；发帖触发 `Nudge`；`swarm_wait` 把当前回合挂起并
在唤醒时用 `swarm_wait` 的 `DONE` 结算；`CheckStop` 处理“成员被杀/用户停止”。

### 7.4 存储后端

- 本地：`board/filestore`（`Store.AddMembers/Post/Since/Subscribe/`… + `lockedStore` +
  `controlCache`），日志就是 `board.jsonl`。
- 多机：`registry` 的 `SpannerBackend`（`native-swarm-spanner-board` flag），
  本地 `swarm.json` 只留锚点；sidecar 侧走 `remote_board.json` +
  `<cli> swarm --json --watch [--db <db>] <swarm_id>` 的只读 watcher。

### 7.5 通道（channels）

`main` 永远存在、所有人可见；成员额外订阅各自的通道。`board` 里的
`ValidateChannelName/ValidateChannelOp/PrepareChannelOp/SubscribeOp/RebuildChannels`
负责创建、订阅、归档、以及"某个成员在某个 seq 时刻能看到什么"（`SeesIn`、`ChannelsAt`、
`ActiveIn`）。`@#parser` 叫醒整个通道；`@#main` 被拒绝（等价 `@all`）。通道用多了等于没用：
`main` 一吵，所有成员都被叫醒。

---

## 8. 侧车（sidecar）宿主契约

### 8.1 `sidecar.json`（swarm 的实际内容）

```json
{
  "command": "node",
  "args": ["main.mjs"],
  "env": {
    "SWARM_OVERVIEW": "${flag:enable-swarm-overview}",
    "SWARM_GRAPH_TAB": "${flag:enable-swarm-graph-tab}",
    "SWARM_RAW_TAB": "${flag:enable-swarm-raw-tab}"
  },
  "restart_policy": "always",
  "display_name": "Swarm",
  "description": "Live view of the native swarm board, roster and @mention graph for the current conversation's swarm.",
  "has_web_ui": true,
  "agent_permissions": { "allows_user_interactions": false },
  "ui_config": {
    "display_name": "Swarm",
    "views": [{ "path": "/", "entrypoint": "SIDECAR_UI_ENTRYPOINT_AUX_PANE", "title": "Swarm" }]
  }
}
```

字段面（综合 `automation` 技能与实际契约）：

| 字段 | 说明 |
|---|---|
| `command` / `args` / `env` / `cwd` | 命令**不经 shell**执行；只有 `args`、`env`、`cwd` 里会展开 `${PLUGIN_ROOT}`、`${PLUGIN_DATA}`；`${flag:<name>}` 注入 Mendel flag 值；`command` 里的占位符不展开 |
| `builtin` | `"schedule"` 时 `args[0]` 必须是带 `CRON_TZ=` 的 cron 表达式（定时自动化走这条） |
| `restart_policy` | `always` / `on-failure` / `never`（小写字面量） |
| `has_web_ui` + `ui_config.views[]` | 只有 `entrypoint: SIDECAR_UI_ENTRYPOINT_AUX_PANE` 才在辅助面板出现；另有 `SIDEBAR` / `FULL_PANE` |
| `agent_permissions` | `access_grants`（`command(...)`/`read_file(...)`/`mcp(server/tool)`/…）、`workspace_uris`、`allows_user_interactions` |
| 安全 | 默认沙箱；`sidecar.json` 可以关掉，此时宿主明确告警：`Sidecar %q runs unsandboxed: its sidecar.json disables the sandbox`；插件目录参数是保留的（`sidecar argument %q is reserved for the plugin's directory`） |

### 8.2 进程与环境

- 命令形态（SDK 与实际运行方式一致）：
  `node --import <sidecar SDK>/node/register_loader.js main.mjs`。
- 本机日志实证（`~/.gemini/antigravity/sidecar_data/swarm/swarm_board/logs/sidecar.log`）：
  33 次 `=== sidecar "swarm/swarm_board" started at … ===`，每次后面跟
  `[swarm_board] app data dirs: /Users/pluto/.gemini/antigravity` 与
  `[sidecar] listening on 127.0.0.1:<动态端口>`（61823、49916、58813 … 每次不同）；
  23 次带 `=== sidecar "swarm/swarm_board" runs unsandboxed ===`：本机这个内置侧车实际没有进沙箱。
  这与 §8.1 的“默认沙箱”不矛盾，但说明存在放行路径（白名单或启动参数，原因未知，见 §14）。
  本机实际 SDK：`~/.gemini/config/node_modules/sidecar_sdk/{register_loader.js,esm_resolver.js,index.mjs,preload.js}`。
- Node 探测顺序（**推断**，依据启动报错文案 `tsserver: no Node.js runtime found (agy-node, node_basic, or node)`
  里的名称顺序）：`agy-node` → `node_basic` → `node`；本机 `node v26.13.0` 可直接用。
- 注入环境变量：`ANTIGRAVITY_LS_ADDRESS`、`ANTIGRAVITY_CSRF_TOKEN`、
  `ANTIGRAVITY_SIDECAR_WEB_PORT`、`ANTIGRAVITY_SIDECAR_UI_TOKEN`、
  `ANTIGRAVITY_EXECUTABLE_DATA_DIR`、`ANTIGRAVITY_CONVERSATION_ID`、`ANTIGRAVITY_PROJECT_ID`、
  `ANTIGRAVITY_AGENTAPI_EXE`、`PLUGIN_ROOT`、`PLUGIN_DATA`、`AGY_PLUGIN_SHIM_DIR`、
  `ANTIGRAVITY_NODE_PATH`。
- 工作/数据目录：进程被放在
  `<appData>/sidecar_data/<plugin>/<sidecar>/data`（sidecar 自己再向上找到 `appData`）；
  日志：`<appData>/sidecar_data/<plugin>/<sidecar>/logs/sidecar.log`
  —— 对 swarm 即 `~/.gemini/antigravity-cli/sidecar_data/swarm/swarm_board/logs/sidecar.log`。
  宿主每次启动还会写一行 `=== sidecar "swarm/swarm_board" started at <time> ===`。
- 网关与鉴权（相关实现组件：`gatewayCookieName`、`authenticateGateway`、`generateToken`、
  `extractGatewayToken`、`servesAutobahn`、`firstBindableHost`、`listenGateway`）：
  侧车只绑 `127.0.0.1`，外部访问经宿主网关逐请求鉴权并转发。

### 8.3 Node SDK（`sidecar_sdk`）

`index.mjs` 的后端行为如下：

- 构造 `new SidecarApp()` 时**强制要求** `ANTIGRAVITY_LS_ADDRESS`、`ANTIGRAVITY_CSRF_TOKEN`、
  `ANTIGRAVITY_SIDECAR_WEB_PORT`，否则抛
  `Is this running in a sidecar environment?`。
- `app.config` → `{projectId, conversationId}`（来自 env）。
- `app.page(path, handler)`、`app.api(path, handler, 'GET'|'POST')`、`app.run()`、`app.close()`。
- 内置系统路由：`/preload.js`（前端桥）、`/_sidecar/send-message`、
  `/_sidecar/new-conversation`、`/_sidecar/get-conversation-metadata`，都通过
  `ANTIGRAVITY_AGENTAPI_EXE agentapi …` 子进程调用（因此侧车能"开新会话/发消息"，
  但 swarm 面板自己声明 `allows_user_interactions: false` 并且不这么做）。
- 鉴权：非 GET 请求必须带 `x-sidecar-token` 头或 `?token=`，值为
  `ANTIGRAVITY_SIDECAR_UI_TOKEN`；GET 页面不做 token 校验（页面只能本机访问）。
- 前端桥 `preload.js`：注入 `window.sidecar`，处理宿主发来的 `theme-change`
  （把 CSS 变量写到 `:root`，这就是侧车 README 说 `preload.js` 同步主题 token 的原因）、
  `workspace-change`，并把修饰键快捷键转发给宿主窗口。

### 8.4 面板深链

命名规则（`ui-plugin-navigation` 技能）：
`[Label](sidecar://<sidecar-id>/<view-path>)`；**plugin 侧车的 id 是
`<plugin>/<sidecar-folder>`**，所以这里是 `sidecar://swarm/swarm_board/`。
swarm 工具返回的就是 `sidecar://swarm/swarm_board/?auto_open=false`。
`agy` 侧还有 `sidecar://dashboard`（Automations 面板）。

---

## 9. `swarm_board` 侧车内部实现

### 9.1 数据来源（全部只读）

| 来源 | 用途 |
|---|---|
| `swarm/board.jsonl` | 帖子、`control` 行、@提及边 |
| `swarm/members.json` | 名册（role / model / wake_mode / 游标 / killed） |
| `swarm/plan.json` | 内置 Overview（`SWARM_OVERVIEW=true` 时）；与 narrator 的 `view.json` 两条路径并存 |
| `swarm/view.json` / `view.html` | narrator Overview（64 KB 上限；解析失败保留上一次成功的 JSON） |
| `brain/<memberConv>/.system_generated/logs/transcript.jsonl` | 步数、当前活动、失败/配额判定 |
| `<appData>/brain/` 下的图片 | 截图时间线，`Screenshot: <abs path> \| 说明` 从成员帖子里解析 |

`findAppDataDirs()` 的规则很关键：当 `ANTIGRAVITY_EXECUTABLE_DATA_DIR` 存在时，
**只**读该路径上溯到的 `appData`（且必须已有 `brain/`），绝不串到别的产品目录；
只在"手动 standalone 运行"时才扫描 `~/.gemini/*/brain`。

### 9.2 HTTP API（`main.mjs`）

| 路由 | 方法 | 说明 |
|---|---|---|
| `/` | GET | `index.html` |
| `/app.js` `/styles.css` `/gif.js` `/hive.js` `/hive.css` `/narrator_bootstrap.js` | GET | 静态资源 |
| `/api/swarm` | GET | 主轮询：`?conversationId=&etag=&omitRaw=1&since=&known=&rosterKey=`；未变返回 `{unchanged:true,etag}`；可返回 `delta:true` 只带新帖；`raw` 可省略 |
| `/api/swarm/raw` | GET | Raw 标签页的懒加载原文（members/board/view） |
| `/api/frame` | GET | 进度截图；只允许 `view.json` 的 `reel.frames`（或内置 Overview 模式下来自成员帖子的 `Screenshot:` 行）列出、且 `realpath` 在 `appData/brain/` 下的图片，≤ 8 MB |

所有路由**只注册 GET**，侧车不写文件、不发消息（README 明确，代码一致）。
前端用 `etag` 做 60 s 保活轮询，面板隐藏时降频，没 swarm 时暂停。

### 9.3 渲染与安全边界

- 5 个标签：Overview / Board / Members / Graph / Raw；Graph、Raw 由
  `SWARM_GRAPH_TAB` / `SWARM_RAW_TAB`（flag）控制。
- narrator 的 `view.html` 跑在 `sandbox="allow-scripts"` 的 iframe + CSP
  `default-src 'none'; script-src 'unsafe-inline'; connect-src 'none'; frame-src 'none' …` 里；
  帧→父只接受 `READY/RENDERED/ERROR/NAVIGATE/FEEDBACK_INTENT`，且 `NAVIGATE` 与
  `FEEDBACK_INTENT` 需要 `navigator.userActivation.isActive` + 父窗口最近 5.5 s 无输入 +
  250 ms 节流；`file`/`url` 动作目标在 `main.mjs` 侧做白名单规范化为 `allowedFiles`。
- 主题只用宿主同步的 token；`:root[data-theme]` 依据 `--background` 判明暗。

---

## 10. CLI 与 IDE 的两种入口

| 场景 | 入口 | 依据 |
|---|---|---|
| 起 swarm | `/swarm <task>`（`disable-model-invocation`，只能用命令触发） | `native_swarm/SKILL.md` |
| 看 live board（CLI） | `/swarm board`，默认快捷键 `alt+s`；`alt+x`（`swarm.dismiss`）关闭 | 运行时提示 |
| 看面板（IDE/宿主） | `sidecar://swarm/swarm_board/`（辅助面板标签） | 工具 `open_board` 值 |
| TUI 实现 | `cli/swarm/tui`（`LiveBoardExec`、`tuiModel.card*/roster*/message*`）、`cli/swarm/live`（`swarmBoardLiveCommand`、`watcher.poll/run`）、`cli/swarm/bee`（`PoseFrames`、`MemberSprite`、`kitty` 图像） | 实现模块 |

`bee` 包是 CLI 独有的彩蛋：用半块字符 + Kitty 图像协议给每个成员画一只"蜜蜂"，
成员在动（working）时扇翅膀（`armBeeFlap` / `syncBeeImages` / `bee images off, drawing half
blocks` 是能力不足时的降级路径）。

注意本机版本里 **`agy swarm` 不是顶层子命令**（`agy swarm --help` 会打印全局帮助），
说明看板命令是在交互会话内以 slash command / 快捷键暴露的，或者由 `cli/swarm` 包注册为
隐藏命令。要多机 CLI 只读视图才用到
`<cli> swarm --json --watch …` 这种子命令形态（README「Remote boards」）。

---

## 11. 开关、环境变量、RPC 速查

### 11.1 Mendel flags（实现中可见，实际取值本文未逐一验证）

| Flag | 作用 |
|---|---|
| `enable-native-swarm` | 原生 swarm 总开关；关掉则既不起侧车也不列插件 |
| `enable-swarm-overview` | 侧车 `SWARM_OVERVIEW=true`：用 `plan.json` + 成员帖子截图的内置 Overview（`swarm_pane` 技能因此说“不要再加 narrator”）；关闭时面板走 narrator 的 `view.json` |
| `enable-swarm-graph-tab` | 显示 Graph 标签（默认开） |
| `enable-swarm-raw-tab` | 显示 Raw 标签（默认关） |
| `enable-swarm-narrator` / `enable-swarm-monitor` | 是否提供 narrator / monitor 能力（与对应技能同现；映射为**推断**） |
| `native-swarm-channels-local` / `native-swarm-channels-spanner` | 通道能力的本地/多机变体 |
| `native-swarm-spanner-board` | 多机 swarm 走 Spanner 板 |
| `native-swarm-suggested-models` | `swarm{action:"models"}` 的建议模型列表 |
| `enable-sidecars` / `enable-ui-sidecars` / `enable-sidecar-sdk` | 侧车体系 / UI 面板 / SDK 注入 |
| `enable-agent-plugins-spec` | Agent Plugins 规范（`plugin.json $schema`、`${PLUGIN_ROOT}` 展开等） |

### 11.2 侧车环境变量

`ANTIGRAVITY_LS_ADDRESS`、`ANTIGRAVITY_CSRF_TOKEN`（LS RPC 鉴权，见 `plugin` 技能的
`/tmp/lsrpc.sh`）、`ANTIGRAVITY_SIDECAR_WEB_PORT`、`ANTIGRAVITY_SIDECAR_UI_TOKEN`、
`ANTIGRAVITY_EXECUTABLE_DATA_DIR`、`ANTIGRAVITY_CONVERSATION_ID`、`ANTIGRAVITY_PROJECT_ID`、
`ANTIGRAVITY_AGENTAPI_EXE`、`PLUGIN_ROOT`、`PLUGIN_DATA`、`AGY_PLUGIN_SHIM_DIR`、
`SWARM_OVERVIEW` / `SWARM_GRAPH_TAB` / `SWARM_RAW_TAB`。

### 11.3 实现模块索引

```
cortex/core/native_swarm/nativeswarm   manageSwarmTool / postMessageTool / readBoardTool / swarmWaitTool / workerSection
cortex/core/native_swarm/board         Roster/Member/Feed/View/Lifecycle/RateLimiter, Mentions, ChannelsAt, StateOf, ApplyControl
cortex/core/native_swarm/board/filestore  Store{AddMembers,Post,Since,Subscribe,…}, lockedStore, controlCache
cortex/core/native_swarm/registry      Registry{Create,Join,Open,LocalBackend,SpannerBackend}
cortex/core/native_swarm/wake          Engine{Park,ParkOnStop,Nudge,MarkSeen,MarkRead,CheckStop,Flush}
cortex/sidecars                        SidecarManager{Start,CreateSidecar,WaitForReady,RestartSidecar,Logs,…}, buildCommand, ResolveTemplates, discoverNodePath, gateway*
cli/swarm/{swarm,live,tui,bee}         TUI 看板与蜜蜂动画
```

---

## 12. 复现 / 验证步骤

```bash
# 1) 内置资产是否在当前版本里
ls ~/.gemini/antigravity-cli/builtin/plugins/swarm ~/.gemini/antigravity-cli/builtin/skills/native_swarm
cat  ~/.gemini/antigravity-cli/builtin/plugins/swarm/sidecars/swarm_board/sidecar.json

# 2) 插件与侧车的 RPC 视图（需要会话内的 LS 地址与 CSRF）
cat > /tmp/lsrpc.sh <<'EOF'
: "${ANTIGRAVITY_LS_ADDRESS:=localhost:5387}"
lsrpc() { curl -sS -X POST "http://${ANTIGRAVITY_LS_ADDRESS}/exa.language_server_pb.LanguageServerService/$1" \
  -H "Content-Type: application/json" -H "x-codeium-csrf-token: ${ANTIGRAVITY_CSRF_TOKEN}" -d "$2"; }
EOF
source /tmp/lsrpc.sh && lsrpc GetAllPlugins '{}' | jq '[.plugins[]|{name,path,disabled,skills:[.skills[]?.name]}]'
source /tmp/lsrpc.sh && lsrpc GetSidecars '{}' | jq .

# 3) 看已经跑过的 swarm（注意产品目录：桌面/Hub = antigravity，CLI = antigravity-cli）
for p in antigravity antigravity-cli; do
  find ~/.gemini/$p/brain -maxdepth 3 -type d -name swarm 2>/dev/null
done
cat  ~/.gemini/antigravity/brain/<coordinator>/.system_generated/swarm/swarm.json
jq . ~/.gemini/antigravity/brain/<coordinator>/.system_generated/swarm/members.json | head -40
head -3 ~/.gemini/antigravity/brain/<coordinator>/.system_generated/swarm/board.jsonl
tail -5 ~/.gemini/antigravity/sidecar_data/swarm/swarm_board/logs/sidecar.log

# 4) 真跑一次新 swarm，观察产物增长
#    在会话里： /swarm 三名成员各修 docs/ 里一个文件的 bug，再互审
watch -n2 'grep -c "" ~/.gemini/<product>/brain/<coordinator>/.system_generated/swarm/board.jsonl'

# 5) 面板侧车的手工起法（仅在拿到 LS 地址/CSRF/端口时可用）
cd ~/.gemini/antigravity-cli/builtin/plugins/swarm/sidecars/swarm_board
ANTIGRAVITY_LS_ADDRESS=... ANTIGRAVITY_CSRF_TOKEN=... ANTIGRAVITY_SIDECAR_WEB_PORT=0 \
  node --import ~/.gemini/config/node_modules/sidecar_sdk/register_loader.js main.mjs
```

---

## 13. 本机真实运行记录

`~/.gemini/antigravity/brain/` 下有 **4 个跑过的 swarm**（每个的 `swarm.json` 都是
`backend:"local"`）：

| 协调者会话 | 标题 | 成员 | 板帖 | 其它文件 |
|---|---|---|---|---|
| `362f9033-…` | 十篇论文系列·第7集短视频制作组 | 8 | 45 | — |
| `021b8b1d-…` | Open Swarm v1 实施 | 7 | 48 | — |
| `c0bed363-…` | 修复 Swarx Swarm 原理差距 | 5 | 13 | `plan.json` |
| `6b16a6f6-…` | Codex 零侵入 Token 指标监控面板 (方案 A) | 6 | 13 | `plan.json` |

可直接核对的真实形态：

- **成员名就是活**：`core-engine`、`mcp-cli-skill`、`worktree-anchor`、`verifier`、`parser`、
  `server`、`ui`、`monitor`；协调者固定叫 `coordinator`，`role=coordinator`。
- **成员可以各自跑不同模型**：同一 swarm 里 `gemini-4-hydrogen-xhigh`（协调者/monitor）与
  `gemini-4-hydrogen-medium`（parser/server/ui/verifier）并存；另一个 swarm 里
  `gemini-pro-orchestrator-neon`、`gemini-4-hydrogen-high`、`gemini-4-argon-high` 混用。
- **brief 落盘带标记**：板帖 `{"seq":1,"agent":"coordinator","text":"@monitor …",
  "time":"2026-11-23 14:11:13","kind":"brief","request_id":"6e030ddc-…"}`；
  97 条普通帖 + 22 条 `kind:"brief"`。较早的 swarm（11-20）行里没有 `kind` / `request_id`
  → 字段是迭代出来的，读旧板要兼容缺字段。
- **`plan.json` 就是 `swarm_pane` 技能的产物**：`goal.{title,line}`、`tasks.{成员:任务}`、
  `threads[{id,title,goal,tasks[]}]`，和技能里的 schema 一字不差。
- **没有通道**：4 个 board.jsonl 里都没有 `channel` / `control` 行 → 这台机器上没开通道能力
  （`native-swarm-channels-local` 的实际取值未知），面板默认就是单板。
- **侧车真的在跑**：`sidecar_data/swarm/swarm_board/` 下有 `logs/sidecar.log`（122 行）、
  `events/`（199 个 `2026MMDD_HHMMSS_mmm_<uuid>.json`，内容是 `conversationMetadata` + 
  `timestampMs`/`commandInvocationTimestampMs`/`error`，即侧车经 SDK 建会话时的记录）、
  `data/`（空）。启动时间跨 11-11 → 11-23，说明它不是一次性进程。
- 这些 swarm 由桌面/Hub 端产生；`agy` CLI 用另一个数据根 `~/.gemini/antigravity-cli`，
  内核与磁盘格式完全相同。

---

## 14. 未验证 / 未知

1. **侧车何时被拉起**：日志证明它在 11-11/11-13/…/11-23 多次启动（含同日多次），但仍是
   “打开面板 / 建会话 / App 启动”三者中哪一个触发，没有带上下文的观测，不能断言。
2. **`enable-native-swarm` 与 `native-swarm-channels-local` 在本机的实际取值**：需要会话内
   `GetMendelFlags` 才能证明。旁证：4 个 swarm 都在跑、且都没用通道。
3. **沙箱为何被放行**：日志明确写了 `runs unsandboxed`，但没写原因（内置插件白名单？启动参数？
   平台差异？）。`sysProcAttr`、`appData` 读授权、`workspace_uris` / `access_grants` 的实际约束
   仍只有告警文案可参考。
4. **成员会话的创建参数**：模型继承、`fork` 的复制方式、`workspace:"share"` 的起点
   （是工作副本快照还是共享同一目录）只有提示词层面的描述。
5. **多机 swarm（Spanner）**：`swarm.json` 锚点与 `remote_board.json` watcher 只从 README /
   代码常量确认存在，本机未启用、无 `remote_board.json`。
6. **工具参数 schema 的完整字段**：只根据提示词与工具定义整理了主要字段，未逐字段验证。
7. 函数级别的行为细节没有逐条验证：本文的实现描述来自内置资源、运行记录与提示词，
   没验证到的部分已标注“推断”。

---

## 15. 与 Swarx（本仓库）的设计对照

有关消息交接、验收约束和待补能力，见 [Swarx 与 Antigravity Swarm 的协作机制对比](swarm-comparison.md)。

| 维度 | Antigravity native swarm | Swarx |
|---|---|---|
| 成员单位 | 独立会话（`brain/<conv>`），共用一块磁盘消息板 | 任务 + 驱动进程（ACP），有 daemon/任务/分支概念 |
| 协调模型 | 单个协调者，工具只有 4 个；成员靠 `@` 唤醒 | lead + members，MCP/CLI 双入口，事件流 + `wait` |
| 通信 | `board.jsonl` 追加日志（文件即真相） | 协议事件 + 持久化任务状态 |
| UI | 宿主托管的 Node sidecar（`sidecar://` 深链） | `swarx-gui` 桌面工作台（Go + mygo） |
| 多机 | Spanner 板 + 只读 CLI watcher | 未涉及 |
| 权限 | 侧车沙箱 + `agent_permissions` 声明 | 配置合并 + 硬 deny + `decided_by` 审计 |

对 Swarx 有用的两点：①"文件即真相 + 侧车只读"让 UI 与运行时彻底解耦，可以借鉴到
观察面板（UI 崩了不拖垮运行）；②"每次 `@` 都花掉对方一个回合"这类**提示词层面的成本纪律**
比任何调度算法都更能压住 token 消耗。
