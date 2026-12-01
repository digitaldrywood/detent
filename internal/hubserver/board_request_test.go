package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestBoardModelCardPreservesCollections(t *testing.T) {
	t.Parallel()
	for _, role := range []string{"operator", "reporter"} {
		for _, populated := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/populated=%t", role, populated), func(t *testing.T) {
				issue := tracker.NativeIssue{}
				if populated {
					issue.Labels, issue.Assignees = []string{"example"}, []string{"owner"}
					issue.Dependencies = []tracker.NativeWorkItemID{"wi_dependency"}
					issue.Blockers = []tracker.NativeDependency{{ID: "wi_dependency"}}
					issue.Dependents, issue.Related = issue.Blockers, issue.Blockers
					issue.ExternalReferences = []tracker.ExternalReference{{Provider: "github", ID: "1"}}
				}
				reporter := &viewstore.BoardReporterRelations{Dependencies: issue.Dependencies, Blockers: issue.Blockers, Dependents: issue.Dependents, Related: issue.Related}
				card, err := boardModelCard(hubscope.NativeScope{Credential: hubapi.APICredential{HostedRole: role}}, viewstore.BoardRecord{PageIssue: &issue, ReporterRelations: reporter})
				if err != nil {
					t.Fatal(err)
				}
				if populated && !reflect.DeepEqual(card.Issue, issue) {
					t.Fatal("populated collections changed")
				}
				raw, err := json.Marshal(card.Issue)
				if err != nil {
					t.Fatal(err)
				}
				var fields map[string]json.RawMessage
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Fatal(err)
				}
				for _, field := range []string{"labels", "assignees", "dependencies", "blockers", "dependents", "related", "external_references"} {
					if len(fields[field]) == 0 || fields[field][0] != '[' {
						t.Errorf("%s is not an array: %s", field, fields[field])
					}
				}
				compact := operatortool.NativeItemPage("project_example", tracker.Page[tracker.NativeIssue]{Items: []tracker.NativeIssue{card.Issue}})
				raw, err = json.Marshal(compact.Items[0])
				if err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal(raw, &fields); err != nil {
					t.Fatal(err)
				}
				if string(fields["external_references"]) != "[]" {
					t.Errorf("work_list external_references must be [], got %s", fields["external_references"])
				}
			})
		}
	}
}

func TestNativeIssueChangePagePreservesScopedChange(t *testing.T) {
	t.Parallel()
	const size = 2
	details := &memoryRunDetails{}
	service := newPostgresNativeService(t, Config{RunDetails: details})
	original := service.database.postgres
	scopes := []hubscope.NativeScope{}
	for _, org := range []tracker.OrganizationID{"org_first", "org_first_second"} {
		fixture := newNativeFixture(t, service, org, "Example Change")
		scope := hubscope.NativeScope{Organization: org, Project: fixture.project.ID}
		scopes = append(scopes, scope)
		now := service.config.Clock().UTC().Truncate(time.Microsecond)
		for number := 1; number <= size; number++ {
			id := tracker.NativeWorkItemID(fmt.Sprintf("wi_change_%04d", number))
			issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: org, ProjectID: scope.Project, WorkItemID: id, Number: number, Revision: 1}, Title: "Example Change", State: "Todo", Change: &tracker.NativeIssueChange{Connector: tracker.NativeChangeConnectorNone, ChangeID: "change_" + string(org) + "_" + string(id), HeadSHA: strings.Repeat("a", 40)}}
			payload, err := viewstore.NewContent(details).PrepareBoard(t.Context(), tracker.NativeBoardCard{Issue: issue})
			if err != nil {
				t.Fatal(err)
			}
			if err := original.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
				item, err := w.CreateWorkItem(t.Context(), corestore.WorkItem{OrganizationID: org, ProjectID: scope.Project, NativeID: id, Number: int64(number), Title: issue.Title, WorkflowStateName: new("Todo")})
				if err != nil {
					return err
				}
				row := viewstore.BoardRecord{OrganizationID: org, ProjectID: scope.Project, WorkItemID: id, SourceRevision: item.Revision, Position: viewstore.BoardPosition{State: "Todo", Identifier: fmt.Sprintf("example#%d", number)}, CreatedAt: now, UpdatedAt: now, Payload: payload, PageIssue: &issue, ListIssue: &issue, ListBytes: 1024, ProjectedAt: now, ReporterRelations: &viewstore.BoardReporterRelations{}, Display: viewstore.BoardDisplay{Ready: true, Exact: true, ChangePrincipalID: "example"}}
				return w.ReplaceBoardItem(t.Context(), viewstore.BoardUpdate{ProjectID: scope.Project, WorkItemID: id, ExpectedRevision: item.Revision, Current: &row})
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	details.beforeRead = func(context.Context) error { return errors.New("Change page read an object") }
	for _, scope := range scopes {
		for _, role := range []string{"operator", "reporter"} {
			t.Run(fmt.Sprintf("%s/%s", scope.Organization, role), func(t *testing.T) {
				selected := scope
				selected.Credential.HostedRole, selected.Credential.HostedPrincipal = role, "example"
				issue := tracker.NativeIssue{NativeReference: tracker.NativeReference{OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItemID: "wi_change_0002", Revision: 1}}
				err := service.readNativeIssueChangePage(t.Context(), selected, &issue)
				if err != nil || issue.Change == nil || issue.Change.ChangeID != "change_"+string(scope.Organization)+"_wi_change_0002" || issue.Change.HeadSHA != strings.Repeat("a", 40) {
					t.Fatalf("projected Change=%+v, error=%v", issue.Change, err)
				}
			})
		}
	}
}
