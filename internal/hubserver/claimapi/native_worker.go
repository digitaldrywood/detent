package claimapi

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/skills"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

type HTTPDeps struct {
	Repository        tenantstore.Repository
	Now               func() time.Time
	HTTPError         func(echo.Context, error, ...any) error
	InvalidRequest    func(echo.Context, error) error
	AuthorizeAccess   func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error
	NotifyDispatch    func(tracker.OrganizationID)
	NotifyDispatchKey func(string)
	TTL               func(seconds int64) (time.Duration, error)
	Claim             func(ctx context.Context, scope hubscope.NativeScope, request tracker.NativeClaim, ttl time.Duration) (leasestore.Lease, error)
	PreviewCandidates func(ctx context.Context, scope hubscope.NativeScope, request tracker.NativeCapacityPreview, now time.Time) ([]byte, error)
	ListOutages       func(ctx context.Context, scope hubscope.NativeScope) (tracker.ProviderOutageList, error)
	MutateOutage      func(ctx context.Context, scope hubscope.NativeScope, mutation tracker.ProviderOutageMutation) (tracker.ProviderOutageMutationResponse, error)
	RespondLease      func(c echo.Context, scope hubscope.NativeScope, leaseID string) error
	RenewLease        func(c echo.Context) error
	ReleaseLease      func(c echo.Context) error
	ApplyUsage        func(ctx context.Context, writer billingstore.Writer, now time.Time, receiptID string, completion, heartbeat bool) error
	ReadClaimState    func(ctx context.Context, scope hubscope.NativeScope, snapshot *runnerauth.RoutingSnapshot) error
	ValidateCheckout  func(scope hubscope.NativeScope, report *string) error
}

func (d HTTPDeps) ClaimNativeIssue(c echo.Context) error {
	ctx := c.Request().Context()
	var request tracker.NativeClaim
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return d.InvalidRequest(c, err)
	}
	if err := ValidateProviderCandidates(request.ProviderCandidates); err != nil {
		return d.HTTPError(c, err)
	}
	if request.LandingCapacity < 0 {
		return d.HTTPError(c, hubapi.NativePublicInvalid("Landing capacity must be non-negative"))
	}
	if request.ProtocolMajor != tracker.NativeProtocolMajor || !slices.Contains(request.Capabilities, "scoped_collaboration") || !slices.Contains(request.Capabilities, "native_issues") {
		return d.HTTPError(c, hubapi.NativePublicInvalid("Native protocol and required collaboration capabilities must be negotiated"))
	}
	for _, capability := range request.Capabilities {
		if !slices.Contains([]string{"native_issues", "scoped_collaboration", "revision_conflicts", "idempotent_mutations", tracker.NativeExecutionCapability, tracker.NativeProviderCapacityCapability, tracker.NativeWorkspaceCapability, tracker.NativeLandingCapacityCapability}, capability) {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Unknown required capability"))
		}
	}
	if len(request.SessionID) > 128 {
		return d.HTTPError(c, hubapi.NativePublicInvalid("Session ID is too long"))
	}
	ttl, err := d.TTL(request.TTLSeconds)
	if err != nil {
		return d.HTTPError(c, hubapi.NativePublicInvalid("Lease TTL is invalid"))
	}
	scope := hubscope.NativeRequestScope(c)
	if request.WorkItemID == "" && len(request.ProviderCandidates) == 1 {
		request.WorkItemID = request.ProviderCandidates[0].WorkItemID
	}
	lease, err := d.Claim(ctx, scope, request, ttl)
	if err != nil {
		return d.HTTPError(c, err)
	}
	return d.RespondLease(c, scope, lease.LeaseID)
}

func (d HTTPDeps) RenewNativeLease(c echo.Context) error {
	return d.RenewLease(c)
}

func (d HTTPDeps) ReleaseNativeLease(c echo.Context) error {
	return d.ReleaseLease(c)
}

func (d HTTPDeps) RegisterNativeMachine(c echo.Context) error {
	var request struct {
		BackendIsolation isolation.Report          `json:"backend_isolation,omitempty"`
		ID               tracker.MachineID         `json:"id"`
		Hostname         string                    `json:"hostname"`
		DisplayName      string                    `json:"display_name"`
		Capacity         int                       `json:"capacity"`
		Version          string                    `json:"version"`
		OS               string                    `json:"os,omitempty"`
		Architecture     string                    `json:"architecture,omitempty"`
		ProviderReports  []providercapacity.Report `json:"provider_reports,omitempty"`
		// WorkspaceCapabilities and WorkspaceIsolation are what this runner
		// can serve for a workspace session, reported beside the provider
		// reports. A runner that never reports them
		// serves no surface and is never handed a workspace item.
		WorkspaceCapabilities *workspacesession.Capabilities `json:"workspace_capabilities,omitempty"`
		WorkspaceIsolation    string                         `json:"workspace_isolation,omitempty"`
		Skills                *[]skills.ProviderSkill        `json:"skills,omitempty"`
		CheckoutRepository    *string                        `json:"checkout_repository,omitempty"`
	}
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return d.InvalidRequest(c, err)
	}
	if strings.TrimSpace(string(request.ID)) == "" || len(request.ID) > 128 || strings.TrimSpace(request.Hostname) == "" || len(request.Hostname) > 200 || strings.TrimSpace(request.Version) == "" || len(request.Version) > 100 || request.Capacity < 0 || !runnerfleet.ValidRunnerPlatform(request.OS, request.Architecture) {
		return d.HTTPError(c, hubapi.NativePublicInvalid("Machine identity, hostname, version, and nonnegative capacity are required"))
	}
	scope := hubscope.NativeRequestScope(c)
	if scope.Credential.Runner.RunnerID != "" && request.ID != scope.Credential.Runner.MachineID {
		return d.HTTPError(c, hubapi.NativeNotFound())
	}
	if !workspacesession.ValidIsolation(request.WorkspaceIsolation) {
		return d.HTTPError(c, hubapi.NativePublicInvalid("Workspace isolation must be sandbox, container or user"))
	}
	if d.Repository == nil {
		return d.HTTPError(c, hubapi.NativeRunEventStorageUnavailable())
	}
	if scope.Credential.Runner.RunnerID == "" {
		name, valid := runnerauth.NormalizeDisplayNameForHost(request.DisplayName, request.Hostname)
		if !valid {
			return d.HTTPError(c, hubapi.NativePublicInvalid(runnerauth.InvalidDisplayName))
		}
		request.DisplayName = name
		if request.WorkspaceCapabilities != nil {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Workspace capabilities require an enrolled runner"))
		}
		if len(request.ProviderReports) != 0 {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Provider reports require an enrolled runner"))
		}
		if request.Skills != nil {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Skill reports require an enrolled runner"))
		}
		if request.CheckoutRepository != nil && *request.CheckoutRepository != "" {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Checkout reports require an enrolled runner"))
		}
	}
	if err := runnerfleet.ValidateProviderReports(request.ProviderReports); err != nil {
		return d.HTTPError(c, err)
	}
	if err := request.BackendIsolation.Validate(); err != nil {
		return d.HTTPError(c, hubapi.NativeInvalid(err.Error()))
	}
	if request.Skills != nil {
		if len(*request.Skills) > runnerstore.MaxProjectSkills {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Runner skill report exceeds its item limit"))
		}
		for _, skill := range *request.Skills {
			if !skills.ValidProviderSkill(skill) {
				return d.HTTPError(c, hubapi.NativePublicInvalid("Invalid runner skill metadata"))
			}
		}
	}
	if scope.Credential.Runner.RunnerID != "" {
		if err := d.ValidateCheckout(scope, request.CheckoutRepository); err != nil {
			return d.HTTPError(c, err)
		}
	}
	ctx := c.Request().Context()
	var snapshot runnerauth.RoutingSnapshot
	dispatchChanged := false
	err := d.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		dispatchChanged = false
		credential := scope.Credential
		if credential.Runner.RunnerID == "" {
			if err := d.AuthorizeAccess(ctx, w, scope, true); err != nil {
				return err
			}
			owner, ok := w.(leasestore.MachineRegistrationWriter)
			if !ok {
				return hubapi.NativeRunEventStorageUnavailable()
			}
			return owner.RegisterOwnedMachine(ctx, leasestore.Machine{OrganizationID: scope.Organization, ID: string(request.ID), Hostname: request.Hostname, DisplayName: request.DisplayName, Capacity: int64(request.Capacity), Version: request.Version}, credential.ID)
		}
		identity, err := w.RunnerIdentityByCredential(ctx, credential.ID)
		if err != nil {
			return err
		}
		if err := d.AuthorizeAccess(ctx, w, scope, true); err != nil {
			return err
		}
		current, err := w.AccessCredential(ctx, credential.ID)
		if err != nil {
			return err
		}
		now := d.Now().UTC()
		if !runnerfleet.RunnerIdentityMatchesHeldLease(identity, scope.Organization, credential.Runner.RunnerID, credential.ID, request.ID, now) || current.Scope != string(hubapi.APIScopeWorker) || current.Kind != "service" || !current.Valid(credential.Hash, now) || !slices.Contains(identity.Operations, runnerauth.Heartbeat) {
			return hubscope.RunnerUnauthorized()
		}
		allowed, err := w.RunnerProjectAuthorized(ctx, identity.RunnerID, scope.Project, now)
		if err != nil {
			return err
		}
		if !allowed {
			return hubapi.NativeNotFound()
		}
		wasStale := identity.LastHeartbeatAt.IsZero() || !now.Before(identity.LastHeartbeatAt.Add(runnerauth.HeartbeatTimeout))
		if wasStale || identity.ReportedCapacity != int64(request.Capacity) || identity.OS != request.OS || identity.Architecture != request.Architecture {
			dispatchChanged = true
		}
		identity.ReportedCapacity, identity.OS, identity.Architecture = int64(request.Capacity), request.OS, request.Architecture
		if now.After(identity.LastHeartbeatAt) {
			identity.LastHeartbeatAt = now
		}
		if err := w.UpdateRunnerIdentity(ctx, identity); err != nil {
			return err
		}
		machine, err := w.LockMachine(ctx, string(request.ID))
		if err != nil {
			return err
		}
		if machine.Version != request.Version {
			dispatchChanged = true
		}
		machine.Version = request.Version
		if err := w.HeartbeatMachine(ctx, machine, now); err != nil {
			return err
		}
		if !dispatchChanged {
			previousIsolation, err := w.RunnerBackendIsolation(ctx, identity.RunnerID)
			if err != nil {
				return err
			}
			if !reflect.DeepEqual(previousIsolation, request.BackendIsolation) {
				dispatchChanged = true
			}
		}
		if err := w.ReplaceRunnerBackendIsolation(ctx, identity.RunnerID, request.BackendIsolation); err != nil {
			return err
		}
		if request.WorkspaceCapabilities != nil {
			if !dispatchChanged {
				prevCaps, prevIso, err := w.RunnerWorkspaceReport(ctx, identity.RunnerID)
				if errors.Is(err, corestore.ErrNotFound) {
					dispatchChanged = true
				} else if err != nil {
					return err
				} else if !reflect.DeepEqual(prevCaps, *request.WorkspaceCapabilities) || prevIso != request.WorkspaceIsolation {
					dispatchChanged = true
				}
			}
			if err := w.ReplaceRunnerWorkspaceReport(ctx, identity.RunnerID, *request.WorkspaceCapabilities, request.WorkspaceIsolation); err != nil {
				return err
			}
		}
		if request.Skills != nil {
			if !dispatchChanged {
				prevSkills, _, err := w.RunnerProjectSkills(ctx, scope.Project, identity.RunnerID, now, runnerstore.MaxProjectSkills)
				if errors.Is(err, corestore.ErrNotFound) {
					if len(*request.Skills) > 0 {
						dispatchChanged = true
					}
				} else if err != nil {
					return err
				} else if !projectSkillsEqual(prevSkills, *request.Skills) {
					dispatchChanged = true
				}
			}
			if err := w.ReplaceRunnerProjectSkills(ctx, identity.RunnerID, scope.Project, *request.Skills, now); err != nil {
				return err
			}
		}
		if request.CheckoutRepository != nil {
			if !dispatchChanged {
				prevCheckout, err := w.RunnerCheckoutReport(ctx, identity.RunnerID, scope.Project)
				if errors.Is(err, corestore.ErrNotFound) {
					dispatchChanged = true
				} else if err != nil {
					return err
				} else if prevCheckout.Repository != *request.CheckoutRepository {
					dispatchChanged = true
				}
			}
			if err := w.ReplaceRunnerCheckoutReport(ctx, runnerstore.CheckoutReport{OrganizationID: scope.Organization, RunnerID: identity.RunnerID, ProjectID: scope.Project, Repository: *request.CheckoutRepository, ReportedAt: now}); err != nil {
				return err
			}
		}
		previous, err := w.RunnerProviderReports(ctx, identity.RunnerID)
		if err != nil {
			return err
		}
		merged := runnerfleet.MergeRunnerProviderReports(previous, request.ProviderReports, now)
		if !dispatchChanged && !providerReportsDispatchEqual(previous, merged, now) {
			dispatchChanged = true
		}
		if err := w.ReplaceRunnerProviderReports(ctx, identity.RunnerID, merged); err != nil {
			return err
		}
		snapshot.RunnerID = identity.RunnerID
		active, err := w.RunnerHasActiveLease(ctx, identity.RunnerID, now)
		if err != nil {
			return err
		}
		return d.ApplyUsage(ctx, w, now, hubapi.NewID("runner_registration"), active, false)
	})
	if err != nil {
		return d.HTTPError(c, hubapi.ProjectRecordError(err))
	}
	if scope.Credential.Runner.RunnerID == "" {
		return c.JSON(http.StatusOK, request)
	}
	if err := d.ReadClaimState(ctx, scope, &snapshot); err != nil {
		return d.HTTPError(c, hubapi.ProjectRecordError(err))
	}
	if dispatchChanged {
		if d.NotifyDispatchKey != nil {
			d.NotifyDispatchKey(RunnerDispatchNotificationKey(scope.Organization, snapshot.RunnerID))
		} else if d.NotifyDispatch != nil {
			d.NotifyDispatch(scope.Organization)
		}
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, snapshot)
}

func projectSkillsEqual(previous []runnerstore.ProjectSkill, incoming []skills.ProviderSkill) bool {
	if len(previous) != len(incoming) {
		return false
	}
	for i := range previous {
		if previous[i].Skill != incoming[i] {
			return false
		}
	}
	return true
}

func providerReportsDispatchEqual(left, right []providercapacity.Report, now time.Time) bool {
	if len(left) != len(right) {
		return false
	}
	for i := range left {
		a, b := left[i], right[i]
		if a.State(now) != b.State(now) {
			return false
		}
		a.ObservedAt, b.ObservedAt = time.Time{}, time.Time{}
		if !reflect.DeepEqual(a, b) {
			return false
		}
	}
	return true
}
