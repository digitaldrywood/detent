package hubserver

import (
	"context"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/hubserver/githubwebhook"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) gitHubWebhookIntegration(scope hubscope.NativeScope) githubwebhook.Integration {
	return githubwebhook.Integration{Scope: s.authorization().Scope(scope), Repository: scope.IntegrationRepository,
		Import: func(ctx context.Context, repository, key, eventAction, scheduledOriginBody string, preview tracker.GitHubIssuePreview, snapshot tracker.GitHubIssueSnapshot) error {
			scope := scope
			scope.IntegrationRepository = repository
			if eventAction != "issues.opened" {
				_, err := s.githubImportService().ImportUnadmittedSnapshotRecord(ctx, scope, key, scheduledOriginBody, preview, snapshot, "Triage", nil)
				return err
			}
			_, err := s.githubImportService().ImportSnapshotRecord(ctx, scope, key, preview, snapshot, "Triage", nil)
			return err
		},
		Apply: func(ctx context.Context, repository string, item tracker.NativeWorkItemID, key, eventAction string, snapshot tracker.GitHubIssueSnapshot) error {
			scope := scope
			scope.IntegrationRepository = repository
			switch eventAction {
			case "issues.labeled":
				scope.ScheduledRepair = s.observeImportedScheduledRepair(ctx, scope, snapshot, true)
			case "issues.opened":
				scope.ScheduledRepair = s.observeImportedScheduledRepair(ctx, scope, snapshot, false)
			}
			_, err := s.ApplyLinkedIssueRecord(ctx, scope, item, "github.webhook", tracker.GitHubIntake{Mutation: tracker.Mutation{IdempotencyKey: key}, Snapshot: snapshot})
			return err
		},
	}
}
func (s *Service) githubWebhookService() *githubwebhook.Service {
	organization := tracker.OrganizationID("")
	if s.database != nil {
		organization = s.database.hostedOrganization
	}
	return githubwebhook.New(githubwebhook.Deps{
		Repository:       s.config.TenantRepository,
		Organization:     organization,
		Details:          s.RunDetailStore(),
		Now:              s.config.Clock,
		Jitter:           s.config.Deps().Jitter,
		Logger:           s.config.Logger,
		Secret:           s.config.GitHubWebhookSecret,
		Retention:        s.config.WebhookPayloadRetention,
		Unavailable:      hubapi.ErrPostgresFeatureUnavailable,
		DeliveryConflict: ErrWebhookDeliveryConflict,
		Context:          s.runDetailContext,
		Error:            s.NativeAPIError,
		ValidCommit:      hubapi.ValidCommitID,
		Integration: func(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID) (githubwebhook.Integration, error) {
			scope, err := s.githubImportService().IntegrationScope(ctx, organization, project)
			return s.gitHubWebhookIntegration(scope), err
		},
	})
}
func (s *Service) githubWebhook(c echo.Context) error {
	return s.receiveGitHubWebhook(c, false)
}
func (s *Service) hostedGitHubWebhook(c echo.Context) error {
	claims, ok := hostedSharedClaims(c)
	if !ok || claims.Kind != cloudassert.KindService {
		return s.NativeAPIError(c, hubapi.NativeNotFound())
	}
	for header, query := range map[string]string{
		"X-GitHub-Delivery": "delivery_id", "X-GitHub-Event": "event_type",
		"X-GitHub-Hook-ID": "hook_id", "X-GitHub-Hook-Installation-Target-ID": "installation_target", "User-Agent": "user_agent",
	} {
		c.Request().Header.Set(header, c.QueryParam(query))
	}
	return s.receiveGitHubWebhook(c, true)
}
func (s *Service) receiveGitHubWebhook(c echo.Context, verifiedByEntry bool) error {
	return s.receiveGitHubWebhookRecord(c, verifiedByEntry)
}
func (s *Service) receiveGitHubWebhookRecord(c echo.Context, verified bool) error {
	return s.githubWebhookService().Receive(c, verified)
}
func (s *Service) maintainGitHubWebhookRecords(ctx context.Context) error {
	return s.githubWebhookService().Maintain(ctx)
}
func (s *Service) applyGitHubWebhookRecord(ctx context.Context, scope hubscope.NativeScope, row projectstore.GitHubWebhook, payload githubWebhookPayload) error {
	return s.githubWebhookService().Apply(ctx, s.gitHubWebhookIntegration(scope), row, payload)
}
func splitRepositoryFullName(value string) (string, string, bool) {
	return githubwebhook.SplitRepositoryFullName(value)
}

type githubWebhookPayload = githubwebhook.Payload
type githubWebhookRepository = githubwebhook.Repository
type githubWebhookActor = githubwebhook.Actor
type githubWebhookComment = githubwebhook.Comment
type githubWebhookIssue = githubwebhook.Issue

func linkedSnapshotFromSource(source IssueSource, now time.Time) tracker.GitHubIssueSnapshot {
	return githubwebhook.SnapshotFromSource(source, now)
}
