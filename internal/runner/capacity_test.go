package runner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/backendcapacity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/telemetry"

	"gopkg.in/yaml.v3"
)

func TestClassifyAgentCapacityErrorSkipsLocalProviders(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		provider  string
		want      bool
		errorType backendcapacity.ErrorType
		kind      string
	}{
		{name: "hosted provider outage", provider: "openai", want: true, errorType: backendcapacity.ErrorTypeProviderOutage},
		{name: "local ollama provider", provider: "local_ollama", errorType: backendcapacity.ErrorTypeProviderOutage},
		{name: "local ollama startup timeout", provider: "local_ollama", want: true, errorType: backendcapacity.ErrorTypeTransientOverload, kind: backendcapacity.StartupTimeoutKind},
		{name: "hosted usage limit turn failure is classified", provider: "openai", want: true, errorType: backendcapacity.ErrorTypeUsageLimit},
		{name: "local ollama usage limit is not hosted", provider: "local_ollama", errorType: backendcapacity.ErrorTypeUsageLimit},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			err := classifyAgentCapacityError(
				capacityClassifierBackend{errorType: tt.errorType, kind: tt.kind},
				agentselect.RouteSelection{BackendID: "codex"},
				config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex, Provider: tt.provider},
				agentidentity.Identity{},
				errors.New("usage limit reached"),
				nil,
				time.Now(),
			)
			if got := IsCapacityError(err); got != tt.want {
				t.Fatalf("IsCapacityError() = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestClassifyAgentCapacityErrorIgnoresProviderUsage(t *testing.T) {
	t.Parallel()

	resetAt := time.Date(2026, 8, 20, 15, 27, 0, 0, time.UTC)
	tests := []struct {
		name   string
		runErr error
		status CapacityStatus
	}{
		{
			name: "clean completion with exhausted subscription window",
			status: CapacityStatus{
				Exhausted: true,
				Detail:    "live provider status reports an exhausted subscription window",
				Details: backendcapacity.Details{
					Type:    backendcapacity.ErrorTypeUsageLimit,
					Kind:    "subscription_window_exhausted",
					Reason:  "subscription window exhausted",
					ResetAt: &resetAt,
				},
			},
		},
		{
			name:   "missing result with exhausted subscription window",
			runErr: errors.New("agent result event missing"),
			status: CapacityStatus{
				Exhausted: true,
				Details: backendcapacity.Details{
					ResetAt: &resetAt,
				},
			},
		},
		{
			name:   "ordinary failure without exact exhaustion",
			runErr: errors.New("agent result event missing"),
			status: CapacityStatus{Detail: "live provider status reports 4% capacity remaining"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			got := classifyAgentCapacityError(
				capacityStatusBackend{status: tt.status},
				agentselect.RouteSelection{BackendID: "codex"},
				config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex, Provider: "openai"},
				agentidentity.Identity{},
				tt.runErr,
				&telemetry.RateLimits{},
				time.Now(),
			)
			if IsCapacityError(got) || !errors.Is(got, tt.runErr) {
				t.Fatalf("error = %v, want original non-capacity result %v", got, tt.runErr)
			}
		})
	}
}

type capacityClassifierBackend struct {
	errorType backendcapacity.ErrorType
	kind      string
	resetAt   *time.Time
}

func (capacityClassifierBackend) RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

func (b capacityClassifierBackend) ClassifyCapacityError(error, *telemetry.RateLimits, time.Time) (backendcapacity.Details, bool) {
	return backendcapacity.Details{Type: b.errorType, Kind: b.kind, ResetAt: b.resetAt}, true
}

type capacityStatusBackend struct {
	status CapacityStatus
}

func (capacityStatusBackend) RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

func (b capacityStatusBackend) CapacityStatus(*telemetry.RateLimits) (CapacityStatus, bool) {
	return b.status, true
}

type capacityReaderStubBackend struct {
	account     string
	observation CapacityObservation
	err         error
	reads       int
}

func (*capacityReaderStubBackend) RunTurn(context.Context, AgentTurnRequest, AgentUpdateHandler) (AgentTurnResult, error) {
	return AgentTurnResult{}, nil
}

func (b *capacityReaderStubBackend) CapacityAccount() string {
	return b.account
}

func (b *capacityReaderStubBackend) ReadCapacity(context.Context) (CapacityObservation, error) {
	b.reads++
	return b.observation, b.err
}

func TestRunnerCapacityScopeUsesAdvertisedProvider(t *testing.T) {
	t.Parallel()

	var azureCodexOptions config.BackendOptions
	if err := yaml.Unmarshal([]byte("model_provider: azure\n"), &azureCodexOptions); err != nil {
		t.Fatalf("yaml.Unmarshal() error = %v", err)
	}

	tests := []struct {
		name    string
		backend config.AgentBackend
		want    backendcapacity.Scope
	}{
		{
			name:    "default codex advertises openai",
			backend: config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex},
			want:    backendcapacity.Scope{BackendID: "codex", BackendKind: config.AgentBackendCodex, Provider: "openai"},
		},
		{
			name: "codex with explicit model provider",
			backend: config.AgentBackend{
				ID:      "codex",
				Kind:    config.AgentBackendCodex,
				Options: azureCodexOptions,
			},
			want: backendcapacity.Scope{BackendID: "codex", BackendKind: config.AgentBackendCodex, Provider: "azure"},
		},
		{
			name:    "default claude advertises anthropic",
			backend: config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode},
			want:    backendcapacity.Scope{BackendID: "claude", BackendKind: config.AgentBackendClaudeCode, Provider: "anthropic"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			router, err := NewRouter([]Route{{BackendID: tt.backend.ID, Default: true}})
			if err != nil {
				t.Fatalf("NewRouter() error = %v", err)
			}
			backend := &capacityReaderStubBackend{}
			r := &Runner{
				workflow: config.Workflow{Config: config.Default()},
				agentRuntime: agentRuntime{
					router:         router,
					backends:       map[string]AgentBackend{tt.backend.ID: backend},
					backendConfigs: map[string]config.AgentBackend{tt.backend.ID: tt.backend},
				},
			}

			got, ok := r.CapacityScope(RunRequest{Issue: connector.Issue{ID: "issue-1", State: "Todo"}})
			if !ok {
				t.Fatal("CapacityScope() = false, want true")
			}
			if got != tt.want {
				t.Fatalf("CapacityScope() = %+v, want %+v", got, tt.want)
			}
			validatorGot, validatorOK := r.ValidatorCapacityScope(ValidatorRequest{Issue: connector.Issue{ID: "issue-1", State: "Todo"}})
			if !validatorOK {
				t.Fatal("ValidatorCapacityScope() = false, want true")
			}
			if validatorGot != tt.want {
				t.Fatalf("ValidatorCapacityScope() = %+v, want %+v", validatorGot, tt.want)
			}
		})
	}
}

func TestRunnerReadBackendCapacityReturnsInapplicableForUnrelatedScope(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 13, 3, 0, 0, 0, time.UTC)
	tests := []struct {
		name          string
		backendConfig config.AgentBackend
		scope         backendcapacity.Scope
		wantErr       error
		wantReads     int
		wantAvailable bool
	}{
		{
			name:          "absent backend",
			backendConfig: config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode},
			scope:         backendcapacity.Scope{BackendID: "codex", BackendKind: config.AgentBackendCodex, Provider: "openai"},
			wantErr:       ErrCapacityReadInapplicable,
			wantReads:     0,
		},
		{
			name:          "disabled backend",
			backendConfig: config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex, Disabled: true},
			scope:         backendcapacity.Scope{BackendID: "codex", BackendKind: config.AgentBackendCodex, Provider: "openai"},
			wantErr:       ErrCapacityReadInapplicable,
			wantReads:     0,
		},
		{
			name:          "default codex does not read sibling provider outage",
			backendConfig: config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex},
			scope:         backendcapacity.Scope{BackendID: "codex", BackendKind: config.AgentBackendCodex, Provider: "azure"},
			wantErr:       ErrCapacityReadInapplicable,
			wantReads:     0,
		},
		{
			name:          "non-hosted provider scope",
			backendConfig: config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex, Provider: "ollama"},
			scope:         backendcapacity.Scope{BackendID: "codex", BackendKind: config.AgentBackendCodex, Provider: "ollama"},
			wantErr:       ErrCapacityReadInapplicable,
			wantReads:     0,
		},
		{
			name:          "default codex reads matching openai outage",
			backendConfig: config.AgentBackend{ID: "codex", Kind: config.AgentBackendCodex},
			scope:         backendcapacity.Scope{BackendID: "codex", BackendKind: config.AgentBackendCodex, Provider: "openai"},
			wantErr:       nil,
			wantReads:     1,
			wantAvailable: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			backend := &capacityReaderStubBackend{
				account:     "acct-1",
				observation: CapacityObservation{Status: CapacityStatus{Available: true, Detail: "available"}},
			}
			r := &Runner{
				providerUsage: &ProviderUsage{},
				agentRuntime: agentRuntime{
					backends:       map[string]AgentBackend{tt.backendConfig.ID: backend},
					backendConfigs: map[string]config.AgentBackend{tt.backendConfig.ID: tt.backendConfig},
				},
			}
			obs, err := r.ReadBackendCapacity(t.Context(), tt.scope, now)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("ReadBackendCapacity() error = %v, want %v", err, tt.wantErr)
			}
			if backend.reads != tt.wantReads {
				t.Fatalf("ReadCapacity calls = %d, want %d", backend.reads, tt.wantReads)
			}
			if obs.Status.Available != tt.wantAvailable {
				t.Fatalf("observation.Status.Available = %t, want %t", obs.Status.Available, tt.wantAvailable)
			}
		})
	}
}

func TestRunnerClassifyCapacityErrorRecordsAccountAndProviderUsage(t *testing.T) {
	t.Parallel()

	now := time.Date(2026, 12, 18, 21, 0, 0, 0, time.UTC)
	resetAt := now.Add(28 * time.Hour)
	backendCfg := config.AgentBackend{ID: "antigravity", Kind: config.AgentBackendAntigravity, Provider: "antigravity"}
	usage := &ProviderUsage{}
	usage.ObserveAccountStateForIdentity(backendCfg.ID, config.ProviderIdentity(backendCfg), "", "acct-a@example.com", "signed_in")

	r := &Runner{providerUsage: usage}
	classified := r.classifyCapacityError(
		capacityClassifierBackend{errorType: backendcapacity.ErrorTypeUsageLimit, kind: "individualquotareached", resetAt: &resetAt},
		agentselect.RouteSelection{BackendID: backendCfg.ID},
		backendCfg,
		agentidentity.Identity{},
		errors.New("RESOURCE_EXHAUSTED (code 429)"),
		nil,
		now,
	)
	capacityErr, ok := backendcapacity.As(classified)
	if !ok {
		t.Fatalf("classifyCapacityError() = %v, want *backendcapacity.Error", classified)
	}
	if capacityErr.Scope.Account != "acct-a@example.com" {
		t.Fatalf("Scope.Account = %q, want acct-a@example.com", capacityErr.Scope.Account)
	}
	snap := usage.SnapshotForIdentity(backendCfg.ID, config.ProviderIdentity(backendCfg))
	if snap.Availability != "exhausted" || !snap.ResetAt.Equal(resetAt) {
		t.Fatalf("ProviderUsage snapshot = (availability=%q, resetAt=%s), want (exhausted, %s)", snap.Availability, snap.ResetAt, resetAt)
	}

	usage.ObserveAccountStateForIdentity(backendCfg.ID, config.ProviderIdentity(backendCfg), "", "acct-b@example.com", "signed_in")
	afterSwitch := usage.SnapshotForIdentity(backendCfg.ID, config.ProviderIdentity(backendCfg))
	if afterSwitch.Availability != "" || !afterSwitch.ResetAt.IsZero() || afterSwitch.AccountLabel != "acct-b@example.com" {
		t.Fatalf("ProviderUsage after account switch = %#v, want cleared availability for acct-b@example.com", afterSwitch)
	}
}
