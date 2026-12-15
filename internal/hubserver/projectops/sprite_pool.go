package projectops

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

type SpritePoolCommand struct {
	tracker.Mutation
	sprites.PoolSettings
	Bootstrap          *string `json:"bootstrap"`
	IsolationTier      *string `json:"isolation_tier"`
	ShareIdleCapacity  *bool   `json:"share_idle_capacity"`
	TemplateSprite     *string `json:"template_sprite"`
	SourceCheckpointID *string `json:"source_checkpoint_id"`
}

type SpritePoolMember struct {
	Name                   string            `json:"name"`
	Organization           string            `json:"organization,omitempty"`
	AllocationProjectID    tracker.ProjectID `json:"allocation_project_id,omitempty"`
	State                  string            `json:"state"`
	BootstrapLog           string            `json:"bootstrap_log"`
	RunnerID               string            `json:"runner_id"`
	IdleSince              time.Time         `json:"idle_since"`
	Status                 string            `json:"status,omitempty"`
	WaitingFor             []SpriteLoginStep `json:"waiting_for,omitempty"`
	SigningKeyAccount      string            `json:"signing_key_account,omitempty"`
	SigningKeyState        string            `json:"signing_key_state,omitempty"`
	SigningKeyCleanupError string            `json:"signing_key_cleanup_error,omitempty"`
	SigningKeyUpdatedAt    *time.Time        `json:"-"`
	EnrollmentID           string            `json:"-"`
}

type SpriteLoginStep struct {
	Check   string `json:"check"`
	Command string `json:"command"`
}

type SpritePoolView struct {
	sprites.PoolSettings
	IsolationTierUnavailableReason string                        `json:"isolation_tier_unavailable_reason,omitempty"`
	Members                        []SpritePoolMember            `json:"members"`
	Decision                       *hubrecords.PlacementDecision `json:"placement_decision,omitempty"`
	RunnerSetupDeclared            *bool                         `json:"runner_setup_declared"`
}

func (s *SpriteService) RegisterSpritePoolRoutes(e *echo.Echo) {
	read := s.deps.API.RequireNativeScope(hubapi.APIScopeOperator, hubapi.APIScopeAdmin)
	e.GET(hubapi.NativeBase+"/sprite-pool", s.GetSpritePool, read)
	e.PUT(hubapi.NativeBase+"/sprite-pool", s.SetSpritePool, read)
	e.GET(hubapi.NativeBase+"/sprite-pool/allocation", s.getProjectSpriteAllocation, read)
	e.PUT(hubapi.NativeBase+"/sprite-pool/allocation", s.setProjectSpriteAllocation, read)
	e.GET(hubapi.NativeBase+"/sprite-pool/metrics", s.getProjectSpriteMetrics, read)
}

func (s *SpriteService) GetSpritePool(c echo.Context) error {
	view, err := s.SpritePoolResponse(c.Request().Context(), hubscope.NativeRequestScope(c))
	if err != nil {
		return s.deps.API.NativeAPIError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, view)
}

func (s *SpriteService) SpritePoolResponse(ctx context.Context, scope hubscope.NativeScope) (SpritePoolView, error) {
	view, err := s.ReadSpritePool(ctx, scope)
	if err != nil {
		return view, err
	}
	decision, err := s.deps.Placement.ReadOrganizationPlacementSnapshot(ctx, scope, s.deps.Clock())
	if err != nil {
		return view, err
	}
	view.Decision = &decision.PlacementDecision
	if err := s.DescribeSpritePoolMembers(ctx, scope, view.Members); err != nil {
		return view, err
	}
	if scope.Project != "" {
		view.RunnerSetupDeclared, err = s.deps.Runtime.ProjectRunnerSetupDeclaration(ctx, scope)
	}
	return view, err
}

func (s *SpriteService) ReadSpritePool(ctx context.Context, scope hubscope.NativeScope) (SpritePoolView, error) {
	view, _, err := s.readSpritePoolRecord(ctx, scope, true)
	return view, err
}

func (s *SpriteService) SetSpritePool(c echo.Context) error {
	scope := hubscope.NativeRequestScope(c)
	if !hubscope.CanManageProjectSecrets(scope.Credential) {
		return s.deps.API.RefusedAPIError(c, http.StatusForbidden, "forbidden", "Sprite pool settings require owner or admin access", hubapi.APIErrorResponse{Code: "forbidden", Message: "Sprite pool settings require owner or admin access"})
	}
	var input SpritePoolCommand
	if err := hubapi.DecodeAPIJSON(c, &input); err != nil {
		return s.deps.API.InvalidAPIRequest(c, err)
	}
	view, err := s.SetSpritePoolCommand(c.Request().Context(), scope, input)
	if err != nil {
		return s.deps.API.NativeAPIError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, view)
}

func (s *SpriteService) SetSpritePoolCommand(ctx context.Context, scope hubscope.NativeScope, input SpritePoolCommand) (SpritePoolView, error) {
	if input.ShareIdleCapacity != nil || input.IdempotencyKey != "" {
		if err := s.executeSpritePoolCommand(ctx, scope, input); err != nil {
			return SpritePoolView{}, err
		}
		s.deps.Runtime.StartSpritePoolForQueue(ctx, scope)
		return s.SpritePoolResponse(ctx, scope)
	}
	settings := input.PoolSettings
	view, err := s.ReadSpritePool(ctx, scope)
	if err != nil {
		return view, err
	}
	settings.IsolationTier = view.IsolationTier
	settings.ShareIdleCapacity = view.ShareIdleCapacity
	if input.Bootstrap != nil {
		settings.Bootstrap = *input.Bootstrap
	} else {
		settings.Bootstrap = view.Bootstrap
	}
	applyTemplateOverrides(&settings, view.PoolSettings, input.TemplateSprite, input.SourceCheckpointID)
	if err := s.UpdateSpritePool(ctx, scope, settings, input.IsolationTier); err != nil {
		return view, err
	}
	s.deps.Runtime.StartSpritePoolForQueue(ctx, scope)
	return s.SpritePoolResponse(ctx, scope)
}

func applyTemplateOverrides(settings *sprites.PoolSettings, current sprites.PoolSettings, templateSprite, sourceCheckpointID *string) {
	settings.TemplateSprite = current.TemplateSprite
	settings.SourceCheckpointID = current.SourceCheckpointID
	if templateSprite != nil {
		settings.TemplateSprite = *templateSprite
		if *templateSprite == "" && sourceCheckpointID == nil {
			settings.SourceCheckpointID = ""
		}
	}
	if sourceCheckpointID != nil {
		settings.SourceCheckpointID = *sourceCheckpointID
	}
}

func (s *SpriteService) executeSpritePoolCommand(ctx context.Context, scope hubscope.NativeScope, command SpritePoolCommand) error {
	return s.ExecuteSpritePoolSettingsCommand(ctx, scope, command.Mutation, command, func(current sprites.PoolSettings) (sprites.PoolSettings, *string, error) {
		settings := command.PoolSettings
		settings.Bootstrap, settings.IsolationTier, settings.ShareIdleCapacity = current.Bootstrap, current.IsolationTier, current.ShareIdleCapacity
		if command.Bootstrap != nil {
			settings.Bootstrap = *command.Bootstrap
		}
		if command.ShareIdleCapacity != nil {
			settings.ShareIdleCapacity = *command.ShareIdleCapacity
		}
		applyTemplateOverrides(&settings, current, command.TemplateSprite, command.SourceCheckpointID)
		return settings, command.IsolationTier, nil
	})
}

func (s *SpriteService) ExecuteSpritePoolSettingsCommand(ctx context.Context, scope hubscope.NativeScope, command tracker.Mutation, input any, resolve func(sprites.PoolSettings) (sprites.PoolSettings, *string, error)) error {
	scope.Project = ""
	scope.RequireHostedAdmin = true
	if s.deps.Repository == nil || s.deps.AccessRepository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	if err := s.deps.Auth.RecheckProjectRecordMutation(ctx, scope); err != nil {
		return err
	}
	keyed := input != nil
	var hash string
	var err error
	if keyed {
		if strings.TrimSpace(command.IdempotencyKey) == "" || len(command.IdempotencyKey) > 128 {
			return hubapi.NativePublicInvalid("An idempotency key of at most 128 bytes is required")
		}
		hash, err = hubapi.CommandHash(input)
		if err != nil {
			return err
		}
		_, found, err := s.spritePoolCommandReceipt(ctx, scope, "set_sprite_pool", command.IdempotencyKey, hash)
		if err != nil || found {
			return err
		}
	}
	current, row, err := s.readSpritePoolRecord(ctx, scope, false)
	if err != nil {
		return err
	}
	settings, tier, err := resolve(current.PoolSettings)
	if err != nil {
		return err
	}
	if err := hubapi.FromFeatureError(sprites.ValidatePoolAccess(tier)); err != nil {
		return err
	}
	if tier != nil {
		settings.IsolationTier = *tier
	}
	if !hubscope.CanManageProjectSecrets(scope.Credential) {
		return spritePoolInvalid("Sprite pool settings require owner or admin access")
	}
	if err := hubapi.FromFeatureError(sprites.ValidatePoolSettings(&settings)); err != nil {
		return err
	}
	if settings.MaxRunners > 0 && (s.deps.SecretKeys == nil || !s.deps.HostedEnabled) {
		return spritePoolInvalid("Sprite pools require hosted configuration and the project secret store")
	}
	if settings.MaxRunners > 100 {
		return spritePoolInvalid("Sprite pools support at most 100 runners")
	}
	if settings.Placement != nil && (int64(settings.Placement.TodoThreshold) > 2147483647 || int64(settings.Placement.OverflowSlots) > 2147483647 || int64(settings.Placement.MaxSpriteSlots) > 2147483647) {
		return spritePoolInvalid("Sprite placement values exceed the supported integer range")
	}
	if settings.Revision != row.Revision {
		return hubapi.NativeConflict(tracker.Revision(row.Revision))
	}
	ctx = s.deps.Runtime.ContentContext(ctx)
	var bootstrap attachment.ArchiveReference
	bootstrapChanged := settings.Bootstrap != current.Bootstrap
	if bootstrapChanged && settings.Bootstrap != "" {
		bootstrap, err = s.deps.Runtime.PrepareChangeContent(ctx, string(scope.Organization), []byte(settings.Bootstrap))
		if err != nil {
			return err
		}
	}
	var receipt eventstore.Receipt
	if keyed {
		receipt, err = eventstore.NewContent(s.deps.Runtime.RunDetailStore()).PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: scope.Organization, ActorID: scope.Credential.ID, Operation: "set_sprite_pool", CommandKey: command.IdempotencyKey, RequestHash: hash}, []byte("true"))
		if err != nil {
			return err
		}
	}
	oldBootstrapKey := row.BootstrapObjectKey
	row.OrganizationID = scope.Organization
	row.MinRunners, row.MaxRunners, row.IdleSeconds = int32(settings.MinRunners), int32(settings.MaxRunners), int32(settings.IdleSeconds)
	row.IsolationTier, row.ShareIdleCapacity = settings.IsolationTier, settings.ShareIdleCapacity
	row.TemplateSprite, row.SourceCheckpointID = settings.TemplateSprite, settings.SourceCheckpointID
	row.ConfiguredBy = scope.Credential.ID
	if scope.Credential.HostedPrincipal != "" {
		row.ConfiguredBy = scope.Credential.HostedPrincipal
	}
	if settings.Placement != nil {
		placement := settings.Placement.Resolved()
		row.PlacementMode, row.TodoThreshold, row.OverflowSlots, row.MaxSpriteSlots = placement.Mode, int32(placement.TodoThreshold), int32(placement.OverflowSlots), int32(placement.MaxSpriteSlots)
	}
	if bootstrapChanged {
		row.BootstrapObjectKey = nil
		if bootstrap.Key != "" {
			row.BootstrapObjectKey = new(bootstrap.Key)
		}
	}
	var replay *eventstore.Receipt
	err = s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		if err := s.deps.Auth.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		if keyed {
			previous, err := w.Receipt(ctx, scope.Credential.ID, "set_sprite_pool", command.IdempotencyKey)
			if err == nil {
				if previous.RequestHash != hash {
					return hubapi.NativeConflict(0)
				}
				replay = &previous
				return nil
			}
			if !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
		}
		owner, ok := w.(postgres.SpriteWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if keyed {
			now := s.deps.Clock()
			if err := hubapi.FromFeatureError(s.deps.Auth.RequireFeatureRecord(ctx, w, "collaboration", now)); err != nil {
				return err
			}
			usageID := "sprite-pool/" + artifact.Digest([]byte(scope.Credential.ID+"\x00set_sprite_pool\x00"+command.IdempotencyKey))
			if err := s.deps.Runtime.ApplyRunnerTenantUsage(ctx, w, now, usageID, false, false); err != nil {
				return err
			}
		}
		if keyed || bootstrapChanged {
			if err := w.LockArchiveAccounting(ctx); err != nil {
				return err
			}
		}
		if _, err := owner.PutSpritePool(ctx, row, settings.Revision); err != nil {
			return err
		}
		if bootstrapChanged {
			if bootstrap.Key != "" {
				object, err := w.ArchiveObjectByReference(ctx, bootstrap)
				if err != nil {
					return err
				}
				if err := w.AddArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: scope.Organization, ArchiveID: object.ID, Kind: "sprite-pool", ID: string(scope.Organization), CreatedAt: s.deps.Clock()}); err != nil {
					return err
				}
			}
			if oldBootstrapKey != nil {
				archives, ok := w.(hubrecords.AttemptArchiveReader)
				if !ok {
					return hubapi.NativeWorkItemStorageUnavailable()
				}
				object, err := archives.ArchiveObjectByKey(ctx, *oldBootstrapKey)
				if err != nil {
					return err
				}
				if err := w.RemoveArchiveOwner(ctx, artifactstore.ArchiveOwner{OrganizationID: scope.Organization, ArchiveID: object.ID, Kind: "sprite-pool", ID: string(scope.Organization)}); err != nil {
					return err
				}
			}
		}
		if keyed {
			if scope.Credential.Hosted != nil {
				audit := s.deps.Auth.ProjectRecordActor(scope).Audit
				audit.Event, audit.Route, audit.Status = "action", "set_sprite_pool", http.StatusOK
				audit.RecordedAt = s.deps.Clock()
				audit.RecordedAtNS = audit.RecordedAt.UnixNano()
				if _, err := w.RecordAccessAudit(ctx, audit); err != nil {
					return err
				}
			}
			_, err := w.PutReceipt(ctx, receipt)
			return err
		}
		return nil
	})
	if replay != nil && err == nil {
		_, err = eventstore.NewContent(s.deps.Runtime.RunDetailStore()).Receipt(ctx, *replay)
		return err
	}
	if err != nil && keyed {
		_, found, readErr := s.spritePoolCommandReceipt(ctx, scope, "set_sprite_pool", command.IdempotencyKey, hash)
		if readErr != nil {
			return readErr
		}
		if found {
			return nil
		}
	}
	if errors.Is(err, corestore.ErrRevisionConflict) {
		fresh, _, readErr := s.readSpritePoolRecord(ctx, scope, false)
		if readErr != nil {
			return readErr
		}
		return hubapi.NativeConflict(tracker.Revision(fresh.Revision))
	}
	return hubapi.ProjectRecordError(err)
}

func (s *SpriteService) UpdateSpritePool(ctx context.Context, scope hubscope.NativeScope, settings sprites.PoolSettings, tier *string) error {
	return s.ExecuteSpritePoolSettingsCommand(ctx, scope, tracker.Mutation{}, nil, func(sprites.PoolSettings) (sprites.PoolSettings, *string, error) { return settings, tier, nil })
}

func (s *SpriteService) SpritePoolSnapshot(ctx context.Context, scope hubscope.NativeScope, view SpritePoolView) (sprites.ScaleInput, []SpritePoolMember, error) {
	allocation, err := s.readSpriteAllocationController(ctx, scope)
	if err != nil {
		return sprites.ScaleInput{}, nil, err
	}
	if !allocation.Managed {
		scope.Project = ""
	}
	input := sprites.ScaleInput{Floor: view.MinRunners, Ceiling: view.MaxRunners}
	now := s.deps.Clock()
	placement, err := s.deps.Placement.ReadOrganizationPlacementSnapshot(ctx, scope, now)
	if err != nil {
		return input, nil, err
	}
	input.Depth, input.Free, input.Pending = placement.SpriteTarget, placement.SpriteFree, placement.Pending
	input.CreateLimit = placement.ProviderFree
	allowed, err := s.deps.Budget.MonthlySpriteAllowed(ctx, scope, now)
	if err != nil {
		return input, nil, err
	}
	decision, err := s.deps.Budget.CheckMonthlyBudgetBilling(ctx, scope, budget.CostExposure{SpriteInfrastructure: true}, false, now)
	if err != nil {
		return input, nil, err
	}
	if !decision.Allowed {
		input.CreateLimit = new(placement.Provisionable)
	}
	if !allowed {
		input.CreateLimit = new(0)
	}
	if placement.Policy.Mode == "local_first" {
		input.Floor = min(input.Floor, placement.Policy.OverflowSlots)
	}
	if scope.Project != "" {
		allocation, err := s.readSpriteAllocationController(ctx, scope)
		if err != nil {
			return input, nil, err
		}
		input.Depth, input.Free, input.Pending = 0, 0, 0
		input.Floor, input.Ceiling = allocation.DesiredCount, allocation.DesiredCount
	}
	otherMembers := 0
	for _, member := range view.Members {
		if member.AllocationProjectID != scope.Project && member.State != "deleted" && member.State != "deleting" {
			otherMembers++
		}
	}
	input.Ceiling = min(input.Ceiling, max(view.MaxRunners-otherMembers, 0))
	input.Floor = min(input.Floor, input.Ceiling)
	remoteCheckDemand, err := s.hasRemoteCheckDemand(ctx, scope, now)
	if err != nil {
		return input, nil, err
	}
	var remoteCheckRunners map[string]bool
	if remoteCheckDemand {
		var enrolledRunnerIDs []string
		for _, member := range view.Members {
			if member.State == "enrolled" && member.RunnerID != "" && member.AllocationProjectID == scope.Project {
				enrolledRunnerIDs = append(enrolledRunnerIDs, member.RunnerID)
			}
		}
		remoteCheckRunners, err = s.remoteCheckServingRunners(ctx, scope.Organization, enrolledRunnerIDs)
		if err != nil {
			return input, nil, err
		}
	}
	idle := []SpritePoolMember{}
	retirement := map[string]int{}
	for _, member := range view.Members {
		if member.State == "deleted" || member.State == "deleting" || member.AllocationProjectID != scope.Project {
			continue
		}
		if member.State == "bootstrapping" {
			if scope.Project == "" {
				input.Count++
			}
			continue
		}
		input.Count++
		if member.RunnerID == "" {
			if scope.Project != "" {
				idle = append(idle, member)
			}
			continue
		}
		runner, retained, err := s.spritePoolMemberRetention(ctx, scope, member.RunnerID)
		if err != nil {
			return input, nil, err
		}
		remoteCheckRetained := remoteCheckDemand && (runnerauth.HasCheckWorkerTag(runner.Tags) || remoteCheckRunners[member.RunnerID])
		if runner.HostUsed > 0 || retained || remoteCheckRetained {
			err := s.updateSpritePoolMember(ctx, scope, member.Name, func(current *runnerstore.SpriteMembership) error {
				if current.EnrollmentID != member.EnrollmentID {
					return corestore.ErrRevisionConflict
				}
				current.IdleSince = now
				return nil
			})
			if err != nil {
				return input, nil, err
			}
			if scope.Project != "" {
				retirement[member.Name] = 2
				idle = append(idle, member)
			}
			continue
		}
		if scope.Project != "" {
			ready, err := s.SpriteAllocationRunnerAllowed(ctx, scope, runner.RunnerID)
			if err != nil {
				return input, nil, err
			}
			if ready {
				retirement[member.Name] = 1
			}
			idle = append(idle, member)
			continue
		}
		if now.Sub(member.IdleSince) >= time.Duration(view.IdleSeconds)*time.Second {
			idle = append(idle, member)
		}
	}
	if scope.Project != "" {
		slices.Reverse(idle)
		slices.SortStableFunc(idle, func(a, b SpritePoolMember) int { return retirement[a.Name] - retirement[b.Name] })
	}
	input.Idle = len(idle)
	return input, idle, nil
}

func (s *SpriteService) spritePoolMemberRetention(ctx context.Context, scope hubscope.NativeScope, runnerID string) (runnerauth.Runner, bool, error) {
	runner, err := s.spritePoolControllerRunner(ctx, scope, runnerID)
	if err != nil {
		return runner, false, err
	}
	retained, err := s.deps.Budget.MonthlyBudgetRetainsRunner(ctx, scope, runner.MachineID)
	return runner, retained, err
}

func (s *SpriteService) ScaleSpritePool(ctx context.Context, scope hubscope.NativeScope, allowCreate bool) error {
	scope.Project = ""
	view, err := s.ReadSpritePoolController(ctx, scope)
	if errors.Is(err, corestore.ErrNotFound) {
		return nil
	}
	if err != nil || view.Revision == 0 {
		return err
	}
	_, err = s.spritePoolControllerAuthority(ctx, scope)
	if errors.Is(err, corestore.ErrNotFound) {
		return nil
	} else if err != nil {
		return err
	}
	const (
		maxSigningCleanupRetriesPerScale  = 4
		spriteSigningCleanupRetryInterval = 5 * time.Minute
	)
	now := s.deps.Clock()
	cleanupAttempts := 0
	for _, member := range view.Members {
		switch member.State {
		case "bootstrapping":
			expires, err := s.spriteEnrollmentExpiry(ctx, scope, member.EnrollmentID)
			if err != nil {
				return err
			}
			end, err := hubapi.ParseTimeValue(expires)
			if err != nil {
				return err
			}
			if !end.After(now) {
				cleaned, err := s.retirePoolSpriteReservation(ctx, scope, member.Name, "Sprite provisioning did not finish before its enrollment expired\n", true, cleanupAttempts < maxSigningCleanupRetriesPerScale)
				if err != nil {
					return err
				}
				if cleaned {
					cleanupAttempts++
				}
			}
		case "deleting":
			if !spritePoolMemberNeedsSigningKeyCleanup(member) || cleanupAttempts >= maxSigningCleanupRetriesPerScale {
				continue
			}
			if member.SigningKeyCleanupError != "" && member.SigningKeyUpdatedAt != nil && now.Sub(*member.SigningKeyUpdatedAt) < spriteSigningCleanupRetryInterval {
				continue
			}
			err := s.RetirePoolSpriteMember(ctx, scope, member.Name)
			if errors.Is(err, ErrSpriteMemberDraining) {
				continue
			}
			cleanupAttempts++
			if err != nil {
				s.deps.Logger.Warn("sprite signing key cleanup deferred", "member", member.Name, "error", err)
			}
		}
	}
	projects, err := s.readSpriteAllocationProjects(ctx, scope)
	if err != nil {
		return err
	}
	if !allowCreate && len(projects) == 0 {
		return nil
	}
	for range view.MaxRunners {
		view, err = s.ReadSpritePoolController(ctx, scope)
		if err != nil {
			return err
		}
		created, err := s.CreatePoolSprite(ctx, scope, view.PoolSettings, allowCreate)
		if err != nil {
			return err
		}
		if !created {
			break
		}
	}
	return nil
}

func (s *SpriteService) spriteEnrollmentExpiry(ctx context.Context, scope hubscope.NativeScope, enrollmentID string) (string, error) {
	var expires time.Time
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		enrollment, err := r.RunnerEnrollment(ctx, enrollmentID)
		expires = enrollment.ExpiresAt
		return err
	})
	return hubapi.FormatHubTime(expires), err
}

func spriteFactValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (s *SpriteService) DescribeSpritePoolMembers(ctx context.Context, scope hubscope.NativeScope, members []SpritePoolMember) error {
	now := s.deps.Clock()
	var enrolledRunnerIDs []string
	for i := range members {
		if members[i].State == "enrolled" && members[i].RunnerID != "" && members[i].AllocationProjectID != "" {
			enrolledRunnerIDs = append(enrolledRunnerIDs, members[i].RunnerID)
		}
	}
	remoteCheckRunners, err := s.remoteCheckServingRunners(ctx, scope.Organization, enrolledRunnerIDs)
	if err != nil {
		return err
	}
	for i := range members {
		member := &members[i]
		member.Status, member.WaitingFor = member.State, nil
		switch member.State {
		case "bootstrapping":
			member.Status = "provisioning"
			continue
		case "deleting":
			held := false
			err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
				owner, ok := r.(postgres.SpriteReader)
				if !ok {
					return hubapi.NativeWorkItemStorageUnavailable()
				}
				var err error
				held, err = owner.SpriteMemberHoldsWork(ctx, member.EnrollmentID)
				return err
			})
			if err != nil {
				return err
			}
			if held {
				member.Status = "draining"
			}
			continue
		case "enrolled":
		default:
			continue
		}
		member.Status = "unreachable"
		if member.RunnerID == "" {
			continue
		}
		runner, projectChecks, err := s.spritePoolRunnerRecord(ctx, scope, member.RunnerID)
		if err != nil {
			return err
		}
		facts, err := s.ReadSpriteMachineFacts(ctx, scope.Organization, runner.MachineID)
		if err != nil {
			return err
		}
		failed := spriteFactValue(facts.WakeFailedAt)
		var checks runnerauth.LocalChecks
		observed := false
		if member.AllocationProjectID != "" {
			if err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
				var err error
				checks, err = r.RunnerLocalChecks(ctx, member.RunnerID, member.AllocationProjectID)
				observed = err == nil
				if errors.Is(err, corestore.ErrNotFound) {
					return nil
				}
				return err
			}); err != nil {
				return err
			}
		}
		failedAt, parseErr := hubapi.ParseTimeValue(failed)
		if runner.State != "active" || runner.Health == "revoked" || runner.Health == "expired" || parseErr == nil && !failedAt.IsZero() && !failedAt.Before(runner.LastHeartbeatAt) {
			continue
		}
		isCheckWorker := remoteCheckRunners[member.RunnerID] || runnerauth.HasCheckWorkerTag(runner.Tags)
		if !isCheckWorker {
			if member.AllocationProjectID != "" {
				if (scope.Project != "" && member.AllocationProjectID != scope.Project) || !runner.AllowsProject(member.AllocationProjectID) {
					if !checks.WorkReady() {
						member.Status = "awaiting_setup"
						continue
					}
				} else {
					loginSteps := spriteLoginSteps(checks, observed, runner, member.AllocationProjectID)
					installSteps := spriteInstallSteps(checks, observed, runner, member.AllocationProjectID)
					signingSteps := spriteSigningSteps(checks, observed, runner.Problems, member.AllocationProjectID)
					if len(loginSteps) > 0 {
						member.WaitingFor = append(append(loginSteps, installSteps...), signingSteps...)
						member.Status = "awaiting_login"
						continue
					}
					if !checks.WorkReady() {
						member.WaitingFor = append(installSteps, signingSteps...)
						member.Status = "awaiting_setup"
						continue
					}
					if len(signingSteps) > 0 {
						member.WaitingFor = signingSteps
						member.Status = "awaiting_login"
						continue
					}
				}
			} else {
				member.WaitingFor = spriteProblemSteps(runner, projectChecks, scope.Project)
				if slices.ContainsFunc(member.WaitingFor, func(step SpriteLoginStep) bool {
					return step.Check == "provider" || step.Check == "github" || step.Check == "signing"
				}) {
					member.Status = "awaiting_login"
					continue
				}
				if slices.ContainsFunc(member.WaitingFor, func(step SpriteLoginStep) bool { return step.Check == "provider_cli" }) {
					member.Status = "awaiting_setup"
					continue
				}
			}
		}
		member.Status = "ready"
		if now.Sub(runner.LastHeartbeatAt) >= SpriteRunnerIdle {
			member.Status = "sleeping"
		}
	}
	return nil
}

func (s *SpriteService) remoteCheckServingRunners(ctx context.Context, organization tracker.OrganizationID, runnerIDs []string) (map[string]bool, error) {
	if len(runnerIDs) == 0 {
		return map[string]bool{}, nil
	}
	var serving map[string]bool
	err := s.accessRead(ctx, organization, func(r tenantstore.Reader) error {
		remoteStore, ok := r.(leasestore.RemoteCheckJobStore)
		if !ok {
			return nil
		}
		var err error
		serving, err = remoteStore.ListRemoteCheckRunners(ctx, runnerIDs)
		return err
	})
	return serving, err
}

func (s *SpriteService) hasRemoteCheckDemand(ctx context.Context, scope hubscope.NativeScope, now time.Time) (bool, error) {
	demand := false
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		remoteStore, ok := r.(leasestore.RemoteCheckJobStore)
		if !ok {
			return nil
		}
		running, err := remoteStore.CountOrgRunningRemoteCheckJobs(ctx, now)
		if err != nil {
			return err
		}
		if running > 0 {
			demand = true
			return nil
		}
		if scope.Project != "" {
			claimable, err := remoteStore.CountClaimableRemoteCheckJobs(ctx, scope.Project, "linux", now, 1)
			if err != nil {
				return err
			}
			demand = claimable > 0
			return nil
		}
		after := tracker.ProjectID("")
		for {
			page, err := r.Projects(ctx, after, corestore.MaxPageSize)
			if err != nil {
				return err
			}
			for _, project := range page {
				if project.Profile != "native" || project.DeletedAt != nil {
					continue
				}
				claimable, err := remoteStore.CountClaimableRemoteCheckJobs(ctx, project.ID, "linux", now, 1)
				if err != nil {
					return err
				}
				if claimable > 0 {
					demand = true
					return nil
				}
			}
			if len(page) < corestore.MaxPageSize {
				return nil
			}
			next := page[len(page)-1].ID
			if next <= after {
				return corestore.ErrInvalidCursor
			}
			after = next
		}
	})
	return demand, err
}

const spriteGitHubLoginCommand = "gh auth login --hostname github.com --git-protocol https"

func spriteLoginSteps(checks runnerauth.LocalChecks, observed bool, runner runnerauth.Runner, project tracker.ProjectID) []SpriteLoginStep {
	var steps []SpriteLoginStep
	appendProviderCommand := func(command string) {
		if command == "" || slices.ContainsFunc(steps, func(step SpriteLoginStep) bool { return step.Command == command }) {
			return
		}
		steps = append(steps, SpriteLoginStep{Check: "provider", Command: command})
	}
	if !observed || !checks.ProviderReady() {
		if observed && len(checks.BackendSignIn) > 0 {
			spriteProviderStepsFromChecks(checks, runner.Problems, project, appendProviderCommand)
		}
		addedProblemCommand := false
		for _, problem := range runner.Problems {
			if problem.Message != "not signed in" || problem.FixCommand == "" || (problem.ProjectID != "" && problem.ProjectID != string(project)) {
				continue
			}
			if observed && backendSignInCoversProblem(checks.BackendSignIn, project, problem) {
				continue
			}
			appendProviderCommand(problem.FixCommand)
			addedProblemCommand = true
		}
		if observed && len(checks.BackendSignIn) == 0 && !addedProblemCommand {
			spriteProviderStepsFromChecks(checks, runner.Problems, project, appendProviderCommand)
		}
	}
	if observed && checks.Checkout != "passed" && strings.Contains(checks.CheckoutFix, "gh auth") {
		steps = append(steps, SpriteLoginStep{Check: "github", Command: spriteGitHubLoginCommand}, SpriteLoginStep{Check: "github", Command: "gh auth setup-git"})
	}
	return steps
}

func spriteBackendSignInCommand(result runnerauth.BackendSignIn) string {
	if result.Kind == "antigravity" {
		return runnerauth.AntigravityLoginCommand(result.Home)
	}
	return spriteProviderLoginCommand(result.Kind)
}

func problemMatchesBackendID(subject string, project tracker.ProjectID, id string) bool {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return false
	}
	if subject == id || (project != "" && subject == string(project)+"/"+id) {
		return true
	}
	if idx := strings.LastIndex(subject, "/"); idx >= 0 && subject[idx+1:] == id {
		return true
	}
	return false
}

func matchingSignInProblemCommand(problems []runnerauth.Problem, project tracker.ProjectID, id string) string {
	for _, problem := range problems {
		if problem.Message != "not signed in" || problem.FixCommand == "" {
			continue
		}
		if problem.ProjectID != "" && project != "" && problem.ProjectID != string(project) {
			continue
		}
		if problemMatchesBackendID(problem.Subject, project, id) {
			return problem.FixCommand
		}
	}
	return ""
}

func backendSignInCoversProblem(results []runnerauth.BackendSignIn, project tracker.ProjectID, problem runnerauth.Problem) bool {
	if len(results) == 0 {
		return false
	}
	subject := strings.TrimSpace(problem.Subject)
	for _, result := range results {
		if subject != "" {
			if problemMatchesBackendID(subject, project, result.ID) {
				return true
			}
			continue
		}
		if problem.FixCommand != "" && problem.FixCommand == spriteBackendSignInCommand(result) {
			return true
		}
	}
	return false
}

func spriteProviderStepsFromChecks(checks runnerauth.LocalChecks, problems []runnerauth.Problem, project tracker.ProjectID, appendProviderCommand func(string)) {
	if len(checks.BackendSignIn) > 0 {
		for _, result := range checks.BackendSignIn {
			if result.Status != runnerauth.BackendSignInFailed || runnerauth.BackendExecutableMissing(problems, string(project), result.ID) {
				continue
			}
			if command := matchingSignInProblemCommand(problems, project, result.ID); command != "" {
				appendProviderCommand(command)
				continue
			}
			appendProviderCommand(spriteBackendSignInCommand(result))
		}
		return
	}
	if checks.Provider == "failed" && len(checks.ProviderKinds) == 1 && !slices.ContainsFunc(problems, func(problem runnerauth.Problem) bool {
		return problem.IsBackendExecutableMissing() && (problem.ProjectID == "" || problem.ProjectID == string(project))
	}) {
		appendProviderCommand(spriteProviderLoginCommand(checks.ProviderKinds[0]))
	}
}

func spriteProviderLoginCommand(kind string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "codex":
		return "codex login --device-auth"
	case "claude_code", "claude-code", "claude":
		return "claude auth login"
	case "antigravity":
		return "agy"
	default:
		return ""
	}
}

func backendSignedInForProblem(results []runnerauth.BackendSignIn, project tracker.ProjectID, problem runnerauth.Problem) bool {
	if len(results) == 0 {
		return false
	}
	subject := strings.TrimSpace(problem.Subject)
	if subject == "" {
		return false
	}
	for _, result := range results {
		if result.Status == runnerauth.BackendSignedIn && problemMatchesBackendID(subject, project, result.ID) {
			return true
		}
	}
	return false
}

func spriteInstallSteps(checks runnerauth.LocalChecks, observed bool, runner runnerauth.Runner, project tracker.ProjectID) []SpriteLoginStep {
	if observed && checks.ProviderReady() {
		return nil
	}
	var steps []SpriteLoginStep
	for _, problem := range runner.Problems {
		if !problem.IsBackendExecutableMissing() || problem.FixCommand == "" {
			continue
		}
		if project != "" && problem.ProjectID != "" && problem.ProjectID != string(project) {
			continue
		}
		if observed && backendSignedInForProblem(checks.BackendSignIn, project, problem) {
			continue
		}
		if slices.ContainsFunc(steps, func(step SpriteLoginStep) bool { return step.Command == problem.FixCommand }) {
			continue
		}
		steps = append(steps, SpriteLoginStep{Check: "provider_cli", Command: problem.FixCommand})
	}
	return steps
}

func spriteSigningSteps(checks runnerauth.LocalChecks, observed bool, problems []runnerauth.Problem, project tracker.ProjectID) []SpriteLoginStep {
	if observed && checks.CommitSigning != "" {
		if checks.CommitSigning == "unsigned" {
			return []SpriteLoginStep{{Check: "signing", Command: signing.SetupSigningCommand}}
		}
		return nil
	}
	for _, problem := range problems {
		if problem.Check == "commit_signing" && (project == "" || problem.ProjectID == "" || problem.ProjectID == string(project)) {
			return []SpriteLoginStep{{Check: "signing", Command: signing.SetupSigningCommand}}
		}
	}
	return nil
}

func spriteProblemSteps(runner runnerauth.Runner, projectChecks map[tracker.ProjectID]runnerauth.LocalChecks, scopeProject tracker.ProjectID) []SpriteLoginStep {
	var steps []SpriteLoginStep
	appendStep := func(check, command string) {
		if command == "" || slices.ContainsFunc(steps, func(step SpriteLoginStep) bool { return step.Command == command }) {
			return
		}
		steps = append(steps, SpriteLoginStep{Check: check, Command: command})
	}
	appendProviderCommand := func(command string) {
		appendStep("provider", command)
	}
	authorizedProjects := make([]tracker.ProjectID, 0, len(projectChecks))
	for _, project := range slices.Sorted(maps.Keys(projectChecks)) {
		if !runner.AllowsProject(project) || scopeProject != "" && project != scopeProject {
			continue
		}
		authorizedProjects = append(authorizedProjects, project)
		checks := projectChecks[project]
		if !checks.ProviderReady() && len(checks.BackendSignIn) > 0 {
			spriteProviderStepsFromChecks(checks, runner.Problems, project, appendProviderCommand)
		}
	}
	projectsWithProblem := make(map[tracker.ProjectID]bool)
	for _, problem := range runner.Problems {
		if problem.ProjectID != "" && (!runner.AllowsProject(tracker.ProjectID(problem.ProjectID)) || scopeProject != "" && problem.ProjectID != string(scopeProject)) {
			continue
		}
		if problem.IsBackendExecutableMissing() && problem.FixCommand != "" {
			if problem.ProjectID != "" {
				project := tracker.ProjectID(problem.ProjectID)
				if checks, ok := projectChecks[project]; ok && (checks.ProviderReady() || backendSignedInForProblem(checks.BackendSignIn, project, problem)) {
					continue
				}
				appendStep("provider_cli", problem.FixCommand)
				continue
			}
			if len(authorizedProjects) > 0 && !slices.ContainsFunc(authorizedProjects, func(project tracker.ProjectID) bool {
				checks := projectChecks[project]
				return !checks.ProviderReady() && !backendSignedInForProblem(checks.BackendSignIn, project, problem)
			}) {
				continue
			}
			appendStep("provider_cli", problem.FixCommand)
			continue
		}
		if problem.Message != "not signed in" || problem.FixCommand == "" {
			continue
		}
		if problem.ProjectID != "" {
			project := tracker.ProjectID(problem.ProjectID)
			if checks, ok := projectChecks[project]; ok {
				if checks.ProviderReady() || backendSignInCoversProblem(checks.BackendSignIn, project, problem) {
					continue
				}
			}
			projectsWithProblem[project] = true
			appendProviderCommand(problem.FixCommand)
			continue
		}
		covered := false
		for _, project := range authorizedProjects {
			if backendSignInCoversProblem(projectChecks[project].BackendSignIn, project, problem) {
				covered = true
				break
			}
		}
		if covered {
			continue
		}
		appendProviderCommand(problem.FixCommand)
	}
	needsGitHub := false
	needsSigning := false
	for _, project := range authorizedProjects {
		checks := projectChecks[project]
		if !checks.ProviderReady() && len(checks.BackendSignIn) == 0 && !projectsWithProblem[project] {
			spriteProviderStepsFromChecks(checks, runner.Problems, project, appendProviderCommand)
		}
		if checks.Checkout != "passed" && strings.Contains(checks.CheckoutFix, "gh auth") {
			needsGitHub = true
		}
		if checks.CommitSigning == "unsigned" {
			needsSigning = true
		}
	}
	if needsGitHub {
		steps = append(steps, SpriteLoginStep{Check: "github", Command: spriteGitHubLoginCommand}, SpriteLoginStep{Check: "github", Command: "gh auth setup-git"})
	}
	if !needsSigning {
		allAuthorizedSigned := len(authorizedProjects) > 0 && !slices.ContainsFunc(authorizedProjects, func(project tracker.ProjectID) bool {
			signingMode := projectChecks[project].CommitSigning
			return signingMode == "" || signingMode == "unsigned"
		})
		for _, problem := range runner.Problems {
			if problem.Check != "commit_signing" {
				continue
			}
			if problem.ProjectID != "" {
				project := tracker.ProjectID(problem.ProjectID)
				if !runner.AllowsProject(project) || scopeProject != "" && project != scopeProject {
					continue
				}
				if checks, ok := projectChecks[project]; ok && checks.CommitSigning != "" && checks.CommitSigning != "unsigned" {
					continue
				}
			} else if allAuthorizedSigned {
				continue
			}
			needsSigning = true
			break
		}
	}
	if needsSigning {
		steps = append(steps, SpriteLoginStep{Check: "signing", Command: signing.SetupSigningCommand})
	}
	return steps
}

func spritePoolInvalid(message string) error {
	return &hubapi.NativeError{Code: "invalid_request", Message: message, Status: http.StatusUnprocessableEntity, PublicMessage: true}
}

func (s *SpriteService) readSpritePoolRecord(ctx context.Context, scope hubscope.NativeScope, members bool) (SpritePoolView, postgres.SpritePool, error) {
	return s.ReadSpritePoolSnapshot(ctx, scope, members, func(r tenantstore.Reader) error { return s.deps.Auth.AuthorizeAccessScope(ctx, r, scope, false) })
}

func (s *SpriteService) ReadSpritePoolController(ctx context.Context, scope hubscope.NativeScope) (SpritePoolView, error) {
	view, _, err := s.ReadSpritePoolSnapshot(ctx, scope, true, func(r tenantstore.Reader) error {
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		_, err := owner.SpritePoolAuthority(ctx, s.deps.Clock())
		return err
	})
	return view, err
}

func (s *SpriteService) ReadSpritePoolSnapshot(ctx context.Context, scope hubscope.NativeScope, members bool, authorize func(tenantstore.Reader) error) (SpritePoolView, postgres.SpritePool, error) {
	view := SpritePoolView{Members: []SpritePoolMember{}}
	row := postgres.SpritePool{OrganizationID: scope.Organization, IdleSeconds: 300, IsolationTier: isolation.NativeTrusted, PlacementMode: "blended"}
	repository, ok := s.deps.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return view, row, hubapi.NativeWorkItemStorageUnavailable()
	}
	var bootstrap attachment.ArchiveReference
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := authorize(r); err != nil {
			return err
		}
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		stored, err := owner.SpritePool(ctx)
		if err == nil {
			row = stored
		} else if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if row.BootstrapObjectKey != nil {
			archives, ok := r.(hubrecords.AttemptArchiveReader)
			if !ok {
				return hubapi.NativeWorkItemStorageUnavailable()
			}
			object, err := archives.ArchiveObjectByKey(ctx, *row.BootstrapObjectKey)
			if err != nil {
				return err
			}
			if object.Reference.Key != *row.BootstrapObjectKey || object.Reference.UncompressedSize > 65536 {
				return artifact.ErrIntegrity
			}
			bootstrap = object.Reference
		}
		if members {
			rows, err := owner.SpritePoolMembers(ctx)
			if err != nil {
				return err
			}
			for _, item := range rows {
				view.Members = append(view.Members, SpritePoolMember{Name: item.Name, Organization: item.ProviderOrganization, AllocationProjectID: tracker.ProjectID(item.AllocationProjectID), State: item.State, BootstrapLog: item.BootstrapLog, EnrollmentID: item.EnrollmentID, RunnerID: item.RunnerID, IdleSince: item.IdleSince, SigningKeyAccount: item.SigningKeyGithubAccount, SigningKeyState: item.SigningKeyState, SigningKeyCleanupError: item.SigningKeyCleanupError, SigningKeyUpdatedAt: item.SigningKeyUpdatedAt})
			}
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, corestore.ErrNotFound) {
			return view, row, errors.Join(hubapi.ProjectRecordError(err), err)
		}
		return view, row, hubapi.ProjectRecordError(err)
	}
	placement := policy.Placement{Mode: row.PlacementMode, TodoThreshold: int(row.TodoThreshold), OverflowSlots: int(row.OverflowSlots), MaxSpriteSlots: int(row.MaxSpriteSlots)}.Resolved()
	view.PoolSettings = sprites.PoolSettings{MinRunners: int(row.MinRunners), MaxRunners: int(row.MaxRunners), IdleSeconds: int(row.IdleSeconds), Revision: row.Revision, IsolationTier: row.IsolationTier, ShareIdleCapacity: row.ShareIdleCapacity, Placement: &placement, TemplateSprite: row.TemplateSprite, SourceCheckpointID: row.SourceCheckpointID}
	if row.IsolationTier == isolation.Sandbox {
		view.IsolationTierUnavailableReason = sprites.SandboxUnavailableReason
	}
	if bootstrap.Key != "" {
		raw, err := hubcontent.ReadChangeContent(s.deps.Runtime.ContentContext(ctx), string(scope.Organization), bootstrap)
		if err != nil {
			return view, row, err
		}
		view.Bootstrap = string(raw)
		if err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error { return authorize(r) }); err != nil {
			return view, row, err
		}
	}
	return view, row, nil
}

const (
	scaleUpSpritePoolOperation           = "scale_up_sprite_pool"
	scaleUpSpritePoolDispatchedOperation = "scale_up_sprite_pool.dispatched"
)

func (s *SpriteService) ExecuteSpritePoolScaleUpCommand(ctx context.Context, scope hubscope.NativeScope, command tracker.Mutation, input any, revision int64, validate func(sprites.PoolSettings) error, dispatch func(context.Context, hubscope.NativeScope)) error {
	scope.Project = ""
	scope.RequireHostedAdmin = true
	if s.deps.Repository == nil || s.deps.AccessRepository == nil {
		return hubapi.NativeWorkItemStorageUnavailable()
	}
	if err := s.deps.Auth.RecheckProjectRecordMutation(ctx, scope); err != nil {
		return err
	}
	if strings.TrimSpace(command.IdempotencyKey) == "" || len(command.IdempotencyKey) > 128 {
		return hubapi.NativePublicInvalid("An idempotency key of at most 128 bytes is required")
	}
	hash, err := hubapi.CommandHash(input)
	if err != nil {
		return err
	}
	existing, found, err := s.spritePoolCommandReceipt(ctx, scope, scaleUpSpritePoolOperation, command.IdempotencyKey, hash)
	if err != nil {
		return err
	}
	if found {
		if !existing.ResponsePending {
			return nil
		}
		return s.reconcilePendingScaleUpReceipt(ctx, scope, command.IdempotencyKey, hash)
	}
	current, _, err := s.readSpritePoolRecord(ctx, scope, false)
	if err != nil {
		return err
	}
	if current.Revision != revision {
		return hubapi.NativeConflict(tracker.Revision(current.Revision))
	}
	if validate != nil {
		if err := validate(current.PoolSettings); err != nil {
			return err
		}
	}
	receipt, err := eventstore.NewContent(s.deps.Runtime.RunDetailStore()).PrepareReceipt(s.deps.Runtime.ContentContext(ctx), eventstore.Receipt{
		OrganizationID: scope.Organization,
		ActorID:        scope.Credential.ID,
		Operation:      scaleUpSpritePoolOperation,
		CommandKey:     command.IdempotencyKey,
		RequestHash:    hash,
		CreatedAt:      s.deps.Clock().UTC(),
	}, []byte("true"))
	if err != nil {
		return err
	}
	var replay *eventstore.Receipt
	claimedBySelf := false
	inProgress := false
	err = s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		if err := s.deps.Auth.AuthorizeAccessScope(ctx, w, scope, true); err != nil {
			return err
		}
		previous, err := w.Receipt(ctx, scope.Credential.ID, scaleUpSpritePoolOperation, command.IdempotencyKey)
		if err == nil {
			if previous.RequestHash != hash {
				return hubapi.NativeConflict(0)
			}
			if !previous.ResponsePending {
				replay = &previous
			} else {
				inProgress = true
			}
			return nil
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		owner, ok := w.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		row, err := owner.SpritePool(ctx)
		if err != nil {
			return err
		}
		if row.Revision != revision {
			return hubapi.NativeConflict(tracker.Revision(row.Revision))
		}
		if _, err := owner.SpritePoolAuthority(ctx, s.deps.Clock()); err != nil {
			return err
		}
		receipts, ok := w.(receiptstore.Writer)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if scope.Credential.Hosted != nil {
			audit := s.deps.Auth.ProjectRecordActor(scope).Audit
			audit.Event, audit.Route, audit.Status = "action", scaleUpSpritePoolOperation, http.StatusOK
			audit.RecordedAt = s.deps.Clock()
			audit.RecordedAtNS = audit.RecordedAt.UnixNano()
			if _, err := w.RecordAccessAudit(ctx, audit); err != nil {
				return err
			}
		}
		stored, claimed, err := receipts.ClaimReceipt(ctx, receiptstore.Record{
			OrganizationID:  scope.Organization,
			ActorID:         scope.Credential.ID,
			Operation:       scaleUpSpritePoolOperation,
			CommandKey:      command.IdempotencyKey,
			RequestHash:     hash,
			CreatedAt:       s.deps.Clock().UTC(),
			ResponseClaimed: true,
			ResponsePending: true,
		})
		if err != nil {
			return err
		}
		if claimed {
			claimedBySelf = true
			return nil
		}
		if !stored.ResponsePending {
			replay = &stored
		} else {
			inProgress = true
		}
		return nil
	})
	if replay != nil && err == nil {
		_, err = eventstore.NewContent(s.deps.Runtime.RunDetailStore()).Receipt(s.deps.Runtime.ContentContext(ctx), *replay)
		return err
	}
	if inProgress && err == nil {
		return s.reconcilePendingScaleUpReceipt(ctx, scope, command.IdempotencyKey, hash)
	}
	if err != nil {
		checked, foundAfter, readErr := s.spritePoolCommandReceipt(ctx, scope, scaleUpSpritePoolOperation, command.IdempotencyKey, hash)
		if readErr != nil {
			return readErr
		}
		if !foundAfter {
			return hubapi.ProjectRecordError(err)
		}
		if !checked.ResponsePending {
			return nil
		}
		if !claimedBySelf {
			return s.reconcilePendingScaleUpReceipt(ctx, scope, command.IdempotencyKey, hash)
		}
	}
	if err := ctx.Err(); err != nil {
		s.abandonScaleUpReceipt(ctx, scope, command.IdempotencyKey, hash)
		return err
	}
	if dispatch != nil {
		dispatch(ctx, scope)
	} else {
		s.deps.Runtime.StartSpritePoolForQueue(ctx, scope)
	}
	return s.completeScaleUpReceipt(ctx, scope, receipt)
}

func (s *SpriteService) reconcilePendingScaleUpReceipt(ctx context.Context, scope hubscope.NativeScope, key, hash string) error {
	dispatched, foundDispatched, err := s.spritePoolCommandReceipt(ctx, scope, scaleUpSpritePoolDispatchedOperation, key, hash)
	if err != nil {
		return err
	}
	if foundDispatched && !dispatched.ResponsePending {
		dispatched.Operation = scaleUpSpritePoolOperation
		return s.completeScaleUpReceipt(ctx, scope, dispatched)
	}
	return mutation.ErrUncertain
}

func (s *SpriteService) abandonScaleUpReceipt(ctx context.Context, scope hubscope.NativeScope, key, hash string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hubapi.DefaultCleanupBudget)
	defer cancel()
	if err := s.deps.Repository.WriteTenant(cleanupCtx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		receipts, ok := w.(receiptstore.Writer)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		return receipts.AbandonReceipt(cleanupCtx, scope.Credential.ID, scaleUpSpritePoolOperation, key, hash)
	}); err != nil && s.deps.Logger != nil {
		s.deps.Logger.WarnContext(cleanupCtx, "abandon scale_up_sprite_pool receipt before dispatch", "organization_id", string(scope.Organization), "command_key", key, "error", err)
	}
}

func (s *SpriteService) completeScaleUpReceipt(ctx context.Context, scope hubscope.NativeScope, receipt eventstore.Receipt) error {
	completeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), hubapi.DefaultCleanupBudget)
	defer cancel()
	completeCtx = s.deps.Runtime.ContentContext(completeCtx)
	err := s.deps.Repository.WriteTenant(completeCtx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		receipts, ok := w.(receiptstore.Writer)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if err := w.LockArchiveAccounting(completeCtx); err != nil {
			return err
		}
		_, err := receipts.CompleteReceipt(completeCtx, receipt)
		return err
	})
	if err != nil {
		checkCtx, checkCancel := context.WithTimeout(context.WithoutCancel(ctx), hubapi.DefaultCleanupBudget)
		defer checkCancel()
		checked, foundAfter, readErr := s.spritePoolCommandReceipt(checkCtx, scope, scaleUpSpritePoolOperation, receipt.CommandKey, receipt.RequestHash)
		if readErr == nil && foundAfter && !checked.ResponsePending {
			return nil
		}
		dispatchedCtx, dispatchedCancel := context.WithTimeout(context.WithoutCancel(ctx), hubapi.DefaultCleanupBudget)
		defer dispatchedCancel()
		dispatchedCtx = s.deps.Runtime.ContentContext(dispatchedCtx)
		dispatched := receipt
		dispatched.Operation = scaleUpSpritePoolDispatchedOperation
		dispatched.ResponseClaimed = false
		dispatched.ResponsePending = false
		dispatchedErr := s.deps.Repository.WriteTenant(dispatchedCtx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.LockArchiveAccounting(dispatchedCtx); err != nil {
				return err
			}
			_, err := w.PutReceipt(dispatchedCtx, dispatched)
			return err
		})
		if s.deps.Logger != nil {
			s.deps.Logger.WarnContext(dispatchedCtx, "complete scale_up_sprite_pool receipt after dispatch", "organization_id", string(scope.Organization), "command_key", receipt.CommandKey, "error", err, "dispatched_receipt_error", dispatchedErr)
		}
		if dispatchedErr != nil {
			return errors.Join(mutation.ErrUncertain, hubapi.ProjectRecordError(dispatchedErr))
		}
		return nil
	}
	return nil
}

func (s *SpriteService) spritePoolCommandReceipt(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string) (eventstore.Receipt, bool, error) {
	var receipt eventstore.Receipt
	found := false
	err := s.deps.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.deps.Auth.AuthorizeAccessScope(ctx, r, scope, true); err != nil {
			return err
		}
		var err error
		receipt, err = r.Receipt(ctx, scope.Credential.ID, operation, key)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		found = err == nil
		return err
	})
	if err != nil || !found {
		return eventstore.Receipt{}, found, err
	}
	if receipt.RequestHash != hash {
		return eventstore.Receipt{}, false, hubapi.NativeConflict(0)
	}
	if !receipt.ResponsePending && !receipt.ResponseClaimed {
		if _, err = eventstore.NewContent(s.deps.Runtime.RunDetailStore()).Receipt(s.deps.Runtime.ContentContext(ctx), receipt); err != nil {
			return eventstore.Receipt{}, false, err
		}
	}
	return receipt, true, nil
}

func (s *SpriteService) SpritePoolRecordAuthority(ctx context.Context, scope hubscope.NativeScope, revision *int64) (string, error) {
	var actor string
	repository, ok := s.deps.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return actor, hubapi.NativeWorkItemStorageUnavailable()
	}
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.deps.Auth.AuthorizeAccessScope(ctx, r, scope, true); err != nil {
			return err
		}
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if revision != nil {
			row, err := owner.SpritePool(ctx)
			if err != nil {
				return err
			}
			if row.Revision != *revision {
				return hubapi.NativeConflict(tracker.Revision(row.Revision))
			}
		}
		var err error
		actor, err = owner.SpritePoolAuthority(ctx, s.deps.Clock())
		return err
	})
	return actor, err
}

func (s *SpriteService) SpritePoolRunner(ctx context.Context, scope hubscope.NativeScope, id string) (runnerauth.Runner, error) {
	result, _, err := s.spritePoolRunnerRecord(ctx, scope, id)
	return result, err
}

func (s *SpriteService) spritePoolRunnerRecord(ctx context.Context, scope hubscope.NativeScope, id string) (runnerauth.Runner, map[tracker.ProjectID]runnerauth.LocalChecks, error) {
	var result runnerauth.Runner
	var checks map[tracker.ProjectID]runnerauth.LocalChecks
	repository, ok := s.deps.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return result, nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.deps.Auth.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		owner, ok := r.(runnerstore.RoutingReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		now := s.deps.Clock()
		record, err := owner.RunnerRoutingRecord(ctx, id, now)
		if err != nil {
			return err
		}
		urgent, err := r.RunnerUrgentUpdate(ctx)
		if err != nil {
			return err
		}
		result = s.deps.Runtime.RunnerFromRoutingRecord(record, now, urgent)
		checks = record.Record.Checks
		return nil
	})
	return result, checks, hubapi.ProjectRecordError(err)
}

func (s *SpriteService) updateSpritePoolMember(ctx context.Context, scope hubscope.NativeScope, name string, update func(*runnerstore.SpriteMembership) error) error {
	return s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		owner, ok := w.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		row, err := owner.SpriteMember(ctx, name)
		if err != nil {
			return err
		}
		member, err := w.RunnerSpriteMembershipByEnrollment(ctx, row.EnrollmentID)
		if err != nil {
			return err
		}
		if err := update(&member); err != nil {
			return err
		}
		return w.UpdateRunnerSpriteMembership(ctx, member)
	})
}

func (s *SpriteService) spritePoolControllerAuthority(ctx context.Context, scope hubscope.NativeScope) (string, error) {
	var actor string
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		var err error
		actor, err = owner.SpritePoolAuthority(ctx, s.deps.Clock())
		return err
	})
	return actor, err
}

func (s *SpriteService) readSpriteAllocationController(ctx context.Context, scope hubscope.NativeScope) (ProjectSpriteAllocation, error) {
	var result ProjectSpriteAllocation
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if _, err := owner.SpritePoolAuthority(ctx, s.deps.Clock()); err != nil {
			return err
		}
		var err error
		result, _, err = ProjectSpriteAllocationRecord(ctx, r, scope)
		return err
	})
	return result, err
}

func (s *SpriteService) spritePoolControllerRunner(ctx context.Context, scope hubscope.NativeScope, id string) (runnerauth.Runner, error) {
	var result runnerauth.Runner
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if _, err := owner.SpritePoolAuthority(ctx, s.deps.Clock()); err != nil {
			return err
		}
		routing, ok := r.(runnerstore.RoutingReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		now := s.deps.Clock()
		record, err := routing.RunnerRoutingRecord(ctx, id, now)
		if err != nil {
			return err
		}
		urgent, err := r.RunnerUrgentUpdate(ctx)
		if err == nil {
			result = s.deps.Runtime.RunnerFromRoutingRecord(record, now, urgent)
		}
		return err
	})
	return result, err
}
