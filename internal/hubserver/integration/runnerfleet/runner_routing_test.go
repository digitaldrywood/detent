package runnerfleet_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

func TestSpriteRunnerAccessRouting(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name, initial, report string
		tier                  *string
		sprite                bool
		status                int
	}{
		{"machine sandbox", "native-trusted", "", new("sandbox"), false, http.StatusOK},
		{"sprite sandbox requests a fresh probe", "native-trusted", `{"test":["native-trusted"]}`, new("sandbox"), true, http.StatusOK},
		{"sprite sandbox selection with unavailable backend", "native-trusted", `{"p/codex":["native-trusted","sandbox"],"p/claude":["native-trusted"]}`, new("sandbox"), true, http.StatusOK},
		{"sprite sandbox after passing probe", "native-trusted", `{"p/codex":["native-trusted","sandbox"]}`, new("sandbox"), true, http.StatusOK},
		{"legacy sprite preserved", "sandbox", "", nil, true, http.StatusOK},
		{"legacy sprite full access", "sandbox", "", new("native-trusted"), true, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
			r := hubfixture.PrepareRunner(t, f, runnerauth.Read, runnerauth.Heartbeat)
			r.Redemption.IsolationTier = test.initial
			if test.sprite {
				r.Redemption.SpriteName = r.Redemption.Hostname
			}
			r.Enroll(t)
			if test.report != "" {
				var report isolation.Report
				if err := json.Unmarshal([]byte(test.report), &report); err != nil {
					t.Fatal(err)
				}
				if err := f.Hub.Config.TenantRepository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
					return w.ReplaceRunnerBackendIsolation(t.Context(), r.Binding.RunnerID, report)
				}); err != nil {
					t.Fatal(err)
				}
			}
			var before runnerauth.Runner
			hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, r.IdentityPath()+"/routing", r.Redemption.Credential, nil), &before)
			request := runnerRoutingRequest{RoutingChange: runnerauth.RoutingChange{ExpectedRevision: before.Revision, Routing: before.Routing}, IsolationTier: test.tier}
			response := f.Hub.Request(t, http.MethodPut, r.IdentityPath()+"/routing", hubfixture.AdminToken, request)
			hubfixture.RequireStatus(t, response, test.status)
			var after runnerauth.Runner
			hubfixture.Decode(t, f.Hub.Request(t, http.MethodGet, r.IdentityPath()+"/routing", r.Redemption.Credential, nil), &after)
			want, revision := test.initial, before.Revision
			if test.status == http.StatusOK {
				revision++
				if test.tier != nil {
					want = *test.tier
				}
			}
			if after.IsolationTier != want || after.Revision != revision {
				t.Fatalf("routing tier=%s revision=%d, want %s revision=%d", after.IsolationTier, after.Revision, want, revision)
			}
		})
	}
}
