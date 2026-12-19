package hubserver

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestStorageWarningThreshold(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name            string
		used, allowance int64
		want            string
	}{
		{"no allowance", 100, 0, ""},
		{"below ninety percent", 899, 1000, ""},
		{"at ninety percent", 900, 1000, "Storage is 90% full"},
		{"full", 1000, 1000, "Storage is 100% full"},
		{"over", 1100, 1000, "Storage is 110% full"},
	} {
		t.Run(test.name, func(t *testing.T) {
			warning := newStorageWarning(test.used, test.allowance)
			if test.want == "" {
				if warning != nil {
					t.Fatalf("warning=%+v, want none", warning)
				}
				return
			}
			if warning == nil || !strings.HasPrefix(warning.Message, test.want) || !strings.Contains(warning.Message, "stops accepting new issues, comments and uploads until you upgrade the plan or delete issues") || warning.UsedBytes != test.used || warning.AllowanceBytes != test.allowance {
				t.Fatalf("warning=%+v, want message starting %q", warning, test.want)
			}
		})
	}
}

func TestStorageWarningDecoratesToolResultsForTheRequestOrganization(t *testing.T) {
	t.Parallel()
	now := time.Now().UTC().Truncate(time.Microsecond)
	service := newPostgresNativeService(t, Config{Clock: func() time.Time { return now }})
	service.database.hostedRuntime.Store(&hostedplans.RuntimeConfig{Plans: hostedplans.CapacityPlans()})
	admin := usagePostgresAdmin(t, service)
	nearlyFull, roomy := tracker.OrganizationID("org_first"), tracker.OrganizationID("org_first_second")
	fixtures := map[tracker.OrganizationID]nativeFixture{}
	allowances := map[tracker.OrganizationID]int64{}
	for organization, percent := range map[tracker.OrganizationID]int64{nearlyFull: 95, roomy: 50} {
		fixtures[organization] = newNativeFixture(t, service, organization, "Example project")
		fixtures[organization].create(t, "Example issue")
		if err := service.config.TenantRepository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
			entitlement, err := hubapi.FeatureResult(service.database.plansService().EntitlementRecord(t.Context(), r, now))
			allowances[organization] = entitlement.Allowances["collaboration_bytes"]
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if allowances[organization] <= 0 {
			t.Fatalf("%s has no collaboration storage allowance", organization)
		}
		if _, err := admin.ExecContext(t.Context(), `INSERT INTO hosted_usage_counters(organization_id,name,value) VALUES($1,'collaboration_bytes',$2) ON CONFLICT(organization_id,name) DO UPDATE SET value=excluded.value`, organization, allowances[organization]/100*percent); err != nil {
			t.Fatal(err)
		}
	}
	read := func(organization tracker.OrganizationID) *storageWarning {
		t.Helper()
		f := fixtures[organization]
		args, err := json.Marshal(map[string]any{"project_id": f.project.ID})
		if err != nil {
			t.Fatal(err)
		}
		result, err := (hostedOperatorExecutor{service: service}).Execute(changeOperatorContext(t, service, f.token, string(organization)), operatortool.Call{Name: operatortool.WorkList, Arguments: args})
		if err != nil {
			t.Fatal(err)
		}
		var content struct {
			StorageWarning *storageWarning `json:"storage_warning"`
			Data           json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(result.Content, &content); err != nil {
			t.Fatal(err)
		}
		if len(content.Data) == 0 {
			t.Fatalf("%s tool result lost its data: %s", organization, result.Content)
		}
		return content.StorageWarning
	}
	warning := read(nearlyFull)
	if warning == nil || warning.AllowanceBytes != allowances[nearlyFull] || !strings.HasPrefix(warning.Message, "Storage is 9") {
		t.Fatalf("nearly full organization warning=%+v", warning)
	}
	if warning := read(roomy); warning != nil {
		t.Fatalf("organization with room received warning %+v", warning)
	}
}
