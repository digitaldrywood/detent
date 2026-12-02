package changerules

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/reportstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func ValidateQualityBasis(snapshot *tracker.LandingQualitySnapshot, escape tracker.QualityEscape) error {
	if snapshot == nil {
		return hubapi.NativePublicInvalid("Landing contract snapshot unavailable; a human must classify historical evidence")
	}
	switch escape.Cause {
	case "validator_miss":
		for _, evidence := range snapshot.Evidence {
			if evidence.Criterion == escape.Criterion && (strings.Contains(evidence.Reference, escape.BasisQuote) || strings.Contains(evidence.Behavior, escape.BasisQuote)) {
				return nil
			}
		}
		return hubapi.NativePublicInvalid("Validator miss must name a covered criterion and quote its landing evidence")
	case "missing_criterion":
		if len(snapshot.Missing) > 0 || len(snapshot.Criteria) == 0 || escape.Criterion != "" {
			return hubapi.NativePublicInvalid("Missing criterion requires a complete contract and no covered criterion")
		}
	case "underspecified_issue":
		for _, section := range snapshot.Missing {
			if escape.BasisQuote == "Missing required section: "+section {
				return nil
			}
		}
	}
	if !strings.Contains(snapshot.IssueBody, escape.BasisQuote) {
		return hubapi.NativePublicInvalid("Classification must quote the frozen issue contract")
	}
	return nil
}

type tenantQualityWitness struct {
	item    corestore.WorkItem
	comment *corestore.Comment
	version eventstore.CollaborationVersion
}

type PreparedQualityEscape struct {
	landing   eventstore.VersionLanding
	previous  *eventstore.Evidence
	scheduled *tenantQualityWitness
	reopen    *eventstore.Event
}

func (s *QualityEscapes) PrepareQualityEscapeTenant(ctx context.Context, scope hubscope.NativeScope, change tracker.ChangeRequest, request tracker.DiscussChange, now time.Time) (*PreparedQualityEscape, bool, error) {
	escape := request.Escape
	if escape == nil {
		return nil, false, nil
	}
	if err := escape.Validate(); err != nil {
		return nil, false, hubapi.NativeInvalid(err.Error())
	}
	prepared := &PreparedQualityEscape{}
	repository, ok := s.deps.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return nil, false, hubapi.NativeWorkItemStorageUnavailable()
	}
	var previous eventstore.Evidence
	var project projectstore.Record
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.deps.AuthorizeAccessScope(ctx, r, scope, true); err != nil {
			return err
		}
		owner, ok := r.(eventstore.VersionLandingReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		prepared.landing, err = owner.VersionLanding(ctx, change.ID, request.VersionID)
		if errors.Is(err, corestore.ErrNotFound) {
			return hubapi.NativePublicInvalid("Escape must identify a landed version and an occurrence between landing and now")
		}
		if err != nil {
			return err
		}
		if prepared.landing.ProjectID != scope.Project || prepared.landing.WorkItemID != change.WorkItemID {
			return artifact.ErrIntegrity
		}
		occurrences, ok := r.(eventstore.QualityEscapeReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		previous, err = occurrences.QualityEscapeOccurrence(ctx, change.ID, request.VersionID, escape.OccurrenceID)
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if previous.ChangeID != "" {
			prepared.previous = &previous
		}
		if escape.Kind == "reopened" {
			event, err := r.RunEvent(ctx, scope.Project, change.WorkItemID, escape.OccurrenceID)
			if err != nil {
				if errors.Is(err, corestore.ErrNotFound) {
					return hubapi.NativePublicInvalid("Reopen occurrence must reference its recorded Done transition")
				}
				return err
			}
			prepared.reopen = &event
			project, err = r.ProjectRecord(ctx, scope.Project)
			return err
		}
		return nil
	})
	if err != nil {
		return nil, false, err
	}
	content := eventstore.NewContent(s.deps.RunDetailStoreFor(ctx))
	landing, err := content.VersionLanding(ctx, prepared.landing)
	if err != nil {
		return nil, false, err
	}
	if escape.ObservedAt.Before(landing.LandedAt) || escape.ObservedAt.After(now) {
		return nil, false, hubapi.NativePublicInvalid("Escape must identify a landed version and an occurrence between landing and now")
	}
	if escape.HumanOverride && (scope.Credential.SessionHash == "" || scope.Actor().Kind != "human") {
		return nil, false, hubapi.NativePublicInvalid("Human classification overrides require a human browser session")
	}
	if escape.Cause != "infrastructure" && !escape.HumanOverride {
		if err := ValidateQualityBasis(landing.Quality, *escape); err != nil {
			return nil, false, err
		}
	}
	if escape.Kind == "revert" && ((!changerequest.ValidHash(escape.OccurrenceID, 40) && !changerequest.ValidHash(escape.OccurrenceID, 64)) || !strings.Contains(escape.EvidenceQuote, landing.MergeSHA)) {
		return nil, false, hubapi.NativePublicInvalid("Revert occurrence must identify the revert commit and quote its reference to the landed commit")
	}
	if prepared.reopen != nil {
		event, err := content.Event(ctx, *prepared.reopen)
		if err != nil {
			return nil, false, err
		}
		valid := event.Type == "workflow.transitioned" && strings.EqualFold(event.Data.FromState, "Done") && event.RecordedAt.Equal(escape.ObservedAt)
		target := false
		for _, state := range project.States {
			if state.Name == event.Data.ToState && !state.Terminal {
				target = true
			}
		}
		if !valid || !target {
			return nil, false, hubapi.NativePublicInvalid("Reopen occurrence must reference its recorded Done transition")
		}
	}
	if prepared.previous != nil {
		raw, err := content.Evidence(ctx, *prepared.previous)
		if err != nil {
			return nil, false, err
		}
		var discussion tracker.ChangeDiscussion
		if json.Unmarshal(raw, &discussion) != nil || discussion.Escape == nil {
			return nil, false, artifact.ErrIntegrity
		}
		prior := discussion.Escape
		if prior.Kind != escape.Kind || !prior.ObservedAt.Equal(escape.ObservedAt) || prior.EvidenceReference != escape.EvidenceReference {
			return nil, false, hubapi.NativePublicInvalid("Escape occurrence identity cannot change")
		}
		if prior.HumanOverride && !escape.HumanOverride {
			return nil, false, hubapi.NativePublicInvalid("An agent assessment cannot replace a human override")
		}
	}
	if escape.Kind == "scheduled_failure" {
		witness, err := s.prepareScheduledQualityWitness(ctx, scope, *escape)
		if err != nil {
			return nil, false, err
		}
		prepared.scheduled = witness
	}
	return prepared, true, nil
}

func (s *QualityEscapes) prepareScheduledQualityWitness(ctx context.Context, scope hubscope.NativeScope, escape tracker.QualityEscape) (*tenantQualityWitness, error) {
	repository, ok := s.deps.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	candidates := []tenantQualityWitness{}
	clipped := false
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.deps.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		cursor := corestore.ScanCursor{}
		items := []corestore.WorkItem{}
		for len(items) < s.deps.PopulationLimit {
			page, err := r.ScanWorkItems(ctx, scope.Project, cursor, min(corestore.MaxPageSize, s.deps.PopulationLimit-len(items)))
			if err != nil {
				return err
			}
			items = append(items, page.Items...)
			if page.Next == (corestore.ScanCursor{}) {
				break
			}
			cursor = page.Next
			if len(items) == s.deps.PopulationLimit {
				clipped = true
			}
		}
		for _, item := range items {
			if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(item.ActorPrincipalID)}) {
				continue
			}
			candidates = append(candidates, tenantQualityWitness{item: item})
		}
		budget := s.deps.PopulationLimit - len(items)
		for _, item := range items {
			if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(item.ActorPrincipalID)}) {
				continue
			}
			cursor = corestore.ScanCursor{}
			for {
				if budget == 0 {
					clipped = true
					break
				}
				page, err := r.ScanComments(ctx, scope.Project, item.NativeID, cursor, min(corestore.MaxPageSize, budget))
				if err != nil {
					return err
				}
				budget -= len(page.Items)
				for _, comment := range page.Items {
					if comment.Deleted {
						continue
					}
					candidates = append(candidates, tenantQualityWitness{item: item, comment: new(comment)})
				}
				if page.Next == (corestore.ScanCursor{}) {
					break
				}
				cursor = page.Next
			}
		}
		owner, ok := r.(eventstore.CollaborationVersionsReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		for start := 0; start < len(candidates); start += corestore.MaxPageSize {
			end := min(len(candidates), start+corestore.MaxPageSize)
			keys := make([]eventstore.CollaborationVersionKey, 0, end-start)
			for _, candidate := range candidates[start:end] {
				key := eventstore.CollaborationVersionKey{RecordID: string(candidate.item.NativeID), Revision: candidate.item.Revision}
				if candidate.comment != nil {
					key.RecordID, key.Revision = candidate.comment.ID, candidate.comment.Revision
				}
				keys = append(keys, key)
			}
			versions, err := owner.CollaborationVersions(ctx, keys)
			if err != nil {
				return err
			}
			byKey := map[eventstore.CollaborationVersionKey]eventstore.CollaborationVersion{}
			for _, version := range versions {
				byKey[eventstore.CollaborationVersionKey{RecordID: version.RecordID, Revision: version.Revision}] = version
			}
			for index, key := range keys {
				version, ok := byKey[key]
				if !ok {
					return artifact.ErrIntegrity
				}
				candidates[start+index].version = version
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	for _, candidate := range candidates {
		var body string
		if candidate.comment == nil {
			issue, err := s.deps.HydrateCanonicalWorkItemRecord(ctx, candidate.item, candidate.version)
			if err != nil {
				return nil, err
			}
			body = issue.Body
		} else {
			comment, err := s.deps.HydrateCommentRecord(ctx, *candidate.comment, candidate.version)
			if err != nil {
				return nil, err
			}
			body = comment.Body
		}
		origin, ok := issueorigin.Parse(body)
		if !ok || origin.Kind != "doctor" || origin.Instance != "github-actions" || !strings.Contains(body, escape.EvidenceQuote) {
			continue
		}
		for _, scheduled := range gate.ParseScheduledEvidence(body) {
			if scheduled.OccurrenceKey == escape.OccurrenceID && scheduled.RunURL == escape.EvidenceReference && hubrecords.ScheduledRepairOriginMatches(origin.Source, scheduled) && scheduled.Conclusion == "failure" {
				return &candidate, nil
			}
		}
	}
	if clipped {
		return nil, reportstore.ErrPopulationExceeded
	}
	return nil, hubapi.NativePublicInvalid("Scheduled escape must quote an existing red scheduled-suite occurrence; candidate commits alone do not establish attribution")
}

func RecheckTenantQualityEscape(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, change tracker.ChangeRequest, escape tracker.QualityEscape, prepared *PreparedQualityEscape) error {
	owner, ok := w.(eventstore.VersionLandingReader)
	if !ok {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	landing, err := owner.VersionLanding(ctx, change.ID, prepared.landing.VersionID)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(landing, prepared.landing) {
		return corestore.ErrRevisionConflict
	}
	occurrences, ok := w.(eventstore.QualityEscapeReader)
	if !ok {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	previous, err := occurrences.QualityEscapeOccurrence(ctx, change.ID, prepared.landing.VersionID, escape.OccurrenceID)
	if prepared.previous == nil {
		if err == nil {
			return corestore.ErrRevisionConflict
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
	} else if err != nil {
		return err
	} else if !reflect.DeepEqual(previous, *prepared.previous) {
		return corestore.ErrRevisionConflict
	}
	if witness := prepared.scheduled; witness != nil {
		item, err := w.WorkItem(ctx, scope.Project, witness.item.NativeID)
		if err != nil {
			return err
		}
		if item.Revision != witness.item.Revision || !reflect.DeepEqual(item.BodyObjectKey, witness.item.BodyObjectKey) || !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(item.ActorPrincipalID)}) {
			return corestore.ErrRevisionConflict
		}
		if witness.comment != nil {
			comment, err := w.Comment(ctx, scope.Project, item.NativeID, witness.comment.ID)
			if err != nil {
				return err
			}
			if comment.Revision != witness.comment.Revision || comment.BodyObjectKey != witness.comment.BodyObjectKey || comment.Deleted {
				return corestore.ErrRevisionConflict
			}
		}
	}
	if prepared.reopen != nil {
		event, err := w.RunEvent(ctx, scope.Project, change.WorkItemID, prepared.reopen.ID)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(event, *prepared.reopen) {
			return corestore.ErrRevisionConflict
		}
		project, err := w.ProjectRecord(ctx, scope.Project)
		if err != nil {
			return err
		}
		for _, state := range project.States {
			if state.Name == event.ToState && !state.Terminal {
				return nil
			}
		}
		return corestore.ErrRevisionConflict
	}
	return nil
}
