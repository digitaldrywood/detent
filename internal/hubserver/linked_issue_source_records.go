package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/searchstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workduplicates"
	"github.com/digitaldrywood/detent/internal/issuecontract"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const linkedIssueIntakeAttempts = 4

func requireLinkedIssueLease(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, item corestore.WorkItem, mutation tracker.Mutation, now time.Time) error {
	if mutation.LeaseID == "" || mutation.FencingToken <= 0 {
		return tracker.ErrStaleFencingToken
	}
	lease, err := r.Lease(ctx, string(mutation.LeaseID))
	if err != nil {
		return err
	}
	if lease.IssueID != item.ID || lease.FencingToken != int64(mutation.FencingToken) || lease.ReleasedAt != nil || !lease.ExpiresAt.After(now) {
		return tracker.ErrStaleFencingToken
	}
	if scope.Credential.Runner.RunnerID == "" || string(scope.Credential.Runner.MachineID) != lease.MachineID {
		return hubapi.NativeNotFound()
	}
	identity, err := r.RunnerForLease(ctx, string(mutation.LeaseID))
	if err != nil {
		return err
	}
	if identity.RunnerID != scope.Credential.Runner.RunnerID || identity.TokenID != scope.Credential.ID {
		return hubapi.NativeNotFound()
	}
	allowed, err := r.RunnerProjectAuthorized(ctx, identity.RunnerID, scope.Project, now)
	if err != nil {
		return err
	}
	if !allowed {
		return hubapi.NativeNotFound()
	}
	return nil
}

func (s *Service) prepareLinkedIssueCreation(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.WorkItemRecordPlan) (hubrecords.WorkItemRecordPlan, error) {
	if !plan.Create || plan.Existing || plan.LinkedSource == nil || s.config.ImportBackend == nil || scope.IntegrationRepository != "" {
		return plan, nil
	}
	snapshot, err := s.githubImportService().FetchLinkedSnapshot(ctx, scope, plan.LinkedSource.URL)
	if err != nil {
		return plan, err
	}
	if err := validateLinkedIssueSnapshot(*snapshot); err != nil {
		return plan, err
	}
	if !plan.LinkedSource.TitleSupplied {
		plan.Issue.Title = snapshot.Title
	}
	if !plan.LinkedSource.BodySupplied {
		plan.Issue.Body = snapshot.Body
	}
	plan.Issue.Provenance = &snapshot.Provenance
	plan.Issue.ExternalReferences = nativeSourceReferences("", "", "", 0, "", snapshot.URL, plan.Issue.Provenance)
	plan.Issue.ExternalReferences = append(plan.Issue.ExternalReferences, tracker.GitHubIssueSourceReference(snapshot.URL, snapshot.URL))
	if _, err := s.githubImportService().ApplyScheduledRepair(ctx, scope, &plan.Issue); err != nil {
		return plan, err
	}
	for _, imported := range snapshot.Comments {
		comment, err := s.PrepareLinkedIssueComment(ctx, scope, plan.Issue.WorkItemID, imported, 2+int64(len(plan.LinkedComments)), plan.Issue.CreatedAt)
		if err != nil {
			return plan, err
		}
		plan.LinkedComments = append(plan.LinkedComments, comment)
	}
	snapshot.Comments = nil
	reference, err := eventstore.NewContent(s.RunDetailStore()).PrepareLinkedIssueSnapshot(ctx, scope.Organization, *snapshot)
	if err != nil {
		return plan, err
	}
	plan.LinkedSource.SnapshotObjectKey, plan.LinkedSource.SnapshotSHA256 = reference.Key, reference.SHA256
	plan.LinkedSource.SnapshotBytes, plan.LinkedSource.SnapshotContentBytes = reference.CompressedSize, reference.UncompressedSize
	plan.Issue.LinkedSource = &tracker.LinkedIssueSource{URL: snapshot.URL, Status: "complete", Snapshot: snapshot}
	return plan, nil
}

func (s *Service) PrepareLinkedIssueComment(ctx context.Context, scope hubscope.NativeScope, itemID tracker.NativeWorkItemID, imported tracker.GitHubIssueComment, sequence int64, now time.Time) (hubrecords.LinkedIssueCommentPlan, error) {
	content := eventstore.NewContent(s.RunDetailStore())
	key := imported.Provenance.Provider + ":" + imported.Provenance.ExternalID
	commentID := hubcontent.PayloadNativeID(ctx, "cmt")
	comment := tracker.NativeComment{OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItemID: itemID, ID: commentID, Revision: 1, Body: imported.Body, Actor: *nativeIntegrationActor("github"), Provenance: &imported.Provenance, CreatedAt: imported.Provenance.CreatedAt, UpdatedAt: imported.Provenance.UpdatedAt}
	if comment.CreatedAt.IsZero() {
		comment.CreatedAt = now
	}
	if comment.UpdatedAt.IsZero() {
		comment.UpdatedAt = comment.CreatedAt
	}
	comment.UpdatedAt = hubcontent.PayloadTimestamp(ctx, comment.UpdatedAt)
	comment.Sequence = sequence
	commentRaw, err := json.Marshal(comment)
	if err != nil {
		return hubrecords.LinkedIssueCommentPlan{}, err
	}
	bodyRaw, err := json.Marshal(comment.Body)
	if err != nil {
		return hubrecords.LinkedIssueCommentPlan{}, err
	}
	bodyKey, err := s.prepareWorkItemField(ctx, scope.Organization, bodyRaw)
	if err != nil {
		return hubrecords.LinkedIssueCommentPlan{}, err
	}
	provider, externalID := imported.Provenance.Provider, imported.Provenance.ExternalID
	commentPlan := hubrecords.LinkedIssueCommentPlan{Comment: comment, Row: corestore.Comment{OrganizationID: scope.Organization, ID: commentID, ProjectID: scope.Project, WorkItemID: itemID, Revision: 1, Sequence: comment.Sequence, BodyObjectKey: bodyKey, ActorKind: "integration", ActorPrincipalID: "github", ProvenanceProvider: &provider, ProvenanceExternalID: &externalID, SourceKey: &key, CreatedAt: comment.CreatedAt, UpdatedAt: comment.UpdatedAt}}
	commentPlan.Version, err = content.PrepareCollaborationVersion(ctx, eventstore.CollaborationVersion{OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItemID: itemID, RecordID: commentID, Revision: 1}, commentRaw)
	if err != nil {
		return hubrecords.LinkedIssueCommentPlan{}, err
	}
	eventRaw, err := json.Marshal(tracker.CollaborationEvent{OrganizationID: scope.Organization, ProjectID: scope.Project, AggregateType: "issue", AggregateID: itemID, ID: hubcontent.PayloadNativeID(ctx, "evt"), Type: "comment.created", SchemaVersion: 1, Actor: comment.Actor, RecordedAt: comment.CreatedAt, Data: tracker.CollaborationData{CommentID: commentID}})
	if err != nil {
		return hubrecords.LinkedIssueCommentPlan{}, err
	}
	commentPlan.Event, err = content.PrepareEvent(ctx, scope.Organization, eventRaw)
	if err != nil {
		return hubrecords.LinkedIssueCommentPlan{}, err
	}
	eventBytes, err := collaborationEventChargeBytes(eventRaw)
	if err != nil {
		return hubrecords.LinkedIssueCommentPlan{}, err
	}
	commentPlan.Bytes = int64(len(commentRaw)+len(comment.Body)) + eventBytes
	return commentPlan, nil
}

func (s *Service) intakeLinkedIssueRecord(c echo.Context, request tracker.GitHubIntake) error {
	raw, err := s.ApplyLinkedIssueRecord(c.Request().Context(), hubscope.NativeRequestScope(c), tracker.NativeWorkItemID(c.Param("item")), c.Request().Method+" "+c.Request().URL.EscapedPath(), request)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusOK, raw)
}

func (s *Service) ApplyLinkedIssueRecord(ctx context.Context, scope hubscope.NativeScope, itemID tracker.NativeWorkItemID, operation string, request tracker.GitHubIntake) (json.RawMessage, error) {
	for attempt := 1; ; attempt++ {
		raw, err := s.applyLinkedIssueRecordOnce(ctx, scope, itemID, operation, request)
		if !errors.Is(err, corestore.ErrSerializationFailure) || attempt == linkedIssueIntakeAttempts {
			return raw, err
		}
	}
}

func (s *Service) applyLinkedIssueRecordOnce(ctx context.Context, scope hubscope.NativeScope, itemID tracker.NativeWorkItemID, operation string, request tracker.GitHubIntake) (json.RawMessage, error) {
	ctx = hubcontent.IsolateContentContext(s.runDetailContext(ctx))
	if scope.Credential.Scope != hubapi.APIScopeWorker && scope.Credential.Scope != hubapi.APIScopeAdmin && scope.Credential.Scope != hubapi.APIScopeOperator {
		return nil, hubapi.NativeNotFound()
	}
	if s.config.AccessRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	if scope.Credential.Scope != hubapi.APIScopeWorker {
		scope.RequireHostedAdmin = true
	}
	if strings.TrimSpace(request.IdempotencyKey) == "" || len(request.IdempotencyKey) > 128 {
		return nil, hubapi.NativePublicInvalid("An idempotency key of at most 128 bytes is required")
	}
	hash, err := hubapi.CommandHash(request)
	if err != nil {
		return nil, err
	}
	receipt, found, err := s.workItemRecordReceipt(ctx, scope, operation, request.IdempotencyKey, hash)
	if err != nil {
		return nil, err
	}
	content := eventstore.NewContent(s.RunDetailStore())
	if found {
		value, err := s.readWorkItemRecordReceipt(ctx, scope, receipt, request, string(itemID))
		if err != nil {
			return nil, err
		}
		return value, nil
	}
	canonical, _, _, err := tracker.ParseGitHubIssueURL(request.Snapshot.URL)
	if err != nil {
		return nil, hubapi.NativePublicInvalid("Intake source URL is invalid")
	}
	if err := validateLinkedIssueSnapshot(request.Snapshot); err != nil {
		return nil, err
	}
	var row corestore.WorkItem
	var project projectstore.Record
	var version eventstore.CollaborationVersion
	var source eventstore.LinkedSource
	var scheduledIntent eventstore.ScheduledImportIntent
	var hasScheduledIntent bool
	now := s.config.Clock().UTC()
	err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		row, err = r.WorkItem(ctx, scope.Project, itemID)
		if err != nil {
			return err
		}
		project, err = r.ProjectRecord(ctx, scope.Project)
		if err != nil {
			return err
		}
		version, err = r.CollaborationVersion(ctx, string(itemID), row.Revision)
		if err != nil {
			return err
		}
		source, err = r.LinkedSource(ctx, scope.Project, itemID)
		if err != nil {
			return err
		}
		if scope.ScheduledRepair != nil {
			scheduledIntent, hasScheduledIntent, err = readScheduledImportIntent(ctx, r, scope.Project, itemID)
			if err != nil {
				return err
			}
		}
		if scope.Credential.Scope == hubapi.APIScopeWorker {
			return requireLinkedIssueLease(ctx, r, scope, row, request.Mutation, now)
		}
		return nil
	})
	if err != nil {
		return nil, hubapi.ProjectRecordError(err)
	}
	issue, err := s.HydrateWorkItemRecord(ctx, row, version)
	if err != nil {
		return nil, err
	}
	if issue.LinkedSource == nil || issue.LinkedSource.URL != canonical {
		return nil, hubapi.NativePublicInvalid("Intake source does not match the linked issue")
	}
	originalIssue := issue
	initialImport := source.SnapshotObjectKey == ""
	labelUpdate := scope.ScheduledRepair != nil && scope.ScheduledRepair.LabelUpdate
	initialImportReason := ""
	if scope.ScheduledRepair != nil && scope.ScheduledRepair.ImportURL == canonical {
		initialImportReason = scope.ScheduledRepair.ImportReason
	}
	untouchedImportHold := false
	if scope.ScheduledRepair != nil && hasScheduledIntent {
		untouchedImportHold, err = untouchedScheduledImportTriage(ctx, content, originalIssue, source, scheduledIntent, initialImport, row.EventSequence)
		if err != nil {
			return nil, err
		}
	}
	snapshotStale := false
	canAdmitOnStaleSnapshot := false
	sameAdmissionState := false
	conflictNarrowed := false
	if !initialImport {
		old, err := content.LinkedIssueSnapshot(ctx, scope.Organization, eventstore.Reference(source.SnapshotObjectKey, source.SnapshotSHA256, source.SnapshotBytes, source.SnapshotContentBytes))
		if err != nil {
			return nil, err
		}
		sameAdmissionState = sameSnapshotAdmissionState(request.Snapshot, old)
		if request.Snapshot.Provenance.UpdatedAt.Before(old.Provenance.UpdatedAt) {
			snapshotStale = true
			canAdmitOnStaleSnapshot = sameAdmissionState
		} else if request.Snapshot.Provenance.UpdatedAt.Equal(old.Provenance.UpdatedAt) {
			if sameAdmissionState {
				snapshotStale = true
				canAdmitOnStaleSnapshot = true
			} else if operation != "github.webhook" || !request.Snapshot.SourceAuthenticated {
				snapshotStale = true
			} else if live, liveErr := s.resolveLinkedIssueSnapshot(ctx, scope, canonical); liveErr != nil || live == nil || live.Provenance.UpdatedAt.Before(old.Provenance.UpdatedAt) {
				mergedLabels := mergeConflictLabels(old.Labels, request.Snapshot.Labels)
				mergedBody := s.mergeConflictBody(ctx, scope, old.Body, request.Snapshot.Body)
				mergedState := mergeConflictState(old.State, request.Snapshot.State)
				mergedProvenance, mergedAuthorUnavailable := mergeConflictProvenance(old, request.Snapshot)
				if !sameLabels(mergedLabels, old.Labels) || mergedBody != old.Body || !strings.EqualFold(strings.TrimSpace(mergedState), strings.TrimSpace(old.State)) || !sameSnapshotSourceIdentity(tracker.GitHubIssueSnapshot{Provenance: mergedProvenance, AuthorUnavailable: mergedAuthorUnavailable}, old) {
					narrowedSnapshot := old
					narrowedSnapshot.Labels = mergedLabels
					narrowedSnapshot.Body = mergedBody
					narrowedSnapshot.State = mergedState
					narrowedSnapshot.Provenance = mergedProvenance
					narrowedSnapshot.AuthorUnavailable = mergedAuthorUnavailable
					narrowedSnapshot.Comments = request.Snapshot.Comments
					request.Snapshot = narrowedSnapshot
					conflictNarrowed = true
				} else {
					snapshotStale = true
				}
			} else {
				if len(live.Comments) == 0 && len(request.Snapshot.Comments) > 0 {
					live.Comments = request.Snapshot.Comments
				}
				live.AuthenticatedAddedLabel = request.Snapshot.AuthenticatedAddedLabel
				request.Snapshot = *live
				if scope.ScheduledRepair != nil {
					scope.ScheduledRepair = s.observeImportedScheduledRepair(ctx, scope, request.Snapshot, labelUpdate)
				}
				sameAdmissionState = sameSnapshotAdmissionState(request.Snapshot, old)
				if request.Snapshot.Provenance.UpdatedAt.Equal(old.Provenance.UpdatedAt) && sameAdmissionState {
					snapshotStale = true
					canAdmitOnStaleSnapshot = true
				}
			}
		}
	}
	alreadyConfirmed := !initialImport && originalIssue.IssueContract != nil && len(originalIssue.IssueContract.ConfirmedSections) > 0
	if !source.TitleSupplied && !source.TitleOwned && !snapshotStale && !conflictNarrowed {
		issue.Title = request.Snapshot.Title
	}
	if !source.BodySupplied && !source.BodyOwned && !alreadyConfirmed && !snapshotStale && !conflictNarrowed {
		issue.Body = request.Snapshot.Body
	}
	admitted := false
	var deferredOwner *linkedScheduledDeferredOwner
	canAdmit := !conflictNarrowed && untouchedImportHold && ((!labelUpdate && (initialImport || sameAdmissionState)) || (labelUpdate && scope.ScheduledRepair.TrustedSourceOverride()))
	if !snapshotStale {
		issue.Provenance = &request.Snapshot.Provenance
		issue.LastActivityAt = now
		issue.UpdatedAt = hubcontent.PayloadTimestamp(ctx, now)
		issue.Revision++
		issue.LinkedSource = &tracker.LinkedIssueSource{URL: canonical, Status: "complete"}
		if canAdmit {
			admitted, deferredOwner, err = s.applyLinkedScheduledAdmission(ctx, content, scope, project, itemID, &issue, now)
			if err != nil {
				return nil, err
			}
		} else {
			scope.ScheduledRepair = nil
		}
	} else if canAdmit && canAdmitOnStaleSnapshot {
		admitted, deferredOwner, err = s.applyLinkedScheduledAdmission(ctx, content, scope, project, itemID, &issue, now)
		if err != nil {
			return nil, err
		}
		if admitted {
			issue.LastActivityAt = now
			issue.UpdatedAt = hubcontent.PayloadTimestamp(ctx, now)
			issue.Revision++
		} else if deferredOwner == nil || deferredOwner.candidate == nil {
			scope.ScheduledRepair = nil
		}
	} else {
		scope.ScheduledRepair = nil
	}
	writeIssue := !snapshotStale || admitted
	snapshot := request.Snapshot
	snapshot.URL = canonical
	newComments := make([]hubrecords.LinkedIssueCommentPlan, 0, len(snapshot.Comments))
	for _, imported := range snapshot.Comments {
		key := imported.Provenance.Provider + ":" + imported.Provenance.ExternalID
		lookupErr := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			_, err := r.CommentBySource(ctx, scope.Project, itemID, key)
			return err
		})
		if lookupErr == nil {
			continue
		}
		if !errors.Is(lookupErr, corestore.ErrNotFound) {
			return nil, hubapi.ProjectRecordError(lookupErr)
		}
		commentPlan, err := s.PrepareLinkedIssueComment(ctx, scope, itemID, imported, row.EventSequence+1+int64(len(newComments)), now)
		if err != nil {
			return nil, err
		}
		newComments = append(newComments, commentPlan)
	}
	snapshot.Comments = nil
	var snapshotRef attachment.ArchiveReference
	if !snapshotStale {
		snapshotRef, err = content.PrepareLinkedIssueSnapshot(ctx, scope.Organization, snapshot)
		if err != nil {
			return nil, err
		}
	}
	var issuePlan hubrecords.WorkItemRecordPlan
	var fields hubrecords.WorkItemRecordFields
	var issueVersion eventstore.CollaborationVersion
	var issueEvent eventstore.Event
	if writeIssue {
		if !snapshotStale {
			issue.LinkedSource.Snapshot = &snapshot
		}
		issueRaw, err := json.Marshal(issue)
		if err != nil {
			return nil, err
		}
		issuePlan = hubrecords.WorkItemRecordPlan{Project: project, Current: row, Issue: issue, Fields: []string{"source_intake"}, EventType: "github.imported"}
		if _, _, err := s.ValidateWorkItemRecordFilingTenant(ctx, scope, issuePlan); err != nil {
			return nil, err
		}
		fields, err = s.PrepareWorkItemFields(ctx, scope.Organization, issuePlan)
		if err != nil {
			return nil, err
		}
		issueVersion, err = content.PrepareCollaborationVersion(ctx, eventstore.CollaborationVersion{OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItemID: itemID, RecordID: string(itemID), Revision: int64(issue.Revision)}, issueRaw)
		if err != nil {
			return nil, err
		}
		reason := canonical
		fromState, toState := "", ""
		if verified := scope.ScheduledRepair; verified != nil && verified.ImportURL == canonical {
			if admitted {
				fromState, toState = originalIssue.State, issue.State
				if verified.TrustedSourceOverride() {
					reason = fmt.Sprintf("%s: Scheduled CI import admitted via %s (policy=%s, author=%s, label=%s)", canonical, verified.AdmissionBasis, verified.PolicyID, verified.SourceAuthor, verified.SourceLabel)
				} else {
					reason = fmt.Sprintf("%s: Scheduled CI import admitted via %s (policy=%s, author=%s)", canonical, verified.AdmissionBasis, verified.PolicyID, verified.SourceAuthor)
				}
			} else if deferredOwner != nil && deferredOwner.candidate != nil {
				reason = fmt.Sprintf("%s: Scheduled CI import deduplicated onto existing fingerprint owner %s", canonical, deferredOwner.candidate.WorkItemID)
			} else if verified.ImportReason != "" {
				reason += ": " + verified.ImportReason
			}
		} else if initialImport && !admitted {
			if initialImportReason != "" {
				reason += ": " + initialImportReason
			} else if isScheduledImportReportBody(request.Snapshot.Body) {
				reason += ": Scheduled CI import requires an approved repair delegation and verified GitHub Actions provenance"
			}
		}
		issueEventRaw, err := json.Marshal(tracker.CollaborationEvent{OrganizationID: scope.Organization, ProjectID: scope.Project, AggregateType: "issue", AggregateID: itemID, ID: hubcontent.PayloadNativeID(ctx, "evt"), Type: "github.imported", SchemaVersion: 1, Actor: *nativeIntegrationActor("github"), RecordedAt: issue.UpdatedAt, Data: tracker.CollaborationData{Revision: issue.Revision, Operation: "source_intake", FromState: fromState, ToState: toState, Reason: reason}})
		if err != nil {
			return nil, err
		}
		issueEvent, err = content.PrepareEvent(ctx, scope.Organization, issueEventRaw)
		if err != nil {
			return nil, err
		}
	}
	if !writeIssue {
		issue = originalIssue
	}
	response, err := json.Marshal(hubrecords.RelationshipOmittedIssue(scope.ReporterIssue(issue)))
	if err != nil {
		return nil, err
	}
	receipt, err = content.PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: scope.Organization, ActorID: scope.Credential.ID, Operation: operation, CommandKey: request.IdempotencyKey, RequestHash: hash, CreatedAt: now}, response)
	if err != nil {
		return nil, err
	}
	if s.database.plansService().Plans() != nil && s.database.billingRepository == nil {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	if err := s.RecheckProjectRecordMutation(ctx, scope); err != nil {
		return nil, err
	}
	err = s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := lockRunnerCredential(ctx, w, scope); err != nil {
			return err
		}
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		if err := s.githubImportService().RequirePolicyRecord(ctx, w, scope); err != nil {
			return err
		}
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		prior, err := w.Receipt(ctx, scope.Credential.ID, operation, request.IdempotencyKey)
		if err == nil {
			if prior.RequestHash != hash {
				return hubapi.NativeConflict(0)
			}
			return corestore.ErrSerializationFailure
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err := w.LockWorkItemProject(ctx, scope.Project); err != nil {
			return err
		}
		if deferredOwner != nil && deferredOwner.search != nil {
			if deferredOwner.search.Available {
				if err := lockWorkItemDuplicateSource(ctx, w, scope.Project, deferredOwner.search.Sequence); err != nil {
					if errors.Is(err, corestore.ErrRevisionConflict) || errors.Is(err, searchstore.ErrIndexPending) {
						return corestore.ErrSerializationFailure
					}
					return err
				}
			} else if deferredOwner.search.Sequence > 0 {
				if err := verifyWorkItemDuplicateSourceSequence(ctx, w, scope.Project, deferredOwner.search.Sequence); err != nil {
					if errors.Is(err, corestore.ErrRevisionConflict) {
						return corestore.ErrSerializationFailure
					}
					return err
				}
			}
		}
		if s.database.plansService().Plans() != nil {
			now, err := s.database.currentTime()
			if err != nil {
				return err
			}
			if err := hubapi.FromFeatureError(s.database.plansService().RequireFeatureRecord(ctx, w, "collaboration", now)); err != nil {
				return err
			}
		}
		current, err := w.LockWorkItem(ctx, scope.Project, itemID)
		if err != nil {
			return err
		}
		if current.Revision != row.Revision || current.EventSequence != row.EventSequence {
			return corestore.ErrSerializationFailure
		}
		if deferredOwner != nil && deferredOwner.candidate != nil {
			ownerCurrent, err := w.LockWorkItem(ctx, scope.Project, deferredOwner.candidate.WorkItemID)
			if err != nil {
				return err
			}
			if ownerCurrent.Revision != int64(deferredOwner.candidate.Revision) || ownerCurrent.EventSequence != deferredOwner.plan.Current.EventSequence || ownerCurrent.Archived {
				return corestore.ErrSerializationFailure
			}
			if deferredOwner.comment != nil {
				key := deferredOwner.comment.Comment.Provenance.Provider + ":" + deferredOwner.comment.Comment.Provenance.ExternalID
				if _, err := w.CommentBySource(ctx, scope.Project, ownerCurrent.NativeID, key); errors.Is(err, corestore.ErrNotFound) {
					if _, err := w.CreateComment(ctx, deferredOwner.comment.Row); err != nil {
						return err
					}
					if _, err := w.CreateCollaborationVersion(ctx, deferredOwner.comment.Version); err != nil {
						return err
					}
					if _, err := w.AppendEvent(ctx, deferredOwner.comment.Event); err != nil {
						return err
					}
				} else if err != nil {
					return err
				}
			}
		}
		if scope.Credential.Scope == hubapi.APIScopeWorker {
			if err := requireLinkedIssueLease(ctx, w, scope, current, request.Mutation, s.config.Clock()); err != nil {
				return err
			}
		}
		currentSource, err := w.LinkedSource(ctx, scope.Project, itemID)
		if err != nil {
			return err
		}
		if source.SnapshotSHA256 == "" {
			currentSource.ExpectedSnapshotSHA256 = nil
		} else {
			currentSource.ExpectedSnapshotSHA256 = new(source.SnapshotSHA256)
		}
		if !snapshotStale {
			currentSource.SnapshotObjectKey, currentSource.SnapshotSHA256 = snapshotRef.Key, snapshotRef.SHA256
			currentSource.SnapshotBytes, currentSource.SnapshotContentBytes = snapshotRef.CompressedSize, snapshotRef.UncompressedSize
			if _, err := w.UpdateLinkedSource(ctx, currentSource); err != nil {
				return err
			}
		}
		for _, imported := range newComments {
			key := imported.Comment.Provenance.Provider + ":" + imported.Comment.Provenance.ExternalID
			if _, err := w.CommentBySource(ctx, scope.Project, itemID, key); err == nil {
				continue
			} else if !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
			if _, err := w.CreateComment(ctx, imported.Row); err != nil {
				return err
			}
			if _, err := w.CreateCollaborationVersion(ctx, imported.Version); err != nil {
				return err
			}
			if _, err := w.AppendEvent(ctx, imported.Event); err != nil {
				return err
			}
		}
		if writeIssue {
			if err := hubrecords.WriteWorkItemRecord(ctx, w, issuePlan, fields); err != nil {
				return err
			}
			if _, err := w.CreateCollaborationVersion(ctx, issueVersion); err != nil {
				return err
			}
			if _, err := w.AppendEvent(ctx, issueEvent); err != nil {
				return err
			}
		}
		_, err = w.PutReceipt(ctx, receipt)
		return err
	})
	if err != nil {
		if errors.Is(err, corestore.ErrSerializationFailure) {
			return nil, err
		}
		return nil, hubapi.ProjectRecordError(err)
	}
	if admitted {
		s.signalNativeDispatch(scope)
	}
	return response, nil
}

type linkedScheduledDeferredOwner struct {
	search    *workduplicates.Search
	candidate *hubscope.PossibleDuplicate
	plan      hubrecords.WorkItemRecordPlan
	comment   *hubrecords.LinkedIssueCommentPlan
}

func scheduledOccurrenceComment(verified *hubscope.NativeScheduledRepair, now time.Time) (string, tracker.GitHubIssueComment) {
	externalID := "scheduled:" + verified.Evidence.OccurrenceKey
	if verified.Evidence.OccurrenceKey == "" {
		externalID = "scheduled-source:" + verified.SourceExternalID
	}
	body := fmt.Sprintf("Verified CI report: %s\nRun: %s\nJob: %s\nTested commit: %s\n", verified.ImportURL, verified.Evidence.RunURL, verified.Evidence.JobURL, verified.Evidence.HeadSHA) + verified.Evidence.Stamp()
	authorID := "github-actions[bot]"
	if verified.TrustedSourceOverride() {
		body = fmt.Sprintf("Trusted-source CI admission override report: %s\nAdmission basis: %s\nApproved policy: %s\nAuthenticated source author: %s\nConfigured source label: %s\n", verified.ImportURL, verified.AdmissionBasis, verified.PolicyID, verified.SourceAuthor, verified.SourceLabel)
		authorID = verified.SourceAuthor
	}
	ts := now.UTC().Truncate(time.Microsecond)
	return externalID, tracker.GitHubIssueComment{
		Body: body,
		Provenance: tracker.Provenance{
			Provider:   "github",
			ExternalID: externalID,
			AuthorID:   authorID,
			CreatedAt:  ts,
			UpdatedAt:  ts,
			ObservedAt: ts,
		},
	}
}

func (s *Service) applyLinkedScheduledAdmission(ctx context.Context, content *eventstore.Content, scope hubscope.NativeScope, project projectstore.Record, itemID tracker.NativeWorkItemID, issue *tracker.NativeIssue, now time.Time) (bool, *linkedScheduledDeferredOwner, error) {
	candidateIssue := *issue
	if issue.IssueContract != nil {
		contractCopy := *issue.IssueContract
		candidateIssue.IssueContract = &contractCopy
	} else {
		candidateIssue.IssueContract = &issuecontract.State{}
	}
	wouldAdmit, err := s.githubImportService().ApplyScheduledRepair(ctx, scope, &candidateIssue)
	if err != nil || !wouldAdmit {
		return false, nil, err
	}
	deferredOwner, err := s.prepareLinkedScheduledDeferredOwner(ctx, content, scope, project, itemID, now)
	if err != nil {
		return false, nil, err
	}
	if deferredOwner != nil && deferredOwner.candidate != nil {
		return false, deferredOwner, nil
	}
	*issue = candidateIssue
	return true, deferredOwner, nil
}

func (s *Service) prepareLinkedScheduledDeferredOwner(ctx context.Context, content *eventstore.Content, scope hubscope.NativeScope, project projectstore.Record, itemID tracker.NativeWorkItemID, now time.Time) (*linkedScheduledDeferredOwner, error) {
	verified := scope.ScheduledRepair
	if verified == nil || !verified.Trusted() || verified.ImportBody == "" {
		return &linkedScheduledDeferredOwner{}, nil
	}
	search, err := s.prepareScheduledDuplicateOwner(ctx, scope, verified.ImportBody, itemID)
	if errors.Is(err, corestore.ErrRevisionConflict) {
		return nil, corestore.ErrSerializationFailure
	}
	if err != nil {
		return nil, err
	}
	candidate, matched, found, err := s.selectScheduledRepairOwner(ctx, content, scope, project, search.Matches, itemID)
	if err != nil {
		return nil, err
	}
	result := &linkedScheduledDeferredOwner{search: search}
	if !found {
		return result, nil
	}
	result.candidate = &candidate
	result.plan = matched
	if matched.Issue.Terminal {
		return result, nil
	}
	externalID, imported := scheduledOccurrenceComment(verified, now)
	err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.CommentBySource(ctx, scope.Project, matched.Current.NativeID, "github:"+externalID)
		return err
	})
	if err == nil {
		return result, nil
	}
	if !errors.Is(err, corestore.ErrNotFound) {
		return nil, hubapi.ProjectRecordError(err)
	}
	commentPlan, err := s.PrepareLinkedIssueComment(ctx, scope, matched.Current.NativeID, imported, matched.Current.EventSequence+1, now)
	if err != nil {
		return nil, err
	}
	result.comment = &commentPlan
	return result, nil
}

func (s *Service) selectScheduledRepairOwner(ctx context.Context, content *eventstore.Content, scope hubscope.NativeScope, project projectstore.Record, candidates []hubscope.PossibleDuplicate, exclude tracker.NativeWorkItemID) (hubscope.PossibleDuplicate, hubrecords.WorkItemRecordPlan, bool, error) {
	matches := slices.Clone(candidates)
	slices.SortFunc(matches, func(a, b hubscope.PossibleDuplicate) int {
		return a.Number - b.Number
	})
	for i := range matches {
		if matches[i].WorkItemID == exclude {
			continue
		}
		plan, err := s.loadWorkItemPlan(ctx, scope, string(matches[i].WorkItemID), "", tracker.CreateComment{})
		if err != nil {
			return hubscope.PossibleDuplicate{}, hubrecords.WorkItemRecordPlan{}, false, err
		}
		if !hubrecords.SameWorkItemProjectPlan(project, plan.Project) || plan.Issue.Revision != matches[i].Revision || plan.Issue.Archived {
			return hubscope.PossibleDuplicate{}, hubrecords.WorkItemRecordPlan{}, false, corestore.ErrSerializationFailure
		}
		untouched, err := s.isUntouchedScheduledTriageCandidate(ctx, content, scope, plan)
		if err != nil {
			return hubscope.PossibleDuplicate{}, hubrecords.WorkItemRecordPlan{}, false, err
		}
		if untouched {
			continue
		}
		return matches[i], plan, true, nil
	}
	return hubscope.PossibleDuplicate{}, hubrecords.WorkItemRecordPlan{}, false, nil
}

func (s *Service) isUntouchedScheduledTriageCandidate(ctx context.Context, content *eventstore.Content, scope hubscope.NativeScope, matched hubrecords.WorkItemRecordPlan) (bool, error) {
	if matched.Issue.State != "Triage" || matched.Issue.Terminal || matched.Issue.Archived || matched.Issue.Priority != nil {
		return false, nil
	}
	var linked eventstore.LinkedSource
	var hasLinked bool
	var intent eventstore.ScheduledImportIntent
	var hasIntent bool
	err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		src, err := r.LinkedSource(ctx, scope.Project, matched.Current.NativeID)
		if err != nil {
			if errors.Is(err, corestore.ErrNotFound) {
				return nil
			}
			return err
		}
		linked = src
		hasLinked = true
		intent, hasIntent, err = readScheduledImportIntent(ctx, r, scope.Project, matched.Current.NativeID)
		return err
	})
	if err != nil {
		return false, hubapi.ProjectRecordError(err)
	}
	if !hasLinked || !hasIntent {
		return false, nil
	}
	return untouchedScheduledImportTriage(ctx, content, matched.Issue, linked, intent, linked.SnapshotObjectKey == "", matched.Current.EventSequence)
}

func sameSnapshotSourceIdentity(a, b tracker.GitHubIssueSnapshot) bool {
	return a.Provenance.Provider == b.Provenance.Provider &&
		a.Provenance.ExternalID == b.Provenance.ExternalID &&
		a.Provenance.AuthorID == b.Provenance.AuthorID &&
		a.AuthorUnavailable == b.AuthorUnavailable
}

func sameSnapshotAdmissionState(a, b tracker.GitHubIssueSnapshot) bool {
	return sameSnapshotSourceIdentity(a, b) &&
		strings.EqualFold(strings.TrimSpace(a.State), strings.TrimSpace(b.State)) &&
		sameLabels(a.Labels, b.Labels) &&
		a.Body == b.Body
}

func mergeConflictState(existing, incoming string) string {
	if strings.EqualFold(strings.TrimSpace(existing), "closed") || strings.EqualFold(strings.TrimSpace(incoming), "closed") {
		return "closed"
	}
	return strings.ToLower(strings.TrimSpace(existing))
}

func mergeConflictProvenance(existing, incoming tracker.GitHubIssueSnapshot) (tracker.Provenance, bool) {
	if sameSnapshotSourceIdentity(existing, incoming) {
		return existing.Provenance, existing.AuthorUnavailable
	}
	merged := existing.Provenance
	merged.AuthorID = "unavailable"
	return merged, true
}

func sameLabels(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	left := slices.Clone(a)
	right := slices.Clone(b)
	slices.Sort(left)
	slices.Sort(right)
	return slices.Equal(left, right)
}

func mergeConflictLabels(existing, incoming []string) []string {
	merged := intersectLabels(existing, incoming)
	if !hasLabelFold(merged, "requires-human-review") {
		if label, ok := findLabelFold(incoming, "requires-human-review"); ok {
			merged = append(merged, label)
		} else if label, ok := findLabelFold(existing, "requires-human-review"); ok {
			merged = append(merged, label)
		}
	}
	return merged
}

func (s *Service) mergeConflictBody(ctx context.Context, scope hubscope.NativeScope, existing, incoming string) string {
	if existing == incoming {
		return existing
	}
	if hasNoDispatchHold(existing) {
		return existing
	}
	if hasNoDispatchHold(incoming) {
		return incoming
	}
	if !s.bodyBreaksScheduledAdmission(ctx, scope, existing) && s.bodyBreaksScheduledAdmission(ctx, scope, incoming) {
		return incoming
	}
	return existing
}

func intersectLabels(a, b []string) []string {
	allowed := make(map[string]struct{}, len(b))
	for _, label := range b {
		allowed[label] = struct{}{}
	}
	narrowed := make([]string, 0, min(len(a), len(b)))
	for _, label := range a {
		if _, ok := allowed[label]; ok {
			narrowed = append(narrowed, label)
		}
	}
	return narrowed
}

func (s *Service) resolveLinkedIssueSnapshot(ctx context.Context, scope hubscope.NativeScope, canonical string) (*tracker.GitHubIssueSnapshot, error) {
	if s.config.ImportBackend == nil {
		return nil, errors.New("import backend unavailable")
	}
	_, repository, number, err := tracker.ParseGitHubIssueURL(canonical)
	if err != nil {
		return nil, err
	}
	page, err := s.config.ImportBackend.FetchImportPage(ctx, GitHubImportRequest{Profile: "native", Repository: repository, IssueNumber: number, Stage: "issue"})
	if err != nil || page.Issue == nil {
		return nil, errors.New("authoritative issue snapshot unavailable")
	}
	fetchedURL, _, _, err := tracker.ParseGitHubIssueURL(page.Issue.URL)
	if err != nil || fetchedURL != canonical {
		return nil, errors.New("authoritative issue snapshot URL mismatch")
	}
	snapshot := linkedSnapshotFromSource(*page.Issue, s.config.Clock().UTC())
	snapshot.URL = canonical
	return &snapshot, nil
}

func readScheduledImportIntent(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, item tracker.NativeWorkItemID) (eventstore.ScheduledImportIntent, bool, error) {
	if owner, ok := r.(eventstore.ScheduledImportIntentReader); ok {
		intent, err := owner.ScheduledImportIntent(ctx, project, item)
		return intent, err == nil, err
	}
	return eventstore.ScheduledImportIntent{}, false, nil
}

func untouchedScheduledImportTriage(ctx context.Context, content *eventstore.Content, issue tracker.NativeIssue, source eventstore.LinkedSource, intent eventstore.ScheduledImportIntent, initialImport bool, eventSequence int64) (bool, error) {
	if issue.State != "Triage" || issue.Terminal || issue.Archived || issue.Priority != nil {
		return false, nil
	}
	if source.TitleSupplied || source.TitleOwned || source.BodySupplied || source.BodyOwned {
		return false, nil
	}
	if hasNoDispatchHold(issue.Body) || hasLabelFold(issue.Labels, "requires-human-review") {
		return false, nil
	}
	if issue.IssueContract != nil && (issue.IssueContract.HumanAction != "" || len(issue.IssueContract.ConfirmedSections) > 0) {
		return false, nil
	}
	if eventSequence <= 0 || intent.HasNativeEvent || issue.Actor.Kind != "integration" {
		return false, nil
	}
	if initialImport {
		return true, nil
	}
	if intent.FirstImportEvent == nil {
		return false, nil
	}
	decoded, err := content.Event(ctx, *intent.FirstImportEvent)
	if err != nil {
		return false, err
	}
	if strings.Contains(decoded.Data.Reason, "Scheduled CI import admitted via ") {
		return false, nil
	}
	return strings.Contains(decoded.Data.Reason, "Scheduled CI import"), nil
}
