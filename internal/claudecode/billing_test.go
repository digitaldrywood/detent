package claudecode

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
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
	for _, test := range []struct {
		name, raw, want, wantIdentity string
		fails                         bool
	}{
		{"subscription", `{"loggedIn":true,"authMethod":"claude.ai","apiKeySource":"none","email":"private@example.com"}`, "subscription", "private@example.com", false},
		{"org fallback", `{"loggedIn":true,"authMethod":"claude.ai","orgName":"Example Org"}`, "subscription", "Example Org", false},
		{"secret redacted", `{"loggedIn":true,"authMethod":"claude.ai","email":"sk-ant-api03-secret"}`, "subscription", "", false},
		{"oauth token", `{"loggedIn":true,"authMethod":"oauth_token"}`, "subscription", "", false},
		{"key overrides login", `{"loggedIn":true,"authMethod":"claude.ai","apiKeySource":"ANTHROPIC_API_KEY"}`, "api_key", "", false},
		{"third party", `{"loggedIn":true,"authMethod":"third_party"}`, "api_key", "", false},
		{"not signed in", `{"loggedIn":false,"authMethod":"none"}`, "unknown", providercapacity.AccountIdentityUnauthenticated, false},
		{"old client", `{}`, "unknown", providercapacity.AccountIdentityUnauthenticated, false},
		{"invalid", `private@example.com`, "unknown", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "status.json")
			if err := os.WriteFile(path, []byte(test.raw), 0o600); err != nil {
				t.Fatal(err)
			}
			backend, err := NewAgentBackend(Options{CommandFactory: catCommand(path, "", 0)})
			if err != nil {
				t.Fatal(err)
			}
			status, err := backend.ProviderStatus(t.Context(), runner.AgentProcessRequest{})
			if status.Billing != test.want || status.AccountIdentity != test.wantIdentity || (err != nil) != test.fails {
				t.Fatalf("status = %+v, err = %v, want billing=%q identity=%q", status, err, test.want, test.wantIdentity)
			}
			if err != nil && strings.Contains(err.Error(), "private@example.com") {
				t.Fatal("native content leaked into error")
			}
		})
	}
}
