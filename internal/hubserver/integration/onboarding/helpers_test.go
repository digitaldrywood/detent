package onboarding_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/integrationpage"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/onboarding"
)

const integrationPageMaintenanceBytes = integrationpage.MaintenanceBytes

func onboardingViewerKey(t *testing.T, credential accessstore.Credential) string {
	t.Helper()
	v := projectstore.OnboardingViewer{
		ID:            credential.ID,
		Hash:          credential.Hash,
		Scope:         credential.Scope,
		NativeOnly:    credential.NativeOnly,
		UserID:        credential.UserID,
		Membership:    credential.MembershipID,
		KeyKind:       credential.Kind,
		ProjectAccess: credential.ProjectAccess,
	}
	if credential.UserID != "" {
		v.KeyScope = credential.KeyScope
	}
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256(raw)
	return hex.EncodeToString(hash[:])
}

func saveOnboardingView(t *testing.T, h *hubfixture.Hub, base, token string) {
	t.Helper()
	current := h.Request(t, http.MethodGet, base+"/onboarding", token, nil)
	hubfixture.RequireStatus(t, current, http.StatusOK)
	var page onboarding.Project
	hubfixture.Decode(t, current, &page)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodPut, base+"/onboarding", token, map[string]any{"idempotency_key": hubapi.NewID("onboarding"), "progress": page.Progress}), http.StatusOK)
}

type policyAPITransport struct{ handler http.Handler }

func (transport policyAPITransport) RoundTrip(request *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	transport.handler.ServeHTTP(recorder, request)
	return recorder.Result(), nil
}
