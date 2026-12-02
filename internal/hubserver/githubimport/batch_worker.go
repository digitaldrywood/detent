package githubimport

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const batchMaintenanceLimit = 100

func (s *Service) MaintainBatches(ctx context.Context) error {
	if s.deps.ImportBackend == nil {
		return nil
	}
	if s.deps.Repository == nil || !s.deps.Ready {
		return hubapi.ErrPostgresFeatureUnavailable
	}
	var project tracker.ProjectID
	organization := s.deps.Organization
	err := s.deps.Repository.ReadTenant(ctx, organization, corestore.Background, func(r tenantstore.Reader) error {
		var err error
		gitHubIntakeReader, ok := r.(projectstore.GitHubIntakeReader)
		if !ok {
			return hubapi.ErrPostgresFeatureUnavailable
		}
		project, err = gitHubIntakeReader.NextGitHubIntake(ctx, s.deps.Now())
		return err
	})
	if errors.Is(err, corestore.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	scope, err := s.IntegrationScope(ctx, organization, project)
	if err == nil {
		err = s.AdvanceBatchRecord(ctx, scope)
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		retryErr := s.deps.Repository.WriteTenant(cleanup, organization, corestore.Background, func(w tenantstore.Writer) error {
			gitHubIntakeWriter, ok := w.(projectstore.GitHubIntakeWriter)
			if !ok {
				return hubapi.ErrPostgresFeatureUnavailable
			}
			return gitHubIntakeWriter.DeferGitHubIntake(cleanup, project, s.deps.Now(), s.deps.Jitter())
		})
		if errors.Is(err, corestore.ErrNotFound) {
			return retryErr
		}
		return errors.Join(err, retryErr)
	}
	return nil
}

func (s *Service) IntegrationScope(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID) (hubscope.NativeScope, error) {
	scope := hubscope.NativeScope{
		IntegrationOwned: true,
		Organization:     organization,
		Project:          project,
		Credential:       hubapi.APICredential{ID: "github", Scope: hubapi.APIScopeAdmin},
		SourceActor:      s.deps.NativeIntegrationActor("github"),
	}
	err := s.deps.Repository.ReadTenant(ctx, organization, corestore.Background, func(r tenantstore.Reader) error {
		p, err := r.ProjectMetadata(ctx, project)
		if err != nil {
			return err
		}
		if p.Core.DeletedAt != nil || p.Core.Profile != "native" {
			return corestore.ErrNotFound
		}
		scope.IntegrationRepository = p.Settings.CheckoutRepository
		if scope.IntegrationRepository == "" {
			scope.IntegrationRepository = p.Settings.Repository
		}
		if scope.IntegrationRepository == "" {
			return corestore.ErrNotFound
		}
		return nil
	})
	return scope, err
}
