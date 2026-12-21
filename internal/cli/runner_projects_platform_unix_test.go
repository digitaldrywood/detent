//go:build !windows

package cli

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	globalconfig "github.com/digitaldrywood/detent/internal/config/global"
	"github.com/digitaldrywood/detent/internal/hubclient"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/onboarding"
	"github.com/digitaldrywood/detent/internal/project"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestTokenRunnerReportsSignInBeforeClaim(t *testing.T) {
	const adminToken = "fixture-admin"
	const worker = adminToken + "-worker"
	const base = "/api/v2/organizations/org_example/projects/prj_org_example"
	const tokenEnv = "DETENT_TEST_SIGN_IN_WORKER_TOKEN"
	t.Setenv(tokenEnv, worker)
	service, _ := clihangPostgresHub(t, adminToken, nil)
	server := httptest.NewServer(service.Handler())
	t.Cleanup(server.Close)
	root := t.TempDir()
	checkout(t, root)
	probe := filepath.Join(root, "observed")
	login := filepath.Join(root, "signed-in")
	script := filepath.Join(root, "provider")
	t.Setenv("DETENT_TEST_SIGN_IN_OBSERVED", probe)
	t.Setenv("DETENT_TEST_SIGN_IN_MARKER", login)
	if err := os.WriteFile(login, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(script, []byte(`#!/bin/sh
backend=$1
shift
case "$*" in
  --version) echo '2.1.0' ;;
  'auth status'|'auth status --json')
    if [ "$*" = 'auth status --json' ]; then
      printf '%s\n' "$backend" >> "$DETENT_TEST_SIGN_IN_OBSERVED"
    fi
    if [ "$backend" = code ] || [ -f "$DETENT_TEST_SIGN_IN_MARKER" ]; then
      echo '{"loggedIn":true}'
    else
      echo '{"loggedIn":false}'
    fi
    ;;
  *) exit 1 ;;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	workflow := filepath.Join(root, "WORKFLOW.md")
	content := fmt.Sprintf(`---
tracker:
  kind: hub_native
agents:
  backends:
  - id: code
    kind: claude_code
    command: %q
  - id: design
    kind: claude_code
    command: %q
---
Work the issue.
`, strconv.Quote(script)+" code", strconv.Quote(script)+" design")
	if err := os.WriteFile(workflow, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	binding := clihangBinding("org_example")
	cfg := globalconfig.Config{
		Client: globalconfig.HubClient{URL: server.URL, TokenEnvironment: tokenEnv, MachineID: string(binding.MachineID),
			OrganizationID: "org_example", NativeProjects: map[string]string{"example": "prj_org_example"}, Capacity: 2},
		Projects: []globalconfig.Project{{ID: "example", Workdir: root, Workflow: workflow}},
	}
	source, err := newHubScheduling(t.Context(), cfg, "test", hubSchedulingOptions{workspaceSupport: testWorkspaceSupport})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(probe); err != nil || string(got) != "code\ndesign\n" {
		t.Errorf("setup sign-in probe calls = %q, error = %v", got, err)
	}
	if err := os.Remove(login); err != nil {
		t.Fatal(err)
	}
	if err := source.(*hubclient.Scheduler).Heartbeat(t.Context()); err != nil {
		t.Fatal(err)
	}
	hub := &hubfixture.Hub{Service: service, Config: hubserver.Config{InitialAdminToken: []byte(adminToken)}}
	response := hub.Request(t, http.MethodGet, base+"/onboarding", adminToken, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var setup onboarding.Project
	hubfixture.Decode(t, response, &setup)
	want := []runnerauth.BackendSignIn{
		{ID: "code", Kind: "claude_code", Status: runnerauth.BackendSignedIn},
		{ID: "design", Kind: "claude_code", Status: runnerauth.BackendSignInFailed},
	}
	if len(setup.Runners) != 1 || setup.Runners[0].LocalChecks == nil || !slices.Equal(setup.Runners[0].LocalChecks.BackendSignIn, want) {
		t.Fatalf("heartbeat did not store the refreshed sign-in results: %+v", setup.Runners)
	}
	response = hub.Request(t, http.MethodGet, "/api/v2/organizations/org_example/runners/"+binding.RunnerID+"/routing", worker, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var routing runnerauth.Runner
	hubfixture.Decode(t, response, &routing)
	descriptor := hubfixture.Policy()
	hubfixture.ApprovePolicy(t, hub, base+"/policy", descriptor)
	response = hub.Request(t, http.MethodPost, base+"/work-items", adminToken, tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "provider-sign-in"}, Title: "Example task", Body: hubfixture.IssueBody(), State: "Todo",
	})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	for _, check := range []struct {
		backend string
		status  int
	}{{"design", http.StatusConflict}, {"code", http.StatusOK}} {
		claim := tracker.NativeClaim{
			PolicyID: descriptor.ID, WorkItemID: issue.WorkItemID, MachineID: binding.MachineID, SessionID: check.backend, TTLSeconds: 90,
			ProtocolMajor: 2, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability},
			ProviderCandidates: []tracker.NativeCapacityCandidate{{WorkItemID: issue.WorkItemID, Revision: issue.Revision,
				Requirement: providercapacity.Requirement{Backend: check.backend, Model: "provider_default", Role: "code"}}},
		}
		if !slices.ContainsFunc(routing.ProviderCapacity, func(view providercapacity.View) bool {
			return view.Supports(claim.ProviderCandidates[0].Requirement)
		}) {
			t.Fatalf("heartbeat did not advertise the provider requirement for %s", check.backend)
		}
		response := hub.Request(t, http.MethodPost, base+"/claims", worker, claim)
		hubfixture.RequireStatus(t, response, check.status)
		if check.status == http.StatusConflict && !strings.Contains(response.Body.String(), `"code":"provider_incompatible"`) {
			t.Fatalf("claim refused for the wrong reason: %s", response.Body)
		}
	}
}

func TestRunnerProjectsWithSymlinkedWorkspaceRoot(t *testing.T) {
	t.Parallel()

	const projectID = "prj_example"
	hub := newRegisterHub(t, map[tracker.ProjectID]string{projectID: "Example"})
	hub.credential.Store("test")
	hub.repositories[projectID] = "example-org/example-project"
	client, err := hubclient.New(hubclient.Config{
		URL:         hub.server.URL + "/organizations/org_example",
		TokenSource: func() string { return "test" },
	})
	if err != nil {
		t.Fatal(err)
	}
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(t.TempDir(), "linked-workspace")
	if err := os.Symlink(root, workspace); err != nil {
		t.Fatal(err)
	}
	cfg := globalconfig.Config{WorkspaceRoot: workspace}
	cfg.Client.OrganizationID = "org_example"
	identity := runnerauth.Identity{OrganizationID: "org_example", ProjectIDs: []tracker.ProjectID{projectID}}
	storedWorkflow := filepath.Join(workspace, projectID, "WORKFLOW.md")
	for pass, wantWorkdir := range []string{filepath.Join(workspace, projectID), filepath.Join(root, projectID)} {
		cfg, err = runnerProjectsForIdentity(t.Context(), cfg, client, identity, false, false)
		if err != nil {
			t.Fatal(err)
		}
		if len(cfg.Projects) != 1 || cfg.Projects[0].Workdir != wantWorkdir || cfg.Projects[0].Workflow != storedWorkflow {
			t.Fatalf("pass %d: projects = %+v, want checkout %q with workflow %q", pass+1, cfg.Projects, wantWorkdir, storedWorkflow)
		}
		if pass == 0 {
			checkout(t, wantWorkdir)
			const origin = "https://github.com/example-org/example-project.git"
			runDoctorWorkflowSourceGit(t, wantWorkdir, "remote", "set-url", "origin", origin)
			runDoctorWorkflowSourceGit(t, wantWorkdir, "config", "url."+filepath.Join(root, projectID)+".insteadOf", origin)
			runDoctorWorkflowSourceGit(t, wantWorkdir, "config", "protocol.allow", "never")
			runDoctorWorkflowSourceGit(t, wantWorkdir, "config", "protocol.file.allow", "always")
			workflow := "---\ntracker:\n  kind: hub_native\ncodex:\n  command: " + strconv.Quote(filepath.Join(root, "absent-codex")) + "\n---\nWork the issue.\n"
			if err := os.WriteFile(storedWorkflow, []byte(workflow), 0o600); err != nil {
				t.Fatal(err)
			}
			runDoctorWorkflowSourceGit(t, wantWorkdir, "add", "WORKFLOW.md")
			runDoctorWorkflowSourceGit(t, wantWorkdir, "-c", "user.name=Detent Test", "-c", "user.email=detent@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "project workflow")
		}
		_, problems := probeRunnerIsolation(t.Context(), cfg)
		for _, problem := range problems {
			if problem.Code == "settings_invalid" {
				t.Fatalf("pass %d: reported %s: %s", pass+1, problem.Code, problem.ErrorOutput)
			}
		}
	}
}

func TestRunnerProjectsAssignmentRefresh(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git runner assignment refresh integration test in -short mode")
	}

	t.Parallel()
	for _, test := range []struct {
		name         string
		cloneFailure bool
		setupFailure bool
		unbound      bool
		missing      bool
		generate     bool
		incremental  bool
	}{
		{name: "new assignment", incremental: true}, {name: "one clone fails", cloneFailure: true}, {name: "one setup hook fails", setupFailure: true}, {name: "wait for repository binding", unbound: true}, {name: "missing configuration appears next cycle", missing: true}, {name: "generate starter files", missing: true, generate: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			hub := newRegisterHub(t, map[tracker.ProjectID]string{"prj_orders": "orders"})
			hub.features = []string{"native_issues", "scoped_collaboration", "scoped_runner_identity", "repository_policy", tracker.NativeProjectCheckoutCapability, tracker.NativeLocalChecksCapability}
			hub.cloneURLs = map[tracker.ProjectID]string{"prj_later": "https://github.com/example-org/later.git"}
			hub.repositories["prj_orders"] = "example-org/prj_orders"
			root, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			configPath := filepath.Join(root, "config", "global.yaml")
			workspaceRoot := filepath.Join(root, "checkouts")
			checkout(t, filepath.Join(workspaceRoot, "orders"))
			runDoctorWorkflowSourceGit(t, filepath.Join(workspaceRoot, "orders"), "remote", "set-url", "origin", "https://github.com/example-org/prj_orders.git")
			runDoctorWorkflowSourceGit(t, filepath.Join(workspaceRoot, "orders"), "config", "url."+filepath.Join(workspaceRoot, "orders")+".insteadOf", "https://github.com/example-org/prj_orders.git")
			_, err = runRegisterInTestWorkspace(t, nil, func(*cobra.Command, string) error { return nil }, "--url", hub.server.URL+"/organizations/org_example", "--token", "det_enroll_example", "--name", "Build host", "--capacity", "2", "--config", configPath, "--workspace-root", workspaceRoot)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := readRunnerRuntimeConfig(t.Context(), configPath)
			if err != nil {
				t.Fatal(err)
			}
			client, err := hubclient.New(hubclient.Config{URL: cfg.Client.URL, IdentityFile: cfg.Client.IdentityFile})
			if err != nil {
				t.Fatal(err)
			}
			setupState := &runnerSetupFixture{}
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			t.Cleanup(func() {
				if t.Failed() {
					t.Log(logs.String())
				}
			})
			applied := cfg
			p := &runnerProjects{client: client, cfg: cfg, setup: project.NewRunnerSetup("test-runner", setupState, logger), logger: logger, checks: make(map[string]runnerauth.LocalChecks), apply: func(_ context.Context, next globalconfig.Config) error { applied = next; return nil }}
			doctorStarted, releaseDoctor := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-releaseDoctor:
				default:
					close(releaseDoctor)
				}
			})
			p.inspect = func(ctx context.Context, cfg globalconfig.Config, name string, emit ...func(runnerauth.LocalChecks)) runnerauth.LocalChecks {
				return collectRunnerLocalChecks(ctx, cfg, name, func(context.Context, doctorConfig) doctorReport {
					if test.incremental && name == "prj_later" {
						close(doctorStarted)
						select {
						case <-releaseDoctor:
						case <-ctx.Done():
						}
					}
					return doctorReport{}
				}, func(context.Context, workflowconfig.AgentBackend) bool { return true }, emit...)
			}
			source := filepath.Join(root, "source")
			tracePath := filepath.Join(root, "prj_later-setup-trace")
			checkout(t, source)
			cloneCalls := 0
			p.checkout = func(ctx context.Context, selected globalconfig.Project, url string) error {
				return prepareRunnerCheckoutWithClone(ctx, selected, url, func(ctx context.Context, _ string, target string) error {
					cloneCalls++
					if test.cloneFailure && cloneCalls == 1 {
						return &runnerCheckoutError{message: "Cannot clone " + url, fix: "gh auth login"}
					}
					if err := os.CopyFS(target, os.DirFS(source)); err != nil {
						return err
					}
					runGit := func(args ...string) error {
						cmd := exec.CommandContext(ctx, "git")
						cmd.Dir = target
						cmd.Args = append(cmd.Args, args...)
						output, err := cmd.CombinedOutput()
						if err != nil {
							return fmt.Errorf("prepare fixture repository: %w: %s", err, output)
						}
						return nil
					}
					if err := runGit("remote", "set-url", "origin", url); err != nil {
						return err
					}
					if err := runGit("config", "url."+selected.Workdir+".insteadOf", url); err != nil {
						return err
					}
					if err := runGit("config", "uploadpack.hideRefs", "refs/remotes"); err != nil {
						return err
					}
					workflow := "---\ntracker:\n  kind: hub_native\n  repository: example-org/later\nhooks:\n  runner_setup: setup.sh\n  shell: sh\n---\nRun work.\n"
					if err := os.WriteFile(filepath.Join(target, "WORKFLOW.md"), []byte(workflow), 0600); err != nil {
						return err
					}
					script := "printf 'setup\\n' >> " + tracePath + "\n"
					if test.setupFailure {
						rest := strings.Join([]string{
							"      \"session=cli-tuple-trunc-9\"",
							"    ]",
							"  ]",
							"}",
							"{\n  \"password\":\n    \"cli-pw-nl-9\"\n}",
							"password: |\n  cli-yml-pw-9",
							"password: # configured by CI\n  cli-yml-cmt-9",
							"password: cli-yml-word1 cli-yml-word2 cli-yml-word3",
							"API_KEY=secret-cli-value",
							`{"headers":{"Cookie":"session=cli-cookie-9"}}`,
							"{\n  \"headers\": {\n    \"Cookie\": [\n      \"session=cli-ml-cookie-9\"\n    ]\n  }\n}",
							`{"headers":[{"name":"Cookie","value":"session=cli-nv-cookie-9"}]}`,
							"{\n  \"headers\": [\n    {\n      \"name\": \"Cookie\",\n      \"value\":\n        \"session=cli-nv-nl-cookie-9\"\n    }\n  ]\n}",
						}, "\n") + "\n"
						tailErr := "MODULE_NOT_FOUND: missing helper\n"
						tailPadLen := 1500 - 305 - len(tailErr)
						tailPad := strings.Repeat("pad ", (tailPadLen-1)/4)
						tailPad += strings.Repeat(" ", tailPadLen-1-len(tailPad)) + "\n"
						payload := strings.Repeat("p", 200) + "\n{\n  \"headers\": [\n    [\n      \"Cookie\",\n" + rest + tailPad + tailErr
						if err := os.WriteFile(filepath.Join(target, "setup-stderr.txt"), []byte(payload), 0600); err != nil {
							return err
						}
						if err := runGit("add", "setup-stderr.txt"); err != nil {
							return err
						}
						script = "cat setup-stderr.txt >&2\nexit 7\n"
					}
					if err := os.WriteFile(filepath.Join(target, "setup.sh"), []byte(script), 0600); err != nil {
						return err
					}
					if err := runGit("add", "WORKFLOW.md", "setup.sh"); err != nil {
						return err
					}
					if err := runGit("-c", "user.name=Detent Test", "-c", "user.email=detent@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "setup definition"); err != nil {
						return err
					}
					if test.missing {
						if err := runGit("rm", "WORKFLOW.md"); err != nil {
							return err
						}
						if err := runGit("-c", "user.name=Detent Test", "-c", "user.email=detent@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "missing definition"); err != nil {
							return err
						}
					}
					return runGit("update-ref", "refs/remotes/origin/HEAD", "HEAD")
				})
			}
			scheduler, err := hubclient.NewScheduler(client, hubclient.SchedulerConfig{OrganizationID: "org_example", NativeProjects: map[string]tracker.ProjectID{"orders": "prj_orders"}, Machine: hubclient.Machine{ID: "host", Hostname: "host", Capacity: 2, Version: "test"}, HeartbeatInterval: time.Second, LeaseTTL: time.Minute})
			if err != nil {
				t.Fatal(err)
			}
			if declared := p.runnerSetupDeclared(t.Context(), "prj_later"); declared != nil {
				t.Fatalf("unassigned checkout declared setup: %v", declared)
			}
			hub.projects["prj_later"] = "Later"
			hub.repositories["prj_later"] = "example-org/later"
			identity := hub.identity.Load().(runnerauth.Identity)
			identity.ProjectIDs = append(identity.ProjectIDs, "prj_later")
			hub.identity.Store(identity)
			if test.unbound {
				delete(hub.repositories, "prj_later")
				delete(hub.cloneURLs, "prj_later")
				for range 2 {
					p.lastRefresh = time.Time{}
					if err := refreshRunnerProjects(t, p, scheduler); err != nil {
						t.Fatal(err)
					}
					if cloneCalls != 0 || slices.ContainsFunc(applied.Projects, func(selected globalconfig.Project) bool { return selected.ID == "prj_later" }) {
						t.Fatal("unbound project entered checkout or startup")
					}
				}
				hub.repositories["prj_later"] = "example-org/later"
				hub.cloneURLs["prj_later"] = "https://github.com/example-org/later.git"
				p.lastRefresh = time.Time{}
			}
			if test.incremental {
				if err := p.refresh(t.Context(), scheduler); err != nil {
					t.Fatal(err)
				}
				select {
				case <-doctorStarted:
				case <-t.Context().Done():
					t.Fatal(t.Context().Err())
				}
				p.lastRefresh = time.Time{}
				if err := p.refresh(t.Context(), scheduler); err != nil {
					t.Fatal(err)
				}
				checks := p.checks["prj_later"]
				if checks.Checkout != "passed" || checks.Configuration != "passed" || checks.Doctor != "running" || checks.Provider != "pending" {
					t.Fatalf("incremental checks unavailable: %+v", checks)
				}
				if err := scheduler.Heartbeat(t.Context()); err != nil {
					t.Fatal(err)
				}
				report, ok := hub.localChecks.Load(tracker.ProjectID("prj_later"))
				if !ok || report.(runnerauth.LocalChecks).Doctor != "running" {
					t.Fatalf("incremental heartbeat missing: %+v", report)
				}
				close(releaseDoctor)
			}
			if err := refreshRunnerProjects(t, p, scheduler); err != nil {
				t.Fatal(err)
			}
			if p.checks["orders"].Setup != "passed" {
				t.Fatalf("ready project blocked: %+v", p.checks)
			}
			if test.missing {
				checks := p.checks["prj_later"]
				if checks.Checkout != "passed" || checks.Configuration != "missing" || checks.Doctor != "pending" || checks.Provider != "pending" {
					t.Fatalf("missing configuration: %+v", checks)
				}
				if problems := p.reportedProblems(); checks.Setup != "failed" || len(problems) != 1 || problems[0].ErrorOutput == "" {
					t.Fatalf("initial workflow load error was lost: checks=%+v problems=%+v", checks, problems)
				}
				if test.generate {
					hub.setupProgress.Store(onboarding.Progress{Revision: 1, Repository: "generate"})
				} else {
					for file, content := range map[string]string{"detent.yaml": "schema: 1\ntracker:\n  kind: hub_native\n  repository: example-org/later\n", "WORKFLOW.md": "Work the assigned issue.\n"} {
						if err := os.WriteFile(filepath.Join(workspaceRoot, "prj_later", file), []byte(content), 0600); err != nil {
							t.Fatal(err)
						}
					}
					later := filepath.Join(workspaceRoot, "prj_later")
					runDoctorWorkflowSourceGit(t, later, "add", "detent.yaml", "WORKFLOW.md")
					runDoctorWorkflowSourceGit(t, later, "-c", "user.name=Detent Test", "-c", "user.email=detent@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "add definition")
					runDoctorWorkflowSourceGit(t, later, "update-ref", "refs/remotes/origin/HEAD", "HEAD")
				}
				p.lastRefresh = time.Time{}
				if err := refreshRunnerProjects(t, p, scheduler); err != nil {
					t.Fatal(err)
				}
				if !p.checks["prj_later"].Passed() {
					t.Fatalf("configuration did not recover: %+v", p.checks["prj_later"])
				}
				if cloneCalls != 1 {
					t.Fatalf("existing checkout was cloned %d times", cloneCalls)
				}
				raw, err := os.ReadFile(filepath.Join(workspaceRoot, "prj_later", "WORKFLOW.md"))
				if err != nil || len(raw) == 0 {
					t.Fatalf("workflow missing: %s %v", raw, err)
				}
				return
			}
			failed := test.cloneFailure || test.setupFailure
			if (p.checks["prj_later"].Setup == "failed") != failed {
				t.Fatalf("new project setup: %+v", p.checks)
			}
			if test.cloneFailure && p.checks["prj_later"].CheckoutFix != "gh auth login" {
				t.Fatalf("missing authentication command: %+v", p.checks["prj_later"])
			}
			if test.setupFailure {
				problems := p.reportedProblems()
				if len(problems) != 1 || !strings.Contains(problems[0].ErrorOutput, "MODULE_NOT_FOUND") || !strings.Contains(problems[0].ErrorOutput, "[output truncated]") || strings.Contains(problems[0].ErrorOutput, "secret-cli-value") || strings.Contains(problems[0].ErrorOutput, "cli-cookie-9") || strings.Contains(problems[0].ErrorOutput, "cli-ml-cookie-9") || strings.Contains(problems[0].ErrorOutput, "cli-nv-cookie-9") || strings.Contains(problems[0].ErrorOutput, "cli-nv-nl-cookie-9") || strings.Contains(problems[0].ErrorOutput, "cli-pw-nl-9") || strings.Contains(problems[0].ErrorOutput, "cli-yml-pw-9") || strings.Contains(problems[0].ErrorOutput, "cli-yml-cmt-9") || strings.Contains(problems[0].ErrorOutput, "cli-yml-word1") || strings.Contains(problems[0].ErrorOutput, "cli-yml-word2") || strings.Contains(problems[0].ErrorOutput, "cli-yml-word3") || strings.Contains(problems[0].ErrorOutput, "cli-tuple-trunc-9") {
					t.Fatalf("setup failure problem diagnostics = %+v", problems)
				}
			}
			if !failed && !p.checks["prj_later"].Passed() {
				t.Fatalf("newly routed project checks did not pass: %+v", p.checks["prj_later"])
			}
			if _, ok := scheduler.ConnectorForProject("prj_later"); !ok {
				t.Fatal("new project was not assigned to scheduler")
			}
			later := filepath.Join(workspaceRoot, "prj_later")
			if test.setupFailure {
				if err := os.WriteFile(filepath.Join(later, "setup.sh"), []byte("printf 'setup\\n' >> "+tracePath+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
				runDoctorWorkflowSourceGit(t, later, "add", "setup.sh")
				runDoctorWorkflowSourceGit(t, later, "-c", "user.name=Detent Test", "-c", "user.email=detent@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "repair setup")
			}
			for range 2 {
				p.lastRefresh = time.Time{}
				if err := refreshRunnerProjects(t, p, scheduler); err != nil {
					t.Fatal(err)
				}
			}
			wantClones := 1
			if test.cloneFailure {
				wantClones = 2
			}
			if cloneCalls != wantClones || p.checks["prj_later"].Setup != "passed" || p.checks["prj_later"].CheckoutMessage != "" || applied.Client.NativeProjects["prj_later"] != "prj_later" {
				t.Fatalf("resume: clones %d, checks %+v, configuration %+v", cloneCalls, p.checks, applied.Client.NativeProjects)
			}
			trace, err := os.ReadFile(tracePath)
			if err != nil || strings.Count(string(trace), "\n") != 1 {
				t.Fatalf("hook did not run exactly once: %q %v", trace, err)
			}
			if declared := p.runnerSetupDeclared(t.Context(), "prj_later"); declared == nil || !*declared {
				t.Fatalf("assigned checkout setup declaration = %v", declared)
			}
			workflowPath := filepath.Join(later, "WORKFLOW.md")
			workflow, err := os.ReadFile(workflowPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(workflowPath, []byte(strings.Replace(string(workflow), "  runner_setup: setup.sh\n", "", 1)), 0600); err != nil {
				t.Fatal(err)
			}
			runDoctorWorkflowSourceGit(t, later, "add", "WORKFLOW.md")
			runDoctorWorkflowSourceGit(t, later, "-c", "user.name=Detent Test", "-c", "user.email=detent@example.com", "-c", "commit.gpgsign=false", "commit", "-m", "remove setup declaration")
			if declared := p.runnerSetupDeclared(t.Context(), "prj_later"); declared == nil || *declared {
				t.Fatalf("removed setup declaration = %v", declared)
			}
			saved, err := readRunnerSetupConfig(configPath)
			if err != nil || len(saved.Projects) != 0 {
				t.Fatalf("operator config was rewritten: %+v %v", saved, err)
			}
		})
	}
}
