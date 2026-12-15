package templates

import (
	"bytes"
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/a-h/templ"
)

func TestHostedBillingOverLimitRemedy(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		label, remedy string
		archive       bool
	}{{"concurrent work", "New work waits for a free slot; upgrade to run more at once.", false}, {"open issues", "Finish or archive issues to free capacity.", true}} {
		t.Run(test.label, func(t *testing.T) {
			t.Parallel()
			data := hostedTestData("billing")
			data.Allowances = []HostedAllowanceRow{{Label: test.label, OverLimit: true}}
			html := renderSSEFingerprintComponent(t, hostedBilling(data))
			if !strings.Contains(html, test.remedy) || strings.Contains(html, "Finish or archive") != test.archive {
				t.Fatalf("over-limit remedy = %s", html)
			}
		})
	}
}

func TestHostedPagesExcludeInstanceSurfaces(t *testing.T) {
	t.Parallel()

	tests := []struct {
		mode  string
		title string
	}{
		{mode: "login", title: "Sign in"},
		{mode: "onboarding", title: "Your organization"},
		{mode: "organization", title: "Organization"},
		{mode: "denied", title: "Access denied"},
		{mode: "unavailable", title: "Organization"},
		{mode: "support", title: "Support access"},
		{mode: "unknown", title: "Organization"},
	}
	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			t.Parallel()
			data := hostedTestData(tt.mode)
			html := renderSSEFingerprintComponent(t, HostedPage(data))
			for _, want := range []string{"<title>" + tt.title + " · Detent</title>", `name="viewport"`, `name="referrer" content="no-referrer"`} {
				if !strings.Contains(html, want) {
					t.Errorf("hosted page missing %q", want)
				}
			}
			if tt.mode == "denied" || tt.mode == "unavailable" {
				for _, want := range []string{`href="/static/css/entry.css"`, `class="detent-sign-in detent-entry"`, `<nav class="entry-header" aria-label="Hosted workspace">`, `<section class="entry-card" aria-labelledby="entry-title">`} {
					if !strings.Contains(html, want) {
						t.Errorf("entry page missing %q", want)
					}
				}
			} else {
				for _, want := range []string{`aria-label="Open navigation"`, `md:hidden`, `overflow-y-auto`, `min-h-11`} {
					if !strings.Contains(html, want) {
						t.Errorf("hosted workspace missing %q", want)
					}
				}
			}
			for _, forbidden := range []string{`sse-connect`, `sse-swap`, `hx-get`, `<script`, `/events`, `/fleet`, `/api/v1/`, `/settings`, `/api-keys`, `/analytics`, `/reports`, `/library`, `chat-panel`, `detail-sheet`, `data-work-search`, `data-help`, `data-detent-dashboard-stream`, `data-hosted-impersonation`} {
				if strings.Contains(html, forbidden) {
					t.Errorf("hosted page contains forbidden instance or support surface %q", forbidden)
				}
			}
			if strings.Contains(html, `name="token"`) || strings.Contains(html, "Join with invitation") {
				t.Error("hosted page exposes an invitation paste flow")
			}
			if tt.mode != "organization" && strings.Contains(html, "Private project") {
				t.Error("page outside organization scope exposed project metadata")
			}
		})
	}
}

func TestHostedAppShellRendersHostedProjectNavigation(t *testing.T) {
	t.Parallel()

	html := renderSSEFingerprintComponent(t, hostedAppShell(hostedTestData("organization")))
	if !strings.Contains(html, "Private project") {
		t.Error("hosted shell lost explicitly supplied hosted project navigation")
	}
}

func TestHostedOAuthConsent(t *testing.T) {
	t.Parallel()
	const terminalWarning = "Approve only if you started this from a terminal."
	const connectionWarning = "Approve only if you started this connection."
	for _, test := range []struct {
		name          string
		cli           bool
		runner        bool
		editable      bool
		organization  string
		path          string
		isolationTier string
		isolationNote string
		want          []string
		omit          []string
	}{
		{
			name: "runner approval", cli: true, runner: true, editable: true, organization: "org_example", isolationTier: "sandbox",
			want: []string{
				"Approve this computer", "is asking to join your workspace as a runner.", `<label for="runner-name">Name</label>`,
				"<dt>Signed in as</dt>", "<dt>Workspace</dt>", ">Change</a>", `class="entry-projects"`,
				`name="runner_scope" value="organization" checked`, `name="runner_scope" value="projects"`,
				`name="project" value="prj_example"`,
				`<legend>Agent access</legend>`, `name="runner_isolation_tier" value="sandbox" checked`, `name="runner_isolation_tier" value="native-trusted"`,
				">Approve</button>", "cancel and run <code>detent connect --remote</code>",
				`<p class="entry-footnote">This connection can read and act with your current role and project permissions in this workspace. The CLI can also create and link projects if your role allows it. You can revoke access at any time.</p>`,
				terminalWarning, `name="runner_name" type="text" value="Build host" maxlength="200" required`,
				"Shown in Detent for this computer. You can change it later.",
			},
			omit: []string{connectionWarning},
		},
		{
			name: "runner approval native-trusted with note", cli: true, runner: true, editable: true, organization: "org_example",
			isolationTier: "native-trusted", isolationNote: "Antigravity (agy) was detected on this computer and requires Full access (native-trusted).",
			want: []string{
				`<legend>Agent access</legend>`,
				`Antigravity (agy) was detected on this computer and requires Full access (native-trusted).`,
				`name="runner_isolation_tier" value="native-trusted" checked`,
			},
			omit: []string{`name="runner_isolation_tier" value="sandbox" checked`, connectionWarning},
		},
		{
			name: "device runner approval", cli: true, runner: true, editable: true, organization: "org_example", path: "/oauth/device/consent/example-request", isolationTier: "sandbox",
			want: []string{terminalWarning, `name="runner_name" type="text" value="Build host" maxlength="200" required`, `name="runner_isolation_tier" value="sandbox" checked`},
			omit: []string{connectionWarning, "After approval your browser returns to"},
		},
		{
			name: "older runner approval", cli: true, runner: true, organization: "org_example",
			want: []string{"<dt>Computer</dt><dd>Example Computer</dd>"},
			omit: []string{`name="runner_name"`, `name="runner_isolation_tier"`},
		},
		{
			name: "runner workspace choice", cli: true, runner: true,
			want: []string{`href="/oauth/consent/example-request?organization=org_example"`, ">Example Workspace</a>"},
			omit: []string{`name="decision" value="allow"`, `name="runner_isolation_tier"`},
		},
		{
			name: "device approval without runner scope", cli: true, path: "/oauth/device/consent/example-request",
			want: []string{terminalWarning},
			omit: []string{connectionWarning, "After approval your browser returns to", `name="runner_name"`, `name="runner_isolation_tier"`},
		},
		{
			name: "assistant approval",
			want: []string{"Connect assistant", `class="entry-option"`, `name="organization" value="org_example"`, ">Connect</button>", connectionWarning},
			omit: []string{`name="runner_scope"`, `name="runner_isolation_tier"`, "detent connect --remote", terminalWarning},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			path, redirect := test.path, ""
			if path == "" {
				path, redirect = "/oauth/consent/example-request", "http://127.0.0.1:12345/callback"
			}
			data := HostedPageData{
				Mode: "oauth", Title: "Connect assistant", Email: "person@example.test", CSRF: "csrf-example",
				OAuthClient: "Example Computer", OAuthConsentPath: path, OAuthCLI: test.cli, OAuthRunner: test.runner,
				OAuthRunnerName: "Build host", OAuthRunnerNameLimit: 200, OAuthRunnerNameEdit: test.editable, OAuthRunnerIsolationTier: test.isolationTier, OAuthRunnerIsolationNote: test.isolationNote, OAuthRedirect: redirect, OrganizationID: test.organization, OrganizationName: "Example Workspace",
				Organizations: []HostedOrganizationChoice{{ID: "org_example", Name: "Example Workspace"}, {ID: "org_other", Name: "Other Workspace"}},
				Projects:      []HostedProjectChoice{{ID: "prj_example", Name: "example-project"}},
			}
			html := renderSSEFingerprintComponent(t, HostedPage(data))
			for _, want := range append(test.want, `<html lang="en" class="dark">`, `viewBox="0 0 100 100"`, "person@example.test", `method="post" action="`+path+`"`, `name="csrf" value="csrf-example"`, `name="decision" value="deny"`, ">Cancel</button>") {
				if !strings.Contains(html, want) {
					t.Errorf("missing %q", want)
				}
			}
			for _, omit := range append(test.omit, ">Organization</a>", "<script") {
				if strings.Contains(html, omit) {
					t.Errorf("unexpected %q", omit)
				}
			}
		})
	}
}

func TestHostedFormsCarryCSRF(t *testing.T) {
	t.Parallel()

	forms := regexp.MustCompile(`(?s)<form\b([^>]*)>(.*?)</form>`)
	for _, mode := range []string{"onboarding", "organization", "support", "denied"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			data := hostedTestData(mode)
			data.CanManage, data.CanCreate, data.CanManageRunners, data.CanManageOwnership, data.CanSupport = true, true, true, true, true
			html := renderSSEFingerprintComponent(t, HostedPage(data))
			matches := forms.FindAllStringSubmatch(html, -1)
			if len(matches) == 0 {
				t.Fatal("expected authenticated forms")
			}
			for _, match := range matches {
				if !strings.Contains(match[1], `method="post"`) || !strings.Contains(match[2], `type="hidden" name="csrf" value="csrf-example"`) {
					t.Errorf("form has no protected POST: %s", match[1])
				}
			}
			if mode == "organization" {
				for _, want := range []string{`action="/organization/switch"`, `action="/organization/invite"`, `action="/organization/members/member-example/role"`, `action="/organization/members/member-example/revoke"`, `action="/organization/grants"`, `action="/projects"`, `name="grant_access" type="checkbox" value="true" required`, `name="write" value="true"`, `name="runner" value="true"`, `name="revoke" value="true"`, `maxlength="120"`} {
					if !strings.Contains(html, want) {
						t.Errorf("organization form missing %q", want)
					}
				}
				if strings.Contains(html, `action="/organization/create"`) || strings.Contains(html, ` checked`) {
					t.Error("organization page exposes organization creation or preselects a grant")
				}
			}
			if mode == "onboarding" {
				for _, want := range []string{`action="/organization/create"`} {
					if !strings.Contains(html, want) {
						t.Errorf("onboarding form missing %q", want)
					}
				}
			}
		})
	}
}

func TestHostedPermissionControls(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name      string
		manage    bool
		create    bool
		runners   bool
		ownership bool
	}{
		{name: "viewer"},
		{name: "creator", create: true},
		{name: "admin", manage: true},
		{name: "runner administrator", manage: true, runners: true},
		{name: "owner", manage: true, ownership: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := hostedTestData("organization")
			data.CanManage, data.CanCreate, data.CanManageRunners, data.CanManageOwnership = tt.manage, tt.create, tt.runners, tt.ownership
			data.Members = append(data.Members, HostedMember{ID: "owner-example", UserID: "owner-user", Role: "owner"})
			html := renderSSEFingerprintComponent(t, HostedPage(data))
			for _, control := range []struct {
				value string
				want  bool
			}{
				{value: `action="/organization/invite"`, want: tt.manage},
				{value: `action="/projects"`, want: tt.create},
				{value: `name="runner"`, want: tt.manage},
				{value: `value="owner"`, want: tt.ownership},
				{value: `action="/organization/members/owner-example/revoke"`, want: tt.ownership},
			} {
				if got := strings.Contains(html, control.value); got != control.want {
					t.Errorf("control %q visible = %t, want %t", control.value, got, control.want)
				}
			}
		})
	}
}

func TestHostedSelectionsPreserveRoleAndOrganization(t *testing.T) {
	t.Parallel()

	selects := regexp.MustCompile(`(?s)<select\b([^>]*)>(.*?)</select>`)
	options := regexp.MustCompile(`<option\b([^>]*)>`)
	values := regexp.MustCompile(`\bvalue="([^"]*)"`)
	selected := regexp.MustCompile(`(?:^|\s)selected(?:\s|=|$)`)
	for _, role := range []string{"viewer", "member", "admin", "owner"} {
		t.Run(role, func(t *testing.T) {
			t.Parallel()
			data := hostedTestData("organization")
			data.CanManage, data.CanManageOwnership = true, true
			data.Members[0].Role = role
			data.Organizations = []HostedOrganizationChoice{
				{ID: "org-first", Name: "First organization"},
				{ID: data.OrganizationID, Name: "Current organization"},
				{ID: "org-last", Name: "Last organization"},
			}
			html := renderSSEFingerprintComponent(t, HostedPage(data))
			checked := 0
			for _, control := range selects.FindAllStringSubmatch(html, -1) {
				var want string
				switch {
				case strings.Contains(control[1], `id="hosted-invite-role"`):
					want = "member"
				case strings.Contains(control[1], `name="role"`):
					want = role
				case strings.Contains(control[1], `name="organization"`):
					want = data.OrganizationID
				default:
					continue
				}
				checked++
				selectedCount := 0
				for _, option := range options.FindAllStringSubmatch(control[2], -1) {
					if !selected.MatchString(option[1]) {
						continue
					}
					selectedCount++
					value := values.FindStringSubmatch(option[1])
					if len(value) != 2 || value[1] != want {
						t.Errorf("control %s selects option %s, want %q", control[1], option[1], want)
					}
					if strings.Contains(option[1], "selected=") {
						t.Errorf("option %s must emit selected as a boolean attribute", option[1])
					}
				}
				if selectedCount != 1 {
					t.Errorf("control %s has %d selected attributes, want exactly one", control[1], selectedCount)
				}
			}
			if checked != 3 {
				t.Errorf("checked %d selection controls, want invitation, membership and organization", checked)
			}
		})
	}
}

func TestHostedSupportIdentityIndicator(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		authorized  bool
		impersonate bool
		mode        string
	}{
		{name: "ordinary staff"},
		{name: "authorized support", authorized: true},
		{name: "active impersonation", authorized: true, impersonate: true},
		{name: "denied during impersonation", authorized: true, impersonate: true, mode: "denied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			data := hostedTestData("support")
			if tt.mode != "" {
				data.Mode = tt.mode
			}
			data.CanSupport = tt.authorized
			if tt.impersonate {
				data.SupportActor, data.SupportReason, data.SupportExpiry = "support@example.com", "Customer requested help", "2026-09-07T12:00:00Z"
			}
			html := renderSSEFingerprintComponent(t, HostedPage(data))
			if got := strings.Contains(html, `action="/support/start"`); got != (tt.authorized && !tt.impersonate) {
				t.Errorf("support start visible = %t", got)
			}
			if got := strings.Contains(html, `data-hosted-impersonation`); got != tt.impersonate {
				t.Errorf("support indicator visible = %t", got)
			}
			if tt.impersonate {
				for _, want := range []string{data.SupportActor, data.Email, data.OrganizationName, data.SupportReason, data.SupportExpiry, "Exit support session", `action="/logout"`} {
					if !strings.Contains(html, want) {
						t.Errorf("support indicator missing %q", want)
					}
				}
			}
		})
	}
}

func TestHostedOrganizationContentAndEscaping(t *testing.T) {
	t.Parallel()

	data := hostedTestData("organization")
	data.Title = "<script>title</script>"
	data.Error, data.Notice = "<script>error</script>", "<script>notice</script>"
	html := renderSSEFingerprintComponent(t, HostedPage(data))
	if strings.Contains(html, "<script>") {
		t.Error("organization page rendered unescaped markup")
	}
	for _, want := range []string{`href="/projects/project-example"`, "Private project", "&lt;script&gt;title&lt;/script&gt;", `role="alert"`, `role="status"`} {
		if !strings.Contains(html, want) {
			t.Errorf("organization page missing %q", want)
		}
	}
}

func hostedTestData(mode string) HostedPageData {
	return HostedPageData{
		Mode: mode, Email: "customer@example.com", OrganizationID: "org-example", OrganizationName: "Example organization", CSRF: "csrf-example",
		Organizations: []HostedOrganizationChoice{{ID: "org-example", Name: "Example organization"}},
		Projects:      []HostedProjectChoice{{ID: "project-example", Name: "Private project"}},
		Members:       []HostedMember{{ID: "member-example", UserID: "user-example", Role: "member"}},
	}
}

func renderSSEFingerprintComponent(t *testing.T, component templ.Component) string {
	t.Helper()
	var buf bytes.Buffer
	if err := component.Render(context.Background(), &buf); err != nil {
		t.Fatalf("Render() error = %v", err)
	}
	return buf.String()
}
