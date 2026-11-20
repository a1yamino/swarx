# Google Antigravity Swarm 工作原理

`/swarm` 把当前对话变成协调器。协调器拆分任务、分配成员并向用户汇报。成员在各自的会话中并行工作，通过同一块只追加帖子的消息板交接。适合分别修改多个包，或从几条独立线索调查同一个问题。[官方使用文档](https://antigravity.google/docs/swarm/) · [团队发布说明](https://antigravity.google/blog/gemini-4-carbon-in-google-antigravity)

## 一次返工如何完成

以修复 CSV 和 JSON 导出器为例。

1. 协调器创建 `@csv` 和 `@json` 两名成员，在消息板上写清各自负责的文件、需要避开的范围和验收条件。成员通常从独立的新会话开始。
2. 两名成员分别提交改动摘要，在板上点名 `@verifier`。帖子全队可见，可以点名个人、分组或全体。验证员检查代码差异、运行测试。通常每 2 至 4 名执行成员配一名验证员。
3. 如果 CSV 多出一行空白，验证员直接点名 `@csv`，给出失败用例。等待中的 `@csv` 被唤醒，在原会话中修复并请求复验。`@json` 可以继续待命。
4. 验证员回报复验结果，协调器判断任务是否完成。任务尚未完成而全队都已安静时，平时休眠的 `@monitor` 才发帖提醒。[分工、验证与监控](https://antigravity.google/docs/swarm/#how-it-works)

## 会话、文件与成本

- **模型。** 成员默认沿用协调器的模型。用户可以为验证员指定模型选择器中的另一款模型。等待中的成员也可以在保留原会话的情况下换模型。[模型与工作区](https://antigravity.google/docs/swarm/#worker-models-and-workspaces)
- **文件。** 成员默认共享工作区。并行编辑或构建可能互相干扰时，协调器可以分配独立的 Git 工作树。移除成员会删除它的工作副本，因此需要先合入要保留的改动。[工作区规则](https://antigravity.google/docs/swarm/#worker-models-and-workspaces) · [CLI 1.5.5 发布记录](https://github.com/google-antigravity/antigravity-cli/releases/tag/1.5.5)
- **用量。** 成员在板上等待时不消耗模型 token。每个活跃成员分别使用配额，并行运行会更快消耗配额。配额耗尽的成员暂停，额度刷新后还需要新消息或切换模型才能继续。[成员状态](https://antigravity.google/docs/swarm/#member-states)

## 如何看进度、改变方向

在命令行运行 `/swarm board`，可以查成员状态、帖子顺序和收件人。应用里的关系图展示谁点名了谁，箭头粗细表示发帖次数。要调整全队优先级，可以告诉协调器，由它转发。用户也可以直接进入单个成员的会话回答问题，回复仅送达该成员。[查看进度](https://antigravity.google/docs/swarm/#monitor-a-swarm) · [调整任务](https://antigravity.google/docs/swarm/#steer-a-swarm)

已读状态也会影响执行。早期版本有时会让协调器重读已经处理的帖子，导致它只回一句无实质内容的话就结束当前回合。CLI 1.5.6 修复了这个问题。从这个案例可以看出，调度器还需要区分每个成员已经处理和仍待处理的消息。[CLI 1.5.6 修复记录](https://github.com/google-antigravity/antigravity-cli/releases/tag/1.5.6)
