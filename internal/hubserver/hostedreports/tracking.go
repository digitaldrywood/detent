package hostedreports

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/reportdata"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) ReportsTrackingIssues(ctx context.Context, scope hubscope.NativeScope, classes []reports.ReportClassTotal, failures []reports.NativeFailure) error {
	if len(failures) > reports.MaxAnalyticsPopulation {
		return hubapi.NativePublicInvalid("Report failure tracking population exceeds the read limit")
	}
	fingerprints := reports.ReportsTrackingFingerprints(failures)
	if len(fingerprints) == 0 {
		return nil
	}
	repository, ok := s.deps.Repository().(tenantstore.SnapshotRepository)
	if !ok {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	tracking := map[string]corestore.DoctorProposalIdentityResult{}
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.deps.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		keys := make([]string, 0, len(fingerprints))
		for fingerprint := range fingerprints {
			keys = append(keys, fingerprint)
		}
		slices.Sort(keys)
		for _, fingerprint := range keys {
			class := fingerprints[fingerprint]
			result, err := r.LookupDoctorProposalIdentity(ctx, corestore.DoctorProposalIdentitySelection{ProjectID: scope.Project, Identity: corestore.DoctorProposalIdentity{Kind: "fingerprint", Value: fingerprint}, OpenOnly: true, Earliest: true})
			if err != nil {
				return err
			}
			if result.WorkItemID == "" {
				continue
			}
			current, found := tracking[class]
			if !found || result.Number < current.Number || result.Number == current.Number && result.WorkItemID < current.WorkItemID {
				tracking[class] = result
			}
		}
		return nil
	})
	if err != nil {
		return err
	}
	for i := range classes {
		classes[i].TrackingWorkItemID = string(tracking[classes[i].Class].WorkItemID)
	}
	return nil
}

func (s *Service) populatePostgresReportTracking(ctx context.Context, credential hubapi.APICredential, projects []string, attempts []reportstore.AttemptFact, w operatortool.AnalyticsWindow, out *reports.HostedReportsReport) (bool, error) {
	selected := []reportstore.AttemptFact{}
	for _, attempt := range attempts {
		if attempt.Failed && !attempt.OutcomeAt.Before(w.From) && attempt.OutcomeAt.Before(w.To) {
			selected = append(selected, attempt)
		}
	}
	if len(selected) == 0 {
		return false, nil
	}
	slices.SortFunc(selected, func(a, b reportstore.AttemptFact) int {
		return cmp.Or(b.OutcomeAt.Compare(a.OutcomeAt), strings.Compare(a.AttemptID, b.AttemptID))
	})
	partial := len(selected) > reports.MaxAnalyticsPopulation
	selected = selected[:min(len(selected), reports.MaxAnalyticsPopulation)]
	events := make([]eventstore.Event, len(selected))
	organization := tracker.OrganizationID(s.deps.HostedOrganizationID())
	err := s.deps.Repository().ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		reader, ok := r.(eventstore.EventsByKeyReader)
		if !ok {
			return hubapi.NativeRunEventStorageUnavailable()
		}
		authorized := map[tracker.ProjectID]bool{}
		keys := make([]eventstore.EventKey, 0, len(selected))
		for _, attempt := range selected {
			if !authorized[attempt.ProjectID] {
				if !slices.Contains(projects, string(attempt.ProjectID)) {
					return hubapi.NativeNotFound()
				}
				if err := s.deps.AuthorizeAccessScope(ctx, r, hubscope.NativeScope{Organization: organization, Project: attempt.ProjectID, Credential: credential}, false); err != nil {
					return err
				}
				authorized[attempt.ProjectID] = true
			}
			if attempt.ProjectionKnown && attempt.EventID != "" {
				keys = append(keys, eventstore.EventKey{ProjectID: attempt.ProjectID, WorkItemID: attempt.WorkItemID, ID: attempt.EventID})
			}
		}
		found, err := reader.EventsByKey(ctx, keys)
		if err != nil {
			return err
		}
		for index, attempt := range selected {
			if !attempt.ProjectionKnown || attempt.EventID == "" {
				partial = true
				continue
			}
			event, ok := found[attempt.EventID]
			if !ok {
				partial = true
				continue
			}
			if event.AttemptID != attempt.AttemptID || event.ProjectID != attempt.ProjectID || event.WorkItemID != attempt.WorkItemID || event.OrganizationID != organization {
				return artifact.ErrIntegrity
			}
			events[index] = event
		}
		return nil
	})
	if err != nil {
		return false, fmt.Errorf("read tracking failure events: %w", err)
	}
	content := eventstore.NewContent(s.deps.RunDetailStore())
	values, readErrors := reportdata.ReadObjects(events, func(event eventstore.Event) (tracker.CollaborationEvent, error) {
		if event.ID == "" {
			return tracker.CollaborationEvent{}, artifact.ErrMissing
		}
		return content.Event(ctx, event)
	})
	failures := map[tracker.ProjectID][]reports.NativeFailure{}
	for index, value := range values {
		if err := readErrors[index]; errors.Is(err, fs.ErrNotExist) || errors.Is(err, artifact.ErrMissing) {
			partial = true
			continue
		} else if err != nil {
			return false, fmt.Errorf("read tracking failure object: %w", err)
		}
		attempt := selected[index]
		if value.Data.Run == nil || value.Data.Run.AttemptID != attempt.AttemptID || value.AggregateID != attempt.WorkItemID || value.ProjectID != attempt.ProjectID || value.OrganizationID != organization {
			return false, artifact.ErrIntegrity
		}
		example, class := reports.FailureFromAttempt(*value.Data.Run, attempt.Status)
		if example == "" || reports.ClassifyFailure(example).Name != attempt.FailureClass {
			partial = true
			continue
		}
		failures[attempt.ProjectID] = append(failures[attempt.ProjectID], reports.NativeFailure{AttemptID: attempt.AttemptID, WorkItem: string(attempt.WorkItemID), At: attempt.OutcomeAt, Example: example, Class: class})
	}
	for _, project := range projects {
		projectFailures := failures[tracker.ProjectID(project)]
		if len(projectFailures) == 0 {
			continue
		}
		classes := reports.ReportFailureClasses(projectFailures)
		if err := s.ReportsTrackingIssues(ctx, hubscope.NativeScope{Organization: organization, Project: tracker.ProjectID(project), Credential: credential}, classes, projectFailures); errors.Is(err, postgres.ErrDoctorProposalIdentitiesPending) {
			partial = true
			continue
		} else if err != nil {
			return false, err
		}
		for _, class := range classes {
			for i := range out.Failures {
				if out.Failures[i].Class == class.Class && out.Failures[i].TrackingWorkItemID == "" {
					out.Failures[i].TrackingWorkItemID = class.TrackingWorkItemID
				}
			}
		}
	}
	return partial, nil
}
