package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestProjectPageSchedulerAndLiveRoute(t *testing.T) {
	t.Parallel()
	reads := 0
	details := &memoryRunDetails{beforeRead: func(_ context.Context) error { reads++; return nil }}
	service := newPostgresNativeService(t, Config{RunDetails: hubmaintenance.LimitDetails(details)})
	original := service.database.postgres
	details.beforeRead = func(context.Context) error {
		reads++
		if original.Stats().AcquiredConns() != 0 {
			t.Error("project object read held a database connection")
		}
		return nil
	}
	t.Cleanup(func() { service.config.TenantRepository = original; service.config.AccessRepository = original })
	for _, org := range []tracker.OrganizationID{"org_first", "org_first_second"} {
		t.Run(string(org), func(t *testing.T) {
			service.config.TenantRepository, service.config.AccessRepository = original, original
			fixture := newNativeFixture(t, service, org, "Example")
			service.config.Hosted = &hostedplans.HostedConfig{OrganizationID: string(org)}
			scheduler, err := service.newReadModelMaintenance()
			service.config.Hosted = nil
			if err != nil {
				t.Fatal(err)
			}
			for range []int{2} {
				inherited := config.ModelSelection{
					Enabled: new(true),
					Stages: map[string]config.ModelSelectionStage{
						"code":   {Backend: new(config.AgentBackendCodex), Model: new(string(org)), Effort: new("high")},
						"review": {Backend: new(config.AgentBackendAntigravity), Model: new("gemini-4-neon"), Effort: new("medium")},
					},
				}
				override := config.ModelSelection{
					Stages: map[string]config.ModelSelectionStage{
						"merge": {Model: new("example-merge"), Effort: new("low")},
					},
					Sources: map[string]string{},
				}
				prepare := func(value any) eventstore.Receipt {
					t.Helper()
					raw, err := json.Marshal(value)
					if err != nil {
						t.Fatal(err)
					}
					receipt, err := eventstore.NewContent(details).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: org}, raw)
					if err != nil {
						t.Fatal(err)
					}
					return receipt
				}
				inheritedRef, overrideRef, workflowRef := prepare(inherited), prepare(override), prepare("# Workflow "+string(org))
				if err := original.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					models, err := w.OrganizationModels(t.Context())
					if err != nil {
						return err
					}
					if err := w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{OrganizationID: org, Revision: models.Revision + 1, Payload: eventstore.Reference(inheritedRef.PayloadObjectKey, inheritedRef.PayloadSHA256, inheritedRef.PayloadBytes, inheritedRef.PayloadContentBytes)}, models.Revision); err != nil {
						return err
					}
					record, err := w.ProjectRecord(t.Context(), fixture.project.ID)
					if err != nil {
						return err
					}
					record.Settings.WorkflowKey, record.Settings.WorkflowSHA256, record.Settings.WorkflowBytes, record.Settings.WorkflowContentBytes = workflowRef.PayloadObjectKey, workflowRef.PayloadSHA256, workflowRef.PayloadBytes, workflowRef.PayloadContentBytes
					if _, err := w.UpdateProjectRecord(t.Context(), record); err != nil {
						return err
					}
					record.Settings.ModelKey, record.Settings.ModelSHA256, record.Settings.ModelBytes, record.Settings.ModelContentBytes = overrideRef.PayloadObjectKey, overrideRef.PayloadSHA256, overrideRef.PayloadBytes, overrideRef.PayloadContentBytes
					return w.UpdateProjectModel(t.Context(), record.Settings)
				}); err != nil {
					t.Fatal(err)
				}
				var sourceModel *config.ModelSelection
				read := func(project tracker.ProjectID) tracker.NativeProject {
					t.Helper()
					response := performHubAPIRequest(t, service, http.MethodGet, fixture.base, testHubAdminToken, nil)
					requireNativeStatus(t, response, http.StatusOK)
					var got tracker.NativeProject
					decodeHubResponse(t, response, &got)
					if got.OrganizationID != org || got.ID != project || got.WorkflowMarkdown != "# Workflow "+string(org) {
						t.Fatalf("wrong project: %+v", got)
					}
					var model config.ModelSelection
					if err := json.Unmarshal(got.ModelSelection, &model); err != nil {
						t.Fatal(err)
					}
					if model.Stages["code"].Model == nil || *model.Stages["code"].Model != string(org) || model.Stages["merge"].Model == nil || *model.Stages["merge"].Model != "example-merge" {
						t.Fatal("model lost tenant selection or project stage override")
					}
					for name, want := range inherited.Stages {
						if !reflect.DeepEqual(model.Stages[name], want) {
							t.Fatalf("model lost stage %s", name)
						}
					}
					plan := model.Stages["plan"]
					if plan.Model == nil || *plan.Model != "gpt-6-astra" || plan.Effort == nil || *plan.Effort != "low" {
						t.Fatal("model lost inherited organization defaults")
					}
					if sourceModel == nil {
						sourceModel = &model
					} else if !reflect.DeepEqual(model, *sourceModel) {
						t.Fatal("projected model differs from source-backed model")
					}

					return got
				}
				service.config.TenantRepository, service.config.AccessRepository = original, original
				reads = 0
				read(fixture.project.ID)
				if reads == 0 {
					t.Fatal("cold project did not fall back to current source")
				}
				service.config.Hosted = &hostedplans.HostedConfig{OrganizationID: string(org)}
				for range 64 {
					if err := scheduler.Tick(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				service.config.Hosted = nil
				reads = 0
				read(fixture.project.ID)
				if reads != 0 {
					t.Errorf("ready project GET read %d objects; want 0", reads)
				}
			}
			service.config.TenantRepository, service.config.AccessRepository = original, original
			testProjectPagePublication(t, service, fixture)
		})
	}
}

func testProjectPagePublication(t *testing.T, service *Service, f nativeFixture) {
	t.Helper()
	repository := service.database.postgres
	org := f.project.OrganizationID

	var candidate projectstore.PageCandidate
	if err := repository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
		var err error
		candidate.Record, err = r.ProjectMetadata(t.Context(), f.project.ID)
		if err != nil {
			return err
		}
		candidate.Models, err = r.OrganizationModels(t.Context())
		candidate.SourceAt = service.config.Clock()
		return err
	}); err != nil {
		t.Fatal(err)
	}
	other := tracker.OrganizationID("org_first")
	if org == other {
		other = "org_first_second"
	}
	err := repository.WriteTenant(t.Context(), other, corestore.Background, func(w tenantstore.Writer) error {
		_, err := w.(projectstore.PageMaintainer).PublishProjectPage(t.Context(), candidate, projectstore.Page{})
		return err
	})
	if !errors.Is(err, corestore.ErrTenantMismatch) {
		t.Fatalf("cross tenant publish=%v", err)
	}

	if err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error { return w.UpdateProjectModel(t.Context(), candidate.Record.Settings) }); err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
		published, err := w.(projectstore.PageMaintainer).PublishProjectPage(t.Context(), candidate, projectstore.Page{})
		if published {
			t.Error("stale project source published")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := repository.ReadTenant(t.Context(), org, corestore.Background, func(r tenantstore.Reader) error {
		var err error
		candidate, err = r.(projectstore.PageMaintainer).NextProjectPage(t.Context(), "")
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if candidate.Policy == nil {
		t.Fatal("project page candidate lost the approved policy")
	}
	stale := candidate
	stale.Policy = &policystore.Revision{PolicyID: "policy_stale"}
	if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
		published, err := w.(projectstore.PageMaintainer).PublishProjectPage(t.Context(), stale, projectstore.Page{})
		if published {
			t.Error("project page published for a policy that is no longer approved")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	templates := config.ReporterContracts{"bug": {"Example section"}}
	for range 2 {
		if err := repository.WriteTenant(t.Context(), org, corestore.Background, func(w tenantstore.Writer) error {
			published, err := w.(projectstore.PageMaintainer).PublishProjectPage(t.Context(), candidate, projectstore.Page{Body: string(org), Model: config.ModelSelection{Stages: map[string]config.ModelSelectionStage{}}, ReporterTemplates: templates})
			if !published {
				t.Error("current or replayed project source rejected")
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := repository.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
		record, err := r.ProjectRecord(t.Context(), f.project.ID)
		if err != nil {
			return err
		}
		page, ready, err := r.(projectstore.PageReader).ProjectPage(t.Context(), record)
		if err != nil {
			return err
		}
		if !ready || page.Body != string(org) || page.Model.Stages == nil {
			t.Errorf("project page lost tenant or explicit empty overrides: %+v", page)
		}
		if !reflect.DeepEqual(page.ReporterTemplates, templates) {
			t.Errorf("project page reporter templates=%v, want %v", page.ReporterTemplates, templates)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
