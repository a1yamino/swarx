package main

import (
	"cmp"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

var (
	worktreeReasonLabels = map[protocol.WorktreeReason]string{
		protocol.WorktreeReasonModeOn:          "设置为独立工作树",
		protocol.WorktreeReasonModeOff:         "设置为共享任务目录",
		protocol.WorktreeReasonAutoVerifier:    "验证员需要查看任务目录中的改动",
		protocol.WorktreeReasonAutoNoWriters:   "没有其他活跃写入成员",
		protocol.WorktreeReasonAutoOtherWriter: "已有其他活跃写入成员",
		protocol.WorktreeReasonGitUnavailable:  "无法使用 Git 工作树",
		protocol.WorktreeReasonSharedOnly:      "当前只支持共享目录",
	}
	workerRoleLabels = map[protocol.WorkerRole]string{
		protocol.RoleFixer:    "修复",
		protocol.RoleVerifier: "验证",
		protocol.RoleGeneral:  "通用",
	}
	approvalModeLabels = map[protocol.ApprovalMode]string{
		protocol.ApprovalManual:        "手动把关",
		protocol.ApprovalLeadDelegated: "委托负责人",
		protocol.ApprovalAlwaysAllow:   "持续同意",
	}
	mergeReasonLabels = map[string]string{
		"unauthorized":   "待授权合入",
		"merge_conflict": "合并冲突",
		"dirty_worktree": "主工作区有未提交改动",
		"sha_drift":      "分支版本已变化",
	}
)

func workerWorkspaceLabel(worker protocol.Worker) string {
	switch worker.WorkspaceScope() {
	case protocol.WorktreeShared:
		return "共享任务目录"
	case protocol.WorktreeIsolated:
		return "成员独立工作树"
	}
	if worker.WorktreeMode != "" {
		return "工作目录尚未准备"
	}
	return ""
}

func workerWorkspaceDecisionLabel(worker protocol.Worker) string {
	var mode string
	if worker.WorktreeRequested != "" {
		mode = "成员指定 " + string(worker.WorktreeRequested)
	} else if worker.WorktreeMode != "" {
		mode = "继承任务的 " + string(worker.WorktreeMode)
	}
	reason := worktreeReasonLabels[worker.WorktreeReason]
	if mode == "" || reason == "" {
		return cmp.Or(mode, reason)
	}
	return mode + " · " + reason
}

func workerTaskRootLabel(worker protocol.Worker) string {
	kind := map[protocol.TaskRootGitKind]string{
		protocol.TaskRootGitCheckout:       "Git 主工作树",
		protocol.TaskRootGitLinkedWorktree: "Git linked worktree",
	}[worker.TaskRootGitKind]
	if kind == "" {
		return ""
	}
	branch := "分离 HEAD"
	if worker.TaskRootBranch != "" {
		branch = "分支 " + worker.TaskRootBranch
	}
	return "派工时的任务根目录 · " + kind + " · " + branch
}

type statusPresentation struct {
	label string
	led   swarxLEDState
}

var workerPresentation = map[protocol.WorkerStatus]statusPresentation{
	protocol.WorkerStarting:             {"启动中", ledRunning},
	protocol.WorkerRunning:              {"执行中", ledRunning},
	protocol.WorkerIdle:                 {"待命", ledHollow},
	protocol.WorkerWaitingPermission:    {"待批权限", ledAttention},
	protocol.WorkerWaitingClarification: {"待澄清", ledAttention},
	protocol.WorkerQuotaExhausted:       {"配额耗尽", ledRedline},
	protocol.WorkerFailed:               {"执行失败", ledRedline},
	protocol.WorkerStopped:              {"已停止", ledHollow},
}

func workerStatusLabel(s protocol.WorkerStatus) string {
	return cmp.Or(workerPresentation[s].label, string(s), "未知")
}

func workerRoleLabel(r protocol.WorkerRole) string {
	return cmp.Or(workerRoleLabels[r], string(r), "通用")
}

func approvalModeLabel(m protocol.ApprovalMode) string {
	return cmp.Or(approvalModeLabels[m], string(m), "手动把关")
}

var boardPresentation = map[protocol.PostKind]statusPresentation{
	protocol.PostBrief:         {"派工", ledHollow},
	protocol.PostAssignment:    {"重新派工", ledHollow},
	protocol.PostProgress:      {"进展", ledHollow},
	protocol.PostSubmitVerify:  {"提交送验", ledAttention},
	protocol.PostVerifyPass:    {"验证通过", ledRunning},
	protocol.PostVerifyFail:    {"验证失败", ledRedline},
	protocol.PostReviewPass:    {"复核通过", ledRunning},
	protocol.PostReviewFail:    {"复核失败", ledRedline},
	protocol.PostTaskCompleted: {"完工", ledRunning},
	protocol.PostTaskReopened:  {"重开协作", ledAttention},
	protocol.PostClarification: {"待澄清", ledAttention},
	protocol.PostReply:         {"答复", ledHollow},
	protocol.PostEscalation:    {"熔断升级", ledRedline},
	protocol.PostMonitorPing:   {"巡检提醒", ledAttention},
}

func boardPostKindLabel(k protocol.PostKind) string {
	return cmp.Or(boardPresentation[k].label, string(k))
}

func mergeReasonLabel(reason string) string {
	r := strings.TrimSpace(reason)
	return cmp.Or(mergeReasonLabels[r], r, "等待合入")
}
