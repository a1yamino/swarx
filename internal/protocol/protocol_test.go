package protocol

import (
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

func TestEnumsValidationAndHelpers(t *testing.T) {
	for _, s := range TaskStatuses {
		if !s.Valid() {
			t.Fatalf("expected TaskStatus %q to be valid", s)
		}
	}
	if TaskStatus("unknown").Valid() {
		t.Fatal("expected unknown TaskStatus to be invalid")
	}
	if !TaskFailed.Terminal() || !TaskCancelled.Terminal() {
		t.Fatal("expected failed/cancelled to be terminal")
	}
	if TaskCompleted.Terminal() {
		t.Fatal("expected completed task status to be reopenable (non-terminal)")
	}
	if !TaskCompleted.Closed() || !TaskFailed.Closed() || !TaskCancelled.Closed() {
		t.Fatal("expected completed/failed/cancelled to be closed")
	}
	if TaskActive.Terminal() || TaskWaitingMerge.Terminal() || TaskWaitingConfirmation.Terminal() ||
		TaskActive.Closed() || TaskWaitingMerge.Closed() || TaskWaitingConfirmation.Closed() {
		t.Fatal("expected active/waiting task statuses not to be terminal or closed")
	}

	for _, s := range WorkerStatuses {
		if !s.Valid() {
			t.Fatalf("expected WorkerStatus %q to be valid", s)
		}
	}
	if WorkerStatus("bogus").Valid() {
		t.Fatal("expected bogus WorkerStatus to be invalid")
	}
	if !WorkerRunning.Active() || !WorkerStarting.Active() || WorkerIdle.Active() {
		t.Fatal("unexpected Active() behavior on WorkerStatus")
	}
	if !WorkerWaitingPermission.Blocked() || !WorkerWaitingClarification.Blocked() || WorkerRunning.Blocked() {
		t.Fatal("unexpected Blocked() behavior on WorkerStatus")
	}
	if !WorkerQuotaExhausted.Resumable() || !WorkerFailed.Resumable() || WorkerRunning.Resumable() {
		t.Fatal("unexpected Resumable() behavior on WorkerStatus")
	}

	for _, r := range WorkerRoles {
		if !r.Valid() {
			t.Fatalf("expected WorkerRole %q valid", r)
		}
	}
	if WorkerRole("manager").Valid() {
		t.Fatal("expected unknown WorkerRole invalid")
	}

	for _, k := range PostKinds {
		if !k.Valid() {
			t.Fatalf("expected PostKind %q valid", k)
		}
	}
	if PostKind("chat").Valid() {
		t.Fatal("expected unknown PostKind invalid")
	}

	for _, m := range ApprovalModes {
		if !m.Valid() {
			t.Fatalf("expected ApprovalMode %q valid", m)
		}
	}
	if ApprovalMode("yolo").Valid() {
		t.Fatal("expected unknown ApprovalMode invalid")
	}
	if ApprovalManual.LeadMayApprove() {
		t.Fatal("manual mode must not allow lead approval")
	}
	if !ApprovalLeadDelegated.LeadMayApprove() || !ApprovalAlwaysAllow.LeadMayApprove() {
		t.Fatal("lead_delegated and always_allow must report LeadMayApprove=true")
	}

	for _, v := range Verdicts {
		if !v.Valid() {
			t.Fatalf("expected Verdict %q valid", v)
		}
	}
	if Verdict("maybe").Valid() {
		t.Fatal("expected unknown Verdict invalid")
	}

	for _, d := range Decisions {
		if !d.Valid() {
			t.Fatalf("expected Decision %q valid", d)
		}
	}
	if DecisionPending.Resolved() || !DecisionAllow.Resolved() || !DecisionDeny.Resolved() {
		t.Fatal("unexpected Resolved() behavior on Decision")
	}

	for _, by := range DecidedBys {
		if !by.Valid() {
			t.Fatalf("expected DecidedBy %q valid", by)
		}
	}
	if DecidedBy("admin").Valid() {
		t.Fatal("expected unknown DecidedBy invalid")
	}

	for _, m := range WorktreeModes {
		if !m.Valid() {
			t.Fatalf("expected WorktreeMode %q valid", m)
		}
	}
	if WorktreeMode("always").Valid() {
		t.Fatal("expected unknown WorktreeMode invalid")
	}

	for _, et := range WaitEventTypes {
		if !et.Valid() {
			t.Fatalf("expected WaitEventType %q valid", et)
		}
	}
	if EventHeartbeat.NeedsLead() {
		t.Fatal("heartbeat must not require lead action")
	}
	if !EventPermissionRequested.NeedsLead() || !EventMergeConflict.NeedsLead() || !EventReadyForLead.NeedsLead() || !EventMonitorPing.NeedsLead() || !EventBoardMessage.NeedsLead() {
		t.Fatal("actionable WaitEventTypes must report NeedsLead=true")
	}

	for _, st := range StreamEventTypes {
		if !st.Valid() {
			t.Fatalf("expected StreamEventType %q valid", st)
		}
	}
	for _, ps := range PTYStatuses {
		if !ps.Valid() {
			t.Fatalf("expected PTYStatus %q valid", ps)
		}
	}
	for _, ft := range PTYFrameTypes {
		if !ft.Valid() {
			t.Fatalf("expected PTYFrameType %q valid", ft)
		}
	}
	if !VerifyPass.Valid() || !VerifyFail.Valid() || VerifyResult("skip").Valid() {
		t.Fatal("unexpected VerifyResult.Valid()")
	}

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

func TestEntitiesAndWaitEventJSONRoundTrip(t *testing.T) {
	now := time.Date(2026, 11, 20, 9, 0, 0, 0, time.UTC)
	resolved := now.Add(2 * time.Second)

	task := Task{
		ID:                 "task-1",
		WorkspaceID:        "ws-1",
		Title:              "Fix CSV export",
		Goal:               "Fix empty order newline and RFC 4180 escaping",
		Conventions:        []string{"keep public API unchanged"},
		AllowedProfiles:    []string{"self", "codex"},
		LeadAgent:          AgentAntigravity,
		LeadProfile:        "self",
		LeadApprovalMode:   ApprovalLeadDelegated,
		AllowLeadMerge:     true,
		Status:             TaskActive,
		ActiveWorktreeMode: WorktreeAuto,
		ReworkLimit:        DefaultReworkLimit,
		LeadWaitSeq:        5,
		CreatedAt:          now,
		UpdatedAt:          now,
	}

	b, err := json.Marshal(task)
	if err != nil {
		t.Fatalf("marshal task: %v", err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(b, &rawMap); err != nil {
		t.Fatalf("unmarshal task map: %v", err)
	}
	if rawMap["lead_approval_mode"] != "lead_delegated" {
		t.Fatalf("expected lead_approval_mode=lead_delegated, got %v", rawMap["lead_approval_mode"])
	}
	if rawMap["allow_lead_merge"] != true {
		t.Fatalf("expected allow_lead_merge=true, got %v", rawMap["allow_lead_merge"])
	}

	var decodedTask Task
	if err := json.Unmarshal(b, &decodedTask); err != nil {
		t.Fatalf("unmarshal task: %v", err)
	}
	if decodedTask.LeadApprovalMode != ApprovalLeadDelegated || !decodedTask.AllowLeadMerge || decodedTask.ReworkLimit != 3 || decodedTask.LeadWaitSeq != 5 {
		t.Fatalf("task round-trip mismatch: %+v", decodedTask)
	}

	worker := Worker{
		ID:               "w-1",
		TaskID:           task.ID,
		Name:             "fixer-1",
		Role:             RoleFixer,
		ProfileID:        "self",
		Driver:           AgentAntigravity,
		NativeSessionID:  "sess-abc",
		WorktreePath:     "/tmp/wt/fixer-1",
		BranchName:       "swarm/task-1/fixer-1",
		BaseSHA:          "1111111111111111111111111111111111111111",
		HeadSHA:          "2222222222222222222222222222222222222222",
		VerifiedSHA:      "2222222222222222222222222222222222222222",
		AssignedVerifier: "verifier-1",
		Status:           WorkerRunning,
		ReworkCount:      1,
		UpdatedAt:        now,
	}
	wb, err := json.Marshal(worker)
	if err != nil {
		t.Fatalf("marshal worker: %v", err)
	}
	var wMap map[string]any
	if err := json.Unmarshal(wb, &wMap); err != nil {
		t.Fatalf("unmarshal worker map: %v", err)
	}
	for _, field := range []string{"branch_name", "base_sha", "head_sha", "verified_sha", "assigned_verifier"} {
		if wMap[field] == "" || wMap[field] == nil {
			t.Fatalf("expected worker JSON field %q to be populated", field)
		}
	}

	perm := PermissionRequest{
		ID:            "perm-1",
		TaskID:        task.ID,
		WorkerID:      worker.ID,
		ToolName:      "shell",
		CommandOrPath: "git push origin main",
		RawParams:     json.RawMessage(`{"command":"git push origin main"}`),
		MatchedRule:   "baseline:git-push",
		Decision:      DecisionAllow,
		DecidedBy:     DecidedByAlwaysAllow,
		CreatedAt:     now,
		ResolvedAt:    &resolved,
	}

	ev := WaitEvent{
		Type:       EventPermissionRequested,
		TaskID:     task.ID,
		Seq:        7,
		Timestamp:  now,
		Summary:    "fixer-1 requested git push",
		WorkerID:   worker.ID,
		WorkerName: worker.Name,
		Permission: &perm,
	}
	eb, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal WaitEvent: %v", err)
	}
	var decodedEv WaitEvent
	if err := json.Unmarshal(eb, &decodedEv); err != nil {
		t.Fatalf("unmarshal WaitEvent: %v", err)
	}
	if decodedEv.Type != EventPermissionRequested || decodedEv.Permission == nil || decodedEv.Permission.DecidedBy != DecidedByAlwaysAllow {
		t.Fatalf("WaitEvent round-trip mismatch: %+v", decodedEv)
	}

	// Verify P0-1 & P0-2 DTO/type extensions round-trip cleanly.
	lastActAt := now.Add(5 * time.Second)
	worker.LastActivityAt = &lastActAt
	snap := TaskSnapshot{
		Task:      task,
		Workspace: Workspace{ID: "ws-1", RootPath: "/tmp/repo", CreatedAt: now},
		Workers:   []Worker{worker},
		MemberCursors: []MemberCursor{
			{TaskID: task.ID, MemberID: worker.Name, LastReadSeq: 4, LastProcessedSeq: 3, UpdatedAt: lastActAt},
		},
		WorkerStates: []WorkerRuntimeState{
			{
				WorkerID:       worker.ID,
				WorkerName:     worker.Name,
				LastActivityAt: &lastActAt,
				LastActivity: &WorkerActivityEvent{
					TaskID: task.ID, WorkerID: worker.ID, WorkerName: worker.Name,
					Kind: "tool_call", ToolName: "edit_file", Timestamp: lastActAt,
				},
				Cursor:               MemberCursor{TaskID: task.ID, MemberID: worker.Name, LastReadSeq: 4, LastProcessedSeq: 3, UpdatedAt: lastActAt},
				WaitingOn:            "verifier-1",
				UnverifiedSubmitSeq:  4,
				UnverifiedSubmitSHA:  "2222222222222222222222222222222222222222",
				AssignedVerifierName: "verifier-1",
			},
		},
		LatestBoardSeq: 4,
	}
	sb, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("marshal TaskSnapshot: %v", err)
	}
	var decodedSnap TaskSnapshot
	if err := json.Unmarshal(sb, &decodedSnap); err != nil {
		t.Fatalf("unmarshal TaskSnapshot: %v", err)
	}
	if len(decodedSnap.Workers) != 1 || decodedSnap.Workers[0].LastActivityAt == nil || !decodedSnap.Workers[0].LastActivityAt.Equal(lastActAt) {
		t.Fatalf("expected Worker.LastActivityAt round-trip, got %+v", decodedSnap.Workers)
	}
	if len(decodedSnap.MemberCursors) != 1 || len(decodedSnap.WorkerStates) != 1 ||
		decodedSnap.WorkerStates[0].UnverifiedSubmitSeq != 4 || decodedSnap.WorkerStates[0].WaitingOn != "verifier-1" {
		t.Fatalf("unexpected TaskSnapshot round-trip: %+v", decodedSnap)
	}

	subReq := SubmitVerifyRequest{
		WorkerID:       worker.ID,
		Summary:        "done",
		SamplePaths:    []string{"testdata/empty.csv"},
		VerifyCommands: []string{"go test ./..."},
	}
	repReq := ReportVerifyRequest{
		VerifierID:    "v-1",
		TargetID:      worker.ID,
		RefSHA:        "2222",
		Result:        VerifyPass,
		Summary:       "ok",
		SubmitPostSeq: 4,
	}
	subB, _ := json.Marshal(subReq)
	repB, _ := json.Marshal(repReq)
	var decSub SubmitVerifyRequest
	var decRep ReportVerifyRequest
	if err := json.Unmarshal(subB, &decSub); err != nil || len(decSub.SamplePaths) != 1 || len(decSub.VerifyCommands) != 1 {
		t.Fatalf("SubmitVerifyRequest round-trip failed: %+v (%v)", decSub, err)
	}
	if err := json.Unmarshal(repB, &decRep); err != nil || decRep.SubmitPostSeq != 4 {
		t.Fatalf("ReportVerifyRequest round-trip failed: %+v (%v)", decRep, err)
	}
}

func TestStructuredErrorSemantics(t *testing.T) {
	cause := errors.New("underlying git exit 1")
	err := WrapError(ErrMergeConflict, "conflict in exporter.go", cause).
		WithDetails(map[string]any{"files": []string{"exporter.go"}}).
		WithRetryable(false)

	if !IsCode(err, ErrMergeConflict) {
		t.Fatal("expected IsCode(err, ErrMergeConflict) == true")
	}
	if IsCode(err, ErrNotFound) {
		t.Fatal("expected IsCode(err, ErrNotFound) == false")
	}
	if !errors.Is(err, cause) {
		t.Fatal("expected errors.Is(err, cause) == true")
	}
	if !errors.Is(err, NewError(ErrMergeConflict, "any message")) {
		t.Fatal("expected errors.Is to match *protocol.Error by Code")
	}
	if err.HTTPStatus() != http.StatusConflict {
		t.Fatalf("expected 409 Conflict, got %d", err.HTTPStatus())
	}
	if CodeOf(errors.New("plain")) != ErrInternal {
		t.Fatal("expected plain error to map to ErrInternal")
	}
	if CodeOf(nil) != "" {
		t.Fatal("expected nil error to have empty code")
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
