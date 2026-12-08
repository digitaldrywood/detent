package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/githubhosted"
	"github.com/digitaldrywood/detent/internal/hubserver/githubimport"
	"github.com/digitaldrywood/detent/internal/hubserver/githubreconcile"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type GitHubImport = githubhosted.Import
type CutoverRequest = githubimport.CutoverRequest
type CutoverReceipt = githubimport.CutoverReceipt
type startGitHubImportRequest = githubimport.StartImportRequest
type projectNativeSummaryRequest = githubimport.ProjectNativeSummaryRequest
type githubBatchView = githubimport.BatchView
type linkedSourceURLKey = githubimport.LinkedSourceURLKey

var (
	validateSourceProvenance    = githubimport.ValidateSourceProvenance
	validateLinkedIssueSnapshot = githubimport.ValidateLinkedIssueSnapshot
	validateNativeGitHubScope   = githubimport.ValidateNativeGitHubScope
	cutoverSourceReference      = githubimport.CutoverSourceReference
	batchIssueDestination       = githubimport.BatchIssueDestination
)

func (s *Service) HasPlans() bool { return s.database.plansService().Plans() != nil }
func (s *Service) HostedEntitlement(ctx context.Context, r tenantstore.Reader, now time.Time) (hostedplans.HostedEntitlement, error) {
	return hubapi.FeatureResult(s.database.plansService().EntitlementRecord(ctx, r, now))
}
func (s *Service) RequireFeature(ctx context.Context, r tenantstore.Reader, feature string, now time.Time) error {
	return hubapi.FromFeatureError(s.database.plansService().RequireFeatureRecord(ctx, r, feature, now))
}
func (s *Service) ProjectScopeFromContext(ctx context.Context) (hubscope.NativeScope, error) {
	return (hubProjectExecutor{s}).projectScope(ctx)
}

func (s *Service) githubImportService() *githubimport.Service {
	var organization tracker.OrganizationID
	var linkedSourceBase string
	if s.database != nil {
		organization = s.database.hostedOrganization
		linkedSourceBase = s.database.linkedSourceBase
	}
	return githubimport.New(githubimport.Deps{
		Repository:       s.config.TenantRepository,
		Organization:     organization,
		Ready:            s.database != nil,
		ImportBackend:    s.config.ImportBackend,
		OutboxBackend:    s.config.OutboxBackend,
		Now:              s.config.Clock,
		Jitter:           s.config.Deps().Jitter,
		LinkedSourceBase: linkedSourceBase,
		HostedBindingErr: ErrHostedDatabaseBinding,
		Plans:            s,
		Auth:             s,
		Projects:         s,
		WorkItems:        s,
	})
}

func (s *Service) startGitHubImport(c echo.Context) error {
	var request startGitHubImportRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	return s.nativeMutation(c, request.Mutation, request, nil)
}

func (s *Service) getGitHubImport(c echo.Context) error {
	result, err := s.githubImportService().ReadImportRecord(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("import"))
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, result)
}

func (s *Service) advanceGitHubImport(c echo.Context) error {
	var request struct {
		tracker.Mutation
		ExpectedRevision tracker.Revision `json:"expected_revision,string"`
	}
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	id := c.Param("import")
	key := request.IdempotencyKey
	if key == "" {
		current, err := s.githubImportService().ReadImportRecord(c.Request().Context(), hubscope.NativeRequestScope(c), id)
		if err != nil {
			return s.NativeAPIError(c, err)
		}
		if current.Revision != request.ExpectedRevision {
			return s.NativeAPIError(c, hubapi.NativeConflict(current.Revision))
		}
		key = fmt.Sprintf("advance:%s:%d", id, request.ExpectedRevision)
	}
	result, err := s.githubImportService().AdvanceImportRecord(c.Request().Context(), hubscope.NativeRequestScope(c), id, request.ExpectedRevision, key)
	if err != nil {
		var failure *hubapi.NativeError
		if errors.As(err, &failure) && failure.Status == http.StatusTooManyRequests {
			current, readErr := s.githubImportService().ReadImportRecord(c.Request().Context(), hubscope.NativeRequestScope(c), id)
			if readErr != nil {
				return s.NativeAPIError(c, readErr)
			}
			return s.RefusedAPIError(c, http.StatusTooManyRequests, failure.Code, "Import retry is not ready", current)
		}
		return s.NativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusOK, result)
}

func (s *Service) listGitHubImportRecords(c echo.Context) error {
	ctx := c.Request().Context()
	scope := hubscope.NativeRequestScope(c)
	id := c.Param("import")
	if _, err := s.githubImportService().ReadImportRecord(ctx, scope, id); err != nil {
		return s.NativeAPIError(c, err)
	}
	limit, cursor, key, err := s.nativePage(c)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	after, err := strconv.ParseInt("0"+cursor.After, 10, 64)
	if err != nil {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("Invalid import cursor"))
	}
	records, err := s.githubImportService().ListImportRecords(ctx, scope, id, after, limit)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	result := tracker.Page[GitHubImportRecord]{Items: []GitHubImportRecord{}}
	for _, row := range records {
		if len(result.Items) == limit {
			result.NextCursor, err = encodeNativeCursor(cursor, key)
			if err != nil {
				return s.NativeAPIError(c, err)
			}
			break
		}
		record, err := s.githubImportService().DecodeImportRecord(ctx, row)
		if err != nil {
			return s.NativeAPIError(c, err)
		}
		result.Items = append(result.Items, record)
		cursor.After = strconv.FormatInt(row.Sequence, 10)
	}
	return c.JSON(http.StatusOK, result)
}

func (s *Service) cutoverProject(c echo.Context) error {
	var request CutoverRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	scope.RequireHostedAdmin = true
	c.Set("native_scope", scope)
	return s.nativeMutation(c, request.Mutation, request, nil)
}

func (s *Service) projectNativeSummary(c echo.Context) error {
	var request projectNativeSummaryRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	return s.nativeMutation(c, request.Mutation, request, nil)
}

func (s *Service) getGitHubBatch(c echo.Context) error {
	view, err := s.githubImportService().ProjectBatch(c.Request().Context(), hubscope.NativeRequestScope(c))
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, view)
}

func (s *Service) commandGitHubBatch(c echo.Context) error {
	var request tracker.GitHubBatchCommand
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	return s.nativeMutation(c, request.Mutation, request, nil)
}

func (s *Service) reportGitHubBatch(c echo.Context) error {
	var request tracker.GitHubBatchResult
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	raw, err := s.githubImportService().ReportBatchRecord(c.Request().Context(), scope, nativeOperation(scope, http.MethodPost, "/onboarding/issue-intake/result"), request)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusOK, raw)
}

func (s *Service) getNativeGitHubTimings(c echo.Context) error {
	data, err := s.githubImportService().ReadNativeGitHubTimings(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("item"), c.QueryParams())
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, data)
}

func (s *Service) githubReconcileService() *githubreconcile.Service {
	var organization tracker.OrganizationID
	if s.database != nil {
		organization = s.database.hostedOrganization
	}
	return githubreconcile.New(githubreconcile.Deps{
		Repository: s.config.TenantRepository, Organization: organization, Backend: s.config.ReconcileBackend, Importer: s.config.ImportBackend, Ready: s.database != nil, Unavailable: hubapi.ErrPostgresFeatureUnavailable, Now: s.config.Clock, Jitter: s.config.Deps().Jitter, Interval: s.config.ReconcileInterval,
		Integration: func(ctx context.Context, org tracker.OrganizationID, project tracker.ProjectID) (githubreconcile.Integration, error) {
			scope, err := s.githubImportService().IntegrationScope(ctx, org, project)
			return githubreconcile.Integration{Repository: scope.IntegrationRepository, Apply: func(ctx context.Context, item tracker.NativeWorkItemID, operation string, request tracker.GitHubIntake) error {
				_, err := s.ApplyLinkedIssueRecord(ctx, scope, item, operation, request)
				return err
			}}, err
		},
	})
}
func (s *Service) maintainGitHubReconciliationRecords(ctx context.Context) error {
	return s.githubReconcileService().Maintain(ctx)
}
func (s *Service) GitHubReconciliationMaintenanceFeature() hubmaintenance.Feature {
	return hubmaintenance.Feature{Name: "github-reconciliation", Bytes: 4 << 20, Step: func(ctx context.Context, selected hubmaintenance.Tenant, _ hubmaintenance.Budget) (hubmaintenance.Outcome, error) {
		if err := hubmaintenance.RequireTenant(ctx, selected); err != nil {
			return hubmaintenance.Outcome{}, err
		}
		return hubmaintenance.Outcome{Progress: true, Items: 1}, s.maintainGitHubReconciliationRecords(ctx)
	}}
}
func (s *Service) maintainGitHubPullRequestRefresh(ctx context.Context) error {
	return s.githubReconcileService().MaintainPullRequests(ctx)
}

func (s *Service) TenantReceiptMutation(ctx context.Context, scope hubscope.NativeScope, operation string, command tracker.Mutation, input, value any, apply func(tenantstore.Writer) error) (json.RawMessage, error) {
	if strings.TrimSpace(command.IdempotencyKey) == "" || len(command.IdempotencyKey) > 128 {
		return nil, hubapi.NativePublicInvalid("An idempotency key of at most 128 bytes is required")
	}
	if err := s.RecheckProjectRecordMutation(ctx, scope); err != nil {
		return nil, err
	}
	hash, err := hubapi.CommandHash(input)
	if err != nil {
		return nil, err
	}
	if raw, found, err := s.changeRecordReceipt(ctx, scope, operation, command.IdempotencyKey, hash); found || err != nil {
		return raw, err
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	content := eventstore.NewContent(s.RunDetailStore())
	now := s.config.Clock()
	receipt, err := content.PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: scope.Organization, ActorID: scope.Credential.ID, Operation: operation, CommandKey: command.IdempotencyKey, RequestHash: hash, CreatedAt: now, ResponseReplayUntilNs: now.Add(receiptstore.ReplayRetention).UnixNano()}, raw)
	if err != nil {
		return nil, err
	}
	var existing *eventstore.Receipt
	err = s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		previous, err := w.Receipt(ctx, scope.Credential.ID, operation, command.IdempotencyKey)
		if err == nil {
			if previous.RequestHash != hash {
				return hubapi.NativeConflict(0)
			}
			existing = &previous
			return nil
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err := apply(w); err != nil {
			return err
		}
		if scope.Credential.Hosted != nil {
			audit := projectRecordActor(scope).Audit
			audit.Event, audit.Route, audit.Status = "action", operation, http.StatusOK
			audit.RecordedAt = s.config.Clock()
			audit.RecordedAtNS = audit.RecordedAt.UnixNano()
			if _, err := w.RecordAccessAudit(ctx, audit); err != nil {
				return err
			}
		}
		_, err = w.PutReceipt(ctx, receipt)
		return err
	})
	if errors.Is(err, corestore.ErrRevisionConflict) || errors.Is(err, corestore.ErrUniqueViolation) {
		return nil, hubapi.NativeConflict(0)
	}
	if err != nil {
		return nil, hubapi.ProjectRecordError(err)
	}
	if existing != nil {
		return content.Receipt(ctx, *existing)
	}
	return raw, nil
}
