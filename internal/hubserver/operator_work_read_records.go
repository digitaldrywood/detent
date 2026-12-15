package hubserver

import (
	"context"
	"errors"
	"strconv"
	"strings"

	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) resolveOperatorRecordReadItem(ctx context.Context, scope hubscope.NativeScope, reference string) (tracker.NativeIssue, error) {
	return s.resolveOperatorRecordReadItemWithSequence(ctx, scope, reference, false)
}

func (s *Service) resolveOperatorRecordReadItemWithSequence(ctx context.Context, scope hubscope.NativeScope, reference string, includeChangeSequence bool) (tracker.NativeIssue, error) {
	if strings.Contains(reference, "/") {
		id, err := s.readableReference(ctx, scope, reference)
		if err != nil {
			return tracker.NativeIssue{}, err
		}
		reference = id
	}
	nativeID := strings.HasPrefix(reference, "wi_")
	number := int64(0)
	if !nativeID {
		value := reference
		if prefix, suffix, found := strings.Cut(reference, "#"); found {
			if prefix != "" && prefix != string(scope.Project) {
				return tracker.NativeIssue{}, explain.ErrNotFound
			}
			value = suffix
		}
		var err error
		number, err = strconv.ParseInt(value, 10, 64)
		if err != nil || number < 1 {
			return tracker.NativeIssue{}, explain.ErrNotFound
		}
	}
	var row corestore.WorkItem
	var version eventstore.CollaborationVersion
	var changeSequence int64
	var decisionRequest *tracker.DecisionRequest
	readFn := func(r tenantstore.Reader) error {
		if err := s.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		project, err := r.Project(ctx, scope.Project)
		if err != nil {
			return err
		}
		if project.DeletedAt != nil {
			return corestore.ErrNotFound
		}
		if nativeID {
			row, err = r.WorkItem(ctx, scope.Project, tracker.NativeWorkItemID(reference))
			if errors.Is(err, corestore.ErrNotFound) && scope.Credential.HostedRole != "reporter" {
				other, lookupErr := r.WorkItemByNativeID(ctx, tracker.NativeWorkItemID(reference))
				if lookupErr != nil {
					return lookupErr
				}
				if other.ProjectID != scope.Project {
					otherScope := scope
					otherScope.Project = other.ProjectID
					authErr := s.AuthorizeAccessScope(ctx, r, otherScope, false)
					if errors.Is(authErr, accessstore.ErrDenied) || errors.Is(authErr, auth.ErrHostedIdentity) || errors.Is(authErr, corestore.ErrNotFound) || hubapi.IsNativeNotFound(authErr) {
						return operatortool.ErrProjectScopeRequired
					}
					if authErr != nil {
						return authErr
					}
				}
				return corestore.ErrNotFound
			}
		} else {
			row, err = r.WorkItemByNumber(ctx, scope.Project, number)
		}
		if err != nil {
			return err
		}
		if !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
			return corestore.ErrNotFound
		}
		if drReader, ok := r.(corestore.DecisionRequestReader); ok {
			decisionRequest, err = drReader.WorkItemDecisionRequest(ctx, scope.Project, row.NativeID)
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
		}
		version, err = r.CollaborationVersion(ctx, string(row.NativeID), row.Revision)
		if err != nil {
			return err
		}
		if includeChangeSequence {
			head, seqErr := r.BoardSequence(ctx, scope.Project)
			if seqErr != nil {
				return seqErr
			}
			changeSequence = head.Sequence
		}
		return nil
	}
	var err error
	if snapshotRepo, ok := s.config.TenantRepository.(tenantstore.SnapshotRepository); ok && includeChangeSequence {
		err = snapshotRepo.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, readFn)
	} else {
		err = s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, readFn)
	}
	if err != nil {
		return tracker.NativeIssue{}, hubapi.ProjectRecordError(err)
	}
	item, err := s.HydrateWorkItemRecord(ctx, row, version)
	if err == nil {
		item.DecisionRequest = decisionRequest
		err = s.hydrateWorkItemRelationshipFacts(ctx, scope, &item)
	}
	if err == nil {
		err = s.hydrateWorkItemActorNames(ctx, scope.Organization, []*tracker.NativeIssue{&item})
	}
	if includeChangeSequence {
		item.ChangeSequence = changeSequence
	} else {
		item.OmittedFields = append(item.OmittedFields, "change_sequence")
	}
	return scope.ReporterIssue(item), err
}
