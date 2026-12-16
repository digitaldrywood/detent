package changerequest

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type ValidatorArchive struct {
	OrganizationID tracker.OrganizationID   `json:"organization_id"`
	ProjectID      tracker.ProjectID        `json:"project_id"`
	WorkItemID     tracker.NativeWorkItemID `json:"work_item_id"`
	ChangeID       string                   `json:"change_id"`
	VersionID      string                   `json:"version_id"`
	Review         tracker.ReviewChange     `json:"review"`
}

type ValidatorArchiveReference struct {
	SHA256        string `json:"sha256"`
	BindingID     string `json:"binding_id,omitempty"`
	ContentSHA256 string `json:"content_sha256"`
}

type ReviewSubmission struct {
	tracker.ReviewChange
	ValidatorArchive *ValidatorArchiveReference `json:"validator_archive,omitempty"`
}

func PolicyID(rules tracker.ChangeReviewPolicy) string {
	rules.ID = ""
	data, err := json.Marshal(rules)
	if err != nil {
		return ""
	}
	return "review_" + policy.Digest(data)
}

func ValidHash(value string, size int) bool {
	if len(value) != size || strings.ToLower(value) != value {
		return false
	}
	_, err := hex.DecodeString(value)
	return err == nil
}

func ValidReference(value string) bool {
	if len(value) > 2048 || strings.ContainsAny(value, "\r\n\t") {
		return false
	}
	u, err := url.Parse(value)
	if err != nil || u == nil {
		return false
	}
	return slices.Contains([]string{"https", "s3", "gs"}, u.Scheme) && u.Host != "" && u.User == nil && u.RawQuery == "" && u.Fragment == ""
}

const MaxArtifacts = 64

func ValidateArtifacts(artifacts []tracker.ChangeArtifact) error {
	if len(artifacts) > MaxArtifacts {
		return errors.New("at most 64 artifact references are permitted")
	}
	for _, artifact := range artifacts {
		_, uploaded := attachment.URIReference(artifact.URI, "", "")
		if !slices.Contains([]string{"code", "manifest", "diff", "test", "log", "checkpoint", "artifact"}, artifact.Kind) || (!ValidReference(artifact.URI) && !uploaded) || !ValidHash(artifact.SHA256, 64) || !slices.Contains([]string{"unverified", "available", "missing", "inaccessible"}, artifact.Availability) {
			return errors.New("artifacts require a typed location without credentials, SHA-256 digest, and availability")
		}
	}
	return nil
}

func ValidateVisualArtifacts(artifacts []tracker.ChangeArtifact, organization, project string, resolve func(string) (attachment.Metadata, error)) error {
	for i, artifact := range artifacts {
		_, uploaded := attachment.URIReference(artifact.URI, "", "")
		if !uploaded && !attachment.IsVisualURI(artifact.URI) {
			continue
		}
		refusal := &attachment.VisualReferenceError{Block: i + 1}
		reference, ok := attachment.URIReference(artifact.URI, organization, project)
		if !ok {
			return refusal
		}
		metadata, err := resolve(reference.ID)
		if err != nil {
			return err
		}
		visual := metadata.ContentType == "image/png" || metadata.ContentType == "image/jpeg" || metadata.ContentType == "application/pdf"
		if metadata.ID != reference.ID || metadata.ProjectID != project || metadata.DeletedAt != nil || metadata.Validate() != nil || metadata.SHA256 != artifact.SHA256 || artifact.Availability != "available" || artifact.Kind == "artifact" && !visual {
			return refusal
		}
	}
	return nil
}

func ValidatePolicy(rules tracker.ChangeReviewPolicy, approved policy.Descriptor) error {
	return validatePolicy(rules, CompatibilityPolicyOf(approved))
}

func validatePolicy(rules tracker.ChangeReviewPolicy, approved CompatibilityPolicy) error {
	if rules.PolicyID != approved.ID || len(rules.RequiredChecks) > 256 || len(rules.RequiredChecks) < approved.Gates.RequiredChecks {
		return errors.New("review policy must match the approved repository policy and required check floor")
	}
	if approved.Gates.Kind == "human_review" && !rules.RequireReview {
		return errors.New("repository human review cannot be disabled")
	}
	return ValidateChecks(rules.RequiredChecks)
}

func ValidateChecks(checks []tracker.ChangeCheckSpec) error {
	if len(checks) > 256 {
		return errors.New("at most 256 required checks are permitted")
	}
	names := map[string]bool{}
	for _, check := range checks {
		if strings.TrimSpace(check.Name) == "" || len(check.Name) > 128 || names[check.Name] || check.PrincipalID == "" || len(check.PrincipalID) > 128 || strings.TrimSpace(check.WorkflowID) == "" || len(check.WorkflowID) > 256 || !ValidHash(check.WorkflowSHA256, 64) || !slices.Contains([]string{"customer", "independent"}, check.Source) || check.MaxAgeSeconds < 60 || check.MaxAgeSeconds > 7*24*60*60 {
			return errors.New("checks require unique names, pinned principals and workflows, explicit source, and freshness from 60 seconds to 7 days")
		}
		names[check.Name] = true
	}
	return nil
}

func ValidateResult(version tracker.ChangeVersion, result tracker.ChangeCheckResult, principal string, worker bool) error {
	if result.HeadSHA != version.HeadSHA || result.RunID != version.RunID || result.PolicyID != version.PolicyID || result.ConfigDigest != version.Policy.ConfigDigest || result.CompletedAt.Before(version.CreatedAt) {
		return errors.New("CI result does not match the immutable head, run, policy, and configuration")
	}
	if !slices.Contains([]string{"success", "failure", "cancelled", "skipped"}, result.Conclusion) {
		return errors.New("CI result requires a terminal conclusion")
	}
	for _, check := range version.Checks {
		if check.CheckRunID != result.CheckRunID {
			continue
		}
		if check.PrincipalID != principal || check.WorkflowID != result.WorkflowID || check.WorkflowSHA256 != result.WorkflowSHA256 || check.Source != result.Source || worker && check.Source == "independent" {
			return errors.New("CI source, authenticated principal, or workflow does not match the expected check")
		}
		if len(result.Evidence) == 0 {
			return errors.New("CI results require evidence references")
		}
		return ValidateArtifacts(result.Evidence)
	}
	return errors.New("CI check run was not requested for this version")
}

func Summarize(detail tracker.ChangeDetail, policyID, reviewPolicyID string, now time.Time) tracker.ChangeSummary {
	return summarize(detail, policyID, reviewPolicyID, now, false, nil)
}

func SummarizeCurrentVersion(detail tracker.ChangeDetail, policyID, reviewPolicyID string, now time.Time, priorApproval bool) tracker.ChangeSummary {
	return summarize(detail, policyID, reviewPolicyID, now, priorApproval, nil)
}

func SummarizeCurrentVersionWithAuditDispositions(detail tracker.ChangeDetail, policyID, reviewPolicyID string, now time.Time, priorApproval bool, dispositions map[int64][]securityaudit.Disposition) tracker.ChangeSummary {
	return summarize(detail, policyID, reviewPolicyID, now, priorApproval, dispositions)
}

type CompatibilityGates struct {
	LandingMode          string
	Kind                 string
	LandingCommandDigest string
	GitHubCIDigest       string
	PlanReview           string
	AutomatedReview      string
	RequiredChecks       int
	Validator            bool
	SecurityAudit        bool
	HumanReview          bool
	PlanEnabled          bool
	GitHubPullRequest    bool
}

type CompatibilityPolicy struct {
	ID    string
	Gates CompatibilityGates
}

type CompatibilityVersion struct {
	PolicyID     string
	Policy       CompatibilityPolicy
	ReviewPolicy tracker.ChangeReviewPolicy
}

func CompatibilityPolicyOf(descriptor policy.Descriptor) CompatibilityPolicy {
	g := descriptor.Gates
	return CompatibilityPolicy{ID: descriptor.ID, Gates: CompatibilityGates{
		LandingMode: g.LandingMode, Kind: g.Kind, LandingCommandDigest: g.LandingCommandDigest, GitHubCIDigest: g.GitHubCIDigest,
		PlanReview: g.PlanReview, AutomatedReview: g.AutomatedReview, RequiredChecks: g.RequiredChecks, Validator: g.Validator,
		SecurityAudit: g.SecurityAudit, HumanReview: g.HumanReview, PlanEnabled: g.PlanEnabled, GitHubPullRequest: g.GitHubPullRequest,
	}}
}

func CurrentPolicyIdentities(version *tracker.ChangeVersion, approved policy.Descriptor, rules tracker.ChangeReviewPolicy) (string, string) {
	if version == nil {
		return CompatiblePolicyIdentities(nil, CompatibilityPolicyOf(approved), rules)
	}
	return CompatiblePolicyIdentities(&CompatibilityVersion{PolicyID: version.PolicyID, Policy: CompatibilityPolicyOf(version.Policy), ReviewPolicy: version.ReviewPolicy}, CompatibilityPolicyOf(approved), rules)
}

func CompatiblePolicyIdentities(version *CompatibilityVersion, approved CompatibilityPolicy, rules tracker.ChangeReviewPolicy) (string, string) {
	policyID, reviewID := approved.ID, rules.ID
	if version == nil {
		return policyID, reviewID
	}
	if version.Policy.Gates.LandingMode == gate.LandingRollingBarrier {
		return "", reviewID
	}
	rules.PolicyID = policyID
	if version.PolicyID != version.Policy.ID || version.ReviewPolicy.ID == "" ||
		policyID != "" && reviewID == "" || validatePolicy(rules, approved) != nil {
		return policyID, reviewID
	}
	if policyID != "" && !gatesSatisfied(version.Policy.Gates, approved.Gates) ||
		rules.RequireReview && !version.ReviewPolicy.RequireReview {
		return policyID, reviewID
	}
	prior := make(map[string][]tracker.ChangeCheckSpec, len(version.ReviewPolicy.RequiredChecks))
	for _, check := range version.ReviewPolicy.RequiredChecks {
		prior[check.Name] = append(prior[check.Name], check)
	}
	for _, check := range rules.RequiredChecks {
		if !slices.ContainsFunc(prior[check.Name], func(prior tracker.ChangeCheckSpec) bool {
			return prior.PrincipalID == check.PrincipalID &&
				prior.WorkflowID == check.WorkflowID && prior.WorkflowSHA256 == check.WorkflowSHA256 &&
				prior.Source == check.Source && prior.MaxAgeSeconds <= check.MaxAgeSeconds
		}) {
			return policyID, reviewID
		}
	}
	return version.PolicyID, version.ReviewPolicy.ID
}

func gatesSatisfied(version, current CompatibilityGates) bool {
	if current.Validator && !version.Validator || current.SecurityAudit && !version.SecurityAudit ||
		current.HumanReview && !version.HumanReview || current.PlanEnabled && !version.PlanEnabled ||
		current.GitHubPullRequest && !version.GitHubPullRequest ||
		current.AutomatedReview == gate.AutomatedReviewRequired && version.AutomatedReview != gate.AutomatedReviewRequired {
		return false
	}
	if current.Kind != "" && current.Kind != version.Kind ||
		current.LandingCommandDigest != "" && current.LandingCommandDigest != version.LandingCommandDigest ||
		current.GitHubCIDigest != "" && current.GitHubCIDigest != version.GitHubCIDigest {
		return false
	}
	return !current.PlanEnabled || current.PlanReview == "" || current.PlanReview == version.PlanReview || current.PlanReview == gate.PlanReviewBoth
}

func summarize(detail tracker.ChangeDetail, policyID, reviewPolicyID string, now time.Time, priorApproval bool, dispositions map[int64][]securityaudit.Disposition) tracker.ChangeSummary {
	summary := tracker.ChangeSummary{NativeReview: "pending", ExternalReview: "not_linked", Checks: "missing", Status: "draft", Messages: []string{}}
	var current *tracker.ChangeVersion
	for i := range detail.Versions {
		if detail.Versions[i].ID == detail.Change.CurrentVersion {
			current = &detail.Versions[i]
			break
		}
	}
	if current == nil {
		summary.Messages = append(summary.Messages, "No immutable version has been published.")
		return summary
	}
	if landed := detail.Change.CurrentLanding(); landed != nil {
		summary.NativeReview, summary.Checks, summary.Status = "approved", "not_required", "landed"
		if !current.ReviewPolicy.RequireReview {
			summary.NativeReview = "not_required"
		}
		summary.Messages = append(summary.Messages, "Landed on "+landed.BaseRef+" as "+landed.MergeSHA+".")
		return summary
	}
	summary.Status = "needs_evidence"
	if current.External != nil {
		summary.ExternalReview = "external_gate"
		summary.Messages = append(summary.Messages, "GitHub required reviews and protected merge checks are evaluated by the repository integration.")
	}
	if !current.ReviewPolicy.RequireReview {
		summary.NativeReview = "not_required"
	}
	summary.SecurityAudit = "pending"
	if !current.Policy.Gates.SecurityAudit {
		summary.SecurityAudit = "not_required"
	}
	auditBlocked := false
	auditPassed := !current.Policy.Gates.SecurityAudit
	validatorPassed := !current.Policy.Gates.Validator
	implementationReviewed := current.Policy.Gates.AutomatedReview != gate.AutomatedReviewRequired
	latest := map[string]string{}
	staleApproval := priorApproval
	for _, review := range detail.Reviews {
		if review.SecurityAudit != nil {
			if review.VersionID == current.ID {
				run := review.SecurityAudit.Run
				key := securityaudit.Key{ProjectID: string(detail.Change.ProjectID), Repository: current.Repository, PRNumber: run.PRNumber, BaseSHA: current.BaseSHA, HeadSHA: current.HeadSHA}
				evaluation := securityaudit.Evaluate(run, nil, key, "", []string{"none"})
				allowed := evaluation.Allowed && review.Decision == "approved"
				if values := dispositions[run.ID]; len(values) > 0 {
					workflow, err := config.ApplyNativePolicy(config.Workflow{Config: config.Default()}, current.Policy)
					allowed = false
					if err == nil {
						matched := make([]securityaudit.Disposition, 0, len(values))
						for _, value := range values {
							if value.AuditRunID == run.ID {
								matched = append(matched, value)
							}
						}
						evaluation = securityaudit.Evaluate(run, matched, key, securityaudit.ServiceIdentity(string(detail.Change.ProjectID)), workflow.Config.Gate.SecurityAudit.BlockOn)
						allowed = evaluation.Allowed
					}
				}
				auditBlocked = auditBlocked || review.Decision == "changes_requested" && !allowed
				if !review.SecurityAudit.Landing {
					auditPassed = allowed
				}
			}
			continue
		}

		if review.ImplementationReview != nil {
			if review.VersionID == current.ID {
				implementationReviewed = review.Decision == "approved" && review.ImplementationReview.Verdict == "pass"
				if current.Policy.Gates.AutomatedReview == gate.AutomatedReviewRequired {
					validatorPassed = !current.Policy.Gates.Validator
				}
			}
			continue
		}
		if review.Validator != nil {
			if review.VersionID == current.ID {
				validatorPassed = review.Decision == "approved" && review.Validator.Verdict == "pass"
			}
			continue
		}
		if review.VersionID == current.ID && review.Decision != "commented" {
			latest[review.Actor.PrincipalID] = review.Decision
		} else if review.Decision == "approved" {
			staleApproval = true
		}
	}
	for _, decision := range latest {
		if decision == "approved" && summary.NativeReview == "pending" {
			summary.NativeReview = "approved"
		}
		if decision == "changes_requested" {
			summary.NativeReview = "changes_requested"
		}
	}
	if staleApproval && summary.NativeReview == "pending" {
		summary.NativeReview = "stale"
		summary.Messages = append(summary.Messages, "Approval belongs to an older version. Review the current version.")
	}
	if len(current.Checks) > 0 {
		summary.Checks = "success"
	} else if current.ReviewPolicy.ID != "" && len(current.ReviewPolicy.RequiredChecks) == 0 {
		summary.Checks = "not_required"
	}
	for _, expected := range current.Checks {
		found := false
		for _, result := range detail.Checks {
			if result.VersionID != current.ID || result.CheckRunID != expected.CheckRunID {
				continue
			}
			found = true
			if result.Conclusion != "success" {
				summary.Checks = "failure"
			} else if !now.Before(result.CompletedAt.Add(time.Duration(expected.MaxAgeSeconds)*time.Second)) || result.ReceivedAt.After(now) {
				summary.Checks = "stale"
			}
			for _, artifact := range result.Evidence {
				if artifact.Availability != "available" {
					summary.Checks = "missing"
				}
			}
		}
		if !found {
			summary.Checks = "missing"
		}
	}
	if current.Policy.Gates.SecurityAudit && !auditBlocked && auditPassed && policyID == current.PolicyID && reviewPolicyID == current.ReviewPolicy.ID {
		summary.SecurityAudit = "passed"
	}
	checksSatisfied := slices.Contains([]string{"success", "not_required"}, summary.Checks)
	if !checksSatisfied {
		summary.Messages = append(summary.Messages, "Current version checks are "+summary.Checks+". Missing or stale evidence does not pass review.")
	}
	if !auditBlocked && auditPassed && validatorPassed && implementationReviewed && checksSatisfied && slices.Contains([]string{"approved", "not_required"}, summary.NativeReview) {
		summary.Status = "reviewed"
	}
	if policyID != current.PolicyID || reviewPolicyID != current.ReviewPolicy.ID {
		summary.Status = "stale_policy"
		summary.Messages = append(summary.Messages, "Approved repository or review policy changed. Publish a new version with the current policy.")
	}
	return summary
}

func ReviewState(detail tracker.ChangeDetail, versionID, headSHA string) connector.ChangeReview {
	result := connector.ChangeReview{}
	for _, version := range detail.Versions {
		if version.ID == versionID && detail.Change.CurrentVersion == versionID && (headSHA != "" && version.HeadSHA == headSHA) && detail.Summary.Status != "stale_policy" {
			result.Current = true
		}
	}
	if !result.Current {
		return result
	}
	result.RepairPending = len(IndependentRepairDependencies(detail)) != 0
	result.ChangesRequested = detail.Summary.NativeReview == "changes_requested"
	for _, version := range detail.Versions {
		if version.ID != versionID {
			continue
		}
		for _, expected := range version.Checks {
			for _, check := range detail.Checks {
				if check.VersionID == versionID && check.CheckRunID == expected.CheckRunID && check.Conclusion != "success" {
					result.ChangesRequested = true
				}
			}
		}
	}
	sourceRework, validatorRework, auditRework := false, false, false
	var unsatisfiableCriteria []string
	for _, review := range detail.Reviews {
		if review.VersionID != versionID {
			continue
		}
		switch {
		case review.ImplementationReview != nil:
			sourceRework = review.ImplementationReview.Verdict != gate.ValidatorVerdictPass
		case review.Validator != nil:
			unsatisfiableCriteria = nil
			capabilityUnavailable := false
			if review.Validator.Verdict == gate.ValidatorVerdictWait {
				unsatisfiableCriteria = review.Validator.UnsatisfiableCriteria()
				capabilityUnavailable = len(review.Validator.CapabilityUnavailableCriteria()) > 0
			}
			validatorRework = review.Validator.Verdict != gate.ValidatorVerdictPass && len(unsatisfiableCriteria) == 0 && !capabilityUnavailable
		case review.SecurityAudit != nil:
			auditRework = auditRework || review.Decision == "changes_requested" && detail.Summary.SecurityAudit != "passed" && detail.Summary.Status != "landed"
		}
	}
	result.ChangesRequested = result.ChangesRequested || sourceRework || validatorRework || auditRework
	result.UnsatisfiableCriteria = unsatisfiableCriteria
	result.Reviewed = (detail.Summary.Status == "reviewed" || detail.Summary.Status == "landed") && !result.ChangesRequested && !result.CriteriaWait()
	return result
}
