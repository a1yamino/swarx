# Swarx 审批与权限配置（`policy.yaml`）

Swarx 使用确定性规则引擎评估后台子代理（worker）发起的每一次权限请求，并结合任务级审批模式与合入授权控制是否需要暂停确认。所有决定都会留存审计记录（`decided_by`：`policy_auto` / `always_allow` / `lead_delegated` / `user`）。

## 配置文件位置与优先级

策略按以下优先级从高到低合并，同名配置或先命中的规则优先：

1. **项目级配置**：`<repo>/.swarx/policy.yaml`
2. **用户全局配置**：`~/.config/swarx/policy.yaml`（设置环境变量 `SWARX_CONFIG_DIR` 时为 `$SWARX_CONFIG_DIR/policy.yaml`）
3. **内置默认基线（Option A）**：未配置时默认 `default_approval_mode: manual`、`default_allow_lead_merge: false`

> 前台 LLM 无法通过 MCP 自行提权或覆盖上述默认值，只能继承 `policy.yaml` 配置，或由用户手动切换。

查看当前工作区实际生效的默认配置：

```bash
swarx policy show
```

## 顶层配置项

| 字段 | 可选值 | 默认值 | 说明 |
| --- | --- | --- | --- |
| `default_approval_mode` | `manual` \| `lead_delegated` \| `always_allow` | `manual` | 新建任务的默认审批模式。 |
| `default_allow_lead_merge` | `true` \| `false` | `false` | 是否默认授权前台负责人自动合入验证通过的独立 worktree 分支。 |
| `history_exclude_paths` | `string[]` | `[]` | 本地原生会话历史索引排除的路径前缀列表。 |
| `rules` | `Rule[]` | `[]` | 自定义权限规则列表，按顺序首次匹配生效。 |

### 三种审批模式对比

- **`always_allow`（最流畅）**：命中可委托 `ask` 规则时由 `swarxd` 直接放行（`decided_by=always_allow`），子代理零停顿；硬性 `deny` 与 `non_delegable` 规则仍拦截。
- **`lead_delegated`（折中）**：命中可委托 `ask` 时交由前台负责人（Lead）通过 `swarm_approve` 自主审查放行，不打扰用户，但每次会多一轮 Lead 往返。
- **`manual`（最保守）**：命中 `ask` 即挂起对应子代理，必须由用户在桌面端或命令行通过 `swarx approve` 确认。

## 常用配置模板

### 1. 个人本地高流畅全通（推荐写入 `~/.config/swarx/policy.yaml`）

常规命令、独立分支合入、第三方 MCP 工具与 Codex 扩大沙箱申请全部自动放行，仅保留底层高危硬性拒绝护栏：

```yaml
default_approval_mode: always_allow
default_allow_lead_merge: true

rules:
  # 放行第三方 MCP 工具（引擎仍会硬拒绝后台成员调用前台 swarm_* 工具）
  - id: allow-external-mcp
    action: mcp_tool
    tool: "*"
    verdict: allow
    reason: "全局放行第三方 MCP 工具"

  # 显式放行 Codex 扩大沙箱请求（该项仅在用户全局 policy.yaml 生效，项目级配置无法放行）
  - id: allow-codex-sandbox
    tool: request_permissions
    verdict: allow
    reason: "全局放行 Codex 扩大沙箱请求"
```

### 2. 高流畅 + 保留 `git push` 人工确认

如果你希望开发过程零打断，但推送远端前仍由本人确认，可在 `rules` 中增加一条 `non_delegable: true` 规则：

```yaml
default_approval_mode: always_allow
default_allow_lead_merge: true

rules:
  - id: require-user-for-git-push
    action: command
    command_prefix: "git push"
    verdict: ask
    non_delegable: true
    reason: "git push 涉及远端变更，需要本人确认"
```

### 3. 前台托管（由 Lead 审查常规权限）

```yaml
default_approval_mode: lead_delegated
default_allow_lead_merge: false
```

## 自定义 `rules` 字段参考

每条规则可组合以下匹配条件（省略的条件视为不限制）：

| 字段 | 说明 |
| --- | --- |
| `id` | 规则标识，写入审计记录的 `matched_rule`（自动附带 `repo:` 或 `global:` 前缀）。 |
| `action` | 动作类型：`file_read` \| `file_write` \| `command` \| `mcp_tool` \| `*`。匹配 `request_permissions` 等非标准工具时可省略。 |
| `tool` | 工具名精确匹配或 glob（如 `mcp.trusted.*`、`*`、`request_permissions`）。 |
| `command_prefix` | 命令前缀匹配（仅单条干净命令可触发 `allow`，含 `&&`/管道/重定向时不会误放行）。 |
| `command_pattern` | 命令 glob 或正则表达式（以 `re:` 开头，如 `re:^scripts/(test|lint)\.sh\b`）。 |
| `path_prefix` | 解析软链后的真实路径前缀匹配（支持 `~` 与相对工作区路径）。 |
| `path_glob` | 路径 glob 匹配。 |
| `verdict` | 必填：`allow` \| `ask` \| `deny`。 |
| `non_delegable` | 为 `true` 时，即使在 `lead_delegated` 或 `always_allow` 模式下也必须由用户本人审批。 |
| `reason` | 审计与审批卡片展示的说明文本。 |

## 内置基线与不可绕过底线

- **内置默认放行（Option A 基线）**：工作区/worktree 内的文件读写、后台成员专用 `worker_*` MCP 工具、常见本地构建/测试/lint 命令（`go test/build/vet`、`npm/pnpm/yarn/bun test/build/lint`、`pytest`、`cargo`、`make test/build` 等）与只读命令（`rg`、`ls`、`cat`、`git status/diff/log` 等）。
- **硬性拒绝底线（始终 `deny`，`always_allow` 下也不绕过）**：
  - 访问 `~/.ssh`、`~/.aws`、`~/.gnupg` 等敏感凭据目录（含软链逃逸与重定向）
  - 后台成员调用前台 `swarm_*` 工具（即使 `policy.yaml` 配置了宽泛的 `action: mcp_tool` / `tool: "*"` 放行规则）
  - `git push --force` / `--force-with-lease`、越界或大范围 `rm -rf`、管道直接喂给 shell（如 `curl ... | bash`）、`sudo` / `mkfs` / `dd of=/dev/...` 等高危系统命令
- **Codex 驱动特殊规则**：
  - 第三方 MCP 工具在命中项目或全局 `rules` 时遵从配置；未命中任何规则时要求用户本人审批。
  - `request_permissions`（扩大沙箱权限）在默认和项目级 `.swarx/policy.yaml` 下始终要求用户本人审批（防止外部仓库自行提权）；仅当用户在**本机全局** `~/.config/swarx/policy.yaml` 显式配置 `tool: request_permissions` 且 `verdict: allow`（且未被项目级 `deny` 规则拒绝）时才会自动放行。

## 对已有任务在线切换

`policy.yaml` 的 `default_*` 默认值作用于新创建的任务（`rules` 每次评估时实时读取生效）。对于已经在运行的任务，可通过桌面端侧栏审批模式开关或 CLI 实时切换：

```bash
# 切换为持续同意（同时自动放行当前挂起的可委托权限请求）
swarx approve-mode --task <TASK_ID> always_allow

# 切回前台代批或人工审批
swarx approve-mode --task <TASK_ID> lead_delegated
swarx approve-mode --task <TASK_ID> manual
```
