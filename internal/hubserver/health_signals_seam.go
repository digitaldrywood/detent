package hubserver

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthsignals"
	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type healthEvidence = healthsignals.Evidence
type healthFinding = healthsignals.Finding
type healthProject = healthsignals.Project
type healthRateAttempt = healthsignals.RateAttempt

const healthReopenWindow = healthsignals.ReopenWindow

func newHealthFinding(signal, class, kind, id, summary, action string, projects []string, evidence healthEvidence) healthFinding {
	return healthsignals.NewFinding(signal, class, kind, id, summary, action, projects, evidence)
}

func deadManFinding(now time.Time, p healthProject) (healthFinding, bool) {
	return healthsignals.DeadManFinding(now, p)
}

func healthScheduledHistory(history healthstore.ScheduledHistory) healthsignals.ScheduledValidation {
	return healthsignals.ScheduledHistory(history)
}

func healthResidenceTimeline(t analyticsResidenceTimeline) healthsignals.ResidenceTimeline {
	out := healthsignals.ResidenceTimeline{Issue: healthsignals.ResidenceIssue{ID: t.Issue.Id, Partial: t.Issue.Partial}, State: t.State, Entered: t.Entered, Done: t.Done}
	if t.Spans != nil {
		out.Spans = make([]healthsignals.ResidenceSpan, len(t.Spans))
		for i, s := range t.Spans {
			out.Spans[i] = healthsignals.ResidenceSpan{Lane: s.Lane, From: s.From, To: s.To}
		}
	}
	return out
}

func (s *Service) healthMaintainer() *healthsignals.Maintainer {
	var health healthsignals.HealthStore
	if s.database != nil && s.database.postgres != nil {
		health = s.database.postgres
	}
	return healthsignals.NewMaintainer(healthsignals.MaintenanceDeps{
		EvaluationDeps: healthsignals.EvaluationDeps{
			Health:             health,
			Details:            s.RunDetailStore,
			SlackWebhookSecret: slackWebhookSecret,
		},
		TenantRepository:       s.config.TenantRepository,
		DetailsFor:             s.runDetailStoreFor,
		Clock:                  s.config.Clock,
		Logger:                 s.config.Logger,
		ProcessSlackDelivery:   s.processSlackDelivery,
		RuntimeRunners:         runtimeRunnersFromSnapshot,
		ApplyHealthAttemptData: applyHealthAttemptData,
		BuildResidenceTimeline: func(issue healthsignals.ResidenceIssueInput, states map[string]tracker.NativeState, now time.Time) healthsignals.ResidenceTimeline {
			events := make([]analyticsResidenceEvent, len(issue.Events))
			for i, event := range issue.Events {
				events[i] = analyticsResidenceEvent{At: event.At, Kind: event.Kind, Data: event.Data}
			}
			timeline := healthResidenceTimeline(buildAnalyticsResidenceTimeline(analyticsResidenceIssue{Id: issue.ID, Created: issue.Created, Initial: issue.Initial, Partial: issue.Partial, Events: events}, states, now))
			timeline.Issue.HumanAssigned = issue.HumanAssigned
			return timeline
		},
		HydrateWorkItemRecord:   s.HydrateWorkItemRecord,
		ReadNativeClaimPlanRows: s.readNativeClaimPlanRows,
		EvaluateIssueContractWait: func(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.NativeClaimPlan, item corestore.WorkItem, now time.Time) (bool, string, error) {
			plans := []hubrecords.NativeClaimPlan{plan}
			if err := s.prepareNativeClaimLegacyAuditFacts(ctx, scope, plans); err != nil {
				return false, "", err
			}
			if err := s.prepareNativeClaimApprovals(ctx, scope, plans); err != nil {
				return false, "", err
			}
			value, err := s.hydrateNativeClaimPlan(ctx, scope, tracker.NativeClaim{PolicyID: plan.Policy.PolicyID, WorkItemID: item.NativeID}, now, plans[0], nil)
			if errors.Is(err, ErrNoClaimableWork) {
				return false, "", nil
			}
			if err != nil {
				return false, "", err
			}
			evaluation, err := nativeRuntimeIssueContractEvaluation(value)
			if err != nil {
				return false, "", err
			}
			return !evaluation.Allowed && evaluation.ReasonCode == "issue_contract_unsatisfied", evaluation.Reason, nil
		},
	})
}

func (s *Service) HealthPageMaintenanceFeature() hubmaintenance.Feature {
	return s.healthMaintainer().Feature()
}

func (s *Service) publishHealthEvaluation(ctx context.Context, organization tracker.OrganizationID, at time.Time, findings []healthFinding) error {
	return s.healthMaintainer().PublishEvaluation(ctx, organization, at, findings)
}

func (s *Service) readHealthProjectSource(ctx context.Context, organization tracker.OrganizationID, projectID tracker.ProjectID, runnerID string, now time.Time) (healthsignals.ProjectSource, error) {
	return s.healthMaintainer().ReadProjectSource(ctx, organization, projectID, runnerID, now)
}
