package piagent

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/telemetry"
)

func TestAgentBackendAccountInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		provider    string
		authJSON    string
		omitFile    bool
		script      string
		nilCmd      bool
		wantRunCmd  bool
		wantErr     bool
		wantBilling string
		wantLabel   string
		wantKnown   bool
		wantAuth    bool
	}{
		{
			name:        "missing auth file is unauthenticated without invoking CLI",
			provider:    "anthropic",
			omitFile:    true,
			wantRunCmd:  false,
			wantBilling: "unknown",
			wantKnown:   true,
		},
		{
			name:        "authenticated oauth provider probes CLI version and records subscription",
			provider:    "anthropic",
			authJSON:    `{"anthropic":{"type":"oauth","access":"tok","email":"pi@example.com"}}`,
			script:      `printf 'pi 1.0.0\n'`,
			wantRunCmd:  true,
			wantBilling: "subscription",
			wantLabel:   "pi@example.com",
			wantKnown:   true,
			wantAuth:    true,
		},
		{
			name:        "two-provider auth selects configured api_key provider without borrowing oauth label",
			provider:    "openai",
			authJSON:    `{"openai":{"type":"api_key","key":"sk-test"},"anthropic":{"type":"oauth","access":"tok","email":"pi@example.com"}}`,
			script:      `printf 'pi 1.0.0\n'`,
			wantRunCmd:  true,
			wantBilling: "api_key",
			wantLabel:   "",
			wantKnown:   true,
			wantAuth:    true,
		},
		{
			name:        "two-provider auth with unset provider probes CLI and records ambiguous unknown observation",
			authJSON:    `{"openai":{"type":"api_key","key":"sk-test"},"anthropic":{"type":"oauth","access":"tok","email":"pi@example.com"}}`,
			script:      `printf 'pi 1.0.0\n'`,
			wantRunCmd:  true,
			wantBilling: "unknown",
			wantLabel:   "",
			wantKnown:   true,
			wantAuth:    true,
		},
		{
			name:        "unmatched configured provider is unauthenticated",
			provider:    "google",
			authJSON:    `{"anthropic":{"type":"oauth","access":"tok","email":"pi@example.com"}}`,
			wantRunCmd:  false,
			wantBilling: "unknown",
			wantKnown:   true,
		},
		{
			name:        "invalid json fails cleanly",
			provider:    "anthropic",
			authJSON:    `not-json`,
			wantRunCmd:  false,
			wantErr:     true,
			wantBilling: "unknown",
		},
		{
			name:        "command failure returns error",
			provider:    "anthropic",
			authJSON:    `{"anthropic":{"type":"oauth","access":"tok","email":"pi@example.com"}}`,
			script:      `exit 1`,
			wantRunCmd:  true,
			wantErr:     true,
			wantBilling: "unknown",
		},
		{
			name:        "nil command factory returns error",
			provider:    "anthropic",
			authJSON:    `{"anthropic":{"type":"oauth","access":"tok","email":"pi@example.com"}}`,
			nilCmd:      true,
			wantRunCmd:  true,
			wantErr:     true,
			wantBilling: "unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if !tt.omitFile {
				if err := os.WriteFile(filepath.Join(dir, "auth.json"), []byte(tt.authJSON), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			var gotArgs []string
			ranCmd := false
			backend, err := NewAgentBackend(Options{
				BackendID: "pi",
				Provider:  tt.provider,
				AuthDir:   dir,
				CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
					ranCmd = true
					gotArgs = slices.Clone(args)
					if tt.nilCmd {
						return nil
					}
					return exec.CommandContext(ctx, "sh", "-c", tt.script)
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			info, err := backend.AccountInfo(t.Context(), runner.AgentProcessRequest{})
			if (err != nil) != tt.wantErr {
				t.Fatalf("AccountInfo() err = %v, wantErr = %v", err, tt.wantErr)
			}
			if ranCmd != tt.wantRunCmd {
				t.Fatalf("ranCmd = %t, want %t", ranCmd, tt.wantRunCmd)
			}
			if tt.wantRunCmd && !slices.Equal(gotArgs, []string{"--version"}) {
				t.Fatalf("CommandFactory args = %v, want [--version]", gotArgs)
			}
			if info.Billing != tt.wantBilling || info.AccountLabel != tt.wantLabel || info.AccountKnown != tt.wantKnown || info.Authenticated != tt.wantAuth {
				t.Fatalf("AccountInfo() = %+v, want billing=%q label=%q known=%t auth=%t", info, tt.wantBilling, tt.wantLabel, tt.wantKnown, tt.wantAuth)
			}
			usage := &runner.ProviderUsage{}
			obsAt := time.Date(2026, time.December, 7, 19, 0, 0, 0, time.UTC)
			pollErr := usage.PollProvider(t.Context(), config.AgentBackend{ID: "pi", Kind: config.AgentBackendPiAgent, Provider: tt.provider}, backend, obsAt)
			if (pollErr != nil) != tt.wantErr {
				t.Fatalf("PollProvider() err = %v, wantErr = %v", pollErr, tt.wantErr)
			}
			snap := usage.Snapshot("pi")
			if !tt.wantErr && tt.wantAuth {
				if snap.Availability != "unknown" || !snap.StatusObservedAt.Equal(obsAt) || snap.Billing != tt.wantBilling || snap.AccountLabel != tt.wantLabel {
					t.Fatalf("startup PollProvider() snapshot = %+v, want unknown availability at %v with billing=%q label=%q", snap, obsAt, tt.wantBilling, tt.wantLabel)
				}
				refreshAt := obsAt.Add(time.Hour)
				if err := usage.PollProvider(t.Context(), config.AgentBackend{ID: "pi", Kind: config.AgentBackendPiAgent, Provider: tt.provider}, backend, refreshAt); err != nil {
					t.Fatalf("hourly PollProvider() err = %v", err)
				}
				snap = usage.Snapshot("pi")
				if snap.Availability != "unknown" || !snap.StatusObservedAt.Equal(refreshAt) || snap.Billing != tt.wantBilling || snap.AccountLabel != tt.wantLabel {
					t.Fatalf("hourly PollProvider() snapshot = %+v, want unknown availability at %v with billing=%q label=%q", snap, refreshAt, tt.wantBilling, tt.wantLabel)
				}
			} else if !tt.wantErr && (snap.Availability != "" || !snap.StatusObservedAt.IsZero()) {
				t.Fatalf("unauthenticated PollProvider() snapshot = %+v, want empty availability and zero observed timestamp", snap)
			}
		})
	}
}

func TestAgentBackendAccountInfoUnavailableAuthDirPreservesPriorObservation(t *testing.T) {
	t.Setenv("PI_CODING_AGENT_DIR", "")
	t.Setenv("HOME", "")

	backend, err := NewAgentBackend(Options{
		BackendID: "pi",
		Provider:  "anthropic",
		CommandFactory: func(ctx context.Context, _ []string) *exec.Cmd {
			t.Fatal("CommandFactory should not run when auth directory resolution fails")
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	info, err := backend.AccountInfo(t.Context(), runner.AgentProcessRequest{})
	if err == nil {
		t.Fatalf("AccountInfo() err = nil, want auth directory error (info=%+v)", info)
	}
	if info.AccountKnown || info.Authenticated {
		t.Fatalf("AccountInfo() on auth dir error = %+v, want AccountKnown=false Authenticated=false", info)
	}

	usage := &runner.ProviderUsage{}
	priorAt := time.Date(2026, time.December, 7, 18, 0, 0, 0, time.UTC)
	pct := 25.0
	usage.ObserveAccountLabel("pi", "pi@example.com")
	usage.ObserveBilling("pi", "subscription")
	usage.Observe("pi", &telemetry.RateLimits{
		Primary: &telemetry.RateLimitBucket{WindowKind: "five_hour", PercentUsed: &pct, ObservedAt: &priorAt},
	})

	pollErr := usage.PollProvider(t.Context(), config.AgentBackend{ID: "pi", Kind: config.AgentBackendPiAgent, Provider: "anthropic"}, backend, priorAt.Add(time.Hour))
	if pollErr == nil {
		t.Fatal("PollProvider() err = nil, want auth directory error")
	}
	if got := runner.SafeProviderErrorClass(pollErr); got == "" {
		t.Fatal("SafeProviderErrorClass(pollErr) is empty")
	}
	snap := usage.Snapshot("pi")
	if snap.AccountLabel != "pi@example.com" || snap.Billing != "subscription" || snap.Availability != "available" || !snap.StatusObservedAt.Equal(priorAt) {
		t.Fatalf("Snapshot after auth dir error = %+v, want prior valid observation preserved", snap)
	}
}
