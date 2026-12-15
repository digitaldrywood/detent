package claudecode

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

func TestReadCapacityOAuthUsage(t *testing.T) {
	now := time.Date(2026, 12, 8, 17, 0, 0, 0, time.UTC)
	reset5h := now.Add(3 * time.Hour).Format(time.RFC3339)
	reset7d := now.Add(96 * time.Hour).Format(time.RFC3339)
	expiredAt := now.Add(-time.Minute).UnixMilli()
	validExpiry := now.Add(time.Hour).UnixMilli()

	authStatusCmd := func(stdout string, fail bool) CommandFactoryWithArgs {
		return func(ctx context.Context, _ []string) *exec.Cmd {
			if fail {
				return exec.CommandContext(ctx, "sh", "-c", "exit 1")
			}
			return exec.CommandContext(ctx, "sh", "-c", "printf '%s' \"$1\"", "sh", stdout)
		}
	}

	tests := []struct {
		name           string
		authStatusJSON string
		missingCLI     bool
		authStatusFail bool
		credsJSON      string
		useKeychain    bool
		useHomeDir     bool
		usageStatus    int
		usageBody      string
		wantBilling    string
		wantAccount    string
		wantState      string
		wantKnown      bool
		want5h         *float64
		wantWeekly     *float64
		wantAvailable  bool
		wantAPICalled  bool
		wantErr        bool
		wantErrClass   string
	}{
		{
			name:           "file credentials return five_hour and weekly usage with account label",
			authStatusJSON: `{"loggedIn":true,"authMethod":"claude.ai","email":"user@example.com"}`,
			credsJSON:      `{"claudeAiOauth":{"accessToken":"tok-file","expiresAt":` + jsonInt(validExpiry) + `}}`,
			usageStatus:    http.StatusOK,
			usageBody:      `{"five_hour":{"utilization":12.5,"resets_at":"` + reset5h + `"},"seven_day":{"utilization":64.2,"resets_at":"` + reset7d + `"}}`,
			wantBilling:    "subscription",
			wantAccount:    "user@example.com",
			want5h:         floatPtr(12.5),
			wantWeekly:     floatPtr(64.2),
			wantAvailable:  true,
			wantAPICalled:  true,
		},
		{
			name:           "keychain credentials fallback when file absent",
			authStatusJSON: `{"loggedIn":true,"authMethod":"claude.ai","email":"keychain@example.com"}`,
			credsJSON:      `{"claudeAiOauth":{"accessToken":"tok-kc","expiresAt":` + jsonInt(validExpiry) + `}}`,
			useKeychain:    true,
			usageStatus:    http.StatusOK,
			usageBody:      `{"five_hour":{"utilization":100,"resets_at":"` + reset5h + `"},"seven_day":{"utilization":40,"resets_at":"` + reset7d + `"}}`,
			wantBilling:    "subscription",
			wantAccount:    "keychain@example.com",
			want5h:         floatPtr(100),
			wantWeekly:     floatPtr(40),
			wantAvailable:  false,
			wantAPICalled:  true,
		},
		{
			name:           "home override uses literal default keychain service when file absent",
			authStatusJSON: `{"loggedIn":true,"authMethod":"claude.ai","email":"home-keychain@example.com"}`,
			credsJSON:      `{"claudeAiOauth":{"accessToken":"tok-home-kc","expiresAt":` + jsonInt(validExpiry) + `}}`,
			useKeychain:    true,
			useHomeDir:     true,
			usageStatus:    http.StatusOK,
			usageBody:      `{"five_hour":{"utilization":25,"resets_at":"` + reset5h + `"},"seven_day":{"utilization":55,"resets_at":"` + reset7d + `"}}`,
			wantBilling:    "subscription",
			wantAccount:    "home-keychain@example.com",
			want5h:         floatPtr(25),
			wantWeekly:     floatPtr(55),
			wantAvailable:  true,
			wantAPICalled:  true,
		},
		{
			name:           "expired oauth token returns error without calling usage endpoint",
			authStatusJSON: `{"loggedIn":true,"authMethod":"claude.ai","email":"expired@example.com"}`,
			credsJSON:      `{"claudeAiOauth":{"accessToken":"tok-old","expiresAt":` + jsonInt(expiredAt) + `}}`,
			usageStatus:    http.StatusOK,
			usageBody:      `{}`,
			wantAPICalled:  false,
			wantErr:        true,
			wantErrClass:   "provider_error",
		},
		{
			name:           "keychain read failure propagates error and preserves prior exhausted observation",
			authStatusJSON: `{"loggedIn":true,"authMethod":"claude.ai","email":"user@example.com"}`,
			usageStatus:    http.StatusOK,
			usageBody:      `{}`,
			wantAPICalled:  false,
			wantErr:        true,
			wantErrClass:   "provider_error",
		},
		{
			name:           "api_key billing skips oauth usage call",
			authStatusJSON: `{"loggedIn":true,"authMethod":"api_key","apiKeySource":"env","email":"api@example.com"}`,
			credsJSON:      `{"claudeAiOauth":{"accessToken":"tok-file","expiresAt":` + jsonInt(validExpiry) + `}}`,
			usageStatus:    http.StatusOK,
			usageBody:      `{}`,
			wantBilling:    "api_key",
			wantAccount:    "api@example.com",
			wantAvailable:  true,
			wantAPICalled:  false,
		},
		{
			name:           "usage endpoint failure propagates classified error and preserves prior observation",
			authStatusJSON: `{"loggedIn":true,"authMethod":"claude.ai","email":"user@example.com"}`,
			credsJSON:      `{"claudeAiOauth":{"accessToken":"tok-file","expiresAt":` + jsonInt(validExpiry) + `}}`,
			usageStatus:    http.StatusTooManyRequests,
			usageBody:      `{"error":"rate limited"}`,
			wantAPICalled:  true,
			wantErr:        true,
			wantErrClass:   "provider_error",
		},
		{
			name:           "failed auth status with fresh oauth usage marks identity unknown",
			authStatusFail: true,
			credsJSON:      `{"claudeAiOauth":{"accessToken":"tok-file","expiresAt":` + jsonInt(validExpiry) + `}}`,
			usageStatus:    http.StatusOK,
			usageBody:      `{"five_hour":{"utilization":73.5,"resets_at":"` + reset5h + `"},"seven_day":{"utilization":81,"resets_at":"` + reset7d + `"}}`,
			wantBilling:    "subscription",
			wantAccount:    "",
			wantState:      "unknown",
			wantKnown:      false,
			want5h:         floatPtr(73.5),
			wantWeekly:     floatPtr(81),
			wantAvailable:  true,
			wantAPICalled:  true,
		},
		{
			name:          "missing claude cli with valid saved token fails without calling usage endpoint",
			missingCLI:    true,
			credsJSON:     `{"claudeAiOauth":{"accessToken":"tok-file","expiresAt":` + jsonInt(validExpiry) + `}}`,
			usageStatus:   http.StatusOK,
			usageBody:     `{"five_hour":{"utilization":12.5,"resets_at":"` + reset5h + `"}}`,
			wantAPICalled: false,
			wantErr:       true,
			wantErrClass:  "cli_not_found",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			apiCalled := false
			var gotAuth, gotBeta string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				apiCalled = true
				gotAuth = r.Header.Get("Authorization")
				gotBeta = r.Header.Get("anthropic-beta")
				w.WriteHeader(tt.usageStatus)
				_, _ = w.Write([]byte(tt.usageBody))
			}))
			defer server.Close()

			configDir := t.TempDir()
			var (
				optConfigDir string
				optHomeDir   string
				readKeychain func(context.Context, string) ([]byte, error)
			)
			if tt.useHomeDir {
				optHomeDir = configDir
			} else {
				optConfigDir = configDir
			}
			if tt.useKeychain {
				wantService := "Claude Code-credentials"
				if !tt.useHomeDir {
					sum := sha256.Sum256([]byte(configDir))
					wantService = "Claude Code-credentials-" + hex.EncodeToString(sum[:])[:8]
				}
				readKeychain = func(_ context.Context, service string) ([]byte, error) {
					if service != wantService {
						return nil, errors.New("unexpected keychain service")
					}
					return []byte(tt.credsJSON), nil
				}
			} else if tt.credsJSON != "" {
				if err := os.WriteFile(filepath.Join(configDir, ".credentials.json"), []byte(tt.credsJSON), 0o600); err != nil {
					t.Fatalf("write credentials: %v", err)
				}
				readKeychain = func(context.Context, string) ([]byte, error) {
					return nil, errors.New("keychain should not be called")
				}
			} else {
				readKeychain = func(context.Context, string) ([]byte, error) {
					return nil, errors.New("keychain read failed")
				}
			}

			client := &http.Client{Transport: &http.Transport{}}
			t.Cleanup(client.CloseIdleConnections)

			cmdFactory := authStatusCmd(tt.authStatusJSON, tt.authStatusFail)
			if tt.missingCLI {
				missingPath := filepath.Join(t.TempDir(), "missing-claude")
				cmdFactory = func(ctx context.Context, args []string) *exec.Cmd {
					return exec.CommandContext(ctx, missingPath, args...)
				}
			}

			backend, err := NewAgentBackend(Options{
				CommandFactoryWithArgs: cmdFactory,
				ConfigDir:              optConfigDir,
				HomeDir:                optHomeDir,
				IgnoreAmbientConfigDir: tt.useHomeDir,
				UsageURL:               server.URL,
				HTTPClient:             client,
				ReadKeychain:           readKeychain,
				Now:                    func() time.Time { return now },
			})
			if err != nil {
				t.Fatalf("NewAgentBackend() error = %v", err)
			}

			obs, err := backend.ReadCapacity(t.Context())
			if tt.wantErr {
				if err == nil {
					t.Fatalf("ReadCapacity() error = nil, want %q", tt.wantErrClass)
				}
				if gotClass := runner.SafeProviderErrorClass(err); gotClass != tt.wantErrClass {
					t.Fatalf("SafeProviderErrorClass(%v) = %q, want %q", err, gotClass, tt.wantErrClass)
				}
				if apiCalled != tt.wantAPICalled {
					t.Fatalf("apiCalled = %v, want %v", apiCalled, tt.wantAPICalled)
				}
				if tt.usageStatus == http.StatusTooManyRequests || (tt.credsJSON == "" && !tt.missingCLI) {
					if obs.AccountLabel != "user@example.com" || obs.AccountState != "signed_in" || !obs.AccountKnown || obs.Billing != "subscription" {
						t.Fatalf("ReadCapacity() discarded auth status on usage failure: %+v", obs)
					}
					usage := &runner.ProviderUsage{}
					priorAt := now.Add(-15 * time.Minute)
					priorReset := now.Add(2 * time.Hour)
					exhaustedPct := 100.0
					usage.ObserveAccount("claude", "acct-claude", "user@example.com")
					usage.ObserveBilling("claude", "subscription")
					usage.Observe("claude", &telemetry.RateLimits{
						Primary: &telemetry.RateLimitBucket{
							WindowKind:  "five_hour",
							PercentUsed: &exhaustedPct,
							Status:      telemetry.RateLimitStatusExhausted,
							ObservedAt:  &priorAt,
							ResetAt:     &priorReset,
						},
					})
					if pollErr := usage.PollProvider(t.Context(), config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode}, backend, now); pollErr == nil {
						t.Fatalf("PollProvider() = nil, want %q error", tt.wantErrClass)
					}
					snap := usage.Snapshot("claude")
					if snap.Availability != "exhausted" || !snap.ResetAt.Equal(priorReset) || !snap.StatusObservedAt.Equal(priorAt) || len(snap.Windows) != 1 || snap.Windows[0].PercentUsed == nil || *snap.Windows[0].PercentUsed != 100 {
						t.Fatalf("prior exhausted observation not preserved after failure: %+v", snap)
					}
					switchedUsage := &runner.ProviderUsage{}
					switchedUsage.ObserveAccount("claude", "acct-old", "old@example.com")
					if pollErr := switchedUsage.PollProvider(t.Context(), config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode}, backend, now); pollErr == nil {
						t.Fatalf("PollProvider() after account switch = nil, want %q error", tt.wantErrClass)
					}
					switchedSnap := switchedUsage.Snapshot("claude")
					if switchedSnap.AccountLabel != "user@example.com" || switchedSnap.AccountState != "signed_in" {
						t.Fatalf("account switch not recorded when OAuth credentials missing/failed: %+v", switchedSnap)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("ReadCapacity() error = %v", err)
			}
			if apiCalled != tt.wantAPICalled {
				t.Fatalf("apiCalled = %v, want %v", apiCalled, tt.wantAPICalled)
			}
			if tt.wantAPICalled {
				if gotBeta != claudeOAuthBetaHeader {
					t.Fatalf("anthropic-beta = %q, want %q", gotBeta, claudeOAuthBetaHeader)
				}
				if gotAuth == "" {
					t.Fatal("missing Authorization header")
				}
			}
			if obs.Billing != tt.wantBilling {
				t.Fatalf("Billing = %q, want %q", obs.Billing, tt.wantBilling)
			}
			if obs.AccountLabel != tt.wantAccount {
				t.Fatalf("AccountLabel = %q, want %q", obs.AccountLabel, tt.wantAccount)
			}
			if tt.wantState != "" && (obs.AccountState != tt.wantState || obs.AccountKnown != tt.wantKnown) {
				t.Fatalf("AccountState/AccountKnown = (%q, %v), want (%q, %v)", obs.AccountState, obs.AccountKnown, tt.wantState, tt.wantKnown)
			}
			if obs.Status.Available != tt.wantAvailable {
				t.Fatalf("Status.Available = %v, want %v", obs.Status.Available, tt.wantAvailable)
			}
			if tt.want5h == nil && tt.wantWeekly == nil {
				if obs.RateLimits != nil {
					t.Fatalf("RateLimits = %#v, want nil", obs.RateLimits)
				}
				return
			}
			if obs.RateLimits == nil {
				t.Fatal("RateLimits = nil, want populated")
			}
			if tt.want5h != nil {
				got := obs.RateLimits.Primary
				if got == nil || got.WindowKind != "five_hour" || got.PercentUsed == nil || *got.PercentUsed != *tt.want5h {
					t.Fatalf("Primary = %#v, want five_hour %.1f", got, *tt.want5h)
				}
				if got.ResetAt == nil || got.ResetAt.Format(time.RFC3339) != reset5h {
					t.Fatalf("Primary.ResetAt = %v, want %s", got.ResetAt, reset5h)
				}
				if *tt.want5h >= 100 && got.Status != telemetry.RateLimitStatusExhausted {
					t.Fatalf("Primary.Status = %q, want exhausted", got.Status)
				}
			}
			if tt.wantWeekly != nil {
				got := obs.RateLimits.Secondary
				if got == nil || got.WindowKind != "weekly" || got.PercentUsed == nil || *got.PercentUsed != *tt.wantWeekly {
					t.Fatalf("Secondary = %#v, want weekly %.1f", got, *tt.wantWeekly)
				}
				if got.ResetAt == nil || got.ResetAt.Format(time.RFC3339) != reset7d {
					t.Fatalf("Secondary.ResetAt = %v, want %s", got.ResetAt, reset7d)
				}
			}
		})
	}
}

func floatPtr(v float64) *float64 { return &v }

func jsonInt(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}
