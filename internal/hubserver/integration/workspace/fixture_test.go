package workspace_test

import (
	"net/http"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func nativeAttemptFixtureLease(t *testing.T, r hubfixture.Runner, issue tracker.NativeIssue, session string) tracker.NativeLease {
	t.Helper()
	capacity := hubfixture.CapacityReport(r.Hub.Now())
	capacity.SharedAccountAlias = string(r.Binding.RunnerID)
	hubfixture.PublishCapacity(t, r.Native, r, capacity)
	claimed := r.Hub.Request(t, http.MethodPost, r.Base+"/claims", r.Redemption.Credential, hubfixture.ProviderClaim(r, issue, session))
	hubfixture.RequireStatus(t, claimed, http.StatusOK)
	var lease tracker.NativeLease
	hubfixture.Decode(t, claimed, &lease)
	return lease
}
