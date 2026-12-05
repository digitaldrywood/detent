package projectops

import (
	"context"
	"database/sql"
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
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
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

func (s *SpriteService) WakeSpriteRunners(ctx context.Context, scope hubscope.NativeScope, state string) (int, error) {
	if s.deps.SecretKeys == nil {
		return 0, nil
	}
	client := http.Client{Timeout: 45 * time.Second}
	if s.deps.SpritesHTTPClient != nil {
		client = *s.deps.SpritesHTTPClient
		client.Timeout = 45 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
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
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://api.sprites.dev/v1/sprites/"+name+"/services/detent-runner/start?duration=30s", nil)
	if err != nil {
		return false, err
	}
	request.Header.Set("Authorization", "Bearer "+string(token))
	response, err := client.Do(request)
	request.Header.Del("Authorization")
	if err != nil {
		return false, nil
	}
	_, readErr := io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	_ = response.Body.Close()
	return readErr == nil && response.StatusCode >= 200 && response.StatusCode <= 299, nil
}

func (s *SpriteService) WakeOrganizationSpriteRunners(ctx context.Context, scope hubscope.NativeScope) (int, error) {
	type target struct {
		project tracker.ProjectID
		state   string
		rank    int64
	}
	var targets []target
	err := s.accessRead(ctx, scope.Organization, func(r tenantstore.Reader) error {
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
					candidates, err := r.CandidatePage(ctx, claimstore.CandidateQuery{ProjectID: project.ID, Scope: string(project.ID), States: []string{state.Name}, AvailableAt: s.deps.Clock(), Limit: 1})
					if err != nil {
						return err
					}
					if len(candidates.Items) > 0 {
						targets = append(targets, target{project: project.ID, state: state.Name, rank: project.SchedulingRank})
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
	total := 0
	for _, target := range targets {
		scope.Project = target.project
		count, err := s.WakeSpriteRunners(ctx, scope, target.state)
		if err != nil {
			return total, err
		}
		total += count
	}
	return total, nil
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
