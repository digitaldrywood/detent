package billingrecords_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/reportrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPruneSupersededReportEventFacts(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	now := pgstoretest.HistoryAt()
	cutoff := now.Add(-time.Hour)

	type seededAttempt struct {
		attemptID       string
		firstEventID    string
		checkpointID    string
		landingObsID    string
		reworkObsID     string
		supersededIDs   []string
		outcomeEventID  string
		terminal        bool
		updatedAt       time.Time
		expectCompacted bool
	}

	seedTenant := func(org tracker.OrganizationID) []seededAttempt {
		t.Helper()
		pgstoretest.SeedLeaseFamily(t, repository, org)
		objects := eventstore.NewContent(pgstoretest.NewHistoryObjects())
		configs := []struct {
			name            string
			fencing         int64
			status          string
			updatedAt       time.Time
			usagePending    int64
			supersededCount int
			expectCompacted bool
		}{
			{name: "terminal_old", fencing: 1, status: "succeeded", updatedAt: cutoff.Add(-time.Minute), supersededCount: 5, expectCompacted: true},
			{name: "terminal_recent", fencing: 2, status: "succeeded", updatedAt: cutoff.Add(time.Minute), supersededCount: 3, expectCompacted: false},
			{name: "running_old", fencing: 3, status: "running", updatedAt: cutoff.Add(-2 * time.Hour), supersededCount: 3, expectCompacted: false},
			{name: "terminal_pending_usage", fencing: 4, status: "succeeded", updatedAt: cutoff.Add(-2 * time.Hour), usagePending: 1, supersededCount: 3, expectCompacted: false},
		}
		var seeded []seededAttempt
		var eventSeq int64
		for _, cfg := range configs {
			claim := pgstoretest.LeaseClaim(1)
			claim.SessionID = fmt.Sprintf("session_%s_%d", org, cfg.fencing)
			claim.LeaseID = fmt.Sprintf("lease_%s_%d", org, cfg.fencing)
			lease := pgstoretest.ClaimLease(t, repository, org, claim)
			var workItemID string
			if err := admin.QueryRowContext(ctx, `SELECT native_id FROM issues WHERE organization_id=$1 AND id=$2`, org, lease.IssueID).Scan(&workItemID); err != nil {
				t.Fatal(err)
			}
			attemptID := fmt.Sprintf("attempt_%s_%s", org, cfg.name)
			runID := fmt.Sprintf("run_%s_%s", org, cfg.name)
			payload, err := objects.PreparePayload(ctx, org, []byte(`{"attempt_id":"`+attemptID+`"}`))
			if err != nil {
				t.Fatal(err)
			}
			attemptEvent := pgstoretest.AttemptEvent(lease)
			attemptEvent.ID = attemptID
			attemptEvent.RunID = runID
			attemptEvent.PayloadObjectKey = payload.Key
			attemptEvent.PayloadReference = payload
			if err := repository.WriteTenant(ctx, org, corestore.Serving, func(w tenantstore.Writer) error {
				_, _, err := w.RecordAttemptEvent(ctx, attemptEvent)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.ExecContext(ctx, `UPDATE native_attempts SET status=$3, updated_at=$4, usage_pending_sequence=$5 WHERE organization_id=$1 AND id=$2`, org, attemptID, cfg.status, cfg.updatedAt, cfg.usagePending); err != nil {
				t.Fatal(err)
			}
			if _, err := admin.ExecContext(ctx, `UPDATE leases SET released_at=acquired_at WHERE organization_id=$1 AND lease_id=$2`, org, lease.LeaseID); err != nil {
				t.Fatal(err)
			}

			insertEvent := func(kind string, runSeq int64, landingReceipt bool, reworkClass string) string {
				eventSeq++
				id := fmt.Sprintf("evt_%s_%s_%d", org, cfg.name, eventSeq)
				key := "orgs/" + string(org) + "/blobs/sha256/aa/" + strings.Repeat("a", 64)
				if _, err := admin.ExecContext(ctx, `INSERT INTO collaboration_events(
					organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,
					run_id,attempt_id,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
					VALUES($1,$2,$3,$4,$5,$6,1,'runner','runner_1',$7,$8,$9,$10,$11,1,1)`,
					org, lease.ProjectID, workItemID, id, eventSeq, kind, runID, attemptID, cfg.updatedAt, key, strings.Repeat("a", 64),
				); err != nil {
					t.Fatal(err)
				}
				if _, err := admin.ExecContext(ctx, `INSERT INTO report_event_facts(
					organization_id,event_id,run_sequence,run_status,role,model,landing_receipt,rework_class)
					VALUES($1,$2,$3,$4,'code','test-model',$5,$6)`,
					org, id, runSeq, cfg.status, landingReceipt, reworkClass,
				); err != nil {
					t.Fatal(err)
				}
				return id
			}

			firstID := insertEvent("run.started", 1, false, "")
			checkpointID := insertEvent("run.checkpointed", 2, false, "")
			landingObsID := insertEvent("run.observed", 3, true, "")
			reworkObsID := insertEvent("run.observed", 4, false, "review")
			var supersededIDs []string
			runSeq := int64(5)
			for range cfg.supersededCount {
				supersededIDs = append(supersededIDs, insertEvent("run.observed", runSeq, false, ""))
				runSeq++
			}
			latestID := insertEvent("run.observed", runSeq, false, "")
			var outcomeID *string
			if cfg.status != "running" {
				runSeq++
				finishedID := insertEvent("run.finished", runSeq, false, "")
				latestID = finishedID
				outcomeID = &finishedID
			}
			if _, err := admin.ExecContext(ctx, `INSERT INTO report_attempt_facts(
				organization_id,attempt_id,first_event_id,latest_event_id,outcome_event_id)
				VALUES($1,$2,$3,$4,$5)`,
				org, attemptID, firstID, latestID, outcomeID,
			); err != nil {
				t.Fatal(err)
			}
			out := seededAttempt{
				attemptID:       attemptID,
				firstEventID:    firstID,
				checkpointID:    checkpointID,
				landingObsID:    landingObsID,
				reworkObsID:     reworkObsID,
				supersededIDs:   supersededIDs,
				terminal:        cfg.status != "running",
				updatedAt:       cfg.updatedAt,
				expectCompacted: cfg.expectCompacted,
			}
			if outcomeID != nil {
				out.outcomeEventID = *outcomeID
			} else {
				out.outcomeEventID = latestID
			}
			seeded = append(seeded, out)
		}
		return seeded
	}

	orgFirst := tracker.OrganizationID("org_compact_first")
	orgSecond := tracker.OrganizationID("org_compact_second")
	firstAttempts := seedTenant(orgFirst)
	secondAttempts := seedTenant(orgSecond)

	for _, invalid := range []struct {
		name         string
		cutoff       time.Time
		attemptLimit int
		eventLimit   int
	}{
		{name: "zero cutoff", attemptLimit: 10, eventLimit: 10},
		{name: "zero attempt limit", cutoff: cutoff, attemptLimit: 0, eventLimit: 10},
		{name: "excess attempt limit", cutoff: cutoff, attemptLimit: reportrecords.MaxCompactionAttemptBatch + 1, eventLimit: 10},
		{name: "zero event limit", cutoff: cutoff, attemptLimit: 10, eventLimit: 0},
		{name: "excess event limit", cutoff: cutoff, attemptLimit: 10, eventLimit: reportrecords.MaxCompactionEventBatch + 1},
	} {
		t.Run(invalid.name, func(t *testing.T) {
			err := repository.WriteTenant(ctx, orgFirst, corestore.Background, func(w tenantstore.Writer) error {
				_, err := w.(reportstore.EventFactCompactionWriter).PruneSupersededReportEventFacts(ctx, invalid.cutoff, invalid.attemptLimit, invalid.eventLimit)
				return err
			})
			if !errors.Is(err, corestore.ErrInvalidPage) {
				t.Fatalf("got %v, want %v", err, corestore.ErrInvalidPage)
			}
		})
	}

	var deleted int64
	if err := repository.WriteTenant(ctx, orgFirst, corestore.Background, func(w tenantstore.Writer) error {
		var err error
		deleted, err = w.(reportstore.EventFactCompactionWriter).PruneSupersededReportEventFacts(ctx, cutoff, 10, 3)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if deleted != 3 {
		t.Fatalf("first bounded pass deleted=%d, want 3", deleted)
	}

	var compacted bool
	if err := admin.QueryRowContext(ctx, `SELECT events_compacted FROM report_attempt_facts WHERE organization_id=$1 AND attempt_id=$2`, orgFirst, firstAttempts[0].attemptID).Scan(&compacted); err != nil {
		t.Fatal(err)
	}
	if compacted {
		t.Fatal("attempt marked compacted while superseded report_event_facts remained")
	}

	if err := repository.WriteTenant(ctx, orgFirst, corestore.Background, func(w tenantstore.Writer) error {
		var err error
		deleted, err = w.(reportstore.EventFactCompactionWriter).PruneSupersededReportEventFacts(ctx, cutoff, 10, 10)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if deleted != 3 {
		t.Fatalf("second pass deleted=%d, want 3 (2 remaining superseded + 1 pre-finish observed)", deleted)
	}

	if err := repository.WriteTenant(ctx, orgFirst, corestore.Background, func(w tenantstore.Writer) error {
		var err error
		deleted, err = w.(reportstore.EventFactCompactionWriter).PruneSupersededReportEventFacts(ctx, cutoff, 10, 10)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if deleted != 0 {
		t.Fatalf("idempotent pass deleted=%d, want 0", deleted)
	}

	assertFactExists := func(org tracker.OrganizationID, eventID string, wantFact bool) {
		t.Helper()
		var hasEvent, hasFact bool
		if err := admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM collaboration_events WHERE organization_id=$1 AND id=$2), EXISTS(SELECT 1 FROM report_event_facts WHERE organization_id=$1 AND event_id=$2)`, org, eventID).Scan(&hasEvent, &hasFact); err != nil {
			t.Fatal(err)
		}
		if !hasEvent {
			t.Fatalf("collaboration_events row %s/%s was deleted", org, eventID)
		}
		if hasFact != wantFact {
			t.Fatalf("report_event_facts %s/%s exists=%t, want %t", org, eventID, hasFact, wantFact)
		}
	}

	for _, a := range firstAttempts {
		assertFactExists(orgFirst, a.firstEventID, true)
		assertFactExists(orgFirst, a.checkpointID, true)
		assertFactExists(orgFirst, a.landingObsID, true)
		assertFactExists(orgFirst, a.reworkObsID, true)
		assertFactExists(orgFirst, a.outcomeEventID, true)
		for _, id := range a.supersededIDs {
			assertFactExists(orgFirst, id, !a.expectCompacted)
		}
		var isCompacted bool
		if err := admin.QueryRowContext(ctx, `SELECT events_compacted FROM report_attempt_facts WHERE organization_id=$1 AND attempt_id=$2`, orgFirst, a.attemptID).Scan(&isCompacted); err != nil {
			t.Fatal(err)
		}
		if isCompacted != a.expectCompacted {
			t.Fatalf("attempt %s events_compacted=%t, want %t", a.attemptID, isCompacted, a.expectCompacted)
		}
	}

	for _, id := range secondAttempts[0].supersededIDs {
		assertFactExists(orgSecond, id, true)
	}

	pendingAttempt := firstAttempts[3]
	if _, err := admin.ExecContext(ctx, `UPDATE native_attempts SET usage_pending_sequence=0 WHERE organization_id=$1 AND id=$2`, orgFirst, pendingAttempt.attemptID); err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(ctx, orgFirst, corestore.Background, func(w tenantstore.Writer) error {
		var err error
		deleted, err = w.(reportstore.EventFactCompactionWriter).PruneSupersededReportEventFacts(ctx, cutoff, 10, 10)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if deleted != 4 {
		t.Fatalf("after clearing usage_pending_sequence deleted=%d, want 4", deleted)
	}
	for _, id := range pendingAttempt.supersededIDs {
		assertFactExists(orgFirst, id, false)
	}
	assertFactExists(orgFirst, pendingAttempt.firstEventID, true)
	assertFactExists(orgFirst, pendingAttempt.outcomeEventID, true)
	var pendingCompacted bool
	if err := admin.QueryRowContext(ctx, `SELECT events_compacted FROM report_attempt_facts WHERE organization_id=$1 AND attempt_id=$2`, orgFirst, pendingAttempt.attemptID).Scan(&pendingCompacted); err != nil {
		t.Fatal(err)
	}
	if !pendingCompacted {
		t.Fatal("attempt was not marked compacted after usage_pending_sequence cleared")
	}
}

func TestPruneSupersededReportEventFactsUsesUncompactedIndex(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	repository, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())
	ctx := t.Context()
	org := tracker.OrganizationID("org_compact_plan")
	now := pgstoretest.HistoryAt()
	cutoff := now.Add(-time.Hour)

	pgstoretest.SeedLeaseFamily(t, repository, org)
	lease := pgstoretest.ClaimLease(t, repository, org, pgstoretest.LeaseClaim(1))
	var workItemID string
	if err := admin.QueryRowContext(ctx, `SELECT native_id FROM issues WHERE organization_id=$1 AND id=$2`, org, lease.IssueID).Scan(&workItemID); err != nil {
		t.Fatal(err)
	}
	key := "orgs/" + string(org) + "/blobs/sha256/aa/" + strings.Repeat("a", 64)
	if _, err := admin.ExecContext(ctx, `INSERT INTO leases(
		organization_id,lease_id,project_id,issue_id,fencing_token,machine_id,session_id,
		work_item_revision,acquired_at,renewed_at,expires_at,released_at)
		OVERRIDING SYSTEM VALUE
		SELECT $1,'plan_lease_'||n,$2,$3,100+n,$4,'plan_session_'||n,1,$5,$5,$6,$6
		FROM generate_series(1,2000) n`,
		org, lease.ProjectID, lease.IssueID, lease.MachineID, now.Add(-3*time.Hour), now.Add(-2*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO native_attempt_runs(organization_id,run_id,issue_id)
		SELECT $1,'run_'||n,$2 FROM generate_series(1,2000) n`,
		org, lease.IssueID,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO native_attempts(
		organization_id,id,project_id,issue_id,lease_id,fencing_token,run_id,sequence,status,
		work_item_revision,dispatch_generation,payload_object_key,started_at,updated_at)
		SELECT $1,'att_'||n,$2,$3,'plan_lease_'||n,100+n,'run_'||n,1,'succeeded',1,1,$4,$5,$6
		FROM generate_series(1,2000) n`,
		org, lease.ProjectID, lease.IssueID, key, now.Add(-2*time.Hour), now.Add(-2*time.Hour),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO collaboration_events(
		organization_id,project_id,work_item_id,id,sequence,type,schema_version,actor_kind,actor_principal_id,
		run_id,attempt_id,recorded_at,payload_object_key,payload_sha256,payload_bytes,payload_content_bytes)
		SELECT $1,$2,$3,'evt_'||n,n,'run.finished',1,'runner','runner_1','run_'||n,'att_'||n,$4,$5,$6,1,1
		FROM generate_series(1,2000) n`,
		org, lease.ProjectID, workItemID, now.Add(-2*time.Hour), key, strings.Repeat("a", 64),
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `INSERT INTO report_attempt_facts(
		organization_id,attempt_id,first_event_id,latest_event_id,outcome_event_id,events_compacted)
		SELECT $1,'att_'||n,'evt_'||n,'evt_'||n,'evt_'||n,n>10
		FROM generate_series(1,2000) n`,
		org,
	); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ExecContext(ctx, `ANALYZE report_attempt_facts, native_attempts, collaboration_events, report_event_facts`); err != nil {
		t.Fatal(err)
	}

	assertCompactionPlan(t, admin, org, "report_attempt_facts", "report_attempt_facts_uncompacted_idx",
		reportrecords.PruneSupersededReportEventFactsSQL, org, cutoff, 64, 500)
}

func assertCompactionPlan(t *testing.T, admin *sql.DB, org tracker.OrganizationID, table, wantIndex, query string, args ...any) {
	t.Helper()
	tx, err := admin.BeginTx(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(t.Context(), `SET LOCAL ROLE detent_runtime_v2`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.ExecContext(t.Context(), `SELECT set_config('detent.organization_id',$1,true)`, string(org)); err != nil {
		t.Fatal(err)
	}
	var raw string
	if err := tx.QueryRowContext(t.Context(), "EXPLAIN (FORMAT JSON) "+query, args...).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	var plans []struct {
		Plan map[string]any `json:"Plan"`
	}
	if err := json.Unmarshal([]byte(raw), &plans); err != nil || len(plans) == 0 {
		t.Fatalf("parse EXPLAIN JSON: %v (%s)", err, raw)
	}
	var found bool
	var walk func(map[string]any)
	walk = func(node map[string]any) {
		if rel, _ := node["Relation Name"].(string); rel == table {
			if idx, _ := node["Index Name"].(string); idx == wantIndex {
				found = true
			}
		}
		if children, ok := node["Plans"].([]any); ok {
			for _, child := range children {
				if m, ok := child.(map[string]any); ok {
					walk(m)
				}
			}
		}
	}
	walk(plans[0].Plan)
	if !found {
		t.Fatalf("plan did not use %s on %s:\n%s", wantIndex, table, raw)
	}
}
