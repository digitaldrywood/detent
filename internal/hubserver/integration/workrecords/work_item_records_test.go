package workrecords_test

import (
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestWorkItemProvenanceDedupRespectsReporterVisibility(t *testing.T) {
	t.Parallel()
	f, projectID, base := hubfixture.OpenHostedSecurity(t, func(cfg *hubfixture.Config) {
		cfg.RunDetails = &memoryRunDetails{}
	})
	scope := hubscope.NativeScope{Organization: f.Primary, Project: projectID}
	states := append(hubfixture.States(), tracker.NativeState{Name: "Triage", Transitions: []string{"Todo"}})
	project := projectstore.Record{Core: corestore.Project{OrganizationID: scope.Organization, ID: scope.Project, Name: "Example project", Slug: "example-project", Profile: "native", RequireDependencies: true}, States: states}
	if err := f.Repository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		created, err := w.ProjectRecord(t.Context(), scope.Project)
		if err != nil {
			return err
		}
		created.Core.Name, created.Core.Slug, created.Core.RequireDependencies = project.Core.Name, project.Core.Slug, project.Core.RequireDependencies
		created.States = project.States
		_, err = w.UpdateProjectRecord(t.Context(), created)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	owner := f.User(t, "owner", "reporter", "owner@example.test", "", "")
	other := f.User(t, "other", "reporter", "other@example.test", "", "")
	for _, reporter := range []hubfixture.HostedUser{owner, other} {
		if err := f.Repository.WriteTenant(t.Context(), scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			member, err := w.AccessMember(t.Context(), reporter.Identity.Subject)
			if err != nil {
				return err
			}
			if err := w.SetAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: scope.Organization, UserID: member.UserID, ProjectID: scope.Project, CanWrite: true}); err != nil {
				return err
			}
			return w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: scope.Organization, TokenID: member.PrincipalID, ProjectID: scope.Project})
		}); err != nil {
			t.Fatal(err)
		}
	}
	now := f.Now()
	request := tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "owner-file"}, Type: "bug", Title: "Example report", Body: reporterBugSections + hubfixture.IssueContractSections, Provenance: &tracker.Provenance{Provider: "github", ExternalID: "issue-42", AuthorID: "external-user", CreatedAt: now, UpdatedAt: now, ObservedAt: now}}
	created := f.Request(t, owner, http.MethodPost, base+"/work-items", request)
	hubfixture.RequireStatus(t, created, http.StatusOK)
	var original tracker.NativeIssue
	hubfixture.Decode(t, created, &original)
	identical := f.Request(t, owner, http.MethodPost, base+"/work-items", request)
	hubfixture.RequireStatus(t, identical, http.StatusOK)
	if created.Body.String() != identical.Body.String() {
		t.Fatal("reporter issue replay changed its safe stored response")
	}
	retry := request
	retry.IdempotencyKey = "owner-retry"
	replayed := f.Request(t, owner, http.MethodPost, base+"/work-items", retry)
	hubfixture.RequireStatus(t, replayed, http.StatusOK)
	var duplicate tracker.NativeIssue
	hubfixture.Decode(t, replayed, &duplicate)
	if duplicate.WorkItemID != original.WorkItemID || duplicate.Body != original.Body {
		t.Fatalf("same-reporter provenance retry changed issue: got=%+v original=%+v", duplicate, original)
	}
	invalid := request
	invalid.IdempotencyKey = "owner-invalid-provenance"
	invalid.Provenance = new(tracker.Provenance)
	*invalid.Provenance = *request.Provenance
	invalid.Provenance.AuthorID = ""
	hubfixture.RequireStatus(t, f.Request(t, owner, http.MethodPost, base+"/work-items", invalid), http.StatusUnprocessableEntity)
	challenged := request
	challenged.IdempotencyKey = "owner-unsupported-challenge"
	challenged.ChallengeToken = "example-challenge"
	challenged.NotDuplicateOf = []int{original.Number}
	hubfixture.RequireCode(t, f.Request(t, owner, http.MethodPost, base+"/work-items", challenged), http.StatusUnprocessableEntity, "invalid_request")
	foreign := request
	foreign.IdempotencyKey = "other-reporter-file"
	response := f.Request(t, other, http.MethodPost, base+"/work-items", foreign)
	hubfixture.RequireStatus(t, response, http.StatusNotFound)
}
