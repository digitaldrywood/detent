package projectops

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *SpriteService) CheckProjectSprites(ctx context.Context, scope hubscope.NativeScope) (string, error) {
	scope, _, envelope, err := s.deps.Secrets.ResolveSpritesSecret(ctx, nil, scope)
	if errors.Is(err, sql.ErrNoRows) || errors.Is(err, corestore.ErrNotFound) {
		return "", err
	}
	if err != nil {
		return "", err
	}
	if err := s.deps.Secrets.AuditSecretUse(ctx, scope, envelope.Version); err != nil {
		return "", err
	}
	token, err := s.deps.SecretKeys.Open(envelope, accessstore.SecretAAD(scope.Organization, scope.Project, flySpritesToken))
	if err != nil {
		return "", err
	}
	defer clear(token)
	return sprites.ValidateToken(ctx, s.deps.SpritesHTTPClient, token)
}

func (s *SpriteService) SpriteWakeDispatchable(ctx context.Context, scope hubscope.NativeScope, state string) (bool, error) {
	dispatchable := false
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		project, err := r.ProjectRecord(ctx, scope.Project)
		if err != nil {
			return err
		}
		for _, candidate := range project.States {
			if candidate.Name == state && candidate.Dispatchable && !candidate.Terminal {
				dispatchable = true
			}
		}
		return nil
	})
	return dispatchable, err
}

type spriteWakeCandidate struct {
	runnerID    string
	machineID   tracker.MachineID
	name        string
	secretScope hubscope.NativeScope
	envelope    hubsecrets.Envelope
}

const (
	maxRemoteCheckWakeCount        = 10
	spriteRunningCheckWakeCooldown = 45 * time.Second
)

func (s *SpriteService) spriteWakeHTTPClient() http.Client {
	client := http.Client{Timeout: 45 * time.Second}
	if s.deps.SpritesHTTPClient != nil {
		client = *s.deps.SpritesHTTPClient
		client.Timeout = 45 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return client
}

func (s *SpriteService) WakeSpriteRunners(ctx context.Context, scope hubscope.NativeScope, state string) (int, error) {
	if s.deps.SecretKeys == nil {
		return 0, nil
	}
	client := s.spriteWakeHTTPClient()
	woken := 0
	last := ""
	for {
		candidate, found, err := s.nextSpriteWakeCandidate(ctx, scope, state, &last)
		if err != nil || !found {
			return woken, err
		}
		started, err := s.wakeSpriteRunnerWithSecret(ctx, scope, candidate.secretScope, &client, candidate.name, candidate.envelope)
		if err != nil {
			return woken, err
		}
		failedAt := ""
		if !started {
			failedAt = hubapi.FormatHubTime(s.deps.Clock())
		}
		if err := s.recordSpriteWakeFacts(ctx, scope, candidate, failedAt, started); err != nil {
			return woken, err
		}
		if started {
			woken++
		}
	}
}

func (s *SpriteService) nextSpriteWakeCandidate(ctx context.Context, scope hubscope.NativeScope, state string, last *string) (spriteWakeCandidate, bool, error) {
	dispatchable, err := s.SpriteWakeDispatchable(ctx, scope, state)
	if err != nil || !dispatchable {
		return spriteWakeCandidate{}, false, err
	}
	now := s.deps.Clock()
	configured := false
	var runners []hubrecords.PlacementRunner
	err = s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		_, err := owner.SpritePool(ctx)
		configured = err == nil
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		runners, err = s.deps.Placement.ReadPlacementRunners(ctx, r, scope, now)
		return err
	})
	if err != nil {
		return spriteWakeCandidate{}, false, err
	}
	var placement hubrecords.PlacementSnapshot
	if configured {
		placement, err = s.deps.Placement.ReadPlacementSnapshot(ctx, scope, now, nil)
		if err != nil {
			return spriteWakeCandidate{}, false, err
		}
		if placement.Provisionable == 0 {
			return spriteWakeCandidate{}, false, nil
		}
	}
	slices.SortFunc(runners, func(a, b hubrecords.PlacementRunner) int {
		if n := strings.Compare(a.Hostname, b.Hostname); n != 0 {
			return n
		}
		return strings.Compare(a.RunnerID, b.RunnerID)
	})
	for _, runner := range runners {
		if runner.Hostname <= *last || !runner.Sprite || runner.State != "active" || runner.Health == "revoked" || runner.Health == "expired" || runner.Pending || !runner.LastHeartbeatAt.Before(now.Add(-SpriteRunnerIdle)) {
			continue
		}
		if runner.Scope != "organization" && !slices.Contains(runner.ProjectIDs, scope.Project) {
			continue
		}
		*last = runner.Hostname
		if configured {
			compatible := false
			for _, r := range placement.Runners {
				if r.RunnerID != runner.RunnerID || !r.Sprite || r.Pending || !PlacementRunnerCompatible(r, scope.Project, placement.Requirements, now, true) {
					continue
				}
				for id, requirement := range placement.Items {
					if placement.Policy.Mode == "local_first" && placement.Local[id] > 0 {
						continue
					}
					if slices.ContainsFunc(r.ProviderCapacity, func(view providercapacity.View) bool { return view.Available() && view.Supports(requirement) }) {
						compatible = true
					}
				}
			}
			if !compatible {
				continue
			}
		}
		candidate := spriteWakeCandidate{runnerID: runner.RunnerID, machineID: runner.MachineID, name: runner.Hostname}
		candidate.secretScope, candidate.envelope, err = s.SpriteWakeSecret(ctx, nil, scope, candidate.name)
		if errors.Is(err, corestore.ErrNotFound) {
			continue
		}
		if err != nil {
			return spriteWakeCandidate{}, false, err
		}
		return candidate, true, nil
	}
	return spriteWakeCandidate{}, false, nil
}

func (s *SpriteService) SpriteWakeSecret(ctx context.Context, _ hubapi.NativeQueryer, scope hubscope.NativeScope, name string) (hubscope.NativeScope, hubsecrets.Envelope, error) {
	var provider string
	managed := false
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		member, err := owner.SpriteMember(ctx, name)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if member.State == "deleted" {
			return nil
		}
		managed = true
		scope.Project, provider = tracker.ProjectID(member.TokenProjectID), member.ProviderOrganization
		return nil
	})
	if err != nil {
		return hubscope.NativeScope{}, hubsecrets.Envelope{}, err
	}
	secretScope, slug, envelope, err := s.deps.Secrets.ResolveSpritesSecret(ctx, nil, scope)
	if err != nil {
		return hubscope.NativeScope{}, hubsecrets.Envelope{}, err
	}
	if managed && slug != provider {
		return hubscope.NativeScope{}, hubsecrets.Envelope{}, corestore.ErrNotFound
	}
	return secretScope, envelope, nil
}

func (s *SpriteService) wakeSpriteRunnerWithSecret(ctx context.Context, scope, secretScope hubscope.NativeScope, client *http.Client, name string, envelope hubsecrets.Envelope) (bool, error) {
	if !sprites.ValidSlug(name) {
		return false, nil
	}
	allowed, err := s.deps.Budget.MonthlySpriteAllowed(ctx, scope, s.deps.Clock())
	if err != nil || !allowed {
		return false, err
	}
	if err := s.deps.Secrets.AuditSecretUse(ctx, secretScope, envelope.Version); err != nil {
		return false, err
	}
	token, err := s.deps.SecretKeys.Open(envelope, accessstore.SecretAAD(secretScope.Organization, secretScope.Project, flySpritesToken))
	if err != nil {
		return false, err
	}
	defer clear(token)
	startURL := "https://api.sprites.dev/v1/sprites/" + name + "/services/detent-runner/start?duration=30s"
	status, body, ok := doSpriteWakePost(ctx, client, token, startURL)
	if !ok || status < 200 || status > 299 {
		return false, nil
	}
	started, notRunning := parseSpriteServiceStartResult(body)
	if started {
		return true, nil
	}
	if !notRunning {
		return false, nil
	}
	execURL := "https://api.sprites.dev/v1/sprites/" + name + "/exec?cmd=true"
	execStatus, _, execOK := doSpriteWakePost(ctx, client, token, execURL)
	if !execOK || execStatus < 200 || execStatus > 299 {
		return false, nil
	}
	retryStatus, retryBody, retryOK := doSpriteWakePost(ctx, client, token, startURL)
	if !retryOK || retryStatus < 200 || retryStatus > 299 {
		return false, nil
	}
	retryStarted, _ := parseSpriteServiceStartResult(retryBody)
	return retryStarted, nil
}

func doSpriteWakePost(ctx context.Context, client *http.Client, token []byte, endpoint string) (int, []byte, bool) {
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return 0, nil, false
	}
	request.Header.Set("Authorization", "Bearer "+string(token))
	response, err := client.Do(request)
	request.Header.Del("Authorization")
	if err != nil {
		return 0, nil, false
	}
	body, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()
	if readErr != nil {
		return response.StatusCode, nil, false
	}
	return response.StatusCode, body, true
}

func parseSpriteServiceStartResult(body []byte) (started, notRunning bool) {
	for line := range bytes.SplitSeq(body, []byte("\n")) {
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		var event struct {
			Type  string          `json:"type"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(trimmed, &event) != nil {
			continue
		}
		if event.Type == "error" {
			var detail struct {
				Code string `json:"code"`
			}
			if json.Unmarshal(event.Error, &detail) == nil && detail.Code == "sprite_not_running" {
				return false, true
			}
			return false, false
		}
	}
	return true, false
}

func (s *SpriteService) WakeSpriteRunnersForRemoteChecks(ctx context.Context, scope hubscope.NativeScope) (int, error) {
	if s.deps.SecretKeys == nil {
		return 0, nil
	}
	now := s.deps.Clock()
	type sleepingSprite struct {
		runnerID      string
		machineID     tracker.MachineID
		name          string
		projectScoped bool
	}
	type remoteCheckSpriteCandidate struct {
		runnerID      string
		machineID     tracker.MachineID
		name          string
		projectScoped bool
		taggedCheck   bool
		paused        bool
		pending       bool
		wakeFailed    bool
		used          int
		capacityLimit int
	}
	var (
		claimable      int64
		awakeOrPending int
		sleeping       []sleepingSprite
	)
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		remoteStore, ok := r.(leasestore.RemoteCheckJobStore)
		if !ok {
			return nil
		}
		var err error
		claimable, err = remoteStore.CountClaimableRemoteCheckJobs(ctx, scope.Project, "linux", now, maxRemoteCheckWakeCount)
		if err != nil || claimable == 0 {
			return err
		}
		var (
			pool      postgres.SpritePool
			hasPool   bool
			target    postgres.SpriteAllocation
			hasTarget bool
		)
		spriteReader, hasSpriteReader := r.(postgres.SpriteReader)
		if hasSpriteReader {
			pool, err = spriteReader.SpritePool(ctx)
			if err == nil {
				hasPool = true
			} else if !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
			target, err = spriteReader.SpriteAllocation(ctx, scope.Project)
			if err == nil {
				hasTarget = true
				if target.DesiredCount == 0 {
					claimable = 0
					return nil
				}
			} else if !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
		}
		reader, ok := r.(runnerstore.RoutingPageReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		urgent, err := r.RunnerUrgentUpdate(ctx)
		if err != nil {
			return err
		}
		var candidates []remoteCheckSpriteCandidate
		for offset := 0; ; offset += corestore.MaxPageSize {
			page, err := reader.RunnerProjectRoutingRecords(ctx, scope.Project, corestore.MaxPageSize, offset, now)
			if err != nil {
				return err
			}
			for _, record := range page {
				rview := s.deps.Runtime.RunnerFromRoutingRecord(record, now, urgent)
				if record.Record.Machine.SpriteName != rview.Hostname || !sprites.ValidSlug(record.Record.Machine.SpriteName) {
					continue
				}
				if rview.State != "active" || rview.Health == "revoked" || rview.Health == "expired" {
					continue
				}
				if rview.Scope != "organization" && !slices.Contains(rview.ProjectIDs, scope.Project) {
					continue
				}
				member, err := r.RunnerSpriteMembershipByEnrollment(ctx, record.Record.Identity.EnrollmentID)
				if err != nil && !errors.Is(err, corestore.ErrNotFound) {
					return err
				}
				if err == nil {
					if member.State != "enrolled" {
						continue
					}
					if member.AllocationProjectID != "" {
						if member.AllocationProjectID != scope.Project && (!hasPool || !pool.ShareIdleCapacity) {
							continue
						}
						if spriteReader != nil {
							alloc, allocErr := spriteReader.SpriteAllocation(ctx, member.AllocationProjectID)
							if errors.Is(allocErr, corestore.ErrNotFound) || (allocErr == nil && alloc.DesiredCount <= 0) {
								continue
							}
							if allocErr != nil {
								return allocErr
							}
						}
					} else if hasTarget && hasPool && !pool.ShareIdleCapacity {
						continue
					}
				}
				paused := now.Sub(rview.LastHeartbeatAt) >= SpriteRunnerIdle
				woke := record.Record.Machine.SpriteWokenAt
				pending := paused && woke != nil && !now.Before(*woke) && now.Sub(*woke) < time.Minute
				failedAt := record.Record.Machine.SpriteWakeFailedAt
				wakeFailed := failedAt != nil && !now.Before(*failedAt) && now.Sub(*failedAt) < time.Minute
				candidates = append(candidates, remoteCheckSpriteCandidate{
					runnerID:      rview.RunnerID,
					machineID:     rview.MachineID,
					name:          rview.Hostname,
					projectScoped: rview.Scope != "organization",
					taggedCheck:   runnerauth.HasCheckWorkerTag(rview.Tags),
					paused:        paused,
					pending:       pending,
					wakeFailed:    wakeFailed,
					used:          rview.Used,
					capacityLimit: rview.CapacityLimit,
				})
			}
			if len(page) < corestore.MaxPageSize {
				break
			}
		}
		if len(candidates) == 0 {
			return nil
		}
		var untaggedIDs []string
		for _, candidate := range candidates {
			if !candidate.taggedCheck {
				untaggedIDs = append(untaggedIDs, candidate.runnerID)
			}
		}
		var remoteCheckRunners map[string]bool
		if len(untaggedIDs) > 0 {
			remoteCheckRunners, err = remoteStore.ListRemoteCheckRunners(ctx, untaggedIDs)
			if err != nil {
				return err
			}
		}
		hasCheckWorkers := false
		for _, candidate := range candidates {
			if candidate.taggedCheck || remoteCheckRunners[candidate.runnerID] {
				hasCheckWorkers = true
				break
			}
		}
		for _, candidate := range candidates {
			isCheckWorker := candidate.taggedCheck || remoteCheckRunners[candidate.runnerID]
			if hasCheckWorkers && !isCheckWorker {
				continue
			}
			if !candidate.paused {
				if isCheckWorker {
					if candidate.capacityLimit == 0 || candidate.used < candidate.capacityLimit {
						awakeOrPending++
					}
				} else if candidate.used < candidate.capacityLimit {
					awakeOrPending++
				}
				continue
			}
			if candidate.pending {
				awakeOrPending++
				continue
			}
			if candidate.wakeFailed {
				continue
			}
			sleeping = append(sleeping, sleepingSprite{
				runnerID:      candidate.runnerID,
				machineID:     candidate.machineID,
				name:          candidate.name,
				projectScoped: candidate.projectScoped,
			})
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	needed := int(claimable) - awakeOrPending
	if needed <= 0 || len(sleeping) == 0 {
		return 0, nil
	}
	allowed, err := s.deps.Budget.MonthlySpriteAllowed(ctx, scope, now)
	if err != nil || !allowed {
		return 0, err
	}
	slices.SortFunc(sleeping, func(a, b sleepingSprite) int {
		if a.projectScoped != b.projectScoped {
			if a.projectScoped {
				return -1
			}
			return 1
		}
		if n := strings.Compare(a.name, b.name); n != 0 {
			return n
		}
		return strings.Compare(a.runnerID, b.runnerID)
	})
	client := s.spriteWakeHTTPClient()
	woken := 0
	attempts := 0
	for _, item := range sleeping {
		if woken >= needed || attempts >= needed {
			break
		}
		secretScope, envelope, err := s.SpriteWakeSecret(ctx, nil, scope, item.name)
		if errors.Is(err, corestore.ErrNotFound) {
			continue
		}
		if err != nil {
			return woken, err
		}
		attempts++
		started, err := s.wakeSpriteRunnerWithSecret(ctx, scope, secretScope, &client, item.name, envelope)
		if err != nil {
			return woken, err
		}
		failedAt := ""
		if !started {
			failedAt = hubapi.FormatHubTime(s.deps.Clock())
		}
		candidate := spriteWakeCandidate{
			runnerID:    item.runnerID,
			machineID:   item.machineID,
			name:        item.name,
			secretScope: secretScope,
			envelope:    envelope,
		}
		if err := s.recordSpriteWakeFacts(ctx, scope, candidate, failedAt, started); err != nil {
			return woken, err
		}
		if started {
			woken++
		}
	}
	return woken, nil
}

func (s *SpriteService) WakeSpriteRunnerIfPaused(ctx context.Context, scope hubscope.NativeScope, runnerID string) (bool, error) {
	runnerID = strings.TrimSpace(runnerID)
	if s.deps.SecretKeys == nil || runnerID == "" {
		return false, nil
	}
	now := s.deps.Clock()
	var (
		machineID  tracker.MachineID
		name       string
		shouldWake bool
	)
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		identity, err := r.RunnerIdentity(ctx, runnerID)
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if identity.State != "active" || identity.RemovedAt != nil || !identity.ExpiresAt.After(now) {
			return nil
		}
		if now.Sub(identity.LastHeartbeatAt) < SpriteRunnerIdle {
			return nil
		}
		machine, err := r.Machine(ctx, string(identity.MachineID))
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if machine.SpriteName == "" || machine.SpriteName != machine.Hostname || !sprites.ValidSlug(machine.SpriteName) {
			return nil
		}
		if machine.SpriteWokenAt != nil && !now.Before(*machine.SpriteWokenAt) && now.Sub(*machine.SpriteWokenAt) < spriteRunningCheckWakeCooldown {
			return nil
		}
		if machine.SpriteWakeFailedAt != nil && !now.Before(*machine.SpriteWakeFailedAt) && now.Sub(*machine.SpriteWakeFailedAt) < time.Minute {
			return nil
		}
		machineID = identity.MachineID
		name = machine.SpriteName
		shouldWake = true
		return nil
	})
	if err != nil || !shouldWake {
		return false, err
	}
	allowed, err := s.deps.Budget.MonthlySpriteAllowed(ctx, scope, now)
	if err != nil || !allowed {
		return false, err
	}
	secretScope, envelope, err := s.SpriteWakeSecret(ctx, nil, scope, name)
	if errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	client := s.spriteWakeHTTPClient()
	started, err := s.wakeSpriteRunnerWithSecret(ctx, scope, secretScope, &client, name, envelope)
	if err != nil {
		return false, err
	}
	failedAt := ""
	if !started {
		failedAt = hubapi.FormatHubTime(s.deps.Clock())
	}
	candidate := spriteWakeCandidate{
		runnerID:    runnerID,
		machineID:   machineID,
		name:        name,
		secretScope: secretScope,
		envelope:    envelope,
	}
	if err := s.recordSpriteWakeFacts(ctx, scope, candidate, failedAt, started); err != nil {
		return false, err
	}
	return started, nil
}

func (s *SpriteService) WakeOrganizationSpritesForUpdate(ctx context.Context, scope hubscope.NativeScope) (int, error) {
	if s.deps.SecretKeys == nil {
		return 0, nil
	}
	now := s.deps.Clock()
	type sleepingPoolSprite struct {
		runnerID  string
		machineID tracker.MachineID
		name      string
	}
	var sleeping []sleepingPoolSprite
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return nil
		}
		if _, err := owner.SpritePool(ctx); errors.Is(err, corestore.ErrNotFound) {
			return nil
		} else if err != nil {
			return err
		}
		members, err := owner.SpritePoolMembers(ctx)
		if err != nil {
			return err
		}
		for _, member := range members {
			if member.State != "enrolled" || member.RunnerID == "" {
				continue
			}
			identity, err := r.RunnerIdentity(ctx, member.RunnerID)
			if errors.Is(err, corestore.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if identity.State != "active" || identity.RemovedAt != nil || !identity.ExpiresAt.After(now) {
				continue
			}
			if now.Sub(identity.LastHeartbeatAt) < SpriteRunnerIdle {
				continue
			}
			machine, err := r.Machine(ctx, string(identity.MachineID))
			if errors.Is(err, corestore.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if machine.SpriteName == "" || machine.SpriteName != machine.Hostname || !sprites.ValidSlug(machine.SpriteName) {
				continue
			}
			if machine.SpriteWokenAt != nil && !now.Before(*machine.SpriteWokenAt) && now.Sub(*machine.SpriteWokenAt) < time.Minute {
				continue
			}
			if machine.SpriteWakeFailedAt != nil && !now.Before(*machine.SpriteWakeFailedAt) && now.Sub(*machine.SpriteWakeFailedAt) < time.Minute {
				continue
			}
			sleeping = append(sleeping, sleepingPoolSprite{
				runnerID:  member.RunnerID,
				machineID: identity.MachineID,
				name:      machine.SpriteName,
			})
		}
		return nil
	})
	if err != nil || len(sleeping) == 0 {
		return 0, err
	}
	allowed, err := s.deps.Budget.MonthlySpriteAllowed(ctx, scope, now)
	if err != nil || !allowed {
		return 0, err
	}
	slices.SortFunc(sleeping, func(a, b sleepingPoolSprite) int {
		if n := strings.Compare(a.name, b.name); n != 0 {
			return n
		}
		return strings.Compare(a.runnerID, b.runnerID)
	})
	client := s.spriteWakeHTTPClient()
	woken := 0
	for _, item := range sleeping {
		if ctx.Err() != nil {
			return woken, ctx.Err()
		}
		secretScope, envelope, err := s.SpriteWakeSecret(ctx, nil, scope, item.name)
		if errors.Is(err, corestore.ErrNotFound) {
			continue
		}
		if err != nil {
			return woken, err
		}
		started, err := s.wakeSpriteRunnerWithSecret(ctx, scope, secretScope, &client, item.name, envelope)
		if err != nil {
			return woken, err
		}
		failedAt := ""
		if !started {
			failedAt = hubapi.FormatHubTime(s.deps.Clock())
		}
		candidate := spriteWakeCandidate{
			runnerID:    item.runnerID,
			machineID:   item.machineID,
			name:        item.name,
			secretScope: secretScope,
			envelope:    envelope,
		}
		if err := s.recordSpriteWakeFacts(ctx, scope, candidate, failedAt, started); err != nil {
			return woken, err
		}
		if started {
			woken++
		}
	}
	return woken, nil
}

func (s *SpriteService) WakeOrganizationSpriteRunners(ctx context.Context, scope hubscope.NativeScope) (int, error) {
	type target struct {
		project tracker.ProjectID
		state   string
		rank    int64
	}
	type remoteCheckTarget struct {
		project tracker.ProjectID
		rank    int64
	}
	var targets []target
	var remoteCheckTargets []remoteCheckTarget
	now := s.deps.Clock()
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		remoteStore, hasRemoteStore := r.(leasestore.RemoteCheckJobStore)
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
				record, err := r.ProjectRecord(ctx, project.ID)
				if err != nil {
					return err
				}
				for _, state := range record.States {
					if !state.Dispatchable || state.Terminal {
						continue
					}
					candidates, err := r.CandidatePage(ctx, claimstore.CandidateQuery{ProjectID: project.ID, Scope: string(project.ID), States: []string{state.Name}, AvailableAt: now, Limit: 1})
					if err != nil {
						return err
					}
					if len(candidates.Items) > 0 {
						targets = append(targets, target{project: project.ID, state: state.Name, rank: project.SchedulingRank})
					}
				}
				if hasRemoteStore {
					claimable, err := remoteStore.CountClaimableRemoteCheckJobs(ctx, project.ID, "linux", now, 1)
					if err != nil {
						return err
					}
					if claimable > 0 {
						remoteCheckTargets = append(remoteCheckTargets, remoteCheckTarget{project: project.ID, rank: project.SchedulingRank})
					}
				}
			}
			if len(page) < corestore.MaxPageSize {
				break
			}
			next := page[len(page)-1].ID
			if next <= after {
				return corestore.ErrInvalidCursor
			}
			after = next
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	slices.SortFunc(targets, func(a, b target) int {
		if a.rank < b.rank {
			return -1
		}
		if a.rank > b.rank {
			return 1
		}
		if n := strings.Compare(string(a.project), string(b.project)); n != 0 {
			return n
		}
		return strings.Compare(a.state, b.state)
	})
	slices.SortFunc(remoteCheckTargets, func(a, b remoteCheckTarget) int {
		if a.rank < b.rank {
			return -1
		}
		if a.rank > b.rank {
			return 1
		}
		return strings.Compare(string(a.project), string(b.project))
	})
	var errs []error
	total := 0
	for _, target := range targets {
		scope.Project = target.project
		count, err := s.WakeSpriteRunners(ctx, scope, target.state)
		total += count
		if err != nil {
			if ctx.Err() != nil {
				return total, err
			}
			errs = append(errs, err)
		}
	}
	for _, target := range remoteCheckTargets {
		scope.Project = target.project
		count, err := s.WakeSpriteRunnersForRemoteChecks(ctx, scope)
		total += count
		if err != nil {
			if ctx.Err() != nil {
				return total, err
			}
			errs = append(errs, err)
		}
	}
	return total, errors.Join(errs...)
}

func (s *SpriteService) recordSpriteWakeFacts(ctx context.Context, scope hubscope.NativeScope, candidate spriteWakeCandidate, failedAt string, started bool) error {
	now := s.deps.Clock()
	update := leasestore.SpriteWake{MachineID: string(candidate.machineID), RunnerID: candidate.runnerID, Name: candidate.name, ObservedAt: now}
	if failedAt != "" {
		value, err := time.Parse(time.RFC3339Nano, failedAt)
		if err != nil {
			return err
		}
		update.FailedAt = &value
	}
	if started {
		update.WokenAt = &now
	}
	return s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error { return w.UpdateMachineSpriteWake(ctx, update) })
}

func SpriteFactsForMachine(machine leasestore.Machine) runnerfleet.MachineSpriteFacts {
	var facts runnerfleet.MachineSpriteFacts
	if machine.SpriteName != "" {
		facts.Name = new(machine.SpriteName)
	}
	if machine.SpriteWokenAt != nil {
		facts.WokenAt = new(hubapi.FormatHubTime(*machine.SpriteWokenAt))
	}
	if machine.SpriteWakeFailedAt != nil {
		facts.WakeFailedAt = new(hubapi.FormatHubTime(*machine.SpriteWakeFailedAt))
	}
	return facts
}

func (s *SpriteService) ReadSpriteMachineFacts(ctx context.Context, organization tracker.OrganizationID, machine tracker.MachineID) (runnerfleet.MachineSpriteFacts, error) {
	var result runnerfleet.MachineSpriteFacts
	err := s.accessRead(ctx, organization, func(r tenantstore.Reader) error {
		row, err := r.Machine(ctx, string(machine))
		if err == nil {
			result = SpriteFactsForMachine(row)
		}
		return err
	})
	return result, err
}
