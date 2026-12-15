package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	maxProjectPauseReasonBytes   = 512
	projectPauseExpireBatchLimit = 64
)

type pauseProjectRequest struct {
	tracker.Mutation
	Reason    string     `json:"reason"`
	ExitAt    *time.Time `json:"exit_at,omitempty"`
	ExitIssue string     `json:"exit_issue,omitempty"`
}

type unpauseProjectRequest struct {
	tracker.Mutation
}

type ProjectPauseView struct {
	OrganizationID tracker.OrganizationID   `json:"organization_id"`
	ProjectID      tracker.ProjectID        `json:"project_id"`
	Paused         bool                     `json:"paused"`
	PauseReason    string                   `json:"pause_reason,omitempty"`
	PausedAt       *time.Time               `json:"paused_at,omitempty"`
	PauseExitAt    *time.Time               `json:"pause_exit_at,omitempty"`
	PauseExitIssue tracker.NativeWorkItemID `json:"pause_exit_issue,omitempty"`
}

func (s *Service) pauseProjectCommand(ctx context.Context, scope hubscope.NativeScope, request pauseProjectRequest) (json.RawMessage, error) {
	scope.RequireHostedAdmin = true
	if scope.Credential.Hosted == nil && scope.Credential.Scope != hubapi.APIScopeAdmin {
		return nil, &hubapi.NativeError{Code: "forbidden", Message: "Project administration is required", Status: http.StatusForbidden, PublicMessage: true}
	}
	if err := s.RecheckProjectRecordMutation(ctx, scope); err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(request.Reason)
	if reason == "" || len(reason) > maxProjectPauseReasonBytes {
		return nil, hubapi.NativePublicInvalid("A pause reason between 1 and 512 bytes is required")
	}
	var exitAt *time.Time
	if request.ExitAt != nil {
		if request.ExitAt.IsZero() {
			return nil, hubapi.NativePublicInvalid("exit_at must be a valid RFC3339 timestamp")
		}
		t := request.ExitAt.UTC()
		exitAt = &t
	}
	exitIssueRef := strings.TrimSpace(request.ExitIssue)
	if request.ExitIssue != "" && exitIssueRef == "" {
		return nil, hubapi.NativePublicInvalid("Exit issue must reference an active issue in this project")
	}
	operation := projectOperationID(scope, "PUT", "/pause")
	if raw, found, err := s.nativeCommandReplay(ctx, scope, operation, request.IdempotencyKey, request); found || err != nil {
		return raw, err
	}
	var resolvedExitIssue tracker.NativeWorkItemID
	if err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.AuthorizeAccessScope(ctx, r, scope, true); err != nil {
			return err
		}
		meta, err := r.ProjectMetadata(ctx, scope.Project)
		if errors.Is(err, corestore.ErrNotFound) || err == nil && meta.Core.DeletedAt != nil {
			return hubapi.NativeNotFound()
		}
		if err != nil {
			return err
		}
		if exitIssueRef != "" {
			resolvedExitIssue, err = resolvePauseExitIssue(ctx, r, scope.Project, exitIssueRef)
			return err
		}
		return nil
	}); err != nil {
		return nil, err
	}
	now := s.pauseNow()
	pause := projectstore.Pause{
		Paused:    true,
		Reason:    reason,
		PausedAt:  &now,
		ExitAt:    exitAt,
		ExitIssue: resolvedExitIssue,
	}
	view := ProjectPauseView{
		OrganizationID: scope.Organization,
		ProjectID:      scope.Project,
		Paused:         true,
		PauseReason:    pause.Reason,
		PausedAt:       pause.PausedAt,
		PauseExitAt:    pause.ExitAt,
		PauseExitIssue: pause.ExitIssue,
	}
	return s.TenantReceiptMutation(ctx, scope, operation, request.Mutation, request, view, func(w tenantstore.Writer) error {
		if err := hubapi.FromFeatureError(s.RequireFeatureRecord(ctx, w, "collaboration", now)); err != nil {
			return err
		}
		if exitIssueRef != "" {
			resolved, err := resolvePauseExitIssue(ctx, w, scope.Project, exitIssueRef)
			if err != nil {
				return err
			}
			pause.ExitIssue = resolved
		}
		if err := w.SetProjectPause(ctx, scope.Project, pause); err != nil {
			if errors.Is(err, corestore.ErrNotFound) {
				return hubapi.NativeNotFound()
			}
			return err
		}
		return nil
	})
}

func (s *Service) unpauseProjectCommand(ctx context.Context, scope hubscope.NativeScope, request unpauseProjectRequest) (json.RawMessage, error) {
	scope.RequireHostedAdmin = true
	if scope.Credential.Hosted == nil && scope.Credential.Scope != hubapi.APIScopeAdmin {
		return nil, &hubapi.NativeError{Code: "forbidden", Message: "Project administration is required", Status: http.StatusForbidden, PublicMessage: true}
	}
	if err := s.RecheckProjectRecordMutation(ctx, scope); err != nil {
		return nil, err
	}
	operation := projectOperationID(scope, "DELETE", "/pause")
	if raw, found, err := s.nativeCommandReplay(ctx, scope, operation, request.IdempotencyKey, request); found || err != nil {
		return raw, err
	}
	now := s.pauseNow()
	view := ProjectPauseView{
		OrganizationID: scope.Organization,
		ProjectID:      scope.Project,
		Paused:         false,
	}
	applied := false
	raw, err := s.TenantReceiptMutation(ctx, scope, operation, request.Mutation, request, view, func(w tenantstore.Writer) error {
		if err := hubapi.FromFeatureError(s.RequireFeatureRecord(ctx, w, "collaboration", now)); err != nil {
			return err
		}
		if err := w.ClearProjectPause(ctx, scope.Project); err != nil {
			if errors.Is(err, corestore.ErrNotFound) {
				return hubapi.NativeNotFound()
			}
			return err
		}
		applied = true
		return nil
	})
	if err == nil && applied {
		s.signalNativeDispatch(scope)
	}
	return raw, err
}

func resolvePauseExitIssue(ctx context.Context, r tenantstore.Reader, project tracker.ProjectID, reference string) (tracker.NativeWorkItemID, error) {
	trimmed := strings.TrimSpace(reference)
	if trimmed == "" || len(trimmed) > 256 {
		return "", hubapi.NativePublicInvalid("Exit issue must reference an active issue in this project")
	}
	var item corestore.WorkItem
	var err error
	if number, ok := parsePauseIssueNumber(trimmed); ok {
		item, err = r.WorkItemByNumber(ctx, project, number)
	} else {
		item, err = r.WorkItem(ctx, project, tracker.NativeWorkItemID(trimmed))
	}
	if errors.Is(err, corestore.ErrNotFound) {
		return "", hubapi.NativePublicInvalid("Exit issue must reference an active issue in this project")
	}
	if err != nil {
		return "", err
	}
	if item.ProjectID != project || item.Archived {
		return "", hubapi.NativePublicInvalid("Exit issue must reference an active issue in this project")
	}
	return item.NativeID, nil
}

func parsePauseIssueNumber(reference string) (int64, bool) {
	trimmed := strings.TrimPrefix(reference, "#")
	if trimmed == "" {
		return 0, false
	}
	for i := range len(trimmed) {
		if trimmed[i] < '0' || trimmed[i] > '9' {
			return 0, false
		}
	}
	number, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || number <= 0 {
		return 0, false
	}
	return number, true
}

func (s *Service) ExpireProjectPauses(ctx context.Context, organization tracker.OrganizationID, now time.Time, after tracker.ProjectID, limit int) (projectstore.ExpirePausesResult, error) {
	if s.config.TenantRepository == nil {
		return projectstore.ExpirePausesResult{}, nil
	}
	if limit <= 0 || limit > projectPauseExpireBatchLimit {
		limit = projectPauseExpireBatchLimit
	}
	var result projectstore.ExpirePausesResult
	err := s.config.TenantRepository.WriteTenant(ctx, organization, corestore.Background, func(w tenantstore.Writer) error {
		var err error
		result, err = w.ExpireProjectPauses(ctx, now.UTC(), after, limit)
		return err
	})
	if err != nil {
		return projectstore.ExpirePausesResult{}, err
	}
	for _, projectID := range result.Unpaused {
		s.signalNativeDispatch(hubscope.NativeScope{Organization: organization, Project: projectID})
	}
	return result, nil
}

func (s *Service) pauseNow() time.Time {
	if s.config.Clock != nil {
		return s.config.Clock().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) ProjectPauseMaintenanceFeature() hubmaintenance.Feature {
	var mu sync.Mutex
	cursors := map[tracker.OrganizationID]tracker.ProjectID{}
	return hubmaintenance.Feature{
		Name:  "project-pause",
		Bytes: hubmaintenance.ByteLimit,
		Step: func(ctx context.Context, selected hubmaintenance.Tenant, budget hubmaintenance.Budget) (hubmaintenance.Outcome, error) {
			if err := hubmaintenance.RequireTenant(ctx, selected); err != nil {
				return hubmaintenance.Outcome{}, err
			}
			org := tracker.OrganizationID(selected.Organization)
			mu.Lock()
			after := cursors[org]
			mu.Unlock()
			limit := min(max(budget.Items, 1), projectPauseExpireBatchLimit)
			result, err := s.ExpireProjectPauses(ctx, org, s.pauseNow(), after, limit)
			if err != nil {
				return hubmaintenance.Outcome{}, err
			}
			mu.Lock()
			if result.Next == "" {
				delete(cursors, org)
			} else {
				cursors[org] = result.Next
			}
			mu.Unlock()
			return hubmaintenance.Outcome{Progress: len(result.Unpaused) > 0 || result.Next != "", Items: max(result.Examined, 1)}, nil
		},
	}
}
