package requestmetrics

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRunnerRequestBudgetHTTP(t *testing.T) {
	repository := hubtest.Repository(t)
	now := time.Now().UTC().Truncate(time.Minute).Add(20 * time.Second)
	organization := hubtest.Organization(t, repository, hubtest.OrganizationOptions{ID: "org_startup", Now: now}).OrganizationID
	project := hubtest.Project(t, repository, organization, hubtest.ProjectOptions{})
	bindings := []runnerauth.Binding{}
	for range 2 {
		runner := hubtest.Runner(t, repository, organization, hubtest.RunnerOptions{Projects: []tracker.ProjectID{project.ID}, Capacity: 1, Now: now})
		bindings = append(bindings, runner.Identity.Binding)
	}
	collector, err := New(Deps{Repository: repository, Organization: organization})
	if err != nil {
		t.Fatal(err)
	}
	service := NewHTTP(HTTPDeps{Collector: collector, Repository: repository, Now: func() time.Time { return now }, Error: hubtest.HTTPError, Refuse: func(c echo.Context, status int, code, reason string, body any) error { return c.JSON(status, body) }})
	for _, binding := range bindings {
		credential := hubauth.Credential{Runner: runnerauth.Identity{Binding: binding}}
		request := func(method, path string) *httptest.ResponseRecorder {
			response := httptest.NewRecorder()
			c := echo.New().NewContext(httptest.NewRequest(method, path, nil), response)
			c.SetPath(path)
			release, err := service.AdmitRunnerRequest(c, credential)
			if err != nil {
				t.Fatal(err)
			}
			if release != nil {
				release()
			}
			return response
		}
		for range 420 {
			if response := request(http.MethodGet, "/items"); response.Code != http.StatusOK {
				t.Fatalf("within budget=%d", response.Code)
			}
		}
		response := request(http.MethodGet, "/items")
		if response.Code != http.StatusTooManyRequests || response.Header().Get("Retry-After") != "40" {
			t.Fatalf("budget=%d retry=%q", response.Code, response.Header().Get("Retry-After"))
		}
		if response := request(http.MethodGet, "/go-test-receipts"); response.Code != http.StatusOK {
			t.Fatal("receipt lookup exhausted ordinary budget")
		}
		if response := request(http.MethodPost, "/api/v2/runner/heartbeat"); response.Code != http.StatusOK {
			t.Fatal("heartbeat throttled")
		}
	}
}

func TestLargeBodyAdmissionBoundsCallerAndService(t *testing.T) {
	t.Parallel()
	var admission LargeBodyAdmission
	releases := make([]func(), 0, MaxInFlightLargeBodiesPerService)
	callers := MaxInFlightLargeBodiesPerService / MaxInFlightLargeBodiesPerCaller
	for i := range callers {
		caller := "runner:" + strconv.Itoa(i)
		for slot := range MaxInFlightLargeBodiesPerCaller {
			release, ok := admission.Acquire(caller)
			if !ok || release == nil {
				t.Fatalf("slot %d for %s was unexpectedly rejected", slot, caller)
			}
			releases = append(releases, release)
		}
		if dupRelease, ok := admission.Acquire(caller); ok || dupRelease != nil {
			t.Fatalf("caller %s exceeded per-caller limit %d", caller, MaxInFlightLargeBodiesPerCaller)
		}
	}
	for len(releases) < MaxInFlightLargeBodiesPerService {
		caller := "runner:extra-" + strconv.Itoa(len(releases))
		release, ok := admission.Acquire(caller)
		if !ok || release == nil {
			t.Fatalf("service slot %d for %s was unexpectedly rejected", len(releases), caller)
		}
		releases = append(releases, release)
	}
	if extra, ok := admission.Acquire("runner:overflow"); ok || extra != nil {
		t.Fatal("service-wide large-body bound did not reject overflow caller")
	}
	releases[0]()
	releases[0]()
	if release, ok := admission.Acquire("runner:overflow"); !ok || release == nil {
		t.Fatal("overflow caller was not admitted after a slot was released")
	} else {
		releases[0] = release
	}
	for _, release := range releases {
		release()
	}
	if admission.inFlight != 0 || len(admission.callers) != 0 {
		t.Fatalf("admission state leaked after releases: inFlight=%d callers=%v", admission.inFlight, admission.callers)
	}
}
