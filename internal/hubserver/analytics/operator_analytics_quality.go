package analytics

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) ReadLandingPopulation(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow, name string, reopened []tracker.NativeWorkItemID, escaped []string) (LandingPopulation, error) {
	out := LandingPopulation{Items: []reportdata.NativeAnalyticsLanding{}}
	after, cursor, key, err := s.FactSeek(ctx, scope, w, name)
	if err != nil {
		return out, err
	}
	defer clear(key)
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return out, hubapi.NativeWorkItemStorageUnavailable()
	}
	var page eventstore.AnalyticsLandingPage
	err = repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		principal, err := s.SnapshotPrincipal(ctx, r, scope)
		if err != nil {
			return err
		}
		owner, ok := r.(eventstore.AnalyticsLandingReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		page, err = owner.ReadAnalyticsLandingPage(ctx, eventstore.AnalyticsLandingQuery{ProjectID: scope.Project, Principal: principal, From: w.From, To: w.To, Limit: reportdata.MaxAnalyticsPopulation, AllVersions: name == "quality_landings", After: after.Landing, ReopenedItems: reopened, EscapedVersions: escaped})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Partial, out.HistoryUnknown = page.Partial, page.HistoryUnknown
	content := eventstore.NewContent(s.deps.RunDetailStoreFor(ctx))
	for _, row := range page.Items {
		if row.OrganizationID != scope.Organization || row.ProjectID != scope.Project {
			return out, artifact.ErrIntegrity
		}
		if !CohortAllows(ctx, row.WorkItemID) {
			continue
		}
		value, err := content.VersionLanding(ctx, row)
		if err != nil {
			return out, err
		}
		if name == "landings" {
			value.Quality = nil
		}
		out.Items = append(out.Items, reportdata.NativeAnalyticsLanding{ChangeID: row.ChangeID, WorkItemID: row.WorkItemID, Landing: value})
	}
	if page.Next.ChangeID != "" {
		if len(key) == 0 {
			out.Partial = true
			out.ContinuationUnavailable = true
		} else {
			token, err := s.EncodeFactCursor(cursor, key, FactCursor{Landing: page.Next}, name)
			if err != nil {
				return out, err
			}
			if paging := PagingFromContext(ctx); paging != nil {
				paging.Next[name] = token
			}
		}
	}
	return out, nil
}

func (s *Service) ReadQualityInputs(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow) (reportdata.AnalyticsQualityInputs, error) {
	out := reportdata.AnalyticsQualityInputs{Landings: []reportdata.NativeAnalyticsLanding{}, Events: []reportdata.QualityHistoryEvent{}, Discussions: []reportdata.QualityDiscussion{}}
	ctx, _, err := PagingContext(ctx, "")
	if err != nil {
		return out, err
	}
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return out, hubapi.NativeWorkItemStorageUnavailable()
	}
	after, eventCursor, eventKey, err := s.FactSeek(ctx, scope, w, "quality_events")
	if err != nil {
		return out, err
	}
	defer clear(eventKey)
	evidenceAfter, evidenceCursor, evidenceKey, err := s.FactSeek(ctx, scope, w, "quality_evidence")
	if err != nil {
		return out, err
	}
	defer clear(evidenceKey)
	var workflow eventstore.AnalyticsWorkflowPage
	var evidence eventstore.AnalyticsEvidencePage
	err = repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		principal, err := s.SnapshotPrincipal(ctx, r, scope)
		if err != nil {
			return err
		}
		workflowOwner, ok := r.(eventstore.AnalyticsWorkflowReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		evidenceOwner, ok := r.(eventstore.AnalyticsEvidenceReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		workflow, err = workflowOwner.ReadAnalyticsWorkflowPage(ctx, eventstore.AnalyticsWorkflowQuery{ProjectID: scope.Project, Principal: principal, From: w.From, To: w.To, Limit: reportdata.MaxAnalyticsPopulation, After: after.Workflow})
		if err != nil {
			return err
		}
		evidence, err = evidenceOwner.ReadAnalyticsEvidencePage(ctx, eventstore.AnalyticsEvidenceQuery{ProjectID: scope.Project, Principal: principal, From: w.From, To: w.To, Limit: reportdata.MaxAnalyticsPopulation, After: evidenceAfter.Evidence})
		return err
	})
	if err != nil {
		return out, err
	}
	out.Partial = workflow.Partial || evidence.Partial
	content := eventstore.NewContent(s.deps.RunDetailStoreFor(ctx))
	reopened := []tracker.NativeWorkItemID{}
	seenReopened := map[tracker.NativeWorkItemID]bool{}
	escaped := []string{}
	seenEscaped := map[string]bool{}
	for _, row := range workflow.Items {
		if row.Event.OrganizationID != scope.Organization || row.Event.ProjectID != scope.Project {
			return out, artifact.ErrIntegrity
		}
		if !CohortAllows(ctx, row.Event.WorkItemID) {
			continue
		}
		value, err := content.Event(ctx, row.Event)
		if err != nil {
			return out, err
		}
		out.Events = append(out.Events, reportdata.QualityHistoryEvent{ID: value.ID, Item: string(value.AggregateID), Kind: value.Type, ToTerminal: row.ToTerminal, At: value.RecordedAt, Data: value.Data})
		if strings.EqualFold(value.Data.FromState, "Done") && !seenReopened[value.AggregateID] {
			seenReopened[value.AggregateID] = true
			reopened = append(reopened, value.AggregateID)
		}
	}
	for _, row := range evidence.Items {
		if row.Evidence.OrganizationID != scope.Organization {
			return out, artifact.ErrIntegrity
		}
		if !CohortAllows(ctx, row.WorkItemID) {
			continue
		}
		raw, err := content.Evidence(ctx, row.Evidence)
		if err != nil {
			return out, err
		}
		if row.Evidence.Kind == "review" {
			review, err := eventstore.DecodeChangeReview(row.Evidence, raw)
			if err != nil {
				return out, err
			}
			out.Events = append(out.Events, reportdata.QualityHistoryEvent{ID: review.ID, Item: string(row.WorkItemID), Kind: "changes_requested", VersionID: review.VersionID, At: review.CreatedAt})
		} else {
			var value tracker.ChangeDiscussion
			version := ""
			if row.Evidence.VersionID != nil {
				version = *row.Evidence.VersionID
			}
			if json.Unmarshal(raw, &value) != nil || value.ID == "" || value.VersionID != version || value.Actor.Kind != row.Evidence.ActorKind || value.Actor.PrincipalID != row.Evidence.ActorPrincipalID || !value.CreatedAt.UTC().Truncate(time.Microsecond).Equal(row.Evidence.CreatedAt.UTC().Truncate(time.Microsecond)) || value.Escape == nil || row.Escape == nil || value.Escape.OccurrenceID != row.Escape.OccurrenceID {
				return out, artifact.ErrIntegrity
			}
			value.Escape.Kind, value.Escape.Cause, value.Escape.ObservedAt, value.Escape.InstanceID, value.Escape.HumanOverride = row.Escape.Kind, row.Escape.Cause, row.Escape.ObservedAt, row.Escape.InstanceID, row.Escape.HumanOverride
			out.Discussions = append(out.Discussions, reportdata.QualityDiscussion{ChangeID: row.Evidence.ChangeID, ChangeDiscussion: value})
			identity := row.Evidence.ChangeID + "/" + value.VersionID
			if !seenEscaped[identity] {
				seenEscaped[identity] = true
				escaped = append(escaped, identity)
			}
		}
	}
	paging := PagingFromContext(ctx)
	if workflow.Next.ID != "" {
		if len(eventKey) == 0 {
			out.Partial = true
			out.Unavailable = append(out.Unavailable, "quality_events_continuation_requires_secret_keys")
		} else {
			token, err := s.EncodeFactCursor(eventCursor, eventKey, FactCursor{Workflow: workflow.Next}, "quality_events")
			if err != nil {
				return out, err
			}
			paging.Next["quality_events"] = token
		}
	}
	if evidence.Next.ChangeID != "" {
		if len(evidenceKey) == 0 {
			out.Partial = true
			out.Unavailable = append(out.Unavailable, "quality_evidence_continuation_requires_secret_keys")
		} else {
			token, err := s.EncodeFactCursor(evidenceCursor, evidenceKey, FactCursor{Evidence: evidence.Next}, "quality_evidence")
			if err != nil {
				return out, err
			}
			paging.Next["quality_evidence"] = token
		}
	}
	landings, err := s.ReadLandingPopulation(ctx, scope, w, "quality_landings", reopened, escaped)
	if err != nil {
		return out, err
	}
	out.Landings = landings.Items
	out.Partial = out.Partial || landings.Partial
	if landings.HistoryUnknown {
		out.Unavailable = append(out.Unavailable, "quality_landing_history_unavailable")
	}
	if landings.ContinuationUnavailable {
		out.Unavailable = append(out.Unavailable, "quality_landings_continuation_requires_secret_keys")
	}
	worked, partial, unavailable, err := s.ReadWorkedPopulation(ctx, scope, w)
	if err != nil {
		return out, err
	}
	out.Events = append(out.Events, worked...)
	out.Partial = out.Partial || partial
	out.Unavailable = append(out.Unavailable, unavailable...)
	return out, nil
}

func (s *Service) ReadWorkedPopulation(ctx context.Context, scope hubscope.NativeScope, w operatortool.AnalyticsWindow) ([]reportdata.QualityHistoryEvent, bool, []string, error) {
	out := []reportdata.QualityHistoryEvent{}
	unavailable := []string{}
	after, cursor, key, err := s.AttemptCursor(ctx, scope, w, "", "quality_worked")
	if err != nil {
		return out, false, nil, err
	}
	defer clear(key)
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return out, false, nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	var page reportstore.AnalyticsAttemptPage
	unknownEvents := map[string]eventstore.Event{}
	err = repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		principal, err := s.SnapshotPrincipal(ctx, r, scope)
		if err != nil {
			return err
		}
		owner, ok := r.(reportstore.AnalyticsAttemptReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		page, err = owner.ReadAnalyticsAttemptPage(ctx, reportstore.AnalyticsAttemptQuery{ProjectID: scope.Project, Principal: principal, RunnerIDs: CohortRunners(ctx), From: w.From, To: w.To, Limit: reportdata.MaxAnalyticsPopulation, After: after, StartedInWindow: true, OldestFirst: true})
		if err != nil {
			return err
		}
		unknown := []string{}
		for _, row := range page.Items {
			if CohortAllows(ctx, row.WorkItemID) && (row.Role == nil || *row.Role == "") {
				unknown = append(unknown, row.AttemptID)
			}
		}
		if len(unknown) == 0 {
			return nil
		}
		batch, ok := r.(eventstore.RunEventBatchReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		events, err := batch.LatestRunEvents(ctx, scope.Project, unknown)
		if err != nil {
			return err
		}
		for _, event := range events {
			if event.OrganizationID != scope.Organization || event.ProjectID != scope.Project || event.AttemptID == "" {
				return artifact.ErrIntegrity
			}
			if _, duplicate := unknownEvents[event.AttemptID]; duplicate {
				return artifact.ErrIntegrity
			}
			unknownEvents[event.AttemptID] = event
		}
		return nil
	})
	if err != nil {
		return out, false, nil, err
	}
	partial := page.Partial
	for _, row := range page.Items {
		if row.ProjectID != scope.Project {
			return out, false, nil, artifact.ErrIntegrity
		}
		if !CohortAllows(ctx, row.WorkItemID) {
			continue
		}
		role := hubapi.StringValue(row.Role)
		if role == "" {
			event, ok := unknownEvents[row.AttemptID]
			if !ok {
				partial = true
				unavailable = append(unavailable, "quality_worked_role_unavailable")
				continue
			}
			if event.WorkItemID != row.WorkItemID {
				return out, false, nil, artifact.ErrIntegrity
			}
			value, _, err := eventstore.NewContent(s.deps.RunDetailStoreFor(ctx)).AnalyticsEvent(ctx, event)
			if errors.Is(err, artifact.ErrMissing) {
				partial = true
				unavailable = append(unavailable, "quality_worked_role_unavailable")
				continue
			}
			if err != nil {
				return out, false, nil, err
			}
			if value.Data.Run == nil || value.Data.Run.AttemptID != row.AttemptID {
				return out, false, nil, artifact.ErrIntegrity
			}
			if value.Data.Run.Runtime != nil {
				role = value.Data.Run.Runtime.Identity.Role
			}
			if role == "" && value.Data.Run.Identity != nil {
				role = value.Data.Run.Identity.Role
			}
			if role == "" {
				partial = true
				unavailable = append(unavailable, "quality_worked_role_unavailable")
				continue
			}
		}
		if role == "code" || role == "rework" {
			out = append(out, reportdata.QualityHistoryEvent{Item: string(row.WorkItemID), Kind: "worked", At: row.StartedAt})
		}
	}
	if page.Next.ID != "" {
		if len(key) == 0 {
			partial = true
			unavailable = append(unavailable, "quality_worked_continuation_requires_secret_keys")
		} else {
			token, err := s.EncodeAttemptCursor(cursor, key, page.Next, "quality_worked")
			if err != nil {
				return out, false, nil, err
			}
			if paging := PagingFromContext(ctx); paging != nil {
				paging.Next["quality_worked"] = token
			}
		}
	}
	return out, partial, slices.Compact(unavailable), nil
}

func (s *Service) ReadQuality(ctx context.Context, scope hubscope.NativeScope, r operatortool.AnalyticsRequest, w operatortool.AnalyticsWindow) (reportdata.AnalyticsQuality, error) {
	inputs, err := s.ReadQualityInputs(ctx, scope, w)
	if err != nil {
		return reportdata.AnalyticsQuality{}, err
	}
	return reportdata.ProjectAnalyticsQualityInputs(inputs, r, w)
}
