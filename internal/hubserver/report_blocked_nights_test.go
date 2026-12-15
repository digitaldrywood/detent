package hubserver

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/analytics"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestHubReportsBlockedNightsMCPAndAPI(t *testing.T) {
	t.Parallel()
	from := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	to := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	now := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

	var logs hostedLogBuffer
	f := newHostedSecurityFixture(t, func(cfg *Config) {
		cfg.Clock = func() time.Time { return now }
		cfg.RunDetails = &memoryRunDetails{}
		cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	})
	org := tracker.OrganizationID("org_security")
	states := []tracker.NativeState{
		{Name: "Todo", Dispatchable: true},
		{Name: "In Progress", Dispatchable: true},
		{Name: "Blocked"},
		{Name: "Done", Terminal: true},
	}
	privateProject := tracker.ProjectID("prj_private_blocked")

	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), f.project)
		if err != nil {
			return err
		}
		project.States = states
		if _, err := w.UpdateProjectRecord(t.Context(), project); err != nil {
			return err
		}
		_, err = w.CreateProjectRecord(t.Context(), projectstore.Record{
			Core:   corestore.Project{OrganizationID: org, ID: privateProject, Name: "private-project", Profile: "native"},
			States: states,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	content := eventstore.NewContent(f.service.RunDetailStore())
	actor := tracker.Actor{Kind: "user", PrincipalID: "usr_filer", DisplayName: "Example Filer"}
	seedItem := func(project tracker.ProjectID, id string, number int64, title, finalState string, created time.Time, steps []productivityTransition) {
		t.Helper()
		productivitySeedItem(t.Context(), t, f.service.config.TenantRepository, content, org, project, tracker.NativeWorkItemID(id), number, title, finalState, "bug", new(1), actor, created, steps)
	}

	// Visible project:
	// 1. Blocked across midnight (12-01 22:00 -> 12-02 02:00): counted on 12-01, 12-02.
	seedItem(f.project, "blocked-midnight", 1, "midnight", "In Progress", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), []productivityTransition{
		{at: time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked", actor: actor},
		{at: time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC), from: "Blocked", to: "In Progress", actor: actor},
	})

	// 2. Blocked before window and still blocked inside window: counted on 12-01, 12-02, 12-03.
	seedItem(f.project, "blocked-pre-window", 2, "pre-window", "Blocked", time.Date(2026, 11, 29, 8, 0, 0, 0, time.UTC), []productivityTransition{
		{at: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked", actor: actor},
	})

	// 3. Blocked and unblocked within a day (12-02): counted once on 12-02.
	seedItem(f.project, "blocked-same-day", 3, "same-day", "In Progress", time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), []productivityTransition{
		{at: time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked", actor: actor},
		{at: time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC), from: "Blocked", to: "In Progress", actor: actor},
	})

	// 4. Blocked twice on the same UTC date (12-03): counted once on 12-03.
	seedItem(f.project, "blocked-twice", 4, "twice", "Todo", time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC), []productivityTransition{
		{at: time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked", actor: actor},
		{at: time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC), from: "Blocked", to: "In Progress", actor: actor},
		{at: time.Date(2026, 12, 3, 14, 0, 0, 0, time.UTC), from: "In Progress", to: "Blocked", actor: actor},
		{at: time.Date(2026, 12, 3, 15, 0, 0, 0, time.UTC), from: "Blocked", to: "Todo", actor: actor},
	})

	// Private project: 1 issue blocked on 12-01..12-03.
	seedItem(privateProject, "blocked-private", 1, "private", "Blocked", time.Date(2026, 11, 30, 8, 0, 0, 0, time.UTC), []productivityTransition{
		{at: time.Date(2026, 12, 1, 1, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked", actor: actor},
	})

	wantVisible := []operatortool.AnalyticsBlockedNight{
		{Date: "2026-12-01", Issues: 2},
		{Date: "2026-12-02", Issues: 3},
		{Date: "2026-12-03", Issues: 2},
	}
	wantPrivate := []operatortool.AnalyticsBlockedNight{
		{Date: "2026-12-01", Issues: 1},
		{Date: "2026-12-02", Issues: 1},
		{Date: "2026-12-03", Issues: 1},
	}

	owner := f.user(t, "owner-blocked", "owner", "owner-blocked@example.test", "", "")
	member := f.user(t, "member-blocked", "member", "member-blocked@example.test", "", "")
	f.grant(t, member, false, false)

	callMCP := func(user hostedSecurityUser, args map[string]any) (*httptest.ResponseRecorder, json.RawMessage) {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      operatortool.Reports,
				"arguments": args,
				"_meta":     json.RawMessage(fleetProtocolMeta),
			},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", operatortool.Reports)
		req.AddCookie(&http.Cookie{Name: hostedCookie, Value: user.token})
		req.Header.Set("X-CSRF-Token", hostedCSRF(user.token))
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		var env struct {
			Result struct {
				Data json.RawMessage `json:"structuredContent"`
			} `json:"result"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
			t.Fatalf("decode MCP response: %v body=%s", err, rec.Body.String())
		}
		return rec, env.Result.Data
	}

	callAPI := func(user hostedSecurityUser, query url.Values) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v2/organizations/"+string(org)+"/reports?"+query.Encode(), nil)
		req.AddCookie(&http.Cookie{Name: hostedCookie, Value: user.token})
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	assertNights := func(t *testing.T, label string, got, want []operatortool.AnalyticsBlockedNight) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: got %d days %+v, want %d days %+v", label, len(got), got, len(want), want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("%s day %d: got %+v, want %+v", label, i, got[i], want[i])
			}
		}
	}

	t.Run("mcp_default_scope_and_grants", func(t *testing.T) {
		rec, raw := callMCP(owner, map[string]any{
			"from": from.Format(time.RFC3339),
			"to":   to.Format(time.RFC3339),
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("owner MCP reports status=%d body=%s", rec.Code, rec.Body.String())
		}
		var ownerReport analytics.NativeAnalyticsReport
		if err := json.Unmarshal(raw, &ownerReport); err != nil {
			t.Fatalf("unmarshal owner report: %v", err)
		}
		byProject := map[string][]operatortool.AnalyticsBlockedNight{}
		for _, p := range ownerReport.Projects {
			byProject[p.ProjectID] = p.BlockedNights
		}
		assertNights(t, "owner visible project", byProject[string(f.project)], wantVisible)
		assertNights(t, "owner private project", byProject[string(privateProject)], wantPrivate)

		rec, raw = callMCP(member, map[string]any{
			"from": from.Format(time.RFC3339),
			"to":   to.Format(time.RFC3339),
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("member MCP reports status=%d body=%s", rec.Code, rec.Body.String())
		}
		if strings.Contains(string(raw), string(privateProject)) {
			t.Fatalf("member MCP report leaked ungranted project: %s", raw)
		}
		var memberReport analytics.NativeAnalyticsReport
		if err := json.Unmarshal(raw, &memberReport); err != nil {
			t.Fatalf("unmarshal member report: %v", err)
		}
		if len(memberReport.Projects) != 1 || memberReport.Projects[0].ProjectID != string(f.project) {
			t.Fatalf("member projects = %+v, want only %s", memberReport.Projects, f.project)
		}
		assertNights(t, "member visible project", memberReport.Projects[0].BlockedNights, wantVisible)
	})

	t.Run("mcp_organization_scope", func(t *testing.T) {
		rec, raw := callMCP(owner, map[string]any{
			"scope": "organization",
			"from":  from.Format(time.RFC3339),
			"to":    to.Format(time.RFC3339),
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("owner MCP org reports status=%d body=%s", rec.Code, rec.Body.String())
		}
		var report postgresOrganizationProductivity
		if err := json.Unmarshal(raw, &report); err != nil {
			t.Fatalf("unmarshal org report: %v body=%s logs=%s", err, rec.Body.String(), logs.String())
		}
		byProject := map[string][]operatortool.AnalyticsBlockedNight{}
		for _, p := range report.Projects {
			byProject[p.ProjectID] = p.BlockedNights
		}
		assertNights(t, "org MCP visible project", byProject[string(f.project)], wantVisible)
		assertNights(t, "org MCP private project", byProject[string(privateProject)], wantPrivate)
	})

	t.Run("http_api_detail_and_organization_scopes", func(t *testing.T) {
		// Detail API for visible project (HTTP reports uses inclusive YYYY-MM-DD UTC dates).
		q := url.Values{
			"project": {string(f.project)},
			"from":    {"2026-12-01"},
			"to":      {"2026-12-03"},
			"compare": {"off"},
		}
		rec := callAPI(member, q)
		if rec.Code != http.StatusOK {
			t.Fatalf("member API detail status=%d body=%s", rec.Code, rec.Body.String())
		}
		var detail hostedReportsReport
		if err := json.Unmarshal(rec.Body.Bytes(), &detail); err != nil {
			t.Fatalf("unmarshal detail: %v", err)
		}
		assertNights(t, "API detail blocked_nights", detail.BlockedNights, wantVisible)
		assertNights(t, "API detail analytics.blocked_nights", detail.Analytics.BlockedNights, wantVisible)

		// Detail API for ungranted private project must be rejected.
		qDenied := url.Values{
			"project": {string(privateProject)},
			"from":    {"2026-12-01"},
			"to":      {"2026-12-03"},
			"compare": {"off"},
		}
		recDenied := callAPI(member, qDenied)
		if recDenied.Code != http.StatusNotFound {
			t.Fatalf("member API private project status=%d, want 404 body=%s", recDenied.Code, recDenied.Body.String())
		}

		// Organization API for owner returns both projects' blocked_nights.
		qOrg := url.Values{
			"scope":   {"organization"},
			"project": {"all"},
			"from":    {"2026-12-01"},
			"to":      {"2026-12-03"},
			"compare": {"off"},
		}
		recOrg := callAPI(owner, qOrg)
		if recOrg.Code != http.StatusOK {
			t.Fatalf("owner API org reports status=%d body=%s logs=%s", recOrg.Code, recOrg.Body.String(), logs.String())
		}
		var orgReport postgresOrganizationProductivity
		if err := json.Unmarshal(recOrg.Body.Bytes(), &orgReport); err != nil {
			t.Fatalf("unmarshal org API report: %v", err)
		}
		byProject := map[string][]operatortool.AnalyticsBlockedNight{}
		for _, p := range orgReport.Projects {
			byProject[p.ProjectID] = p.BlockedNights
		}
		assertNights(t, "org API visible project", byProject[string(f.project)], wantVisible)
		assertNights(t, "org API private project", byProject[string(privateProject)], wantPrivate)
	})
}
