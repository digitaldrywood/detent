package opencode

import (
	"context"
	"os/exec"
	"slices"
	"testing"

	"github.com/digitaldrywood/detent/internal/runner"
)

func TestAgentBackendAccountInfo(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		provider          string
		script            string
		nilCmd            bool
		wantErr           bool
		wantBilling       string
		wantLabel         string
		wantKnown         bool
		wantAuthenticated bool
	}{
		{
			name:        "unauthenticated empty array",
			script:      `printf '[]\n'`,
			wantBilling: "unknown",
			wantKnown:   true,
		},
		{
			name:              "authenticated oauth subscription with email",
			script:            `printf '[{"provider":"anthropic","type":"oauth","email":"opencode@example.com"}]\n'`,
			wantBilling:       "subscription",
			wantLabel:         "opencode@example.com",
			wantKnown:         true,
			wantAuthenticated: true,
		},
		{
			name:              "authenticated api key object map",
			script:            `printf '{"openai":{"type":"api","account":"acct-api"}}\n'`,
			wantBilling:       "api_key",
			wantLabel:         "acct-api",
			wantKnown:         true,
			wantAuthenticated: true,
		},
		{
			name:              "two-provider map selects configured oauth provider without mixing api key entry",
			provider:          "anthropic",
			script:            `printf '{"openai":{"type":"api"},"anthropic":{"type":"oauth","email":"opencode@example.com"}}\n'`,
			wantBilling:       "subscription",
			wantLabel:         "opencode@example.com",
			wantKnown:         true,
			wantAuthenticated: true,
		},
		{
			name:              "two-provider map selects configured api key provider without borrowing oauth label",
			provider:          "openai",
			script:            `printf '{"openai":{"type":"api"},"anthropic":{"type":"oauth","email":"opencode@example.com"}}\n'`,
			wantBilling:       "api_key",
			wantLabel:         "",
			wantKnown:         true,
			wantAuthenticated: true,
		},
		{
			name:              "two-provider map with unset provider records deterministic ambiguous authenticated result",
			script:            `printf '{"openai":{"type":"api"},"anthropic":{"type":"oauth","email":"opencode@example.com"}}\n'`,
			wantBilling:       "unknown",
			wantLabel:         "",
			wantKnown:         true,
			wantAuthenticated: true,
		},
		{
			name:        "two-provider map with unmatched configured provider treats backend as unauthenticated",
			provider:    "google",
			script:      `printf '{"openai":{"type":"api"},"anthropic":{"type":"oauth","email":"opencode@example.com"}}\n'`,
			wantBilling: "unknown",
			wantLabel:   "",
			wantKnown:   true,
		},
		{
			name:        "invalid json fails cleanly",
			script:      `printf 'not-json\n'`,
			wantErr:     true,
			wantBilling: "unknown",
		},
		{
			name:        "command failure returns error",
			script:      `exit 1`,
			wantErr:     true,
			wantBilling: "unknown",
		},
		{
			name:        "nil command factory returns error",
			nilCmd:      true,
			wantErr:     true,
			wantBilling: "unknown",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var gotArgs []string
			backend, err := NewAgentBackend(Options{
				BackendID: "opencode",
				Provider:  tt.provider,
				CommandFactory: func(ctx context.Context, args []string) *exec.Cmd {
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
			wantArgs := []string{"--standalone", "auth", "list", "--format", "json"}
			if !slices.Equal(gotArgs, wantArgs) {
				t.Fatalf("CommandFactory args = %v, want %v", gotArgs, wantArgs)
			}
			if info.Billing != tt.wantBilling || info.AccountLabel != tt.wantLabel || info.AccountKnown != tt.wantKnown || info.Authenticated != tt.wantAuthenticated {
				t.Fatalf("AccountInfo() = %+v, want billing=%q label=%q known=%t authenticated=%t", info, tt.wantBilling, tt.wantLabel, tt.wantKnown, tt.wantAuthenticated)
			}
		})
	}
}
