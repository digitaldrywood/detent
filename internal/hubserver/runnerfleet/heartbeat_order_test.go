package runnerfleet

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestHeartbeatDefersUpdateRevisionBumpUntilPendingConfigurationSettles(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Microsecond)
	clock := hubtest.NewClock(now)
	db := hubtest.Database(t)
	repo := hubtest.RepositoryOn(t, db, hubtest.WithClock(clock.Now))
	h := hubtest.NewHTTP(t, hubtest.HTTPOptions{Repository: repo, Now: clock.Now}, func(*echo.Group, hubtest.HTTPDeps) {})
	org := h.Organization
	projectA := hubtest.Project(t, repo, org, hubtest.ProjectOptions{})
	projectB := hubtest.Project(t, repo, org, hubtest.ProjectOptions{})
	approvedA := hubtest.Policy(t, repo, hubtest.NewDetails(), projectA, hubtest.PolicyOptions{})
	_, seeded := h.RunnerCredential(t, hubtest.RunnerOptions{Projects: []tracker.ProjectID{projectA.ID, projectB.ID}})

	readIdentity := func() runnerstore.Identity {
		t.Helper()
		var identity runnerstore.Identity
		if err := repo.ReadTenant(t.Context(), org, corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			identity, err = r.RunnerIdentity(t.Context(), seeded.Identity.RunnerID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return identity
	}
	readRevision := func() int64 { return readIdentity().Revision }
	initial := readIdentity()
	initialRevision := initial.Revision
	digest := strings.Repeat("a", 64)
	payload, _, err := attachment.PrepareArchive(string(org), 1, strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	authority := postgres.ConfigurationAuthority{RunnerID: initial.RunnerID, EnrollmentID: initial.EnrollmentID, Revision: initialRevision, At: now}
	if err := repo.WriteConfiguration(t.Context(), org, corestore.Serving, func(w postgres.ConfigurationWriter) error {
		if _, err := w.InitializeConfiguration(t.Context(), postgres.ConfigurationHeader{OrganizationID: org, RunnerID: seeded.Identity.RunnerID, SourceRevision: digest, CreatedAt: now}, authority); err != nil {
			return err
		}
		header, err := w.ConfigurationHeader(t.Context(), seeded.Identity.RunnerID)
		if err != nil {
			return err
		}
		if _, err := w.ApplyConfiguration(t.Context(), postgres.ConfigurationChange{
			OrganizationID:         org,
			Authority:              authority,
			ExpectedRevision:       header.Revision,
			ExpectedSourceRevision: header.SourceRevision,
			SourceRevision:         digest,
			Projects: []postgres.ConfigurationProject{{
				OrganizationID:      org,
				RunnerID:            seeded.Identity.RunnerID,
				ProjectID:           projectA.ID,
				ConfigRevision:      digest,
				PolicyID:            approvedA.Revision.PolicyID,
				State:               "attached",
				PayloadObjectKey:    payload.Key,
				PayloadSHA256:       payload.SHA256,
				PayloadBytes:        payload.CompressedSize,
				PayloadContentBytes: payload.UncompressedSize,
			}},
		}); err != nil {
			return err
		}
		row, err := w.ConfigurationProject(t.Context(), seeded.Identity.RunnerID, projectA.ID)
		if err != nil {
			return err
		}
		return w.SetConfigurationCommand(t.Context(), postgres.ConfigurationCommand{
			OrganizationID: org,
			RunnerID:       seeded.Identity.RunnerID,
			ProjectID:      projectA.ID,
			RequestID:      "cfg_1",
			Operation:      "apply_local_project_policy",
			ActorID:        "actor_1",
			RequestHash:    digest,
			RunnerRevision: initialRevision,
			Status:         "pending",
			Intent:         payload,
		}, row.Revision)
	}); err != nil {
		t.Fatal(err)
	}

	pending := true
	var configRevisions []int64
	var order []string
	deps := HeartbeatDeps{
		Repository:       repo,
		Now:              clock.Now,
		HTTPError:        func(c echo.Context, err error, _ ...any) error { return err },
		NotifyDispatch:   func(tracker.OrganizationID) {},
		CheckAdmission:   func(context.Context, billingstore.Writer, time.Time, int64, ...string) error { return nil },
		ApplyUsage:       func(context.Context, billingstore.Writer, time.Time, string, bool, bool) error { return nil },
		ReadGitHubTask:   func(context.Context, hubscope.NativeScope) (*tracker.GitHubBatchTask, bool, error) { return nil, false, nil },
		ReleasePublished: func(context.Context, string, string, string) bool { return false },
		StoreUpdateObservation: func(ctx context.Context, w tenantstore.Writer, identity runnerstore.Identity, report *runnerauth.UpdateObservation, _ int, _, _, _ string, _ time.Time, _ bool) error {
			order = append(order, "update")
			req := runnerauth.UpdateRequest{ID: "upd_auto", RequestedAt: now, Service: "detent", Version: "1.2.4", Release: true, FromRelease: true, FollowHub: true, ExpectedBuildRevision: report.Revision}
			if err := w.CreateRunnerUpdateRequest(ctx, runnerstore.UpdateRequestRecord{OrganizationID: org, RunnerID: identity.RunnerID, Request: req}); err != nil {
				return err
			}
			return w.SetRunnerUpdateDesired(ctx, identity.RunnerID, identity.Revision, req.ID)
		},
		ValidateConfigurationRunner: func(*runnerauth.ProjectConfiguration, runnerstore.Identity) error { return nil },
		ValidateCheckoutReport:      func(hubscope.NativeScope, *string) error { return nil },
		ValidSpriteSlug:             func(string) bool { return true },
		StoreProjectObservation:     func(context.Context, hubscope.NativeScope, runnerauth.ProjectConfiguration, time.Time, runnerstore.Writer) error { return nil },
		PrepareAdmissionDecisions:   func(context.Context, hubapi.APICredential, *runnerauth.ProjectConfiguration) (PreparedRunnerAdmissionDecisions, error) { return PreparedRunnerAdmissionDecisions{}, nil },
		Logger:                      slog.Default(),
		Version:                     "v1.2.4",
		Plans:                       func() *hostedplans.HostedPlansConfig { return nil },
		PrepareConfiguration: func(_ context.Context, _ hubapi.APICredential, target tracker.ProjectID, _ *runnerauth.ProjectConfiguration) (ApplyHeartbeatConfiguration, error) {
			return func(ctx context.Context, w tenantstore.Writer, identity runnerstore.Identity, snapshot *runnerauth.RoutingSnapshot) error {
				order = append(order, "configuration:"+string(target))
				configRevisions = append(configRevisions, identity.Revision)
				if identity.Revision != initialRevision {
					return corestore.ErrRevisionConflict
				}
				if target == projectA.ID && pending {
					snapshot.ProjectConfigurationRequest = &runnerauth.ProjectConfigurationRequest{RequestID: "cfg_1", Operation: "apply_local_project_policy", ProjectID: string(projectA.ID)}
				}
				if target == projectA.ID && !pending {
					owner := w.(postgres.ConfigurationWriter)
					row, err := owner.ConfigurationProject(ctx, identity.RunnerID, projectA.ID)
					if err != nil {
						return err
					}
					return owner.SetConfigurationCommand(ctx, postgres.ConfigurationCommand{
						OrganizationID: org,
						RunnerID:       identity.RunnerID,
						ProjectID:      projectA.ID,
						RequestID:      "cfg_1",
						Operation:      "apply_local_project_policy",
						ActorID:        "actor_1",
						RequestHash:    digest,
						RunnerRevision: initialRevision,
						Status:         "completed",
						Intent:         payload,
					}, row.Revision)
				}
				return nil
			}, nil
		},
		ReadCleanupCursor:    func(CleanupCursorKey) (string, error) { return "", nil },
		AdvanceCleanupCursor: func(CleanupCursorKey, string) {},
	}

	sendHeartbeat := func(target tracker.ProjectID, at time.Time) {
		t.Helper()
		clock.Set(at)
		e := echo.New()
		req := httptest.NewRequest(http.MethodPost, "/api/v2/organizations/"+string(org)+"/projects/"+string(target)+"/machines/"+string(seeded.Identity.MachineID)+"/heartbeat", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		c.SetParamNames("organization", "project", "machine")
		c.SetParamValues(string(org), string(target), string(seeded.Identity.MachineID))
		c.Set("hub_api_credential", hubapi.APICredential{
			ID:     seeded.Credential.ID,
			Hash:   seeded.Credential.Hash,
			Scope:  hubapi.APIScopeWorker,
			Runner: seeded.Identity,
		})
		build := runnerauth.BuildEvidence{Version: "1.2.3", Commit: strings.Repeat("a", 40), Source: "release", SHA256: strings.Repeat("b", 64), OS: "linux", Architecture: "amd64", ObservedAt: at}
		obs := &runnerauth.UpdateObservation{Discovery: "unknown", Protocol: 1, Service: "detent", Supported: true, Running: build, ObservedAt: at}
		obs.Revision = obs.BuildRevision()
		heartbeat := NativeMachineHeartbeatRequest{
			DisplayName:   "runner-1",
			Capacity:      2,
			Version:       "1.2.3",
			OS:            "linux",
			Architecture:  "amd64",
			ProtocolMajor: 2,
			Update:        obs,
		}
		if err := deps.HeartbeatNativeMachineTenant(c, heartbeat); err != nil {
			t.Fatalf("HeartbeatNativeMachineTenant(%s) error = %v", target, err)
		}
		if rec.Code != http.StatusOK {
			t.Fatalf("status(%s) = %d, want 200 (body=%s)", target, rec.Code, rec.Body.String())
		}
	}

	sendHeartbeat(projectA.ID, now)
	if got := readRevision(); got != initialRevision {
		t.Fatalf("revision after project A pending delivery = %d, want %d", got, initialRevision)
	}

	sendHeartbeat(projectB.ID, now.Add(30*time.Second))
	if got := readRevision(); got != initialRevision {
		t.Fatalf("revision after sibling project B heartbeat = %d, want %d (must stay stable while project A is pending)", got, initialRevision)
	}

	pending = false
	sendHeartbeat(projectA.ID, now.Add(time.Minute))
	if got := readRevision(); got != initialRevision+1 {
		t.Fatalf("revision after project A settlement = %d, want %d", got, initialRevision+1)
	}
	wantOrder := []string{"configuration:" + string(projectA.ID), "configuration:" + string(projectB.ID), "configuration:" + string(projectA.ID), "update"}
	if len(order) != len(wantOrder) {
		t.Fatalf("heartbeat order = %v, want %v", order, wantOrder)
	}
	for i := range wantOrder {
		if order[i] != wantOrder[i] {
			t.Fatalf("heartbeat order[%d] = %q, want %q (all=%v)", i, order[i], wantOrder[i], order)
		}
	}
	if len(configRevisions) != 3 || configRevisions[0] != initialRevision || configRevisions[1] != initialRevision || configRevisions[2] != initialRevision {
		t.Fatalf("configuration revisions = %v, want all %d", configRevisions, initialRevision)
	}
}
