package executionrecords_test

import (
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestLeaseStartRefusalTenantIsolationAndContract(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Template.Database(t)
	r, _ := pgstoretest.RepositoryFor(t, admin, pgstoretest.SmallPool())

	baseAt := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	leases := map[tracker.OrganizationID][]leasestore.Lease{}
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedLeaseFamily(t, r, org)
		first := pgstoretest.ClaimLease(t, r, org, pgstoretest.LeaseClaim(1))
		if err := r.WriteLeases(t.Context(), org, corestore.Serving, func(w leasestore.Writer) error {
			refusalWriter := w.(leasestore.StartRefusalWriter)
			hasAttempt, err := refusalWriter.HasAttemptForLease(t.Context(), first.LeaseID)
			if err != nil || hasAttempt {
				t.Fatalf("HasAttemptForLease before attempt = %t, %v", hasAttempt, err)
			}
			projectID := tracker.ProjectID("prj_example")
			if first.ProjectID != nil {
				projectID = *first.ProjectID
			}
			receipt := leasestore.StartRefusalReceipt{
				OrganizationID: org,
				ProjectID:      projectID,
				LeaseID:        first.LeaseID,
				FencingToken:   first.FencingToken,
				IssueID:        first.IssueID,
				WorkItemID:     tracker.NativeWorkItemID("wi_first_" + string(org)),
				RunnerID:       "runner_" + string(org),
				Stage:          tracker.StartRefusalStageDispatch,
				Signature:      "memory_pressure_high",
				RefusedAt:      baseAt,
				EvidenceID:     tracker.StartRefusalEvidenceID(org, projectID, tracker.LeaseID(first.LeaseID), tracker.FencingToken(first.FencingToken)),
			}
			stored, dup, err := refusalWriter.RecordLeaseStartRefusal(t.Context(), receipt)
			if err != nil || dup || stored.LeaseID != first.LeaseID || stored.EvidenceID != receipt.EvidenceID {
				t.Fatalf("first insert = %+v dup=%t err=%v", stored, dup, err)
			}
			again, dup, err := refusalWriter.RecordLeaseStartRefusal(t.Context(), receipt)
			if err != nil || !dup || again.EvidenceID != stored.EvidenceID {
				t.Fatalf("duplicate insert = %+v dup=%t err=%v", again, dup, err)
			}
			conflict := receipt
			conflict.Signature = "worker_host_unavailable"
			if _, _, err := refusalWriter.RecordLeaseStartRefusal(t.Context(), conflict); !errors.Is(err, tracker.ErrStaleFencingToken) {
				t.Fatalf("conflicting insert error = %v, want ErrStaleFencingToken", err)
			}
			_, err = w.Release(t.Context(), pgstoretest.LeaseFence(first), "released")
			return err
		}); err != nil {
			t.Fatal(err)
		}

		secondClaim := pgstoretest.LeaseClaim(1)
		secondClaim.LeaseID, secondClaim.SessionID = "lease_second_"+string(org), "session_second_"+string(org)
		second := pgstoretest.ClaimLease(t, r, org, secondClaim)
		if err := r.WriteLeases(t.Context(), org, corestore.Serving, func(w leasestore.Writer) error {
			refusalWriter := w.(leasestore.StartRefusalWriter)
			projectID := tracker.ProjectID("prj_example")
			if second.ProjectID != nil {
				projectID = *second.ProjectID
			}
			receipt := leasestore.StartRefusalReceipt{
				OrganizationID: org,
				ProjectID:      projectID,
				LeaseID:        second.LeaseID,
				FencingToken:   second.FencingToken,
				IssueID:        second.IssueID,
				WorkItemID:     tracker.NativeWorkItemID("wi_first_" + string(org)),
				RunnerID:       "runner_" + string(org),
				Stage:          tracker.StartRefusalStageProviderStart,
				Signature:      "provider_capacity",
				RefusedAt:      baseAt.Add(time.Minute),
				EvidenceID:     tracker.StartRefusalEvidenceID(org, projectID, tracker.LeaseID(second.LeaseID), tracker.FencingToken(second.FencingToken)),
			}
			if _, dup, err := refusalWriter.RecordLeaseStartRefusal(t.Context(), receipt); err != nil || dup {
				t.Fatalf("second insert dup=%t err=%v", dup, err)
			}
			_, err := w.Release(t.Context(), pgstoretest.LeaseFence(second), "released")
			return err
		}); err != nil {
			t.Fatal(err)
		}

		thirdClaim := pgstoretest.LeaseClaim(1)
		thirdClaim.LeaseID, thirdClaim.SessionID = "lease_third_"+string(org), "session_third_"+string(org)
		third := pgstoretest.ClaimLease(t, r, org, thirdClaim)
		pgstoretest.RecordLeaseAttempt(t, r, org, pgstoretest.AttemptEvent(third))
		leases[org] = []leasestore.Lease{first, second, third}
	}

	// Verify ordering, bounded limit, HasAttemptForLease, and cross-tenant isolation.
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		other := tracker.OrganizationID("org_second")
		if org == "org_second" {
			other = "org_first"
		}
		if err := r.ReadLeases(t.Context(), org, corestore.Serving, func(rd leasestore.Reader) error {
			refusalReader := rd.(leasestore.StartRefusalReader)
			own := leases[org]
			projectID := tracker.ProjectID("prj_example")
			if own[0].ProjectID != nil {
				projectID = *own[0].ProjectID
			}
			list, err := refusalReader.ListWorkItemStartRefusals(t.Context(), projectID, own[0].IssueID, 10)
			if err != nil {
				return err
			}
			if len(list) != 2 || list[0].LeaseID != own[1].LeaseID || list[1].LeaseID != own[0].LeaseID {
				t.Fatalf("%s ordered refusals = %+v, want [%s, %s]", org, list, own[1].LeaseID, own[0].LeaseID)
			}
			limited, err := refusalReader.ListWorkItemStartRefusals(t.Context(), projectID, own[0].IssueID, 1)
			if err != nil || len(limited) != 1 || limited[0].LeaseID != own[1].LeaseID {
				t.Fatalf("%s limited refusals = %+v, %v", org, limited, err)
			}
			hasAttempt, err := refusalReader.HasAttemptForLease(t.Context(), own[2].LeaseID)
			if err != nil || !hasAttempt {
				t.Fatalf("%s HasAttemptForLease(started) = %t, %v", org, hasAttempt, err)
			}
			if got, err := refusalReader.LeaseStartRefusal(t.Context(), own[0].LeaseID); err != nil || got.OrganizationID != org || got.RunnerID != "runner_"+string(org) {
				t.Fatalf("%s read shared-id refusal = %+v, %v", org, got, err)
			}
			if _, err := refusalReader.LeaseStartRefusal(t.Context(), leases[other][1].LeaseID); !errors.Is(err, corestore.ErrNotFound) {
				t.Fatalf("%s read foreign tenant refusal err = %v, want ErrNotFound", org, err)
			}
			projectReader := rd.(leasestore.ProjectStartRefusalReader)
			windowAll, partial, err := projectReader.ListProjectStartRefusals(t.Context(), projectID, baseAt, baseAt.Add(2*time.Minute), 10)
			if err != nil || partial || len(windowAll) != 2 || windowAll[0].LeaseID != own[1].LeaseID || windowAll[1].LeaseID != own[0].LeaseID {
				t.Fatalf("%s project window refusals = %+v partial=%t err=%v", org, windowAll, partial, err)
			}
			windowHalfOpen, partial, err := projectReader.ListProjectStartRefusals(t.Context(), projectID, baseAt, baseAt.Add(time.Minute), 10)
			if err != nil || partial || len(windowHalfOpen) != 1 || windowHalfOpen[0].LeaseID != own[0].LeaseID {
				t.Fatalf("%s project half-open window refusals = %+v partial=%t err=%v", org, windowHalfOpen, partial, err)
			}
			windowPartial, partial, err := projectReader.ListProjectStartRefusals(t.Context(), projectID, baseAt, baseAt.Add(2*time.Minute), 1)
			if err != nil || !partial || len(windowPartial) != 1 || windowPartial[0].LeaseID != own[1].LeaseID {
				t.Fatalf("%s project partial window refusals = %+v partial=%t err=%v", org, windowPartial, partial, err)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
}
