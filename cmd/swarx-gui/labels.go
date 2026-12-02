package main

import (
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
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
	var mode, reason string
	if worker.WorktreeRequested != "" {
		mode = "成员指定 " + string(worker.WorktreeRequested)
	} else if worker.WorktreeMode != "" {
		mode = "继承任务的 " + string(worker.WorktreeMode)
	}
	switch worker.WorktreeReason {
	case protocol.WorktreeReasonModeOn:
		reason = "设置为独立工作树"
	case protocol.WorktreeReasonModeOff:
		reason = "设置为共享任务目录"
	case protocol.WorktreeReasonAutoVerifier:
		reason = "验证员需要查看任务目录中的改动"
	case protocol.WorktreeReasonAutoNoWriters:
		reason = "没有其他活跃写入成员"
	case protocol.WorktreeReasonAutoOtherWriter:
		reason = "已有其他活跃写入成员"
	case protocol.WorktreeReasonGitUnavailable:
		reason = "无法使用 Git 工作树"
	case protocol.WorktreeReasonSharedOnly:
		reason = "当前只支持共享目录"
	}
	if mode == "" {
		return reason
	}
	if reason == "" {
		return mode
	}
	return mode + " · " + reason
}

func workerTaskRootLabel(worker protocol.Worker) string {
	var kind string
	switch worker.TaskRootGitKind {
	case protocol.TaskRootGitCheckout:
		kind = "Git 主工作树"
	case protocol.TaskRootGitLinkedWorktree:
		kind = "Git linked worktree"
	default:
		return ""
	}
	branch := worker.TaskRootBranch
	if branch == "" {
		branch = "分离 HEAD"
	} else {
		branch = "分支 " + branch
	}
	return "派工时的任务根目录 · " + kind + " · " + branch
}

func workerStatusLabel(s protocol.WorkerStatus) string {
	switch s {
	case protocol.WorkerStarting:
		return "启动中"
	case protocol.WorkerRunning:
		return "执行中"
	case protocol.WorkerIdle:
		return "待命"
	case protocol.WorkerWaitingPermission:
		return "待批权限"
	case protocol.WorkerWaitingClarification:
		return "待澄清"
	case protocol.WorkerQuotaExhausted:
		return "配额耗尽"
	case protocol.WorkerFailed:
		return "执行失败"
	case protocol.WorkerStopped:
		return "已停止"
	default:
		if s == "" {
			return "未知"
		}
		return string(s)
	}
}

func workerRoleLabel(r protocol.WorkerRole) string {
	switch r {
	case protocol.RoleFixer:
		return "修复"
	case protocol.RoleVerifier:
		return "验证"
	case protocol.RoleGeneral:
		return "通用"
	default:
		if r == "" {
			return "通用"
		}
		return string(r)
	}
}

func approvalModeLabel(m protocol.ApprovalMode) string {
	switch m {
	case protocol.ApprovalManual:
		return "手动把关"
	case protocol.ApprovalLeadDelegated:
		return "委托负责人"
	case protocol.ApprovalAlwaysAllow:
		return "持续同意"
	default:
		if m == "" {
			return "手动把关"
		}
		return string(m)
	}
}

func boardPostKindLabel(k protocol.PostKind) string {
	switch k {
	case protocol.PostBrief:
		return "派工"
	case protocol.PostAssignment:
		return "重新派工"
	case protocol.PostProgress:
		return "进展"
	case protocol.PostSubmitVerify:
		return "提交送验"
	case protocol.PostVerifyPass:
		return "验证通过"
	case protocol.PostVerifyFail:
		return "验证失败"
	case protocol.PostReviewPass:
		return "复核通过"
	case protocol.PostReviewFail:
		return "复核失败"
	case protocol.PostTaskCompleted:
		return "完工"
	case protocol.PostTaskReopened:
		return "重开协作"
	case protocol.PostClarification:
		return "待澄清"
	case protocol.PostReply:
		return "答复"
	case protocol.PostEscalation:
		return "熔断升级"
	case protocol.PostMonitorPing:
		return "巡检提醒"
	default:
		return string(k)
	}
}

func mergeReasonLabel(reason string) string {
	switch strings.TrimSpace(reason) {
	case "unauthorized":
		return "待授权合入"
	case "merge_conflict":
		return "合并冲突"
	case "dirty_worktree":
		return "主工作区有未提交改动"
	case "sha_drift":
		return "分支版本已变化"
	case "":
		return "等待合入"
	default:
		return reason
	}
}
