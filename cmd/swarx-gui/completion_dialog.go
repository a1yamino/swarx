package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/egoist/mygo/ui"

	"github.com/a1yamino/swarx/internal/protocol"
)

type completionBlockers struct {
	Active  []string                    `json:"active_workers"`
	Pending []protocol.CompletionSubmit `json:"pending_submissions"`
}

func readCompletionBlockers(err error) (completionBlockers, bool) {
	var pe *protocol.Error
	var blockers completionBlockers
	if !errors.As(err, &pe) || pe.Code != protocol.ErrConflict {
		return blockers, false
	}
	raw, err := json.Marshal(pe.Details)
	if err != nil || json.Unmarshal(raw, &blockers) != nil {
		return blockers, false
	}
	return blockers, len(blockers.Active) > 0 || len(blockers.Pending) > 0
}

type completionDialogState struct {
	open     bool
	taskID   string
	blockers completionBlockers
	summary  string
	reason   string
}

func (d completionDialogState) acceptableSubmissions() []int64 {
	if len(d.blockers.Active) > 0 {
		return nil
	}
	var seqs []int64
	for _, sub := range d.blockers.Pending {
		if !sub.LeadCanAccept {
			return nil
		}
		seqs = append(seqs, sub.Seq)
	}
	return seqs
}

func (w *Workbench) renderCompletionDialog(c *ui.Context) {
	d := &w.review.completionDialog
	if !d.open {
		return
	}
	p := swarxPaletteOf(c)
	busy := w.review.taskLifecyclePending[d.taskID]
	acceptable := d.acceptableSubmissions()
	swarxGlassModal(c, "completion-modal", p, &d.open, 520, func() {
		ui.Column(c).FillWidth().Padding(18, 20).Gap(12).Children(func() {
			ui.Text(c, "还有事项待处理").FontSize(15).FontWeight(600)
			if len(d.blockers.Active) > 0 {
				ui.Text(c, "仍在执行或等待的成员　"+strings.Join(d.blockers.Active, "、")).Wrap()
			}
			for _, sub := range d.blockers.Pending {
				state := "等待验收"
				if sub.Failed {
					state = "验收退回"
				} else if sub.LeadCanAccept {
					state = "等待负责人验收"
				} else if sub.Verifier != "" {
					state = "等待 @" + sub.Verifier + " 验收"
				}
				label := fmt.Sprintf("#%d @%s · %s", sub.Seq, sub.Author, state)
				if swarxSecondaryButton(c.Key(fmt.Sprintf("completion-post-%d", sub.Seq)), p, label, busy).Clicked() {
					d.open = false
					w.jumpToBoardPost(sub.Seq)
				}
			}
			ui.TextInput(c.Key("completion-reason"), &d.reason).
				Label("结单理由").Placeholder("接受送验或中断协作时填写理由").Disabled(busy).FillWidth()
			reason := strings.TrimSpace(d.reason)
			ui.Row(c).Gap(8).Justify(ui.End).FillWidth().Children(func() {
				if swarxSecondaryButton(c.Key("completion-wait"), p, "继续协作").Clicked() {
					d.open = false
				}
				if swarxDangerButton(c.Key("completion-interrupt"), p, "中断并结单", busy || reason == "").Clicked() {
					w.completeTaskAction(d.taskID, protocol.CompleteTaskRequest{
						Summary: d.summary, Interrupt: true, Reason: reason,
					})
				}
				if len(acceptable) > 0 && swarxPrimaryButton(c.Key("completion-accept"), p, "接受送验并完工", busy || reason == "").Clicked() {
					w.completeTaskAction(d.taskID, protocol.CompleteTaskRequest{
						Summary: d.summary, AcceptSubmits: acceptable, Reason: reason,
					})
				}
			})
		})
	})
}
