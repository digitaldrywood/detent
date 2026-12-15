package hubserver

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type nativeContractEvaluation struct {
	Allowed    bool
	ReasonCode string
	Reason     string
	Missing    []string
}

func (s *Service) ValidateWorkItemRecordFilingTenant(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.WorkItemRecordPlan) (policystore.Revision, bool, error) {
	reporterCreate := scope.Credential.HostedRole == "reporter" && plan.Create
	var revision policystore.Revision
	err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		revision, err = reader.ProjectPolicy(ctx, scope.Project)
		return err
	})
	if err != nil && !errors.Is(err, corestore.ErrNotFound) {
		return revision, false, err
	}
	found := err == nil
	_, machine := issueorigin.Parse(plan.Issue.Body)
	exempt := !reporterCreate && (machine || plan.Issue.LinkedSource != nil && plan.Issue.LinkedSource.Status != "complete" || strings.EqualFold(plan.Issue.State, "Triage") || plan.Issue.IssueContract != nil && plan.Issue.IssueContract.Exempt || connector.DispatchOptOut(plan.Issue.Body))
	if exempt && (!plan.Create || plan.Project.Core.WorkflowSource == "") {
		return revision, found, nil
	}
	descriptor := policy.Descriptor{}
	if found {
		descriptor, err = eventstore.NewContent(s.RunDetailStore()).ProjectPolicy(ctx, revision)
		if err != nil {
			return revision, found, err
		}
	}
	if plan.Create {
		if err := validateConfiguredWorkflowPolicy(plan.Project, descriptor, found); err != nil {
			return revision, found, err
		}
	}
	if exempt {
		return revision, found, nil
	}
	workflow := config.Workflow{Config: config.Default()}
	if descriptor.ID != "" {
		workflow, err = config.ApplyNativePolicy(workflow, descriptor)
		if err != nil {
			return revision, found, hubapi.PolicyMismatch(err.Error())
		}
	}
	target := workflow.Config.BacklogAdmission.TargetState
	if target == "" {
		target = "Todo"
	}
	if !reporterCreate && !strings.EqualFold(plan.Issue.State, target) {
		return revision, found, nil
	}
	contract, err := config.ResolvePolicyIssueContract(descriptor)
	if err != nil {
		return revision, found, err
	}
	if reporterCreate {
		reporterContracts, err := config.ResolveReporterContracts(contract.Context)
		if err != nil {
			return revision, found, err
		}
		reporterContract := config.IssueContract{Sections: reporterContracts[plan.Issue.Type]}
		missing := reporterSectionsMissing(reporterContract.Evaluate(hubrecords.NativeContractIssue(plan.Issue)).Missing, plan.Issue.ReportContext)
		if len(missing) > 0 {
			return revision, found, hubapi.NativePublicInvalid("Add or complete these required Reporter sections: " + strings.Join(missing, ", "))
		}
	}
	if strings.EqualFold(plan.Issue.State, "Triage") {
		return revision, found, nil
	}
	if !strings.EqualFold(plan.Issue.State, target) {
		return revision, found, nil
	}
	if plan.Issue.IssueContract != nil && plan.Issue.IssueContract.ReleaseDelivery != nil {
		return revision, found, hubapi.NativeWorkItemStorageUnavailable()
	}
	evaluation := contract.Evaluate(hubrecords.NativeContractIssue(plan.Issue))
	if len(evaluation.Missing) > 0 {
		return revision, found, hubapi.NativeWorkflowInvalid(strings.Join([]string{"Add or complete these required issue sections", strings.Join(evaluation.Missing, ", ")}, ": ") + ". File into Backlog/Triage to draft it first.")
	}
	return revision, found, nil
}

func validateConfiguredWorkflowPolicy(project projectstore.Record, descriptor policy.Descriptor, found bool) error {
	return validateNativeWorkflowPolicy(project, descriptor, found)
}

func hasNoDispatchHold(body string) bool {
	return connector.DispatchOptOut(body)
}

func hasLabelFold(labels []string, target string) bool {
	return slices.ContainsFunc(labels, func(label string) bool {
		return strings.EqualFold(strings.TrimSpace(label), target)
	})
}

func findLabelFold(labels []string, target string) (string, bool) {
	for _, label := range labels {
		if strings.EqualFold(strings.TrimSpace(label), target) {
			return label, true
		}
	}
	return "", false
}

func isScheduledImportReportBody(body string) bool {
	origin, machine := issueorigin.Parse(body)
	return machine && origin.Kind == "doctor" && origin.Instance == "github-actions"
}

func (s *Service) bodyBreaksScheduledAdmission(ctx context.Context, scope hubscope.NativeScope, body string) bool {
	if hasNoDispatchHold(body) {
		return true
	}
	if !isScheduledImportReportBody(body) {
		return true
	}
	approval, err := s.ReadTenantProjectPolicy(ctx, scope.Organization, scope.Project)
	if err != nil || approval.Policy.ID == "" || approval.Policy.Authored == nil {
		return false
	}
	contract, err := config.ResolvePolicyIssueContract(approval.Policy)
	if err != nil || contract.ScheduledImportBody() == "" {
		return false
	}
	digests := config.IssueContractSectionDigests(body)
	for section, digest := range config.IssueContractSectionDigests(contract.ScheduledImportBody()) {
		if digests[section] != digest {
			return true
		}
	}
	if repository, repoErr := s.scheduledRepository(ctx, scope); repoErr == nil {
		for _, item := range gate.ParseScheduledEvidence(body) {
			if !strings.EqualFold(repository, item.Repository) {
				return true
			}
		}
	}
	return false
}

func (s *Service) ObserveImportedScheduledRepair(ctx context.Context, scope hubscope.NativeScope, snapshot tracker.GitHubIssueSnapshot) *hubscope.NativeScheduledRepair {
	return s.observeImportedScheduledRepair(ctx, scope, snapshot, false)
}

func (s *Service) observeImportedScheduledRepair(ctx context.Context, scope hubscope.NativeScope, snapshot tracker.GitHubIssueSnapshot, labelUpdate bool) *hubscope.NativeScheduledRepair {
	origin, machine := issueorigin.Parse(snapshot.Body)
	if !machine || origin.Kind != "doctor" || origin.Instance != "github-actions" {
		return nil
	}
	result := &hubscope.NativeScheduledRepair{
		ImportURL:        snapshot.URL,
		ImportBody:       snapshot.Body,
		SourceExternalID: snapshot.Provenance.ExternalID,
		LabelUpdate:      labelUpdate,
		ImportReason:     "Scheduled CI import requires an approved repair delegation and verified GitHub Actions provenance",
	}
	if snapshot.Provenance.Provider != "github" || strings.EqualFold(strings.TrimSpace(snapshot.State), "closed") || hasNoDispatchHold(snapshot.Body) || hasLabelFold(snapshot.Labels, "requires-human-review") {
		return result
	}
	approval, err := s.ReadTenantProjectPolicy(ctx, scope.Organization, scope.Project)
	found := approval.Policy.ID != ""
	if err != nil || !found || approval.Policy.Authored == nil {
		return result
	}
	contract, err := config.ResolvePolicyIssueContract(approval.Policy)
	if err != nil || contract.ScheduledImportBody() == "" {
		return result
	}
	workflow, branch, _, authorized := contract.ScheduledImportWorkflow()
	if !authorized {
		return result
	}
	result.ImportReason = "Scheduled CI import requires complete sections matching the approved bounded repair contract"
	digests := config.IssueContractSectionDigests(snapshot.Body)
	for section, digest := range config.IssueContractSectionDigests(contract.ScheduledImportBody()) {
		if digests[section] != digest {
			return result
		}
	}
	evidence := gate.ParseScheduledEvidence(snapshot.Body)
	_, sourceRepository, _, err := tracker.ParseGitHubIssueURL(snapshot.URL)
	repository, repoErr := s.scheduledRepository(ctx, scope)
	result.ImportReason = "Scheduled CI import requires a verified failed job from the configured repository CI workflow"
	if err != nil || repoErr != nil || !strings.EqualFold(repository, sourceRepository) {
		return result
	}
	if trusted, ok := contract.ScheduledImportTrustedSource(); ok &&
		snapshot.SourceAuthenticated &&
		snapshot.AuthenticatedAuthor != "" &&
		snapshot.AuthenticatedAuthor == trusted.Author &&
		slices.Contains(snapshot.Labels, trusted.Label) &&
		(!labelUpdate || snapshot.AuthenticatedAddedLabel == trusted.Label) {
		for _, item := range evidence {
			if !strings.EqualFold(repository, item.Repository) {
				return result
			}
		}
		if len(evidence) == 1 && hubrecords.ScheduledRepairOriginMatches(origin.Source, evidence[0]) {
			result.Evidence = evidence[0]
		}
		result.PolicyID = approval.Policy.ID
		result.AdmissionBasis = hubscope.ScheduledImportBasisTrustedSourceOverride
		result.Repository = repository
		result.SourceAuthor = trusted.Author
		result.SourceLabel = trusted.Label
		result.ImportReason = ""
		return result
	}
	if labelUpdate {
		return result
	}
	if snapshot.Provenance.AuthorID != "github-actions[bot]" || s.config.ImportBackend == nil {
		return result
	}
	if len(evidence) != 1 || !strings.EqualFold(repository, evidence[0].Repository) || !hubrecords.ScheduledRepairOriginMatches(origin.Source, evidence[0]) {
		return result
	}
	page, err := s.config.ImportBackend.FetchImportPage(ctx, GitHubImportRequest{Profile: "native", Repository: repository, Stage: "scheduled", Scheduled: &evidence[0], ScheduledWorkflow: workflow, ScheduledBranch: branch})
	if err != nil || page.Scheduled == nil {
		return result
	}
	result.PolicyID = approval.Policy.ID
	result.AdmissionBasis = hubscope.ScheduledImportBasisVerifiedCI
	result.Repository = repository
	result.SourceAuthor = snapshot.Provenance.AuthorID
	result.Evidence = *page.Scheduled
	result.ImportReason = ""
	return result
}

func (s *Service) observeScheduledRepair(ctx context.Context, scope hubscope.NativeScope, request tracker.CreateIssue) *hubscope.NativeScheduledRepair {
	origin, machine := issueorigin.Parse(request.Body)
	if !machine || origin.Kind != "doctor" || origin.Instance != "github-actions" || scope.Credential.Scope == hubapi.APIScopeWorker || request.GitHubIssueURL != "" || request.Provenance != nil || s.config.ImportBackend == nil {
		return nil
	}
	evidence := gate.ParseScheduledEvidence(request.Body)
	if len(evidence) != 1 || !hubrecords.ScheduledRepairOriginMatches(origin.Source, evidence[0]) {
		return nil
	}
	approval, err := s.ReadTenantProjectPolicy(ctx, scope.Organization, scope.Project)
	found := approval.Policy.ID != ""
	if err != nil || !found || approval.Policy.Authored == nil {
		return nil
	}
	contract, err := config.ResolvePolicyIssueContract(approval.Policy)
	if err != nil || contract.ScheduledRepairBody() == "" {
		return nil
	}
	repository, err := s.scheduledRepository(ctx, scope)
	if err != nil || !strings.EqualFold(repository, evidence[0].Repository) {
		return nil
	}
	workflow, branch, _, authorized := contract.ScheduledRepairWorkflow()
	if !authorized {
		return nil
	}
	page, err := s.config.ImportBackend.FetchImportPage(ctx, GitHubImportRequest{Profile: "native", Repository: repository, Stage: "scheduled", Scheduled: &evidence[0], ScheduledWorkflow: workflow, ScheduledBranch: branch})
	if err != nil || page.Scheduled == nil {
		return nil
	}
	return &hubscope.NativeScheduledRepair{PolicyID: approval.Policy.ID, Evidence: *page.Scheduled}
}
