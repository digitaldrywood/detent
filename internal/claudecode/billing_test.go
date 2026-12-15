package claudecode

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

func TestInitBillingObservation(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ source, auth, want string }{
		{"oauth", "", "subscription"}, {"", "claude.ai", "subscription"},
		{"ANTHROPIC_API_KEY", "", "api_key"}, {"apiKeyHelper", "", "api_key"},
		{"/login managed key", "", "api_key"}, {"user", "", "api_key"},
		{"project", "", "api_key"}, {"org", "", "api_key"}, {"temporary", "", "api_key"},
		{"none", "bedrock", "api_key"}, {"none", "", "unknown"},
		{"", "", "unknown"}, {"unrecognized", "", "unknown"},
	} {
		t.Run(test.source+"/"+test.auth, func(t *testing.T) {
			state := &turnState{}
			var got string
			err := state.apply(claudeEvent{Type: "system", Subtype: "init", SessionID: "session", APIKeySource: test.source, AuthSource: test.auth}, false, func(update runner.AgentUpdate) error { got = update.Billing; return nil })
			if err != nil || got != test.want {
				t.Fatalf("billing = %q, err = %v, want %q", got, err, test.want)
			}
		})
	}
}

func TestNativeClaudeBilling(t *testing.T) {
	t.Parallel()
	const syntheticSecret = "sk-ant-oat01-synthetic-credential-marker"
	for _, test := range []struct {
		name, raw, want, wantLabel, wantState string
		wantKnown, wantAuth, fails            bool
	}{
		{"subscription", `{"loggedIn":true,"authMethod":"claude.ai","apiKeySource":"none","email":"private@example.com"}`, "subscription", "private@example.com", "signed_in", true, true, false},
		{"oauth token", `{"loggedIn":true,"authMethod":"oauth_token"}`, "subscription", "", "signed_in", true, true, false},
		{"key overrides login", `{"loggedIn":true,"authMethod":"claude.ai","apiKeySource":"ANTHROPIC_API_KEY","email":"operator@example.com"}`, "api_key", "operator@example.com", "signed_in", true, true, false},
		{"third party", `{"loggedIn":true,"authMethod":"third_party"}`, "api_key", "", "signed_in", true, true, false},
		{"logged in without email or billing", `{"loggedIn":true,"authMethod":"","apiKeySource":"none"}`, "unknown", "", "signed_in", true, true, false},
		{"token shaped email rejected", `{"loggedIn":true,"authMethod":"claude.ai","email":"` + syntheticSecret + `"}`, "subscription", "", "signed_in", true, true, false},
		{"bearer token email rejected", `{"loggedIn":true,"authMethod":"claude.ai","email":"Bearer ` + syntheticSecret + `"}`, "subscription", "", "signed_in", true, true, false},
		{"display name email rejected", `{"loggedIn":true,"authMethod":"claude.ai","email":"Operator <operator@example.com>"}`, "subscription", "", "signed_in", true, true, false},
		{"not signed in", `{"loggedIn":false,"authMethod":"none","email":"private@example.com"}`, "unknown", "", "signed_out", true, false, false},
		{"old client", `{}`, "unknown", "", "unknown", false, false, false},
		{"invalid", `private@example.com`, "unknown", "", "unknown", false, false, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.json")
			if err := os.WriteFile(path, []byte(test.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			backend, err := NewAgentBackend(Options{
				CommandFactory: catCommand(path, "", 0),
				ConfigDir:      t.TempDir(),
				ReadKeychain:   func(context.Context, string) ([]byte, error) { return nil, errors.New("keychain disabled in test") },
			})
			if err != nil {
				t.Fatal(err)
			}
			got, err := backend.BillingBasis(t.Context(), runner.AgentProcessRequest{})
			if got != test.want || (err != nil) != test.fails {
				t.Fatalf("billing = %q, err = %v, want %q", got, err, test.want)
			}
			info, err := backend.AccountInfo(t.Context(), runner.AgentProcessRequest{})
			if info.Billing != test.want || info.AccountLabel != test.wantLabel || info.AccountState != test.wantState || info.AccountKnown != test.wantKnown || info.Authenticated != test.wantAuth || (err != nil) != test.fails {
				t.Fatalf("account info = %+v, err = %v, want (billing=%q label=%q state=%q known=%v auth=%v)", info, err, test.want, test.wantLabel, test.wantState, test.wantKnown, test.wantAuth)
			}
			if err != nil && strings.Contains(err.Error(), "private@example.com") {
				t.Fatal("native content leaked into error")
			}
			report := providercapacity.Report{
				Provider:     "anthropic",
				Backend:      "claude",
				AccountAlias: "runner",
				AccountLabel: info.AccountLabel,
				AccountState: info.AccountState,
				Billing:      info.Billing,
				Models:       []string{"sonnet"},
				Availability: "unknown",
				ObservedAt:   time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC),
			}
			if err := providercapacity.Validate([]providercapacity.Report{report}); err != nil {
				t.Fatalf("Validate(report) = %v", err)
			}
			payload, err := json.Marshal(report)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(payload), syntheticSecret) {
				t.Fatalf("serialized report leaked credential marker: %s", payload)
			}
			usage := &runner.ProviderUsage{}
			obsAt := time.Date(2026, time.December, 7, 19, 0, 0, 0, time.UTC)
			pollErr := usage.PollProvider(t.Context(), config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode}, backend, obsAt)
			wantPollFail := test.fails || (test.wantAuth && test.want != "api_key")
			if (pollErr != nil) != wantPollFail {
				t.Fatalf("PollProvider() err = %v, want fails=%t", pollErr, wantPollFail)
			}
			snap := usage.Snapshot("claude")
			if !wantPollFail && test.wantAuth {
				if snap.Availability != "unknown" || !snap.StatusObservedAt.Equal(obsAt) || snap.Billing != test.want || snap.AccountLabel != test.wantLabel {
					t.Fatalf("PollProvider() snapshot = %+v, want unknown availability at %v with billing=%q label=%q", snap, obsAt, test.want, test.wantLabel)
				}
			} else if !wantPollFail && (snap.Availability != "" || !snap.StatusObservedAt.IsZero()) {
				t.Fatalf("unauthenticated PollProvider() snapshot = %+v, want empty availability and zero observed timestamp", snap)
			}
			if test.fails {
				priorUsage := &runner.ProviderUsage{}
				priorAt := obsAt.Add(-15 * time.Minute)
				priorReset := obsAt.Add(2 * time.Hour)
				exhaustedPct := 100.0
				priorUsage.ObserveAccount("claude", "acct-claude", "user@example.com")
				priorUsage.ObserveBilling("claude", "subscription")
				priorUsage.Observe("claude", &telemetry.RateLimits{
					Primary: &telemetry.RateLimitBucket{
						WindowKind:  "five_hour",
						PercentUsed: &exhaustedPct,
						Status:      telemetry.RateLimitStatusExhausted,
						ObservedAt:  &priorAt,
						ResetAt:     &priorReset,
					},
				})
				if err := priorUsage.PollProvider(t.Context(), config.AgentBackend{ID: "claude", Kind: config.AgentBackendClaudeCode}, backend, obsAt); err == nil {
					t.Fatalf("PollProvider() with prior state = nil, want error")
				}
				preserved := priorUsage.Snapshot("claude")
				if preserved.Availability != "exhausted" || !preserved.ResetAt.Equal(priorReset) || !preserved.StatusObservedAt.Equal(priorAt) || preserved.AccountLabel != "user@example.com" || len(preserved.Windows) != 1 || preserved.Windows[0].PercentUsed == nil || *preserved.Windows[0].PercentUsed != 100 {
					t.Fatalf("prior exhausted observation not preserved on invalid auth status: %+v", preserved)
				}
			}
		})
	}
}
