package hubserver

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/failureattribution"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestNativeRoundVerdictComparesEvidenceAndCannotOverrideRefusal(t *testing.T) {
	t.Parallel()
	clock := &leaseTestClock{value: time.Date(2026, 11, 19, 21, 0, 0, 0, time.UTC)}
	f := newNativeFixture(t, newClockedPostgresNativeService(t, Config{Clock: clock.Now}), "", "Round verdicts")
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	issue := f.create(t, "Keep the same acceptance criterion across repairs")
	worker := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
	worker.enroll(t)
	lease := nativeAttemptFixtureLease(t, worker, issue, "round-owner")
	event := nativeStartedEvent(lease)
	path := f.base + "/work-items/" + string(issue.WorkItemID)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker.redemption.Credential, event), http.StatusOK)

	const criterion = "Complete the requested work."
	criteriaRev, err := progresscheck.CriteriaRevision([]string{criterion})
	if err != nil {
		t.Fatal(err)
	}
	tree := strings.Repeat("c", 40)
	input := progresscheck.Publication{
		Mutation:  tracker.Mutation{LeaseID: lease.ID, FencingToken: lease.FencingToken},
		AttemptID: event.Data.AttemptID, PolicyID: lease.PolicyID,
		RoundInput: progresscheck.RoundInput{Phase: "workspace_preparation", Action: "continue", NextPhase: "implement", CriteriaRevision: criteriaRev},
	}
	missingRev := input
	missingRev.RoundID, missingRev.IdempotencyKey, missingRev.CriteriaRevision = "missing-criteria-rev", "missing-criteria-rev", ""
	requireNativeError(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, missingRev), http.StatusConflict, "criteria_revision_mismatch")
	legacyChecklistResp := performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, progresscheck.Publication{
		Mutation:  tracker.Mutation{IdempotencyKey: "legacy-checklist", LeaseID: lease.ID, FencingToken: lease.FencingToken},
		AttemptID: event.Data.AttemptID, PolicyID: lease.PolicyID,
		Checklist: []byte(`{"revision":"rev-legacy","policy_id":"` + lease.PolicyID + `"}`),
	})
	requireNativeStatus(t, legacyChecklistResp, http.StatusOK)
	var echoed tracker.ExecutionChecklist
	decodeHubResponse(t, legacyChecklistResp, &echoed)
	if echoed.AttemptID != event.Data.AttemptID || echoed.PolicyID != lease.PolicyID || echoed.Revision != "rev-legacy" || echoed.FrozenAt.IsZero() {
		t.Fatalf("legacy checklist echo = %+v", echoed)
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, path+"/progress?checklist_attempt="+event.Data.AttemptID, worker.redemption.Credential, nil), http.StatusOK)
	first := input
	first.RoundID, first.IdempotencyKey = "setup before source", "setup before source"
	setup := performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, first)
	requireNativeStatus(t, setup, http.StatusOK)

	previous := first.RoundID
	for _, round := range []struct {
		key          string
		head         string
		action       string
		command      *int
		verified     bool
		staleSource  bool
		editCriteria bool
		gap          int
		forged       bool
		truncated    bool
		gateOnly     string
		learning     bool
		circling     bool
		signature    string
		advanced     bool
		regressed    bool
		want         int
	}{
		{key: "forged criterion", head: strings.Repeat("b", 40), action: "continue", forged: true, want: http.StatusOK},
		{key: "first verified criterion", head: strings.Repeat("f", 40), action: "continue", command: new(0), advanced: true, verified: true, want: http.StatusOK},
		{key: "initial", head: strings.Repeat("a", 40), action: "continue", command: new(1), regressed: true, want: http.StatusOK},
		{key: "different commit same refusal", head: strings.Repeat("b", 40), action: "continue", command: new(1), circling: true, want: http.StatusOK},
		{key: "alternate refusal", head: strings.Repeat("f", 40), action: "continue", command: new(1), signature: "test:TestOther", want: http.StatusOK},
		{key: "first refusal returns", head: strings.Repeat("1", 40), action: "continue", command: new(1), circling: true, want: http.StatusOK},
		{key: "truncated repeat is unknown", head: strings.Repeat("2", 40), action: "continue", command: new(1), truncated: true, want: http.StatusOK},
		{key: "same refusal with diagnostic learning", head: strings.Repeat("3", 40), action: "continue", command: new(1), learning: true, want: http.StatusOK},
		{key: "host proof without criterion assertion", head: strings.Repeat("4", 40), action: "continue", command: new(1), gateOnly: "TestOutput failed at 2026-11-19T04:15:00Z", learning: true, want: http.StatusOK},
		{key: "same verified assertion with new timestamp", head: strings.Repeat("5", 40), action: "continue", command: new(1), gateOnly: "TestOutput failed at 2026-11-19T04:16:00Z", circling: true, want: http.StatusOK},
		{key: "unsupported completion", head: strings.Repeat("b", 40), action: "done", want: http.StatusUnprocessableEntity},
		{key: "verified advancement", head: strings.Repeat("d", 40), action: "continue", command: new(0), advanced: true, verified: true, want: http.StatusOK},
		{key: "diagnostic without criterion receipts", head: strings.Repeat("d", 40), action: "continue", want: http.StatusOK},
		{key: "verified regression", head: strings.Repeat("e", 40), action: "continue", command: new(1), regressed: true, want: http.StatusOK},
		{key: "repaired criterion", head: strings.Repeat("d", 40), action: "continue", command: new(0), advanced: true, verified: true, want: http.StatusOK},
		{key: "unchanged verified criterion", head: strings.Repeat("d", 40), action: "continue", command: new(0), verified: true, want: http.StatusOK},
		{key: "old receipt on changed source", head: strings.Repeat("e", 40), action: "continue", staleSource: true, want: http.StatusOK},
		{key: "bounded history", head: strings.Repeat("e", 40), action: "continue", command: new(1), gap: 32, want: http.StatusOK},
		{key: "repair before criteria edit", head: strings.Repeat("d", 40), action: "continue", command: new(0), advanced: true, verified: true, want: http.StatusOK},
		{key: "changed acceptance criteria", head: strings.Repeat("e", 40), action: "continue", command: new(1), editCriteria: true, want: http.StatusOK},
		{key: "verify revised criteria", head: strings.Repeat("d", 40), action: "continue", command: new(0), advanced: true, verified: true, want: http.StatusOK},
		{key: "real question", head: strings.Repeat("e", 40), action: "human_action", want: http.StatusOK},
		{key: "machine park", head: strings.Repeat("e", 40), action: "park", want: http.StatusUnprocessableEntity},
	} {
		for i := range round.gap {
			diagnostic := first
			diagnostic.RoundID = fmt.Sprintf("%s diagnostic %d", round.key, i)
			diagnostic.IdempotencyKey = diagnostic.RoundID
			response := performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, diagnostic)
			requireNativeStatus(t, response, http.StatusOK)
			previous = diagnostic.RoundID
		}
		if round.editCriteria {
			current := readWorkItem(t, f, issue.WorkItemID, "")
			body := strings.Replace(current.Body, criterion, criterion+"\n- Preserve the existing behavior.", 1)
			if body == current.Body {
				t.Fatal("acceptance criterion was not present in the issue body")
			}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPatch, path, testHubAdminToken, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "change criteria"}, ExpectedRevision: current.Revision, Body: &body}), http.StatusOK)
			stale := input
			stale.RoundID, stale.IdempotencyKey = "stale-after-edit", "stale-after-edit"
			requireNativeError(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, stale), http.StatusConflict, "criteria_revision_mismatch")
			updatedRev, revErr := progresscheck.CriteriaRevision([]string{criterion, "Preserve the existing behavior."})
			if revErr != nil {
				t.Fatal(revErr)
			}
			input.CriteriaRevision = updatedRev
		}
		input.RoundID, input.IdempotencyKey = round.key, round.key
		input.Phase, input.HeadSHA, input.TreeSHA = "project_gate", round.head, tree
		input.Action, input.NextPhase, input.HumanAction = round.action, "implement", ""
		input.FailureSignature = round.signature
		if input.FailureSignature == "" {
			input.FailureSignature = "test:TestAcceptance"
		}
		input.Criteria = []gate.CriterionEvidence{{Criterion: criterion, Kind: gate.EvidenceNotVerified, Reference: "TestAcceptance failed"}}
		if round.forged {
			input.Criteria[0] = gate.CriterionEvidence{Criterion: criterion, Kind: gate.EvidenceReceipt, Reference: "TestAcceptance", Behavior: "The requested output matches", ReceiptIDs: []string{"fabricated"}, HeadSHA: round.head, TreeSHA: tree}
		}
		if round.staleSource {
			validation := event.Data.Runtime.Validation
			input.Criteria[0] = gate.CriterionEvidence{Criterion: criterion, Kind: gate.EvidenceReceipt, Reference: validation.Command, Behavior: "The requested output matches", ReceiptIDs: []string{validation.ReceiptID}, HeadSHA: validation.HeadSHA, TreeSHA: validation.TreeSHA}
		}
		if round.command != nil {
			event.Type = "run.observed"
			event.Data.Sequence++
			event.IdempotencyKey = "observe " + round.key
			validation := &gate.CommandResult{ReceiptID: "receipt_" + strings.Repeat(round.head[:1], 32), Stage: gate.StageSourceFinalization, Command: "go test -run TestAcceptance ./example", HeadSHA: round.head, TreeSHA: tree, ExitCode: *round.command, DurationNS: 1}
			validation.OutputTruncated = round.truncated
			if round.learning || round.gateOnly != "" {
				validation.FinishedAt = clock.Now()
				validation.StartedAt = validation.FinishedAt.Add(-time.Microsecond)
				validation.DurationNS = int64(time.Microsecond)
				validation.ReceiptID = ""
				validation.ReceiptID = validation.PipelineTiming("finalization").ReceiptID
				diagnostic := "TestAcceptance failed"
				if round.gateOnly != "" {
					diagnostic = round.gateOnly
				}
				validation.Output = diagnostic
				validation.Findings = []gate.Finding{{CheckCommand: validation.Command, CheckDiagnostic: diagnostic}}
				validation.BaseReproduction = &failureattribution.Observation{Command: validation.Command, HeadSHA: strings.Repeat("9", 40), ExitCode: 1, Output: diagnostic, Complete: true}
			}
			event.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: clock.Now(), Validation: validation}
			requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker.redemption.Credential, event), http.StatusOK)
			input.Criteria[0].ReceiptIDs = []string{validation.ReceiptID}
			if *round.command == 0 {
				input.FailureSignature = ""
				input.Criteria[0] = gate.CriterionEvidence{Criterion: criterion, Kind: gate.EvidenceReceipt, Reference: validation.Command, Behavior: "The requested output matches", ReceiptIDs: []string{validation.ReceiptID}, HeadSHA: round.head, TreeSHA: tree}
			}
		}
		if round.gateOnly != "" {
			input.Criteria = nil
		}
		if round.action != "continue" {
			input.NextPhase = ""
		}
		if round.action == "human_action" {
			input.HumanAction = "Which external provider may this project use?"
		}
		response := performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, input)
		requireNativeStatus(t, response, round.want)
		if round.want == http.StatusOK {
			var receipt progresscheck.RoundVerdict
			decodeHubResponse(t, response, &receipt)
			if receipt.RoundID != round.key || receipt.PreviousRoundID != previous || receipt.Advanced != round.advanced ||
				receipt.Regressed != round.regressed || receipt.NextPhase != input.NextPhase ||
				receipt.HumanAction != input.HumanAction || receipt.FencingToken != lease.FencingToken ||
				(len(receipt.VerifiedCriteria) != 0) != round.verified ||
				receipt.CirclingCandidate != round.circling || (receipt.DiagnosticReceipt != "") != round.learning {
				t.Errorf("round %q returned %+v", round.key, receipt)
			}
			previous = receipt.RoundID
		}
	}
	checkLatest := func(credential, itemPath, want string) {
		t.Helper()
		latest := performHubAPIRequest(t, f.service, http.MethodGet, itemPath+"/progress?round=latest", credential, nil)
		requireNativeStatus(t, latest, http.StatusOK)
		var receipt progresscheck.RoundVerdict
		decodeHubResponse(t, latest, &receipt)
		if receipt.RoundID != want {
			t.Fatalf("latest round = %q, want %q", receipt.RoundID, want)
		}
	}

	retry := performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, first)
	requireNativeStatus(t, retry, http.StatusOK)
	if retry.Body.String() != setup.Body.String() {
		t.Fatal("retry after a lost response returned a different verdict")
	}
	conflict := first
	conflict.Reason = "different model decision"
	requireNativeError(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, conflict), http.StatusConflict, "idempotency_conflict")
	checkLatest(worker.redemption.Credential, path, previous)
	if item := readWorkItem(t, f, issue.WorkItemID, ""); item.State != issue.State {
		t.Fatalf("verdict changed workflow from %s to %s", issue.State, item.State)
	}

	clock.Advance(time.Hour)
	requireNativeError(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, first), http.StatusConflict, "stale_execution")
	replacement := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Events, runnerauth.Collaborate)
	replacement.enroll(t)
	next := nativeAttemptFixtureLease(t, replacement, issue, "round-replacement")
	nextEvent := nativeStartedEvent(next)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", replacement.redemption.Credential, nextEvent), http.StatusOK)
	checkLatest(replacement.redemption.Credential, path, previous)
	replacementRound := first
	replacementRound.CriteriaRevision = input.CriteriaRevision
	replacementRound.RoundID, replacementRound.IdempotencyKey = "replacement round", "replacement round"
	replacementRound.AttemptID, replacementRound.LeaseID, replacementRound.FencingToken = nextEvent.Data.AttemptID, next.ID, next.FencingToken
	response := performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", replacement.redemption.Credential, replacementRound)
	requireNativeStatus(t, response, http.StatusOK)
	var carried progresscheck.RoundVerdict
	decodeHubResponse(t, response, &carried)
	if carried.PreviousRoundID != previous || len(carried.VerifiedCriteria) != 0 || carried.Advanced || carried.Regressed {
		t.Fatalf("replacement verdict lost previous round: %+v", carried)
	}

	nextEvent.Type = "run.observed"
	nextEvent.Data.Sequence++
	nextEvent.IdempotencyKey = "replacement failed criterion"
	nextEvent.Data.Runtime = &tracker.NativeRuntimeObservation{Phase: "implementation", HeartbeatAt: clock.Now(), Validation: &gate.CommandResult{ReceiptID: "receipt_" + strings.Repeat("e", 32), Stage: gate.StageSourceFinalization, Command: "go test -run TestAcceptance ./example", HeadSHA: strings.Repeat("e", 40), TreeSHA: tree, ExitCode: 1, DurationNS: 1}}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", replacement.redemption.Credential, nextEvent), http.StatusOK)
	replacementRound.RoundID, replacementRound.IdempotencyKey = "replacement regression", "replacement regression"
	replacementRound.HeadSHA, replacementRound.TreeSHA = strings.Repeat("e", 40), tree
	replacementRound.Criteria = []gate.CriterionEvidence{{Criterion: criterion, Kind: gate.EvidenceNotVerified, Reference: "TestAcceptance failed", ReceiptIDs: []string{nextEvent.Data.Runtime.Validation.ReceiptID}}}
	response = performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", replacement.redemption.Credential, replacementRound)
	requireNativeStatus(t, response, http.StatusOK)
	var regression progresscheck.RoundVerdict
	decodeHubResponse(t, response, &regression)
	if !regression.Regressed || regression.Advanced || len(regression.VerifiedCriteria) != 0 || len(regression.FailedCriteria) != 1 {
		t.Errorf("replacement lost comparison history or reused evidence: %+v", regression)
	}

	other := newNativeFixture(t, f.service, "org_first_second", "Other round project")
	f.service.localOrganization = string(other.project.OrganizationID)
	approveHubTestPolicy(t, other.service, other.base+"/policy", hubTestPolicy())
	otherWorker := prepareRunner(t, other, runnerauth.Read, runnerauth.Claim, runnerauth.Events, runnerauth.Collaborate)
	otherWorker.enroll(t)
	otherIssue := other.create(t, "Independent round")
	otherPath := other.base + "/work-items/" + string(otherIssue.WorkItemID)
	foreign := otherPath + "/progress?round=" + url.QueryEscape(previous)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodGet, foreign, otherWorker.redemption.Credential, nil), http.StatusNotFound)
	otherLease := nativeAttemptFixtureLease(t, otherWorker, otherIssue, "other-round")
	otherEvent := nativeStartedEvent(otherLease)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, otherPath+"/events", otherWorker.redemption.Credential, otherEvent), http.StatusOK)
	otherRound := first
	otherRound.AttemptID, otherRound.LeaseID, otherRound.FencingToken = otherEvent.Data.AttemptID, otherLease.ID, otherLease.FencingToken
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, otherPath+"/progress", otherWorker.redemption.Credential, otherRound), http.StatusOK)
	checkLatest(otherWorker.redemption.Credential, otherPath, first.RoundID)
	f.service.localOrganization = string(f.project.OrganizationID)
	checkLatest(replacement.redemption.Credential, path, replacementRound.RoundID)
}

func TestValidRoundPublicationRejectsBlocked(t *testing.T) {
	t.Parallel()
	base := progresscheck.Publication{
		Mutation:  tracker.Mutation{IdempotencyKey: "idem-1", LeaseID: "lease-1", FencingToken: 1},
		AttemptID: "att-1",
		PolicyID:  "pol-1",
		RoundInput: progresscheck.RoundInput{
			RoundID: "round-1",
			Phase:   "project_gate",
			Action:  progresscheck.RoundBlocked,
			Reason:  "Repeated excluded source path failure on unchanged tree.",
		},
	}
	if validRoundPublication(base) {
		t.Fatalf("expected validRoundPublication to reject blocked action")
	}
	withNext := base
	withNext.NextPhase = "implement"
	if validRoundPublication(withNext) {
		t.Fatalf("expected validRoundPublication to reject blocked action with next_phase")
	}
	withoutReason := base
	withoutReason.Reason = ""
	if validRoundPublication(withoutReason) {
		t.Fatalf("expected validRoundPublication to reject blocked action without reason")
	}
}

func TestNativeRoundVerdictLegacyBlockedReplayUpgradeBoundary(t *testing.T) {
	t.Parallel()
	clock := &leaseTestClock{value: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
	f := newNativeFixture(t, newClockedPostgresNativeService(t, Config{Clock: clock.Now}), "", "Blocked replay upgrade boundary")
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	issue := f.create(t, "Preserve authorized replay of historical blocked verdict")
	worker := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
	worker.enroll(t)
	path := f.base + "/work-items/" + string(issue.WorkItemID)

	lease := nativeAttemptFixtureLease(t, worker, issue, "legacy-blocked-replay")
	start := nativeStartedEvent(lease)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker.redemption.Credential, start), http.StatusOK)

	legacyInput := progresscheck.Publication{
		Mutation:  tracker.Mutation{IdempotencyKey: "legacy-idem-1", LeaseID: lease.ID, FencingToken: lease.FencingToken},
		AttemptID: start.Data.AttemptID,
		PolicyID:  lease.PolicyID,
		RoundInput: progresscheck.RoundInput{
			RoundID: "legacy-blocked-round",
			Phase:   "project_gate",
			Action:  progresscheck.RoundBlocked,
			Reason:  "Historical blocked verdict committed before upgrade.",
		},
	}
	legacyRecord := progresscheck.RoundVerdict{
		RoundInput:   legacyInput.RoundInput,
		LeaseID:      legacyInput.LeaseID,
		FencingToken: legacyInput.FencingToken,
		AttemptID:    legacyInput.AttemptID,
		PolicyID:     legacyInput.PolicyID,
		ObservedAt:   clock.Now(),
	}
	raw, err := json.Marshal(legacyRecord)
	if err != nil {
		t.Fatal(err)
	}
	hash, err := hubapi.CommandHash(legacyInput)
	if err != nil {
		t.Fatal(err)
	}
	owner := nativeRoundOwner{f.service, hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID}, issue.WorkItemID}
	ctx := f.service.runDetailContext(t.Context())
	receipt, err := eventstore.NewContent(f.service.runDetailStoreFor(ctx)).PrepareReceipt(ctx, eventstore.Receipt{
		OrganizationID: f.project.OrganizationID,
		ActorID:        nativeProgressReceiptActor,
		Operation:      owner.operation(),
		CommandKey:     legacyInput.RoundID,
		RequestHash:    hash,
		CreatedAt:      clock.Now(),
	}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(ctx, f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.PutReceipt(ctx, receipt)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	replayed := performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, legacyInput)
	requireNativeStatus(t, replayed, http.StatusOK)
	var got progresscheck.RoundVerdict
	if err := json.Unmarshal(replayed.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.RoundID != legacyInput.RoundID || got.Action != progresscheck.RoundBlocked || got.Reason != legacyInput.Reason {
		t.Fatalf("replayed verdict = %+v, want %+v", got, legacyRecord)
	}

	changedPayload := legacyInput
	changedPayload.Reason = "Mutated replay payload"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, changedPayload), http.StatusConflict)

	newBlocked := legacyInput
	newBlocked.RoundID = "new-blocked-round"
	newBlocked.IdempotencyKey = "new-blocked-idem"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, newBlocked), http.StatusUnprocessableEntity)
}

func TestNativeRoundVerdictDetectsRepeatedPreStartFailureAcrossClaims(t *testing.T) {
	t.Parallel()
	clock := &leaseTestClock{value: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
	f := newNativeFixture(t, newClockedPostgresNativeService(t, Config{Clock: clock.Now}), "", "Pre-start round loop")
	approveHubTestPolicy(t, f.service, f.base+"/policy", hubTestPolicy())
	issue := f.create(t, "Detect repeated pre-start setup refusal across claims")
	worker := prepareRunner(t, f, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate)
	worker.enroll(t)
	path := f.base + "/work-items/" + string(issue.WorkItemID)

	criteriaRev, err := progresscheck.CriteriaRevision([]string{"Complete the requested work."})
	if err != nil {
		t.Fatal(err)
	}
	lease1 := nativeAttemptFixtureLease(t, worker, issue, "prestart-1")
	event1 := nativeStartedEvent(lease1)
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker.redemption.Credential, event1), http.StatusOK)
	round1 := progresscheck.Publication{
		Mutation:  tracker.Mutation{IdempotencyKey: "prestart-round-1", LeaseID: lease1.ID, FencingToken: lease1.FencingToken},
		AttemptID: event1.Data.AttemptID, PolicyID: lease1.PolicyID,
		RoundInput: progresscheck.RoundInput{
			RoundID: "prestart-round-1", Phase: "workspace_preparation",
			Action: progresscheck.RoundContinue, NextPhase: "implement",
			FailureSignature: "pre_provider|lease_released|provider_capacity_unavailable",
			CriteriaRevision: criteriaRev,
		},
	}
	resp1 := performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, round1)
	requireNativeStatus(t, resp1, http.StatusOK)
	var v1 progresscheck.RoundVerdict
	decodeHubResponse(t, resp1, &v1)
	if v1.CirclingCandidate {
		t.Fatalf("first pre-start refusal should not be marked circling: %+v", v1)
	}

	clock.Advance(time.Hour)
	lease2 := nativeAttemptFixtureLease(t, worker, issue, "prestart-2")
	event2 := nativeStartedEvent(lease2)
	event2.IdempotencyKey = "prestart-start-2"
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, path+"/events", worker.redemption.Credential, event2), http.StatusOK)
	round2 := progresscheck.Publication{
		Mutation:  tracker.Mutation{IdempotencyKey: "prestart-round-2", LeaseID: lease2.ID, FencingToken: lease2.FencingToken},
		AttemptID: event2.Data.AttemptID, PolicyID: lease2.PolicyID,
		RoundInput: progresscheck.RoundInput{
			RoundID: "prestart-round-2", Phase: "workspace_preparation",
			Action: progresscheck.RoundContinue, NextPhase: "implement",
			FailureSignature: "pre_provider|lease_released|provider_capacity_unavailable",
			CriteriaRevision: criteriaRev,
		},
	}
	resp2 := performHubAPIRequest(t, f.service, http.MethodPost, path+"/progress", worker.redemption.Credential, round2)
	requireNativeStatus(t, resp2, http.StatusOK)
	var v2 progresscheck.RoundVerdict
	decodeHubResponse(t, resp2, &v2)
	if !v2.CirclingCandidate || v2.PreviousRoundID != v1.RoundID {
		t.Fatalf("second identical pre-start refusal across claims should mark circling: %+v", v2)
	}
}
