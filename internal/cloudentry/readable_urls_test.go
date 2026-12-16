package cloudentry

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/fstest"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestSharedEntryReadableIssueURLs(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	alice := newBrowser(t, f.service.Handler())
	alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha")
	_, raw := alice.Get("/organizations/org_alpha/app/bootstrap")
	var bootstrap struct {
		CSRF     string `json:"csrf_token"`
		API      string `json:"api_base"`
		Projects []struct {
			ID string `json:"id"`
		} `json:"projects"`
	}
	if err := json.Unmarshal([]byte(raw), &bootstrap); err != nil || len(bootstrap.Projects) != 1 {
		t.Fatalf("bootstrap=%s err=%v", raw, err)
	}
	send := func(method, path string, input any, csrf string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, testPublicURL+path, jsonBody(t, input))
		origin, err := url.Parse(testPublicURL)
		if err != nil {
			t.Fatal(err)
		}
		for _, cookie := range alice.Jar.Cookies(origin) {
			request.AddCookie(cookie)
		}
		request.Header.Set("Origin", testPublicURL)
		request.Header.Set("Content-Type", "application/json")
		request.Header.Set("X-CSRF-Token", csrf)
		response := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(response, request)
		return response
	}
	approveEntryFixturePolicy(t, alice, "org_alpha", bootstrap.Projects[0].ID)
	response := send(http.MethodPost, bootstrap.API+"/projects/"+bootstrap.Projects[0].ID+"/work-items", tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "readable"}, Title: "Readable issue", Body: issueContractTestSections, State: "Todo"}, bootstrap.CSRF)
	if response.Code != http.StatusOK {
		t.Fatalf("create=%d %s", response.Code, response.Body.String())
	}
	var issue tracker.NativeIssue
	if err := json.Unmarshal(response.Body.Bytes(), &issue); err != nil {
		t.Fatal(err)
	}
	if issue.WebURL != testPublicURL+"/alpha/alpha-secret-project/issues/1" {
		t.Fatalf("URL=%q", issue.WebURL)
	}
	legacy, _ := alice.Get("/organizations/org_alpha/work/i/" + string(issue.WorkItemID))
	if legacy.StatusCode != http.StatusPermanentRedirect || legacy.Header.Get("Location") != issue.WebURL {
		t.Fatalf("legacy=%+v", legacy)
	}
	anonymous := newBrowser(t, f.service.Handler())
	denied, _ := anonymous.Get("/alpha/alpha-secret-project/issues/1")
	absent, _ := anonymous.Get("/missing/secret-project/issues/1")
	if denied.StatusCode != http.StatusNotFound || absent.StatusCode != http.StatusNotFound || denied.Body != absent.Body {
		t.Fatalf("denied=%+v missing=%+v", denied, absent)
	}
	f.service.config.ClientFS = fstest.MapFS{entryClientShell: {Data: []byte(`<html><head></head><body></body></html>`)}}
	for _, test := range []struct{ path, location string }{
		{"/alpha", "/alpha/work"},
		{"/alpha/", "/alpha/work"},
		{"/alpha/?collapsed=Triage", "/alpha/work?collapsed=Triage"},
		{"/organizations/org_alpha/work?collapsed=Triage", "/alpha/work?collapsed=Triage"},
		{"/organizations/org_alpha/settings", "/alpha/settings"},
	} {
		response, _ := alice.Get(test.path)
		if response.StatusCode/100 != 3 || response.Header.Get("Location") != test.location {
			t.Fatalf("%s=%+v want %s", test.path, response, test.location)
		}
	}
	html := map[string]string{"Accept": "text/html"}
	for _, test := range []struct{ path, returnPath string }{
		{"/alpha/work", "/alpha/work"},
		{"/alpha", "/alpha"},
		{"/missing/work", "/missing/work"},
		{"/missing", "/missing"},
		{"/alpha/alpha-secret-project/issues/1", "/alpha/alpha-secret-project/issues/1"},
		{"/alpha/logout", "/organizations"},
	} {
		response := anonymous.Do(http.MethodGet, test.path, nil, html)
		want := "/auth/oidc/start?" + url.Values{"return": {test.returnPath}}.Encode()
		if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != want {
			t.Fatalf("signed-out navigation %s=%+v want %s", test.path, response, want)
		}
	}
	signedOut := newBrowser(t, f.service.Handler())
	start := signedOut.Do(http.MethodGet, "/alpha/alpha-secret-project/issues/1", nil, html).Header.Get("Location")
	if landed := signedOut.Login(start, "user_alice:porg_alpha"); landed != "/alpha/alpha-secret-project/issues/1" {
		t.Fatalf("signed-out issue link landed on %q", landed)
	}
	otherOrganization := newBrowser(t, f.service.Handler())
	otherOrganization.Login("/organizations/org_beta/organization", "user_alice:porg_beta")
	start = otherOrganization.Do(http.MethodGet, "/alpha/alpha-secret-project/issues/1", nil, html).Header.Get("Location")
	if landed := otherOrganization.Login(start, "user_alice:porg_alpha"); landed != "/organizations/org_alpha/alpha-secret-project/issues/1" {
		t.Fatalf("issue link from another organization landed on %q", landed)
	}
	if issuePage := otherOrganization.Do(http.MethodGet, "/organizations/org_alpha/alpha-secret-project/issues/1", nil, html); issuePage.StatusCode != http.StatusPermanentRedirect || issuePage.Header.Get("Location") != "/alpha/alpha-secret-project/issues/1" {
		t.Fatalf("issue link from another organization=%+v", issuePage)
	}
	if member := alice.Do(http.MethodGet, "/alpha/work", nil, html); member.StatusCode == http.StatusSeeOther {
		t.Fatalf("member navigation=%+v", member)
	}
	accountOnly := newBrowser(t, f.service.Handler())
	accountOnly.Login("/organizations", "user_alice:")
	nonMember := newBrowser(t, f.service.Handler())
	nonMember.Login("/organizations", "user_bob:")
	for _, test := range []struct{ path, returnPath string }{
		{"/alpha", "/organizations/org_alpha/work"},
		{"/alpha/", "/organizations/org_alpha/work"},
		{"/alpha/settings", "/organizations/org_alpha/settings"},
	} {
		response := accountOnly.Do(http.MethodGet, test.path, nil, html)
		want := "/auth/oidc/start?" + url.Values{"organization": {"org_alpha"}, "return": {test.returnPath}}.Encode()
		if response.StatusCode != http.StatusSeeOther || response.Header.Get("Location") != want {
			t.Fatalf("account-only member %s=%+v want %s", test.path, response, want)
		}
		denied := nonMember.Do(http.MethodGet, test.path, nil, html)
		absent := nonMember.Do(http.MethodGet, "/missing"+strings.TrimPrefix(test.path, "/alpha"), nil, html)
		if denied.StatusCode != http.StatusNotFound || denied.Body != absent.Body || denied.Header.Get("Location") != "" {
			t.Fatalf("non-member %s=%+v missing=%+v", test.path, denied, absent)
		}
	}
	for _, path := range []string{"/alpha", "/alpha/"} {
		denied, _ := anonymous.Get(path)
		absent, _ := anonymous.Get("/missing" + strings.TrimPrefix(path, "/alpha"))
		if denied.StatusCode != http.StatusNotFound || denied.Body != absent.Body || denied.Header.Get("Location") != "" {
			t.Fatalf("anonymous %s=%+v missing=%+v", path, denied, absent)
		}
	}
	slugPath := "/api/cloud/organizations/org_alpha/slug"
	for _, test := range []struct {
		slug, expected, csrf string
		status               int
	}{
		{"work", "alpha", bootstrap.CSRF, http.StatusBadRequest},
		{"activity", "alpha", bootstrap.CSRF, http.StatusBadRequest},
		{"beta", "alpha", bootstrap.CSRF, http.StatusConflict},
		{"example-organization", "alpha", "bad-csrf", http.StatusForbidden},
		{"example-organization", "alpha", bootstrap.CSRF, http.StatusOK},
		{"device", "alpha", bootstrap.CSRF, http.StatusConflict},
		{"device", "example-organization", bootstrap.CSRF, http.StatusOK},
	} {
		response := send(http.MethodPut, slugPath, map[string]string{"slug": test.slug, "expected_slug": test.expected}, test.csrf)
		if response.Code != test.status {
			t.Fatalf("slug %s status=%d want=%d body=%s", test.slug, response.Code, test.status, response.Body.String())
		}
	}
	root, _ := alice.Get("/device")
	if root.StatusCode != http.StatusSeeOther || root.Header.Get("Location") != "/device/work" {
		t.Fatalf("device organization root status=%d location=%q", root.StatusCode, root.Header.Get("Location"))
	}
	for _, old := range []string{"alpha", "example-organization"} {
		response, _ := alice.Get("/" + old + "/alpha-secret-project/issues/1")
		if response.StatusCode != http.StatusPermanentRedirect || response.Header.Get("Location") != "/device/alpha-secret-project/issues/1" {
			t.Fatalf("old %s=%+v", old, response)
		}
	}
	response = send(http.MethodGet, bootstrap.API+"/work-items/"+string(issue.WorkItemID), nil, "")
	if err := json.Unmarshal(response.Body.Bytes(), &issue); err != nil {
		t.Fatal(err)
	}
	if issue.WebURL != testPublicURL+"/device/alpha-secret-project/issues/1" {
		t.Fatalf("edited URL=%q", issue.WebURL)
	}
	for _, state := range []string{"requested", "allocating", "failed", "disabled", "deleting", "deleted"} {
		t.Run(state, func(t *testing.T) {
			if _, err := f.service.registry.store.db.ExecContext(t.Context(), "UPDATE platform.organizations SET state=$1,managed=true WHERE id=$2", state, "org_alpha"); err != nil {
				t.Fatal(err)
			}
			for _, method := range []string{http.MethodGet, http.MethodHead} {
				missing := anonymous.Do(method, "/missing/secret-project/issues/1", nil, nil)
				for _, visitor := range []struct {
					name    string
					browser *browser
				}{{"anonymous", anonymous}, {"member", alice}} {
					response := visitor.browser.Do(method, "/device/alpha-secret-project/issues/1", nil, nil)
					if response.StatusCode != http.StatusNotFound || response.Body != missing.Body || response.Header.Get("Location") != "" || response.Header.Get("Content-Type") != missing.Header.Get("Content-Type") {
						t.Errorf("%s %s response=%+v missing=%+v", visitor.name, method, response, missing)
					}
				}
			}
		})
	}
}

type countingReader struct {
	reader    io.Reader
	bytesRead int64
}

func (r *countingReader) Read(p []byte) (int, error) {
	n, err := r.reader.Read(p)
	r.bytesRead += int64(n)
	return n, err
}

func TestOrganizationSlugUpdateBodyLimit(t *testing.T) {
	t.Parallel()
	f := newEntryFixture(t)
	alice := newBrowser(t, f.service.Handler())
	alice.Login("/organizations/org_alpha/organization", "user_alice:porg_alpha")
	_, raw := alice.Get("/organizations/org_alpha/app/bootstrap")
	var bootstrap struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal([]byte(raw), &bootstrap); err != nil || bootstrap.CSRF == "" {
		t.Fatalf("bootstrap=%s err=%v", raw, err)
	}
	origin, err := url.Parse(testPublicURL)
	if err != nil {
		t.Fatal(err)
	}
	const slugPath = "/api/cloud/organizations/org_alpha/slug"
	sendRaw := func(method string, body io.Reader, csrf string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, testPublicURL+slugPath, body)
		for _, cookie := range alice.Jar.Cookies(origin) {
			request.AddCookie(cookie)
		}
		request.Header.Set("Origin", testPublicURL)
		request.Header.Set("Content-Type", "application/json")
		if csrf != "" {
			request.Header.Set("X-CSRF-Token", csrf)
		}
		response := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(response, request)
		return response
	}

	oversizedPayload := `{"slug":"` + strings.Repeat("a", maxOrganizationSlugBodyBytes*16) + `","expected_slug":"alpha"}`
	reader := &countingReader{reader: strings.NewReader(oversizedPayload)}
	response := sendRaw(http.MethodPut, reader, bootstrap.CSRF)
	if response.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized status=%d want=%d body=%s", response.Code, http.StatusRequestEntityTooLarge, response.Body.String())
	}
	var errResp struct {
		Code string `json:"code"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &errResp); err != nil {
		t.Fatalf("unmarshal error response: %v body=%s", err, response.Body.String())
	}
	if errResp.Code != "payload_too_large" {
		t.Fatalf("error code=%q want=%q", errResp.Code, "payload_too_large")
	}
	if reader.bytesRead > maxOrganizationSlugBodyBytes+1 {
		t.Fatalf("bytesRead=%d exceeded limit+1=%d (total payload=%d)", reader.bytesRead, maxOrganizationSlugBodyBytes+1, len(oversizedPayload))
	}

	getResp := sendRaw(http.MethodGet, nil, "")
	if getResp.Code != http.StatusOK {
		t.Fatalf("get slug status=%d body=%s", getResp.Code, getResp.Body.String())
	}
	var slugResp struct {
		Slug string `json:"slug"`
	}
	if err := json.Unmarshal(getResp.Body.Bytes(), &slugResp); err != nil || slugResp.Slug != "alpha" {
		t.Fatalf("get slug=%q err=%v body=%s", slugResp.Slug, err, getResp.Body.String())
	}

	updateResp := sendRaw(http.MethodPut, strings.NewReader(`{"slug":"renamed-alpha","expected_slug":"alpha"}`), bootstrap.CSRF)
	if updateResp.Code != http.StatusOK {
		t.Fatalf("valid update status=%d body=%s", updateResp.Code, updateResp.Body.String())
	}
	if err := json.Unmarshal(updateResp.Body.Bytes(), &slugResp); err != nil || slugResp.Slug != "renamed-alpha" {
		t.Fatalf("updated slug=%q err=%v body=%s", slugResp.Slug, err, updateResp.Body.String())
	}
}
