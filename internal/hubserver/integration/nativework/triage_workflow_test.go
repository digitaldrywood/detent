package nativework_test

import (
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strconv"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/neutralimport/neutralimporttest"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const triageTestTimestamp = "2026-09-01T12:00:00Z"

func readProjectRecord(t *testing.T, f hubfixture.Native, projectID tracker.ProjectID) projectstore.Record {
	t.Helper()
	var record projectstore.Record
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		record, err = r.ProjectRecord(t.Context(), projectID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return record
}

func TestNativeTriageWorkflowProjection(t *testing.T) {
	t.Parallel()
	for _, custom := range []bool{false, true} {
		for _, bound := range []bool{false, true} {
			t.Run(strconv.FormatBool(custom)+"/"+strconv.FormatBool(bound), func(t *testing.T) {
				f := hubfixture.NewNative(t, nil, "", "triage")
				if bound {
					if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
						project, err := w.ProjectRecord(t.Context(), f.Project.ID)
						if err != nil {
							return err
						}
						project.Settings.CheckoutRepository = "acme/orders"
						_, err = w.UpdateProjectRecord(t.Context(), project)
						return err
					}); err != nil {
						t.Fatal(err)
					}
				}
				states := hubfixture.States()
				states = append(states, tracker.NativeState{Name: "Triage", Dispatchable: true, Transitions: []string{"Todo"}})
				if custom {
					states = []tracker.NativeState{
						{Name: "Ready", Transitions: []string{"Working"}},
						{Name: "Working", Dispatchable: true},
						{Name: "Triage", Dispatchable: true, Transitions: []string{"Working"}},
					}
				}
				current := readProjectRecord(t, f, f.Project.ID)
				payload := map[string]any{
					"idempotency_key":   "triage-workflow",
					"expected_revision": strconv.FormatInt(current.Settings.Revision, 10),
					"intake":            "disabled",
					"projection":        "disabled",
					"states":            states,
				}
				response := f.Hub.Request(t, http.MethodPut, f.Base+"/integration", hubfixture.AdminToken, payload)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				project := readProjectRecord(t, f, f.Project.ID)
				if project.States[0].Name != "Triage" || project.States[0].Terminal || project.States[0].Dispatchable {
					t.Fatalf("lanes = %+v", project.States)
				}
				if custom && !reflect.DeepEqual(project.States, []tracker.NativeState{
					{Name: "Triage", Transitions: []string{"Working"}},
					{Name: "Ready", Transitions: []string{"Working"}},
					{Name: "Working", Dispatchable: true, Transitions: []string{}},
				}) {
					t.Fatalf("custom workflow changed: %+v", project.States)
				}
			})
		}
	}
}

func TestNativeGitHubTriageMigration(t *testing.T) {
	t.Parallel()
	for _, binding := range []string{"", "checkout", "repository"} {
		t.Run(binding, func(t *testing.T) {
			f := hubfixture.NewNative(t, nil, "", "triage-migration")
			historicalStates := hubfixture.States()
			if binding != "" {
				historicalStates = append([]tracker.NativeState{{Name: "Triage", Transitions: []string{"Todo"}}}, historicalStates...)
			}
			states, err := json.Marshal(historicalStates)
			if err != nil {
				t.Fatal(err)
			}
			source := neutralimporttest.New(t, os.DirFS("../../../.."), f.Project.OrganizationID, "projects", "repositories")
			projectID := tracker.ProjectID("prj_historical_triage")
			values := map[string]any{"id": projectID, "name": "Historical project", "slug": "historical-project", "profile": "native", "states_json": string(states), "created_at": triageTestTimestamp, "content_settings_revision": 1, "integration_revision": 1, "model_selection_revision": 1}
			if binding == "checkout" {
				values["checkout_repository"] = "acme/orders"
			}
			if binding == "repository" {
				source.Add("repositories", map[string]any{"id": 1, "github_node_id": "R_migration", "github_owner": "acme", "github_name": "orders", "created_at": triageTestTimestamp, "updated_at": triageTestTimestamp})
				values["repository_id"] = 1
			}
			source.Add("projects", values)
			input := postgres.CoreProjectImportSource{BundlePath: source.Write(), OrganizationID: f.Project.OrganizationID, Objects: f.Hub.Config.RunDetails}
			if count, err := f.Hub.Repository.ImportCoreProjects(t.Context(), input); err != nil || count != 1 {
				t.Fatalf("historical project import = %d, %v", count, err)
			}
			project := readProjectRecord(t, f, projectID)
			want := historicalStates
			if binding == "" {
				want = []tracker.NativeState{
					{Name: "Triage", Transitions: []string{"Todo", "Backlog", "Cancelled"}},
					{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done", "Cancelled"}},
					{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Blocked", "Human Review", "Merging", "Done", "Cancelled"}},
					{Name: "Blocked", Transitions: []string{"Todo", "In Progress", "Done", "Cancelled"}},
					{Name: "Human Review", Transitions: []string{"Done", "In Progress", "Blocked", "Merging", "Cancelled"}},
					{Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Blocked", "Human Review", "In Progress", "Cancelled"}},
					{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
					{Name: "Backlog", Transitions: []string{"Todo", "Cancelled"}},
					{Name: "Cancelled", Terminal: true, Transitions: []string{"Todo"}},
				}
			}
			if !reflect.DeepEqual(project.States, want) {
				t.Fatalf("historical workflow changed = %+v, want %+v", project.States, want)
			}
			current := readProjectRecord(t, f, f.Project.ID)
			if !reflect.DeepEqual(current.States, hubfixture.States()) {
				t.Fatalf("current project affected = %+v", current.States)
			}
			if project.States[0].Name != "Triage" || project.States[0].Dispatchable || project.States[0].Terminal || !slices.Contains(project.States[0].Transitions, "Todo") {
				t.Fatalf("migrated workflow = %+v", project.States)
			}
			var dispatchable, terminal bool
			if err := f.Hub.Admin.QueryRowContext(t.Context(), "SELECT dispatchable, terminal FROM project_workflow_states WHERE organization_id=$1 AND project_id=$2 AND name='Triage'", f.Project.OrganizationID, projectID).Scan(&dispatchable, &terminal); err != nil || dispatchable || terminal {
				t.Fatalf("migration flags = %t, %t, %v", dispatchable, terminal, err)
			}
		})
	}
}
