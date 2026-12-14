package githubimport

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) BatchRequestAuthority(ctx context.Context, reader tenantstore.Reader, scope hubscope.NativeScope, requireAdminKey bool) error {
	return s.batchRequestAuthority(ctx, reader, scope, requireAdminKey)
}

func (s *Service) RequireBatchRunner(ctx context.Context, reader tenantstore.Reader, scope hubscope.NativeScope, runner, repository string, now time.Time) error {
	return s.requireBatchRunner(ctx, reader, scope, runner, repository, now)
}

func (s *Service) batchRequestAuthority(ctx context.Context, reader tenantstore.Reader, scope hubscope.NativeScope, requireAdminKey bool) error {
	if requireAdminKey {
		return s.deps.Auth.ConfigurationRequestAuthority(ctx, reader, scope, s.deps.Now(), "github_intake")
	}
	if scope.Credential.Runner.RunnerID != "" {
		return hubapi.NativeNotFound()
	}
	if scope.Credential.Hosted != nil {
		if scope.Credential.HostedRole != "owner" && scope.Credential.HostedRole != "admin" {
			return hubapi.NativeNotFound()
		}
	} else if scope.Credential.Scope != hubapi.APIScopeAdmin {
		return hubapi.NativeNotFound()
	}
	scope.RequireHostedAdmin = false
	return s.deps.Auth.AuthorizeWorkItemRecordScope(ctx, reader, scope)
}

func (s *Service) bindBatchIssuer(ctx context.Context, scope hubscope.NativeScope, record *batchRecord) (hubscope.NativeScope, error) {
	if record.Issuer == nil || !record.Issuer.Valid() || record.Issuer.OrganizationID != string(scope.Organization) || record.RequestedBy == nil {
		return scope, &hubapi.NativeError{Code: "intake_authority_unavailable", Message: "Confirm the intake with current operator authority before continuing", Status: http.StatusConflict, PublicMessage: true}
	}
	authority, err := s.deps.Auth.ResolveOperatorChatAuthority(ctx, record.Issuer.Identity, record.Issuer.Origin)
	if err != nil {
		return scope, err
	}
	required := apikey.ScopeWrite
	if record.RequireAdminKey {
		required = apikey.ScopeAdmin
	}
	if err := authority.Check(ctx, operatortool.Requirement{Scope: required, OrganizationID: string(scope.Organization), ProjectID: string(scope.Project)}); err != nil {
		return scope, err
	}
	issuer, err := s.deps.Auth.ProjectScopeFromContext(authority.BindContext(ctx))
	if err != nil {
		return scope, err
	}
	issuer.Project = scope.Project
	issuer.RequireHostedAdmin = record.RequireAdminKey
	actor := issuer.Actor()
	if actor.Kind != record.RequestedBy.Kind || actor.PrincipalID != record.RequestedBy.PrincipalID {
		return scope, operatortool.ErrAccessDenied
	}
	scope.GitHubIntakeRevision = &hubscope.GitHubIntakeRevision{BatchID: record.ID, Revision: record.Revision, Issuer: record.Issuer, Authority: &issuer, FallbackRunner: record.FallbackRunnerID, RequireAdminKey: record.RequireAdminKey}
	scope.SourceActor = record.RequestedBy
	return scope, nil
}

func (s *Service) requireBatchRunner(ctx context.Context, reader tenantstore.Reader, scope hubscope.NativeScope, runner, repository string, now time.Time) error {
	if runner == "" {
		return intakeInvalid("Select an active enrolled runner with a recent matching checkout report")
	}
	if err := s.deps.Auth.AuthorizeAccessScope(ctx, reader, scope, true); err != nil {
		return err
	}
	identity, err := reader.RunnerIdentity(ctx, runner)
	if err != nil {
		return err
	}
	credential, err := reader.AccessCredential(ctx, identity.TokenID)
	if err != nil {
		return err
	}
	if identity.OrganizationID != scope.Organization || identity.State != "active" || identity.RemovedAt != nil || !now.Before(identity.ExpiresAt) || !slices.Contains(identity.Operations, "heartbeat") || credential.RevokedAt != nil || credential.ExpiresAt != nil && !now.Before(*credential.ExpiresAt) || credential.CreatedAt.After(now) || credential.Scope != "worker" || credential.Kind != "service" {
		return intakeInvalid("Select an active enrolled runner with a recent matching checkout report")
	}
	if scope.Credential.Runner.RunnerID != "" && (scope.Credential.Runner.RunnerID != runner || scope.Credential.ID != identity.TokenID || scope.Credential.Runner.MachineID != identity.MachineID) {
		return hubapi.NativeNotFound()
	}
	allowed, err := reader.RunnerProjectAuthorized(ctx, runner, scope.Project, now)
	if err != nil {
		return err
	}
	if !allowed {
		return hubapi.NativeNotFound()
	}
	checkout, err := reader.RunnerCheckoutReport(ctx, runner, scope.Project)
	if err != nil {
		return err
	}
	if checkout.OrganizationID != scope.Organization || checkout.RunnerID != runner || checkout.ProjectID != scope.Project || !strings.EqualFold(checkout.Repository, repository) || !checkout.ReportedAt.After(now.Add(-5*time.Minute)) {
		return intakeInvalid("Select an active enrolled runner with a recent matching checkout report")
	}
	return nil
}

func buildBatchTask(scope hubscope.NativeScope, batch *tracker.GitHubBatch) (*tracker.GitHubBatchTask, bool, error) {
	if batch.HubOwned {
		return nil, false, nil
	}
	if batch.Status == "discovering" {
		return &tracker.GitHubBatchTask{ProjectID: scope.Project, BatchID: batch.ID, Revision: batch.Revision, Discovery: &batch.Discovery}, true, nil
	}
	if batch.Status != "importing" {
		return nil, false, nil
	}
	indexes := batchPreviewIndexes(batch.Page.Issues)
	var previews []tracker.GitHubIssuePreview
	for _, item := range batch.Items {
		if item.Status != "pending" {
			continue
		}
		index, ok := indexes[item.Number]
		if !ok {
			return nil, false, eventstore.ErrInvalidRecord
		}
		previews = append(previews, batch.Page.Issues[index])
		if len(previews) == batchMaintenanceLimit {
			break
		}
	}
	if len(previews) == 0 {
		return nil, false, nil
	}
	return &tracker.GitHubBatchTask{ProjectID: scope.Project, BatchID: batch.ID, Revision: batch.Revision, Item: &previews[0], Items: previews}, true, nil
}

func (s *Service) ReadBatchTaskRecord(ctx context.Context, scope hubscope.NativeScope) (*tracker.GitHubBatchTask, bool, error) {
	if scope.Project == "" {
		return nil, false, nil
	}
	record, err := s.loadBatchState(ctx, scope)
	if errors.Is(err, corestore.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if record.HubOwned || record.RunnerID != scope.Credential.Runner.RunnerID || record.Status != "discovering" && record.Status != "importing" {
		return nil, false, nil
	}
	background, err := s.IntegrationScope(ctx, scope.Organization, scope.Project)
	if err != nil {
		return nil, false, err
	}
	background, err = s.bindBatchIssuer(ctx, background, record)
	if err != nil {
		var unavailable *hubapi.NativeError
		if errors.Is(err, operatortool.ErrAccessDenied) || errors.Is(err, auth.ErrHostedIdentity) || errors.As(err, &unavailable) && unavailable.Code == "intake_authority_unavailable" {
			return nil, false, nil
		}
		return nil, false, err
	}
	if err := s.deps.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
		if err := s.batchRequestAuthority(ctx, reader, *background.GitHubIntakeRevision.Authority, background.GitHubIntakeRevision.RequireAdminKey); err != nil {
			return err
		}
		return s.requireBatchRunner(ctx, reader, scope, record.RunnerID, record.Discovery.Repository, s.deps.Now())
	}); err != nil {
		return nil, false, err
	}
	return buildBatchTask(scope, &record.GitHubBatch)
}

func (s *Service) reconcileRunnerBatch(ctx context.Context, scope hubscope.NativeScope, batch *tracker.GitHubBatch) error {
	project, err := s.deps.Projects.ReadProjectRecord(ctx, scope)
	if err != nil {
		return err
	}
	if project.Settings.Intake != "manual" {
		return corestore.ErrNotFound
	}
	if err := s.deps.Repository.ReadTenant(ctx, scope.Organization, corestore.Background, func(reader tenantstore.Reader) error {
		return s.requireBatchRunner(ctx, reader, scope, batch.RunnerID, batch.Discovery.Repository, s.deps.Now())
	}); err != nil {
		return err
	}
	changed := false
	if batch.Status == "importing" {
		indexes := batchPreviewIndexes(batch.Page.Issues)
		processed := 0
		for index := range batch.Items {
			item := &batch.Items[index]
			if item.Status != "pending" {
				continue
			}
			if processed == batchMaintenanceLimit {
				break
			}
			processed++
			previewIndex, ok := indexes[item.Number]
			if !ok {
				return eventstore.ErrInvalidRecord
			}
			original := *item
			_, _, err := s.prepareBatchItem(ctx, scope, project, batch, item, batch.Page.Issues[previewIndex])
			if err != nil {
				return err
			}
			changed = changed || original.WorkItemID != item.WorkItemID || original.Status != item.Status || hubapi.StringValue(original.UnmappedProjectStatus) != hubapi.StringValue(item.UnmappedProjectStatus)
		}
		previous := batch.Status
		finishBatchItems(batch)
		changed = changed || previous != batch.Status
	}
	if changed {
		return s.saveBatchRecord(ctx, scope, batch)
	}
	return s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Background, func(writer tenantstore.Writer) error {
		intake, ok := writer.(projectstore.GitHubIntakeWriter)
		if !ok {
			return errors.New("tenant writer does not support GitHub intake")
		}
		return intake.DeferGitHubIntake(ctx, scope.Project, s.deps.Now(), s.deps.Jitter())
	})
}

func (s *Service) ReportBatchRecord(ctx context.Context, scope hubscope.NativeScope, operation string, request tracker.GitHubBatchResult) (json.RawMessage, error) {
	hash, err := hubapi.CommandHash(request)
	if err != nil {
		return nil, err
	}
	record, err := s.loadBatchState(ctx, scope)
	if err != nil {
		return nil, err
	}
	batch := &record.GitHubBatch
	if batch.HubOwned || batch.RunnerID != scope.Credential.Runner.RunnerID || batch.ID != request.BatchID {
		return nil, hubapi.NativeNotFound()
	}
	if err := validateBatchDiagnostic(request.Error, request.RetryAt); err != nil {
		return nil, err
	}
	background, err := s.IntegrationScope(ctx, scope.Organization, scope.Project)
	if err != nil {
		return nil, err
	}
	background, err = s.bindBatchIssuer(ctx, background, record)
	if err != nil {
		return nil, err
	}
	background.GitHubIntakeRevision.Reporter = &scope
	if err := s.deps.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
		return s.requireBatchRunner(ctx, reader, scope, batch.RunnerID, batch.Discovery.Repository, s.deps.Now())
	}); err != nil {
		return nil, err
	}
	if raw, found, err := s.deps.Auth.AuthorizedChangeRecordReceipt(ctx, scope, operation, request.IdempotencyKey, hash); found || err != nil {
		return raw, err
	}
	if batch.Revision != request.Revision {
		return nil, hubapi.NativeConflict(tracker.Revision(batch.Revision))
	}
	project, err := s.deps.Projects.ReadProjectRecord(ctx, background)
	if err != nil {
		return nil, err
	}
	if project.Settings.Intake != "manual" {
		return nil, intakeInvalid("Manual intake is disabled")
	}
	expected := batch.Revision
	switch batch.Status {
	case "discovering":
		if request.Error != "" {
			batch.Status, batch.Error, batch.RetryAt = "discovery_failed", request.Error, request.RetryAt
		} else {
			if request.Page == nil {
				return nil, hubapi.NativePublicInvalid("Invalid source discovery page")
			}
			if batch.Automatic && request.Page.Total > batchLimit(batch) {
				batch.Status, batch.Error, batch.Page.Total = "discovery_failed", "Repository exceeds the plan's per-job import limit; select a label filter or upgrade", request.Page.Total
			} else {
				if err := validateBatchPage(batch, *request.Page); err != nil {
					return nil, err
				}
				batch.Page.Issues = append(batch.Page.Issues, request.Page.Issues...)
				batch.Page.Total, batch.Page.NextCursor = request.Page.Total, request.Page.NextCursor
				batch.Status = "preview"
				if batch.Automatic {
					for _, preview := range request.Page.Issues {
						batch.Items = append(batch.Items, tracker.GitHubBatchItem{Number: preview.Number, Status: "pending"})
					}
					batch.Status = "importing"
				}
			}
		}
	case "importing":
		results := request.Results
		if len(results) == 0 {
			if request.Number == 0 && request.Error != "" {
				for _, item := range batch.Items {
					if item.Status == "pending" {
						results = append(results, tracker.GitHubBatchItemResult{Number: item.Number, Error: request.Error, RetryAt: request.RetryAt})
					}
					if len(results) == batchMaintenanceLimit {
						break
					}
				}
			} else {
				results = []tracker.GitHubBatchItemResult{{Number: request.Number, Snapshot: request.Snapshot, Error: request.Error, RetryAt: request.RetryAt}}
			}
		}
		if len(results) == 0 || len(results) > batchMaintenanceLimit {
			return nil, hubapi.NativePublicInvalid("At most 100 intake results per page are required")
		}
		selected := make(map[int]int, len(batch.Items))
		for index, item := range batch.Items {
			if item.Status == "pending" {
				if _, exists := selected[item.Number]; !exists {
					selected[item.Number] = index
				}
			}
		}
		previews := batchPreviewIndexes(batch.Page.Issues)
		seen := make(map[int]bool, len(results))
		for _, result := range results {
			index, ok := selected[result.Number]
			if !ok || seen[result.Number] {
				return nil, hubapi.NativePublicInvalid("No pending selected issue")
			}
			seen[result.Number] = true
			if err := validateBatchDiagnostic(result.Error, result.RetryAt); err != nil {
				return nil, err
			}
			item := &batch.Items[index]
			if result.Error != "" {
				item.Status, item.Error, item.RetryAt = "failed", result.Error, result.RetryAt
			} else {
				previewIndex, ok := previews[item.Number]
				if !ok {
					return nil, eventstore.ErrInvalidRecord
				}
				preview := batch.Page.Issues[previewIndex]
				if result.Snapshot == nil || result.Snapshot.Provenance.Provider != "github" || result.Snapshot.Provenance.ExternalID != preview.ID {
					return nil, hubapi.NativePublicInvalid("Snapshot stable source identity does not match preview")
				}
				_, ok, itemErr := s.prepareBatchItem(ctx, background, project, batch, item, preview)
				if itemErr == nil && ok {
					itemErr = s.completeBatchSnapshot(ctx, background, batch, item, preview, *result.Snapshot)
				}
				if itemErr != nil {
					var invalid *hubapi.NativeError
					if !errors.As(itemErr, &invalid) || invalid.Status != http.StatusUnprocessableEntity {
						return nil, itemErr
					}
					item.Status = "failed"
					item.Error, item.RetryAt = batchSourceFailure(itemErr, s.deps.Now(), time.Time{})
				} else {
					batch.Page.Issues[previewIndex].Body = ""
					batch.Page.Issues[previewIndex].Snapshot = nil
				}
			}
			if result.RetryAt != "" {
				for index := range batch.Items {
					if batch.Items[index].Status == "pending" && !seen[batch.Items[index].Number] {
						batch.Items[index].Status, batch.Items[index].Error, batch.Items[index].RetryAt = "failed", "Source intake stopped at rate limit", result.RetryAt
					}
				}
			}
		}
		finishBatchItems(batch)
	default:
		return nil, hubapi.NativePublicInvalid("Intake has no outstanding source request")
	}
	batch.Revision++
	row, err := s.prepareBatchRecord(ctx, background, batch)
	if err != nil {
		return nil, err
	}
	next, _, err := buildBatchTask(scope, batch)
	if err != nil {
		return nil, err
	}
	receipt := tracker.GitHubBatchReceipt{Revision: batch.Revision, Status: batch.Status, Next: next}
	return s.deps.Auth.TenantReceiptMutation(ctx, scope, operation, request.Mutation, request, receipt, func(writer tenantstore.Writer) error {
		if err := s.requireBatchRunner(ctx, writer, scope, batch.RunnerID, batch.Discovery.Repository, s.deps.Now()); err != nil {
			return err
		}
		if err := s.batchRequestAuthority(ctx, writer, *background.GitHubIntakeRevision.Authority, background.GitHubIntakeRevision.RequireAdminKey); err != nil {
			return err
		}
		if err := writer.LockWorkItemProject(ctx, scope.Project); err != nil {
			return err
		}
		version, err := writer.ProjectVersion(ctx, scope.Project)
		if err != nil {
			return err
		}
		if version.SettingsRevision != project.Settings.Revision {
			return corestore.ErrRevisionConflict
		}
		batches, ok := writer.(projectstore.IntakeBatchWriter)
		if !ok {
			return errors.New("tenant writer does not support intake batches")
		}
		return batches.SaveProjectIntakeBatch(ctx, row, expected)
	})
}
