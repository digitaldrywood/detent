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
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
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
		Details:          s.runDetailStore,
		Now:              s.config.Clock,
		Jitter:           s.config.Deps().Jitter,
		LinkedSourceBase: linkedSourceBase,
		HostedBindingErr: ErrHostedDatabaseBinding,
		HasPlans:         func() bool { return s.database.plansService().Plans() != nil },
		Entitlement: func(ctx context.Context, r tenantstore.Reader, now time.Time) (hostedplans.HostedEntitlement, error) {
			return hubapi.FeatureResult(s.database.plansService().EntitlementRecord(ctx, r, now))
		},
		RequireFeature: func(ctx context.Context, r tenantstore.Reader, feature string, now time.Time) error {
			return hubapi.FromFeatureError(s.database.plansService().RequireFeatureRecord(ctx, r, feature, now))
		},
		RecheckMutation:               s.recheckProjectRecordMutation,
		ReadReceipt:                   s.authorizedChangeRecordReceipt,
		Mutate:                        s.tenantReceiptMutation,
		AuthorizeAccessScope:          s.authorizeAccessScope,
		AuthorizeWorkItemScope:        s.authorizeWorkItemRecordScope,
		ConfigurationRequestAuthority: s.configurationRequestAuthority,
		AuthorizeAttachmentLease:      s.authorizeAttachmentCommentLease,
		ReadProjectMetadata:           s.readProjectMetadata,
		ReadProjectRecord:             s.readProjectRecord,
		ProjectWorkflow:               s.projectRecordWorkflow,
		ReadTenantProjectPolicy:       s.readTenantProjectPolicy,
		ReadWorkItem:                  s.readWorkItemRecord,
		HydrateWorkItem:               s.hydrateWorkItemRecord,
		HydrateCanonical:              s.hydrateCanonicalWorkItemRecord,
		PrepareWorkItemFields:         s.prepareWorkItemFields,
		ValidateWorkItemFiling:        s.validateWorkItemRecordFilingTenant,
		PrepareLinkedComment:          s.prepareLinkedIssueComment,
		CreateNativeIssue:             s.createNativeIssueCommand,
		ApplyLinkedIssue:              s.applyLinkedIssueRecord,
		TransitionNativeIssue:         s.transitionNativeIssueTenant,
		ObserveScheduledRepair:        s.observeImportedScheduledRepair,
		ResolveOperatorAuth:           s.resolveOperatorChatAuthority,
		ProjectScopeFromContext: func(ctx context.Context) (hubscope.NativeScope, error) {
			return (hubProjectExecutor{s}).projectScope(ctx)
		},
		ReadNativeRuntime:        s.readNativeRuntime,
		ProjectOperationID:       projectOperationID,
		NativeIssueCreationOp:    nativeIssueCreationOperation,
		NativeIntegrationActor:   nativeIntegrationActor,
		ValidateLinkedSnapshot:   validateLinkedIssueSnapshot,
		ValidateImportProvenance: validateImportProvenance,
	})
}

func (s *Service) startGitHubImport(c echo.Context) error {
	var request startGitHubImportRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.invalidAPIRequest(c, err)
	}
	return s.nativeMutation(c, request.Mutation, request, nil)
}

func (s *Service) getGitHubImport(c echo.Context) error {
	result, err := s.readGitHubImportRecord(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("import"))
	if err != nil {
		return s.nativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, result)
}

func (s *Service) advanceGitHubImport(c echo.Context) error {
	var request struct {
		tracker.Mutation
		ExpectedRevision tracker.Revision `json:"expected_revision,string"`
	}
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.invalidAPIRequest(c, err)
	}
	id := c.Param("import")
	key := request.IdempotencyKey
	if key == "" {
		current, err := s.readGitHubImportRecord(c.Request().Context(), hubscope.NativeRequestScope(c), id)
		if err != nil {
			return s.nativeAPIError(c, err)
		}
		if current.Revision != request.ExpectedRevision {
			return s.nativeAPIError(c, hubapi.NativeConflict(current.Revision))
		}
		key = fmt.Sprintf("advance:%s:%d", id, request.ExpectedRevision)
	}
	result, err := s.advanceGitHubImportCommand(c.Request().Context(), hubscope.NativeRequestScope(c), id, request.ExpectedRevision, key)
	if err != nil {
		var failure *hubapi.NativeError
		if errors.As(err, &failure) && failure.Status == http.StatusTooManyRequests {
			current, readErr := s.readGitHubImportRecord(c.Request().Context(), hubscope.NativeRequestScope(c), id)
			if readErr != nil {
				return s.nativeAPIError(c, readErr)
			}
			return s.refusedAPIError(c, http.StatusTooManyRequests, failure.Code, "Import retry is not ready", current)
		}
		return s.nativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusOK, result)
}

func (s *Service) listGitHubImportRecords(c echo.Context) error {
	ctx := c.Request().Context()
	scope := hubscope.NativeRequestScope(c)
	id := c.Param("import")
	if _, err := s.readGitHubImportRecord(ctx, scope, id); err != nil {
		return s.nativeAPIError(c, err)
	}
	limit, cursor, key, err := s.nativePage(c)
	if err != nil {
		return s.nativeAPIError(c, err)
	}
	after, err := strconv.ParseInt("0"+cursor.After, 10, 64)
	if err != nil {
		return s.nativeAPIError(c, hubapi.NativePublicInvalid("Invalid import cursor"))
	}
	records, err := s.readGitHubImportRecords(ctx, scope, id, after, limit)
	if err != nil {
		return s.nativeAPIError(c, err)
	}
	result := tracker.Page[GitHubImportRecord]{Items: []GitHubImportRecord{}}
	for _, row := range records {
		if len(result.Items) == limit {
			result.NextCursor, err = encodeNativeCursor(cursor, key)
			if err != nil {
				return s.nativeAPIError(c, err)
			}
			break
		}
		record, err := s.decodeGitHubImportRecord(ctx, row)
		if err != nil {
			return s.nativeAPIError(c, err)
		}
		result.Items = append(result.Items, record)
		cursor.After = strconv.FormatInt(row.Sequence, 10)
	}
	return c.JSON(http.StatusOK, result)
}

func (s *Service) cutoverProject(c echo.Context) error {
	var request CutoverRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.invalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	scope.RequireHostedAdmin = true
	c.Set("native_scope", scope)
	return s.nativeMutation(c, request.Mutation, request, nil)
}

func (s *Service) projectNativeSummary(c echo.Context) error {
	var request projectNativeSummaryRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.invalidAPIRequest(c, err)
	}
	return s.nativeMutation(c, request.Mutation, request, nil)
}

func (s *Service) getGitHubBatch(c echo.Context) error {
	view, err := s.projectGitHubBatch(c.Request().Context(), hubscope.NativeRequestScope(c))
	if err != nil {
		return s.nativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, view)
}

func (s *Service) commandGitHubBatch(c echo.Context) error {
	var request tracker.GitHubBatchCommand
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.invalidAPIRequest(c, err)
	}
	return s.nativeMutation(c, request.Mutation, request, nil)
}

func (s *Service) reportGitHubBatch(c echo.Context) error {
	var request tracker.GitHubBatchResult
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.invalidAPIRequest(c, err)
	}
	scope := hubscope.NativeRequestScope(c)
	raw, err := s.reportGitHubBatchRecord(c.Request().Context(), scope, nativeOperation(scope, http.MethodPost, "/onboarding/issue-intake/result"), request)
	if err != nil {
		return s.nativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusOK, raw)
}

func (s *Service) getNativeGitHubTimings(c echo.Context) error {
	data, err := s.githubImportService().ReadNativeGitHubTimings(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("item"), c.QueryParams())
	if err != nil {
		return s.nativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, data)
}

func (s *Service) readGitHubImportRecord(ctx context.Context, scope hubscope.NativeScope, id string) (GitHubImport, error) {
	return s.githubImportService().ReadImportRecord(ctx, scope, id)
}
func (s *Service) readGitHubImportRecords(ctx context.Context, scope hubscope.NativeScope, id string, after int64, limit int) ([]projectstore.GitHubImportRecord, error) {
	return s.githubImportService().ListImportRecords(ctx, scope, id, after, limit)
}
func (s *Service) decodeGitHubImportRecord(ctx context.Context, row projectstore.GitHubImportRecord) (GitHubImportRecord, error) {
	return s.githubImportService().DecodeImportRecord(ctx, row)
}
func (s *Service) startGitHubImportRecord(ctx context.Context, scope hubscope.NativeScope, operation string, request startGitHubImportRequest) (json.RawMessage, error) {
	return s.githubImportService().StartImportRecord(ctx, scope, operation, request)
}
func (s *Service) advanceGitHubImportCommand(ctx context.Context, scope hubscope.NativeScope, id string, revision tracker.Revision, key string) (json.RawMessage, error) {
	return s.githubImportService().AdvanceImportRecord(ctx, scope, id, revision, key)
}
func (s *Service) cutoverProjectRecordCommand(ctx context.Context, scope hubscope.NativeScope, options hubapi.NativeCommandOptions, request CutoverRequest) (json.RawMessage, error) {
	return s.githubImportService().CutoverProjectRecordCommand(ctx, scope, options, request)
}
func (s *Service) prepareNativeSourceSummary(ctx context.Context, scope hubscope.NativeScope, item tracker.NativeWorkItemID, repository string, number int, key, body string, closeSource bool, stateReason string) (projectstore.GitHubOutbound, error) {
	return s.githubImportService().PrepareNativeSourceSummary(ctx, scope, item, repository, number, key, body, closeSource, stateReason)
}
func (s *Service) projectNativeSummaryRecordCommand(ctx context.Context, scope hubscope.NativeScope, options hubapi.NativeCommandOptions, request projectNativeSummaryRequest) (json.RawMessage, error) {
	return s.githubImportService().ProjectNativeSummaryRecordCommand(ctx, scope, options, request)
}
func (s *Service) projectGitHubBatch(ctx context.Context, scope hubscope.NativeScope) (githubBatchView, error) {
	return s.githubImportService().ProjectBatch(ctx, scope)
}
func (s *Service) loadGitHubBatchRecord(ctx context.Context, scope hubscope.NativeScope) (*tracker.GitHubBatch, error) {
	return s.githubImportService().LoadBatchRecord(ctx, scope)
}
func (s *Service) commandGitHubBatchRecord(ctx context.Context, scope hubscope.NativeScope, operation string, request tracker.GitHubBatchCommand) (json.RawMessage, error) {
	return s.githubImportService().CommandBatchRecord(ctx, scope, operation, request)
}
func (s *Service) importGitHubSnapshotRecord(ctx context.Context, scope hubscope.NativeScope, key string, preview tracker.GitHubIssuePreview, snapshot tracker.GitHubIssueSnapshot, state string, labels []string) (tracker.NativeIssue, error) {
	return s.githubImportService().ImportSnapshotRecord(ctx, scope, key, preview, snapshot, state, labels)
}
func (s *Service) advanceGitHubBatchRecord(ctx context.Context, scope hubscope.NativeScope) error {
	return s.githubImportService().AdvanceBatchRecord(ctx, scope)
}
func (s *Service) readGitHubBatchTaskRecord(ctx context.Context, scope hubscope.NativeScope) (*tracker.GitHubBatchTask, bool, error) {
	return s.githubImportService().ReadBatchTaskRecord(ctx, scope)
}
func (s *Service) reportGitHubBatchRecord(ctx context.Context, scope hubscope.NativeScope, operation string, request tracker.GitHubBatchResult) (json.RawMessage, error) {
	return s.githubImportService().ReportBatchRecord(ctx, scope, operation, request)
}
func (s *Service) maintainGitHubBatches(ctx context.Context) error {
	return s.githubImportService().MaintainBatches(ctx)
}
func (s *Service) gitHubIntegrationScope(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID) (hubscope.NativeScope, error) {
	return s.githubImportService().IntegrationScope(ctx, organization, project)
}
func (s *Service) requireGitHubPolicyRecord(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope) error {
	return s.githubImportService().RequirePolicyRecord(ctx, w, scope)
}
func (s *Service) applyScheduledRepairRecord(ctx context.Context, scope hubscope.NativeScope, issue *tracker.NativeIssue) error {
	return s.githubImportService().ApplyScheduledRepair(ctx, scope, issue)
}
func (s *Service) fetchLinkedSnapshot(ctx context.Context, scope hubscope.NativeScope, sourceURL string) (*tracker.GitHubIssueSnapshot, error) {
	return s.githubImportService().FetchLinkedSnapshot(ctx, scope, sourceURL)
}
func validateNativeGitHubScope(scope *tracker.NativeGitHubScope) error {
	return githubimport.ValidateNativeGitHubScope(scope)
}
func cutoverSourceReference(issue tracker.NativeIssue) (string, int, error) {
	return githubimport.CutoverSourceReference(issue)
}
func batchIssueDestination(states []tracker.NativeState, batch *tracker.GitHubBatch, preview tracker.GitHubIssuePreview) (string, []string, error) {
	return githubimport.BatchIssueDestination(states, batch, preview)
}
func (s *Service) gitHubBatchRequestAuthority(ctx context.Context, reader tenantstore.Reader, scope hubscope.NativeScope, requireAdminKey bool) error {
	return s.githubImportService().BatchRequestAuthority(ctx, reader, scope, requireAdminKey)
}
func (s *Service) requireGitHubBatchRunner(ctx context.Context, reader tenantstore.Reader, scope hubscope.NativeScope, runner, repository string, now time.Time) error {
	return s.githubImportService().RequireBatchRunner(ctx, reader, scope, runner, repository, now)
}

func (s *Service) githubReconcileService() *githubreconcile.Service {
	var organization tracker.OrganizationID
	if s.database != nil {
		organization = s.database.hostedOrganization
	}
	return githubreconcile.New(githubreconcile.Deps{
		Repository: s.config.TenantRepository, Organization: organization, Backend: s.config.ReconcileBackend, Importer: s.config.ImportBackend, Ready: s.database != nil, Unavailable: hubapi.ErrPostgresFeatureUnavailable, Now: s.config.Clock, Jitter: s.config.Deps().Jitter, Interval: s.config.ReconcileInterval,
		Integration: func(ctx context.Context, org tracker.OrganizationID, project tracker.ProjectID) (githubreconcile.Integration, error) {
			scope, err := s.gitHubIntegrationScope(ctx, org, project)
			return githubreconcile.Integration{Repository: scope.IntegrationRepository, Apply: func(ctx context.Context, item tracker.NativeWorkItemID, operation string, request tracker.GitHubIntake) error {
				_, err := s.applyLinkedIssueRecord(ctx, scope, item, operation, request)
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

func (s *Service) tenantReceiptMutation(ctx context.Context, scope hubscope.NativeScope, operation string, command tracker.Mutation, input, value any, apply func(tenantstore.Writer) error) (json.RawMessage, error) {
	if strings.TrimSpace(command.IdempotencyKey) == "" || len(command.IdempotencyKey) > 128 {
		return nil, hubapi.NativePublicInvalid("An idempotency key of at most 128 bytes is required")
	}
	if err := s.recheckProjectRecordMutation(ctx, scope); err != nil {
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
	content := eventstore.NewContent(s.runDetailStore())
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
		if err := s.authorizeAccessScope(ctx, w, scope, true); err != nil {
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
