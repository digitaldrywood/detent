package oauth_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/entryfixture"
	"github.com/digitaldrywood/detent/internal/cloudentry/internal/harness"
	"github.com/digitaldrywood/detent/internal/cloudentry/oauth"
)

func TestOAuthDeviceAuthorization(t *testing.T) {
	t.Parallel()
	f := entryfixture.New(t)
	<-f.Service.OAuthBackfillDone()
	handler := f.Service.Handler()
	terminal := harness.NewBrowser(t, handler)
	owner := harness.NewBrowser(t, handler)
	member := harness.NewBrowser(t, handler)
	prefill := "example-computer"
	client := harness.RegisterOAuth(t, terminal, "Detent CLI ("+prefill+")", "none")
	otherClient := harness.RegisterOAuth(t, terminal, "Other Example Computer", "none")
	confidential := harness.RegisterOAuth(t, terminal, "Example Web Client", "client_secret_basic")
	metadata := terminal.Do(http.MethodGet, "/.well-known/oauth-authorization-server", nil, nil)
	var advertised struct {
		Endpoint string   `json:"device_authorization_endpoint"`
		Grants   []string `json:"grant_types_supported"`
	}
	if err := json.Unmarshal([]byte(metadata.Body), &advertised); err != nil || advertised.Endpoint != harness.PublicURL+"/oauth/device_authorization" || !slices.Contains(advertised.Grants, oauth.DeviceGrantType) {
		t.Fatalf("device authorization metadata: %s", metadata.Body)
	}

	expectProblem := func(reply harness.Page, want string) {
		t.Helper()
		var problem struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal([]byte(reply.Body), &problem); err != nil || reply.StatusCode != http.StatusBadRequest || problem.Error != want {
			t.Fatalf("status=%d body=%s, want %q", reply.StatusCode, reply.Body, want)
		}
	}
	for _, test := range []struct {
		client, resource, scope, runnerScope, isolationTier, isolationNote, want string
	}{
		{confidential.ID, "/cli", oauth.ScopeCLI, "", "", "", "invalid_client"},
		{client.ID, "/mcp", oauth.ScopeCLI, "", "", "", "invalid_target"},
		{client.ID, "/cli", oauth.Scope, "", "", "", "invalid_scope"},
		{client.ID, "/cli", oauth.ScopeCLI, "choose", "root", "", "invalid_request"},
		{client.ID, "/cli", oauth.ScopeCLI, "", "sandbox", "", "invalid_request"},
		{client.ID, "/cli", oauth.ScopeCLI, "choose", "sandbox", "evil", "invalid_request"},
		{client.ID, "/cli", oauth.ScopeCLI, "", "", "antigravity", "invalid_request"},
	} {
		form := url.Values{"client_id": {test.client}, "resource": {harness.PublicURL + test.resource}, "scope": {test.scope}}
		if test.runnerScope != "" {
			form.Set("runner_scope", test.runnerScope)
		}
		if test.isolationTier != "" {
			form.Set(oauth.RunnerIsolationTierParameter, test.isolationTier)
		}
		if test.isolationNote != "" {
			form.Set(oauth.RunnerIsolationNoteParameter, test.isolationNote)
		}
		response := terminal.Do(http.MethodPost, "/oauth/device_authorization", form, nil)
		expectProblem(response, test.want)
	}

	start := func(client oauth.Client, editable bool, isolationTier, isolationNote string) oauth.DeviceAuthorization {
		t.Helper()
		request := url.Values{"client_id": {client.ID}, "resource": {harness.PublicURL + "/cli"}, "scope": {oauth.ScopeCLI}, "runner_scope": {"choose"}}
		if editable {
			request.Set("runner_name_edit", "true")
		}
		if isolationTier != "" {
			request.Set(oauth.RunnerIsolationTierParameter, isolationTier)
		}
		if isolationNote != "" {
			request.Set(oauth.RunnerIsolationNoteParameter, isolationNote)
		}
		response := terminal.Do(http.MethodPost, "/oauth/device_authorization", request, nil)
		var device oauth.DeviceAuthorization
		if err := json.Unmarshal([]byte(response.Body), &device); response.StatusCode != http.StatusOK || err != nil || len(device.UserCode) != 9 || device.DeviceCode == "" ||
			device.ExpiresIn != 600 || device.Interval != 5 || device.VerificationURI != harness.PublicURL+"/oauth/device" || device.VerificationURIComplete != device.VerificationURI+"?user_code="+device.UserCode ||
			response.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("device authorization status=%d, invalid response", response.StatusCode)
		}
		return device
	}
	poll := func(device oauth.DeviceAuthorization, clientID string) harness.Page {
		return terminal.Do(http.MethodPost, "/oauth/token", url.Values{"grant_type": {oauth.DeviceGrantType}, "device_code": {device.DeviceCode}, "client_id": {clientID}}, nil)
	}
	expectToken := func(reply harness.Page, org, scope, name, isolationTier string, projects []string) oauth.TokenResponse {
		t.Helper()
		var token oauth.TokenResponse
		if err := json.Unmarshal([]byte(reply.Body), &token); err != nil || reply.StatusCode != http.StatusOK ||
			token.AccessToken == "" || token.RefreshToken == "" || token.TokenType != "Bearer" || token.ExpiresIn <= 0 || token.Scope != oauth.ScopeCLI ||
			token.OrganizationID != org || token.RunnerScope != scope || !slices.Equal(token.RunnerProjectIDs, projects) || reply.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("token status=%d organization=%q scope=%q projects=%q", reply.StatusCode, token.OrganizationID, token.RunnerScope, token.RunnerProjectIDs)
		}
		if token.RunnerName != name {
			t.Errorf("device token name = %q, want %q", token.RunnerName, name)
		}
		if token.RunnerIsolationTier != isolationTier {
			t.Errorf("device token isolation tier = %q, want %q", token.RunnerIsolationTier, isolationTier)
		}
		return token
	}

	base := time.Now().UTC().Truncate(time.Second)
	setClock := func(at time.Time) { f.Seams.SetNow(func() time.Time { return at }) }
	setClock(base.Add(-40 * time.Second))
	device := start(client, true, "sandbox", oauth.RunnerIsolationNoteAntigravity)
	expectProblem(poll(device, otherClient.ID), "invalid_grant")

	complete := strings.TrimPrefix(device.VerificationURIComplete, harness.PublicURL)
	if target := owner.Login(complete, "user_alice:"); target != complete {
		t.Fatalf("after sign-in got %q, want the prefilled device page", target)
	}
	member.Login("/organizations", "user_bob:")
	memberPrincipal := "hosted_" + apikey.HashToken("user_bob")[:32]
	if _, err := f.DB.ExecContext(t.Context(), `WITH principal AS (
		INSERT INTO public.api_tokens(organization_id,id,name,token_hash,token_fingerprint,scope,native_only,created_at,updated_at)
		SELECT organization_id,$1,$1,$2,'','operator',true,created_at,updated_at
		FROM public.hosted_members WHERE organization_id='org_beta' AND user_id='user_alice'
		RETURNING organization_id,id,created_at,updated_at
	)
	INSERT INTO public.hosted_members(organization_id,user_id,email,membership_id,role,active,principal_id,notify_issues,created_at,updated_at)
	SELECT organization_id,'user_bob','bob@example.test','om_user_bob_porg_beta','member',true,id,true,created_at,updated_at FROM principal`,
		memberPrincipal, apikey.HashToken("example-member-principal")); err != nil {
		t.Fatal(err)
	}
	prefilled := owner.Do(http.MethodGet, complete, nil, nil)
	if prefilled.StatusCode != http.StatusOK || !strings.Contains(prefilled.Body, `action="/oauth/device"`) ||
		!strings.Contains(prefilled.Body, `name="user_code" type="text" value="`+device.UserCode+`"`) ||
		strings.Contains(prefilled.Body, "Confirm this computer") || strings.Contains(prefilled.Body, client.Name) || strings.Contains(prefilled.Body, device.DeviceCode) {
		t.Fatalf("prefilling the code must only show the entry form, status=%d", prefilled.StatusCode)
	}
	csrf := harness.CSRF(t, prefilled.Body)
	if got := owner.Do(http.MethodPost, "/oauth/device", url.Values{"user_code": {device.UserCode}}, nil); got.StatusCode != http.StatusForbidden {
		t.Fatalf("code entry without CSRF: %d", got.StatusCode)
	}

	setClock(base.Add(-35 * time.Second))
	expectProblem(poll(device, client.ID), "authorization_pending")
	expectProblem(poll(device, client.ID), "slow_down")
	setClock(base.Add(-30 * time.Second))
	expectProblem(poll(device, client.ID), "slow_down")
	setClock(base.Add(-15 * time.Second))
	expectProblem(poll(device, client.ID), "authorization_pending")
	setClock(base)

	const invalidCodeMessage = "This code is no longer valid."
	expectInvalid := func(page harness.Page) {
		t.Helper()
		if page.StatusCode != http.StatusBadRequest || !strings.Contains(page.Body, invalidCodeMessage) || !strings.Contains(page.Body, `name="user_code"`) {
			t.Fatalf("invalid code status=%d body=%s", page.StatusCode, page.Body)
		}
	}
	wrongPrefix := "B"
	if strings.HasPrefix(device.UserCode, wrongPrefix) {
		wrongPrefix = "C"
	}
	expectInvalid(owner.Do(http.MethodPost, "/oauth/device", url.Values{"csrf": {csrf}, "user_code": {wrongPrefix + device.UserCode[1:]}}, nil))

	openConsent := func(b *harness.Browser, device oauth.DeviceAuthorization, csrf, name string) string {
		t.Helper()
		typed := strings.ReplaceAll(strings.ToLower(device.UserCode), "-", " ")
		confirm := b.Do(http.MethodPost, "/oauth/device", url.Values{"csrf": {csrf}, "user_code": {typed}}, nil)
		if confirm.StatusCode != http.StatusOK || !strings.Contains(confirm.Body, html.EscapeString(name)) || !strings.Contains(confirm.Body, device.UserCode) ||
			!strings.Contains(confirm.Body, "Confirm that you started this sign-in") || strings.Contains(confirm.Body, `name="runner_scope"`) {
			t.Fatalf("confirmation status=%d body=%s", confirm.StatusCode, confirm.Body)
		}
		_, rest, _ := strings.Cut(confirm.Body, `action="/oauth/device/confirm/`)
		id, _, _ := strings.Cut(rest, `"`)
		if id == "" {
			t.Fatal("confirmation has no request path")
		}
		path := "/oauth/device/confirm/" + id
		expectInvalid(b.Do(http.MethodGet, "/oauth/device/consent/"+id, nil, nil))
		if got := b.Do(http.MethodPost, path, url.Values{"decision": {"confirm"}}, nil); got.StatusCode != http.StatusForbidden {
			t.Fatalf("confirmation without CSRF: %d", got.StatusCode)
		}
		confirmed := b.Do(http.MethodPost, path, url.Values{"csrf": {csrf}, "decision": {"confirm"}}, nil)
		if confirmed.StatusCode != http.StatusSeeOther || confirmed.Header.Get("Location") != "/oauth/device/consent/"+id {
			t.Fatalf("confirm status=%d location=%q", confirmed.StatusCode, confirmed.Header.Get("Location"))
		}
		return confirmed.Header.Get("Location")
	}
	consent := openConsent(owner, device, csrf, client.Name)

	memberPage := member.Do(http.MethodGet, "/oauth/device", nil, nil)
	memberCSRF := harness.CSRF(t, memberPage.Body)
	originURL, err := url.Parse(harness.PublicURL)
	if err != nil {
		t.Fatal(err)
	}
	var copied []*http.Cookie
	for _, cookie := range owner.Jar.Cookies(originURL) {
		if strings.HasSuffix(cookie.Name, "device") {
			copied = append(copied, cookie)
		}
	}
	if len(copied) != 1 {
		t.Fatal("missing device browser cookie")
	}
	member.Jar.SetCookies(originURL, copied)
	expectInvalid(member.Do(http.MethodPost, consent, url.Values{"csrf": {memberCSRF}, "decision": {"allow"}, "organization": {"org_beta"}}, nil))

	choices := owner.Do(http.MethodGet, consent, nil, nil)
	if choices.StatusCode != http.StatusOK || !strings.Contains(choices.Body, "?organization=org_alpha") || !strings.Contains(choices.Body, "?organization=org_beta") {
		t.Fatalf("workspace choices status=%d body=%s", choices.StatusCode, choices.Body)
	}
	project := func(org string) string {
		t.Helper()
		page := owner.Do(http.MethodGet, consent+"?organization="+org, nil, nil)
		_, rest, _ := strings.Cut(page.Body, `name="project" value="`)
		id, _, _ := strings.Cut(rest, `"`)
		if page.StatusCode != http.StatusOK || id == "" {
			t.Fatalf("project choices status=%d body=%s", page.StatusCode, page.Body)
		}
		return id
	}
	alphaProject, betaProject := project("org_alpha"), project("org_beta")
	approval := url.Values{"csrf": {csrf}, "organization": {"org_alpha"}, "decision": {"allow"}, "runner_scope": {"projects"}, "project": {betaProject}, "runner_isolation_tier": {"native-trusted"}}
	rechoice := owner.Do(http.MethodPost, consent, approval, nil)
	assertRunnerScopeRechoice(t, rechoice)
	if !strings.Contains(rechoice.Body, `name="runner_isolation_tier" value="native-trusted" checked`) {
		t.Fatalf("rechoice lost selected runner_isolation_tier")
	}
	approval.Set("project", alphaProject)
	if got := owner.Do(http.MethodPost, consent, url.Values{"decision": {"allow"}, "organization": {"org_alpha"}}, nil); got.StatusCode != http.StatusForbidden {
		t.Fatalf("approval without CSRF: %d", got.StatusCode)
	}
	for name, badTier := range map[string][]string{
		"missing":   nil,
		"invalid":   {"root"},
		"duplicate": {"sandbox", "native-trusted"},
	} {
		badForm := url.Values{"csrf": {csrf}, "organization": {"org_alpha"}, "decision": {"allow"}, "runner_scope": {"projects"}, "project": {alphaProject}}
		if badTier != nil {
			badForm["runner_isolation_tier"] = badTier
		}
		if got := owner.Do(http.MethodPost, consent, badForm, nil); got.StatusCode != http.StatusBadRequest {
			t.Fatalf("%s runner_isolation_tier returned %d, want 400", name, got.StatusCode)
		}
	}
	consentForm := owner.Do(http.MethodGet, consent+"?organization=org_alpha", nil, nil)
	assertRunnerNameConsent(t, consentForm, prefill, true)
	if !strings.Contains(consentForm.Body, "Antigravity (agy) was detected on this computer and requires Full access (native-trusted).") ||
		!strings.Contains(consentForm.Body, `name="runner_isolation_tier" value="sandbox" checked`) {
		t.Fatalf("device consent missing isolation note or default sandbox selection: %s", consentForm.Body)
	}
	assertRunnerConsentRetries(t, f, owner, consent, consentForm, alphaProject)
	approval.Set("runner_name", " Build host ")
	approved := owner.Do(http.MethodPost, consent, approval, nil)
	if approved.StatusCode != http.StatusOK || !strings.Contains(approved.Body, "This computer is approved. Return to your terminal.") {
		t.Fatalf("approve status=%d body=%s", approved.StatusCode, approved.Body)
	}
	expectInvalid(owner.Do(http.MethodPost, "/oauth/device", url.Values{"csrf": {csrf}, "user_code": {device.UserCode}}, nil))
	expectProblem(poll(device, otherClient.ID), "invalid_grant")
	f.Seams.SetNow(time.Now)
	token := expectToken(poll(device, client.ID), "org_alpha", "projects", "Build host", "native-trusted", []string{alphaProject})
	expectProblem(poll(device, client.ID), "invalid_grant")

	var ownerSubject, org, scope, name, isolationTier string
	var projectsMatch bool
	if err := f.DB.QueryRowContext(t.Context(), `SELECT g.owner_subject,g.organization_id,g.runner_scope,g.runner_project_ids=ARRAY[$3]::text[],g.runner_name,g.runner_isolation_tier
		FROM platform.oauth_device_requests d JOIN platform.oauth_grants g ON g.organization_id=d.organization_id AND g.id=d.grant_id
		WHERE d.device_hash=$1 AND d.client_id=$2 AND d.consumed_at IS NOT NULL`, apikey.HashToken(device.DeviceCode), client.ID, alphaProject).Scan(&ownerSubject, &org, &scope, &projectsMatch, &name, &isolationTier); err != nil ||
		ownerSubject != "user_alice" || org != "org_alpha" || scope != "projects" || !projectsMatch || name != "Build host" || isolationTier != "native-trusted" {
		t.Fatalf("stored grant owner=%q organization=%q scope=%q selected project matches=%t name=%q isolation_tier=%q err=%v", ownerSubject, org, scope, projectsMatch, name, isolationTier, err)
	}
	for _, test := range []struct {
		org, scope string
		projects   []string
		want       int
	}{
		{"org_alpha", "projects", []string{alphaProject}, http.StatusCreated},
		{"org_alpha", "organization", []string{}, http.StatusForbidden},
		{"org_alpha", "projects", []string{betaProject}, http.StatusForbidden},
		{"org_beta", "projects", []string{betaProject}, http.StatusForbidden},
	} {
		body, err := json.Marshal(map[string]any{"scope": test.scope, "project_ids": test.projects, "operations": []string{"read", "claim", "heartbeat"}, "ttl_seconds": 900})
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequest(http.MethodPost, harness.PublicURL+fmt.Sprintf("/organizations/%s/api/v2/organizations/%s/runner-enrollments", test.org, test.org), bytes.NewReader(body))
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("Authorization", "Bearer "+token.AccessToken)
		recorder := httptest.NewRecorder()
		handler.ServeHTTP(recorder, request)
		if recorder.Code != test.want {
			t.Errorf("enroll %s %s: status=%d body=%s, want %d", test.org, test.scope, recorder.Code, recorder.Body.String(), test.want)
		}
	}

	setClock(base.Add(-5 * time.Second))
	memberDevice := start(otherClient, false, "", "")
	memberConsent := openConsent(member, memberDevice, memberCSRF, otherClient.Name)
	assertRunnerNameConsent(t, member.Do(http.MethodGet, memberConsent+"?organization=org_beta", nil, nil), otherClient.Name, false)
	memberApproval := url.Values{"csrf": {memberCSRF}, "decision": {"allow"}, "organization": {"org_alpha"}, "runner_scope": {"organization"}}
	if refused := member.Do(http.MethodPost, memberConsent, memberApproval, nil); refused.StatusCode != http.StatusForbidden {
		t.Fatalf("approval in another account's workspace returned %d", refused.StatusCode)
	}
	memberApproval.Set("organization", "org_beta")
	if accepted := member.Do(http.MethodPost, memberConsent, memberApproval, nil); accepted.StatusCode != http.StatusOK {
		t.Fatalf("member approval status=%d body=%s", accepted.StatusCode, accepted.Body)
	}
	setClock(base)
	expectToken(poll(memberDevice, otherClient.ID), "org_beta", "organization", "", "", nil)

	setClock(base.Add(-oauth.DevicePollInterval))
	another := start(client, true, "sandbox", "")
	setClock(base)
	path := openConsent(owner, another, csrf, client.Name)
	form := url.Values{"csrf": {csrf}, "decision": {"allow"}, "organization": {"org_alpha"}, "runner_scope": {"organization"}, "runner_name": {"Test host"}, "runner_isolation_tier": {"sandbox"}}
	if page := owner.Do(http.MethodPost, path, form, nil); page.StatusCode != http.StatusOK {
		t.Fatalf("second device approval returned %d", page.StatusCode)
	}
	expectToken(poll(another, client.ID), "org_alpha", "organization", "Test host", "sandbox", nil)

	refused := start(client, true, "sandbox", "")
	refusedConsent := openConsent(owner, refused, csrf, client.Name)
	if denied := owner.Do(http.MethodPost, refusedConsent, url.Values{"csrf": {csrf}, "decision": {"deny"}}, nil); denied.StatusCode != http.StatusOK {
		t.Fatalf("deny status=%d body=%s", denied.StatusCode, denied.Body)
	}
	expectProblem(poll(refused, client.ID), "access_denied")
	expired := start(client, true, "sandbox", "")
	setClock(base.Add(oauth.DeviceLifetime))
	expectProblem(poll(expired, client.ID), "expired_token")
	expectInvalid(owner.Do(http.MethodPost, "/oauth/device", url.Values{"csrf": {csrf}, "user_code": {expired.UserCode}}, nil))
	for range 4 {
		expectInvalid(owner.Do(http.MethodPost, "/oauth/device", url.Values{"csrf": {csrf}, "user_code": {"INVALID"}}, nil))
	}
	if limited := owner.Do(http.MethodPost, "/oauth/device", url.Values{"csrf": {csrf}, "user_code": {"INVALID"}}, nil); limited.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("repeated wrong codes returned %d, want a rate limit", limited.StatusCode)
	}
	expectInvalid(member.Do(http.MethodPost, "/oauth/device", url.Values{"csrf": {memberCSRF}, "user_code": {"INVALID"}}, nil))
}
