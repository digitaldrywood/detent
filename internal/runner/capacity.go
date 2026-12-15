package runner

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/runner/runworkspace"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

type AgentCapacityClassifier interface {
	ClassifyCapacityError(error, *telemetry.RateLimits, time.Time) (backendcapacity.Details, bool)
}

type AgentCapacityStatusProvider interface {
	CapacityStatus(*telemetry.RateLimits) (CapacityStatus, bool)
}

var ErrCapacityReadUnsupported = errors.New("provider capacity read unsupported")
var ErrCapacityReadInapplicable = errors.New("provider capacity read inapplicable")

type CapacityObservation struct {
	AccountID     string
	AccountLabel  string
	AccountState  string
	AccountKnown  bool
	Authenticated bool
	Billing       string
	Status        CapacityStatus
	RateLimits    *telemetry.RateLimits
}

type AgentCapacityReader interface {
	CapacityAccount() string
	ReadCapacity(context.Context) (CapacityObservation, error)
}

type CapacityReader interface {
	ReadBackendCapacity(context.Context, backendcapacity.Scope, time.Time) (CapacityObservation, error)
}

func (r *Runner) ReadBackendCapacity(ctx context.Context, scope backendcapacity.Scope, now time.Time) (CapacityObservation, error) {
	_, runtime, _, _ := r.runtimeSnapshot()
	scope = scope.Normalize()
	backend, ok := runtime.backends[scope.BackendID]
	if !ok {
		return CapacityObservation{}, ErrCapacityReadInapplicable
	}
	cfg := runtime.backendConfigs[scope.BackendID]
	if cfg.Disabled {
		return CapacityObservation{}, ErrCapacityReadInapplicable
	}
	configured := configuredCapacityScope(agentselect.RouteSelection{BackendID: scope.BackendID}, cfg, agentidentity.Identity{})
	if !configured.Matches(scope) || !configured.Hosted() || !scope.Hosted() {
		return CapacityObservation{}, ErrCapacityReadInapplicable
	}
	return r.providerUsage.RefreshCapacity(ctx, cfg, backend, now)
}

type CapacityStatus struct {
	Available bool
	Exhausted bool
	Detail    string
	Details   backendcapacity.Details
}

type CapacityController interface {
	CapacityScope(RunRequest) (backendcapacity.Scope, bool)
	ClassifyCapacityError(RunRequest, error, *telemetry.RateLimits, time.Time) (*backendcapacity.Error, bool)
}

type ValidatorCapacityController interface {
	ValidatorCapacityScope(ValidatorRequest) (backendcapacity.Scope, bool)
}

type CapacityStatusController interface {
	BackendCapacityStatus(backendcapacity.Scope, *telemetry.RateLimits) (CapacityStatus, bool)
}

func (r *Runner) CapacityScope(req RunRequest) (backendcapacity.Scope, bool) {
	workflow, runtime, _, _ := r.runtimeSnapshot()
	role := req.executionRole()
	selection, _, backendConfig, err := agentselect.SelectBackendForRole(runtime.backendSet(), req.Issue, runworkspace.SelectorContext(req.SelectorContext, workflow), role)
	if err != nil {
		return backendcapacity.Scope{}, false
	}
	return configuredCapacityScope(selection, backendConfig, agentidentity.Identity{}), true
}

func (r *Runner) ClassifyCapacityError(
	req RunRequest,
	err error,
	rateLimits *telemetry.RateLimits,
	now time.Time,
) (*backendcapacity.Error, bool) {
	if err == nil {
		return nil, false
	}
	workflow, runtime, _, _ := r.runtimeSnapshot()
	role := req.executionRole()
	selection, backend, backendConfig, selectionErr := agentselect.SelectBackendForRole(runtime.backendSet(), req.Issue, runworkspace.SelectorContext(req.SelectorContext, workflow), role)
	if selectionErr != nil {
		return nil, false
	}
	classified := classifyAgentCapacityError(backend, selection, backendConfig, agentidentity.Identity{}, err, rateLimits, now)
	capacityErr, ok := backendcapacity.As(classified)
	return capacityErr, ok
}

func (r *Runner) ValidatorCapacityScope(req ValidatorRequest) (backendcapacity.Scope, bool) {
	workflow, runtime, _, _ := r.runtimeSnapshot()
	selection, _, backendConfig, err := agentselect.SelectBackendForRole(
		runtime.backendSet(),
		req.Issue,
		runworkspace.SelectorContext(req.SelectorContext, workflow),
		RoleValidator,
	)
	if err != nil {
		return backendcapacity.Scope{}, false
	}
	return configuredCapacityScope(selection, backendConfig, agentidentity.Identity{}), true
}

func (r *Runner) BackendCapacityStatus(
	scope backendcapacity.Scope,
	rateLimits *telemetry.RateLimits,
) (CapacityStatus, bool) {
	_, runtime, _, _ := r.runtimeSnapshot()
	backend, ok := runtime.backends[scope.Normalize().BackendID]
	if !ok {
		return CapacityStatus{}, false
	}
	provider, ok := backend.(AgentCapacityStatusProvider)
	if !ok {
		return CapacityStatus{}, false
	}
	return provider.CapacityStatus(rateLimits)
}

func classifyAgentCapacityError(
	backend AgentBackend,
	selection agentselect.RouteSelection,
	backendConfig config.AgentBackend,
	identity agentidentity.Identity,
	err error,
	rateLimits *telemetry.RateLimits,
	now time.Time,
) error {
	var capacityErr *backendcapacity.Error
	if errors.As(err, &capacityErr) {
		if capacityErr.Details.Type == backendcapacity.ErrorTypeUsageLimit {
			return capacityErr.Err
		}
		return err
	}
	if err != nil {
		if classifier, ok := backend.(AgentCapacityClassifier); ok {
			scope := configuredCapacityScope(selection, backendConfig, identity)
			if details, classified := classifier.ClassifyCapacityError(err, nil, now); classified && details.Type != backendcapacity.ErrorTypeUsageLimit {
				if scope.Hosted() || backendcapacity.IsStartupFailureKind(details.Kind) {
					return backendcapacity.NewError(scope, details, err)
				}
			}
		}
	}
	return err
}

func configuredCapacityScope(selection agentselect.RouteSelection, backend config.AgentBackend, identity agentidentity.Identity) backendcapacity.Scope {
	provider := strings.TrimSpace(backend.Provider)
	if provider == "" && backend.Kind == config.AgentBackendCodex {
		provider = strings.TrimSpace(backend.CodexOptions().ModelProvider)
	}
	if provider == "" {
		provider = strings.TrimSpace(identity.Provider.Value)
	}
	if provider == "" {
		provider = strings.TrimSpace(config.ProviderName(backend))
	}
	return backendcapacity.Scope{
		BackendID:   selection.BackendID,
		BackendKind: backend.Kind,
		Provider:    provider,
	}.Normalize()
}

func IsCapacityError(err error) bool {
	var capacityErr *backendcapacity.Error
	return errors.Is(err, ErrWorkerGitHubRESTReserved) || errors.As(err, &capacityErr)
}

func IsTransientOverload(err error) bool {
	return backendcapacity.IsTransientOverload(err)
}
