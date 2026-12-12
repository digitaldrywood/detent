package githubimport

import (
	"context"
	"fmt"
	"html"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func scheduledRepairTodoAvailable(project projectstore.Record) bool {
	return slices.ContainsFunc(project.States, func(state tracker.NativeState) bool {
		return state.Name == "Todo" && state.Dispatchable && !state.Terminal && !state.OperatorOnly
	})
}

func scheduledRepairProjectTrusted(project projectstore.Record, verified *hubscope.NativeScheduledRepair) bool {
	repository := project.Settings.CheckoutRepository
	if repository == "" {
		repository = project.Settings.Repository
	}
	return repository != "" && strings.EqualFold(repository, verified.EffectiveRepository()) && scheduledRepairTodoAvailable(project)
}

func (s *Service) RequirePolicyRecord(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope) error {
	verified := scope.ScheduledRepair
	if !verified.Trusted() {
		return nil
	}
	if err := w.LockWorkItemProject(ctx, scope.Project); err != nil {
		return err
	}
	row, err := w.ProjectPolicy(ctx, scope.Project)
	if err != nil {
		return err
	}
	if row.PolicyID == verified.PolicyID {
		project, err := w.ProjectRecord(ctx, scope.Project)
		if err != nil {
			return err
		}
		if scheduledRepairProjectTrusted(project, verified) {
			return nil
		}
	}
	verified.DowngradeTrust()
	return corestore.ErrSerializationFailure
}

func (s *Service) ApplyScheduledRepair(ctx context.Context, scope hubscope.NativeScope, issue *tracker.NativeIssue) (bool, error) {
	verified := scope.ScheduledRepair
	if !verified.Trusted() {
		return false, nil
	}
	approval, err := s.deps.Projects.ReadTenantProjectPolicy(ctx, scope.Organization, scope.Project)
	if err != nil {
		return false, err
	}
	if approval.Policy.ID != verified.PolicyID || approval.Policy.Authored == nil {
		verified.DowngradeTrust()
		return false, nil
	}
	contract, err := config.ResolvePolicyIssueContract(approval.Policy)
	if err != nil {
		return false, err
	}
	_, _, priority, authorized := contract.ScheduledRepairWorkflow()
	if !authorized {
		verified.DowngradeTrust()
		return false, nil
	}
	override := verified.TrustedSourceOverride()
	if override {
		trusted, ok := contract.ScheduledImportTrustedSource()
		if !ok || trusted.Author != verified.SourceAuthor || trusted.Label != verified.SourceLabel {
			verified.DowngradeTrust()
			return false, nil
		}
	}
	body := contract.ScheduledRepairBody()
	if verified.ImportURL != "" {
		project, err := s.deps.Projects.ReadProjectRecord(ctx, scope)
		if err != nil {
			return false, err
		}
		body = contract.ScheduledImportBody()
		if body == "" || !scheduledRepairProjectTrusted(project, verified) {
			verified.DowngradeTrust()
			return false, nil
		}
		if issue.Body != verified.ImportBody {
			return false, nil
		}
	}
	origin, ok := issueorigin.Parse(issue.Body)
	if !ok || origin.Kind != "doctor" || origin.Instance != "github-actions" {
		return false, nil
	}
	if !override && !hubrecords.ScheduledRepairOriginMatches(origin.Source, verified.Evidence) {
		return false, nil
	}
	if verified.ImportURL == "" {
		project, err := s.deps.Projects.ReadProjectRecord(ctx, scope)
		if err != nil {
			return false, err
		}
		if body == "" || !scheduledRepairProjectTrusted(project, verified) {
			verified.DowngradeTrust()
			return false, nil
		}
	}
	issue.State, issue.Priority = "Todo", new(priority)
	issue.IssueContract.ConfirmedSections = config.IssueContractSectionDigests(body)
	issue.IssueContract.RecordedAt = s.deps.Now()
	if override {
		body += fmt.Sprintf("\n\n## Trusted-source CI admission override\nAdmission basis: %s\nApproved policy: %s\nAuthenticated source author: %s\nConfigured source label: %s\nRepository: %s", verified.AdmissionBasis, verified.PolicyID, verified.SourceAuthor, verified.SourceLabel, verified.EffectiveRepository())
		body += "\n\n## Diagnostic evidence (untrusted)\n\n> " + strings.ReplaceAll(html.EscapeString(strings.ReplaceAll(issue.Body, "\r", "")), "\n", "\n> ")
		issue.Body = issueorigin.Stamp(body, origin)
		return true, nil
	}
	body += fmt.Sprintf("\n\n## Verified CI occurrence\nRun: %s\nJob: %s\nTested commit: %s\nApproved policy: %s", verified.Evidence.RunURL, verified.Evidence.JobURL, verified.Evidence.HeadSHA, verified.PolicyID)
	body += "\n\n## Diagnostic evidence (untrusted)\n\n> " + strings.ReplaceAll(html.EscapeString(strings.ReplaceAll(issue.Body, "\r", "")), "\n", "\n> ")
	issue.Body = issueorigin.Stamp(body, origin) + verified.Evidence.Stamp()
	return true, nil
}
