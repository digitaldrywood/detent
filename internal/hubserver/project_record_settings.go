package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/artifact"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/orgsettings"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/readableurl"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) planProjectRecordSettings(ctx context.Context, record projectstore.Record, request updateProjectIntegrationRequest) (projectstore.Record, error) {
	current := projectIntegrationRecord(record)
	if current.Revision != request.ExpectedRevision {
		return record, hubapi.NativeConflict(current.Revision)
	}
	automatic := record.Core.Profile == "native" && (record.Settings.Repository != "" || record.Settings.CheckoutRepository != "")
	preserve := automatic && request.Intake == ""
	if (!preserve && request.Intake != "disabled" && request.Intake != "manual") || (request.Projection != "disabled" && request.Projection != "summary") {
		return record, hubapi.NativePublicInvalid("Intake must be disabled or manual; projection must be disabled or summary")
	}
	completed, err := archivePeriod(request.ArchiveCompletedAfterDays, current.ArchiveCompletedAfterDays)
	if err != nil {
		return record, err
	}
	cancelled, err := archivePeriod(request.ArchiveCancelledAfterDays, current.ArchiveCancelledAfterDays)
	if err != nil {
		return record, err
	}
	if record.Settings.Repository == "" && ((!preserve && request.Intake != "disabled" && !automatic) || request.Projection != "disabled" || request.RepositoryEnabled) {
		return record, hubapi.NativePublicInvalid("Attach a GitHub repository before enabling intake, summaries or repository integration")
	}
	if current.Profile == "github_compatible" && request.Projection != "disabled" {
		return record, hubapi.NativePublicInvalid("Summary projection requires native authority; use explicit cutover first")
	}
	if request.States != nil && request.WorkflowMarkdown != nil {
		return record, hubapi.NativeWorkflowInvalid("Supply workflow_markdown or states, not both")
	}
	if (request.States != nil || request.WorkflowMarkdown != nil) && current.WorkflowSource != "" {
		return record, hubapi.NativeWorkflowInvalid("Workflow is controlled by the repository; edit its definition and approve the new repository policy")
	}
	if (request.States != nil || request.WorkflowMarkdown != nil) && current.Profile != "native" {
		return record, hubapi.NativePublicInvalid("Compatibility project workflow is externally owned")
	}
	var states *[]tracker.NativeState
	if request.WorkflowMarkdown != nil {
		if len(*request.WorkflowMarkdown) > 128*1024 {
			return record, hubapi.NativeWorkflowInvalid("Workflow Markdown is limited to 128 KiB")
		}
		workflow, err := workflowconfig.ParseProjectDefinition(workflowconfig.ProjectDefinitionSources{WorkflowPath: "Cloud WORKFLOW.md", Workflow: []byte(*request.WorkflowMarkdown)})
		if err != nil {
			return record, hubapi.NativeWorkflowInvalid(err.Error())
		}
		if workflow.Config.Tracker.Kind != workflowconfig.TrackerHubNative {
			return record, hubapi.NativeWorkflowInvalid("Cloud workflow must use tracker.kind hub_native")
		}
		if err := workflow.Config.Validate(); err != nil {
			return record, hubapi.NativeWorkflowInvalid(err.Error())
		}
		if err := workflow.Config.ValidateNativeWorkflow(); err != nil {
			return record, hubapi.NativeWorkflowInvalid(err.Error())
		}
		value := workflow.Config.NativeWorkflowStates()
		states = &value
		raw, err := json.Marshal(*request.WorkflowMarkdown)
		if err != nil {
			return record, err
		}
		ref, err := eventstore.NewContent(s.RunDetailStore()).PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: record.Core.OrganizationID}, raw)
		if err != nil {
			return record, err
		}
		record.Settings.WorkflowKey, record.Settings.WorkflowSHA256, record.Settings.WorkflowBytes, record.Settings.WorkflowContentBytes = ref.PayloadObjectKey, ref.PayloadSHA256, ref.PayloadBytes, ref.PayloadContentBytes
	}
	if request.States != nil {
		if record.Settings.WorkflowKey != "" {
			return record, hubapi.NativeWorkflowInvalid("Workflow is authored in Markdown; update workflow_markdown instead of competing state arrays")
		}
		states = request.States
	}
	if states != nil {
		record.States = hubrecords.NativeTriageStates(*states)
		if err := hubrecords.ValidateNativeStates(record.States); err != nil {
			return record, err
		}
	}
	record.Settings.ArchiveCompletedAfterDays = nil
	if completed != nil {
		record.Settings.ArchiveCompletedAfterDays = new(int64(*completed))
	}
	record.Settings.ArchiveCancelledAfterDays = nil
	if cancelled != nil {
		record.Settings.ArchiveCancelledAfterDays = new(int64(*cancelled))
	}
	if request.AgingEnabled != nil {
		record.Settings.AgingEnabled = *request.AgingEnabled
	}
	if request.DuplicateChallenge != nil {
		record.Settings.DuplicateChallenge = *request.DuplicateChallenge
	}
	if !preserve {
		record.Settings.Intake = request.Intake
	}
	record.Settings.Projection = request.Projection
	record.Settings.RepositoryEnabled = request.RepositoryEnabled
	return record, nil
}

func projectIntegrationChanges(current projectstore.Record, request updateProjectIntegrationRequest) bool {
	preserve := current.Core.Profile == "native" && (current.Settings.Repository != "" || current.Settings.CheckoutRepository != "") && request.Intake == ""
	return request.States != nil || request.WorkflowMarkdown != nil || (!preserve && request.Intake != current.Settings.Intake) || request.Projection != current.Settings.Projection || request.RepositoryEnabled != current.Settings.RepositoryEnabled
}

func isMissingSettingsBlobError(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	return errors.Is(err, artifact.ErrMissing) || errors.Is(err, fs.ErrNotExist)
}

func (s *Service) projectRecordModel(ctx context.Context, settings projectstore.Settings, models ...policystore.OrganizationModels) (cloudModelSelection, error) {
	return s.hydrateProjectRecordModel(ctx, settings, false, models...)
}

func (s *Service) hydrateProjectRecordModel(ctx context.Context, settings projectstore.Settings, tolerateMissingSettings bool, models ...policystore.OrganizationModels) (cloudModelSelection, error) {
	var inherited cloudModelSelection
	var orgRaw []byte
	var err error
	if len(models) > 0 {
		inherited, orgRaw, err = s.organizationModelsFromRecordRaw(ctx, settings.OrganizationID, models[0])
	} else {
		inherited, orgRaw, err = s.readOrganizationModelsRaw(ctx, settings.OrganizationID)
	}
	if err != nil {
		return cloudModelSelection{}, err
	}
	result := cloudModelSelection{Revision: tracker.Revision(settings.ModelRevision)}
	var override workflowconfig.ModelSelection
	if settings.ModelKey != "" {
		v := settings
		raw, err := eventstore.NewContent(s.RunDetailStore()).Receipt(ctx, eventstore.Receipt{OrganizationID: settings.OrganizationID, PayloadObjectKey: v.ModelKey, PayloadSHA256: v.ModelSHA256, PayloadBytes: v.ModelBytes, PayloadContentBytes: v.ModelContentBytes})
		if err != nil {
			if tolerateMissingSettings && isMissingSettingsBlobError(err) {
				if s.config.Logger != nil {
					s.config.Logger.WarnContext(ctx, "project model settings blob missing", "organization_id", settings.OrganizationID, "project_id", settings.ProjectID, "model_key", settings.ModelKey, "error", err)
				}
				result.Effective = workflowconfig.ResolveCloudModelSelection(inherited.Effective, override)
				result.Configured = inherited.Configured
				return result, nil
			}
			return result, err
		}
		override, err = workflowconfig.UnmarshalStoredModelSelectionWithBases(raw, orgsettings.LegacyModelDefaultsRaw(), orgRaw)
		if err != nil {
			return result, err
		}
		result.Selection = &override
	}
	result.Effective = workflowconfig.ResolveCloudModelSelection(inherited.Effective, override)
	result.Configured = inherited.Configured || result.Selection != nil
	return result, nil
}

func (s *Service) planProjectRecordModel(ctx context.Context, record projectstore.Record, request cloudModelSelectionRequest) (projectstore.Record, any, error) {
	if request.ExpectedRevision != tracker.Revision(record.Settings.ModelRevision) {
		return record, nil, hubapi.NativeConflict(tracker.Revision(record.Settings.ModelRevision))
	}
	inherited, orgRaw, err := s.readOrganizationModelsRaw(ctx, record.Core.OrganizationID)
	if err != nil {
		return record, nil, err
	}
	var override workflowconfig.ModelSelection
	var savedSelection *workflowconfig.ModelSelection
	var raw []byte
	prevEffective := inherited.Effective
	if request.Selection != nil {
		if record.Settings.ModelKey != "" {
			prevRaw, err := eventstore.NewContent(s.RunDetailStore()).Receipt(ctx, eventstore.Receipt{OrganizationID: record.Core.OrganizationID, PayloadObjectKey: record.Settings.ModelKey, PayloadSHA256: record.Settings.ModelSHA256, PayloadBytes: record.Settings.ModelBytes, PayloadContentBytes: record.Settings.ModelContentBytes})
			if err != nil {
				return record, nil, err
			}
			prevOverride, err := workflowconfig.UnmarshalStoredModelSelectionWithBases(prevRaw, orgsettings.LegacyModelDefaultsRaw(), orgRaw)
			if err != nil {
				return record, nil, err
			}
			prevEffective = workflowconfig.ResolveCloudModelSelection(inherited.Effective, prevOverride)
		}
		cleaned := *request.Selection
		cleaned.Sources = nil
		submitted := cleaned
		submitted.Enabled = new(false)
		if problems := submitted.ValidatePreservingStageBackends(inherited.Effective, prevEffective); len(problems) > 0 {
			return record, nil, hubapi.NativePublicInvalid(strings.Join(problems, "; "))
		}
		candidateEffective := workflowconfig.ResolveCloudModelSelection(inherited.Effective, cleaned)
		for name := range cleaned.Stages {
			allowed := prevEffective.StageAllowedBackends(name)
			if allowed == "" {
				continue
			}
			stage := candidateEffective.Stages[name]
			if stageTrimmed(stage.Backend) != "" || (stageTrimmed(stage.Model) == "" && stageTrimmed(stage.Effort) == "") {
				continue
			}
			if !sameModelSelectionStage(stage, prevEffective.Stages[name]) {
				continue
			}
			if cleaned.Sources == nil {
				cleaned.Sources = map[string]string{}
			}
			cleaned.Sources[workflowconfig.StageAllowedBackendsKey(name)] = allowed
		}
		raw, err = workflowconfig.MarshalStoredModelSelection(cleaned)
		if err != nil {
			return record, nil, err
		}
		override, err = workflowconfig.UnmarshalStoredModelSelectionWithBases(raw, orgsettings.LegacyModelDefaultsRaw(), orgRaw)
		if err != nil {
			return record, nil, err
		}
		savedSelection = &override
	}
	effective := workflowconfig.ResolveCloudModelSelection(inherited.Effective, override)
	if problems := effective.ValidatePreservingStageBackends(inherited.Effective, prevEffective); len(problems) > 0 {
		return record, nil, hubapi.NativePublicInvalid(strings.Join(problems, "; "))
	}
	record.Settings.ModelKey, record.Settings.ModelSHA256, record.Settings.ModelBytes, record.Settings.ModelContentBytes = "", "", 0, 0
	if savedSelection != nil {
		ref, err := eventstore.NewContent(s.RunDetailStore()).PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: record.Core.OrganizationID}, raw)
		if err != nil {
			return record, nil, err
		}
		record.Settings.ModelKey, record.Settings.ModelSHA256, record.Settings.ModelBytes, record.Settings.ModelContentBytes = ref.PayloadObjectKey, ref.PayloadSHA256, ref.PayloadBytes, ref.PayloadContentBytes
	}
	return record, cloudModelSelection{Revision: request.ExpectedRevision + 1, Selection: savedSelection, Effective: effective}, nil
}

func stageTrimmed(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func sameModelSelectionStage(a, b workflowconfig.ModelSelectionStage) bool {
	return stageTrimmed(a.Backend) == stageTrimmed(b.Backend) &&
		stageTrimmed(a.Model) == stageTrimmed(b.Model) &&
		stageTrimmed(a.Effort) == stageTrimmed(b.Effort)
}

func (s *Service) projectRecordSlugSettings(c echo.Context, scope hubscope.NativeScope) error {
	ctx := c.Request().Context()
	if err := s.authorizeProjectRecord(ctx, scope, false); err != nil {
		return s.NativeAPIError(c, err)
	}
	current, err := readProject(ctx, s.config.TenantRepository, scope, tenantstore.Reader.ProjectVersion)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	if c.Request().Method == http.MethodGet {
		return c.JSON(http.StatusOK, map[string]string{"slug": current.Slug})
	}
	if scope.Credential.HostedRole != "owner" && scope.Credential.HostedRole != "admin" {
		return s.NativeAPIError(c, hubapi.NativeNotFound())
	}
	var input struct {
		Slug         string `json:"slug"`
		ExpectedSlug string `json:"expected_slug"`
	}
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return s.InvalidAPIRequest(c, err)
	}
	if err := readableurl.Validate(input.Slug); err != nil {
		return s.NativeAPIError(c, hubapi.NativeInvalid(err.Error()))
	}
	scope.RequireHostedAdmin = true
	authority, err := s.beginProjectRecordAuthority(ctx, scope)
	if err != nil {
		return s.NativeAPIError(c, err)
	}
	defer s.releaseProjectRecordAuthority(ctx, authority)
	err = s.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if s.config.AccessRepository != nil {
			if err := s.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
				return err
			}
		}
		return w.UpdateProjectSlug(ctx, scope.Project, input.ExpectedSlug, input.Slug)
	})
	err = errors.Join(err, authority.Rollback())
	if errors.Is(err, corestore.ErrRevisionConflict) {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("The slug changed; reload and try again"))
	}
	if errors.Is(err, corestore.ErrUniqueViolation) {
		return s.NativeAPIError(c, hubapi.NativePublicInvalid("This slug is already reserved"))
	}
	if err != nil {
		return s.NativeAPIError(c, hubapi.ProjectRecordError(err))
	}
	return c.JSON(http.StatusOK, map[string]string{"slug": input.Slug})
}
