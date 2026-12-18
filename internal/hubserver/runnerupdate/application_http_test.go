package runnerupdate

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type updateHTTPFixture struct {
	h        *hubtest.HTTPHarness
	service  *Service
	database *sql.DB
	details  *hubtest.Details
	clock    *hubtest.Clock
	admin    hubtest.HTTPActor
	actor    hubtest.HTTPActor
	runner   hubtest.SeededRunner
	path     string
}

func newUpdateHTTPFixture(t *testing.T, clock *hubtest.Clock) updateHTTPFixture {
	t.Helper()
	f := updateHTTPFixture{database: hubtest.Database(t), details: hubtest.NewDetails(), clock: clock}
	repository := hubtest.RepositoryOn(t, f.database, hubtest.WithClock(clock.Now))
	f.h = hubtest.NewHTTP(t, hubtest.HTTPOptions{Repository: repository, Now: clock.Now}, func(group *echo.Group, deps hubtest.HTTPDeps) {
		f.service = New(Deps{Repository: repository, Now: clock.Now, Details: func() attachment.DetailStore { return f.details }, ApplyUsage: func(context.Context, billingstore.Writer, time.Time, string, bool, bool) error { return nil }})
		RegisterRoutes(group, HTTPDeps{Service: func() *Service { return f.service }, Auth: func() *hubauth.Authenticator { return deps.Auth }, Admin: deps.API(hubauth.Admin), Worker: deps.API(hubauth.Worker), Error: deps.Error, Invalid: func(c echo.Context, err error) error { return deps.Error(c, hubapi.Invalid(err.Error())) }})
	})
	project := hubtest.Project(t, repository, f.h.Organization, hubtest.ProjectOptions{})
	f.admin = f.h.AdminKey(t)
	f.actor, f.runner = f.h.RunnerCredential(t, hubtest.RunnerOptions{Projects: []tracker.ProjectID{project.ID}})
	f.path = "/api/v2/organizations/" + string(f.h.Organization) + "/runners/" + f.runner.Identity.RunnerID + "/update"
	return f
}

func (f updateHTTPFixture) observe(t *testing.T, report *runnerauth.UpdateObservation) {
	t.Helper()
	if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		identity, err := w.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
		if err != nil {
			return err
		}
		return f.service.StoreObservation(t.Context(), w, identity, report, 2, report.Running.Version, report.Running.OS, report.Running.Architecture, f.clock.Now(), false)
	}); err != nil {
		t.Fatal(err)
	}
}

func TestRunnerUpdateObservationOwner(t *testing.T) {
	for _, test := range []struct {
		name    string
		old     bool
		foreign bool
	}{
		{"old protocol removes update owner", true, false},
		{"foreign receipt preserves build observation", false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Microsecond)
			f := newUpdateHTTPFixture(t, hubtest.NewClock(now))
			build := runnerauth.BuildEvidence{Version: "1.2.3", Commit: strings.Repeat("a", 40), Source: "release", SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64", ObservedAt: now}
			report := &runnerauth.UpdateObservation{Discovery: "unknown", Protocol: 1, Service: "detent", Supported: true, Running: build, ObservedAt: now}
			report.Revision = report.BuildRevision()
			if test.old {
				f.observe(t, report)
			}
			if test.foreign {
				request := runnerauth.UpdateRequest{ID: "update_unknown", RequestedAt: now, Service: "detent", Version: "1.2.4", Release: true, Urgent: true}
				report.Receipt = &runnerauth.UpdateReceipt{Request: request, Status: "refused", FailureReason: "Update was not applied", ObservedAt: now}
			} else {
				report = nil
			}
			if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
				identity, err := w.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
				if err != nil {
					return err
				}
				protocol := 2
				if test.old {
					protocol = 1
				}
				return f.service.StoreObservation(t.Context(), w, identity, report, protocol, build.Version, build.OS, build.Architecture, now, false)
			}); err != nil {
				t.Fatal(err)
			}
			response := performHubAPIRequest(t, f.h, http.MethodGet, f.path, f.admin.Token, nil)
			requireNativeStatus(t, response, http.StatusOK)
			var view runnerauth.UpdateView
			decodeHubResponse(t, response, &view)
			if test.old && (view.Status != "unavailable" || view.Observation != nil) {
				t.Fatalf("older runner owner=%+v", view)
			}
			if test.foreign && (view.Observation == nil || view.Observation.Receipt != nil || view.Observation.Running != build) {
				t.Fatalf("foreign receipt replaced build observation: %+v", view)
			}
		})
	}
}

func TestRunnerUpdateFollowHubAdvancesAfterNanosecondRunningReceipt(t *testing.T) {
	for _, test := range []struct {
		name         string
		subMicroNsec int
	}{
		{"nanoseconds below half microsecond", 123},
		{"nanoseconds above half microsecond", 789},
	} {
		t.Run(test.name, func(t *testing.T) {
			started := time.Date(2026, 12, 8, 23, 16, 27, 123456000, time.UTC).Add(time.Duration(test.subMicroNsec))
			clock := hubtest.NewClock(started)
			f := newUpdateHTTPFixture(t, clock)
			f.service.deps.Version = "v0.203.0"

			commit := strings.Repeat("a", 40)
			sha := strings.Repeat("b", 64)
			running := runnerauth.BuildEvidence{Version: "0.203.0", Commit: commit, Source: "release", SHA256: sha, OS: "linux", Architecture: "amd64", VerifiedRelease: true, ObservedAt: started}
			applied := running
			request203 := runnerauth.UpdateRequest{ID: "update_203", RequestedAt: canonicalTime(started), Service: "detent", Version: "0.203.0", Release: true, FromRelease: true, FollowHub: true, ExpectedBuildRevision: strings.Repeat("c", 64)}
			if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
				identity, err := w.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
				if err != nil {
					return err
				}
				if err := w.CreateRunnerUpdateRequest(t.Context(), runnerstore.UpdateRequestRecord{OrganizationID: f.h.Organization, RunnerID: identity.RunnerID, Request: request203}); err != nil {
					return err
				}
				return w.SetRunnerUpdateDesired(t.Context(), identity.RunnerID, identity.Revision, request203.ID)
			}); err != nil {
				t.Fatal(err)
			}

			receipt := runnerauth.UpdateReceipt{Request: request203, Status: "running", Applied: &applied, Running: &running, ObservedAt: started}
			putResp := performHubAPIRequest(t, f.h, http.MethodPut, f.path+"/receipt", f.actor.Token, ReceiptWrite{Receipt: receipt, Running: running})
			requireNativeStatus(t, putResp, http.StatusNoContent)

			f.service.deps.Version = "v0.204.0"
			later := started.Add(5 * time.Minute)
			clock.Set(later)
			heartbeatBuild := running
			heartbeatBuild.ObservedAt = later
			heartbeat := &runnerauth.UpdateObservation{
				Discovery: "up_to_date", Protocol: 1, Service: "detent", Supported: true,
				Running: heartbeatBuild, Receipt: &receipt, ObservedAt: later,
			}
			heartbeat.Revision = heartbeat.BuildRevision()
			if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
				identity, err := w.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
				if err != nil {
					return err
				}
				return f.service.StoreObservation(t.Context(), w, identity, heartbeat, 2, heartbeat.Running.Version, heartbeat.Running.OS, heartbeat.Running.Architecture, later, true)
			}); err != nil {
				t.Fatal(err)
			}

			getResp := performHubAPIRequest(t, f.h, http.MethodGet, f.path, f.admin.Token, nil)
			requireNativeStatus(t, getResp, http.StatusOK)
			var view runnerauth.UpdateView
			decodeHubResponse(t, getResp, &view)
			if view.Observation == nil || view.Observation.Discovery != "up_to_date" {
				t.Fatalf("observation discovery stayed stale: %+v", view.Observation)
			}
			if !view.Observation.ObservedAt.Equal(canonicalTime(later)) {
				t.Fatalf("observation observed_at=%s want=%s", view.Observation.ObservedAt, canonicalTime(later))
			}
			if view.Desired == nil || !view.Desired.FollowHub || view.Desired.Version != "0.204.0" {
				t.Fatalf("follow_hub did not advance to 0.204.0: desired=%+v", view.Desired)
			}
		})
	}
}

func decodeHubResponse(t *testing.T, response *httptest.ResponseRecorder, target any) {
	t.Helper()
	if err := json.Unmarshal(response.Body.Bytes(), target); err != nil {
		t.Fatal(err)
	}
}

func requireNativeError(t *testing.T, response *httptest.ResponseRecorder, status int, code string) hubapi.Error {
	t.Helper()
	requireNativeStatus(t, response, status)
	var failure hubapi.Error
	decodeHubResponse(t, response, &failure)
	if failure.Code != code {
		t.Fatalf("error code = %q, want %q: %s", failure.Code, code, response.Body.String())
	}
	return failure
}

func (f updateHTTPFixture) requireCommandObject(t *testing.T, operation, key string, want []byte) {
	t.Helper()
	var receipt eventstore.Receipt
	if err := f.h.Repository.ReadTenant(t.Context(), f.h.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		receipt, err = r.Receipt(t.Context(), f.admin.Credential.ID, operation, key)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if receipt.PayloadObjectKey == "" {
		t.Fatalf("%s has no immutable response object", operation)
	}
	raw, err := eventstore.NewContent(f.details).Receipt(t.Context(), receipt)
	if err != nil || !bytes.Equal(bytes.TrimSpace(raw), bytes.TrimSpace(want)) {
		t.Fatalf("%s object lost response: %v", operation, err)
	}
}

func TestRunnerUpdateApplication(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	f := newUpdateHTTPFixture(t, hubtest.NewClock(now))
	build := runnerauth.BuildEvidence{Version: "1.2.3", Commit: strings.Repeat("a", 40), Source: "private_patched_source", SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64", ObservedAt: now}
	report := &runnerauth.UpdateObservation{Discovery: "available", Protocol: 1, Service: "detent", Supported: true, AvailableVersion: "1.2.4", AvailableObservedAt: now, Running: build, ObservedAt: now}
	report.Revision = report.BuildRevision()
	f.observe(t, report)
	read := func() runnerauth.UpdateView {
		var view runnerauth.UpdateView
		response := performHubAPIRequest(t, f.h, http.MethodGet, f.path, f.admin.Token, nil)
		requireNativeStatus(t, response, http.StatusOK)
		decodeHubResponse(t, response, &view)
		return view
	}
	view := read()
	if view.Status != "ready" || view.Observation.Running.Source != "private_patched_source" || view.Observation.Running.VerifiedRelease {
		t.Fatalf("initial view=%+v", view)
	}
	for _, test := range []struct {
		name                    string
		staleRunner, staleBuild bool
		prefixed                bool
	}{
		{name: "current same-version repair"},
		{name: "prefixed same-version repair", prefixed: true},
		{name: "prefixed stale runner revision", prefixed: true, staleRunner: true},
		{name: "prefixed stale build revision", prefixed: true, staleBuild: true},
		{name: "stale runner revision", staleRunner: true},
		{name: "stale build revision", staleBuild: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			var repairRunner runnerauth.Runner
			err := f.h.Repository.ReadTenant(t.Context(), f.h.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
				var err error
				repairRunner, err = f.service.runner(t.Context(), reader, f.runner.Identity.RunnerID, now)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			repair := *repairRunner.Update
			repair.Running.Source = "release"
			if test.prefixed {
				repair.Running.Version = "v" + repair.Running.Version
			}
			repair.AvailableVersion = ""
			repair.Discovery = "up_to_date"
			repair.Revision = repair.BuildRevision()
			repairRunner.Update = &repair
			request := Change{ExpectedRevision: repairRunner.Revision, ExpectedBuildRevision: repair.Revision, Service: "detent", Version: strings.TrimPrefix(repair.Running.Version, "v"), Release: true}
			if test.staleRunner {
				request.ExpectedRevision++
			}
			if test.staleBuild {
				request.ExpectedBuildRevision = strings.Repeat("e", 64)
			}
			err = Ready(repairRunner, request, f.clock.Now())
			if (err != nil) != (test.staleRunner || test.staleBuild) {
				t.Fatalf("same-version repair selection: %v", err)
			}
		})
	}
	request := Change{ExpectedRevision: view.Revision, ExpectedBuildRevision: report.Revision, Service: "detent", Version: "1.2.4", Release: true, Confirm: true, IdempotencyKey: "selected-release"}
	staleBuild := request
	staleBuild.ExpectedBuildRevision = strings.Repeat("e", 64)
	failure := requireNativeError(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, staleBuild), http.StatusConflict, "revision_conflict")
	if failure.CurrentRevision != tracker.Revision(view.Revision) || !strings.Contains(failure.Message, "build revision") {
		t.Fatalf("stale build refusal=%+v", failure)
	}
	unavailable := *report
	unavailable.Supported = false
	unavailable.Revision = unavailable.BuildRevision()
	f.observe(t, &unavailable)
	if got := read(); got.Status != "unavailable" || got.Observation == nil || got.Observation.Protocol != 1 {
		t.Fatalf("missing installed owner=%+v", got)
	}
	requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, request), http.StatusServiceUnavailable)
	f.observe(t, report)
	noConfirm := request
	noConfirm.Confirm = false
	requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, noConfirm), http.StatusPreconditionRequired)
	response := performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, request)
	requireNativeStatus(t, response, http.StatusAccepted)
	f.requireCommandObject(t, "runner_update "+f.runner.Identity.RunnerID, request.IdempotencyKey, response.Body.Bytes())
	replay := performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, request)
	requireNativeStatus(t, replay, http.StatusAccepted)
	if !bytes.Equal(response.Body.Bytes(), replay.Body.Bytes()) {
		t.Fatal("changed idempotent receipt")
	}
	view = read()
	if view.Status != "requested" || view.Desired == nil || view.Observation.Receipt != nil {
		t.Fatalf("queued receipt=%+v", view)
	}
	for _, test := range []struct {
		name       string
		change     func(*Change)
		credential string
		path       string
		want       int
	}{
		{"changed retry", func(c *Change) { c.Version = "1.2.5" }, f.admin.Token, f.path + "/apply", http.StatusConflict},
		{"stale request", func(c *Change) { c.IdempotencyKey = "stale" }, f.admin.Token, f.path + "/apply", http.StatusConflict},
		{"worker denied", func(c *Change) {}, f.actor.Token, f.path + "/apply", http.StatusForbidden},
		{"cross organization", func(c *Change) {}, f.admin.Token, "/api/v2/organizations/org_other/runners/" + f.runner.Identity.RunnerID + "/update/apply", http.StatusUnauthorized},
		{"shared hub service denied", func(c *Change) { c.Service = "hub" }, f.admin.Token, f.path + "/apply", http.StatusUnprocessableEntity},
	} {
		t.Run(test.name, func(t *testing.T) {
			copy := request
			test.change(&copy)
			response := performHubAPIRequest(t, f.h, http.MethodPost, test.path, test.credential, copy)
			if test.want == http.StatusConflict {
				code := "revision_conflict"
				if test.name == "changed retry" {
					code = "idempotency_conflict"
				}
				requireNativeError(t, response, test.want, code)
			} else {
				requireNativeStatus(t, response, test.want)
			}
		})
	}
}

func TestStoreObservationStaleCarriedReceipt(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	oldBuild := runnerauth.BuildEvidence{Version: "1.2.3", Commit: strings.Repeat("a", 40), Source: "release", SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64", ObservedAt: now}
	newBuild := runnerauth.BuildEvidence{Version: "1.2.4", Commit: strings.Repeat("c", 40), Source: "release", SHA256: strings.Repeat("d", 64), OS: "linux", Architecture: "amd64", ObservedAt: now.Add(time.Minute)}
	for _, test := range []struct {
		name           string
		nextBuild      runnerauth.BuildEvidence
		foreignReceipt bool
		wantReceipt    bool
	}{
		{"same build preserves running receipt", oldBuild, false, true},
		{"different build drops stale running receipt", newBuild, false, false},
		{"different build with unknown receipt drops stale running receipt", newBuild, true, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newUpdateHTTPFixture(t, hubtest.NewClock(now))
			applied := oldBuild
			prevReq := runnerauth.UpdateRequest{ID: "upd_prev", RequestedAt: now, Service: "detent", ExpectedBuildRevision: strings.Repeat("e", 64), Version: "1.2.3", Release: true, FromRelease: true}
			initial := &runnerauth.UpdateObservation{
				Discovery: "up_to_date", Protocol: 1, Service: "detent", Supported: true, Running: oldBuild, ObservedAt: now, ReceivedAt: now,
				Receipt: &runnerauth.UpdateReceipt{
					Request:    prevReq,
					Status:     "running",
					Applied:    &applied,
					ObservedAt: now,
				},
			}
			initial.Revision = initial.BuildRevision()
			if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.CreateRunnerUpdateRequest(t.Context(), runnerstore.UpdateRequestRecord{OrganizationID: f.h.Organization, RunnerID: f.runner.Identity.RunnerID, Request: prevReq}); err != nil {
					return err
				}
				return w.ReplaceRunnerUpdateObservation(t.Context(), f.runner.Identity.RunnerID, initial)
			}); err != nil {
				t.Fatal(err)
			}
			later := now.Add(time.Minute)
			f.clock.Set(later)
			next := &runnerauth.UpdateObservation{Discovery: "unknown", Protocol: 1, Service: "detent", Supported: true, Running: test.nextBuild, ObservedAt: later}
			next.Revision = next.BuildRevision()
			if test.foreignReceipt {
				next.Receipt = &runnerauth.UpdateReceipt{
					Request:    runnerauth.UpdateRequest{ID: "upd_unknown", RequestedAt: later, Service: "detent", ExpectedBuildRevision: next.Revision, Version: "1.2.5", Release: true, FromRelease: true},
					Status:     "refused",
					ObservedAt: later,
				}
			}
			f.observe(t, next)
			var state runnerstore.UpdateState
			if err := f.h.Repository.ReadTenant(t.Context(), f.h.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				state, err = r.RunnerUpdateState(t.Context(), f.runner.Identity.RunnerID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if state.Observation == nil || state.Observation.Running.Version != test.nextBuild.Version {
				t.Fatalf("stored observation = %+v, want version %q", state.Observation, test.nextBuild.Version)
			}
			if got := state.Observation.Receipt != nil; got != test.wantReceipt {
				t.Fatalf("stored receipt present = %v, want %v (receipt=%+v)", got, test.wantReceipt, state.Observation.Receipt)
			}
		})
	}
}

func TestRunnerUpdateStaleExpectedRevisionReconciliation(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	readView := func(t *testing.T, f updateHTTPFixture) runnerauth.UpdateView {
		t.Helper()
		response := performHubAPIRequest(t, f.h, http.MethodGet, f.path, f.admin.Token, nil)
		requireNativeStatus(t, response, http.StatusOK)
		var view runnerauth.UpdateView
		decodeHubResponse(t, response, &view)
		return view
	}
	observePublished := func(t *testing.T, f updateHTTPFixture, report *runnerauth.UpdateObservation) {
		t.Helper()
		if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			identity, err := w.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
			if err != nil {
				return err
			}
			return f.service.StoreObservation(t.Context(), w, identity, report, 2, report.Running.Version, report.Running.OS, report.Running.Architecture, f.clock.Now(), true)
		}); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("pending ordinary updates reconcile once and preserve stale-write fence", func(t *testing.T) {
		for _, test := range []struct {
			name       string
			manual     bool
			hubVersion string
		}{
			{name: "follow_hub ordinary upgrade", manual: false, hubVersion: "v0.173.1"},
			{name: "selected ordinary upgrade matching hub target", manual: true, hubVersion: "v0.173.1"},
			{name: "selected ordinary upgrade differing from hub target", manual: true, hubVersion: "v0.173.0"},
		} {
			t.Run(test.name, func(t *testing.T) {
				clock := hubtest.NewClock(now)
				f := newUpdateHTTPFixture(t, clock)
				f.service.deps.Version = test.hubVersion
				build := runnerauth.BuildEvidence{
					Version: "0.173.0", Commit: strings.Repeat("a", 40), Source: "release",
					SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
					VerifiedRelease: true, ObservedAt: now,
				}
				initial := &runnerauth.UpdateObservation{
					Discovery: "up_to_date", Protocol: 1, Service: "detent", Supported: true,
					Running: build, ObservedAt: now,
				}
				if test.manual {
					initial.Discovery = "available"
					initial.AvailableVersion = "0.173.1"
					initial.AvailableObservedAt = now
				}
				initial.Revision = initial.BuildRevision()

				var manualApplyBody []byte
				var manualApplyRequest Change
				if test.manual {
					f.observe(t, initial)
					before := readView(t, f)
					manualApplyRequest = Change{
						ExpectedRevision:      before.Revision,
						ExpectedBuildRevision: initial.Revision,
						Service:               "detent",
						Version:               "0.173.1",
						Release:               true,
						Confirm:               true,
						IdempotencyKey:        "manual-ordinary-reconcile",
					}
					resp := performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, manualApplyRequest)
					requireNativeStatus(t, resp, http.StatusAccepted)
					manualApplyBody = resp.Body.Bytes()
				} else {
					observePublished(t, f, initial)
				}

				firstView := readView(t, f)
				if firstView.Status != "requested" || firstView.Desired == nil || firstView.Desired.ExpectedBuildRevision != initial.Revision {
					t.Fatalf("initial pending view = %+v", firstView)
				}
				staleDesired := *firstView.Desired

				later := now.Add(10 * time.Second)
				clock.Set(later)
				newerBuild := build
				newerBuild.ObservedAt = later
				newer := &runnerauth.UpdateObservation{
					Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
					AvailableVersion: "0.173.1", AvailableObservedAt: later,
					Pending: test.manual, Running: newerBuild, ObservedAt: later,
				}
				newer.Revision = newer.BuildRevision()
				if newer.Revision == initial.Revision {
					t.Fatal("newer observation must change build revision")
				}

				observePublished(t, f, newer)
				reconciledView := readView(t, f)
				if reconciledView.Status != "requested" || reconciledView.Desired == nil {
					t.Fatalf("reconciled view = %+v", reconciledView)
				}
				if reconciledView.Desired.ID == staleDesired.ID || reconciledView.Desired.ExpectedBuildRevision != newer.Revision || reconciledView.Desired.Version != "0.173.1" || reconciledView.Desired.FollowHub != !test.manual {
					t.Fatalf("desired not reconciled to newer build revision: got=%+v stale=%+v wantRev=%s", reconciledView.Desired, staleDesired, newer.Revision)
				}
				if reconciledView.Revision != firstView.Revision+1 {
					t.Fatalf("revision after first reconciliation = %d, want %d", reconciledView.Revision, firstView.Revision+1)
				}

				secondTime := later.Add(10 * time.Second)
				clock.Set(secondTime)
				repeatBuild := newerBuild
				repeatBuild.ObservedAt = secondTime
				repeat := *newer
				repeat.Running = repeatBuild
				repeat.ObservedAt = secondTime
				observePublished(t, f, &repeat)
				secondView := readView(t, f)
				if secondView.Desired == nil || !secondView.Desired.Matches(*reconciledView.Desired) || secondView.Revision != reconciledView.Revision {
					t.Fatalf("second delivery did not preserve reconciled offer: first=%+v second=%+v", reconciledView, secondView)
				}

				staleWrite := Change{
					ExpectedRevision:      firstView.Revision,
					ExpectedBuildRevision: initial.Revision,
					Service:               "detent",
					Version:               "0.173.1",
					Release:               true,
					Confirm:               true,
					IdempotencyKey:        "stale-write-fence",
				}
				failure := requireNativeError(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, staleWrite), http.StatusConflict, "revision_conflict")
				if failure.CurrentRevision != tracker.Revision(reconciledView.Revision) {
					t.Fatalf("stale write conflict revision = %d, want %d", failure.CurrentRevision, reconciledView.Revision)
				}

				if test.manual {
					replay := performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, manualApplyRequest)
					requireNativeStatus(t, replay, http.StatusAccepted)
					if !bytes.Equal(replay.Body.Bytes(), manualApplyBody) {
						t.Fatal("reconciliation broke idempotent update receipt replay")
					}
				}

				settledReceipt := runnerauth.UpdateReceipt{
					Request:       *reconciledView.Desired,
					Status:        "refused",
					FailureReason: "Operator test refusal to exercise revision fences",
					ObservedAt:    secondTime,
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPut, f.path+"/receipt", f.actor.Token, ReceiptWrite{
					Receipt: settledReceipt,
					Running: repeatBuild,
				}), http.StatusNoContent)

				staleRevWrite := Change{
					ExpectedRevision:      firstView.Revision,
					ExpectedBuildRevision: newer.Revision,
					Service:               "detent",
					Version:               "0.173.1",
					Release:               true,
					Confirm:               true,
					IdempotencyKey:        "stale-runner-revision-fence",
				}
				staleRevErr := requireNativeError(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, staleRevWrite), http.StatusConflict, "revision_conflict")
				if staleRevErr.CurrentRevision != tracker.Revision(reconciledView.Revision) || !strings.Contains(staleRevErr.Message, "runner revision has changed") {
					t.Fatalf("stale runner revision error = %+v, want runner revision conflict at %d", staleRevErr, reconciledView.Revision)
				}

				staleBuildWrite := Change{
					ExpectedRevision:      reconciledView.Revision,
					ExpectedBuildRevision: initial.Revision,
					Service:               "detent",
					Version:               "0.173.1",
					Release:               true,
					Confirm:               true,
					IdempotencyKey:        "stale-build-revision-fence",
				}
				staleBuildErr := requireNativeError(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, staleBuildWrite), http.StatusConflict, "revision_conflict")
				if staleBuildErr.CurrentRevision != tracker.Revision(reconciledView.Revision) || !strings.Contains(staleBuildErr.Message, "observed build revision has changed") {
					t.Fatalf("stale build revision error = %+v, want build revision conflict at %d", staleBuildErr, reconciledView.Revision)
				}

				freshWrite := Change{
					ExpectedRevision:      reconciledView.Revision,
					ExpectedBuildRevision: newer.Revision,
					Service:               "detent",
					Version:               "0.173.1",
					Release:               true,
					Confirm:               true,
					IdempotencyKey:        "fresh-revision-write",
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, freshWrite), http.StatusAccepted)
			})
		}
	})

	t.Run("active installation retains its owner across newer observations", func(t *testing.T) {
		for _, status := range []string{"draining", "applying", "applied", "restart_requested"} {
			t.Run(status, func(t *testing.T) {
				clock := hubtest.NewClock(now)
				f := newUpdateHTTPFixture(t, clock)
				f.service.deps.Version = "v0.173.1"
				build := runnerauth.BuildEvidence{
					Version: "0.173.0", Commit: strings.Repeat("a", 40), Source: "release",
					SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
					VerifiedRelease: true, ObservedAt: now,
				}
				initial := &runnerauth.UpdateObservation{
					Discovery: "up_to_date", Protocol: 1, Service: "detent", Supported: true,
					Running: build, ObservedAt: now,
				}
				initial.Revision = initial.BuildRevision()
				observePublished(t, f, initial)

				firstView := readView(t, f)
				if firstView.Desired == nil {
					t.Fatalf("missing initial desired offer: %+v", firstView)
				}
				owner := *firstView.Desired

				receipt := runnerauth.UpdateReceipt{Request: owner, Status: status, ObservedAt: now}
				if status == "applied" || status == "restart_requested" {
					applied := build
					applied.Version = "0.173.1"
					applied.Commit = strings.Repeat("c", 40)
					applied.SHA256 = strings.Repeat("d", 64)
					receipt.Applied = &applied
				}
				putResp := performHubAPIRequest(t, f.h, http.MethodPut, f.path+"/receipt", f.actor.Token, ReceiptWrite{Receipt: receipt, Running: build})
				requireNativeStatus(t, putResp, http.StatusNoContent)

				for attempt := range 2 {
					at := now.Add(time.Duration(attempt+1) * 10 * time.Second)
					clock.Set(at)
					nextBuild := build
					nextBuild.ObservedAt = at
					newer := &runnerauth.UpdateObservation{
						Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
						AvailableVersion: "0.173.1", AvailableObservedAt: at,
						Running: nextBuild, ObservedAt: at,
					}
					if attempt == 1 {
						newer.Receipt = &receipt
					}
					newer.Revision = newer.BuildRevision()
					observePublished(t, f, newer)

					view := readView(t, f)
					if view.Desired == nil || !view.Desired.Matches(owner) {
						t.Fatalf("attempt %d: active %s installation lost its owner: got=%+v want=%+v", attempt, status, view.Desired, owner)
					}
					if view.Status != status || view.Revision != firstView.Revision || view.Observation == nil || view.Observation.Revision != newer.Revision {
						t.Fatalf("attempt %d: unexpected active view = %+v", attempt, view)
					}
				}

				staleWrite := Change{
					ExpectedRevision:      firstView.Revision,
					ExpectedBuildRevision: initial.Revision,
					Service:               "detent",
					Version:               "0.173.1",
					Release:               true,
					Confirm:               true,
					IdempotencyKey:        "active-install-stale-write",
				}
				requireNativeError(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, staleWrite), http.StatusConflict, "revision_conflict")
			})
		}

		for _, test := range []struct {
			name       string
			manual     bool
			nextTarget string
		}{
			{name: "authorized lifecycle drain automatic offer", manual: false, nextTarget: "v0.173.1"},
			{name: "authorized lifecycle drain automatic offer after hub target advances", manual: false, nextTarget: "v0.173.2"},
			{name: "authorized lifecycle drain operator apply", manual: true, nextTarget: "v0.173.1"},
			{name: "authorized lifecycle drain operator apply after hub target advances", manual: true, nextTarget: "v0.173.2"},
		} {
			t.Run(test.name, func(t *testing.T) {
				clock := hubtest.NewClock(now)
				f := newUpdateHTTPFixture(t, clock)
				f.service.deps.Version = "v0.173.1"
				lifecyclePath := strings.TrimSuffix(f.path, "/update") + "/lifecycle"
				build := runnerauth.BuildEvidence{
					Version: "0.173.0", Commit: strings.Repeat("a", 40), Source: "release",
					SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
					VerifiedRelease: true, ObservedAt: now,
				}
				lifecycle := runnerauth.LifecycleReport{
					ProcessID: "proc-drain", Sequence: 1, State: runnerauth.LifecycleStarting,
					Version: build.Version, BuildRevision: build.Commit,
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{LifecycleReport: lifecycle}), http.StatusNoContent)
				lifecycle.Sequence, lifecycle.State = 2, runnerauth.LifecycleReady
				requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{LifecycleReport: lifecycle}), http.StatusNoContent)

				initial := &runnerauth.UpdateObservation{
					Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
					AvailableVersion: "0.173.1", AvailableObservedAt: now,
					Pending: true, Running: build, ObservedAt: now,
				}
				initial.Revision = initial.BuildRevision()
				if test.manual {
					f.observe(t, initial)
					before := readView(t, f)
					applyReq := Change{
						ExpectedRevision:      before.Revision,
						ExpectedBuildRevision: initial.Revision,
						Service:               "detent",
						Version:               "0.173.1",
						Release:               true,
						Confirm:               true,
						IdempotencyKey:        "lifecycle-drain-manual",
					}
					requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, applyReq), http.StatusAccepted)
				} else {
					observePublished(t, f, initial)
				}

				firstView := readView(t, f)
				if firstView.Desired == nil || firstView.Desired.Version != "0.173.1" || firstView.Desired.ExpectedBuildRevision != initial.Revision {
					t.Fatalf("missing initial desired offer: %+v", firstView)
				}
				owner := *firstView.Desired

				lifecycle.Sequence, lifecycle.State, lifecycle.TargetVersion = 3, runnerauth.LifecycleDraining, "0.173.1"
				requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{
					LifecycleReport: lifecycle,
					UpdateRequestID: owner.ID,
				}), http.StatusNoContent)

				f.service.deps.Version = test.nextTarget

				for attempt := range 2 {
					at := now.Add(time.Duration(attempt+1) * 10 * time.Second)
					clock.Set(at)
					nextBuild := build
					nextBuild.ObservedAt = at
					newer := &runnerauth.UpdateObservation{
						Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
						AvailableVersion: strings.TrimPrefix(test.nextTarget, "v"), AvailableObservedAt: at,
						Pending: false, Running: nextBuild, ObservedAt: at,
					}
					newer.Revision = newer.BuildRevision()
					if newer.Revision == initial.Revision {
						t.Fatal("changed observation during drain must change build revision")
					}
					observePublished(t, f, newer)

					view := readView(t, f)
					if view.Desired == nil || !view.Desired.Matches(owner) {
						t.Fatalf("attempt %d: authorized lifecycle drain lost its owner: got=%+v want=%+v", attempt, view.Desired, owner)
					}
					if view.Revision != firstView.Revision || view.Observation == nil || view.Observation.Revision != newer.Revision {
						t.Fatalf("attempt %d: unexpected draining view = %+v", attempt, view)
					}
				}

				staleWrite := Change{
					ExpectedRevision:      firstView.Revision,
					ExpectedBuildRevision: initial.Revision,
					Service:               "detent",
					Version:               "0.173.1",
					Release:               true,
					Confirm:               true,
					IdempotencyKey:        "lifecycle-drain-stale-write",
				}
				failure := requireNativeError(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, staleWrite), http.StatusConflict, "revision_conflict")
				if failure.CurrentRevision != tracker.Revision(firstView.Revision) {
					t.Fatalf("stale write conflict revision = %d, want %d", failure.CurrentRevision, firstView.Revision)
				}

				lifecycle.Sequence, lifecycle.State = 4, runnerauth.LifecycleUpdating
				requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{
					LifecycleReport: lifecycle,
					UpdateRequestID: owner.ID,
				}), http.StatusNoContent)
			})
		}

		for _, test := range []struct {
			name   string
			manual bool
		}{
			{name: "targetless routing drain automatic offer", manual: false},
			{name: "targetless routing drain operator apply", manual: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				clock := hubtest.NewClock(now)
				f := newUpdateHTTPFixture(t, clock)
				f.service.deps.Version = "0.173.1"
				lifecyclePath := strings.TrimSuffix(f.path, "/update") + "/lifecycle"
				build := runnerauth.BuildEvidence{
					Version: "0.173.0", Commit: strings.Repeat("a", 40), Source: "release",
					SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
					VerifiedRelease: true, ObservedAt: now,
				}
				lifecycle := runnerauth.LifecycleReport{
					ProcessID: "proc-routing-drain", Sequence: 1, State: runnerauth.LifecycleStarting,
					Version: build.Version, BuildRevision: build.Commit,
				}
				requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{LifecycleReport: lifecycle}), http.StatusNoContent)
				lifecycle.Sequence, lifecycle.State = 2, runnerauth.LifecycleReady
				requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{LifecycleReport: lifecycle}), http.StatusNoContent)

				initial := &runnerauth.UpdateObservation{
					Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
					AvailableVersion: "0.173.1", AvailableObservedAt: now,
					Pending: true, Running: build, ObservedAt: now,
				}
				initial.Revision = initial.BuildRevision()
				if test.manual {
					f.observe(t, initial)
					before := readView(t, f)
					applyReq := Change{
						ExpectedRevision:      before.Revision,
						ExpectedBuildRevision: initial.Revision,
						Service:               "detent",
						Version:               "0.173.1",
						Release:               true,
						Confirm:               true,
						IdempotencyKey:        "routing-drain-manual",
					}
					requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, applyReq), http.StatusAccepted)
				} else {
					observePublished(t, f, initial)
				}

				firstView := readView(t, f)
				if firstView.Desired == nil || firstView.Desired.Version != "0.173.1" || firstView.Desired.ExpectedBuildRevision != initial.Revision {
					t.Fatalf("missing initial desired offer: %+v", firstView)
				}
				staleOwner := *firstView.Desired

				lifecycle.Sequence, lifecycle.State, lifecycle.TargetVersion = 3, runnerauth.LifecycleDraining, ""
				requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{
					LifecycleReport: lifecycle,
				}), http.StatusNoContent)

				drainingView := readView(t, f)
				if drainingView.Lifecycle == nil || drainingView.Lifecycle.State != runnerauth.LifecycleDraining || drainingView.Lifecycle.TargetVersion != "0.173.1" {
					t.Fatalf("targetless routing drain did not record effective target: %+v", drainingView.Lifecycle)
				}

				firstLater := now.Add(10 * time.Second)
				clock.Set(firstLater)
				nextBuild := build
				nextBuild.ObservedAt = firstLater
				newer := &runnerauth.UpdateObservation{
					Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
					AvailableVersion: "0.173.1", AvailableObservedAt: firstLater,
					Pending: false, Running: nextBuild, ObservedAt: firstLater,
				}
				newer.Revision = newer.BuildRevision()
				if newer.Revision == initial.Revision {
					t.Fatal("changed observation during routing drain must change build revision")
				}
				observePublished(t, f, newer)

				reconciledView := readView(t, f)
				if reconciledView.Desired == nil || reconciledView.Desired.ID == staleOwner.ID || reconciledView.Desired.ExpectedBuildRevision != newer.Revision || reconciledView.Desired.Version != "0.173.1" {
					t.Fatalf("first observation during targetless routing drain did not replace stale request: got=%+v stale=%+v", reconciledView.Desired, staleOwner)
				}
				if reconciledView.Revision != firstView.Revision+1 {
					t.Fatalf("revision after routing drain reconciliation = %d, want %d", reconciledView.Revision, firstView.Revision+1)
				}

				secondLater := firstLater.Add(10 * time.Second)
				clock.Set(secondLater)
				repeatBuild := nextBuild
				repeatBuild.ObservedAt = secondLater
				repeat := *newer
				repeat.Running = repeatBuild
				repeat.ObservedAt = secondLater
				observePublished(t, f, &repeat)

				secondView := readView(t, f)
				if secondView.Desired == nil || !secondView.Desired.Matches(*reconciledView.Desired) {
					t.Fatalf("second observation during targetless routing drain replaced reconciled request: first=%+v second=%+v", reconciledView.Desired, secondView.Desired)
				}
				if secondView.Revision != reconciledView.Revision {
					t.Fatalf("second observation bumped revision: got=%d want=%d", secondView.Revision, reconciledView.Revision)
				}

				staleWrite := Change{
					ExpectedRevision:      firstView.Revision,
					ExpectedBuildRevision: initial.Revision,
					Service:               "detent",
					Version:               "0.173.1",
					Release:               true,
					Confirm:               true,
					IdempotencyKey:        "routing-drain-stale-write",
				}
				failure := requireNativeError(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, staleWrite), http.StatusConflict, "revision_conflict")
				if failure.CurrentRevision != tracker.Revision(reconciledView.Revision) {
					t.Fatalf("stale write conflict revision = %d, want %d", failure.CurrentRevision, reconciledView.Revision)
				}
			})
		}
	})

	t.Run("same-version repair refusal reconciliation preserved", func(t *testing.T) {
		for _, test := range []struct {
			name   string
			manual bool
		}{
			{name: "automatic offer", manual: false},
			{name: "operator-selected repair via apply", manual: true},
		} {
			t.Run(test.name, func(t *testing.T) {
				clock := hubtest.NewClock(now)
				f := newUpdateHTTPFixture(t, clock)
				f.service.deps.Version = "v0.173.0"
				build := runnerauth.BuildEvidence{
					Version: "0.173.0", Commit: strings.Repeat("a", 40), Source: "release",
					SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
					VerifiedRelease: false, ObservedAt: now,
				}
				initial := &runnerauth.UpdateObservation{
					Discovery: "up_to_date", Protocol: 1, Service: "detent", Supported: true,
					Running: build, ObservedAt: now,
				}
				initial.Revision = initial.BuildRevision()
				if test.manual {
					f.observe(t, initial)
					before := readView(t, f)
					applyReq := Change{
						ExpectedRevision:      before.Revision,
						ExpectedBuildRevision: initial.Revision,
						Service:               "detent",
						Version:               "0.173.0",
						Release:               true,
						Confirm:               true,
						IdempotencyKey:        "manual-same-version-repair",
					}
					resp := performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, applyReq)
					requireNativeStatus(t, resp, http.StatusAccepted)
				} else {
					observePublished(t, f, initial)
				}
				firstView := readView(t, f)
				if firstView.Desired == nil || firstView.Desired.Version != "0.173.0" || firstView.Desired.ExpectedBuildRevision != initial.Revision {
					t.Fatalf("missing initial repair offer: %+v", firstView)
				}

				later := now.Add(time.Minute)
				clock.Set(later)
				nextBuild := build
				nextBuild.SHA256 = strings.Repeat("e", 64)
				nextBuild.ObservedAt = later
				refusedReceipt := &runnerauth.UpdateReceipt{
					Request:       *firstView.Desired,
					Status:        "refused",
					FailureReason: "Running build changed",
					ObservedAt:    later,
				}
				refused := &runnerauth.UpdateObservation{
					Discovery: "up_to_date", Protocol: 1, Service: "detent", Supported: true,
					Running:    nextBuild,
					Receipt:    refusedReceipt,
					ObservedAt: later,
				}
				refused.Revision = refused.BuildRevision()
				observePublished(t, f, refused)
				repairedView := readView(t, f)
				if repairedView.Desired == nil || repairedView.Desired.ID == firstView.Desired.ID || repairedView.Desired.ExpectedBuildRevision != refused.Revision || repairedView.Desired.Version != "0.173.0" {
					t.Fatalf("same-version repair refusal did not reconcile: %+v", repairedView)
				}
				if repairedView.Revision != firstView.Revision+1 {
					t.Fatalf("revision after repair reconciliation = %d, want %d", repairedView.Revision, firstView.Revision+1)
				}

				secondTime := later.Add(10 * time.Second)
				clock.Set(secondTime)
				repeatBuild := nextBuild
				repeatBuild.ObservedAt = secondTime
				repeat := *refused
				repeat.Running = repeatBuild
				repeat.ObservedAt = secondTime
				observePublished(t, f, &repeat)
				secondView := readView(t, f)
				if secondView.Desired == nil || !secondView.Desired.Matches(*repairedView.Desired) || secondView.Revision != repairedView.Revision {
					t.Fatalf("second delivery did not preserve reconciled repair offer: first=%+v second=%+v", repairedView, secondView)
				}
			})
		}
	})

	t.Run("replacement process cannot claim stale lifecycle update from prior applying receipt", func(t *testing.T) {
		clock := hubtest.NewClock(now)
		f := newUpdateHTTPFixture(t, clock)
		f.service.deps.Version = "v0.173.1"
		lifecyclePath := strings.TrimSuffix(f.path, "/update") + "/lifecycle"
		build := runnerauth.BuildEvidence{
			Version: "0.173.0", Commit: strings.Repeat("a", 40), Source: "release",
			SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
			VerifiedRelease: true, ObservedAt: now,
		}
		initial := &runnerauth.UpdateObservation{
			Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
			AvailableVersion: "0.173.1", AvailableObservedAt: now,
			Pending: true, Running: build, ObservedAt: now,
		}
		initial.Revision = initial.BuildRevision()
		observePublished(t, f, initial)

		firstView := readView(t, f)
		if firstView.Desired == nil {
			t.Fatalf("missing initial desired offer: %+v", firstView)
		}
		owner := *firstView.Desired

		requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPut, f.path+"/receipt", f.actor.Token, ReceiptWrite{
			Receipt: runnerauth.UpdateReceipt{Request: owner, Status: "applying", ObservedAt: now},
			Running: build,
		}), http.StatusNoContent)

		later := now.Add(10 * time.Second)
		clock.Set(later)
		nextBuild := build
		nextBuild.ObservedAt = later
		newer := &runnerauth.UpdateObservation{
			Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
			AvailableVersion: "0.173.1", AvailableObservedAt: later,
			Pending: false, Running: nextBuild, ObservedAt: later,
		}
		newer.Revision = newer.BuildRevision()
		observePublished(t, f, newer)

		replacement := runnerauth.LifecycleReport{
			ProcessID: "proc-replacement", Sequence: 1, State: runnerauth.LifecycleStarting,
			Version: build.Version, BuildRevision: build.Commit,
		}
		requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{LifecycleReport: replacement}), http.StatusNoContent)
		replacement.Sequence, replacement.State = 2, runnerauth.LifecycleReady
		requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{LifecycleReport: replacement}), http.StatusNoContent)

		replacement.Sequence, replacement.State, replacement.TargetVersion = 3, runnerauth.LifecycleUpdating, "0.173.1"
		requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, lifecyclePath, f.actor.Token, runnerauth.LifecycleCommand{
			LifecycleReport: replacement,
			UpdateRequestID: owner.ID,
		}), http.StatusConflict)
	})

	t.Run("manual selection is not reissued when newer observation changes available version", func(t *testing.T) {
		clock := hubtest.NewClock(now)
		f := newUpdateHTTPFixture(t, clock)
		f.service.deps.Version = "v0.173.0"
		build := runnerauth.BuildEvidence{
			Version: "0.173.0", Commit: strings.Repeat("a", 40), Source: "release",
			SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
			VerifiedRelease: true, ObservedAt: now,
		}
		initial := &runnerauth.UpdateObservation{
			Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
			AvailableVersion: "0.173.1", AvailableObservedAt: now,
			Running: build, ObservedAt: now,
		}
		initial.Revision = initial.BuildRevision()
		f.observe(t, initial)
		before := readView(t, f)
		applyReq := Change{
			ExpectedRevision:      before.Revision,
			ExpectedBuildRevision: initial.Revision,
			Service:               "detent",
			Version:               "0.173.1",
			Release:               true,
			Confirm:               true,
			IdempotencyKey:        "manual-selection-version-drift",
		}
		requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, applyReq), http.StatusAccepted)
		firstView := readView(t, f)
		if firstView.Desired == nil {
			t.Fatalf("missing manual desired offer: %+v", firstView)
		}

		later := now.Add(10 * time.Second)
		clock.Set(later)
		nextBuild := build
		nextBuild.ObservedAt = later
		newer := &runnerauth.UpdateObservation{
			Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
			AvailableVersion: "0.173.2", AvailableObservedAt: later,
			Running: nextBuild, ObservedAt: later,
		}
		newer.Revision = newer.BuildRevision()
		observePublished(t, f, newer)

		afterView := readView(t, f)
		if afterView.Desired == nil || !afterView.Desired.Matches(*firstView.Desired) || afterView.Revision != firstView.Revision {
			t.Fatalf("manual selection was unexpectedly reissued for drifted available version: before=%+v after=%+v", firstView, afterView)
		}
	})
}

func TestRunnerUpdateStaysEligiblePastHeartbeatTimeout(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	readView := func(t *testing.T, f updateHTTPFixture) runnerauth.UpdateView {
		t.Helper()
		response := performHubAPIRequest(t, f.h, http.MethodGet, f.path, f.admin.Token, nil)
		requireNativeStatus(t, response, http.StatusOK)
		var view runnerauth.UpdateView
		decodeHubResponse(t, response, &view)
		return view
	}

	t.Run("online runner with older observation remains ready for update_apply", func(t *testing.T) {
		clock := hubtest.NewClock(now)
		f := newUpdateHTTPFixture(t, clock)
		f.service.deps.Version = "v0.224.0"
		build := runnerauth.BuildEvidence{
			Version: "0.224.0", Commit: strings.Repeat("a", 40), Source: "release",
			SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
			VerifiedRelease: true, ObservedAt: now,
		}
		initial := &runnerauth.UpdateObservation{
			Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
			AvailableVersion: "0.224.5", AvailableObservedAt: now,
			Running: build, ObservedAt: now,
		}
		initial.Revision = initial.BuildRevision()
		f.observe(t, initial)

		later := now.Add(2 * runnerauth.HeartbeatTimeout)
		clock.Set(later)
		if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			identity, err := w.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
			if err != nil {
				return err
			}
			identity.LastHeartbeatAt = later
			return w.UpdateRunnerIdentity(t.Context(), identity)
		}); err != nil {
			t.Fatal(err)
		}

		view := readView(t, f)
		if view.Status != "ready" {
			t.Fatalf("get_runner_update status = %q, want ready (view=%+v)", view.Status, view)
		}
		applyReq := Change{
			ExpectedRevision:      view.Revision,
			ExpectedBuildRevision: initial.Revision,
			Service:               "detent",
			Version:               "0.224.5",
			Release:               true,
			Confirm:               true,
			IdempotencyKey:        "apply-after-heartbeat-timeout",
		}
		requireNativeStatus(t, performHubAPIRequest(t, f.h, http.MethodPost, f.path+"/apply", f.admin.Token, applyReq), http.StatusAccepted)
		after := readView(t, f)
		if after.Status != "requested" || after.Desired == nil || after.Desired.Version != "0.224.5" {
			t.Fatalf("post-apply view = %+v, want requested 0.224.5", after)
		}
	})

	t.Run("rejected older receipt refreshes observation received_at and reconciles automatic offer", func(t *testing.T) {
		clock := hubtest.NewClock(now)
		f := newUpdateHTTPFixture(t, clock)
		f.service.deps.Version = "v0.224.0"
		build := runnerauth.BuildEvidence{
			Version: "0.224.0", Commit: strings.Repeat("a", 40), Source: "release",
			SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
			VerifiedRelease: true, ObservedAt: now,
		}
		req := runnerauth.UpdateRequest{
			ID: "upd_prev", RequestedAt: now, Service: "detent",
			ExpectedBuildRevision: strings.Repeat("e", 64), Version: "0.224.0",
			Release: true, FromRelease: true,
		}
		applied := build
		newerReceipt := runnerauth.UpdateReceipt{
			Request: req, Status: "running", Applied: &applied, Running: &applied, ObservedAt: now.Add(time.Second),
		}
		initial := &runnerauth.UpdateObservation{
			Discovery: "up_to_date", Protocol: 1, Service: "detent", Supported: true,
			Running: build, Receipt: &newerReceipt, ObservedAt: now, ReceivedAt: now,
		}
		initial.Revision = initial.BuildRevision()
		if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.CreateRunnerUpdateRequest(t.Context(), runnerstore.UpdateRequestRecord{
				OrganizationID: f.h.Organization, RunnerID: f.runner.Identity.RunnerID, Request: req,
			}); err != nil {
				return err
			}
			return w.ReplaceRunnerUpdateObservation(t.Context(), f.runner.Identity.RunnerID, initial)
		}); err != nil {
			t.Fatal(err)
		}

		later := now.Add(2 * runnerauth.HeartbeatTimeout)
		clock.Set(later)
		f.service.deps.Version = "v0.224.5"
		staleReceipt := runnerauth.UpdateReceipt{
			Request: req, Status: "applied", Applied: &applied, ObservedAt: now,
		}
		nextBuild := build
		nextBuild.ObservedAt = later
		next := &runnerauth.UpdateObservation{
			Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
			AvailableVersion: "0.224.5", AvailableObservedAt: later,
			Running: nextBuild, Receipt: &staleReceipt, ObservedAt: later,
		}
		next.Revision = next.BuildRevision()
		if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			identity, err := w.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
			if err != nil {
				return err
			}
			identity.LastHeartbeatAt = later
			if err := w.UpdateRunnerIdentity(t.Context(), identity); err != nil {
				return err
			}
			return f.service.StoreObservation(t.Context(), w, identity, next, 2, next.Running.Version, next.Running.OS, next.Running.Architecture, later, true)
		}); err != nil {
			t.Fatal(err)
		}

		view := readView(t, f)
		if view.Observation == nil || !view.Observation.ReceivedAt.Equal(later) {
			t.Fatalf("observation ReceivedAt = %v, want %v", view.Observation, later)
		}
		if view.Observation.Receipt == nil || view.Observation.Receipt.Status != "running" {
			t.Fatalf("stored receipt regressed: %+v", view.Observation.Receipt)
		}
		if view.Desired == nil || view.Desired.Version != "0.224.5" || !view.Desired.FollowHub {
			t.Fatalf("automatic offer not reconciled: desired=%+v status=%q", view.Desired, view.Status)
		}
	})

	t.Run("out-of-order old-build heartbeat with rejected receipt does not erase newer running receipt", func(t *testing.T) {
		clock := hubtest.NewClock(now)
		f := newUpdateHTTPFixture(t, clock)
		f.service.deps.Version = "v0.224.5"
		oldBuild := runnerauth.BuildEvidence{
			Version: "0.224.0", Commit: strings.Repeat("a", 40), Source: "release",
			SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64",
			VerifiedRelease: true, ObservedAt: now,
		}
		newBuild := runnerauth.BuildEvidence{
			Version: "0.224.5", Commit: strings.Repeat("c", 40), Source: "release",
			SHA256: strings.Repeat("d", 64), OS: "linux", Architecture: "amd64",
			VerifiedRelease: true, ObservedAt: now.Add(time.Second),
		}
		oldReq := runnerauth.UpdateRequest{
			ID: "upd_old", RequestedAt: now.Add(-time.Minute), Service: "detent",
			ExpectedBuildRevision: strings.Repeat("1", 64), Version: "0.224.0",
			Release: true, FromRelease: true,
		}
		newReq := runnerauth.UpdateRequest{
			ID: "upd_new", RequestedAt: now, Service: "detent",
			ExpectedBuildRevision: strings.Repeat("2", 64), Version: "0.224.5",
			Release: true, FromRelease: true,
		}
		appliedNew := newBuild
		runningNew := newBuild
		newerReceipt := runnerauth.UpdateReceipt{
			Request: newReq, Status: "running", Applied: &appliedNew, Running: &runningNew, ObservedAt: now.Add(time.Second),
		}
		stored := &runnerauth.UpdateObservation{
			Discovery: "up_to_date", Protocol: 1, Service: "detent", Supported: true,
			Running: newBuild, Receipt: &newerReceipt, ObservedAt: now.Add(time.Second), ReceivedAt: now.Add(time.Second),
		}
		stored.Revision = stored.BuildRevision()
		if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			for _, req := range []runnerauth.UpdateRequest{oldReq, newReq} {
				if err := w.CreateRunnerUpdateRequest(t.Context(), runnerstore.UpdateRequestRecord{
					OrganizationID: f.h.Organization, RunnerID: f.runner.Identity.RunnerID, Request: req,
				}); err != nil {
					return err
				}
			}
			return w.ReplaceRunnerUpdateObservation(t.Context(), f.runner.Identity.RunnerID, stored)
		}); err != nil {
			t.Fatal(err)
		}

		later := now.Add(2 * time.Second)
		clock.Set(later)
		appliedOld := oldBuild
		staleReceipt := runnerauth.UpdateReceipt{
			Request: oldReq, Status: "applied", Applied: &appliedOld, ObservedAt: now,
		}
		oldObservation := &runnerauth.UpdateObservation{
			Discovery: "available", Protocol: 1, Service: "detent", Supported: true,
			AvailableVersion: "0.224.5", AvailableObservedAt: now,
			Running: oldBuild, Receipt: &staleReceipt, ObservedAt: now,
		}
		oldObservation.Revision = oldObservation.BuildRevision()
		if err := f.h.Repository.WriteTenant(t.Context(), f.h.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			identity, err := w.RunnerIdentity(t.Context(), f.runner.Identity.RunnerID)
			if err != nil {
				return err
			}
			identity.LastHeartbeatAt = later
			if err := w.UpdateRunnerIdentity(t.Context(), identity); err != nil {
				return err
			}
			return f.service.StoreObservation(t.Context(), w, identity, oldObservation, 2, oldObservation.Running.Version, oldObservation.Running.OS, oldObservation.Running.Architecture, later, true)
		}); err != nil {
			t.Fatal(err)
		}

		view := readView(t, f)
		if view.Observation == nil || view.Observation.Running.Version != "0.224.5" {
			t.Fatalf("running build regressed: %+v", view.Observation)
		}
		if view.Observation.Receipt == nil || view.Observation.Receipt.Status != "running" || !view.Observation.Receipt.Request.Matches(newReq) {
			t.Fatalf("durable running receipt was erased or regressed: %+v", view.Observation.Receipt)
		}
	})
}
