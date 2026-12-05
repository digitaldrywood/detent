package projects_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/budget"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/projectsettings"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	flySpritesToken       = "fly_sprites_token"
	spritesSecretSentinel = "fly_sprites_secret_sentinel_value_12345"
)

type spritesTestTransport func(*http.Request) (*http.Response, error)

func (fn spritesTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return fn(r)
}

func spritesTestResponse(body string, status int) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func testRunnerFromFleetRecord(record runnerstore.FleetRecord, now time.Time, _ runnerstore.UrgentUpdate) runnerauth.Runner {
	identity, machine := record.Identity, record.Machine
	runner := runnerauth.Runner{
		Binding:          runnerauth.Binding{RunnerID: identity.RunnerID, MachineID: identity.MachineID},
		OrganizationID:   identity.OrganizationID,
		Revision:         identity.Revision,
		LastHeartbeatAt:  identity.LastHeartbeatAt,
		Hostname:         machine.Hostname,
		HostDisplayName:  machine.DisplayName,
		HostCapacity:     int(machine.Capacity),
		HostRevision:     record.HostRevision,
		ReportedCapacity: int(identity.ReportedCapacity),
		CapacityConfig:   identity.CapacityConfig,
		OS:               identity.OS,
		Architecture:     identity.Architecture,
		BackendIsolation: record.Isolation,
		Update:           record.Update.Observation,
		Problems:         slices.Clone(record.Problems),
		Operations:       slices.Clone(identity.Operations),
		Routing: runnerauth.Routing{
			ProjectRankOverrides:  maps.Clone(identity.ProjectRanks),
			UpdateRequest:         record.Update.Desired,
			CapacityRequest:       identity.CapacityRequest,
			Scope:                 identity.Scope,
			State:                 identity.State,
			DisplayName:           identity.DisplayName,
			ProjectIDs:            slices.Clone(identity.ProjectIDs),
			Tags:                  slices.Clone(identity.Tags),
			CapacityLimit:         int(identity.CapacityLimit),
			ProjectCapacityLimits: maps.Clone(identity.ProjectCapacityLimits),
			ProjectRanks:          maps.Clone(identity.ProjectRanks),
			MachineUse:            identity.MachineUse,
			IsolationTier:         identity.IsolationTier,
			HostServices:          slices.Clone(identity.HostServices),
			Availability: runnerauth.Availability{
				Timezone:     identity.Availability.Timezone,
				Windows:      slices.Clone(identity.Availability.Windows),
				WindowSlots:  maps.Clone(identity.Availability.WindowSlots),
				HardDeadline: identity.Availability.HardDeadline,
			},
		},
	}
	runner.Health = "online"
	if record.CredentialRevoked {
		runner.Health = "revoked"
	} else if !identity.ExpiresAt.After(now) || now.Before(record.CredentialCreatedAt) || record.CredentialExpiresAt != nil && !record.CredentialExpiresAt.After(now) {
		runner.Health = "expired"
	} else if now.Before(identity.LastHeartbeatAt) || !now.Before(identity.LastHeartbeatAt.Add(runnerauth.HeartbeatTimeout)) {
		runner.Health = "offline"
	}
	runner.ConnectionHealth = runner.Health
	runnerfleet.ApplyProblemView(&runner, machine.SpriteName, now)
	return runner
}

func testRunnerFromRoutingRecord(record runnerstore.RoutingRecord, now time.Time, urgent runnerstore.UrgentUpdate) runnerauth.Runner {
	return (runnerfleet.RoutingDeps{
		FleetRecord: testRunnerFromFleetRecord,
		LandingCapacityKey: func(machine tracker.MachineID, project, session string) string {
			return "landing:" + string(machine) + ":" + project + ":" + session
		},
	}).FromRoutingRecord(record, now, urgent)
}

func testPlacementOps(h *hubfixture.Hub) *projectops.PlacementService {
	details := func() attachment.DetailStore { return h.Config.RunDetails }
	return projectops.NewPlacement(projectops.PlacementDeps{
		Repository:     h.Repository,
		RunDetailStore: details,
		AccessRead: func(ctx context.Context, organization tracker.OrganizationID, fn func(tenantstore.Reader) error) error {
			return h.Repository.ReadTenant(ctx, organization, corestore.Serving, fn)
		},
		RunnerFromRoutingRecord: testRunnerFromRoutingRecord,
		ProjectRecordModel: func(_ context.Context, settings projectstore.Settings, _ ...policystore.OrganizationModels) (projectsettings.ModelSelection, error) {
			defaults := workflowconfig.ModelSelection{
				Enabled: new(true),
				Stages: map[string]workflowconfig.ModelSelectionStage{
					"plan":           {Model: new("gpt-6-astra"), Effort: new("low")},
					"code":           {Model: new("gpt-6.1-sol"), Effort: new("high")},
					"rework":         {Model: new("gpt-6.1-sol"), Effort: new("high")},
					"merge":          {Model: new("gpt-6.1-sol"), Effort: new("high")},
					"review":         {Effort: new("high")},
					"validator":      {Model: new("gpt-6-astra"), Effort: new("medium")},
					"routine":        {Model: new("gpt-6.1-sol"), Effort: new("high")},
					"security_audit": {Model: new("gpt-6.1-sol"), Effort: new("high")},
				},
			}
			return projectsettings.ModelSelection{
				Revision:  tracker.Revision(settings.ModelRevision),
				Effective: workflowconfig.ResolveCloudModelSelection(defaults, workflowconfig.ModelSelection{}),
			}, nil
		},
		HydrateCanonicalWorkItemRecord: func(ctx context.Context, row corestore.WorkItem, version eventstore.CollaborationVersion) (tracker.NativeIssue, error) {
			var issue tracker.NativeIssue
			if version.OrganizationID != row.OrganizationID || version.ProjectID != row.ProjectID || version.WorkItemID != row.NativeID || version.RecordID != string(row.NativeID) || version.Revision != row.Revision {
				return issue, artifact.ErrIntegrity
			}
			raw, err := eventstore.NewContent(details()).CollaborationVersion(ctx, version)
			if err != nil {
				return issue, err
			}
			issue, err = eventstore.DecodeCollaborationIssue(version, raw)
			if err != nil {
				return issue, err
			}
			issue.ChangeSequence = 0
			issue.LastActivityAt = row.LastActivityAt
			return issue, nil
		},
		CheckMonthlyBudget: func(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error) {
			var decision budget.MonthlyDecision
			err := h.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
				input, err := readTestMonthlyBudgetInput(ctx, reader, scope, now)
				if err != nil {
					return err
				}
				input.Exposure, input.Admitted = exposure, admitted
				decision, err = billingstore.EvaluateMonthlyBudget(input)
				return err
			})
			return decision, err
		},
	})
}

func readTestMonthlyBudgetInput(ctx context.Context, reader billingstore.Reader, scope hubscope.NativeScope, now time.Time) (billingstore.MonthlyBudgetInput, error) {
	var input billingstore.MonthlyBudgetInput
	for i, target := range []struct {
		project tracker.ProjectID
		policy  *billingstore.MonthlyPolicy
		spend   *budget.MonthlySpend
	}{{"", &input.OrganizationPolicy, &input.OrganizationSpend}, {scope.Project, &input.ProjectPolicy, &input.ProjectSpend}} {
		if i == 1 && scope.Project == "" {
			continue
		}
		row, err := reader.BillingMonthlyPolicy(ctx, target.project)
		if errors.Is(err, corestore.ErrNotFound) {
			continue
		}
		if err != nil {
			return input, err
		}
		*target.policy = row
		if row.Policy.Enabled {
			*target.spend, err = reader.BillingMonthlySpend(ctx, target.project, now)
			if err != nil {
				return input, err
			}
		}
	}
	return input, nil
}

func testSpriteOps(h *hubfixture.Hub) *projectops.SpriteService {
	return testSpriteOpsWith(h, nil)
}

func testSpriteOpsWith(h *hubfixture.Hub, generateToken func() (string, error)) *projectops.SpriteService {
	placement := testPlacementOps(h)
	details := func() attachment.DetailStore { return h.Config.RunDetails }
	publicURL := ""
	if h.Config.Hosted != nil {
		publicURL = h.Config.Hosted.PublicURL
	}
	clock := h.Config.Clock
	if clock == nil {
		clock = func() time.Time { return time.Now().UTC() }
	}
	if generateToken == nil {
		generateToken = apikey.GenerateToken
	}
	busyTimeout := h.Config.BusyTimeout
	if busyTimeout <= 0 {
		busyTimeout = 30 * time.Second
	}
	return projectops.NewSprites(projectops.SpriteDeps{
		Repository:        h.Repository,
		AccessRepository:  h.Repository,
		Clock:             clock,
		Logger:            hubfixture.DiscardLogger(),
		Version:           h.Config.Version,
		BusyTimeout:       busyTimeout,
		HostedEnabled:     h.Config.Hosted != nil,
		HostedPublicURL:   publicURL,
		SecretKeys:        h.Config.SecretKeys,
		SpritesHTTPClient: h.Config.SpritesHTTPClient,
		GenerateToken:     generateToken,
		RunDetailStore:    details,
		ContentContext: func(ctx context.Context) context.Context {
			if ctx.Value(hubcontent.ChangeContentKey{}) != nil {
				return ctx
			}
			return context.WithValue(ctx, hubcontent.ChangeContentKey{}, &hubcontent.ChangeContent{
				Store:            details(),
				ReadOrganization: string(h.Primary),
				ReadReference: func(ctx context.Context, key string) (attachment.ArchiveReference, error) {
					var ref attachment.ArchiveReference
					err := h.Repository.ReadTenant(ctx, h.Primary, corestore.Serving, func(r tenantstore.Reader) error {
						obj, err := r.ArchiveObject(ctx, key)
						if err != nil {
							return err
						}
						ref = obj.Reference
						return nil
					})
					return ref, err
				},
			})
		},
		FreshRunDetailContext: func(ctx context.Context) context.Context {
			return ctx
		},
		AccessRead: func(ctx context.Context, organization tracker.OrganizationID, fn func(tenantstore.Reader) error) error {
			return h.Repository.ReadTenant(ctx, organization, corestore.Serving, fn)
		},
		AuthorizeAccessScope: func(_ context.Context, _ accessstore.Reader, _ hubscope.NativeScope, _ bool) error {
			return nil
		},
		RecheckProjectRecordMutation: func(_ context.Context, _ hubscope.NativeScope) error { return nil },
		RequireFeatureRecord:         func(_ context.Context, _ tenantstore.Writer, _ string, _ time.Time) error { return nil },
		ApplyRunnerTenantUsage:       func(_ context.Context, _ tenantstore.Writer, _ time.Time, _ string, _, _ bool) error { return nil },
		StartSpritePoolForQueue:      func(context.Context, hubscope.NativeScope) {},
		RevokeRunnerIdentityTenant: func(ctx context.Context, w tenantstore.Writer, organization tracker.OrganizationID, runnerID, actorID string, now func() time.Time) error {
			return (runnerfleet.IdentityDeps{
				ApplyUsage: func(context.Context, billingstore.Writer, time.Time, string, bool, bool) error { return nil },
			}).RevokeRunnerIdentityTenant(ctx, w, organization, runnerID, actorID, now)
		},
		ProjectRunnerSetupDeclaration: func(ctx context.Context, scope hubscope.NativeScope) (*bool, error) {
			var declared *bool
			err := h.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				runners, err := placement.ReadPlacementRunners(ctx, r, scope, clock())
				if err != nil {
					return err
				}
				for _, runner := range runners {
					if runner.State != "active" || runner.ConnectionHealth != "online" {
						continue
					}
					checks, err := r.RunnerLocalChecks(ctx, runner.RunnerID, scope.Project)
					if errors.Is(err, corestore.ErrNotFound) {
						continue
					}
					if err != nil {
						return err
					}
					if checks.Checkout != "passed" || checks.RunnerSetupDeclared == nil {
						continue
					}
					declared = checks.RunnerSetupDeclared
					if !*declared {
						break
					}
				}
				return nil
			})
			return declared, err
		},
		RunnerFromRoutingRecord: testRunnerFromRoutingRecord,
		PrepareChangeContent: func(ctx context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
			ref, err := details().StoreDetail(ctx, organization, data)
			if err != nil {
				return ref, err
			}
			err = h.Repository.WriteTenant(ctx, tracker.OrganizationID(organization), corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.RegisterArchiveObject(ctx, artifactstore.ArchiveObject{
					OrganizationID: tracker.OrganizationID(organization),
					ID:             hubapi.NewID("arc"),
					Reference:      ref,
					CreatedAt:      clock(),
				})
				return err
			})
			return ref, err
		},
		ProviderWait: func(code, message string) error {
			return &hubapi.NativeError{Status: http.StatusServiceUnavailable, Code: code, Message: message}
		},
		SecretAAD: func(organization, project, kind string) []byte {
			return accessstore.SecretAAD(tracker.OrganizationID(organization), tracker.ProjectID(project), kind)
		},
		ResolveSpritesSecret: func(ctx context.Context, _ hubapi.NativeQueryer, scope hubscope.NativeScope) (hubscope.NativeScope, string, hubsecrets.Envelope, error) {
			var secret accessstore.Secret
			err := h.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				secret, err = r.AccessSecret(ctx, scope.Project, flySpritesToken)
				if errors.Is(err, corestore.ErrNotFound) && scope.Project != "" {
					secret, err = r.AccessSecret(ctx, "", flySpritesToken)
				}
				return err
			})
			if err != nil {
				return scope, "", hubsecrets.Envelope{}, err
			}
			resolved := scope
			resolved.Project = secret.ProjectID
			return resolved, secret.OrganizationSlug, secret.Envelope, nil
		},
		AuditSecretUse: func(_ context.Context, _ hubscope.NativeScope, _ int) error { return nil },
		MonthlySpriteAllowed: func(_ context.Context, _ hubscope.NativeScope, _ time.Time) (bool, error) {
			return true, nil
		},
		CheckMonthlyBudgetBilling: func(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error) {
			var decision budget.MonthlyDecision
			err := h.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
				input, err := readTestMonthlyBudgetInput(ctx, reader, scope, now)
				if err != nil {
					return err
				}
				input.Exposure, input.Admitted = exposure, admitted
				decision, err = billingstore.EvaluateMonthlyBudget(input)
				return err
			})
			return decision, err
		},
		CheckMonthlyBudgetTenant: func(ctx context.Context, scope hubscope.NativeScope, exposure budget.CostExposure, admitted bool, now time.Time) (budget.MonthlyDecision, error) {
			var decision budget.MonthlyDecision
			err := h.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
				input, err := readTestMonthlyBudgetInput(ctx, reader, scope, now)
				if err != nil {
					return err
				}
				input.Exposure, input.Admitted = exposure, admitted
				decision, err = billingstore.EvaluateMonthlyBudget(input)
				return err
			})
			return decision, err
		},
		MonthlyBudgetRetainsRunner: func(_ context.Context, _ hubscope.NativeScope, _ tracker.MachineID) (bool, error) {
			return false, nil
		},
		ReadBillingMonthlyBudgetInput:     readTestMonthlyBudgetInput,
		ReadPlacementSnapshot:             placement.ReadPlacementSnapshot,
		ReadOrganizationPlacementSnapshot: placement.ReadOrganizationPlacementSnapshot,
		ReadPlacementRunners:              placement.ReadPlacementRunners,
		ProjectRecordActor: func(scope hubscope.NativeScope) tenantstore.ProjectActor {
			actor := scope.Actor()
			return tenantstore.ProjectActor{CredentialID: scope.Credential.ID, PrincipalID: actor.PrincipalID}
		},
	})
}

func placementNativeFixture(t *testing.T, cfg hubfixture.Config) hubfixture.Native {
	t.Helper()
	if cfg.Clock == nil {
		now := time.Now().UTC().Truncate(time.Microsecond)
		cfg.Clock = func() time.Time { return now }
	}
	if cfg.RunDetails == nil {
		cfg.RunDetails = hubtest.NewDetails()
	}
	f := hubfixture.NewDefaultNative(t, cfg)
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), f.Project.ID)
		if err != nil {
			return err
		}
		project.Core.RequireDependencies = true
		_, err = w.UpdateProjectRecord(t.Context(), project)
		return err
	})
	f.Project.RequireDependencies = true
	return f
}

func placementFixtureScope(t *testing.T, f hubfixture.Native) hubscope.NativeScope {
	t.Helper()
	return hubscope.NativeScope{
		Organization: f.Project.OrganizationID,
		Project:      f.Project.ID,
		Credential: hubapi.APICredential{
			ID:    hubfixture.AdminCredentialID,
			Name:  "Hub admin",
			Scope: hubapi.APIScopeAdmin,
			Hash:  apikey.HashToken(hubfixture.AdminToken),
		},
	}
}

func placementFixtureWrite(t *testing.T, f hubfixture.Native, write func(tenantstore.Writer) error) {
	t.Helper()
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, write); err != nil {
		t.Fatal(err)
	}
}

func setPlacementFixture(t *testing.T, f hubfixture.Native, placement policy.Placement, ceiling int) hubscope.NativeScope {
	t.Helper()
	scope := placementFixtureScope(t, f)
	found := false
	if err := f.Hub.Repository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		_, err := r.(postgres.SpriteReader).SpritePool(t.Context())
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		found = err == nil
		return err
	}); err != nil {
		t.Fatal(err)
	}
	var bootstrap attachment.ArchiveReference
	if !found {
		ref, err := f.Hub.Config.RunDetails.StoreDetail(t.Context(), string(scope.Organization), []byte("true"))
		if err != nil {
			t.Fatal(err)
		}
		bootstrap = ref
	}
	bootstrapKey := bootstrap.Key
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		owner := w.(postgres.SpriteWriter)
		row, err := owner.SpritePool(t.Context())
		created := errors.Is(err, corestore.ErrNotFound)
		if created {
			if bootstrapKey == "" {
				return corestore.ErrRevisionConflict
			}
			row = postgres.SpritePool{OrganizationID: scope.Organization, IdleSeconds: 300, IsolationTier: isolation.NativeTrusted, ConfiguredBy: scope.Credential.ID, BootstrapObjectKey: new(bootstrapKey)}
		} else if err != nil {
			return err
		}
		expected := row.Revision
		row.MaxRunners, row.PlacementMode, row.TodoThreshold, row.OverflowSlots, row.MaxSpriteSlots = int32(ceiling), placement.Mode, int32(placement.TodoThreshold), int32(placement.OverflowSlots), int32(placement.MaxSpriteSlots)
		if created {
			if err := w.LockArchiveAccounting(t.Context()); err != nil {
				return err
			}
		}
		if _, err := owner.PutSpritePool(t.Context(), row, expected); err != nil {
			return err
		}
		if !created {
			return nil
		}
		object, err := w.RegisterArchiveObject(t.Context(), artifactstore.ArchiveObject{
			OrganizationID: scope.Organization,
			ID:             hubapi.NewID("arc"),
			Reference:      bootstrap,
			CreatedAt:      f.Hub.Config.Clock(),
		})
		if err != nil {
			return err
		}
		return w.AddArchiveOwner(t.Context(), artifactstore.ArchiveOwner{OrganizationID: scope.Organization, ArchiveID: object.ID, Kind: "sprite-pool", ID: string(scope.Organization), CreatedAt: f.Hub.Config.Clock()})
	})
	return scope
}

func setPlacementAllocationFixture(t *testing.T, f hubfixture.Native, desired int, revision tracker.Revision) projectops.ProjectSpriteAllocation {
	t.Helper()
	scope := placementFixtureScope(t, f)
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		_, err := w.(postgres.SpriteWriter).PutSpriteAllocation(t.Context(), postgres.SpriteAllocation{OrganizationID: scope.Organization, ProjectID: scope.Project, DesiredCount: int32(desired), RequestedAt: f.Hub.Config.Clock(), ConfiguredBy: scope.Credential.ID}, int64(revision))
		return err
	})
	result, err := testSpriteOps(f.Hub).ReadProjectSpriteAllocation(t.Context(), scope)
	if err != nil {
		t.Fatal(err)
	}
	return result
}

func placementFixtureRouting(t *testing.T, f hubfixture.Native, runner string, update func(*runnerstore.Identity)) {
	t.Helper()
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		row, err := w.RunnerIdentity(t.Context(), runner)
		if err != nil {
			return err
		}
		expected := row.Revision
		update(&row)
		return w.UpdateRunnerRouting(t.Context(), expected, row)
	})
}

func placementFixtureHeartbeat(t *testing.T, f hubfixture.Native, runner string, at time.Time) {
	t.Helper()
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		row, err := w.RunnerIdentity(t.Context(), runner)
		if err != nil {
			return err
		}
		row.LastHeartbeatAt = at
		return w.UpdateRunnerIdentity(t.Context(), row)
	})
}

func placementFixtureMember(t *testing.T, f hubfixture.Native, r hubfixture.Runner, name, state string) {
	t.Helper()
	now := f.Hub.Config.Clock()
	bootstrapLog := ""
	if state == "deleted" {
		bootstrapLog = "bootstrap failed"
	}
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.CreateRunnerSpriteMembership(t.Context(), runnerstore.SpriteMembership{OrganizationID: f.Project.OrganizationID, AllocationProjectID: f.Project.ID, Name: name, ProviderOrganization: "example-org", EnrollmentID: r.Enrollment.ID, State: state, BootstrapLog: bootstrapLog, IdleSince: now, CreatedAt: now})
	})
}

func placementFixtureDependency(t *testing.T, f hubfixture.Native, dependent, blocker tracker.NativeIssue) {
	t.Helper()
	response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/work-items/"+string(dependent.WorkItemID)+"/dependencies", f.Token, tracker.DependencyMutation{Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("dependency")}, ExpectedRevision: dependent.Revision, RelatedWorkItemID: blocker.WorkItemID, Operation: "add"})
	hubfixture.RequireStatus(t, response, http.StatusOK)
}

func placementFixtureState(t *testing.T, f hubfixture.Native, item tracker.NativeIssue, state string) tracker.NativeIssue {
	t.Helper()
	response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/work-items/"+string(item.WorkItemID)+"/workflow", f.Token, tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("workflow")}, ExpectedRevision: item.Revision, State: state, Reason: "user_requested"})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	hubfixture.Decode(t, response, &item)
	return item
}

func placementFixtureRunners(t *testing.T, f hubfixture.Native, scope hubscope.NativeScope) ([]hubrecords.PlacementRunner, error) {
	t.Helper()
	var rows []hubrecords.PlacementRunner
	err := f.Hub.Repository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		rows, err = testPlacementOps(f.Hub).ReadPlacementRunners(t.Context(), r, scope, f.Hub.Config.Clock())
		return err
	})
	return rows, err
}

func placementFixtureRunner(t *testing.T, f hubfixture.Native, name, account string, sprite bool, capacity int, models ...string) hubfixture.Runner {
	t.Helper()
	return placementFixtureRunnerWithScope(t, f, name, account, sprite, capacity, "projects", models...)
}

func placementFixtureRunnerWithScope(t *testing.T, f hubfixture.Native, name, account string, sprite bool, capacity int, scope string, models ...string) hubfixture.Runner {
	t.Helper()
	r := hubfixture.PrepareRunnerForScope(t, f, scope, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r.Redemption.Hostname, r.Redemption.Capacity = name, capacity
	if sprite {
		r.Redemption.SpriteName = name
	}
	r.Enroll(t)
	report := hubfixture.CapacityReport(f.Hub.Config.Clock())
	report.Models, report.MaxConcurrent, report.SharedAccountAlias = models, capacity, account
	hubfixture.PublishCapacity(t, f, r, report)
	placementFixtureWrite(t, f, func(w tenantstore.Writer) error {
		return w.UpdateRunnerCapacityConfig(t.Context(), r.Binding.RunnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: capacity, ClientLimit: capacity, RuntimeLimit: capacity, Manageable: true, ObservedAt: f.Hub.Config.Clock()})
	})
	return r
}

func readRunnerRoutingHTTP(t *testing.T, f hubfixture.Native, runnerID string) runnerauth.Runner {
	t.Helper()
	response := hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, hubfixture.OrganizationBase(f.Project.OrganizationID)+"/runners/"+runnerID+"/routing", hubfixture.AdminToken, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var view runnerauth.Runner
	hubfixture.Decode(t, response, &view)
	return view
}

func updateRunnerHostHTTP(t *testing.T, f hubfixture.Native, machineID tracker.MachineID, change runnerauth.HostChange) {
	t.Helper()
	response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPut, hubfixture.OrganizationBase(f.Project.OrganizationID)+"/machines/"+string(machineID)+"/routing", hubfixture.AdminToken, change)
	hubfixture.RequireStatus(t, response, http.StatusOK)
}

func changeTestSource(t *testing.T, input *tracker.ChangeVersionInput) []byte {
	t.Helper()
	directory := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		command := exec.CommandContext(t.Context(), "git", append([]string{"-C", directory, "-c", "user.name=Source Fixture", "-c", "user.email=source@example.invalid", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, args...)...)
		output, err := command.CombinedOutput()
		if err != nil {
			t.Fatalf("source fixture git %v: %s: %v", args, output, err)
		}
		return string(output)
	}
	git("init", "-b", "main", "--object-format=sha1", "--template=")
	path := filepath.Join(directory, "source.txt")
	if err := os.WriteFile(path, []byte("base source\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "source.txt")
	git("commit", "-m", "base")
	base := strings.TrimSpace(git("rev-parse", "HEAD"))
	if err := os.WriteFile(path, []byte(input.HeadSHA+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	git("add", "source.txt")
	git("commit", "--allow-empty", "-m", "reviewed source")
	head := strings.TrimSpace(git("rev-parse", "HEAD"))
	bundlePath := filepath.Join(directory, "source.bundle")
	git("bundle", "create", bundlePath, "HEAD", "^"+base)
	bundle, err := os.ReadFile(bundlePath)
	if err != nil {
		t.Fatal(err)
	}
	diff := git("diff", "--raw", "--no-abbrev", "--no-renames", "--no-ext-diff", "--no-textconv", "-z", base, head, "--")
	input.BaseSHA, input.HeadSHA, input.MergeBaseSHA = base, head, base
	input.Source = &tracker.ChangeSource{
		Format:       "git-bundle",
		BaseSHA:      base,
		HeadSHA:      head,
		BundleSHA256: tracker.ChangeSourceDigest(bundle),
		DiffSHA256:   tracker.ChangeSourceDigest([]byte(diff)),
		Bytes:        int64(len(bundle)),
	}
	return bytes.Clone(bundle)
}
