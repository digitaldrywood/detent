package runnerauth

import (
	"strings"
	"testing"
)

func TestLocalChecksValidation(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		checks LocalChecks
		valid  bool
	}{
		{"runner commit policy", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", CommitName: "Enrolled runner", CommitEmail: "machine@runners.detent.invalid", CommitSigning: "unsigned"}, true},
		{"invalid signing mode", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", CommitSigning: "pinentry"}, false},
		{"multiline commit identity", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", CommitName: "Runner\nother"}, false},
		{"configuration detail", LocalChecks{Checkout: "passed", Configuration: "failed", ConfigurationMessage: "intake: retired configuration key", ConfigurationFix: "Run detent config migrate detent.yaml", Doctor: "pending", Provider: "pending"}, true},
		{"multiline configuration detail", LocalChecks{Checkout: "passed", ConfigurationMessage: "line one\nline two", Doctor: "pending", Provider: "pending"}, false},
		{"unbounded configuration detail", LocalChecks{Checkout: "passed", ConfigurationMessage: strings.Repeat("x", 8001), Doctor: "pending", Provider: "pending"}, false},
		{"running configuration", LocalChecks{Checkout: "passed", Configuration: "running", Doctor: "pending", Provider: "pending"}, true},
		{"raw configuration", LocalChecks{Checkout: "passed", Configuration: "secret-token", Doctor: "pending", Provider: "pending"}, false},
		{"pending", LocalChecks{Checkout: "failed", Doctor: "pending", Provider: "pending"}, true},
		{"setup failed", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", Setup: "failed"}, true},
		{"raw setup output", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", Setup: "secret-token"}, false},
		{"passed", LocalChecks{Checkout: "passed", Doctor: "warning", Provider: "passed", ProviderKinds: []string{"codex", "claude-code"}}, true},
		{"runner backend kinds", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"claude_code", "codex", "pi_agent", "opencode", "antigravity"}}, true},
		{"duplicate provider", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"claude_code", "claude_code"}}, false},
		{"raw doctor output", LocalChecks{Checkout: "passed", Doctor: "secret-token", Provider: "passed"}, false},
		{"raw provider output", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"account-secret"}}, false},
		{"unbounded provider list", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex", "codex", "codex"}}, false},
		{"unknown Pi and OpenCode", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "pending", BackendSignIn: []BackendSignIn{{ID: "pi", Kind: "pi_agent", Status: BackendSignInUnknown}, {ID: "open", Kind: "opencode", Status: BackendSignInUnknown}}}, true},
		{"unsupported Pi failure", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", BackendSignIn: []BackendSignIn{{ID: "pi", Kind: "pi_agent", Status: BackendSignInFailed}}}, false},
		{"provider probe output", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", BackendSignIn: []BackendSignIn{{ID: "codex", Kind: "codex", Status: "raw provider output"}}}, false},
		{"antigravity configured home", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", BackendSignIn: []BackendSignIn{{ID: "agy", Kind: "antigravity", Status: BackendSignInFailed, Home: "/var/tmp/detent-agy-home"}}}, true},
		{"non-antigravity home rejected", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", BackendSignIn: []BackendSignIn{{ID: "codex", Kind: "codex", Status: BackendSignInFailed, Home: "/var/tmp/codex-home"}}}, false},
		{"multiline antigravity home rejected", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", BackendSignIn: []BackendSignIn{{ID: "agy", Kind: "antigravity", Status: BackendSignInFailed, Home: "/var/tmp/agy\nrm -rf /"}}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if err := tt.checks.Validate(); (err == nil) != tt.valid {
				t.Fatalf("Validate()=%v", err)
			}
			if tt.checks.Setup == "failed" && tt.checks.Passed() {
				t.Fatal("failed setup reported readiness")
			}
		})
	}
}

func TestAntigravityLoginCommand(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name string
		home string
		want string
	}{
		{"default home", "", "agy"},
		{"clean path", "/var/tmp/detent-agy-home", "HOME=/var/tmp/detent-agy-home agy"},
		{"path with spaces", "/var/tmp/my agy home", "HOME='/var/tmp/my agy home' agy"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := AntigravityLoginCommand(tt.home); got != tt.want {
				t.Fatalf("AntigravityLoginCommand(%q) = %q, want %q", tt.home, got, tt.want)
			}
		})
	}
}

func TestProviderSignInFix(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name                string
		backendID           string
		kind                string
		home                string
		supportsRunnerLogin bool
		wantCommand         string
		wantHintContains    string
	}{
		{"current codex", "codex", "codex", "", true, "detent hub runner login codex", "Sign in on this runner"},
		{"current claude", "claude-work", "claude_code", "", true, "detent hub runner login claude-work", "Sign in on this runner"},
		{"current antigravity", "agy-shared", "antigravity", "/var/tmp/agy", true, "detent hub runner login agy-shared", "Sign in on this runner"},
		{"current backend ID with spaces", "my codex", "codex", "", true, "detent hub runner login 'my codex'", "Sign in on this runner"},
		{"current backend ID with quote and metachar", "team's;agy", "antigravity", "", true, `detent hub runner login 'team'\''s;agy'`, "Sign in on this runner"},
		{"current empty backend ID falls back to provider", "", "claude_code", "", true, "detent hub runner login claude", "Sign in on this runner"},
		{"legacy codex", "codex", "codex", "", false, "codex login --device-auth", "Sign in on this runner"},
		{"legacy claude", "claude", "claude_code", "", false, "claude auth login", "Sign in on this runner"},
		{"legacy antigravity default home", "agy", "antigravity", "", false, "agy", "options.home"},
		{"legacy antigravity custom home", "agy", "antigravity", "/var/tmp/detent-agy-home", false, "HOME=/var/tmp/detent-agy-home agy", "Sign in on this runner"},
		{"unsupported kind", "pi", "pi_agent", "", true, "", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			gotCmd, gotHint := ProviderSignInFix(tt.backendID, tt.kind, tt.home, tt.supportsRunnerLogin)
			if gotCmd != tt.wantCommand {
				t.Fatalf("ProviderSignInFix(%q, %q, %q, %t) command = %q, want %q", tt.backendID, tt.kind, tt.home, tt.supportsRunnerLogin, gotCmd, tt.wantCommand)
			}
			if tt.wantHintContains != "" && !strings.Contains(gotHint, tt.wantHintContains) {
				t.Fatalf("ProviderSignInFix(%q, %q, %q, %t) hint = %q, want substring %q", tt.backendID, tt.kind, tt.home, tt.supportsRunnerLogin, gotHint, tt.wantHintContains)
			}
		})
	}
}

func TestLocalChecksWorkReady(t *testing.T) {
	t.Parallel()
	for _, tt := range []struct {
		name   string
		checks LocalChecks
		ready  bool
	}{
		{"verified provider", LocalChecks{Checkout: "passed", Doctor: "warning", Provider: "passed", ProviderKinds: []string{"codex"}}, true},
		{"OpenCode has no authentication status", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "pending", ProviderKinds: []string{"opencode"}}, true},
		{"Antigravity requires a verified sign-in", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "pending", ProviderKinds: []string{"antigravity"}}, false},
		{"failed provider beside OpenCode", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"codex", "opencode"}}, false},
		{"Pi has no authentication status", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "pending", ProviderKinds: []string{"pi_agent"}}, true},
		{"Pi with verified Codex", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "pending", ProviderKinds: []string{"codex", "pi_agent"}}, true},
		{"no observed provider", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "pending"}, false},
		{"signed-out provider beside Pi", LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "failed", ProviderKinds: []string{"codex", "pi_agent"}}, false},
		{"checkout not verified", LocalChecks{Checkout: "failed", Doctor: "pending", Provider: "passed", ProviderKinds: []string{"codex"}}, false},
		{"missing configuration", LocalChecks{Configuration: "missing", Checkout: "passed", Doctor: "passed", Provider: "passed"}, false},
		{"setup failed", LocalChecks{Setup: "failed", Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex"}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.checks.WorkReady(); got != tt.ready {
				t.Fatalf("WorkReady()=%t, want %t", got, tt.ready)
			}
		})
	}
}

func TestSigningKeyOwnershipValidateHost(t *testing.T) {
	t.Parallel()
	base := SigningKeyOwnership{
		GitHubAccount: "octocat",
		GitHubKeyID:   42,
		Fingerprint:   "SHA256:abc123",
		State:         "active",
	}
	for _, tt := range []struct {
		name  string
		host  string
		valid bool
	}{
		{"github.com", "github.com", true},
		{"enterprise host", "ghe.example-corp.test", true},
		{"localhost", "localhost", true},
		{"ipv4 literal", "127.0.0.1", true},
		{"empty", "", false},
		{"path injection", "evil.example/api", false},
		{"userinfo injection", "user@evil.example", false},
		{"port injection", "github.com:8443", false},
		{"query injection", "github.com?x=1", false},
		{"fragment injection", "github.com#frag", false},
		{"shell semicolon", "github.com;id", false},
		{"shell subshell", "$(whoami).example", false},
		{"shell backtick", "`id`.example", false},
		{"leading hyphen", "-bad.example", false},
		{"trailing hyphen", "bad-.example", false},
		{"empty label", "a..b.example", false},
		{"leading dot", ".github.com", false},
		{"trailing dot", "github.com.", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			own := base
			own.GitHubHost = tt.host
			if err := own.Validate(); (err == nil) != tt.valid {
				t.Fatalf("Validate(%q) = %v, want valid=%t", tt.host, err, tt.valid)
			}
		})
	}
}
