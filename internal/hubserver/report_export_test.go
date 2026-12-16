package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/net/html"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/reports"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestHubOperationsReportExportMCPAndAPI(t *testing.T) {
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
	orgA := tracker.OrganizationID("org_security")
	orgB := tracker.OrganizationID("org_other_export")
	states := []tracker.NativeState{
		{Name: "Todo", Dispatchable: true},
		{Name: "In Progress", Dispatchable: true},
		{Name: "Blocked"},
		{Name: "Done", Terminal: true},
	}
	privateProject := tracker.ProjectID("prj_private_export")
	otherOrgProject := tracker.ProjectID("prj_foreign_export")

	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), orgA, corestore.Serving, func(w tenantstore.Writer) error {
		project, err := w.ProjectRecord(t.Context(), f.project)
		if err != nil {
			return err
		}
		project.States = states
		if _, err := w.UpdateProjectRecord(t.Context(), project); err != nil {
			return err
		}
		_, err = w.CreateProjectRecord(t.Context(), projectstore.Record{
			Core:   corestore.Project{OrganizationID: orgA, ID: privateProject, Name: "private-export", Profile: "native"},
			States: states,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	if err := f.service.accessWrite(t.Context(), orgB, func(w tenantstore.Writer) error {
		return w.CreateAccessOrganization(t.Context(), accessstore.Organization{
			OrganizationID: orgB,
			Name:           "Example second organization",
			Slug:           "example-second-export",
			CreatedAt:      now,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), orgB, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.CreateProjectRecord(t.Context(), projectstore.Record{
			Core:   corestore.Project{OrganizationID: orgB, ID: otherOrgProject, Name: "foreign-export", Profile: "native"},
			States: states,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	content := eventstore.NewContent(f.service.RunDetailStore())
	actor := tracker.Actor{Kind: "user", PrincipalID: "usr_filer", DisplayName: "Example Filer"}
	seedItem := func(org tracker.OrganizationID, project tracker.ProjectID, id string, number int64, title, finalState string, created time.Time, steps []productivityTransition) {
		t.Helper()
		productivitySeedItem(t.Context(), t, f.service.config.TenantRepository, content, org, project, tracker.NativeWorkItemID(id), number, title, finalState, "bug", new(1), actor, created, steps)
	}

	seedItem(orgA, f.project, "visible-blocked-1", 1, "visible item", "Done", time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), []productivityTransition{
		{at: time.Date(2026, 12, 1, 22, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked", actor: actor},
		{at: time.Date(2026, 12, 2, 2, 0, 0, 0, time.UTC), from: "Blocked", to: "Done", actor: actor},
	})
	seedItem(orgA, privateProject, "private-blocked-1", 1, "private item", "Blocked", time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), []productivityTransition{
		{at: time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked", actor: actor},
	})
	seedItem(orgB, otherOrgProject, "foreign-blocked-1", 1, "foreign item", "Blocked", time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC), []productivityTransition{
		{at: time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC), from: "Todo", to: "Blocked", actor: actor},
	})

	owner := f.user(t, "owner-export", "owner", "owner-export@example.test", "", "")
	member := f.user(t, "member-export", "member", "member-export@example.test", "", "")
	f.grant(t, member, false, false)

	callMCPWithContext := func(ctx context.Context, user *hostedSecurityUser, args map[string]any) (*httptest.ResponseRecorder, json.RawMessage) {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      operatortool.ReportsExport,
				"arguments": args,
				"_meta":     json.RawMessage(fleetProtocolMeta),
			},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/mcp", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", operatortool.ReportsExport)
		if user != nil {
			req.AddCookie(&http.Cookie{Name: hostedCookie, Value: user.token})
			req.Header.Set("X-CSRF-Token", hostedCSRF(user.token))
		}
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		var env struct {
			Result struct {
				Data json.RawMessage `json:"structuredContent"`
			} `json:"result"`
		}
		_ = json.Unmarshal(rec.Body.Bytes(), &env)
		return rec, env.Result.Data
	}
	callMCP := func(user *hostedSecurityUser, args map[string]any) (*httptest.ResponseRecorder, json.RawMessage) {
		t.Helper()
		return callMCPWithContext(t.Context(), user, args)
	}

	callAPI := func(user *hostedSecurityUser, targetOrg tracker.OrganizationID, query url.Values) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodGet, "/api/v2/organizations/"+string(targetOrg)+"/reports/export?"+query.Encode(), nil)
		if user != nil {
			req.AddCookie(&http.Cookie{Name: hostedCookie, Value: user.token})
		}
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		return rec
	}

	assertStandaloneHTML := func(t *testing.T, body string) {
		t.Helper()
		root, err := html.Parse(strings.NewReader(body))
		if err != nil {
			t.Fatalf("parse standalone HTML: %v", err)
		}
		var walk func(*html.Node)
		walk = func(n *html.Node) {
			if n.Type == html.ElementNode {
				switch n.Data {
				case "script", "link", "img", "iframe", "object", "embed", "source", "audio", "video":
					t.Fatalf("standalone HTML must not include <%s>", n.Data)
				}
				for _, a := range n.Attr {
					key := strings.ToLower(a.Key)
					if key == "src" || key == "href" || key == "srcset" || strings.HasPrefix(key, "on") {
						t.Fatalf("standalone HTML must not include attribute %s=%q", a.Key, a.Val)
					}
				}
			}
			for c := n.FirstChild; c != nil; c = c.NextSibling {
				walk(c)
			}
		}
		walk(root)
		if !strings.Contains(body, "Generated 2026-12-04T12:00:00Z") {
			t.Fatalf("HTML missing generated timestamp: %s", body)
		}
		if !strings.Contains(body, "Window 2026-12-01T00:00:00Z to 2026-12-04T00:00:00Z") {
			t.Fatalf("HTML missing requested window: %s", body)
		}
	}

	t.Run("http_api_organization_and_project_grants", func(t *testing.T) {
		orgQuery := url.Values{
			"scope":   {"organization"},
			"project": {reportsAllProjects},
			"from":    {"2026-12-01"},
			"to":      {"2026-12-03"},
			"compare": {"off"},
		}

		// Owner sees both orgA projects and never orgB.
		rec := callAPI(&owner, orgA, orgQuery)
		if rec.Code != http.StatusOK {
			t.Fatalf("owner HTTP org export status=%d body=%s", rec.Code, rec.Body.String())
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("Content-Type = %q, want text/html", ct)
		}
		if cd := rec.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, reports.ExportFilename) {
			t.Fatalf("Content-Disposition = %q, want attachment with %s", cd, reports.ExportFilename)
		}
		if csp := rec.Header().Get("Content-Security-Policy"); csp != reports.ExportCSPHeader {
			t.Fatalf("Content-Security-Policy = %q, want %q", csp, reports.ExportCSPHeader)
		}
		if xcto := rec.Header().Get("X-Content-Type-Options"); xcto != "nosniff" {
			t.Fatalf("X-Content-Type-Options = %q, want nosniff", xcto)
		}
		if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
			t.Fatalf("Cache-Control = %q, want no-store", cc)
		}
		body := rec.Body.String()
		assertStandaloneHTML(t, body)
		if !strings.Contains(body, string(f.project)) || !strings.Contains(body, string(privateProject)) {
			t.Fatalf("owner HTTP org export missing orgA projects: %s", body)
		}
		if !strings.Contains(body, "2026-12-01: 1") || !strings.Contains(body, "2026-12-02: 1") {
			t.Fatalf("owner HTTP org export missing blocked_nights: %s", body)
		}
		if strings.Contains(body, string(otherOrgProject)) || strings.Contains(body, string(orgB)) {
			t.Fatalf("owner HTTP org export leaked other organization data: %s", body)
		}

		// Member with grant only to f.project sees f.project and never privateProject or orgB.
		rec = callAPI(&member, orgA, orgQuery)
		if rec.Code != http.StatusOK {
			t.Fatalf("member HTTP org export status=%d body=%s", rec.Code, rec.Body.String())
		}
		memberBody := rec.Body.String()
		assertStandaloneHTML(t, memberBody)
		if !strings.Contains(memberBody, string(f.project)) {
			t.Fatalf("member HTTP org export missing granted project: %s", memberBody)
		}
		if strings.Contains(memberBody, string(privateProject)) || strings.Contains(memberBody, string(otherOrgProject)) {
			t.Fatalf("member HTTP org export leaked ungranted or foreign project: %s", memberBody)
		}

		// Member requesting ungranted project directly is denied.
		privateQuery := url.Values{
			"project": {string(privateProject)},
			"from":    {"2026-12-01"},
			"to":      {"2026-12-03"},
			"compare": {"off"},
		}
		rec = callAPI(&member, orgA, privateQuery)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("member requesting ungranted project status=%d, want 404", rec.Code)
		}

		// Member requesting granted project succeeds.
		visibleQuery := url.Values{
			"project": {string(f.project)},
			"from":    {"2026-12-01"},
			"to":      {"2026-12-03"},
			"compare": {"off"},
		}
		rec = callAPI(&member, orgA, visibleQuery)
		if rec.Code != http.StatusOK {
			t.Fatalf("member requesting granted project status=%d body=%s", rec.Code, rec.Body.String())
		}
		assertStandaloneHTML(t, rec.Body.String())
		if !strings.Contains(rec.Body.String(), "2026-12-01: 1") {
			t.Fatalf("project export missing blocked_nights: %s", rec.Body.String())
		}

		// Unauthenticated caller is rejected.
		rec = callAPI(nil, orgA, orgQuery)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauthenticated HTTP export status=%d, want 401", rec.Code)
		}

		// Cross-organization route is rejected.
		rec = callAPI(&owner, orgB, orgQuery)
		if rec.Code == http.StatusOK {
			t.Fatalf("cross-organization HTTP export unexpectedly succeeded: body=%s", rec.Body.String())
		}

		// Invalid format parameter is rejected.
		badFormat := url.Values{
			"scope":   {"organization"},
			"project": {reportsAllProjects},
			"format":  {"pdf"},
			"from":    {"2026-12-01"},
			"to":      {"2026-12-03"},
			"compare": {"off"},
		}
		rec = callAPI(&owner, orgA, badFormat)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("invalid format status=%d, want 422", rec.Code)
		}
	})

	t.Run("mcp_organization_and_project_grants", func(t *testing.T) {
		// Owner MCP organization export sees both orgA projects, never orgB.
		rec, raw := callMCP(&owner, map[string]any{
			"scope": "organization",
			"from":  from.Format(time.RFC3339),
			"to":    to.Format(time.RFC3339),
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("owner MCP org export status=%d body=%s", rec.Code, rec.Body.String())
		}
		var ownerExport reports.ExportResult
		if err := json.Unmarshal(raw, &ownerExport); err != nil {
			t.Fatalf("unmarshal owner MCP export: %v raw=%s", err, raw)
		}
		if ownerExport.ContentType != reports.ExportContentType || ownerExport.Filename != reports.ExportFilename {
			t.Fatalf("unexpected metadata: %+v", ownerExport)
		}
		assertStandaloneHTML(t, ownerExport.HTML)
		if !strings.Contains(ownerExport.HTML, string(f.project)) || !strings.Contains(ownerExport.HTML, string(privateProject)) {
			t.Fatalf("owner MCP org export missing orgA projects: %s", ownerExport.HTML)
		}
		if strings.Contains(ownerExport.HTML, string(otherOrgProject)) || strings.Contains(ownerExport.HTML, string(orgB)) {
			t.Fatalf("owner MCP org export leaked orgB data: %s", ownerExport.HTML)
		}

		// Member MCP default (project) export sees only granted project, never privateProject or orgB.
		rec, raw = callMCP(&member, map[string]any{
			"from": from.Format(time.RFC3339),
			"to":   to.Format(time.RFC3339),
		})
		if rec.Code != http.StatusOK {
			t.Fatalf("member MCP project export status=%d body=%s", rec.Code, rec.Body.String())
		}
		var memberExport reports.ExportResult
		if err := json.Unmarshal(raw, &memberExport); err != nil {
			t.Fatalf("unmarshal member MCP export: %v raw=%s", err, raw)
		}
		assertStandaloneHTML(t, memberExport.HTML)
		if !strings.Contains(memberExport.HTML, string(f.project)) {
			t.Fatalf("member MCP export missing granted project: %s", memberExport.HTML)
		}
		if !strings.Contains(memberExport.HTML, "2026-12-01: 1") {
			t.Fatalf("member MCP export missing blocked_nights: %s", memberExport.HTML)
		}
		if strings.Contains(memberExport.HTML, string(privateProject)) || strings.Contains(memberExport.HTML, string(otherOrgProject)) {
			t.Fatalf("member MCP export leaked ungranted or foreign project: %s", memberExport.HTML)
		}

		// Unauthenticated MCP call is rejected.
		rec, _ = callMCP(nil, map[string]any{
			"scope": "organization",
			"from":  from.Format(time.RFC3339),
			"to":    to.Format(time.RFC3339),
		})
		if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
			t.Fatalf("unauthenticated MCP export status=%d, want 401 or 403", rec.Code)
		}
	})

	t.Run("fixed_query_budget_independent_of_project_count", func(t *testing.T) {
		if err := f.service.stopGitHubWebhookMaintenance(); err != nil {
			t.Fatal(err)
		}
		counter := &exportBudgetTenantRepository{Repository: f.service.config.TenantRepository}
		f.service.config.TenantRepository = counter
		origAccess := f.service.config.AccessRepository
		accessCounter := &exportBudgetTenantRepository{Repository: origAccess}
		f.service.config.AccessRepository = accessCounter
		t.Cleanup(func() {
			f.service.config.TenantRepository = counter.Repository
			f.service.config.AccessRepository = origAccess
		})

		measureMCP := func() (int64, int64) {
			counter.reads.Store(0)
			accessCounter.reads.Store(0)
			ctx := context.WithValue(t.Context(), exportBudgetContextKey{}, true)
			rec, _ := callMCPWithContext(ctx, &owner, map[string]any{
				"from": from.Format(time.RFC3339),
				"to":   to.Format(time.RFC3339),
			})
			if rec.Code != http.StatusOK {
				t.Fatalf("MCP export status=%d body=%s", rec.Code, rec.Body.String())
			}
			return counter.reads.Load(), accessCounter.reads.Load()
		}

		baseTenant, baseAccess := measureMCP()
		if baseTenant == 0 {
			t.Fatal("expected at least one TenantRepository ReadTenant call")
		}
		if baseAccess == 0 {
			t.Fatal("expected at least one AccessRepository ReadTenant call")
		}

		for i := range 5 {
			extraID := tracker.ProjectID(fmt.Sprintf("prj_budget_%d", i))
			if err := counter.WriteTenant(t.Context(), orgA, corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.CreateProjectRecord(t.Context(), projectstore.Record{
					Core:   corestore.Project{OrganizationID: orgA, ID: extraID, Name: string(extraID), Profile: "native"},
					States: states,
				})
				return err
			}); err != nil {
				t.Fatal(err)
			}
		}

		afterTenant, afterAccess := measureMCP()
		if afterTenant != baseTenant || afterAccess != baseAccess {
			t.Fatalf("ReadTenant count grew with project count: tenant %d->%d access %d->%d (violates INV-21 fixed query budget)", baseTenant, afterTenant, baseAccess, afterAccess)
		}
	})
}

type exportBudgetContextKey struct{}

type exportBudgetTenantRepository struct {
	tenantstore.Repository
	reads atomic.Int64
}

func (c *exportBudgetTenantRepository) ReadTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, fn func(tenantstore.Reader) error) error {
	if workload == corestore.Serving && ctx.Value(exportBudgetContextKey{}) != nil {
		c.reads.Add(1)
	}
	return c.Repository.ReadTenant(ctx, org, workload, fn)
}
