package main

import (
	"fmt"
	"strings"

	"github.com/a1yamino/swarx/internal/protocol"
)

const (
	railFilterActive  = 0 // 进行中
	railFilterBlocked = 1 // 阻塞
	railFilterAll     = 2 // 全部
)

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
	case protocol.PostProgress:
		return "进展"
	case protocol.PostSubmitVerify:
		return "提交送验"
	case protocol.PostVerifyPass:
		return "验证通过"
	case protocol.PostVerifyFail:
		return "验证失败"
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

// taskStageProgress returns the active stage index (0..4), stage labels, and
// a concise detail badge string for tasks that have background workers.
func taskStageProgress(snap *protocol.TaskSnapshot, inbox protocol.InboxResponse, board []protocol.BoardPost) (step int, labels [5]string, detail string) {
	labels = [5]string{"派工", "执行", "验证", "合入", "完工"}
	if snap == nil {
		return 0, labels, ""
	}
	task := snap.Task
	if task.Status.Terminal() {
		return 4, labels, taskStatusLabel(task.Status)
	}

	limit := task.ReworkLimit
	if limit <= 0 {
		limit = protocol.DefaultReworkLimit
	}
	maxRework := 0
	runningCount := 0
	verifierActive := false
	for _, wk := range snap.Workers {
		if wk.ReworkCount > maxRework {
			maxRework = wk.ReworkCount
		}
		if wk.Status == protocol.WorkerRunning || wk.Status == protocol.WorkerStarting {
			runningCount++
			if wk.Role == protocol.RoleVerifier {
				verifierActive = true
			}
		}
	}

	var latestSubmitSeq, latestPassSeq, latestFailSeq int64
	for _, p := range board {
		switch p.Kind {
		case protocol.PostSubmitVerify:
			if p.Seq > latestSubmitSeq {
				latestSubmitSeq = p.Seq
			}
		case protocol.PostVerifyPass:
			if p.Seq > latestPassSeq {
				latestPassSeq = p.Seq
			}
		case protocol.PostVerifyFail:
			if p.Seq > latestFailSeq {
				latestFailSeq = p.Seq
			}
		}
	}

	switch {
	case len(snap.Workers) == 0:
		step = 0
	case task.Status == protocol.TaskWaitingMerge || len(inbox.WaitingMerge) > 0:
		step = 3
	case latestPassSeq > 0 && latestPassSeq >= latestSubmitSeq && latestPassSeq >= latestFailSeq && runningCount == 0:
		step = 3
	case verifierActive || (latestSubmitSeq > 0 && latestSubmitSeq > latestPassSeq && latestSubmitSeq > latestFailSeq):
		step = 2
	default:
		step = 1
	}

	switch {
	case maxRework >= limit:
		detail = fmt.Sprintf("熔断 %d/%d 轮", maxRework, limit)
	case maxRework > 0:
		detail = fmt.Sprintf("返工 %d/%d 轮", maxRework, limit)
	case task.Status == protocol.TaskWaitingMerge || len(inbox.WaitingMerge) > 0:
		detail = "待确认合入"
	case runningCount > 0:
		detail = fmt.Sprintf("%d 名成员执行中", runningCount)
	}
	return step, labels, detail
}
