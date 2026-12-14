package executionrecords_test

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/pgstoretest"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestOwnedMachineRegistrationRejectsCredentialTakeover(t *testing.T) {
	t.Parallel()
	repository, _ := pgstoretest.RepositoryFor(t, pgstoretest.Template.Database(t), pgstoretest.SmallPool())
	for _, org := range []tracker.OrganizationID{"org_first", "org_second"} {
		pgstoretest.SeedTenantAccess(t, repository, org)
		pgstoretest.SeedRunnerIdentity(t, repository, org, "owner", "enrolled", pgstoretest.HistoryAt(), true)
		pgstoretest.SeedRunnerIdentity(t, repository, org, "other", "other_enrolled", pgstoretest.HistoryAt(), true)
		for _, tc := range []struct {
			name, machine, owner, displayName string
			capacity                          int64
			denied                            bool
		}{
			{"create", "new", "owner", "Build host", 2, false},
			{"refresh", "new", "owner", "Local name", 3, false},
			{"takeover", "new", "other", "Other host", 9, true},
			{"unowned", "enrolled", "owner", "Other host", 9, true},
		} {
			t.Run(string(org)+"/"+tc.name, func(t *testing.T) {
				err := repository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
					owner, ok := w.(interface {
						RegisterOwnedMachine(context.Context, leasestore.Machine, string) error
					})
					if !ok {
						t.Fatal("typed credential-owned registration is unavailable")
					}
					if tc.name == "refresh" {
						if _, err := w.UpdateRunnerHost(t.Context(), tc.machine, runnerauth.HostChange{ExpectedRevision: 1, DisplayName: "Renamed host", Capacity: 2}); err != nil {
							return err
						}
					}
					return owner.RegisterOwnedMachine(t.Context(), leasestore.Machine{OrganizationID: org, ID: tc.machine, Hostname: "example", DisplayName: tc.displayName, Capacity: tc.capacity, Version: "example"}, tc.owner)
				})
				if tc.denied {
					if !errors.Is(err, corestore.ErrNotFound) {
						t.Fatalf("takeover error = %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
			})
		}
		if err := repository.ReadLeases(t.Context(), org, corestore.Serving, func(r leasestore.Reader) error {
			machine, err := r.Machine(t.Context(), "new")
			if err == nil && machine.DisplayName != "Renamed host" {
				t.Errorf("display name = %q, want Renamed host", machine.DisplayName)
			}
			if err == nil && machine.Capacity != 3 {
				t.Errorf("capacity = %d, want 3", machine.Capacity)
			}
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEnrolledMachineRegistrationPreservesRunnerNames(t *testing.T) {
	t.Parallel()
	admin := pgstoretest.Template.Database(t)
	budget := pgstoretest.SmallPool()
	repository, pool := pgstoretest.RepositoryFor(t, admin, budget)
	connection := pool.Config().ConnConfig
	organization := tracker.OrganizationID("org_example")
	hubfixture.SeedOrganization(t, repository, organization, hubfixture.AdminToken, time.Now())
	if _, err := admin.ExecContext(t.Context(), "UPDATE organizations SET local=true WHERE organization_id=$1", organization); err != nil {
		t.Fatal(err)
	}
	config := hubfixture.Config{
		DatabaseBackend: hubserver.DatabasePostgres, Clock: time.Now,
		InitialAdminToken: []byte(hubfixture.AdminToken), Logger: hubfixture.DiscardLogger(),
		SecretKeys: hubfixture.SecretKeys(t), RunDetails: hubtest.NewDetails(),
		Postgres: &postgres.Config{
			Connection: pgstoretest.Template.Connection(t, admin, connection.User, connection.Password),
			Pool:       budget,
		},
	}
	service, err := hubserver.Open(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	hub := &hubfixture.Hub{Service: service, Repository: repository, Admin: admin, Config: config, Primary: organization}
	project := hubfixture.NewNative(t, hub, hub.Primary, "Example project")
	first := hubfixture.PrepareRunner(t, project, runnerauth.Read, runnerauth.Heartbeat)
	first.Redemption.DisplayName = "Build host"
	first.Enroll(t)
	second := hubfixture.PrepareRunner(t, project, runnerauth.Read, runnerauth.Heartbeat)
	second.Redemption.DisplayName = "Test host"
	second.Enroll(t)

	const legacyName = "Build\thost"
	if _, err := hub.Admin.ExecContext(t.Context(), "UPDATE runner_identities SET display_name=$3 WHERE organization_id=$1 AND runner_id=$2",
		project.Project.OrganizationID, first.Binding.RunnerID, legacyName); err != nil {
		t.Fatal(err)
	}
	credential := first.Redemption.Credential
	routing := first.IdentityPath() + "/routing"
	read := func(t *testing.T, path string) runnerauth.Runner {
		t.Helper()
		return hubfixture.RequestJSON[runnerauth.Runner](t, hub.Handler(), http.MethodGet, path, hub.AdminToken(), nil, http.StatusOK)
	}
	t.Run("legacy heartbeat", func(t *testing.T) {
		snapshot := hubfixture.RequestJSON[runnerauth.RoutingSnapshot](t, hub.Handler(), http.MethodPost, project.Base+"/machines/"+string(first.Binding.MachineID)+"/heartbeat",
			credential, map[string]any{"display_name": legacyName, "capacity": 2, "version": "test"}, http.StatusOK)
		if snapshot.Routing.DisplayName != legacyName {
			t.Errorf("heartbeat name = %q, want %q", snapshot.Routing.DisplayName, legacyName)
		}
	})
	t.Run("legacy routing save", func(t *testing.T) {
		before := read(t, routing)
		change := runnerauth.RoutingChange{Routing: before.Routing, ExpectedRevision: before.Revision}
		change.Tags = []string{"build"}
		updated := hubfixture.RequestJSON[runnerauth.Runner](t, hub.Handler(), http.MethodPut, routing, hub.AdminToken(), change, http.StatusOK)
		if updated.DisplayName != legacyName || len(updated.Tags) != 1 || updated.Tags[0] != "build" {
			t.Errorf("routing save returned name %q and tags %v", updated.DisplayName, updated.Tags)
		}
	})
	t.Run("omitted and blank display names", func(t *testing.T) {
		for _, enrolled := range []hubfixture.Runner{first, second} {
			path := enrolled.IdentityPath() + "/routing"
			before := read(t, path)
			change := map[string]any{
				"expected_revision": before.Revision, "scope": before.Scope, "state": before.State,
				"capacity_limit": before.CapacityLimit, "project_ids": before.ProjectIDs, "tags": []string{"test"},
			}
			updated := hubfixture.RequestJSON[runnerauth.Runner](t, hub.Handler(), http.MethodPut, path, hub.AdminToken(), change, http.StatusOK)
			if updated.DisplayName != before.DisplayName || !slices.Equal(updated.Tags, []string{"test"}) {
				t.Errorf("runner %s name = %q and tags = %v, want %q and [test]", enrolled.Binding.RunnerID, updated.DisplayName, updated.Tags, before.DisplayName)
			}
			change["expected_revision"] = updated.Revision
			for _, blank := range []string{"", " "} {
				change["display_name"] = blank
				reply := hub.Request(t, http.MethodPut, path, hub.AdminToken(), change)
				hubfixture.RequireStatus(t, reply, http.StatusUnprocessableEntity)
				var problem hubapi.APIErrorResponse
				hubfixture.Decode(t, reply, &problem)
				if problem.Code != "invalid_request" || problem.Message != runnerauth.InvalidDisplayName {
					t.Errorf("runner %s refused blank name %q with %+v", enrolled.Binding.RunnerID, blank, problem)
				}
			}
			if got := read(t, path); got.DisplayName != before.DisplayName || got.Revision != updated.Revision {
				t.Errorf("runner %s name or revision changed after refusal: %q at %d, want %q at %d",
					enrolled.Binding.RunnerID, got.DisplayName, got.Revision, before.DisplayName, updated.Revision)
			}
		}
	})
	t.Run("rename and reconnect", func(t *testing.T) {
		before := read(t, routing)
		change := runnerauth.RoutingChange{Routing: before.Routing, ExpectedRevision: before.Revision}
		change.DisplayName = " Bad\tname "
		hubfixture.RequireStatus(t, hub.Request(t, http.MethodPut, routing, hub.AdminToken(), change), http.StatusUnprocessableEntity)
		if err := repository.WriteTenant(t.Context(), project.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
			return w.UpdateRunnerCapacityConfig(t.Context(), first.Binding.RunnerID, runnerauth.CapacityConfig{
				Revision: strings.Repeat("a", 64), LocalLimit: before.CapacityLimit + 1, ClientLimit: before.CapacityLimit + 1,
				RuntimeLimit: before.CapacityLimit + 1, Manageable: true, ObservedAt: time.Now(),
			})
		}); err != nil {
			t.Fatal(err)
		}
		before = read(t, routing)
		if !before.CapacityRequiresApplication(before.CapacityLimit) || before.CapacityRequest != nil {
			t.Fatalf("rename requires mismatched local capacity and no pending request: config=%+v request=%+v", before.CapacityConfig, before.CapacityRequest)
		}
		rename := map[string]any{"expected_revision": before.Revision, "display_name": "  Renamed host  "}
		hubfixture.RequireStatus(t, hub.Request(t, http.MethodPut, routing, hub.AdminToken(), rename), http.StatusOK)
		got := read(t, routing)
		want := before.Routing
		want.DisplayName = "Renamed host"
		if !reflect.DeepEqual(got.Routing, want) {
			t.Errorf("rename changed routing beyond the name: got %+v, want %+v", got.Routing, want)
		}
		change = runnerauth.RoutingChange{Routing: got.Routing, ExpectedRevision: got.Revision}
		change.Tags = []string{"release"}
		updated := hubfixture.RequestJSON[runnerauth.Runner](t, hub.Handler(), http.MethodPut, routing, hub.AdminToken(), change, http.StatusOK)
		if updated.CapacityRequest == nil || updated.CapacityRequest.Capacity != before.CapacityLimit {
			t.Errorf("explicit capacity save did not queue a rewrite to %d: %+v", before.CapacityLimit, updated.CapacityRequest)
		}
		for _, runner := range []hubfixture.Runner{first, second} {
			registered := hubfixture.RequestJSON[runnerauth.RoutingSnapshot](t, hub.Handler(), http.MethodPost, project.Base+"/machines/register", runner.Redemption.Credential,
				map[string]any{"id": runner.Binding.MachineID, "hostname": runner.Redemption.Hostname, "display_name": runner.Redemption.DisplayName, "capacity": 2, "version": "test"}, http.StatusOK)
			if registered.RunnerID != runner.Binding.RunnerID {
				t.Errorf("reconnected runner ID = %q, want %q", registered.RunnerID, runner.Binding.RunnerID)
			}
		}
		for _, test := range []struct {
			runner hubfixture.Runner
			want   string
		}{{first, "Renamed host"}, {second, "Test host"}} {
			got := read(t, test.runner.IdentityPath()+"/routing")
			if got.DisplayName != test.want {
				t.Errorf("runner %s name after both reconnected = %q, want %q", test.runner.Binding.RunnerID, got.DisplayName, test.want)
			}
		}
	})
}
