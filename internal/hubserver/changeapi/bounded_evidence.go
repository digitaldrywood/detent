package changeapi

import (
	"encoding/json"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/securityaudit"

	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type summaryValidatorResult struct {
	Verdict string
}

type summarySecurityFinding struct {
	Certainty string `json:"certainty"`
	Status    string `json:"status,omitempty"`
	ID        string `json:"id"`
	Severity  string `json:"severity,omitempty"`
}

type summarySecurityRun struct {
	ID              int64
	InvocationID    string
	ProjectID       string
	Repository      string
	PRNumber        int
	BaseSHA         string
	HeadSHA         string
	ReviewerVersion string
	ReviewerDigest  string
	WorkerPID       int
	WorkerPGID      int
	WorkerStartedAt time.Time
	ExitStatus      string
	Failure         string
	OutputDigest    string
	OutputBytes     int
	Verdict         string
	Summary         string
	Findings        []summarySecurityFinding
	StartedAt       time.Time
	CompletedAt     time.Time
}

type summarySecurityAuditReview struct {
	Landing bool               `json:"landing,omitempty"`
	Run     summarySecurityRun `json:"run"`
}

type summaryChangeReview struct {
	SecurityAudit        *summarySecurityAuditReview `json:"security_audit,omitempty"`
	ImplementationReview *summaryValidatorResult     `json:"implementation_review,omitempty"`
	Validator            *summaryValidatorResult     `json:"validator,omitempty"`
	ID                   string                      `json:"review_id"`
	VersionID            string                      `json:"version_id"`
	Decision             string                      `json:"decision"`
	Actor                tracker.Actor               `json:"actor"`
	CreatedAt            time.Time                   `json:"created_at"`
}

func appendSummaryChangeEvidence(detail *tracker.ChangeDetail, row eventstore.Evidence, raw []byte) error {
	if row.Kind != "review" {
		return AppendBoundedChangeEvidence(detail, row, raw, nil)
	}
	var projected summaryChangeReview
	if json.Unmarshal(raw, &projected) != nil || projected.ID == "" || projected.VersionID != hubapi.ValueOrEmpty(row.VersionID) || projected.Decision != row.Decision || projected.Actor.Kind != row.ActorKind || projected.Actor.PrincipalID != row.ActorPrincipalID || !sameTypedEvidenceTime(projected.CreatedAt, row.CreatedAt) {
		return eventstore.ErrInvalidRecord
	}
	if row.ReviewKind != "" {
		kind, landing := "human", false
		switch {
		case projected.SecurityAudit != nil:
			kind, landing = "security_audit", projected.SecurityAudit.Landing
		case projected.ImplementationReview != nil:
			kind = "implementation"
		case projected.Validator != nil:
			kind = "validator"
		}
		if row.ReviewKind != kind || row.ReviewLanding != landing {
			return eventstore.ErrInvalidRecord
		}
	}
	value := tracker.ChangeReview{
		ID:        projected.ID,
		VersionID: projected.VersionID,
		Decision:  projected.Decision,
		Actor:     projected.Actor,
		CreatedAt: projected.CreatedAt,
	}
	if projected.Validator != nil {
		value.Validator = &gate.ValidatorResult{Verdict: projected.Validator.Verdict}
	}
	if projected.ImplementationReview != nil {
		value.ImplementationReview = &gate.ValidatorResult{Verdict: projected.ImplementationReview.Verdict}
	}
	if projected.SecurityAudit != nil {
		run := projected.SecurityAudit.Run
		findings := make([]securityaudit.Finding, len(run.Findings))
		for i, f := range run.Findings {
			findings[i] = securityaudit.Finding{
				Certainty: f.Certainty,
				Status:    f.Status,
				ID:        f.ID,
				Severity:  f.Severity,
			}
		}
		value.SecurityAudit = &tracker.SecurityAuditReview{
			Landing: projected.SecurityAudit.Landing,
			Run: securityaudit.Run{
				ID:              run.ID,
				InvocationID:    run.InvocationID,
				ProjectID:       run.ProjectID,
				Repository:      run.Repository,
				PRNumber:        run.PRNumber,
				BaseSHA:         run.BaseSHA,
				HeadSHA:         run.HeadSHA,
				ReviewerVersion: run.ReviewerVersion,
				ReviewerDigest:  run.ReviewerDigest,
				WorkerPID:       run.WorkerPID,
				WorkerPGID:      run.WorkerPGID,
				WorkerStartedAt: run.WorkerStartedAt,
				ExitStatus:      run.ExitStatus,
				Failure:         run.Failure,
				OutputDigest:    run.OutputDigest,
				OutputBytes:     run.OutputBytes,
				Verdict:         run.Verdict,
				Summary:         run.Summary,
				Findings:        findings,
				StartedAt:       run.StartedAt,
				CompletedAt:     run.CompletedAt,
			},
		}
	}
	detail.Reviews = append(detail.Reviews, value)
	return nil
}

func AppendBoundedChangeEvidence(detail *tracker.ChangeDetail, row eventstore.Evidence, raw []byte, boundReview func(*gate.ValidatorResult) *gate.ValidatorResult) error {
	switch row.Kind {
	case "review":
		var value tracker.ChangeReview
		if json.Unmarshal(raw, &value) != nil || value.ID == "" || value.VersionID != hubapi.ValueOrEmpty(row.VersionID) || value.Decision != row.Decision || value.Actor.Kind != row.ActorKind || value.Actor.PrincipalID != row.ActorPrincipalID || !sameTypedEvidenceTime(value.CreatedAt, row.CreatedAt) {
			return eventstore.ErrInvalidRecord
		}
		if row.ReviewKind != "" {
			kind, landing := "human", false
			switch {
			case value.SecurityAudit != nil:
				kind, landing = "security_audit", value.SecurityAudit.Landing
			case value.ImplementationReview != nil:
				kind = "implementation"
			case value.Validator != nil:
				kind = "validator"
			}
			if row.ReviewKind != kind || row.ReviewLanding != landing {
				return eventstore.ErrInvalidRecord
			}
		}
		if boundReview != nil {
			value.Validator = boundReview(value.Validator)
			value.ImplementationReview = boundReview(value.ImplementationReview)
		}
		detail.Reviews = append(detail.Reviews, value)
	case "check":
		var value tracker.ChangeCheck
		if json.Unmarshal(raw, &value) != nil || value.VersionID != hubapi.ValueOrEmpty(row.VersionID) || value.CheckRunID != hubapi.ValueOrEmpty(row.SourceKey) || value.Actor.Kind != row.ActorKind || value.Actor.PrincipalID != row.ActorPrincipalID || !sameTypedEvidenceTime(value.ReceivedAt, row.CreatedAt) {
			return eventstore.ErrInvalidRecord
		}
		detail.Checks = append(detail.Checks, value)
	case "discussion":
		var value tracker.ChangeDiscussion
		if json.Unmarshal(raw, &value) != nil || value.ID == "" || value.VersionID != hubapi.ValueOrEmpty(row.VersionID) || value.Actor.Kind != row.ActorKind || value.Actor.PrincipalID != row.ActorPrincipalID || !sameTypedEvidenceTime(value.CreatedAt, row.CreatedAt) {
			return eventstore.ErrInvalidRecord
		}
		detail.Discussion = append(detail.Discussion, value)
	default:
		return eventstore.ErrInvalidRecord
	}
	return nil
}
