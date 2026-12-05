package runnerops

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/hubsecrets"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/sprites"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func spriteFactValue(value *string) string {
	if value == nil {
		return ""
	}
	return *value
}

func (s *Service) hostedFleetSprite(ctx, statusContext context.Context, credential hubapi.APICredential, view *HostedFleetRunner, runner runnerauth.Runner, facts runnerfleet.MachineSpriteFacts, storedOrganization string, visible map[tracker.ProjectID]bool) error {
	name, failed := spriteFactValue(facts.Name), spriteFactValue(facts.WakeFailedAt)
	if name == "" || name != runner.Hostname || !sprites.ValidSlug(name) {
		return nil
	}
	view.Sprite = &HostedFleetSprite{Name: name, Organization: storedOrganization, Status: "unknown"}
	if s.deps.SecretKeys != nil && runner.State == "active" && runner.ConnectionHealth != "revoked" && runner.ConnectionHealth != "expired" {
		onlineOrganization := ""
		onlineOrganizationAmbiguous := false
		for _, project := range slices.Sorted(maps.Keys(visible)) {
			if !runner.AllowsProject(project) || !visible[project] {
				continue
			}
			scope := hubscope.NativeScope{Organization: runner.OrganizationID, Project: project, Credential: credential}
			scope, organization, envelope, err := s.deps.ResolveSpritesSecret(ctx, scope)
			if errors.Is(err, corestore.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if storedOrganization != "" && organization != storedOrganization {
				continue
			}
			view.Sprite.CanWake = true
			if runner.ConnectionHealth == "online" {
				view.Sprite.Status = "running"
				if storedOrganization != "" {
					break
				}
				if organization != "" {
					if onlineOrganization == "" {
						onlineOrganization = organization
					} else if onlineOrganization != organization {
						onlineOrganizationAmbiguous = true
					}
				}
				continue
			}
			status, err := s.readSpriteStatus(statusContext, scope, runner.Hostname, organization, envelope)
			if err != nil {
				continue
			}
			view.Sprite = &HostedFleetSprite{Name: runner.Hostname, Organization: organization, Status: status, CanWake: true}
			break
		}
		if runner.ConnectionHealth == "online" && storedOrganization == "" && !onlineOrganizationAmbiguous {
			view.Sprite.Organization = onlineOrganization
		}
	}
	failedAt, parseErr := hubapi.ParseTimeValue(failed)
	view.Sprite.WakeFailed = parseErr == nil && !failedAt.IsZero() && !failedAt.Before(runner.LastHeartbeatAt)
	if runner.ConnectionHealth == "offline" && runner.State == "active" {
		view.Health = "needs_attention"
		if view.Sprite.CanWake && !view.Sprite.WakeFailed && (view.Sprite.Status == "warm" || view.Sprite.Status == "cold") && len(runner.Problems) == 0 && len(runner.Leases) == 0 && view.ClaimRefusalReason == "" {
			view.Health = "asleep"
		}
	}
	return nil
}

func (s *Service) readSpriteStatus(ctx context.Context, scope hubscope.NativeScope, name, organization string, envelope hubsecrets.Envelope) (string, error) {
	if err := s.deps.AuditSecretUse(ctx, scope, envelope.Version); err != nil {
		return "", err
	}
	token, err := s.deps.SecretKeys.Open(envelope, s.deps.SecretAAD(string(scope.Organization), string(scope.Project), flySpritesToken))
	if err != nil {
		return "", err
	}
	defer clear(token)
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://api.sprites.dev/v1/sprites/"+name, nil)
	if err != nil {
		return "", err
	}
	request.Header.Set("Authorization", "Bearer "+string(token))
	defer request.Header.Del("Authorization")
	client := http.Client{Timeout: 5 * time.Second}
	if s.deps.SpritesHTTPClient != nil {
		client = *s.deps.SpritesHTTPClient
		client.Timeout = 5 * time.Second
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	response, err := client.Do(request)
	if err != nil {
		return "", sprites.ErrValidation
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		return "", sprites.ErrValidation
	}
	var sprite struct {
		Name         string `json:"name"`
		Organization string `json:"organization"`
		Status       string `json:"status"`
	}
	decoder := json.NewDecoder(io.LimitReader(response.Body, 1<<20))
	if err := decoder.Decode(&sprite); err != nil || sprite.Name != name || sprite.Organization != organization {
		return "", sprites.ErrValidation
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		return "", sprites.ErrValidation
	}
	return sprite.Status, nil
}
