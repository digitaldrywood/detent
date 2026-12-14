package hubserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hostmetrics"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

// TestHostedFleetVisibility covers GET /fleet: every member reads it, and a
// lease is only described for a project the member can read.
func TestHostedFleetVisibility(t *testing.T) {
	t.Parallel()
	f := newBrowserHostedFixture(t, true)
	wantNames := map[string]hostedRunnerName{}
	var activeID, removedID string
	var active runnerauth.Redemption
	for _, name := range []string{"Active runner", "Retired runner"} {
		binding := runnerauth.NewBinding()
		request := runnerauth.EnrollmentRequest{Binding: binding, ProjectIDs: []tracker.ProjectID{tracker.ProjectID(f.privateProject)}, Operations: []string{runnerauth.Read, runnerauth.Heartbeat}, TTLSeconds: 60}
		var enrollment runnerauth.Enrollment
		browserHostedDecode(t, f.api(t, "owner", http.MethodPost, browserHostedOrganizationBase+"/runner-enrollments", request, http.StatusCreated), &enrollment)
		credential, err := apikey.GenerateToken()
		if err != nil {
			t.Fatal(err)
		}
		redemption := runnerauth.Redemption{Binding: binding, Credential: credential, Hostname: "customer-host", DisplayName: name, Capacity: 2, Version: "test"}
		requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, browserHostedOrganizationBase+"/runner-enrollments/redeem", enrollment.Token, redemption), http.StatusCreated)
		wantNames[binding.RunnerID] = hostedRunnerName{DisplayName: name, Hostname: redemption.Hostname}
		if name == "Retired runner" {
			removedID = binding.RunnerID
			f.api(t, "owner", http.MethodDelete, browserHostedOrganizationBase+"/runners/"+removedID, nil, http.StatusNoContent)
		} else {
			activeID = binding.RunnerID
			active = redemption
		}
	}
	var connection hostedFleetResponse
	browserHostedDecode(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/fleet", nil, http.StatusOK), &connection)
	if len(connection.Runners) != 1 || connection.Runners[0].HasHeartbeat || connection.Runners[0].LastHeartbeatAt.IsZero() {
		t.Fatalf("enrolled runner connection = %#v, want enrollment timestamp without heartbeat", connection.Runners)
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, browserHostedOrganizationBase+"/projects/"+f.privateProject+"/machines/"+string(active.MachineID)+"/heartbeat", active.Credential,
		map[string]any{"display_name": active.DisplayName, "capacity": active.Capacity, "version": active.Version}), http.StatusOK)
	browserHostedDecode(t, f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/fleet", nil, http.StatusOK), &connection)
	if len(connection.Runners) != 1 || !connection.Runners[0].HasHeartbeat {
		t.Fatalf("started runner connection = %#v, want heartbeat received", connection.Runners)
	}

	now := f.service.config.Clock().UTC()
	summary := hubtest.HostSummary(now)
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.service.accessOrganization(), corestore.Serving, func(w tenantstore.Writer) error {
		acknowledged, err := w.AppendRunnerHostMetricSegments(t.Context(), activeID, []hostmetrics.Summary{summary}, now)
		if err == nil && (len(acknowledged) != 1 || !acknowledged[0].Hour.Equal(summary.Hour) || !acknowledged[0].SegmentID.Equal(summary.SegmentID)) {
			t.Fatalf("host summary acknowledgment = %#v", acknowledged)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for _, account := range []string{"owner", "viewer"} {
		path := browserHostedOrganizationBase + "/fleet?include=host_metrics&runner_id=" + activeID
		if account == "viewer" {
			f.api(t, account, http.MethodGet, path, nil, http.StatusNotFound)
			continue
		}
		var history []runnerHostHour
		browserHostedDecode(t, f.api(t, account, http.MethodGet, path, nil, http.StatusOK), &history)
		if len(history) != 1 || history[0].MemoryAvailableAverageBytes == nil || *history[0].MemoryAvailableAverageBytes != 200 || history[0].CPUBusyAveragePercent == nil || *history[0].CPUBusyAveragePercent != 40 {
			t.Fatalf("host history: %+v", history)
		}
		for _, runner := range []string{removedID, "runner_other_organization"} {
			f.api(t, account, http.MethodGet, browserHostedOrganizationBase+"/fleet?include=host_metrics&runner_id="+runner, nil, http.StatusNotFound)
		}
		for _, query := range []string{
			"&from=invalid", "&from=" + url.QueryEscape(now.Format(time.RFC3339)) + "&to=" + url.QueryEscape(now.Add(721*time.Hour).Format(time.RFC3339)),
		} {
			f.api(t, account, http.MethodGet, path+query, nil, http.StatusUnprocessableEntity)
		}
	}
	for _, account := range []string{"owner", "viewer"} {
		t.Run(account, func(t *testing.T) {
			var fleet hostedFleetResponse
			browserHostedDecode(t, f.api(t, account, http.MethodGet, browserHostedOrganizationBase+"/fleet", nil, http.StatusOK), &fleet)
			if fleet.Runners == nil {
				t.Fatal("fleet omitted its runner list")
			}
			if fleet.Spend != nil {
				t.Fatalf("spend = %#v without a metering source", fleet.Spend)
			}
			if fleet.Usage.Allowances == nil {
				t.Fatal("fleet omitted its allowances")
			}
			if len(fleet.Runners) != 1 || fleet.Runners[0].ID != activeID || fleet.RunnerNames[removedID] != wantNames[removedID] {
				t.Fatalf("full fleet names = %#v, %#v", fleet.Runners, fleet.RunnerNames)
			}
			response := f.api(t, account, http.MethodGet, browserHostedOrganizationBase+"/fleet?include=names", nil, http.StatusOK)
			var payload map[string]json.RawMessage
			browserHostedDecode(t, response, &payload)
			if len(payload) != 1 || payload["runner_names"] == nil {
				t.Fatalf("names projection includes unrelated fleet fields: %#v", payload)
			}
			var names map[string]hostedRunnerName
			if err := json.Unmarshal(payload["runner_names"], &names); err != nil {
				t.Fatal(err)
			}
			if len(names) != len(wantNames) {
				t.Fatalf("names = %#v, want %#v", names, wantNames)
			}
			for id, want := range wantNames {
				if names[id] != want {
					t.Fatalf("name %s = %#v, want %#v", id, names[id], want)
				}
			}
		})
	}
	for _, path := range []string{"/fleet", "/fleet?include=names", "/fleet?include=host_metrics&runner_id=" + activeID} {
		f.api(t, "staff", http.MethodGet, browserHostedOrganizationBase+path, nil, http.StatusForbidden)
		f.api(t, "revoked", http.MethodGet, browserHostedOrganizationBase+path, nil, http.StatusUnauthorized)
		f.api(t, "owner", http.MethodGet, "/api/v2/organizations/org_other"+path, nil, http.StatusNotFound)
		browserHostedStatus(t, f.page(t, "", browserHostedOrganizationBase+path), http.StatusUnauthorized)
	}
	t.Run("host history requires all project reads", func(t *testing.T) {
		path := browserHostedOrganizationBase + "/fleet?include=host_metrics&runner_id=" + activeID
		for _, test := range []struct {
			name    string
			project string
			revoke  bool
			status  int
		}{
			{name: "all projects", project: f.privateProject, status: http.StatusOK},
			{name: "only runner project", project: f.project, revoke: true, status: http.StatusNotFound},
			{name: "no projects", project: f.privateProject, revoke: true, status: http.StatusNotFound},
		} {
			t.Run(test.name, func(t *testing.T) {
				f.api(t, "owner", http.MethodPut, browserHostedOrganizationBase+"/members/membership_user_browser_viewer/grants", map[string]any{
					"project_id": test.project, "revoke": test.revoke, "idempotency_key": "fleet-viewer-" + test.name,
				}, http.StatusOK)
				response := f.api(t, "viewer", http.MethodGet, path, nil, test.status)
				if test.status == http.StatusOK {
					var history []runnerHostHour
					browserHostedDecode(t, response, &history)
					if len(history) != 1 || history[0].CPUBusyAveragePercent == nil || *history[0].CPUBusyAveragePercent != 40 {
						t.Fatalf("fully authorized viewer history: %+v", history)
					}
				}
			})
		}
	})
	t.Run("names do not read retained collaboration quotas", func(t *testing.T) {
		admin := hostedPostgresAdmin(t, f.service)
		if _, err := admin.ExecContext(t.Context(), "REVOKE SELECT ON hosted_usage_counters FROM "+postgres.RuntimeRoleName); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), hubapi.DefaultCleanupBudget)
			defer cancel()
			if _, err := admin.ExecContext(ctx, "GRANT SELECT ON hosted_usage_counters TO "+postgres.RuntimeRoleName); err != nil {
				t.Error(err)
			}
		})
		var denied *pgconn.PgError
		if _, err := f.service.hostedPlanUsageTenant(t.Context()); !errors.As(err, &denied) || denied.Code != "42501" || !strings.Contains(denied.Message, "hosted_usage_counters") {
			t.Fatalf("full fleet quota read = %v, want unavailable collaboration accounting", err)
		}
		f.api(t, "owner", http.MethodGet, browserHostedOrganizationBase+"/fleet", nil, http.StatusInternalServerError)
		for _, account := range []string{"owner", "viewer"} {
			var names struct {
				RunnerNames map[string]hostedRunnerName `json:"runner_names"`
			}
			browserHostedDecode(t, f.api(t, account, http.MethodGet, browserHostedOrganizationBase+"/fleet?include=names", nil, http.StatusOK), &names)
			if len(names.RunnerNames) != len(wantNames) {
				t.Fatalf("names require quota accounting: %#v", names)
			}
		}
	})
}

func (f *browserHostedFixture) api(t *testing.T, account, method, path string, body any, status int) *httptest.ResponseRecorder {
	t.Helper()
	cookie := f.cookies[account]
	if cookie == nil {
		t.Fatal("account session cookie is missing")
	}
	var encoded []byte
	if body != nil {
		var err error
		if encoded, err = json.Marshal(body); err != nil {
			t.Fatal(err)
		}
	}
	response := f.serve(cookie, method, path, encoded)
	browserHostedStatus(t, response, status)
	return response
}

func (f *browserHostedFixture) serve(cookie *http.Cookie, method, path string, body []byte) *httptest.ResponseRecorder {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	request := httptest.NewRequest(method, f.server.URL+path, reader)
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Origin", f.server.URL)
	request.Header.Set("X-CSRF-Token", hostedCSRF(cookie.Value))
	request.AddCookie(cookie)
	response := httptest.NewRecorder()
	f.service.Handler().ServeHTTP(response, request)
	return response
}

func browserHostedDecode(t *testing.T, response *httptest.ResponseRecorder, target any) {
	t.Helper()
	if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
		t.Fatalf("decode %s: %v", response.Body.String(), err)
	}
}
