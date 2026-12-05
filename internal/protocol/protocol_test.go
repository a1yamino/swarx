package protocol

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"testing"
)

func checkEnum[T interface {
	~string
	Valid() bool
}](t *testing.T, values []T, invalid ...T) {
	t.Helper()
	for _, value := range values {
		if !value.Valid() {
			t.Fatalf("%T(%q) should be valid", value, value)
		}
	}
	for _, value := range invalid {
		if value.Valid() {
			t.Fatalf("%T(%q) should be invalid", value, value)
		}
	}
}

func TestEnumsValidationAndHelpers(t *testing.T) {
	checkEnum(t, []TaskStatus{TaskActive, TaskWaitingConfirmation, TaskWaitingMerge, TaskCompleted, TaskFailed, TaskCancelled}, "unknown")
	if !TaskFailed.Terminal() || !TaskCancelled.Terminal() || TaskCompleted.Terminal() {
		t.Fatal("expected only failed/cancelled to be terminal")
	}
	if !TaskCompleted.Closed() || !TaskFailed.Closed() || !TaskCancelled.Closed() {
		t.Fatal("expected completed/failed/cancelled to be closed")
	}
	if TaskActive.Terminal() || TaskWaitingMerge.Terminal() || TaskWaitingConfirmation.Terminal() ||
		TaskActive.Closed() || TaskWaitingMerge.Closed() || TaskWaitingConfirmation.Closed() {
		t.Fatal("expected active/waiting task statuses not to be terminal or closed")
	}

	checkEnum(t, []WorkerStatus{WorkerStarting, WorkerRunning, WorkerIdle, WorkerWaitingPermission, WorkerWaitingClarification, WorkerFailed, WorkerQuotaExhausted, WorkerStopped}, "bogus")
	if !WorkerRunning.Active() || !WorkerStarting.Active() || WorkerIdle.Active() {
		t.Fatal("unexpected Active() behavior on WorkerStatus")
	}
	if !WorkerWaitingPermission.Blocked() || !WorkerWaitingClarification.Blocked() || WorkerRunning.Blocked() {
		t.Fatal("unexpected Blocked() behavior on WorkerStatus")
	}

	checkEnum(t, []WorkerRole{RoleFixer, RoleVerifier, RoleGeneral}, "manager")
	checkEnum(t, []PostKind{PostBrief, PostAssignment, PostProgress, PostSubmitVerify, PostIntegrationSnapshot, PostVerifyPass, PostVerifyFail, PostReviewPass, PostReviewFail, PostTaskCompleted, PostTaskReopened, PostClarification, PostReply, PostEscalation, PostMonitorPing}, "chat")
	checkEnum(t, []AssignmentType{AssignmentImplementation, AssignmentReview}, "other")

	checkEnum(t, ApprovalModes, "yolo")
	if ApprovalManual.LeadMayApprove() || !ApprovalLeadDelegated.LeadMayApprove() || !ApprovalAlwaysAllow.LeadMayApprove() {
		t.Fatal("unexpected LeadMayApprove() behavior on ApprovalMode")
	}

	checkEnum(t, []Verdict{VerdictAllow, VerdictDeny, VerdictAsk}, "maybe")
	checkEnum(t, []Decision{DecisionPending, DecisionAllow, DecisionDeny}, "maybe")
	if DecisionPending.Resolved() || !DecisionAllow.Resolved() || !DecisionDeny.Resolved() {
		t.Fatal("unexpected Resolved() behavior on Decision")
	}
	checkEnum(t, []DecidedBy{DecidedByPolicyAuto, DecidedByUser, DecidedByLeadDelegated, DecidedByAlwaysAllow}, "admin")
	checkEnum(t, []WorktreeMode{WorktreeAuto, WorktreeOn, WorktreeOff}, "always")

	checkEnum(t, []WaitEventType{EventPermissionRequested, EventClarificationRequested, EventReworkEscalated, EventMergeConflict, EventReadyForLead, EventMonitorPing, EventBoardMessage, EventHeartbeat}, "bogus")
	if EventHeartbeat.NeedsLead() {
		t.Fatal("heartbeat must not require lead action")
	}
	if !EventPermissionRequested.NeedsLead() || !EventMergeConflict.NeedsLead() || !EventReadyForLead.NeedsLead() || !EventMonitorPing.NeedsLead() || !EventBoardMessage.NeedsLead() {
		t.Fatal("actionable WaitEventTypes must report NeedsLead=true")
	}

	checkEnum(t, []AgentTabStatus{AgentTabIdle, AgentTabWorking, AgentTabWaiting, AgentTabError}, "busy")
	checkEnum(t, []PTYStatus{PTYRunning, PTYExited, PTYLost}, "paused")
	checkEnum(t, []VerifyResult{VerifyPass, VerifyFail}, "skip")

	for _, reserved := range []string{"lead", "LEAD", " all ", "user", "Monitor", "verifiers", "VERIFIERS", "fixers", "generals"} {
		if !IsReservedMemberName(reserved) {
			t.Fatalf("expected %q to be reserved member name", reserved)
		}
	}
	for _, allowed := range []string{"fixer", "verifier", "general", "fixer-1", "verifier-2", ""} {
		if IsReservedMemberName(allowed) {
			t.Fatalf("expected %q NOT to be reserved member name", allowed)
		}
	}
}

func TestStructuredErrorSemantics(t *testing.T) {
	cause := errors.New("underlying git exit 1")
	err := WrapError(ErrMergeConflict, "conflict in exporter.go", cause).
		WithDetails(map[string]any{"files": []string{"exporter.go"}}).
		WithRetryable(false)

	if !IsCode(err, ErrMergeConflict) || IsCode(err, ErrNotFound) {
		t.Fatal("unexpected IsCode behavior")
	}
	if !errors.Is(err, cause) || !errors.Is(err, NewError(ErrMergeConflict, "any message")) {
		t.Fatal("unexpected errors.Is behavior")
	}
	if err.HTTPStatus() != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d", err.HTTPStatus())
	}
	if CodeOf(errors.New("plain")) != ErrInternal || CodeOf(nil) != "" {
		t.Fatal("unexpected CodeOf behavior")
	}

	// Verify wire serialization omits Cause and preserves Code/Message/Details.
	b, merr := json.Marshal(ErrorEnvelope{Error: err})
	if merr != nil {
		t.Fatalf("marshal error envelope: %v", merr)
	}
	var env ErrorEnvelope
	if uerr := json.Unmarshal(b, &env); uerr != nil {
		t.Fatalf("unmarshal error envelope: %v", uerr)
	}
	if env.Error == nil || env.Error.Code != ErrMergeConflict || env.Error.Cause != nil {
		t.Fatalf("unexpected unmarshaled error: %+v", env.Error)
	}
}

func TestBoardPostMetadataHelpers(t *testing.T) {
	// Exercise both in-memory Go types and JSON-decoded float64/[]any shapes.
	post := BoardPost{
		Metadata: map[string]any{
			"int64_seq": int64(7),
			"int_seq":   3,
			"float_seq": float64(9),
			"name":      " verifier-1 ",
			"paths":     []string{"a.go", "b.go"},
			"raw_paths": []any{"c.go", "", 42, "d.go"},
		},
	}
	if post.MetaInt64("int64_seq") != 7 || post.MetaInt64("int_seq") != 3 || post.MetaInt64("float_seq") != 9 || post.MetaInt64("missing") != 0 {
		t.Fatal("unexpected MetaInt64 result")
	}
	if post.MetaString("name") != "verifier-1" || post.MetaString("missing") != "" {
		t.Fatal("unexpected MetaString result")
	}
	if !slices.Equal(post.MetaStrings("paths"), []string{"a.go", "b.go"}) || !slices.Equal(post.MetaStrings("raw_paths"), []string{"c.go", "d.go"}) || post.MetaStrings("missing") != nil {
		t.Fatal("unexpected MetaStrings result")
	}
}
