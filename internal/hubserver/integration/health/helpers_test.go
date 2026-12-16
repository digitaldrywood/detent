package health_test

import (
	"bytes"
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/executionapi"
	"github.com/digitaldrywood/detent/internal/hubserver/healthsignals"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/operatorcommands"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func testHealthMaintainer(h *hubfixture.Hub) *healthsignals.Maintainer {
	return testHealthMaintainerWithSlack(h, nil)
}

func testHealthMaintainerWithSlack(h *hubfixture.Hub, processSlack func(context.Context, tracker.OrganizationID) (bool, error)) *healthsignals.Maintainer {
	return healthsignals.NewMaintainer(healthsignals.MaintenanceDeps{
		EvaluationDeps: healthsignals.EvaluationDeps{
			Health:             h.Repository,
			Details:            func() attachment.DetailStore { return h.Config.RunDetails },
			SlackWebhookSecret: operatorcommands.SlackWebhookSecret,
		},
		TenantRepository:     h.Repository,
		DetailsFor:           func(context.Context) attachment.DetailStore { return h.Config.RunDetails },
		Clock:                h.Config.Clock,
		ProcessSlackDelivery: processSlack,
		RuntimeRunners: func(snapshot runnerstore.RuntimeCapacitySnapshot, _ hubscope.NativeScope, now time.Time) []runnerauth.Runner {
			return runnerfleet.RuntimeRunnersFromSnapshot(func(tracker.MachineID, string, string) string { return "" }, snapshot, now)
		},
		ApplyHealthAttemptData: executionapi.ApplyHealthAttemptData,
		BuildResidenceTimeline: func(issue healthsignals.ResidenceIssueInput, states map[string]tracker.NativeState, now time.Time) healthsignals.ResidenceTimeline {
			events := make([]reports.AnalyticsResidenceEvent, len(issue.Events))
			for i, event := range issue.Events {
				events[i] = reports.AnalyticsResidenceEvent{At: event.At, Kind: event.Kind, Data: event.Data}
			}
			t := reports.BuildAnalyticsResidenceTimeline(reports.AnalyticsResidenceIssue{Id: issue.ID, Created: issue.Created, Initial: issue.Initial, Partial: issue.Partial, Events: events}, states, now)
			out := healthsignals.ResidenceTimeline{Issue: healthsignals.ResidenceIssue{ID: t.Issue.Id, Partial: t.Issue.Partial}, State: t.State, Entered: t.Entered, Done: t.Done}
			if t.Spans != nil {
				out.Spans = make([]healthsignals.ResidenceSpan, len(t.Spans))
				for i, s := range t.Spans {
					out.Spans[i] = healthsignals.ResidenceSpan{Lane: s.Lane, From: s.From, To: s.To}
				}
			}
			return out
		},
		HydrateWorkItemRecord: func(_ context.Context, item corestore.WorkItem, _ eventstore.CollaborationVersion) (tracker.NativeIssue, error) {
			state := ""
			if item.WorkflowStateName != nil {
				state = *item.WorkflowStateName
			}
			issue := tracker.NativeIssue{State: state}
			issue.WorkItemID = item.NativeID
			issue.ProjectID = item.ProjectID
			issue.OrganizationID = item.OrganizationID
			issue.Revision = tracker.Revision(item.Revision)
			return issue, nil
		},
		ReadNativeClaimPlanRows: func(_ context.Context, _ hubscope.NativeScope, _ tracker.NativeClaim, _ time.Time, _ tenantstore.Reader, _ *claimstore.Candidate, plan hubrecords.NativeClaimPlan) (hubrecords.NativeClaimPlan, error) {
			return plan, nil
		},
		EvaluateIssueContractWait: func(_ context.Context, _ hubscope.NativeScope, _ hubrecords.NativeClaimPlan, _ corestore.WorkItem, _ time.Time) (bool, string, error) {
			return false, "", nil
		},
	})
}

type countingDetails struct {
	mu       sync.Mutex
	data     map[string][]byte
	corrupt  map[string]bool
	uploads  int
	keyReads map[string]int
	fail     bool
}

func newCountingDetails() *countingDetails {
	return &countingDetails{data: map[string][]byte{}, corrupt: map[string]bool{}, keyReads: map[string]int{}}
}

func (d *countingDetails) StoreDetail(_ context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail {
		return attachment.ArchiveReference{}, errors.New("detail store unavailable")
	}
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return ref, err
	}
	d.data[ref.Key] = bytes.Clone(data)
	d.uploads++
	return ref, nil
}

func (d *countingDetails) ReadDetail(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.fail {
		return nil, errors.New("detail store unavailable")
	}
	d.keyReads[ref.Key]++
	if d.corrupt[ref.Key] {
		return nil, artifact.ErrIntegrity
	}
	data, ok := d.data[ref.Key]
	if !ok {
		return nil, artifact.ErrMissing
	}
	return bytes.Clone(data), nil
}

type pageObjectProbe struct {
	attachment.DetailStore
	t          *testing.T
	repository *postgres.Repository
	forbidden  bool
}

func (p *pageObjectProbe) ReadDetail(ctx context.Context, org string, ref attachment.ArchiveReference) ([]byte, error) {
	if p.forbidden {
		return nil, errors.New("page handler read object storage")
	}
	if p.repository.Stats().AcquiredConns() != 0 {
		p.t.Error("object read held a database connection")
	}
	return p.DetailStore.ReadDetail(ctx, org, ref)
}

type maintenanceTenantRegistry []hubmaintenance.Tenant

func (r maintenanceTenantRegistry) Page(_ context.Context, after string, limit int) ([]hubmaintenance.Tenant, error) {
	var page []hubmaintenance.Tenant
	for _, tenant := range r {
		if tenant.Organization > after && len(page) < limit {
			page = append(page, tenant)
		}
	}
	return page, nil
}
