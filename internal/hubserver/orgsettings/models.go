package orgsettings

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/projectsettings"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ModelRequest struct {
	tracker.Mutation
	ExpectedRevision tracker.Revision       `json:"expected_revision,string"`
	Selection        *config.ModelSelection `json:"selection"`
}

func (s *Service) ReadModels(ctx context.Context, organization tracker.OrganizationID) (projectsettings.ModelSelection, error) {
	value, _, err := s.ReadModelsRaw(ctx, organization)
	return value, err
}

func (s *Service) ReadModelsRaw(ctx context.Context, organization tracker.OrganizationID) (projectsettings.ModelSelection, []byte, error) {
	var row policystore.OrganizationModels
	err := s.deps.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		row, err = r.OrganizationModels(ctx)
		return err
	})
	if err != nil {
		return projectsettings.ModelSelection{}, nil, s.deps.RecordError(err)
	}
	return s.ModelsFromRecordRaw(ctx, organization, row)
}

func (s *Service) ModelsFromRecord(ctx context.Context, organization tracker.OrganizationID, row policystore.OrganizationModels) (projectsettings.ModelSelection, error) {
	value, _, err := s.ModelsFromRecordRaw(ctx, organization, row)
	return value, err
}

func (s *Service) ModelsFromRecordRaw(ctx context.Context, organization tracker.OrganizationID, row policystore.OrganizationModels) (projectsettings.ModelSelection, []byte, error) {
	selection := ModelDefaults()
	raw := LegacyModelDefaultsRaw()
	if row.Revision == 0 {
		selection.Sources = map[string]string{"allowed_backends": config.AgentBackendCodex}
	} else {
		var err error
		raw, err = eventstore.NewContent(s.deps.Details).Receipt(ctx, eventstore.Receipt{OrganizationID: organization, PayloadObjectKey: row.Payload.Key, PayloadSHA256: row.Payload.SHA256, PayloadBytes: row.Payload.CompressedSize, PayloadContentBytes: row.Payload.UncompressedSize})
		if err != nil {
			return projectsettings.ModelSelection{}, nil, err
		}
		selection, err = config.UnmarshalStoredModelSelectionWithBase(raw, LegacyModelDefaultsRaw())
		if err != nil {
			return projectsettings.ModelSelection{}, nil, err
		}
	}
	effective := config.ResolveModelSelection(ModelDefaults(), selection)
	return projectsettings.ModelSelection{Revision: tracker.Revision(row.Revision), Selection: &selection, Effective: config.ResolveCloudModelSelection(effective, config.ModelSelection{}), Configured: row.Revision > 0}, raw, nil
}

func LegacyModelDefaultsRaw() []byte {
	return []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","backend_kinds":["codex"],"default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"},"complex":{"model":"normal","effort":"high"},"very_complex":{"model":"complex","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low","issue_complexity":false},"code":{"issue_complexity":true},"rework":{"issue_complexity":true},"merge":{"issue_complexity":false},"review":{"issue_complexity":false},"validator":{"model":"complex","effort":"medium","issue_complexity":false},"routine":{"issue_complexity":false},"security_audit":{"issue_complexity":false}}}`)
}

func ModelDefaults() config.ModelSelection {
	return config.ModelSelection{
		Enabled: new(true),
		Stages: map[string]config.ModelSelectionStage{
			"plan":           {Model: new("gpt-6-astra"), Effort: new("low")},
			"code":           {Model: new("gpt-6.1-sol"), Effort: new("high")},
			"rework":         {Model: new("gpt-6.1-sol"), Effort: new("high")},
			"merge":          {Model: new("gpt-6.1-sol"), Effort: new("high")},
			"review":         {Effort: new("high")},
			"validator":      {Model: new("gpt-6-astra"), Effort: new("medium")},
			"routine":        {Model: new("gpt-6.1-sol"), Effort: new("high")},
			"security_audit": {Model: new("gpt-6.1-sol"), Effort: new("high")},
		},
	}
}

func (s *Service) UpdateModels(ctx context.Context, scope hubapi.Scope, operation string, request ModelRequest) (json.RawMessage, error) {
	if strings.TrimSpace(request.IdempotencyKey) == "" || len(request.IdempotencyKey) > 128 || request.ExpectedRevision < 0 || request.Selection == nil {
		return nil, hubapi.PublicInvalid("An idempotency key, nonnegative revision and model selection are required")
	}
	if s.deps.AccessRepository == nil {
		return nil, hubapi.NotFound()
	}
	if err := s.deps.Recheck(ctx); err != nil {
		return nil, err
	}
	hash, err := hubapi.CommandHash(request)
	if err != nil {
		return nil, err
	}
	if replay, found, err := s.deps.Receipt(ctx, operation, request.IdempotencyKey, hash); found || err != nil {
		return replay, err
	}
	cleaned := *request.Selection
	cleaned.Sources = nil
	if cleaned.Stages != nil {
		cleaned.Stages = maps.Clone(cleaned.Stages)
	}
	current, currentRaw, err := s.ReadModelsRaw(ctx, scope.Organization)
	if err != nil {
		return nil, err
	}
	if current.Revision == request.ExpectedRevision {
		preserveRecoveredAllowedBackends(&cleaned, current.Effective)
		if err := config.PreserveLegacyModelSelectionSources(&cleaned, current.Effective, currentRaw, LegacyModelDefaultsRaw()); err != nil {
			return nil, err
		}
	}
	effective := config.ResolveCloudModelSelection(cleaned, config.ModelSelection{})
	if len(effective.ValidatePreservingStageBackends(current.Effective)) > 0 {
		return nil, hubapi.PublicInvalid("Model selection is invalid")
	}
	effective = config.ResolveCloudModelSelection(config.ResolveModelSelection(ModelDefaults(), cleaned), config.ModelSelection{})
	if len(effective.ValidatePreservingStageBackends(current.Effective)) > 0 {
		return nil, hubapi.PublicInvalid("Model selection is invalid")
	}
	responseSelection := cleaned
	responseSelection.Sources = config.PublicModelSelectionSources(cleaned.Sources)
	value := projectsettings.ModelSelection{Revision: request.ExpectedRevision + 1, Selection: &responseSelection, Effective: effective}
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, err
	}
	selection, err := config.MarshalStoredModelSelection(cleaned)
	if err != nil {
		return nil, err
	}
	content := eventstore.NewContent(s.deps.Details)
	payload, err := content.PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: scope.Organization}, selection)
	if err != nil {
		return nil, err
	}
	row := policystore.OrganizationModels{OrganizationID: scope.Organization, Revision: int64(value.Revision), Payload: eventstore.Reference(payload.PayloadObjectKey, payload.PayloadSHA256, payload.PayloadBytes, payload.PayloadContentBytes)}
	receipt, err := content.PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: scope.Organization, ActorID: scope.CredentialID, Operation: operation, CommandKey: request.IdempotencyKey, RequestHash: hash, CreatedAt: s.deps.Now()}, raw)
	if err != nil {
		return nil, err
	}
	var existing *eventstore.Receipt
	err = s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		if err := scope.Authorize(ctx, w, true); err != nil {
			return err
		}
		previous, err := w.Receipt(ctx, scope.CredentialID, operation, request.IdempotencyKey)
		if err == nil {
			if previous.RequestHash != hash {
				return hubapi.Conflict(0)
			}
			existing = &previous
			return nil
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err := w.SetOrganizationModels(ctx, row, int64(request.ExpectedRevision)); err != nil {
			return err
		}
		_, err = w.PutReceipt(ctx, receipt)
		return err
	})
	if errors.Is(err, corestore.ErrRevisionConflict) || errors.Is(err, corestore.ErrUniqueViolation) {
		if authErr := s.deps.Recheck(ctx); authErr != nil {
			return nil, authErr
		}
		if replay, found, readErr := s.deps.Receipt(ctx, operation, request.IdempotencyKey, hash); found || readErr != nil {
			return replay, readErr
		}
		current, readErr := s.ReadModels(ctx, scope.Organization)
		if readErr != nil {
			return nil, readErr
		}
		return nil, hubapi.Conflict(current.Revision)
	}
	if err != nil {
		return nil, s.deps.RecordError(err)
	}
	if existing != nil {
		return content.Receipt(ctx, *existing)
	}
	return raw, nil
}

func stageString(value *string) string {
	if value == nil {
		return ""
	}
	return strings.TrimSpace(*value)
}

func sameStageValues(a, b config.ModelSelectionStage) bool {
	return stageString(a.Backend) == stageString(b.Backend) &&
		stageString(a.Model) == stageString(b.Model) &&
		stageString(a.Effort) == stageString(b.Effort)
}

func preserveRecoveredAllowedBackends(cleaned *config.ModelSelection, previous config.ModelSelection) {
	effective := config.ResolveModelSelection(ModelDefaults(), *cleaned)
	for name, stage := range effective.Stages {
		allowed := previous.StageAllowedBackends(name)
		if allowed == "" {
			continue
		}
		if stageString(stage.Backend) != "" || (stageString(stage.Model) == "" && stageString(stage.Effort) == "") {
			continue
		}
		if !sameStageValues(stage, previous.Stages[name]) {
			continue
		}
		if cleaned.Sources == nil {
			cleaned.Sources = map[string]string{}
		}
		cleaned.Sources[config.StageAllowedBackendsKey(name)] = allowed
	}
}
