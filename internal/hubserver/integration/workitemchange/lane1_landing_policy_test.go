package workitemchange_test

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/securityaudit"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestChangeLandingPreservesCompatiblePolicyEvidence(t *testing.T) {
	t.Parallel()
	h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
		*cfg = hubfixture.WithoutBackgroundMaintenance(*cfg)
	})
	owner := h.User(t, "review_admin", "owner", "review-admin@example.test", "", "")
	for _, test := range []struct {
		name                string
		changePolicy        func(*policy.Descriptor)
		seedHistoricalAudit bool
		postApproval        bool
		wantStatus          int
	}{
		{name: "unchanged", wantStatus: http.StatusOK},
		{name: "non-gate configuration", changePolicy: func(p *policy.Descriptor) { p.ConfigDigest = policy.Digest([]byte("updated configuration")) }, wantStatus: http.StatusOK},
		{name: "merge method", changePolicy: func(p *policy.Descriptor) { p.Gates.MergeMethod = "merge" }, wantStatus: http.StatusOK},
		{name: "legacy security audit gate does not block landing", changePolicy: func(p *policy.Descriptor) { p.Gates.SecurityAudit = true }, postApproval: true, wantStatus: http.StatusOK},
		{name: "historical security audit on current version does not block approval or landing", changePolicy: func(p *policy.Descriptor) { p.Gates.SecurityAudit = true }, seedHistoricalAudit: true, postApproval: true, wantStatus: http.StatusOK},
		{name: "validator requirement", changePolicy: func(p *policy.Descriptor) { p.Gates.Validator = true }, wantStatus: http.StatusConflict},
	} {
		t.Run(test.name, func(t *testing.T) {
			project := hubtest.Project(t, h.Repository, h.Primary, hubtest.ProjectOptions{Name: test.name, States: hubfixture.States()})
			hubtest.Policy(t, h.Repository, h.Config.RunDetails, project, hubtest.PolicyOptions{Now: h.Now()})
			h.Grant(t, owner, project.ID, true, false)
			base := hubfixture.ProjectBase(h.Primary, project.ID)
			created := h.Request(t, owner, http.MethodPost, base+"/work-items", tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "item"}, Title: "Example source", Body: hubfixture.IssueBody(), State: "Todo"})
			hubfixture.RequireStatus(t, created, http.StatusOK)
			var item tracker.NativeIssue
			hubfixture.Decode(t, created, &item)
			path := base + "/work-items/" + string(item.WorkItemID) + "/changes"
			created = h.Request(t, owner, http.MethodPost, path, tracker.CreateChange{Mutation: tracker.Mutation{IdempotencyKey: "change"}, Title: "Example source"})
			hubfixture.RequireStatus(t, created, http.StatusOK)
			var change tracker.ChangeRequest
			hubfixture.Decode(t, created, &change)
			path += "/" + change.ID
			input := hubfixture.ChangeInput()
			published := h.Request(t, owner, http.MethodPost, path+"/versions", tracker.PublishChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "version"}, ChangeVersionInput: input})
			hubfixture.RequireStatus(t, published, http.StatusOK)
			var version tracker.ChangeVersion
			hubfixture.Decode(t, published, &version)
			if test.changePolicy != nil {
				next := hubfixture.Policy()
				test.changePolicy(&next)
				next = next.WithID()
				row, err := eventstore.NewContent(h.Config.RunDetails).PrepareProjectPolicy(t.Context(), item.OrganizationID, next)
				if err != nil {
					t.Fatal(err)
				}
				row.ProjectID, row.ApprovedBy, row.ApprovedAt = item.ProjectID, "example-owner", h.Now()
				if err := h.Repository.WriteTenant(t.Context(), item.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.ApproveProjectPolicy(t.Context(), row, input.PolicyID)
				}); err != nil {
					t.Fatal(err)
				}
			}
			const historicalAuditID = "review_historical_audit"
			if test.seedHistoricalAudit {
				now := h.Now()
				run := securityaudit.Run{
					ID:              1,
					IssueID:         string(item.WorkItemID),
					ProjectID:       string(item.ProjectID),
					Repository:      version.Repository,
					BaseSHA:         version.BaseSHA,
					HeadSHA:         version.HeadSHA,
					InvocationID:    "audit-historical",
					Verdict:         securityaudit.VerdictFail,
					WorkerPID:       1,
					WorkerPGID:      1,
					WorkerStartedAt: now,
					StartedAt:       now,
					CompletedAt:     now,
					OutputBytes:     2,
					OutputDigest:    securityaudit.OutputDigest("{}"),
					Summary:         "Historical security audit",
					ExitStatus:      securityaudit.ExitStatusSuccess,
					ReviewerVersion: securityaudit.ReviewerVersion,
					ReviewerDigest:  securityaudit.ReviewerDigest(),
					Findings:        []securityaudit.Finding{{ID: "finding_historical", Severity: "p1", Body: "Historical finding", Certainty: securityaudit.CertaintyConfirmed}},
				}
				auditReview := tracker.ChangeReview{
					ID:        historicalAuditID,
					VersionID: version.ID,
					Decision:  "changes_requested",
					Body:      "Historical security audit failure",
					Actor:     tracker.Actor{Kind: "runner", PrincipalID: "runner_historical"},
					CreatedAt: now,
					SecurityAudit: &tracker.SecurityAuditReview{
						VersionID: version.ID,
						SessionID: 1,
						Verdict:   "rework",
						Run:       run,
					},
				}
				auditRaw, err := json.Marshal(auditReview)
				if err != nil {
					t.Fatal(err)
				}
				content := eventstore.NewContent(h.Config.RunDetails)
				auditRow, err := content.PrepareEvidence(t.Context(), eventstore.Evidence{OrganizationID: item.OrganizationID, ChangeID: change.ID, VersionID: &version.ID, Kind: "review", CreatedAt: now}, auditRaw)
				if err != nil {
					t.Fatal(err)
				}
				if err := h.Repository.WriteTenant(t.Context(), item.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					_, err := w.AppendEvidence(t.Context(), auditRow)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				if _, err := h.Repository.BackfillCurrentChangeReviews(t.Context(), item.OrganizationID, content, 100); err != nil {
					t.Fatal(err)
				}
			}
			if test.postApproval {
				approved := h.Request(t, owner, http.MethodPost, path+"/versions/"+version.ID+"/reviews", tracker.ReviewChange{Mutation: tracker.Mutation{IdempotencyKey: "approve"}, Decision: "approved", Body: "Approve under legacy security_audit policy"})
				hubfixture.RequireStatus(t, approved, http.StatusOK)
			}
			landed := h.Request(t, owner, http.MethodPost, path+"/versions/"+version.ID+"/landing", tracker.LandChangeVersion{Mutation: tracker.Mutation{IdempotencyKey: "landing"}, MergeSHA: strings.Repeat("d", 40), BaseRef: "main", Method: "squash"})
			hubfixture.RequireStatus(t, landed, test.wantStatus)
			if test.wantStatus == http.StatusOK {
				var result tracker.ChangeRequest
				hubfixture.Decode(t, landed, &result)
				if result.CurrentVersion != version.ID || result.Landed == nil || result.Landed.VersionID != version.ID {
					t.Fatalf("landing changed reviewed source: %+v", result)
				}
				if test.seedHistoricalAudit {
					fetched := h.Request(t, owner, http.MethodGet, path, nil)
					hubfixture.RequireStatus(t, fetched, http.StatusOK)
					var detail tracker.ChangeDetail
					hubfixture.Decode(t, fetched, &detail)
					var foundAudit bool
					for _, r := range detail.Reviews {
						if r.ID == historicalAuditID && r.SecurityAudit != nil && r.SecurityAudit.Run.Summary == "Historical security audit" {
							foundAudit = true
							break
						}
					}
					if !foundAudit {
						t.Fatalf("historical security_audit review not readable after landing: %+v", detail.Reviews)
					}
				}
			}
		})
	}
}
