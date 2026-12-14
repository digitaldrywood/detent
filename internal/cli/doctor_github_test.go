package cli

import (
	"context"
	"errors"
	"strings"
	"testing"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	ghconnector "github.com/digitaldrywood/detent/internal/connector/github"
)

func TestCheckDoctorWorkerGitHubCredential(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		token    string
		wantOK   bool
		wantText string
	}{
		{name: "unset does not warn"},
		{name: "ambient gh warns", token: "gh", wantOK: true, wantText: "shared-budget mode"},
		{name: "configured token warns about same principal", token: "$DETENT_WORKER_GITHUB_TOKEN", wantOK: true, wantText: "true rate-limit isolation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			cfg := workflowconfig.Config{Worker: workflowconfig.Worker{GitHubToken: tt.token}}
			got, ok := checkDoctorWorkerGitHubCredential(t.Context(), "detent", cfg, doctorDeps{
				lookupEnv:   func(string) string { return "test-token" },
				ghAuthToken: func(context.Context) (string, error) { return "test-token", nil },
			})
			if ok != tt.wantOK {
				t.Fatalf("checkDoctorWorkerGitHubCredential() ok = %t, want %t: %#v", ok, tt.wantOK, got)
			}
			if tt.wantOK && (got.Status != doctorWarn || !strings.Contains(got.Detail+" "+got.Hint, tt.wantText)) {
				t.Fatalf("checkDoctorWorkerGitHubCredential() = %#v, want warning containing %q", got, tt.wantText)
			}
		})
	}
}

func TestCheckDoctorProjectSkipsGitHubTrackerReadinessForNative(t *testing.T) {
	t.Parallel()
	workflow := validDoctorWorkflow("/repo")
	workflow.Deliverable.GitHubPullRequest = true
	deps := successfulDoctorDeps()
	deps.loadWorkflow = func(string) (workflowconfig.Workflow, error) {
		return workflowconfig.Workflow{Config: workflow}, nil
	}
	deps.githubReadiness = func(context.Context, ghconnector.Config, ghconnector.ReadinessConfig) ([]ghconnector.ReadinessCheck, error) {
		t.Error("native tracker must not request retired GitHub issue or project permissions")
		return nil, nil
	}
	checks := checkDoctorProject(t.Context(), globalconfig.Project{ID: "alpha", Workflow: "WORKFLOW.md"}, deps, RuntimeSecret{Value: "token", Source: "github_token", ResolvedVia: "gh"}, true)
	for _, check := range checks {
		if strings.Contains(check.Name, "GitHub readiness") {
			t.Fatalf("retired GitHub tracker readiness check: %#v", check)
		}
	}
	assertDoctorCheck(t, doctorReport{Checks: checks}, "Project alpha workflow", doctorOK, "WORKFLOW.md is valid")
}

func TestDoctorGitHubReadinessRequiresKanbanIntegrationWrites(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		mode              string
		statusSource      string
		projectSlug       string
		repository        string
		wantProjectStatus bool
		wantIssueStatus   bool
		wantLabelStatus   bool
		wantIssueComments bool
	}{
		{
			name:         "read only",
			mode:         workflowconfig.KanbanModeReadOnly,
			statusSource: workflowconfig.GitHubStatusSourceProjectV2,
			projectSlug:  "PVT_1",
			repository:   "digitaldrywood/detent",
		},
		{
			name:              "project v2 integration",
			mode:              workflowconfig.KanbanModeIntegration,
			statusSource:      workflowconfig.GitHubStatusSourceProjectV2,
			projectSlug:       "PVT_1",
			repository:        "digitaldrywood/detent",
			wantProjectStatus: true,
			wantIssueComments: true,
		},
		{
			name:              "issue field integration",
			mode:              workflowconfig.KanbanModeIntegration,
			statusSource:      workflowconfig.GitHubStatusSourceIssueField,
			repository:        "digitaldrywood/detent",
			wantIssueStatus:   true,
			wantIssueComments: true,
		},
		{
			name:              "label integration",
			mode:              workflowconfig.KanbanModeIntegration,
			statusSource:      workflowconfig.GitHubStatusSourceLabel,
			repository:        "digitaldrywood/detent",
			wantLabelStatus:   true,
			wantIssueComments: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workflow := validDoctorWorkflow("/repo")
			workflow.Tracker.Kind = workflowconfig.TrackerGitHub
			workflow.Tracker.GitHubStatusSource = tt.statusSource
			workflow.Tracker.ProjectSlug = tt.projectSlug
			workflow.Tracker.Repository = tt.repository
			workflow.Tracker.ActiveStates = nil
			workflow.Tracker.ObservedStates = []string{"Todo", "In Progress"}
			workflow.Tracker.TerminalStates = nil
			workflow.Server.Kanban.Mode = tt.mode

			got := doctorGitHubReadinessConfig(context.Background(), globalconfig.Project{}, workflow, doctorDeps{}, RuntimeSecret{}, "/repo")
			if got.RequireProjectStatusWrite != tt.wantProjectStatus {
				t.Fatalf("RequireProjectStatusWrite = %v, want %v", got.RequireProjectStatusWrite, tt.wantProjectStatus)
			}
			if got.RequireIssueFieldStatusWrite != tt.wantIssueStatus {
				t.Fatalf("RequireIssueFieldStatusWrite = %v, want %v", got.RequireIssueFieldStatusWrite, tt.wantIssueStatus)
			}
			if got.RequireLabelStatusWrite != tt.wantLabelStatus {
				t.Fatalf("RequireLabelStatusWrite = %v, want %v", got.RequireLabelStatusWrite, tt.wantLabelStatus)
			}
			if got.RequireIssueComments != tt.wantIssueComments {
				t.Fatalf("RequireIssueComments = %v, want %v", got.RequireIssueComments, tt.wantIssueComments)
			}
		})
	}
}

func TestCheckDoctorGitHub(t *testing.T) {
	t.Parallel()

	githubWorkflow := validDoctorWorkflow("/repo")
	githubWorkflow.Tracker.Kind = workflowconfig.TrackerGitHub
	githubWorkflow.Tracker.APIKey = "$PROJECT_TOKEN"

	tests := []struct {
		name       string
		cfg        *globalconfig.Config
		token      RuntimeSecret
		scopes     []string
		scopeErr   error
		workflow   workflowconfig.Config
		env        map[string]string
		want       doctorStatus
		wantDetail string
		wantHint   string
	}{
		{
			name:       "missing token",
			want:       doctorFail,
			wantDetail: "GITHUB_TOKEN is not set",
		},
		{
			name:       "scope check fails",
			token:      RuntimeSecret{Value: "token", Source: "GITHUB_TOKEN"},
			scopeErr:   errors.New("unauthorized"),
			want:       doctorFail,
			wantDetail: "scope check failed",
		},
		{
			name:       "missing required scopes",
			token:      RuntimeSecret{Value: "token", Source: "GITHUB_TOKEN"},
			scopes:     []string{"repo"},
			want:       doctorFail,
			wantDetail: "read:org, read:project, project",
			wantHint:   `gh auth refresh -h github.com --scopes "repo,read:org,read:project,project"`,
		},
		{
			name:       "missing write project scope",
			token:      RuntimeSecret{Value: "token", Source: "GITHUB_TOKEN"},
			scopes:     []string{"repo", "read:org", "read:project"},
			want:       doctorFail,
			wantDetail: "missing scope(s): project",
			wantHint:   `gh auth refresh -h github.com --scopes "repo,read:org,read:project,project"`,
		},
		{
			name:       "project scope satisfies normalized read project scope",
			token:      RuntimeSecret{Value: "token", Source: "GITHUB_TOKEN"},
			scopes:     []string{"repo", "read:org", "project"},
			want:       doctorOK,
			wantDetail: "GITHUB_TOKEN has classic PAT scopes",
		},
		{
			name:       "fine grained token has no classic scopes",
			token:      RuntimeSecret{Value: "token", Source: "GITHUB_TOKEN"},
			scopes:     []string{},
			want:       doctorOK,
			wantDetail: "fine-grained or resource-scoped token",
		},
		{
			name: "non github projects skip token scopes",
			cfg: &globalconfig.Config{Projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			}},
			workflow:   validDoctorWorkflow("/repo"),
			want:       doctorWarn,
			wantDetail: "token scope check skipped",
		},
		{
			name: "github app projects skip token scopes",
			cfg: &globalconfig.Config{Projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			}},
			workflow: githubAppWorkflow(),
			env: map[string]string{
				"APP_ID":           "12345",
				"INSTALLATION_ID":  "67890",
				"PRIVATE_KEY_PATH": ".detent/github-app.pem",
			},
			want:       doctorOK,
			wantDetail: "GitHub App credentials configured",
		},
		{
			name: "github app env refs missing require token",
			cfg: &globalconfig.Config{Projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			}},
			workflow:   githubAppWorkflow(),
			want:       doctorFail,
			wantDetail: "GITHUB_TOKEN is not set",
		},
		{
			name: "workflow token has required scopes",
			cfg: &globalconfig.Config{Projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			}},
			token:      RuntimeSecret{Value: "token", Source: "PROJECT_TOKEN"},
			scopes:     []string{"project", "read:project", "read:org", "repo"},
			want:       doctorOK,
			wantDetail: "PROJECT_TOKEN has classic PAT scopes",
		},
		{
			name: "boardless workflow token does not require project scopes",
			cfg: &globalconfig.Config{Projects: []globalconfig.Project{
				{ID: "alpha", Workflow: "WORKFLOW.md"},
			}},
			workflow: func() workflowconfig.Config {
				cfg := githubWorkflow
				cfg.Tracker.GitHubStatusSource = workflowconfig.GitHubStatusSourceIssueField
				cfg.Tracker.ProjectSlug = ""
				cfg.Tracker.Repository = "digitaldrywood/detent"
				return cfg
			}(),
			token:      RuntimeSecret{Value: "token", Source: "GITHUB_TOKEN"},
			scopes:     []string{"repo", "read:org"},
			want:       doctorOK,
			wantDetail: "GITHUB_TOKEN has classic PAT scopes: repo, read:org",
		},
		{
			name:       "environment token has required scopes",
			token:      RuntimeSecret{Value: "token", Source: "GITHUB_TOKEN"},
			scopes:     []string{"workflow", "project", "read:project", "read:org", "repo"},
			want:       doctorOK,
			wantDetail: "GITHUB_TOKEN has classic PAT scopes",
		},
		{
			name:       "gh sentinel token has required scopes",
			token:      RuntimeSecret{Value: "token", Source: "github_token", ResolvedVia: "gh"},
			scopes:     []string{"project", "read:project", "read:org", "repo"},
			want:       doctorOK,
			wantDetail: "github_token resolved via gh has classic PAT scopes",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			workflow := githubWorkflow
			if tt.workflow.Tracker.Kind != "" {
				workflow = tt.workflow
			}
			got := checkDoctorGitHub(context.Background(), tt.cfg, tt.token, doctorDeps{
				lookupEnv: mapLookup(tt.env),
				loadWorkflow: func(string) (workflowconfig.Workflow, error) {
					return workflowconfig.Workflow{Config: workflow}, nil
				},
				githubScopes: func(context.Context, string) ([]string, error) {
					return tt.scopes, tt.scopeErr
				},
			})
			if got.Status != tt.want {
				t.Fatalf("Status = %s, want %s", got.Status, tt.want)
			}
			if !strings.Contains(got.Detail, tt.wantDetail) {
				t.Fatalf("Detail = %q, want containing %q", got.Detail, tt.wantDetail)
			}
			if tt.wantHint != "" && !strings.Contains(got.Hint, tt.wantHint) {
				t.Fatalf("Hint = %q, want containing %q", got.Hint, tt.wantHint)
			}
		})
	}
}

func TestCheckDoctorGitHubScopesSkipAppBackedWorkflows(t *testing.T) {
	t.Parallel()

	boardlessWorkflow := validDoctorWorkflow("/repo")
	boardlessWorkflow.Tracker.Kind = workflowconfig.TrackerGitHub
	boardlessWorkflow.Tracker.APIKey = "$GITHUB_TOKEN"
	boardlessWorkflow.Tracker.GitHubStatusSource = workflowconfig.GitHubStatusSourceIssueField
	boardlessWorkflow.Tracker.ProjectSlug = ""
	boardlessWorkflow.Tracker.Repository = "digitaldrywood/detent"

	appWorkflow := githubAppWorkflow()
	workflows := map[string]workflowconfig.Config{
		"boardless.md": boardlessWorkflow,
		"projectv2.md": appWorkflow,
	}
	cfg := &globalconfig.Config{Projects: []globalconfig.Project{
		{ID: "boardless", Workflow: "boardless.md"},
		{ID: "projectv2", Workflow: "projectv2.md"},
	}}

	got := checkDoctorGitHub(context.Background(), cfg, RuntimeSecret{Value: "token", Source: "GITHUB_TOKEN"}, doctorDeps{
		lookupEnv: mapLookup(map[string]string{
			"APP_ID":           "12345",
			"INSTALLATION_ID":  "67890",
			"PRIVATE_KEY_PATH": ".detent/github-app.pem",
		}),
		loadWorkflow: func(path string) (workflowconfig.Workflow, error) {
			workflow, ok := workflows[path]
			if !ok {
				t.Fatalf("unexpected workflow path %q", path)
			}
			return workflowconfig.Workflow{Config: workflow}, nil
		},
		githubScopes: func(context.Context, string) ([]string, error) {
			return []string{"repo", "read:org"}, nil
		},
	})
	if got.Status != doctorOK {
		t.Fatalf("Status = %s, want %s: %#v", got.Status, doctorOK, got)
	}
	if !strings.Contains(got.Detail, "repo, read:org") {
		t.Fatalf("Detail = %q, want boardless PAT scopes", got.Detail)
	}
	if strings.Contains(got.Detail, "read:project") || strings.Contains(got.Detail, ", project") {
		t.Fatalf("Detail = %q, want no ProjectV2 PAT scopes for app-backed workflow", got.Detail)
	}
}

func TestCheckDoctorGitHubScopesLabelModeRequiresRepoOnly(t *testing.T) {
	t.Parallel()

	workflow := validDoctorWorkflow("/repo")
	workflow.Tracker.Kind = workflowconfig.TrackerGitHub
	workflow.Tracker.APIKey = "$GITHUB_TOKEN"
	workflow.Tracker.GitHubStatusSource = workflowconfig.GitHubStatusSourceLabel
	workflow.Tracker.ProjectSlug = ""
	workflow.Tracker.Repository = "digitaldrywood/detent"
	cfg := &globalconfig.Config{Projects: []globalconfig.Project{{ID: "detent", Workflow: "workflow.md"}}}

	got := checkDoctorGitHub(context.Background(), cfg, RuntimeSecret{Value: "token", Source: "GITHUB_TOKEN"}, doctorDeps{
		loadWorkflow: func(string) (workflowconfig.Workflow, error) {
			return workflowconfig.Workflow{Config: workflow}, nil
		},
		githubScopes: func(context.Context, string) ([]string, error) {
			return []string{"repo"}, nil
		},
	})
	if got.Status != doctorOK {
		t.Fatalf("Status = %s, want %s: %#v", got.Status, doctorOK, got)
	}
	if !strings.Contains(got.Detail, "repo") {
		t.Fatalf("Detail = %q, want repo scope", got.Detail)
	}
	for _, forbidden := range []string{"read:org", "read:project", ", project"} {
		if strings.Contains(got.Detail, forbidden) {
			t.Fatalf("Detail = %q, want no %s scope requirement in label mode", got.Detail, forbidden)
		}
	}
}

func TestDoctorWorkerGitHubCredentialResolution(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, override, resolved string
		err                      error
		wantFailure              bool
	}{
		{name: "inherits global"},
		{name: "empty environment override", override: "$MISSING_WORKER_TOKEN", wantFailure: true},
		{name: "configured environment override", override: "$WORKER_TOKEN", resolved: "worker-secret"},
		{name: "empty gh override", override: "gh", wantFailure: true},
		{name: "failed gh override", override: "gh", err: errors.New("secret-in-command-output"), wantFailure: true},
		{name: "resolved gh override", override: "gh", resolved: "worker-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cfg := workflowconfig.Default()
			cfg.Worker.GitHubToken = tc.override
			cfg = doctorWorkflowConfigWithRuntimeGitHubToken(cfg, "global-secret")
			check, ok := checkDoctorWorkerGitHubCredential(t.Context(), "example", cfg, doctorDeps{
				lookupEnv:   func(string) string { return tc.resolved },
				ghAuthToken: func(context.Context) (string, error) { return tc.resolved, tc.err },
			})
			if !ok || check.Status != doctorWarn {
				t.Fatalf("check = %#v, present = %v", check, ok)
			}
			if got := strings.Contains(check.Detail, "could not resolve"); got != tc.wantFailure {
				t.Fatalf("resolution failure = %v, want %v: %#v", got, tc.wantFailure, check)
			}
			for _, secret := range []string{"global-secret", "worker-secret", "secret-in-command-output"} {
				if strings.Contains(check.Detail+check.Hint, secret) {
					t.Fatal("doctor disclosed a secret")
				}
			}
		})
	}
}
