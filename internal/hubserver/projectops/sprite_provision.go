package projectops

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/coder/websocket"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/budget"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace/signing"
)

func (s *SpriteService) PoolSpriteToken(ctx context.Context, scope hubscope.NativeScope, name string) ([]byte, error) {
	var secret accessstore.Secret
	repository, ok := s.deps.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		owner, ok := r.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		actor, err := owner.SpritePoolAuthority(ctx, s.deps.Clock())
		if err != nil {
			return err
		}
		scope.Credential.ID = actor
		member, err := owner.SpriteMember(ctx, name)
		if err != nil {
			return err
		}
		if member.State == "deleted" {
			return corestore.ErrNotFound
		}
		scope.Project = tracker.ProjectID(member.TokenProjectID)
		secret, err = r.AccessSecret(ctx, scope.Project, flySpritesToken)
		if errors.Is(err, corestore.ErrNotFound) && scope.Project != "" {
			secret, err = r.AccessSecret(ctx, "", flySpritesToken)
		}
		if err != nil {
			return err
		}
		if secret.OrganizationSlug != member.ProviderOrganization {
			return sprites.ErrValidation
		}
		scope.Project = secret.ProjectID
		return accessstore.VerifySecret(s.deps.SecretKeys, secret)
	})
	if err != nil {
		return nil, err
	}
	if err := s.deps.Secrets.AuditSecretUse(ctx, scope, secret.Envelope.Version); err != nil {
		return nil, err
	}
	return s.deps.SecretKeys.Open(secret.Envelope, accessstore.SecretAAD(scope.Organization, scope.Project, flySpritesToken))
}

func (s *SpriteService) spritePoolClient() *http.Client {
	client := http.Client{}
	if s.deps.SpritesHTTPClient != nil {
		client = *s.deps.SpritesHTTPClient
	}
	client.Timeout = 0
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &client
}

const spritesAPIBetaVersion = "2026-12-01"

func (s *SpriteService) poolSpriteRequest(ctx context.Context, scope hubscope.NativeScope, name, method, path string, body []byte) (*http.Response, error) {
	return s.poolSpriteHTTPRequest(ctx, scope, name, method, path, body, false)
}

func (s *SpriteService) poolSpriteBetaRequest(ctx context.Context, scope hubscope.NativeScope, name, method, path string, body []byte) (*http.Response, error) {
	return s.poolSpriteHTTPRequest(ctx, scope, name, method, path, body, true)
}

func (s *SpriteService) poolSpriteHTTPRequest(ctx context.Context, scope hubscope.NativeScope, name, method, path string, body []byte, beta bool) (*http.Response, error) {
	if method == http.MethodDelete {
		return nil, sprites.ErrDeleteForbidden
	}
	if method != http.MethodGet {
		allowed, err := s.deps.Budget.MonthlySpriteAllowed(ctx, scope, s.deps.Clock())
		if err != nil {
			return nil, err
		}
		if !allowed {
			return nil, s.deps.Runtime.ProviderWait("provider_capacity", "Monthly Sprite budget is exhausted")
		}
	}
	token, err := s.PoolSpriteToken(ctx, scope, name)
	if err != nil {
		return nil, err
	}
	defer clear(token)
	request, err := http.NewRequestWithContext(ctx, method, "https://api.sprites.dev/v1/sprites"+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+string(token))
	defer request.Header.Del("Authorization")
	if len(body) > 0 || method != http.MethodGet {
		request.Header.Set("Content-Type", "application/json")
	}
	if beta {
		request.Header.Set("Sprites-Api-Beta", spritesAPIBetaVersion)
	}
	response, err := s.spritePoolClient().Do(request)
	if err != nil {
		return nil, sprites.ErrValidation
	}
	return response, nil
}

func (s *SpriteService) CreatePoolSprite(ctx context.Context, scope hubscope.NativeScope, settings sprites.PoolSettings, allowOrganization bool) (bool, error) {
	return s.CreatePoolSpriteWithNames(ctx, scope, settings, allowOrganization, sprites.NewNameGenerator(rand.IntN))
}

func (s *SpriteService) CreatePoolSpriteWithNames(ctx context.Context, scope hubscope.NativeScope, settings sprites.PoolSettings, allowOrganization bool, names *sprites.NameGenerator) (bool, error) {
	if !s.deps.HostedEnabled || settings.MaxRunners == 0 {
		return false, nil
	}
	if _, err := s.poolSpriteTokenAvailable(ctx, scope); err != nil {
		return false, err
	}
	created := false
	for {
		name, err := names.Next(func(name string) (bool, error) {
			var exists bool
			err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
				owner, ok := r.(postgres.SpriteReader)
				if !ok {
					return hubapi.NativeWorkItemStorageUnavailable()
				}
				_, err := owner.SpriteMember(ctx, name)
				exists = err == nil
				if errors.Is(err, corestore.ErrNotFound) {
					return nil
				}
				return err
			})
			return exists, err
		})
		if err != nil {
			return created, err
		}
		reserved, err := s.CreatePoolSpriteNamed(ctx, scope, settings, allowOrganization, name)
		created = created || reserved
		if !errors.Is(err, sprites.ErrNameTaken) {
			return created, err
		}
	}
}

func (s *SpriteService) CreatePoolSpriteNamed(ctx context.Context, scope hubscope.NativeScope, settings sprites.PoolSettings, allowOrganization bool, name string) (bool, error) {
	scope.Project = ""
	now := s.deps.Clock()
	placement, err := s.deps.Placement.ReadOrganizationPlacementSnapshot(ctx, scope, now)
	if err != nil {
		return false, err
	}
	projects, err := s.readSpriteAllocationProjects(ctx, scope)
	if err != nil {
		return false, err
	}
	allocationRevision := tracker.Revision(0)
	for _, project := range projects {
		selected := scope
		selected.Project = project
		allocation, err := s.readSpriteAllocationController(ctx, selected)
		if err != nil {
			return false, err
		}
		if allocation.Shortfall <= 0 {
			continue
		}
		valid := false
		err = s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
			var err error
			valid, err = s.ProjectSpriteAllocationAuthority(ctx, r, selected)
			return err
		})
		if err != nil {
			return false, err
		}
		if !valid {
			continue
		}
		decision, err := s.deps.Budget.CheckMonthlyBudgetTenant(ctx, selected, budget.CostExposure{SpriteInfrastructure: true}, false, now)
		if err != nil {
			return false, err
		}
		if !decision.Allowed {
			continue
		}
		scope.Project = project
		settings.MinRunners = allocation.DesiredCount
		allocationRevision = allocation.Revision
		break
	}
	if scope.Project == "" && !allowOrganization {
		return false, nil
	}
	token, err := s.deps.Runtime.GenerateToken()
	if err != nil {
		return false, err
	}
	enrollment := runnerauth.Enrollment{ID: hubapi.NewID("enrollment"), Token: token, ExpiresAt: now.Add(runnerauth.MaxEnrollmentTTL)}
	reserved := false
	err = s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		owner, ok := w.(postgres.SpriteWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		actor, err := owner.SpritePoolAuthority(ctx, s.deps.Clock())
		if err != nil {
			return err
		}
		scope.Credential.ID = actor
		pool, err := owner.SpritePool(ctx)
		if err != nil {
			return err
		}
		if pool.Revision != settings.Revision {
			return nil
		}
		members, err := readSpriteMembers(ctx, owner)
		if err != nil {
			return err
		}
		count, ownerCount := 0, 0
		for _, member := range members {
			if member.State != "deleted" {
				count++
				if member.AllocationProjectID == string(scope.Project) {
					ownerCount++
				}
			}
		}
		ceiling := int(pool.MaxRunners)
		if count >= ceiling {
			return nil
		}
		if _, err := owner.SpriteMember(ctx, name); err == nil {
			return sprites.ErrNameTaken
		} else if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if scope.Project != "" {
			allocation, _, err := ProjectSpriteAllocationRecord(ctx, w, scope)
			if err != nil {
				return err
			}
			if allocation.Revision != allocationRevision {
				return corestore.ErrRevisionConflict
			}
			valid, err := s.ProjectSpriteAllocationAuthority(ctx, w, scope)
			if err != nil {
				return err
			}
			if !valid {
				return nil
			}
			settings.MinRunners = allocation.DesiredCount
		}
		allowed, err := s.spriteMonthlyAllowedRecord(ctx, w, scope, s.deps.Clock())
		if err != nil {
			return err
		}
		if !allowed {
			return nil
		}
		input := sprites.ScaleInput{Depth: placement.SpriteTarget, Free: placement.SpriteFree, Pending: placement.Pending, Floor: settings.MinRunners, Ceiling: ceiling, Count: ownerCount, CreateLimit: placement.ProviderFree}
		decision, err := s.spriteMonthlyDecisionRecord(ctx, w, scope, false, s.deps.Clock())
		if err != nil {
			return err
		}
		if !decision.Allowed {
			input.CreateLimit = new(placement.Provisionable)
		}
		providerFree, known, err := s.spritePoolProviderFree(ctx, w, scope, count, s.deps.Clock())
		if err != nil {
			return err
		}
		if scope.Project != "" {
			input.CreateLimit = nil
			input.Depth, input.Free, input.Pending = 0, 0, 0
		} else if placement.Policy.Mode == "local_first" {
			input.Floor = min(input.Floor, placement.Policy.OverflowSlots)
		}
		if known && (input.CreateLimit == nil || providerFree < *input.CreateLimit) {
			input.CreateLimit = new(providerFree)
		}
		if !decision.Allowed && scope.Project != "" {
			input.CreateLimit = new(0)
		}
		input.Ceiling = min(input.Ceiling, ownerCount+ceiling-count)
		if sprites.DecideScale(input).Create == 0 {
			return nil
		}
		secret, err := w.AccessSecret(ctx, "", flySpritesToken)
		if err != nil {
			return err
		}
		if err := accessstore.VerifySecret(s.deps.SecretKeys, secret); err != nil {
			return err
		}
		enrollmentScope := "organization"
		var projectIDs []tracker.ProjectID
		if scope.Project != "" {
			enrollmentScope = "projects"
			projectIDs = []tracker.ProjectID{scope.Project}
		}
		if err := w.CreateRunnerEnrollment(ctx, runnerstore.Enrollment{OrganizationID: scope.Organization, ID: enrollment.ID, TokenHash: apikey.HashToken(token), Scope: enrollmentScope, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events, runnerauth.Collaborate}, ProjectIDs: projectIDs, CreatedAt: now, ExpiresAt: enrollment.ExpiresAt, CreatedBy: actor}); err != nil {
			return err
		}
		if err := w.CreateRunnerSpriteMembership(ctx, runnerstore.SpriteMembership{OrganizationID: scope.Organization, Name: name, ProviderOrganization: secret.OrganizationSlug, EnrollmentID: enrollment.ID, State: "bootstrapping", IdleSince: now, CreatedAt: now, AllocationProjectID: scope.Project, AllocationRevision: int64(allocationRevision)}); errors.Is(err, corestore.ErrUniqueViolation) {
			return sprites.ErrNameTaken
		} else if err != nil {
			return err
		}
		if err := s.deps.Runtime.ApplyRunnerTenantUsage(ctx, w, now, enrollment.ID, false, false); err != nil {
			return err
		}
		reserved = true
		return nil
	})
	if err != nil || !reserved {
		return false, err
	}

	member := SpritePoolMember{AllocationProjectID: scope.Project, Name: name, State: "bootstrapping", EnrollmentID: enrollment.ID}
	if err := s.requireSpriteMemberWanted(ctx, scope, name); err != nil {
		return true, s.cancelPoolSpriteReservation(ctx, scope, member, err)
	}
	err = s.bootstrapPoolSprite(ctx, scope, member, settings, enrollment)
	if err == nil {
		return true, nil
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if errors.Is(err, sprites.ErrNameTaken) {
		if cancelErr := s.cancelPoolSpriteReservation(cleanup, scope, member, err); cancelErr != nil {
			return true, cancelErr
		}
		return true, sprites.ErrNameTaken
	}
	stale := errors.Is(err, errSpriteReservationStale)
	failure := "Sprite provisioning did not complete; check customer setup and retry\n"
	if stale {
		failure = errSpriteReservationStale.Error() + "; its reservation was released\n"
	} else if errors.Is(err, sprites.ErrTokenRejected) {
		failure = sprites.ErrTokenRejected.Error() + "\n"
	} else if errors.Is(err, sprites.ErrBilling) {
		failure = sprites.ErrBilling.Error() + "\n"
	}
	markErr := s.RetirePoolSpriteReservation(cleanup, scope, name, failure, !stale)
	if stale {
		err = nil
	}
	return true, errors.Join(err, markErr)
}

func (s *SpriteService) requireSpriteMemberWanted(ctx context.Context, scope hubscope.NativeScope, name string) error {
	var wanted bool
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		var err error
		wanted, err = spriteMemberWantedRecord(ctx, r, name)
		return err
	})
	if err == nil && !wanted {
		return errSpriteReservationStale
	}
	return err
}

func (s *SpriteService) cancelPoolSpriteReservation(ctx context.Context, scope hubscope.NativeScope, member SpritePoolMember, cause error) error {
	if !errors.Is(cause, errSpriteReservationStale) && !errors.Is(cause, sprites.ErrNameTaken) {
		return errors.Join(cause, s.RetirePoolSpriteReservation(ctx, scope, member.Name, "Sprite provisioning did not start\n", false))
	}
	return s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		owner, ok := w.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		row, err := owner.SpriteMember(ctx, member.Name)
		if err != nil {
			return err
		}
		if row.EnrollmentID != member.EnrollmentID {
			return corestore.ErrRevisionConflict
		}
		updated, err := w.RunnerSpriteMembershipByEnrollment(ctx, row.EnrollmentID)
		if err != nil {
			return err
		}
		if updated.EnrollmentID != member.EnrollmentID {
			return corestore.ErrRevisionConflict
		}
		if updated.State != "bootstrapping" && updated.State != "deleting" {
			return nil
		}
		enrollment, err := w.RunnerEnrollment(ctx, updated.EnrollmentID)
		if err != nil {
			return err
		}
		if enrollment.RedeemedAt == nil && enrollment.RevokedAt == nil {
			if err := w.RevokeRunnerEnrollment(ctx, enrollment.ID, s.deps.Clock()); err != nil {
				return err
			}
		}
		if spriteMemberRowNeedsSigningKeyCleanup(spriteMemberFromMembership(updated)) {
			updated.State = "deleting"
		} else {
			updated.State = "deleted"
		}
		updated.BootstrapLog += cause.Error() + " before paid creation; its reservation was cancelled\n"
		return w.UpdateRunnerSpriteMembership(ctx, updated)
	})
}

func spritePoolMemberNeedsSigningKeyCleanup(member SpritePoolMember) bool {
	return member.SigningKeyState != "" && member.SigningKeyState != "cleaned"
}

func spriteMemberRowNeedsSigningKeyCleanup(row postgres.SpriteMember) bool {
	if row.SigningKeyState == "cleaned" {
		return false
	}
	return row.SigningKeyGithubID > 0 || (strings.TrimSpace(row.SigningKeyFingerprint) != "" && row.SigningKeyState != "")
}

func (s *SpriteService) RetirePoolSpriteReservation(ctx context.Context, scope hubscope.NativeScope, name, log string, failed bool) error {
	_, err := s.retirePoolSpriteReservation(ctx, scope, name, log, failed, true)
	return err
}

func (s *SpriteService) retirePoolSpriteReservation(ctx context.Context, scope hubscope.NativeScope, name, log string, failed, runCleanup bool) (bool, error) {
	needsSigningCleanup := false
	err := s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		owner, ok := w.(postgres.SpriteWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		row, err := owner.SpriteMember(ctx, name)
		if err != nil {
			return err
		}
		lockedMembership, err := w.RunnerSpriteMembershipByEnrollment(ctx, row.EnrollmentID)
		if err != nil {
			return err
		}
		row = spriteMemberFromMembership(lockedMembership)
		if row.State != "bootstrapping" {
			return nil
		}
		updated := lockedMembership
		updated.State = "deleting"
		updated.BootstrapLog += log
		if spriteMemberRowNeedsSigningKeyCleanup(row) {
			needsSigningCleanup = true
			if updated.SigningKeyState != "cleanup_uncertain" && updated.SigningKeyState != "creating" {
				if updated.SigningKeyGitHubID <= 0 {
					updated.SigningKeyState = "cleanup_uncertain"
				} else {
					updated.SigningKeyState = "cleanup_pending"
				}
				now := s.deps.Clock()
				updated.SigningKeyUpdatedAt = &now
			}
		}
		if err := w.UpdateRunnerSpriteMembership(ctx, updated); err != nil {
			return err
		}
		if !failed || row.AllocationProjectID == "" {
			return nil
		}
		allocation, err := owner.SpriteAllocation(ctx, tracker.ProjectID(row.AllocationProjectID))
		if errors.Is(err, corestore.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if allocation.Revision != row.AllocationRevision {
			return nil
		}
		return owner.RecordSpriteProvisionFailure(ctx, tracker.ProjectID(row.AllocationProjectID), row.AllocationRevision)
	})
	if err != nil || !needsSigningCleanup || !runCleanup {
		return false, err
	}
	cleanupErr := s.RetirePoolSpriteMember(ctx, scope, name)
	if errors.Is(cleanupErr, ErrSpriteMemberDraining) {
		return false, nil
	}
	return true, cleanupErr
}

func (s *SpriteService) poolSpriteTokenAvailable(ctx context.Context, scope hubscope.NativeScope) (bool, error) {
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error { _, err := r.AccessSecret(ctx, "", flySpritesToken); return err })
	return err == nil, err
}

func (s *SpriteService) createOrForkPoolSprite(ctx context.Context, scope hubscope.NativeScope, memberName string, settings sprites.PoolSettings) error {
	if settings.TemplateSprite != "" {
		return s.forkPoolSprite(ctx, scope, memberName, settings)
	}
	body, err := json.Marshal(struct {
		Name string `json:"name"`
	}{Name: memberName})
	if err != nil {
		return err
	}
	response, err := s.poolSpriteRequest(ctx, scope, memberName, http.MethodPost, "", body)
	if err != nil {
		return err
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()
	if response.StatusCode == http.StatusConflict {
		return sprites.ErrNameTaken
	}
	if response.StatusCode == http.StatusBadRequest && readErr == nil && isSpriteNameTakenPayload(data) {
		return sprites.ErrNameTaken
	}
	if response.StatusCode != http.StatusCreated {
		return sprites.ResponseError(response.StatusCode)
	}
	var created struct {
		Name string `json:"name"`
	}
	if readErr != nil || json.Unmarshal(data, &created) != nil || created.Name != memberName {
		return sprites.ErrValidation
	}
	return nil
}

type spriteCheckpoint struct {
	ID         string     `json:"id"`
	Comment    string     `json:"comment"`
	CreateTime *time.Time `json:"create_time"`
}

func checkpointIndicatesPerMemberState(checkpoint spriteCheckpoint) bool {
	comment := strings.ToLower(strings.TrimSpace(checkpoint.Comment))
	return strings.Contains(comment, "recovery") || strings.Contains(comment, "customer bootstrap") || strings.Contains(comment, "signing")
}

func memberHasSigningKeyHistory(row postgres.SpriteMember) bool {
	return row.SigningKeyState != "" ||
		row.SigningKeyGithubID > 0 ||
		strings.TrimSpace(row.SigningKeyFingerprint) != "" ||
		row.SigningKeyUpdatedAt != nil
}

func checkpointEligibleForFork(checkpoint spriteCheckpoint) bool {
	comment := strings.ToLower(strings.TrimSpace(checkpoint.Comment))
	if comment == "" {
		return false
	}
	if checkpointIndicatesPerMemberState(checkpoint) {
		return false
	}
	for field := range strings.FieldsSeq(comment) {
		if strings.Trim(field, ".,:;()[]{}\"'`") == "template" {
			return true
		}
	}
	return false
}

func latestSpriteCheckpointID(data []byte) (string, error) {
	return selectEligibleSpriteCheckpointIDBefore(data, "", nil)
}

func selectEligibleSpriteCheckpointID(data []byte, explicitID string) (string, error) {
	return selectEligibleSpriteCheckpointIDBefore(data, explicitID, nil)
}

func selectEligibleSpriteCheckpointIDBefore(data []byte, explicitID string, before *time.Time) (string, error) {
	var checkpoints []spriteCheckpoint
	if err := json.Unmarshal(data, &checkpoints); err != nil {
		return "", sprites.ErrValidation
	}
	cutoff := before
	for _, checkpoint := range checkpoints {
		if !checkpointIndicatesPerMemberState(checkpoint) {
			continue
		}
		if checkpoint.CreateTime == nil {
			return "", sprites.ErrValidation
		}
		if cutoff == nil || checkpoint.CreateTime.Before(*cutoff) {
			t := *checkpoint.CreateTime
			cutoff = &t
		}
	}
	eligible := func(checkpoint spriteCheckpoint) bool {
		if !checkpointEligibleForFork(checkpoint) {
			return false
		}
		if cutoff != nil {
			return checkpoint.CreateTime != nil && checkpoint.CreateTime.Before(*cutoff)
		}
		return true
	}
	explicit := strings.TrimSpace(explicitID)
	if explicit != "" {
		for _, checkpoint := range checkpoints {
			if strings.TrimSpace(checkpoint.ID) == explicit {
				if !eligible(checkpoint) {
					return "", sprites.ErrValidation
				}
				return explicit, nil
			}
		}
		return "", sprites.ErrValidation
	}
	var bestID string
	var bestTime time.Time
	hasBestTime := false
	for _, checkpoint := range checkpoints {
		id := strings.TrimSpace(checkpoint.ID)
		if id == "" || !eligible(checkpoint) {
			continue
		}
		if bestID == "" {
			bestID = id
			if checkpoint.CreateTime != nil {
				bestTime = *checkpoint.CreateTime
				hasBestTime = true
			}
			continue
		}
		if checkpoint.CreateTime != nil && (!hasBestTime || checkpoint.CreateTime.After(bestTime)) {
			bestID = id
			bestTime = *checkpoint.CreateTime
			hasBestTime = true
		}
	}
	if bestID == "" {
		return "", sprites.ErrValidation
	}
	return bestID, nil
}

func (s *SpriteService) resolveTemplateCheckpointID(ctx context.Context, scope hubscope.NativeScope, memberName string, settings sprites.PoolSettings) (string, error) {
	var before *time.Time
	if repository, ok := s.deps.Repository.(tenantstore.SnapshotRepository); ok {
		if err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			owner, ok := r.(postgres.SpriteReader)
			if !ok {
				return nil
			}
			row, err := owner.SpriteMember(ctx, settings.TemplateSprite)
			if errors.Is(err, corestore.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			if memberHasSigningKeyHistory(row) {
				if row.CreatedAt.IsZero() && row.SigningKeyUpdatedAt == nil {
					return sprites.ErrValidation
				}
				cutoff := row.CreatedAt
				if cutoff.IsZero() || (row.SigningKeyUpdatedAt != nil && row.SigningKeyUpdatedAt.Before(cutoff)) {
					cutoff = *row.SigningKeyUpdatedAt
				}
				before = &cutoff
			}
			return nil
		}); err != nil {
			return "", err
		}
	}
	response, err := s.poolSpriteBetaRequest(ctx, scope, memberName, http.MethodGet, "/"+url.PathEscape(settings.TemplateSprite)+"/checkpoints", nil)
	if err != nil {
		return "", err
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return "", sprites.ResponseError(response.StatusCode)
	}
	if readErr != nil {
		return "", sprites.ErrValidation
	}
	return selectEligibleSpriteCheckpointIDBefore(data, settings.SourceCheckpointID, before)
}

func isSpriteNameTakenPayload(data []byte) bool {
	var failure struct {
		Code    string `json:"code"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(data, &failure) != nil {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(failure.Code), "ephemeral_disk") {
		return false
	}
	combined := strings.ToLower(failure.Code + " " + failure.Error + " " + failure.Message)
	return strings.Contains(combined, "already exists") || strings.Contains(combined, "already taken") || strings.Contains(combined, "already_exists")
}

func parseSpriteForkStream(data []byte, expectedName string) error {
	forked := false
	for line := range strings.SplitSeq(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var event struct {
			Type       string `json:"type"`
			SpriteName string `json:"sprite_name"`
			Sprite     *struct {
				Name string `json:"name"`
			} `json:"sprite"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal([]byte(trimmed), &event); err != nil {
			return sprites.ErrValidation
		}
		switch event.Type {
		case "error":
			if event.Error != nil {
				combined := strings.ToLower(event.Error.Code + " " + event.Error.Message)
				if strings.Contains(combined, "already exists") || strings.Contains(combined, "already taken") || strings.Contains(combined, "already_exists") {
					return sprites.ErrNameTaken
				}
			}
			return sprites.ErrValidation
		case "fork":
			name := event.SpriteName
			if name == "" && event.Sprite != nil {
				name = event.Sprite.Name
			}
			if name != expectedName {
				return sprites.ErrValidation
			}
			forked = true
		}
	}
	if !forked {
		return sprites.ErrValidation
	}
	return nil
}

func (s *SpriteService) forkPoolSprite(ctx context.Context, scope hubscope.NativeScope, memberName string, settings sprites.PoolSettings) error {
	checkpointID, err := s.resolveTemplateCheckpointID(ctx, scope, memberName, settings)
	if err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		ID            string `json:"id"`
		NewSpriteName string `json:"new_sprite_name"`
	}{
		ID:            checkpointID,
		NewSpriteName: memberName,
	})
	if err != nil {
		return err
	}
	response, err := s.poolSpriteBetaRequest(ctx, scope, memberName, http.MethodPost, "/"+url.PathEscape(settings.TemplateSprite)+"/fork", body)
	if err != nil {
		return err
	}
	data, readErr := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()
	if response.StatusCode == http.StatusConflict {
		if readErr == nil && isSpriteNameTakenPayload(data) {
			return sprites.ErrNameTaken
		}
		return sprites.ResponseError(http.StatusConflict)
	}
	if response.StatusCode == http.StatusBadRequest && readErr == nil && isSpriteNameTakenPayload(data) {
		return sprites.ErrNameTaken
	}
	if response.StatusCode != http.StatusOK {
		return sprites.ResponseError(response.StatusCode)
	}
	if readErr != nil {
		return sprites.ErrValidation
	}
	return parseSpriteForkStream(data, memberName)
}

func (s *SpriteService) bootstrapPoolSprite(ctx context.Context, scope hubscope.NativeScope, member SpritePoolMember, settings sprites.PoolSettings, enrollment runnerauth.Enrollment) error {
	version := "v" + strings.TrimPrefix(s.deps.Version, "v")
	if !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`).MatchString(version) {
		return hubapi.NativePublicInvalid("Sprite provisioning requires a Hub built from a pinned release")
	}
	if err := s.createOrForkPoolSprite(ctx, scope, member.Name, settings); err != nil {
		return err
	}
	if err := s.requireSpriteMemberWanted(ctx, scope, member.Name); err != nil {
		return err
	}
	command := "detent hub runner register --url " + sprites.ShellQuote(s.deps.HostedPublicURL) + " --organization " + sprites.ShellQuote(string(scope.Organization)) + " --name " + sprites.ShellQuote(member.Name) + " --capacity 1 --isolation-tier " + sprites.ShellQuote(settings.IsolationTier) + " --token " + sprites.ShellQuote(enrollment.Token)
	var script string
	if settings.TemplateSprite != "" {
		script = sprites.ForkBootstrapScript(scope.Organization, s.deps.HostedPublicURL, settings.Bootstrap, command, version)
	} else {
		script = sprites.BootstrapScript(scope.Organization, s.deps.HostedPublicURL, settings.Bootstrap, command, version)
	}
	log, execErr := s.execPoolSprite(ctx, scope, member.Name, []byte(script))
	if execErr != nil {
		log += "Bootstrap did not complete\n"
	}
	if err := s.updateSpritePoolMember(ctx, scope, member.Name, func(current *runnerstore.SpriteMembership) error {
		if current.EnrollmentID != member.EnrollmentID {
			return corestore.ErrRevisionConflict
		}
		current.BootstrapLog = log
		return nil
	}); err != nil {
		return errors.Join(execErr, err)
	}
	if execErr != nil {
		return execErr
	}
	if err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
		enrollment, err := r.RunnerEnrollment(ctx, member.EnrollmentID)
		if err != nil {
			return err
		}
		if enrollment.RunnerID == "" || enrollment.RevokedAt != nil {
			return corestore.ErrNotFound
		}
		runner, err := r.RunnerIdentity(ctx, enrollment.RunnerID)
		if err != nil {
			return err
		}
		if runner.EnrollmentID != member.EnrollmentID || runner.RemovedAt != nil {
			return corestore.ErrNotFound
		}
		credential, err := r.AccessCredential(ctx, runner.TokenID)
		if err != nil {
			return err
		}
		now := s.deps.Clock()
		if credential.RevokedAt != nil || credential.ExpiresAt != nil && !credential.ExpiresAt.After(now) {
			return corestore.ErrNotFound
		}
		machine, err := r.Machine(ctx, string(runner.MachineID))
		if err != nil {
			return err
		}
		if machine.SpriteName != member.Name || machine.Hostname != member.Name {
			return corestore.ErrNotFound
		}
		return nil
	}); err != nil {
		return err
	}
	if err := s.requireSpriteMemberWanted(ctx, scope, member.Name); err != nil {
		return err
	}
	response, err := s.poolSpriteRequest(ctx, scope, member.Name, http.MethodPost, "/"+member.Name+"/checkpoint", []byte(`{"comment":"Detent runner customer bootstrap"}`))
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return sprites.ErrValidation
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 1<<20))
	complete := false
	for {
		var event struct {
			Type string `json:"type"`
		}
		if err := decoder.Decode(&event); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return sprites.ErrValidation
		}
		if event.Type == "error" {
			return sprites.ErrValidation
		}
		complete = complete || event.Type == "complete"
	}
	if !complete {
		return sprites.ErrValidation
	}
	return s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		wanted, err := spriteMemberWantedRecord(ctx, w, member.Name)
		if err != nil {
			return err
		}
		if !wanted {
			return errSpriteReservationStale
		}
		owner, ok := w.(postgres.SpriteReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		row, err := owner.SpriteMember(ctx, member.Name)
		if err != nil {
			return err
		}
		if row.EnrollmentID != member.EnrollmentID {
			return corestore.ErrRevisionConflict
		}
		updated, err := w.RunnerSpriteMembershipByEnrollment(ctx, row.EnrollmentID)
		if err != nil {
			return err
		}
		if updated.EnrollmentID != member.EnrollmentID {
			return corestore.ErrRevisionConflict
		}
		if updated.State != "bootstrapping" {
			return errSpriteReservationStale
		}
		updated.State = "enrolled"
		updated.BootstrapLog += "Checkpoint completed\n"
		updated.IdleSince = s.deps.Clock()
		return w.UpdateRunnerSpriteMembership(ctx, updated)
	})
}

func (s *SpriteService) execPoolSprite(ctx context.Context, scope hubscope.NativeScope, name string, script []byte) (string, error) {
	defer clear(script)
	token, err := s.PoolSpriteToken(ctx, scope, name)
	if err != nil {
		return "", err
	}
	defer clear(token)
	query := url.Values{"cmd": {"bash", "-s"}, "stdin": {"true"}, "max_run_after_disconnect": {"1s"}}
	header := http.Header{"Authorization": {"Bearer " + string(token)}}
	defer header.Del("Authorization")
	conn, response, err := websocket.Dial(ctx, "wss://api.sprites.dev/v1/sprites/"+name+"/exec?"+query.Encode(), &websocket.DialOptions{HTTPClient: s.spritePoolClient(), HTTPHeader: header})
	if err != nil {
		if response != nil {
			_ = response.Body.Close()
		}
		return "", sprites.ErrValidation
	}
	defer func() {
		if err := conn.CloseNow(); err != nil {
			s.deps.Logger.Debug("close Sprite bootstrap connection", "error", err)
		}
	}()
	conn.SetReadLimit(1 << 20)
	input := append([]byte{0}, script...)
	defer clear(input)
	if err := conn.Write(ctx, websocket.MessageBinary, input); err != nil {
		return "", sprites.ErrValidation
	}
	if err := conn.Write(ctx, websocket.MessageBinary, []byte{4}); err != nil {
		return "", sprites.ErrValidation
	}
	var log strings.Builder
	pending := ""
	for {
		kind, data, err := conn.Read(ctx)
		if err != nil {
			return log.String(), sprites.ErrValidation
		}
		if kind == websocket.MessageText {
			var event struct {
				Type     string `json:"type"`
				ExitCode *int   `json:"exit_code"`
			}
			if json.Unmarshal(data, &event) == nil {
				if event.Type == "error" {
					return log.String(), sprites.ErrValidation
				}
				if event.Type == "exit" && event.ExitCode != nil {
					if *event.ExitCode != 0 {
						fmt.Fprintf(&log, "Bootstrap exited with code %d\n", *event.ExitCode)
						return log.String(), fmt.Errorf("sprite bootstrap exited with code %d", *event.ExitCode)
					}
					return log.String(), nil
				}
			}
		}
		if kind == websocket.MessageBinary && len(data) > 0 {
			if data[0] == 3 && len(data) == 2 {
				if data[1] != 0 {
					fmt.Fprintf(&log, "Bootstrap exited with code %d\n", data[1])
					return log.String(), fmt.Errorf("sprite bootstrap exited with code %d", data[1])
				}
				return log.String(), nil
			}
			if data[0] == 1 && log.Len() < 8192 {
				pending += string(data[1:])
				for {
					line, rest, found := strings.Cut(pending, "\n")
					if !found {
						break
					}
					pending = rest
					if safe := sprites.BootstrapDiagnostic(line); safe != "" && log.Len()+len(safe)+1 <= 8192 {
						log.WriteString(safe + "\n")
					}
				}
				if len(pending) > 256 {
					pending = ""
				}
			}
		}
	}
}

var ErrSpriteMemberDraining = errors.New("sprite member holds active work or pending durable publication; draining before signing key cleanup")

func (s *SpriteService) DeletePoolSprite(_ context.Context, _ hubscope.NativeScope, _ SpritePoolMember) error {
	return sprites.ErrDeleteForbidden
}

func (s *SpriteService) RetirePoolSpriteMember(ctx context.Context, scope hubscope.NativeScope, name string) error {
	var (
		member postgres.SpriteMember
		held   bool
	)
	now := s.deps.Clock()
	err := s.deps.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(ctx); err != nil {
			return err
		}
		owner, ok := w.(postgres.SpriteWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if _, err := owner.SpritePoolAuthority(ctx, now); err != nil {
			return err
		}
		row, err := owner.SpriteMember(ctx, name)
		if err != nil {
			return err
		}
		if row.State == "deleted" && !spriteMemberRowNeedsSigningKeyCleanup(row) {
			member = row
			return nil
		}
		enrollment, err := w.RunnerEnrollment(ctx, row.EnrollmentID)
		if err != nil {
			return err
		}
		identityRemoved := false
		var (
			identity    runnerstore.Identity
			hasIdentity bool
		)
		if enrollment.RunnerID != "" {
			loaded, err := w.RunnerIdentity(ctx, enrollment.RunnerID)
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
			if err == nil {
				identity = loaded
				hasIdentity = true
				identityRemoved = identity.RemovedAt != nil
			}
		}
		lockedMembership, err := w.RunnerSpriteMembershipByEnrollment(ctx, row.EnrollmentID)
		if err != nil {
			return err
		}
		row = spriteMemberFromMembership(lockedMembership)
		member = row
		if row.State == "deleted" && !spriteMemberRowNeedsSigningKeyCleanup(row) {
			return nil
		}
		if hasIdentity && !identityRemoved && identity.State == "active" {
			identity.State = "draining"
			if err := w.UpdateRunnerRouting(ctx, identity.Revision, identity); err != nil {
				return err
			}
		}
		if enrollment.RevokedAt == nil && enrollment.RedeemedAt == nil {
			if err := w.RevokeRunnerEnrollment(ctx, enrollment.ID, now); err != nil {
				return err
			}
		}
		held, err = owner.SpriteMemberHoldsWork(ctx, row.EnrollmentID)
		if err != nil {
			return err
		}
		updated := lockedMembership
		updated.State = "deleting"
		if spriteMemberRowNeedsSigningKeyCleanup(row) && updated.SigningKeyState != "creating" {
			if updated.SigningKeyState == "cleanup_uncertain" || updated.SigningKeyGitHubID <= 0 {
				updated.SigningKeyState = "cleanup_uncertain"
			} else {
				updated.SigningKeyState = "cleanup_pending"
			}
			updated.SigningKeyUpdatedAt = &now
			member.SigningKeyState = updated.SigningKeyState
		}
		return w.UpdateRunnerSpriteMembership(ctx, updated)
	})
	if err != nil {
		return err
	}
	if member.State == "deleted" && !spriteMemberRowNeedsSigningKeyCleanup(member) {
		return nil
	}
	if held {
		return ErrSpriteMemberDraining
	}

	cleanupOutcome := signing.CleanupOutcomeNotRequired
	cleanupErrMessage := ""
	var (
		cleanupErr    error
		resolvedKeyID int64
	)

	if spriteMemberRowNeedsSigningKeyCleanup(member) {
		host := strings.TrimSpace(member.SigningKeyGithubHost)
		if host == "" {
			host = signing.DefaultGitHubHost
		}
		ownership := signing.ManagedKeyOwnership{
			GitHubHost:    host,
			GitHubAccount: strings.TrimSpace(member.SigningKeyGithubAccount),
			GitHubKeyID:   member.SigningKeyGithubID,
			Fingerprint:   strings.TrimSpace(member.SigningKeyFingerprint),
			State:         member.SigningKeyState,
		}
		if s.deps.SigningKeyAuthority != nil {
			authority := s.deps.SigningKeyAuthority(ctx, host, ownership.GitHubAccount)
			res, err := signing.CleanupManagedSigning(ctx, signing.CleanupManagedOptions{
				Ownership: ownership,
				Authority: authority,
				RecordOwnership: func(recordCtx context.Context, resolved signing.ManagedKeyOwnership) error {
					if resolved.GitHubKeyID <= 0 {
						return nil
					}
					recordedAt := s.deps.Clock()
					return s.deps.Repository.WriteTenant(recordCtx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
						if err := w.LockAccessOrganization(recordCtx); err != nil {
							return err
						}
						locked, err := w.RunnerSpriteMembershipByEnrollment(recordCtx, member.EnrollmentID)
						if err != nil {
							return err
						}
						if locked.SigningKeyState == "cleaned" {
							return nil
						}
						locked.SigningKeyGitHubID = resolved.GitHubKeyID
						if strings.TrimSpace(resolved.Fingerprint) != "" {
							locked.SigningKeyFingerprint = strings.TrimSpace(resolved.Fingerprint)
						}
						locked.SigningKeyState = "cleanup_pending"
						locked.SigningKeyCleanupError = ""
						locked.SigningKeyUpdatedAt = &recordedAt
						return w.UpdateRunnerSpriteMembership(recordCtx, locked)
					})
				},
			})
			cleanupOutcome = res.Outcome
			resolvedKeyID = res.ResolvedKeyID
			cleanupErr = err
		} else {
			cleanupScript := fmt.Sprintf(
				"set -euo pipefail\nexport PATH=\"$HOME/.local/bin:$PATH\"\ndetent_bin=\"$HOME/.local/bin/detent\"\nif [ ! -x \"$detent_bin\" ]; then detent_bin=\"$(command -v detent)\"; fi\n\"$detent_bin\" hub runner cleanup-signing --hostname %s --account %s --key-id %d --fingerprint %s --state %s\n",
				sprites.ShellQuote(ownership.GitHubHost),
				sprites.ShellQuote(ownership.GitHubAccount),
				ownership.GitHubKeyID,
				sprites.ShellQuote(ownership.Fingerprint),
				sprites.ShellQuote(ownership.State),
			)
			_, execErr := s.execPoolSprite(ctx, scope, member.Name, []byte(cleanupScript))
			if execErr == nil {
				cleanupOutcome = signing.CleanupOutcomeCleaned
			} else {
				if ownership.State == "cleanup_uncertain" || ownership.State == "creating" {
					cleanupOutcome = signing.CleanupOutcomeUncertain
				} else {
					cleanupOutcome = signing.CleanupOutcomePending
				}
				cleanupErr = fmt.Errorf("sprite signing key cleanup unavailable via member exec: %w", execErr)
			}
		}
		if cleanupErr != nil {
			cleanupErrMessage = sanitizeSigningCleanupError(cleanupErr)
		}
	}

	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	finishedAt := s.deps.Clock()
	persistErr := s.deps.Repository.WriteTenant(finishCtx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.LockAccessOrganization(finishCtx); err != nil {
			return err
		}
		owner, ok := w.(postgres.SpriteWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		row, err := owner.SpriteMember(finishCtx, name)
		if err != nil {
			return err
		}
		if row.EnrollmentID != member.EnrollmentID {
			return corestore.ErrRevisionConflict
		}
		enrollment, err := w.RunnerEnrollment(finishCtx, row.EnrollmentID)
		if err != nil {
			return err
		}
		var (
			identity    runnerstore.Identity
			hasIdentity bool
		)
		if enrollment.RunnerID != "" {
			loaded, err := w.RunnerIdentity(finishCtx, enrollment.RunnerID)
			if err != nil && !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
			if err == nil {
				identity = loaded
				hasIdentity = true
			}
		}
		lockedMembership, err := w.RunnerSpriteMembershipByEnrollment(finishCtx, row.EnrollmentID)
		if err != nil {
			return err
		}
		row = spriteMemberFromMembership(lockedMembership)
		updated := lockedMembership
		if spriteMemberRowNeedsSigningKeyCleanup(row) {
			if resolvedKeyID > 0 && updated.SigningKeyGitHubID <= 0 {
				updated.SigningKeyGitHubID = resolvedKeyID
			}
			switch cleanupOutcome {
			case signing.CleanupOutcomeCleaned:
				updated.SigningKeyState = "cleaned"
				updated.SigningKeyCleanupError = ""
				updated.SigningKeyUpdatedAt = &finishedAt
			case signing.CleanupOutcomeUncertain:
				if row.SigningKeyState == "creating" {
					updated.SigningKeyState = "creating"
				} else if member.SigningKeyGithubID <= 0 && row.SigningKeyGithubID > 0 {
					updated.SigningKeyState = "cleanup_pending"
				} else {
					updated.SigningKeyState = "cleanup_uncertain"
				}
				updated.SigningKeyCleanupError = cleanupErrMessage
				updated.SigningKeyUpdatedAt = &finishedAt
				updated.State = "deleting"
				return w.UpdateRunnerSpriteMembership(finishCtx, updated)
			default:
				if row.SigningKeyState == "creating" {
					updated.SigningKeyState = "creating"
				} else if row.SigningKeyState == "cleanup_uncertain" || row.SigningKeyGithubID <= 0 {
					updated.SigningKeyState = "cleanup_uncertain"
				} else {
					updated.SigningKeyState = "cleanup_pending"
				}
				updated.SigningKeyCleanupError = cleanupErrMessage
				updated.SigningKeyUpdatedAt = &finishedAt
				updated.State = "deleting"
				return w.UpdateRunnerSpriteMembership(finishCtx, updated)
			}
		}
		stillHeld, err := owner.SpriteMemberHoldsWork(finishCtx, row.EnrollmentID)
		if err != nil {
			return err
		}
		if stillHeld {
			return ErrSpriteMemberDraining
		}
		if hasIdentity && identity.RemovedAt == nil {
			if cred, credErr := w.AccessCredential(finishCtx, identity.TokenID); credErr == nil && cred.RevokedAt == nil {
				if err := w.RevokeAccessCredential(finishCtx, identity.TokenID, finishedAt); err != nil {
					return err
				}
			}
			if err := w.RemoveRunnerIdentity(finishCtx, enrollment.RunnerID, finishedAt); err != nil {
				return err
			}
		}
		updated.State = "deleted"
		return w.UpdateRunnerSpriteMembership(finishCtx, updated)
	})
	if member.SigningKeyState == "creating" && cleanupOutcome != signing.CleanupOutcomeCleaned {
		return errors.Join(ErrSpriteMemberDraining, cleanupErr, persistErr)
	}
	return errors.Join(cleanupErr, persistErr)
}

func sanitizeSigningCleanupError(err error) string {
	switch {
	case errors.Is(err, signing.ErrInsufficientSigningPermissions):
		return "insufficient GitHub signing-key permissions"
	case errors.Is(err, signing.ErrSigningKeyAccountMismatch):
		return "GitHub account mismatch"
	case errors.Is(err, signing.ErrSigningKeyWriteUncertain):
		return "GitHub signing-key deletion outcome uncertain"
	case errors.Is(err, signing.ErrSigningKeyAuthorityUnavailable):
		return "GitHub signing-key authority unavailable"
	default:
		return "Sprite unreachable or signing-key deletion authority unavailable"
	}
}

func spriteMemberFromMembership(m runnerstore.SpriteMembership) postgres.SpriteMember {
	return postgres.SpriteMember{
		OrganizationID:          m.OrganizationID,
		Name:                    m.Name,
		ProviderOrganization:    m.ProviderOrganization,
		TokenProjectID:          string(m.TokenProjectID),
		EnrollmentID:            m.EnrollmentID,
		State:                   m.State,
		BootstrapLog:            m.BootstrapLog,
		IdleSince:               m.IdleSince,
		CreatedAt:               m.CreatedAt,
		AllocationProjectID:     string(m.AllocationProjectID),
		AllocationRevision:      m.AllocationRevision,
		SigningKeyGithubHost:    m.SigningKeyGitHubHost,
		SigningKeyGithubAccount: m.SigningKeyGitHubAccount,
		SigningKeyGithubID:      m.SigningKeyGitHubID,
		SigningKeyFingerprint:   m.SigningKeyFingerprint,
		SigningKeyState:         m.SigningKeyState,
		SigningKeyCleanupError:  m.SigningKeyCleanupError,
		SigningKeyUpdatedAt:     m.SigningKeyUpdatedAt,
	}
}

func spriteMembershipRecord(row postgres.SpriteMember) runnerstore.SpriteMembership {
	return runnerstore.SpriteMembership{
		OrganizationID:          row.OrganizationID,
		Name:                    row.Name,
		ProviderOrganization:    row.ProviderOrganization,
		TokenProjectID:          tracker.ProjectID(row.TokenProjectID),
		EnrollmentID:            row.EnrollmentID,
		State:                   row.State,
		BootstrapLog:            row.BootstrapLog,
		IdleSince:               row.IdleSince,
		CreatedAt:               row.CreatedAt,
		AllocationProjectID:     tracker.ProjectID(row.AllocationProjectID),
		AllocationRevision:      row.AllocationRevision,
		SigningKeyGitHubHost:    row.SigningKeyGithubHost,
		SigningKeyGitHubAccount: row.SigningKeyGithubAccount,
		SigningKeyGitHubID:      row.SigningKeyGithubID,
		SigningKeyFingerprint:   row.SigningKeyFingerprint,
		SigningKeyState:         row.SigningKeyState,
		SigningKeyCleanupError:  row.SigningKeyCleanupError,
		SigningKeyUpdatedAt:     row.SigningKeyUpdatedAt,
	}
}

func (s *SpriteService) spriteMonthlyDecisionRecord(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, admitted bool, now time.Time) (budget.MonthlyDecision, error) {
	input, err := s.deps.Budget.ReadBillingMonthlyBudgetInput(ctx, r, scope, now)
	if err != nil {
		return budget.MonthlyDecision{}, err
	}
	input.Exposure = budget.CostExposure{SpriteInfrastructure: true}
	input.Admitted = admitted
	return billingstore.EvaluateMonthlyBudget(input)
}

func (s *SpriteService) spriteMonthlyAllowedRecord(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, now time.Time) (bool, error) {
	decision, err := s.spriteMonthlyDecisionRecord(ctx, r, scope, false, now)
	if err != nil || decision.Allowed {
		return decision.Allowed, err
	}
	decision, err = s.spriteMonthlyDecisionRecord(ctx, r, scope, true, now)
	if err != nil || !decision.Allowed {
		return false, err
	}
	return r.BillingMonthlyAdmittedCandidate(ctx, scope.Project, now)
}
