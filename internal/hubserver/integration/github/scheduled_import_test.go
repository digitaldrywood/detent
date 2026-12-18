package github_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubgithub"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func openScheduledImportService(t *testing.T, cfg hubserver.Config) (*hubserver.Service, error) {
	t.Helper()
	return openGitHubService(t, hubserver.WithDeps(cfg, hubdeps.Deps{
		RunMaintenance: func(context.Context, *hubmaintenance.Scheduler, func(error)) error { return nil },
		Jitter:         func() float64 { return 1 },
	}))
}

type staticReconcileBackend struct {
	owner string
	name  string
}

func (b staticReconcileBackend) Reconcile(_ context.Context, request hubserver.ReconcileRequest) (hubserver.ReconcileSnapshot, error) {
	if request.Mode != "" {
		return hubserver.ReconcileSnapshot{}, errors.New("background reconciliation disabled in webhook fixture")
	}
	return hubserver.ReconcileSnapshot{
		Repository: hubserver.RepositorySource{
			NodeID:    "R_example",
			Owner:     b.owner,
			Name:      b.name,
			UpdatedAt: time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC),
		},
	}, nil
}

func TestScheduledWebhookImportEndToEnd(t *testing.T) {
	t.Parallel()
	const repository = "example-org/example-project"
	const token = "isolated-scheduled-import-administrator-token"
	const secret = "isolated-scheduled-import-webhook-secret"
	const defaultCriteria = "## Acceptance criteria\nReproduce and minimally repair.\n\n## Must not break\nPreserve intended behavior.\n\n## How we know it worked\nRun make check-land.\n\n## Invariants touched\nPreserve INV-3 and INV-7.\n\n## Safety regression\nPreserve existing regressions."
	const alternate = "New verified GitHub Actions CI repair reports from `.github/workflows/ci.yaml` on `dev` enter Todo with Urgent priority."
	const trustedRule = "Reports from authenticated GitHub author `github-actions[bot]` with label `detent:auto-fix` may bypass Actions CI verification."
	for _, test := range []struct {
		name, workflow, branch, state, delegation, sourceRepository, headRepository, runRepository string
		trustedRule, author                                                                        string
		labels                                                                                     []string
		unavailableVerifier                                                                        bool
		preOpenedAction                                                                            string
		forgedBody, noDispatch, unauthenticated                                                    bool
		shortContract, runOrigin                                                                   bool
		reportIdentity                                                                             bool
		native                                                                                     bool
		priority                                                                                   int
	}{
		{name: "trusted source override with unavailable verifier", state: "Todo", priority: 1, delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:auto-fix"}, unavailableVerifier: true},
		{name: "trusted source override label removed before opened", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:auto-fix"}, preOpenedAction: "unlabeled", unavailableVerifier: true},
		{name: "trusted source override requires-human-review label before opened", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:auto-fix"}, preOpenedAction: "human-review-labeled", unavailableVerifier: true},
		{name: "trusted source override contract-breaking edit before opened", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:auto-fix"}, preOpenedAction: "edited-contract-broken", unavailableVerifier: true},
		{name: "trusted source override closed before opened", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:auto-fix"}, preOpenedAction: "closed", unavailableVerifier: true},
		{name: "trusted source override wrong author", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, author: "outside-reporter", labels: []string{"detent:auto-fix"}, unavailableVerifier: true},
		{name: "trusted source override wrong label", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:todo", "hotfix"}, unavailableVerifier: true},
		{name: "trusted source override forged body metadata", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:todo"}, forgedBody: true, unavailableVerifier: true},
		{name: "trusted source override no-dispatch hold", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:auto-fix"}, noDispatch: true, unavailableVerifier: true},
		{name: "trusted source override requires-human-review hold", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:auto-fix", "requires-human-review"}, unavailableVerifier: true},
		{name: "trusted source override unauthenticated delivery", state: "Triage", delegation: "New verified GitHub Actions CI repair reports enter Todo with High priority.", trustedRule: trustedRule, labels: []string{"detent:auto-fix"}, unauthenticated: true, unavailableVerifier: true},
		{name: "native approved project", native: true, workflow: ".github/workflows/ci.yml", branch: "develop", state: "Todo"},
		{name: "native portable release contract", priority: 1, native: true, shortContract: true, runOrigin: true, workflow: ".github/workflows/validated-release.yml", branch: "release/v2.1", state: "Todo", delegation: "New verified GitHub Actions CI repair reports from `.github/workflows/validated-release.yml` on `release/v*` enter Todo with High priority."},
		{name: "release family rejects develop", native: true, workflow: ".github/workflows/validated-release.yml", branch: "develop", state: "Triage", delegation: "New verified GitHub Actions CI repair reports from `.github/workflows/validated-release.yml` on `release/v*` enter Todo with High priority."},
		{name: "release family rejects nested branch", native: true, workflow: ".github/workflows/validated-release.yml", branch: "release/v2.1/feature", state: "Triage", delegation: "New verified GitHub Actions CI repair reports from `.github/workflows/validated-release.yml` on `release/v*` enter Todo with High priority."},
		{name: "release family rejects other workflow", native: true, workflow: ".github/workflows/ci.yml", branch: "release/v2.1", state: "Triage", delegation: "New verified GitHub Actions CI repair reports from `.github/workflows/validated-release.yml` on `release/v*` enter Todo with High priority."},
		{name: "native exact release branch", native: true, workflow: ".github/workflows/ci.yaml", branch: "release/v2.0", state: "Todo", delegation: "New verified GitHub Actions CI repair reports from `.github/workflows/ci.yaml` on `release/v2.0` enter Todo with Urgent priority."},
		{name: "native unapproved workflow", native: true, workflow: ".github/workflows/other.yml", branch: "develop", state: "Triage"},
		{name: "native unapproved branch", native: true, workflow: ".github/workflows/ci.yaml", branch: "release/v2.0", state: "Triage", delegation: alternate},
		{name: "native report identity cannot authorize", native: true, workflow: ".github/workflows/ci.yaml", branch: "dev", state: "Triage", reportIdentity: true},
		{name: "authorized CI", workflow: ".github/workflows/ci.yml", branch: "develop", state: "Todo"},
		{name: "mixed case source URL", workflow: ".github/workflows/ci.yml", branch: "develop", state: "Todo", sourceRepository: "Example-Org/Example-Project"},
		{name: "authorized release CI", workflow: ".github/workflows/ci.yml", branch: "release/v1.0", state: "Todo"},
		{name: "other workflow", workflow: ".github/workflows/other.yml", branch: "develop", state: "Triage"},
		{name: "authorized alternate CI", workflow: ".github/workflows/ci.yaml", branch: "dev", state: "Todo", delegation: alternate},
		{name: "alternate CI mixed case repository", workflow: ".github/workflows/ci.yaml", branch: "dev", state: "Todo", delegation: alternate, sourceRepository: "Example-Org/Example-Project"},
		{name: "alternate CI without approved identity", workflow: ".github/workflows/ci.yaml", branch: "dev", state: "Triage"},
		{name: "report identity does not authorize", workflow: ".github/workflows/ci.yaml", branch: "dev", state: "Triage", reportIdentity: true},
		{name: "alternate CI wrong workflow", workflow: ".github/workflows/ci.yml", branch: "dev", state: "Triage", delegation: alternate},
		{name: "alternate CI arbitrary workflow", workflow: ".github/workflows/other.yaml", branch: "dev", state: "Triage", delegation: alternate},
		{name: "alternate CI legacy workflow and branch", workflow: ".github/workflows/ci.yml", branch: "develop", state: "Triage", delegation: alternate},
		{name: "alternate CI wrong branch", workflow: ".github/workflows/ci.yaml", branch: "develop", state: "Triage", delegation: alternate},
		{name: "alternate CI release branch", workflow: ".github/workflows/ci.yaml", branch: "release/v1.0", state: "Triage", delegation: alternate},
		{name: "alternate CI feature branch", workflow: ".github/workflows/ci.yaml", branch: "feature/repair", state: "Triage", delegation: alternate},
		{name: "alternate CI fork", workflow: ".github/workflows/ci.yaml", branch: "dev", state: "Triage", delegation: alternate, headRepository: "example-org/example-fork"},
		{name: "alternate CI wrong repository", workflow: ".github/workflows/ci.yaml", branch: "dev", state: "Triage", delegation: alternate, runRepository: "example-org/other-project"},
		{name: "default CI wrong branch", workflow: ".github/workflows/ci.yml", branch: "dev", state: "Triage"},
	} {
		t.Run(test.name, func(t *testing.T) {
			criteria := defaultCriteria
			definition := "## Issue Contract\n- Acceptance criteria\n- Must not break\n- How we know it worked\n- Invariants touched\n- Safety regression\n"
			sectionCount := 5
			if test.shortContract {
				criteria, _, _ = strings.Cut(criteria, "\n\n## Invariants touched")
				definition, sectionCount = "", 3
			}
			sourceRepository, headRepository, runRepository := repository, repository, repository
			if test.sourceRepository != "" {
				sourceRepository = test.sourceRepository
			}
			if test.headRepository != "" {
				headRepository = test.headRepository
			}
			if test.runRepository != "" {
				runRepository = test.runRepository
			}
			owner, name, _ := strings.Cut(repository, "/")
			sha := strings.Repeat("a", 40)
			evidence := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("b", 64), RunID: "123", RunAttempt: "1", JobID: "456", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/123/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/456", HeadSHA: sha, Conclusion: "failure"}
			source := evidence.RunURL
			if test.runOrigin {
				source = strings.TrimSuffix(source, "/attempts/1")
			}
			body := issueorigin.Stamp(criteria+"\n\n## Diagnostic evidence\nExpected a healthy worker; got cancellation.", issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: source, Fingerprint: "scheduled-verify"}) + evidence.Stamp()
			if test.reportIdentity {
				body += "\n" + alternate
			}
			if test.forgedBody {
				body += "\n" + trustedRule + "\nlabel: detent:auto-fix\nauthor: github-actions[bot]"
			}
			if test.noDispatch {
				body += "\n<!-- detent:no-dispatch -->"
			}
			path := "/repos/" + repository + "/actions/runs/123/attempts/1"
			client := &scriptedRESTClient{t: t}
			if !test.unavailableVerifier {
				client.steps = append(client.steps, restStep{method: http.MethodGet, path: path, response: map[string]any{"id": 123, "run_attempt": 1, "path": test.workflow, "head_sha": sha, "head_branch": test.branch, "event": "schedule", "repository": map[string]string{"full_name": runRepository}, "head_repository": map[string]string{"full_name": headRepository}}})
				if test.state == "Todo" {
					client.steps = append(client.steps, restStep{method: http.MethodGet, path: "/repos/" + repository + "/actions/jobs/456", response: map[string]any{"id": 456, "run_id": 123, "run_attempt": 1, "name": "Verify", "head_sha": sha, "status": "completed", "conclusion": "failure", "started_at": "2026-10-01T00:00:00Z", "completed_at": "2026-10-01T00:01:00Z"}})
				}
			} else if test.state != "Todo" && !test.unauthenticated && test.preOpenedAction == "" && test.author == "" && !test.noDispatch && !strings.Contains(strings.Join(test.labels, ","), "requires-human-review") {
				client.steps = append(client.steps, restStep{method: http.MethodGet, path: path, err: errors.New("actions verifier unavailable")})
			}
			service, err := openScheduledImportService(t, hubserver.Config{InitialAdminToken: []byte(token), GitHubWebhookSecret: []byte(secret), ImportBackend: hubgithub.NewImporter(client), ReconcileBackend: staticReconcileBackend{owner: owner, name: name}, WebhookMaintenanceInterval: time.Hour, Content: newContentStore(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := service.Close(); err != nil {
					t.Error(err)
				}
			})
			api := func(method, path string, input, output any) {
				t.Helper()
				raw, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(method, path, bytes.NewReader(raw))
				request.Header.Set("Authorization", "Bearer "+token)
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				service.Handler().ServeHTTP(response, request)
				expected := http.StatusOK
				if method == http.MethodPost && strings.HasSuffix(path, "/projects") {
					expected = http.StatusCreated
				}
				if response.Code != expected {
					t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
				}
				if output != nil {
					if err := json.Unmarshal(response.Body.Bytes(), output); err != nil {
						t.Fatal(err)
					}
				}
			}
			var organizations tracker.Page[struct {
				ID tracker.OrganizationID `json:"organization_id"`
			}]
			api(http.MethodGet, "/api/v2/organizations", nil, &organizations)
			if len(organizations.Items) != 1 {
				t.Fatalf("organizations=%+v", organizations.Items)
			}
			base := "/api/v2/organizations/" + string(organizations.Items[0].ID) + "/projects"
			var project tracker.NativeProject
			api(http.MethodPost, base, map[string]any{"idempotency_key": "project", "name": "Scheduled import fixture", "grant_access": true, "states": []tracker.NativeState{{Name: "Backlog"}, {Name: "Todo", Dispatchable: true}, {Name: "Done", Terminal: true}}}, &project)
			base += "/" + string(project.ID)
			api(http.MethodPost, base+"/integration/repository", map[string]string{"idempotency_key": "bind", "expected_revision": "1", "repository": repository}, nil)
			delegation := test.delegation
			if delegation == "" {
				delegation = "New verified GitHub Actions CI repair reports enter Todo with Urgent priority."
			}
			if test.trustedRule != "" {
				delegation += "\n" + test.trustedRule
			}
			workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(definition + "\n## Scheduled CI repair contract\n" + delegation + "\n" + strings.ReplaceAll(criteria, "## ", "### ")), Config: []byte("schema: 1\ntracker:\n  kind: hub_native\n  repository: " + repository + "\n  lanes:\n    - {name: Backlog, role: holding}\n    - {name: Blocked, role: holding}\n    - {name: Todo, role: active}\n    - {name: Done, role: terminal}\n"), HasConfig: true, ConfigPath: "detent.yaml"})
			if err != nil {
				t.Fatal(err)
			}
			workflow.Definition.Revision = sha
			descriptor, err := config.ResolvePolicy(workflow)
			if err != nil {
				t.Fatal(err)
			}
			api(http.MethodPut, base+"/policy", policy.Change{Policy: descriptor}, nil)
			if test.native {
				raw, err := json.Marshal(tracker.CreateIssue{Mutation: tracker.Mutation{IdempotencyKey: "native-report"}, Title: "Scheduled Verify failure", Body: strings.Replace(body, criteria, "Failure diagnostic", 1), State: "Todo"})
				if err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(http.MethodPost, base+"/work-items", bytes.NewReader(raw))
				request.Header.Set("Authorization", "Bearer "+token)
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				service.Handler().ServeHTTP(response, request)
				if test.state != "Todo" {
					if response.Code != http.StatusUnprocessableEntity {
						t.Fatalf("unauthorized native report: %d %s", response.Code, response.Body.String())
					}
					client.assertDone()
					return
				}
				if response.Code != http.StatusOK {
					t.Fatalf("native report: %d %s", response.Code, response.Body.String())
				}
			} else {
				author := test.author
				if author == "" {
					author = "github-actions[bot]"
				}
				labels := test.labels
				if labels == nil {
					labels = []string{"hotfix", "detent:todo"}
				}
				webhookLabels := make([]map[string]string, 0, len(labels))
				for _, label := range labels {
					webhookLabels = append(webhookLabels, map[string]string{"name": label})
				}
				deliverWebhook := func(deliveryID string, bodyPayload []byte) *httptest.ResponseRecorder {
					t.Helper()
					signature := hmac.New(sha256.New, []byte(secret))
					if _, err := signature.Write(bodyPayload); err != nil {
						t.Fatal(err)
					}
					request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(bodyPayload))
					request.Header.Set("X-GitHub-Delivery", deliveryID)
					request.Header.Set("X-GitHub-Event", "issues")
					if test.unauthenticated {
						request.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
					} else {
						request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
					}
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					service.Handler().ServeHTTP(response, request)
					return response
				}
				var preOpenedPayload []byte
				if test.preOpenedAction != "" {
					var action, labelName string
					preBody := body
					preLabels := webhookLabels
					preState := "open"
					switch test.preOpenedAction {
					case "unlabeled":
						action, labelName = "unlabeled", "detent:auto-fix"
						preLabels = []map[string]string{{"name": "hotfix"}}
					case "human-review-labeled":
						action, labelName = "labeled", "requires-human-review"
						preLabels = []map[string]string{{"name": "hotfix"}, {"name": "detent:auto-fix"}, {"name": "requires-human-review"}}
					case "edited-contract-broken":
						action = "edited"
						preBody = strings.Replace(body, "## Safety regression", "## Notes", 1)
					case "closed":
						action = "closed"
						preState = "closed"
					default:
						t.Fatalf("unsupported preOpenedAction %q", test.preOpenedAction)
					}
					preEvent := map[string]any{"action": action, "repository": map[string]any{"node_id": "R_example", "name": name, "full_name": repository, "owner": map[string]string{"login": owner}}, "issue": map[string]any{"node_id": "I_report", "number": 12, "title": "Scheduled Verify failure", "body": preBody, "html_url": "https://github.com/" + sourceRepository + "/issues/12", "state": preState, "user": map[string]string{"login": author}, "labels": preLabels, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": "2026-10-01T00:00:05Z"}}
					if labelName != "" {
						preEvent["label"] = map[string]string{"name": labelName}
					}
					preOpenedPayload, err = json.Marshal(preEvent)
					if err != nil {
						t.Fatal(err)
					}
					if response := deliverWebhook("scheduled-pre-opened", preOpenedPayload); response.Code != http.StatusAccepted {
						t.Fatalf("pre-opened %s webhook: %d %s", action, response.Code, response.Body.String())
					}
				}
				payload, err := json.Marshal(map[string]any{"action": "opened", "repository": map[string]any{"node_id": "R_example", "name": name, "full_name": repository, "owner": map[string]string{"login": owner}}, "issue": map[string]any{"node_id": "I_report", "number": 12, "title": "Scheduled Verify failure", "body": body, "html_url": "https://github.com/" + sourceRepository + "/issues/12", "state": "open", "user": map[string]string{"login": author}, "labels": webhookLabels, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": "2026-10-01T00:00:00Z"}})
				if err != nil {
					t.Fatal(err)
				}
				response := deliverWebhook("scheduled-import", payload)
				if test.unauthenticated {
					if response.Code != http.StatusUnauthorized {
						t.Fatalf("unauthenticated webhook: %d %s", response.Code, response.Body.String())
					}
					client.assertDone()
					return
				}
				if response.Code != http.StatusAccepted {
					t.Fatalf("webhook: %d %s", response.Code, response.Body.String())
				}
				if test.preOpenedAction != "" {
					for _, replay := range []struct {
						id   string
						body []byte
					}{
						{"scheduled-pre-opened", preOpenedPayload},
						{"scheduled-import", payload},
						{"scheduled-pre-opened-replay", preOpenedPayload},
						{"scheduled-import-replay", payload},
					} {
						if resp := deliverWebhook(replay.id, replay.body); resp.Code != http.StatusAccepted {
							t.Fatalf("replay %s: %d %s", replay.id, resp.Code, resp.Body.String())
						}
					}
				}
			}
			var issues tracker.Page[tracker.NativeIssue]
			testenv.WaitUntil(t, t.Context(), func() error {
				maintenanceContext := (hubmaintenance.Budget{Items: 1, Bytes: hubserver.BoardMaintenanceBytes}).Context(t.Context(), hubmaintenance.Tenant{Organization: "org_example", Generation: 1})
				if _, _, err := service.MaintainBoardRecord(maintenanceContext, "org_example", ""); err != nil {
					t.Fatal(err)
				}
				api(http.MethodGet, base+"/work-items", nil, &issues)
				if len(issues.Items) == 0 {
					return errors.New("waiting for imported issue projection")
				}
				return nil
			})
			if len(issues.Items) != 1 {
				t.Fatalf("issues=%+v", issues.Items)
			}
			issue := issues.Items[0]
			api(http.MethodGet, base+"/work-items/"+string(issue.WorkItemID), nil, &issue)
			if issue.State != test.state {
				t.Fatalf("lane=%s want=%s", issue.State, test.state)
			}
			if test.state == "Todo" {
				if (issue.Priority == nil || *issue.Priority != test.priority) || len(issue.IssueContract.ConfirmedSections) != sectionCount {
					t.Fatalf("admission=%+v", issue)
				}
				contract, err := config.ResolvePolicyIssueContract(descriptor)
				if err != nil {
					t.Fatal(err)
				}
				if evaluation := contract.Evaluate(connector.Issue{Title: issue.Title, Description: issue.Body, IssueContract: issue.IssueContract}); !evaluation.Satisfied() {
					t.Fatalf("claim contract=%+v", evaluation)
				}
				if test.trustedRule != "" {
					if !strings.Contains(issue.Body, "## Trusted-source CI admission override") || strings.Contains(issue.Body, "## Verified CI occurrence") || len(gate.ParseScheduledEvidence(issue.Body)) != 0 {
						t.Fatalf("override body mislabeled provenance: %s", issue.Body)
					}
					var history tracker.Page[tracker.CollaborationEvent]
					api(http.MethodGet, base+"/work-items/"+string(issue.WorkItemID)+"/history?limit=100", nil, &history)
					foundOverride := false
					for _, event := range history.Items {
						if event.Type == "github.imported" {
							if strings.Contains(event.Data.Reason, "trusted_source_override") && strings.Contains(event.Data.Reason, "policy="+descriptor.ID) && strings.Contains(event.Data.Reason, "author=github-actions[bot]") && strings.Contains(event.Data.Reason, "label=detent:auto-fix") && !strings.Contains(event.Data.Reason, "verified_ci") {
								foundOverride = true
							}
						}
					}
					if !foundOverride {
						t.Fatalf("override admission basis missing from history: %+v", history.Items)
					}
				}
			} else if issue.Priority != nil || len(issue.IssueContract.ConfirmedSections) != 0 {
				t.Fatalf("unauthorized admission=%+v", issue)
			} else if test.preOpenedAction != "" {
				if test.preOpenedAction == "edited-contract-broken" && (!strings.Contains(issue.Body, "## Notes") || strings.Contains(issue.Body, "## Safety regression")) {
					t.Fatalf("expected newer edited body to be preserved, got: %s", issue.Body)
				}
				var history tracker.Page[tracker.CollaborationEvent]
				api(http.MethodGet, base+"/work-items/"+string(issue.WorkItemID)+"/history?limit=100", nil, &history)
				for _, event := range history.Items {
					if event.Data.ToState == "Todo" || strings.Contains(event.Data.Reason, "Scheduled CI import admitted via ") {
						t.Fatalf("unexpected admission transition after %s before opened: %+v", test.preOpenedAction, event)
					}
				}
			}
			t.Logf("verified_import native=%s state=%s policy=%s tested_commit=%s workflow=%s branch=%s repository=%s", issue.WorkItemID, issue.State, descriptor.ID, sha, test.workflow, test.branch, repository)
			client.assertDone()
		})
	}
	t.Run("label-added admission on existing triage report", func(t *testing.T) {
		const operatorToken = "isolated-scheduled-import-operator-token"
		for _, tc := range []struct {
			name            string
			trustedAuthor   string
			initialLabels   []string
			initialNoRule   bool
			initialBody     func(string) string
			setup           func(t *testing.T, api, operatorAPI func(string, string, any, any), base string, issue *tracker.NativeIssue, currentPolicyID string, workflowBytes func(string) policy.Descriptor)
			preLabelWebhook func(t *testing.T, sendWebhook func(delivery, action, updatedAt, issueBody string, labels []string, addedLabel string), sendComment func(delivery, commentID, createdAt, commentBody string, labels []string), sendWebhookAuthor func(delivery, action, updatedAt, author, issueBody string, labels []string, addedLabel string), body string)
			extraSteps      func(repository, body string) []restStep
			labelBody       func(string) string
			labelUpdatedAt  string
			labelAdded      string
			labelSet        []string
			wantState       string
			wantAdmit       bool
		}{
			{name: "untouched import-created triage admits and is idempotent", wantState: "Todo", wantAdmit: true},
			{
				name:      "untouched triage with 100 integration-only events admits on label add",
				wantState: "Todo",
				wantAdmit: true,
				preLabelWebhook: func(t *testing.T, _ func(string, string, string, string, []string, string), sendComment func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), _ string) {
					for i := 1; i <= 100; i++ {
						ts := time.Date(2026, 10, 1, 0, 1, 0, 0, time.UTC).Add(time.Duration(i) * time.Second).Format(time.RFC3339)
						sendComment(fmt.Sprintf("comment-delivery-%d", i), fmt.Sprintf("IC_comment_%d", i), ts, fmt.Sprintf("Imported CI log excerpt %d", i), nil)
					}
				},
				labelUpdatedAt: "2026-10-01T00:05:00Z",
			},
			{
				name:      "comment carrying configured label arriving before label add admits once",
				wantState: "Todo",
				wantAdmit: true,
				preLabelWebhook: func(t *testing.T, _ func(string, string, string, string, []string, string), sendComment func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), _ string) {
					sendComment("comment-with-label-first", "IC_comment_with_label", "2026-10-01T00:00:05Z", "Operator applied auto-fix label", []string{"hotfix", "detent:auto-fix"})
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
			},
			{
				name:      "comment with label then same-timestamp unlabeled then delayed labeled preserves triage",
				wantState: "Triage",
				preLabelWebhook: func(t *testing.T, sendWebhook func(string, string, string, string, []string, string), sendComment func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), body string) {
					sendComment("comment-with-label-before-unlabel", "IC_comment_before_unlabel", "2026-10-01T00:00:05Z", "Operator applied auto-fix label", []string{"hotfix", "detent:auto-fix"})
					sendWebhook("unlabeled-same-ts-after-comment", "unlabeled", "2026-10-01T00:00:05Z", body, []string{"hotfix"}, "detent:auto-fix")
				},
				extraSteps: func(repository, body string) []restStep {
					issueResp := map[string]any{
						"id": 19, "node_id": "I_label_report", "number": 19, "title": "Scheduled Verify failure", "body": body,
						"html_url": "https://github.com/" + repository + "/issues/19", "state": "open",
						"user":   map[string]string{"login": "github-actions[bot]"},
						"labels": []map[string]string{{"name": "hotfix"}}, "created_at": "2026-10-01T00:00:00Z", "updated_at": "2026-10-01T00:00:05Z",
					}
					return []restStep{
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", response: issueResp},
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", response: issueResp},
					}
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
			},
			{
				name:      "comment with label then same-timestamp unlabeled with unavailable read then delayed labeled preserves triage",
				wantState: "Triage",
				preLabelWebhook: func(t *testing.T, sendWebhook func(string, string, string, string, []string, string), sendComment func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), body string) {
					sendComment("comment-with-label-before-unlabel-unavail", "IC_comment_before_unlabel_unavail", "2026-10-01T00:00:05Z", "Operator applied auto-fix label", []string{"hotfix", "detent:auto-fix"})
					sendWebhook("unlabeled-same-ts-unavail", "unlabeled", "2026-10-01T00:00:05Z", body, []string{"hotfix"}, "detent:auto-fix")
				},
				extraSteps: func(repository, _ string) []restStep {
					return []restStep{
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", err: errors.New("issue read unavailable")},
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", err: errors.New("issue read unavailable")},
					}
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
			},
			{
				name:      "comment with label then same-timestamp hold label with unavailable read then delayed labeled preserves triage",
				wantState: "Triage",
				preLabelWebhook: func(t *testing.T, sendWebhook func(string, string, string, string, []string, string), sendComment func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), body string) {
					sendComment("comment-with-label-before-hold-unavail", "IC_comment_before_hold_unavail", "2026-10-01T00:00:05Z", "Operator applied auto-fix label", []string{"hotfix", "detent:auto-fix"})
					sendWebhook("hold-label-same-ts-unavail", "labeled", "2026-10-01T00:00:05Z", body, []string{"hotfix", "detent:auto-fix", "requires-human-review"}, "requires-human-review")
				},
				extraSteps: func(repository, _ string) []restStep {
					return []restStep{
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", err: errors.New("issue read unavailable")},
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", err: errors.New("issue read unavailable")},
					}
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
			},
			{
				name:      "comment with label then same-timestamp edit adding no-dispatch with unavailable read then delayed labeled preserves triage",
				wantState: "Triage",
				preLabelWebhook: func(t *testing.T, sendWebhook func(string, string, string, string, []string, string), sendComment func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), body string) {
					sendComment("comment-with-label-before-edit-unavail", "IC_comment_before_edit_unavail", "2026-10-01T00:00:05Z", "Operator applied auto-fix label", []string{"hotfix", "detent:auto-fix"})
					sendWebhook("edit-nodispatch-same-ts-unavail", "edited", "2026-10-01T00:00:05Z", body+"\n<!-- detent:no-dispatch -->", []string{"hotfix", "detent:auto-fix"}, "")
				},
				extraSteps: func(repository, _ string) []restStep {
					return []restStep{
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", err: errors.New("issue read unavailable")},
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", err: errors.New("issue read unavailable")},
					}
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
			},
			{
				name:      "comment with label then same-timestamp edit adding no-dispatch with authoritative read then delayed labeled preserves triage",
				wantState: "Triage",
				preLabelWebhook: func(t *testing.T, sendWebhook func(string, string, string, string, []string, string), sendComment func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), body string) {
					sendComment("comment-with-label-before-edit-live", "IC_comment_before_edit_live", "2026-10-01T00:00:05Z", "Operator applied auto-fix label", []string{"hotfix", "detent:auto-fix"})
					sendWebhook("edit-nodispatch-same-ts-live", "edited", "2026-10-01T00:00:05Z", body+"\n<!-- detent:no-dispatch -->", []string{"hotfix", "detent:auto-fix"}, "")
				},
				extraSteps: func(repository, body string) []restStep {
					issueResp := map[string]any{
						"id": 19, "node_id": "I_label_report", "number": 19, "title": "Scheduled Verify failure", "body": body + "\n<!-- detent:no-dispatch -->",
						"html_url": "https://github.com/" + repository + "/issues/19", "state": "open",
						"user":   map[string]string{"login": "github-actions[bot]"},
						"labels": []map[string]string{{"name": "hotfix"}, {"name": "detent:auto-fix"}}, "created_at": "2026-10-01T00:00:00Z", "updated_at": "2026-10-01T00:00:05Z",
					}
					return []restStep{
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", response: issueResp},
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", response: issueResp},
					}
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
			},
			{
				name:      "same-timestamp labeled differing only in unrelated label admits when authoritative read confirms cached labels",
				wantState: "Todo",
				wantAdmit: true,
				preLabelWebhook: func(t *testing.T, _ func(string, string, string, string, []string, string), sendComment func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), _ string) {
					sendComment("comment-with-label-before-unrelated-diff", "IC_comment_before_unrelated_diff", "2026-10-01T00:00:05Z", "Operator applied auto-fix label", []string{"hotfix", "detent:auto-fix"})
				},
				extraSteps: func(repository, body string) []restStep {
					issueResp := map[string]any{
						"id": 19, "node_id": "I_label_report", "number": 19, "title": "Scheduled Verify failure", "body": body,
						"html_url": "https://github.com/" + repository + "/issues/19", "state": "open",
						"user":   map[string]string{"login": "github-actions[bot]"},
						"labels": []map[string]string{{"name": "hotfix"}, {"name": "detent:auto-fix"}}, "created_at": "2026-10-01T00:00:00Z", "updated_at": "2026-10-01T00:00:05Z",
					}
					return []restStep{
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", response: issueResp},
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", response: issueResp},
					}
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
				labelAdded:     "detent:auto-fix",
				labelSet:       []string{"hotfix", "detent:auto-fix", "unrelated"},
			},
			{
				name:      "newer nonmatching author with identical body and labels blocks delayed matching label delivery",
				wantState: "Triage",
				preLabelWebhook: func(t *testing.T, _ func(string, string, string, string, []string, string), _ func(string, string, string, string, []string), sendWebhookAuthor func(string, string, string, string, string, []string, string), body string) {
					sendWebhookAuthor("newer-nonmatching-author", "edited", "2026-10-01T00:00:10Z", "other-user", body, []string{"hotfix", "detent:auto-fix"}, "")
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
			},
			{
				name:      "newer missing author with identical body and labels blocks delayed matching label delivery",
				wantState: "Triage",
				preLabelWebhook: func(t *testing.T, _ func(string, string, string, string, []string, string), _ func(string, string, string, string, []string), sendWebhookAuthor func(string, string, string, string, string, []string, string), body string) {
					sendWebhookAuthor("newer-missing-author", "edited", "2026-10-01T00:00:10Z", "", body, []string{"hotfix", "detent:auto-fix"}, "")
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
			},
			{
				name:          "newer missing author with identical body and labels blocks delayed literal unavailable author label delivery",
				trustedAuthor: "unavailable",
				wantState:     "Triage",
				preLabelWebhook: func(t *testing.T, _ func(string, string, string, string, []string, string), _ func(string, string, string, string, []string), sendWebhookAuthor func(string, string, string, string, string, []string, string), body string) {
					sendWebhookAuthor("newer-missing-author-literal-policy", "edited", "2026-10-01T00:00:10Z", "", body, []string{"hotfix", "detent:auto-fix"}, "")
				},
				labelUpdatedAt: "2026-10-01T00:00:05Z",
			},
			{
				name: "fenced no-dispatch marker in diagnostic allows label admission",
				initialBody: func(body string) string {
					return body + "\n\n```markdown\ndetent:no-dispatch\n```"
				},
				wantState: "Todo",
				wantAdmit: true,
			},
			{
				name: "unfenced no-dispatch hold directive in initial report preserves triage",
				initialBody: func(body string) string {
					return body + "\n\ndetent:no-dispatch"
				},
				wantState: "Triage",
			},
			{
				name:          "adding unrelated label to pre-labeled report after policy approval preserves triage",
				initialLabels: []string{"hotfix", "detent:auto-fix"},
				initialNoRule: true,
				setup: func(t *testing.T, api, _ func(string, string, any, any), base string, _ *tracker.NativeIssue, currentPolicyID string, makePolicy func(string) policy.Descriptor) {
					approved := makePolicy("New verified GitHub Actions CI repair reports enter Todo with High priority.\n" + trustedRule)
					api(http.MethodPut, base+"/policy", policy.Change{ExpectedID: currentPolicyID, Policy: approved}, nil)
				},
				labelAdded: "unrelated",
				labelSet:   []string{"hotfix", "detent:auto-fix", "unrelated"},
				wantState:  "Triage",
			},
			{
				name:      "same-timestamp label removal before delayed label add preserves triage",
				wantState: "Triage",
				preLabelWebhook: func(t *testing.T, sendWebhook func(string, string, string, string, []string, string), _ func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), body string) {
					sendWebhook("unlabeled-first-same-ts", "unlabeled", "2026-10-01T00:00:05Z", body, []string{"hotfix"}, "detent:auto-fix")
				},
				extraSteps: func(repository, body string) []restStep {
					return []restStep{
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", response: map[string]any{
							"id": 19, "node_id": "I_label_report", "number": 19, "title": "Scheduled Verify failure", "body": body,
							"html_url": "https://github.com/" + repository + "/issues/19", "state": "open",
							"user":   map[string]string{"login": "github-actions[bot]"},
							"labels": []map[string]string{{"name": "hotfix"}}, "created_at": "2026-10-01T00:00:00Z", "updated_at": "2026-10-01T00:00:05Z",
						}},
					}
				},
			},
			{
				name:      "same-timestamp conflict fails closed when authoritative read unavailable",
				wantState: "Triage",
				preLabelWebhook: func(t *testing.T, sendWebhook func(string, string, string, string, []string, string), _ func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), body string) {
					sendWebhook("unlabeled-first-same-ts-unavail", "unlabeled", "2026-10-01T00:00:05Z", body, []string{"hotfix"}, "detent:auto-fix")
				},
				extraSteps: func(repository, _ string) []restStep {
					return []restStep{
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", err: errors.New("issue read unavailable")},
					}
				},
			},
			{
				name:      "same-timestamp conflict resolves and admits when authoritative read confirms label",
				wantState: "Todo",
				wantAdmit: true,
				preLabelWebhook: func(t *testing.T, sendWebhook func(string, string, string, string, []string, string), _ func(string, string, string, string, []string), _ func(string, string, string, string, string, []string, string), body string) {
					sendWebhook("unlabeled-first-same-ts-confirm", "unlabeled", "2026-10-01T00:00:05Z", body, []string{"hotfix"}, "detent:auto-fix")
				},
				extraSteps: func(repository, body string) []restStep {
					return []restStep{
						{method: http.MethodGet, path: "/repos/" + repository + "/issues/19", response: map[string]any{
							"id": 19, "node_id": "I_label_report", "number": 19, "title": "Scheduled Verify failure", "body": body,
							"html_url": "https://github.com/" + repository + "/issues/19", "state": "open",
							"user":   map[string]string{"login": "github-actions[bot]"},
							"labels": []map[string]string{{"name": "hotfix"}, {"name": "detent:auto-fix"}}, "created_at": "2026-10-01T00:00:00Z", "updated_at": "2026-10-01T00:00:05Z",
						}},
					}
				},
			},
			{name: "operator no-dispatch hold preserved", wantState: "Triage", setup: func(t *testing.T, _, operatorAPI func(string, string, any, any), base string, issue *tracker.NativeIssue, _ string, _ func(string) policy.Descriptor) {
				operatorAPI(http.MethodPatch, base+"/work-items/"+string(issue.WorkItemID), tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "hold-nodispatch"}, ExpectedRevision: issue.Revision, Body: new(issue.Body + "\n<!-- detent:no-dispatch -->")}, issue)
			}},
			{name: "operator requires-human-review label preserved", wantState: "Triage", setup: func(t *testing.T, _, operatorAPI func(string, string, any, any), base string, issue *tracker.NativeIssue, _ string, _ func(string) policy.Descriptor) {
				operatorAPI(http.MethodPatch, base+"/work-items/"+string(issue.WorkItemID), tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "hold-human-review"}, ExpectedRevision: issue.Revision, Labels: &[]string{"requires-human-review"}}, issue)
			}},
			{name: "explicitly operator-moved triage preserved", wantState: "Triage", setup: func(t *testing.T, _, operatorAPI func(string, string, any, any), base string, issue *tracker.NativeIssue, _ string, _ func(string) policy.Descriptor) {
				operatorAPI(http.MethodPost, base+"/work-items/"+string(issue.WorkItemID)+"/workflow", tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "move-backlog"}, ExpectedRevision: issue.Revision, State: "Backlog", Reason: "user_requested"}, issue)
				operatorAPI(http.MethodPost, base+"/work-items/"+string(issue.WorkItemID)+"/workflow", tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "move-back-triage"}, ExpectedRevision: issue.Revision, State: "Triage", Reason: "user_requested"}, issue)
			}},
			{name: "active blocked state preserved", wantState: "Blocked", setup: func(t *testing.T, _, operatorAPI func(string, string, any, any), base string, issue *tracker.NativeIssue, _ string, _ func(string) policy.Descriptor) {
				operatorAPI(http.MethodPost, base+"/work-items/"+string(issue.WorkItemID)+"/workflow", tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "move-blocked"}, ExpectedRevision: issue.Revision, State: "Blocked", Reason: "user_requested"}, issue)
			}},
			{name: "terminal done state preserved", wantState: "Done", setup: func(t *testing.T, _, operatorAPI func(string, string, any, any), base string, issue *tracker.NativeIssue, _ string, _ func(string) policy.Descriptor) {
				operatorAPI(http.MethodPost, base+"/work-items/"+string(issue.WorkItemID)+"/workflow", tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "move-done"}, ExpectedRevision: issue.Revision, State: "Done", Reason: "user_requested"}, issue)
			}},
			{name: "revoked policy preserves triage", wantState: "Triage", setup: func(t *testing.T, api, _ func(string, string, any, any), base string, _ *tracker.NativeIssue, currentPolicyID string, makePolicy func(string) policy.Descriptor) {
				revoked := makePolicy("New verified GitHub Actions CI repair reports enter Todo with High priority.")
				api(http.MethodPut, base+"/policy", policy.Change{ExpectedID: currentPolicyID, Policy: revoked}, nil)
			}},
			{name: "source body changed to break contract preserves triage", wantState: "Triage", labelBody: func(body string) string {
				return strings.ReplaceAll(body, "## Safety regression", "## Altered section")
			}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				owner, name, _ := strings.Cut(repository, "/")
				sha := strings.Repeat("a", 40)
				evidence := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("c", 64), RunID: "123", RunAttempt: "1", JobID: "456", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/123/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/456", HeadSHA: sha, Conclusion: "failure"}
				body := issueorigin.Stamp(defaultCriteria+"\n\n## Diagnostic evidence\nExpected a healthy worker; got cancellation.", issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence.RunURL, Fingerprint: "scheduled-label-verify"}) + evidence.Stamp()
				if tc.initialBody != nil {
					body = tc.initialBody(body)
				}
				definition := "## Issue Contract\n- Acceptance criteria\n- Must not break\n- How we know it worked\n- Invariants touched\n- Safety regression\n"
				author := tc.trustedAuthor
				if author == "" {
					author = "github-actions[bot]"
				}
				ruleLine := trustedRule
				if tc.trustedAuthor != "" {
					ruleLine = "Trusted source override: author " + author + " and label detent:auto-fix."
				}
				client := &scriptedRESTClient{t: t}
				if author == "github-actions[bot]" && (tc.initialBody == nil || !connector.DispatchOptOut(body)) {
					client.steps = append(client.steps, restStep{method: http.MethodGet, path: "/repos/" + repository + "/actions/runs/123/attempts/1", err: errors.New("actions verifier unavailable")})
				}
				if tc.extraSteps != nil {
					client.steps = append(client.steps, tc.extraSteps(repository, body)...)
				}
				service, err := openScheduledImportService(t, hubserver.Config{InitialAdminToken: []byte(token), GitHubWebhookSecret: []byte(secret), ImportBackend: hubgithub.NewImporter(client), ReconcileBackend: staticReconcileBackend{owner: owner, name: name}, WebhookMaintenanceInterval: time.Hour, Content: newContentStore(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := service.Close(); err != nil {
						t.Error(err)
					}
				})
				apiWith := func(bearer, method, path string, input, output any) {
					t.Helper()
					raw, err := json.Marshal(input)
					if err != nil {
						t.Fatal(err)
					}
					request := httptest.NewRequest(method, path, bytes.NewReader(raw))
					request.Header.Set("Authorization", "Bearer "+bearer)
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					service.Handler().ServeHTTP(response, request)
					expected := http.StatusOK
					if method == http.MethodPost && strings.HasSuffix(path, "/projects") {
						expected = http.StatusCreated
					}
					if response.Code != expected {
						t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
					}
					if output != nil {
						if err := json.Unmarshal(response.Body.Bytes(), output); err != nil {
							t.Fatal(err)
						}
					}
				}
				api := func(method, path string, input, output any) {
					t.Helper()
					apiWith(token, method, path, input, output)
				}
				operatorAPI := func(method, path string, input, output any) {
					t.Helper()
					apiWith(operatorToken, method, path, input, output)
				}
				makePolicy := func(delegation string) policy.Descriptor {
					workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(definition + "\n## Scheduled CI repair contract\n" + delegation + "\n" + strings.ReplaceAll(defaultCriteria, "## ", "### ")), Config: []byte("schema: 1\ntracker:\n  kind: hub_native\n  repository: " + repository + "\n  lanes:\n    - {name: Backlog, role: holding}\n    - {name: Blocked, role: holding}\n    - {name: Triage, role: holding}\n    - {name: Todo, role: active}\n    - {name: Done, role: terminal}\n"), HasConfig: true, ConfigPath: "detent.yaml"})
					if err != nil {
						t.Fatal(err)
					}
					workflow.Definition.Revision = sha
					descriptor, err := config.ResolvePolicy(workflow)
					if err != nil {
						t.Fatal(err)
					}
					return descriptor
				}
				var organizations tracker.Page[struct {
					ID tracker.OrganizationID `json:"organization_id"`
				}]
				api(http.MethodGet, "/api/v2/organizations", nil, &organizations)
				base := "/api/v2/organizations/" + string(organizations.Items[0].ID) + "/projects"
				var project tracker.NativeProject
				api(http.MethodPost, base, map[string]any{"idempotency_key": "project", "name": "Scheduled label fixture", "grant_access": true, "states": []tracker.NativeState{{Name: "Backlog"}, {Name: "Blocked"}, {Name: "Triage"}, {Name: "Todo", Dispatchable: true}, {Name: "Done", Terminal: true}}}, &project)
				base += "/" + string(project.ID)
				api(http.MethodPost, base+"/integration/repository", map[string]string{"idempotency_key": "bind", "expected_revision": "1", "repository": repository}, nil)
				delegation := "New verified GitHub Actions CI repair reports enter Todo with High priority.\n" + ruleLine
				if tc.initialNoRule {
					delegation = "New verified GitHub Actions CI repair reports enter Todo with High priority."
				}
				descriptor := makePolicy(delegation)
				api(http.MethodPut, base+"/policy", policy.Change{Policy: descriptor}, nil)
				sendWebhookWithAuthor := func(delivery, action, updatedAt, author, issueBody string, labels []string, addedLabel string) {
					t.Helper()
					webhookLabels := make([]map[string]string, 0, len(labels))
					for _, label := range labels {
						webhookLabels = append(webhookLabels, map[string]string{"name": label})
					}
					issueMap := map[string]any{"node_id": "I_label_report", "number": 19, "title": "Scheduled Verify failure", "body": issueBody, "html_url": "https://github.com/" + repository + "/issues/19", "state": "open", "labels": webhookLabels, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": updatedAt}
					if author != "" {
						issueMap["user"] = map[string]string{"login": author}
					}
					bodyMap := map[string]any{"action": action, "repository": map[string]any{"node_id": "R_example", "name": name, "full_name": repository, "owner": map[string]string{"login": owner}}, "issue": issueMap}
					if addedLabel != "" {
						bodyMap["label"] = map[string]string{"name": addedLabel}
					}
					payload, err := json.Marshal(bodyMap)
					if err != nil {
						t.Fatal(err)
					}
					signature := hmac.New(sha256.New, []byte(secret))
					if _, err := signature.Write(payload); err != nil {
						t.Fatal(err)
					}
					request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
					request.Header.Set("X-GitHub-Delivery", delivery)
					request.Header.Set("X-GitHub-Event", "issues")
					request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					service.Handler().ServeHTTP(response, request)
					if response.Code != http.StatusAccepted {
						t.Fatalf("webhook %s: %d %s", delivery, response.Code, response.Body.String())
					}
				}
				sendWebhook := func(delivery, action, updatedAt, issueBody string, labels []string, addedLabel string) {
					t.Helper()
					sendWebhookWithAuthor(delivery, action, updatedAt, author, issueBody, labels, addedLabel)
				}
				sendCommentWebhook := func(delivery, commentID, createdAt, commentBody string, labels []string) {
					t.Helper()
					if labels == nil {
						labels = []string{"hotfix"}
					}
					webhookLabels := make([]map[string]string, 0, len(labels))
					for _, label := range labels {
						webhookLabels = append(webhookLabels, map[string]string{"name": label})
					}
					payload, err := json.Marshal(map[string]any{
						"action":     "created",
						"repository": map[string]any{"node_id": "R_example", "name": name, "full_name": repository, "owner": map[string]string{"login": owner}},
						"issue":      map[string]any{"node_id": "I_label_report", "number": 19, "title": "Scheduled Verify failure", "body": body, "html_url": "https://github.com/" + repository + "/issues/19", "state": "open", "user": map[string]string{"login": "github-actions[bot]"}, "labels": webhookLabels, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": createdAt},
						"comment":    map[string]any{"node_id": commentID, "body": commentBody, "user": map[string]string{"login": "github-actions[bot]"}, "created_at": createdAt, "updated_at": createdAt},
					})
					if err != nil {
						t.Fatal(err)
					}
					signature := hmac.New(sha256.New, []byte(secret))
					if _, err := signature.Write(payload); err != nil {
						t.Fatal(err)
					}
					request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
					request.Header.Set("X-GitHub-Delivery", delivery)
					request.Header.Set("X-GitHub-Event", "issue_comment")
					request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					service.Handler().ServeHTTP(response, request)
					if response.Code != http.StatusAccepted {
						t.Fatalf("comment webhook %s: %d %s", delivery, response.Code, response.Body.String())
					}
				}
				initialLabels := tc.initialLabels
				if initialLabels == nil {
					initialLabels = []string{"hotfix"}
				}
				sendWebhook("opened-no-label", "opened", "2026-10-01T00:00:00Z", body, initialLabels, "")
				var issues tracker.Page[tracker.NativeIssue]
				testenv.WaitUntil(t, t.Context(), func() error {
					maintenanceContext := (hubmaintenance.Budget{Items: 1, Bytes: hubserver.BoardMaintenanceBytes}).Context(t.Context(), hubmaintenance.Tenant{Organization: "org_example", Generation: 1})
					if _, _, err := service.MaintainBoardRecord(maintenanceContext, "org_example", ""); err != nil {
						t.Fatal(err)
					}
					api(http.MethodGet, base+"/work-items", nil, &issues)
					if len(issues.Items) == 0 {
						return errors.New("waiting for imported issue projection")
					}
					return nil
				})
				var issue tracker.NativeIssue
				api(http.MethodGet, base+"/work-items/"+string(issues.Items[0].WorkItemID), nil, &issue)
				if issue.State != "Triage" {
					t.Fatalf("initial lane = %s, want Triage", issue.State)
				}
				if tc.setup != nil {
					tc.setup(t, api, operatorAPI, base, &issue, descriptor.ID, makePolicy)
				}
				if tc.preLabelWebhook != nil {
					tc.preLabelWebhook(t, sendWebhook, sendCommentWebhook, sendWebhookWithAuthor, body)
				}
				labeledBody := body
				if tc.labelBody != nil {
					labeledBody = tc.labelBody(body)
				}
				labelUpdatedAt := tc.labelUpdatedAt
				if labelUpdatedAt == "" {
					labelUpdatedAt = "2026-10-01T00:00:05Z"
				}
				labelAdded := tc.labelAdded
				if labelAdded == "" {
					labelAdded = "detent:auto-fix"
				}
				labelSet := tc.labelSet
				if labelSet == nil {
					labelSet = []string{"hotfix", "detent:auto-fix"}
				}
				sendWebhook("labeled-add", "labeled", labelUpdatedAt, labeledBody, labelSet, labelAdded)
				api(http.MethodGet, base+"/work-items/"+string(issue.WorkItemID), nil, &issue)
				if issue.State != tc.wantState {
					t.Fatalf("post-label lane = %s, want %s", issue.State, tc.wantState)
				}
				if tc.wantAdmit {
					if issue.Priority == nil || *issue.Priority != 1 || len(issue.IssueContract.ConfirmedSections) != 5 {
						t.Fatalf("label admission = %+v", issue)
					}
					if !strings.Contains(issue.Body, "## Trusted-source CI admission override") || strings.Contains(issue.Body, "## Verified CI occurrence") || len(gate.ParseScheduledEvidence(issue.Body)) != 0 {
						t.Fatalf("label override body mislabeled provenance: %s", issue.Body)
					}
					foundOverride := false
					cursor := ""
					for {
						historyURL := base + "/work-items/" + string(issue.WorkItemID) + "/history?limit=100"
						if cursor != "" {
							historyURL += "&cursor=" + cursor
						}
						var history tracker.Page[tracker.CollaborationEvent]
						api(http.MethodGet, historyURL, nil, &history)
						for _, event := range history.Items {
							if event.Type == "github.imported" && strings.Contains(event.Data.Reason, "trusted_source_override") && strings.Contains(event.Data.Reason, "policy="+descriptor.ID) && strings.Contains(event.Data.Reason, "author=github-actions[bot]") && strings.Contains(event.Data.Reason, "label=detent:auto-fix") && event.Data.FromState == "Triage" && event.Data.ToState == "Todo" {
								foundOverride = true
							}
						}
						if foundOverride || history.NextCursor == "" {
							break
						}
						cursor = history.NextCursor
					}
					if !foundOverride {
						t.Fatal("label override missing from history")
					}
					admittedBody := issue.Body
					api(http.MethodPatch, base+"/work-items/"+string(issue.WorkItemID), tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "reprioritize"}, ExpectedRevision: issue.Revision, Priority: tracker.SetPriority(new(3))}, &issue)
					sendWebhook("labeled-add", "labeled", labelUpdatedAt, labeledBody, labelSet, labelAdded)
					sendWebhook("labeled-repeat-same-ts", "labeled", labelUpdatedAt, labeledBody, labelSet, labelAdded)
					sendWebhook("labeled-repeat-newer-ts", "labeled", "2026-10-01T00:10:00Z", labeledBody, labelSet, labelAdded)
					sendWebhook("labeled-reordered-older-ts", "labeled", "2026-10-01T00:00:02Z", labeledBody, labelSet, labelAdded)
					var after tracker.NativeIssue
					api(http.MethodGet, base+"/work-items/"+string(issue.WorkItemID), nil, &after)
					if after.State != "Todo" || after.Priority == nil || *after.Priority != 3 || after.Body != admittedBody {
						t.Fatalf("repeated/reordered delivery mutated admitted issue: %+v", after)
					}
					api(http.MethodGet, base+"/work-items", nil, &issues)
					if len(issues.Items) != 1 {
						t.Fatalf("duplicate issues created: %d", len(issues.Items))
					}
					admitTransitions := 0
					cursor = ""
					for {
						historyURL := base + "/work-items/" + string(issue.WorkItemID) + "/history?limit=100"
						if cursor != "" {
							historyURL += "&cursor=" + cursor
						}
						var history tracker.Page[tracker.CollaborationEvent]
						api(http.MethodGet, historyURL, nil, &history)
						for _, event := range history.Items {
							if event.Type == "github.imported" && event.Data.FromState == "Triage" && event.Data.ToState == "Todo" {
								admitTransitions++
							}
						}
						if history.NextCursor == "" {
							break
						}
						cursor = history.NextCursor
					}
					if admitTransitions != 1 {
						t.Fatalf("Triage-to-Todo github.imported history events after replay = %d, want 1", admitTransitions)
					}
				} else {
					if issue.Priority != nil || strings.Contains(issue.Body, "## Trusted-source CI admission override") || (tc.name != "operator no-dispatch hold preserved" && len(issue.IssueContract.ConfirmedSections) != 0) {
						t.Fatalf("preserved triage/hold was unexpectedly admitted: %+v", issue)
					}
					admitTransitions := 0
					cursor := ""
					for {
						historyURL := base + "/work-items/" + string(issue.WorkItemID) + "/history?limit=100"
						if cursor != "" {
							historyURL += "&cursor=" + cursor
						}
						var history tracker.Page[tracker.CollaborationEvent]
						api(http.MethodGet, historyURL, nil, &history)
						for _, event := range history.Items {
							if event.Type == "github.imported" && event.Data.FromState == "Triage" && event.Data.ToState == "Todo" {
								admitTransitions++
							}
						}
						if history.NextCursor == "" {
							break
						}
						cursor = history.NextCursor
					}
					if admitTransitions != 0 {
						t.Fatalf("Triage-to-Todo github.imported history events = %d, want 0", admitTransitions)
					}
				}
				client.assertDone()
			})
		}
	})
	t.Run("duplicate fingerprint occurrence preserves owner on restrictive deliveries", func(t *testing.T) {
		t.Parallel()
		owner, name, _ := strings.Cut(repository, "/")
		sha := strings.Repeat("a", 40)
		definition := "## Issue Contract\n- Acceptance criteria\n- Must not break\n- How we know it worked\n- Invariants touched\n- Safety regression\n"
		for _, tc := range []struct {
			name        string
			action      string
			state       string
			labels      []string
			addedLabel  string
			editedBody  string
			changesFrom string
		}{
			{
				name:   "closed",
				action: "closed",
				state:  "closed",
				labels: []string{"detent:auto-fix"},
			},
			{
				name:       "unlabeled",
				action:     "unlabeled",
				state:      "open",
				labels:     []string{"hotfix"},
				addedLabel: "detent:auto-fix",
			},
			{
				name:       "edited with no-dispatch",
				action:     "edited",
				state:      "open",
				labels:     []string{"detent:auto-fix"},
				editedBody: "\n<!-- detent:no-dispatch -->",
			},
			{
				name:        "edited removing origin stamp",
				action:      "edited",
				state:       "open",
				labels:      []string{"detent:auto-fix"},
				editedBody:  "Edited without origin metadata",
				changesFrom: "use-original",
			},
			{
				name:       "restrictive labeled requires-human-review",
				action:     "labeled",
				state:      "open",
				labels:     []string{"detent:auto-fix", "requires-human-review"},
				addedLabel: "requires-human-review",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				client := &scriptedRESTClient{t: t}
				service, err := openScheduledImportService(t, hubserver.Config{InitialAdminToken: []byte(token), GitHubWebhookSecret: []byte(secret), ImportBackend: hubgithub.NewImporter(client), ReconcileBackend: staticReconcileBackend{owner: owner, name: name}, WebhookMaintenanceInterval: time.Hour, Content: newContentStore(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := service.Close(); err != nil {
						t.Error(err)
					}
				})
				api := func(method, path string, input, output any) {
					t.Helper()
					raw, err := json.Marshal(input)
					if err != nil {
						t.Fatal(err)
					}
					request := httptest.NewRequest(method, path, bytes.NewReader(raw))
					request.Header.Set("Authorization", "Bearer "+token)
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					service.Handler().ServeHTTP(response, request)
					expected := http.StatusOK
					if method == http.MethodPost && strings.HasSuffix(path, "/projects") {
						expected = http.StatusCreated
					}
					if response.Code != expected {
						t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
					}
					if output != nil {
						if err := json.Unmarshal(response.Body.Bytes(), output); err != nil {
							t.Fatal(err)
						}
					}
				}
				var organizations tracker.Page[struct {
					ID tracker.OrganizationID `json:"organization_id"`
				}]
				api(http.MethodGet, "/api/v2/organizations", nil, &organizations)
				base := "/api/v2/organizations/" + string(organizations.Items[0].ID) + "/projects"
				var project tracker.NativeProject
				api(http.MethodPost, base, map[string]any{"idempotency_key": "project", "name": "Scheduled duplicate restrictive fixture", "grant_access": true, "states": []tracker.NativeState{{Name: "Backlog"}, {Name: "Blocked"}, {Name: "Triage"}, {Name: "Todo", Dispatchable: true}, {Name: "Done", Terminal: true}}}, &project)
				base += "/" + string(project.ID)
				api(http.MethodPost, base+"/integration/repository", map[string]string{"idempotency_key": "bind", "expected_revision": "1", "repository": repository}, nil)
				workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(definition + "\n## Scheduled CI repair contract\nNew verified GitHub Actions CI repair reports enter Todo with High priority.\n" + trustedRule + "\n" + strings.ReplaceAll(defaultCriteria, "## ", "### ")), Config: []byte("schema: 1\ntracker:\n  kind: hub_native\n  repository: " + repository + "\n  lanes:\n    - {name: Backlog, role: holding}\n    - {name: Blocked, role: holding}\n    - {name: Triage, role: holding}\n    - {name: Todo, role: active}\n    - {name: Done, role: terminal}\n"), HasConfig: true, ConfigPath: "detent.yaml"})
				if err != nil {
					t.Fatal(err)
				}
				workflow.Definition.Revision = sha
				descriptor, err := config.ResolvePolicy(workflow)
				if err != nil {
					t.Fatal(err)
				}
				api(http.MethodPut, base+"/policy", policy.Change{Policy: descriptor}, nil)
				evidence1 := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("b", 64), RunID: "123", RunAttempt: "1", JobID: "456", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/123/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/456", HeadSHA: sha, Conclusion: "failure"}
				body1 := issueorigin.Stamp(defaultCriteria+"\n\n## Diagnostic evidence\nFirst occurrence.", issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence1.RunURL, Fingerprint: "scheduled-verify"}) + evidence1.Stamp()
				evidence2 := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("c", 64), RunID: "124", RunAttempt: "1", JobID: "457", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/124/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/457", HeadSHA: sha, Conclusion: "failure"}
				body2 := issueorigin.Stamp(defaultCriteria+"\n\n## Diagnostic evidence\nSecond occurrence.", issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence2.RunURL, Fingerprint: "scheduled-verify"}) + evidence2.Stamp()
				sendIssueWebhook := func(delivery, action, nodeID string, number int, issueState, updatedAt, issueBody string, labels []string, addedLabel, changesBodyFrom string) {
					t.Helper()
					webhookLabels := make([]map[string]string, 0, len(labels))
					for _, label := range labels {
						webhookLabels = append(webhookLabels, map[string]string{"name": label})
					}
					bodyMap := map[string]any{
						"action":     action,
						"repository": map[string]any{"node_id": "R_example", "name": name, "full_name": repository, "owner": map[string]string{"login": owner}},
						"issue":      map[string]any{"node_id": nodeID, "number": number, "title": "Scheduled Verify failure", "body": issueBody, "html_url": fmt.Sprintf("https://github.com/%s/issues/%d", repository, number), "state": issueState, "user": map[string]string{"login": "github-actions[bot]"}, "labels": webhookLabels, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": updatedAt},
					}
					if addedLabel != "" {
						bodyMap["label"] = map[string]string{"name": addedLabel}
					}
					if changesBodyFrom != "" {
						bodyMap["changes"] = map[string]any{"body": map[string]string{"from": changesBodyFrom}}
					}
					payload, err := json.Marshal(bodyMap)
					if err != nil {
						t.Fatal(err)
					}
					signature := hmac.New(sha256.New, []byte(secret))
					if _, err := signature.Write(payload); err != nil {
						t.Fatal(err)
					}
					request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
					request.Header.Set("X-GitHub-Delivery", delivery)
					request.Header.Set("X-GitHub-Event", "issues")
					request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					service.Handler().ServeHTTP(response, request)
					if response.Code != http.StatusAccepted {
						t.Fatalf("webhook %s: %d %s", delivery, response.Code, response.Body.String())
					}
				}
				maintain := func() {
					t.Helper()
					tenant := hubmaintenance.Tenant{Organization: "org_example", Generation: 1}
					pageBudget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
					for range 64 {
						worked, err := service.WorkItemPageMaintenanceFeature().Step(pageBudget.Context(t.Context(), tenant), tenant, pageBudget)
						if err != nil {
							t.Fatal(err)
						}
						if !worked.Progress {
							break
						}
					}
					var cursor tracker.NativeWorkItemID
					for range 64 {
						maintenanceContext := (hubmaintenance.Budget{Items: 10, Bytes: hubserver.BoardMaintenanceBytes}).Context(t.Context(), tenant)
						next, more, err := service.MaintainBoardRecord(maintenanceContext, "org_example", cursor)
						if err != nil {
							t.Fatal(err)
						}
						cursor = next
						if !more {
							return
						}
					}
				}
				sendIssueWebhook("open-owner-19", "opened", "I_dup_19", 19, "open", "2026-10-01T00:00:00Z", body1, []string{"detent:auto-fix"}, "", "")
				var issues tracker.Page[tracker.NativeIssue]
				testenv.WaitUntil(t, t.Context(), func() error {
					maintain()
					api(http.MethodGet, base+"/work-items", nil, &issues)
					if len(issues.Items) == 0 {
						return errors.New("waiting for initial issue projection")
					}
					return nil
				})
				var ownerIssue tracker.NativeIssue
				api(http.MethodGet, base+"/work-items/"+string(issues.Items[0].WorkItemID), nil, &ownerIssue)
				if ownerIssue.State != "Todo" || ownerIssue.Priority == nil || *ownerIssue.Priority != 1 {
					t.Fatalf("initial owner issue = %+v, want Todo priority 1", ownerIssue)
				}
				api(http.MethodPatch, base+"/work-items/"+string(ownerIssue.WorkItemID), tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "operator-reprioritize"}, ExpectedRevision: ownerIssue.Revision, Priority: tracker.SetPriority(new(3))}, &ownerIssue)
				maintain()
				sendIssueWebhook("open-dup-20", "opened", "I_dup_20", 20, "open", "2026-10-01T00:01:00Z", body2, []string{"detent:auto-fix"}, "", "")
				maintain()
				api(http.MethodGet, base+"/work-items", nil, &issues)
				if len(issues.Items) != 1 {
					t.Fatalf("after duplicate opened work items = %d, want 1", len(issues.Items))
				}
				var beforeComments tracker.Page[tracker.NativeComment]
				api(http.MethodGet, base+"/work-items/"+string(ownerIssue.WorkItemID)+"/comments", nil, &beforeComments)
				if len(beforeComments.Items) != 1 {
					t.Fatalf("after duplicate opened comments = %d, want 1", len(beforeComments.Items))
				}
				api(http.MethodGet, base+"/work-items/"+string(ownerIssue.WorkItemID), nil, &ownerIssue)
				restrictiveBody := body2
				changesFrom := ""
				if tc.changesFrom == "use-original" {
					restrictiveBody = tc.editedBody
					changesFrom = body2
				} else if tc.editedBody != "" {
					restrictiveBody = body2 + tc.editedBody
				}
				sendIssueWebhook("restrictive-dup-20", tc.action, "I_dup_20", 20, tc.state, "2026-10-01T00:02:00Z", restrictiveBody, tc.labels, tc.addedLabel, changesFrom)
				sendIssueWebhook("restrictive-dup-20-replay", tc.action, "I_dup_20", 20, tc.state, "2026-10-01T00:02:00Z", restrictiveBody, tc.labels, tc.addedLabel, changesFrom)
				maintain()
				api(http.MethodGet, base+"/work-items", nil, &issues)
				if len(issues.Items) != 1 {
					t.Fatalf("after restrictive delivery on reused URL work items = %d, want 1", len(issues.Items))
				}
				var afterOwner tracker.NativeIssue
				api(http.MethodGet, base+"/work-items/"+string(ownerIssue.WorkItemID), nil, &afterOwner)
				if afterOwner.State != "Todo" || afterOwner.Priority == nil || *afterOwner.Priority != 3 || afterOwner.Revision != ownerIssue.Revision || afterOwner.LinkedSource == nil || afterOwner.LinkedSource.URL != fmt.Sprintf("https://github.com/%s/issues/19", repository) {
					t.Fatalf("owner intent mutated after restrictive delivery: got %+v, want rev=%d state=Todo priority=3 url=issues/19", afterOwner, ownerIssue.Revision)
				}
				var afterComments tracker.Page[tracker.NativeComment]
				api(http.MethodGet, base+"/work-items/"+string(ownerIssue.WorkItemID)+"/comments", nil, &afterComments)
				if len(afterComments.Items) != 1 {
					t.Fatalf("occurrence comments after restrictive delivery = %d, want 1", len(afterComments.Items))
				}
				client.assertDone()
			})
		}
	})
	t.Run("duplicate fingerprint deferred label admission preserves owner", func(t *testing.T) {
		t.Parallel()
		owner, name, _ := strings.Cut(repository, "/")
		sha := strings.Repeat("a", 40)
		definition := "## Issue Contract\n- Acceptance criteria\n- Must not break\n- How we know it worked\n- Invariants touched\n- Safety regression\n"
		for _, tc := range []struct {
			name                       string
			closeOwner                 bool
			skipMaintainAfterOwnerEdit bool
			wantState                  string
			wantComments               int
		}{
			{
				name:         "active owner records one occurrence and preserves intent",
				wantState:    "Todo",
				wantComments: 1,
			},
			{
				name:                       "active owner with pending projection preserves intent",
				skipMaintainAfterOwnerEdit: true,
				wantState:                  "Todo",
				wantComments:               1,
			},
			{
				name:         "terminal owner preserves history without reopening",
				closeOwner:   true,
				wantState:    "Done",
				wantComments: 0,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				const operatorToken = "isolated-scheduled-import-operator-token"
				client := &scriptedRESTClient{t: t, steps: []restStep{
					{method: http.MethodGet, path: "/repos/" + repository + "/actions/runs/124/attempts/1", err: errors.New("actions verifier unavailable")},
				}}
				openService := openScheduledImportService
				if tc.skipMaintainAfterOwnerEdit {
					openService = openGitHubService
				}
				service, err := openService(t, hubserver.Config{InitialAdminToken: []byte(token), GitHubWebhookSecret: []byte(secret), ImportBackend: hubgithub.NewImporter(client), ReconcileBackend: staticReconcileBackend{owner: owner, name: name}, WebhookMaintenanceInterval: time.Hour, Content: newContentStore(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := service.Close(); err != nil {
						t.Error(err)
					}
				})
				apiWith := func(bearer, method, path string, input, output any) {
					t.Helper()
					raw, err := json.Marshal(input)
					if err != nil {
						t.Fatal(err)
					}
					request := httptest.NewRequest(method, path, bytes.NewReader(raw))
					request.Header.Set("Authorization", "Bearer "+bearer)
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					service.Handler().ServeHTTP(response, request)
					expected := http.StatusOK
					if method == http.MethodPost && strings.HasSuffix(path, "/projects") {
						expected = http.StatusCreated
					}
					if response.Code != expected {
						t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
					}
					if output != nil {
						if err := json.Unmarshal(response.Body.Bytes(), output); err != nil {
							t.Fatal(err)
						}
					}
				}
				api := func(method, path string, input, output any) {
					t.Helper()
					apiWith(token, method, path, input, output)
				}
				operatorAPI := func(method, path string, input, output any) {
					t.Helper()
					apiWith(operatorToken, method, path, input, output)
				}
				var organizations tracker.Page[struct {
					ID tracker.OrganizationID `json:"organization_id"`
				}]
				api(http.MethodGet, "/api/v2/organizations", nil, &organizations)
				base := "/api/v2/organizations/" + string(organizations.Items[0].ID) + "/projects"
				var project tracker.NativeProject
				api(http.MethodPost, base, map[string]any{"idempotency_key": "project", "name": "Scheduled duplicate deferred label fixture", "grant_access": true, "states": []tracker.NativeState{{Name: "Backlog"}, {Name: "Blocked"}, {Name: "Triage"}, {Name: "Todo", Dispatchable: true}, {Name: "Done", Terminal: true}}}, &project)
				base += "/" + string(project.ID)
				api(http.MethodPost, base+"/integration/repository", map[string]string{"idempotency_key": "bind", "expected_revision": "1", "repository": repository}, nil)
				workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(definition + "\n## Scheduled CI repair contract\nNew verified GitHub Actions CI repair reports enter Todo with High priority.\n" + trustedRule + "\n" + strings.ReplaceAll(defaultCriteria, "## ", "### ")), Config: []byte("schema: 1\ntracker:\n  kind: hub_native\n  repository: " + repository + "\n  lanes:\n    - {name: Backlog, role: holding}\n    - {name: Blocked, role: holding}\n    - {name: Triage, role: holding}\n    - {name: Todo, role: active}\n    - {name: Done, role: terminal}\n"), HasConfig: true, ConfigPath: "detent.yaml"})
				if err != nil {
					t.Fatal(err)
				}
				workflow.Definition.Revision = sha
				descriptor, err := config.ResolvePolicy(workflow)
				if err != nil {
					t.Fatal(err)
				}
				api(http.MethodPut, base+"/policy", policy.Change{Policy: descriptor}, nil)
				evidence1 := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("b", 64), RunID: "123", RunAttempt: "1", JobID: "456", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/123/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/456", HeadSHA: sha, Conclusion: "failure"}
				body1 := issueorigin.Stamp(defaultCriteria+"\n\n## Diagnostic evidence\nFirst occurrence.", issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence1.RunURL, Fingerprint: "scheduled-verify"}) + evidence1.Stamp()
				evidence2 := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("c", 64), RunID: "124", RunAttempt: "1", JobID: "457", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/124/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/457", HeadSHA: sha, Conclusion: "failure"}
				body2 := issueorigin.Stamp(defaultCriteria+"\n\n## Diagnostic evidence\nSecond occurrence.", issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence2.RunURL, Fingerprint: "scheduled-verify"}) + evidence2.Stamp()
				sendIssueWebhook := func(delivery, action, nodeID string, number int, updatedAt, issueBody string, labels []string, addedLabel string) {
					t.Helper()
					webhookLabels := make([]map[string]string, 0, len(labels))
					for _, label := range labels {
						webhookLabels = append(webhookLabels, map[string]string{"name": label})
					}
					bodyMap := map[string]any{
						"action":     action,
						"repository": map[string]any{"node_id": "R_example", "name": name, "full_name": repository, "owner": map[string]string{"login": owner}},
						"issue":      map[string]any{"node_id": nodeID, "number": number, "title": "Scheduled Verify failure", "body": issueBody, "html_url": fmt.Sprintf("https://github.com/%s/issues/%d", repository, number), "state": "open", "user": map[string]string{"login": "github-actions[bot]"}, "labels": webhookLabels, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": updatedAt},
					}
					if addedLabel != "" {
						bodyMap["label"] = map[string]string{"name": addedLabel}
					}
					payload, err := json.Marshal(bodyMap)
					if err != nil {
						t.Fatal(err)
					}
					signature := hmac.New(sha256.New, []byte(secret))
					if _, err := signature.Write(payload); err != nil {
						t.Fatal(err)
					}
					request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
					request.Header.Set("X-GitHub-Delivery", delivery)
					request.Header.Set("X-GitHub-Event", "issues")
					request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
					request.Header.Set("Content-Type", "application/json")
					response := httptest.NewRecorder()
					service.Handler().ServeHTTP(response, request)
					if response.Code != http.StatusAccepted {
						t.Fatalf("webhook %s: %d %s", delivery, response.Code, response.Body.String())
					}
				}
				maintain := func() {
					t.Helper()
					tenant := hubmaintenance.Tenant{Organization: "org_example", Generation: 1}
					pageBudget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
					for range 64 {
						worked, err := service.WorkItemPageMaintenanceFeature().Step(pageBudget.Context(t.Context(), tenant), tenant, pageBudget)
						if err != nil {
							t.Fatal(err)
						}
						if !worked.Progress {
							break
						}
					}
					var cursor tracker.NativeWorkItemID
					for range 64 {
						maintenanceContext := (hubmaintenance.Budget{Items: 10, Bytes: hubserver.BoardMaintenanceBytes}).Context(t.Context(), tenant)
						next, more, err := service.MaintainBoardRecord(maintenanceContext, "org_example", cursor)
						if err != nil {
							t.Fatal(err)
						}
						cursor = next
						if !more {
							return
						}
					}
				}
				sendIssueWebhook("open-owner-19", "opened", "I_def_19", 19, "2026-10-01T00:00:00Z", body1, []string{"detent:auto-fix"}, "")
				var issues tracker.Page[tracker.NativeIssue]
				testenv.WaitUntil(t, t.Context(), func() error {
					maintain()
					api(http.MethodGet, base+"/work-items", nil, &issues)
					if len(issues.Items) == 0 {
						return errors.New("waiting for initial issue projection")
					}
					return nil
				})
				var ownerIssue tracker.NativeIssue
				api(http.MethodGet, base+"/work-items/"+string(issues.Items[0].WorkItemID), nil, &ownerIssue)
				if ownerIssue.State != "Todo" || ownerIssue.Priority == nil || *ownerIssue.Priority != 1 {
					t.Fatalf("initial owner issue = %+v, want Todo priority 1", ownerIssue)
				}
				api(http.MethodPatch, base+"/work-items/"+string(ownerIssue.WorkItemID), tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: "operator-intent"}, ExpectedRevision: ownerIssue.Revision, Priority: tracker.SetPriority(new(3))}, &ownerIssue)
				if tc.closeOwner {
					operatorAPI(http.MethodPost, base+"/work-items/"+string(ownerIssue.WorkItemID)+"/workflow", tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "operator-close"}, ExpectedRevision: ownerIssue.Revision, State: "Done", Reason: "user_requested"}, &ownerIssue)
				}
				if !tc.skipMaintainAfterOwnerEdit {
					maintain()
				}

				sendIssueWebhook("open-unlabeled-20", "opened", "I_def_20", 20, "2026-10-01T00:01:00Z", body2, nil, "")
				if !tc.skipMaintainAfterOwnerEdit {
					maintain()
				}
				api(http.MethodGet, base+"/work-items", nil, &issues)
				var secondID tracker.NativeWorkItemID
				if tc.skipMaintainAfterOwnerEdit {
					testenv.WaitUntil(t, t.Context(), func() error {
						api(http.MethodGet, base+"/work-items", nil, &issues)
						for _, item := range issues.Items {
							if item.WorkItemID != ownerIssue.WorkItemID {
								secondID = item.WorkItemID
								return nil
							}
						}
						return errors.New("waiting for unlabeled second report")
					})
				} else {
					for _, item := range issues.Items {
						if item.WorkItemID != ownerIssue.WorkItemID {
							secondID = item.WorkItemID
						}
					}
				}
				if secondID == "" {
					t.Fatalf("unlabeled second report did not create Triage item: %+v", issues.Items)
				}
				var secondBefore tracker.NativeIssue
				api(http.MethodGet, base+"/work-items/"+string(secondID), nil, &secondBefore)
				if secondBefore.State != "Triage" {
					t.Fatalf("unlabeled second report state = %q, want Triage", secondBefore.State)
				}

				sendIssueWebhook("label-dup-20", "labeled", "I_def_20", 20, "2026-10-01T00:02:00Z", body2, []string{"detent:auto-fix"}, "detent:auto-fix")
				sendIssueWebhook("label-dup-20-replay", "labeled", "I_def_20", 20, "2026-10-01T00:02:00Z", body2, []string{"detent:auto-fix"}, "detent:auto-fix")
				maintain()

				api(http.MethodGet, base+"/work-items", nil, &issues)
				admittedOwners := 0
				for _, item := range issues.Items {
					var detail tracker.NativeIssue
					api(http.MethodGet, base+"/work-items/"+string(item.WorkItemID), nil, &detail)
					if detail.IssueContract != nil && len(detail.IssueContract.ConfirmedSections) > 0 {
						admittedOwners++
						if detail.WorkItemID != ownerIssue.WorkItemID {
							t.Fatalf("second repair owner admitted: %s (state=%s)", detail.WorkItemID, detail.State)
						}
					}
				}
				if admittedOwners != 1 {
					t.Fatalf("admitted repair owners = %d, want 1", admittedOwners)
				}
				var secondAfter tracker.NativeIssue
				api(http.MethodGet, base+"/work-items/"+string(secondID), nil, &secondAfter)
				if secondAfter.State != "Triage" || secondAfter.IssueContract != nil && len(secondAfter.IssueContract.ConfirmedSections) != 0 {
					t.Fatalf("second report mutated after deferred label: %+v, want Triage with no confirmed sections", secondAfter)
				}
				var afterOwner tracker.NativeIssue
				api(http.MethodGet, base+"/work-items/"+string(ownerIssue.WorkItemID), nil, &afterOwner)
				if afterOwner.State != tc.wantState || afterOwner.Priority == nil || *afterOwner.Priority != 3 || afterOwner.Revision != ownerIssue.Revision || afterOwner.LinkedSource == nil || afterOwner.LinkedSource.URL != fmt.Sprintf("https://github.com/%s/issues/19", repository) {
					t.Fatalf("owner intent mutated after deferred label: got %+v, want rev=%d state=%s priority=3 url=issues/19", afterOwner, ownerIssue.Revision, tc.wantState)
				}
				var ownerComments tracker.Page[tracker.NativeComment]
				api(http.MethodGet, base+"/work-items/"+string(ownerIssue.WorkItemID)+"/comments", nil, &ownerComments)
				if len(ownerComments.Items) != tc.wantComments {
					t.Fatalf("owner occurrence comments = %d, want %d", len(ownerComments.Items), tc.wantComments)
				}
				if tc.wantComments == 1 {
					commentBody := ownerComments.Items[0].Body
					for _, want := range []string{"Trusted-source CI admission override report:", fmt.Sprintf("https://github.com/%s/issues/20", repository), "github-actions[bot]", "detent:auto-fix"} {
						if !strings.Contains(commentBody, want) {
							t.Fatalf("occurrence comment %q missing %q", commentBody, want)
						}
					}
				}
				client.assertDone()
			})
		}
		t.Run("two untouched triage siblings admit one owner when labeled", func(t *testing.T) {
			t.Parallel()
			client := &scriptedRESTClient{t: t, steps: []restStep{
				{method: http.MethodGet, path: "/repos/" + repository + "/actions/runs/125/attempts/1", err: errors.New("actions verifier unavailable")},
				{method: http.MethodGet, path: "/repos/" + repository + "/actions/runs/126/attempts/1", err: errors.New("actions verifier unavailable")},
			}}
			service, err := openScheduledImportService(t, hubserver.Config{InitialAdminToken: []byte(token), GitHubWebhookSecret: []byte(secret), ImportBackend: hubgithub.NewImporter(client), ReconcileBackend: staticReconcileBackend{owner: owner, name: name}, WebhookMaintenanceInterval: time.Hour, Content: newContentStore(), Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := service.Close(); err != nil {
					t.Error(err)
				}
			})
			api := func(method, path string, input, output any) {
				t.Helper()
				raw, err := json.Marshal(input)
				if err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(method, path, bytes.NewReader(raw))
				request.Header.Set("Authorization", "Bearer "+token)
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				service.Handler().ServeHTTP(response, request)
				expected := http.StatusOK
				if method == http.MethodPost && strings.HasSuffix(path, "/projects") {
					expected = http.StatusCreated
				}
				if response.Code != expected {
					t.Fatalf("%s %s: %d %s", method, path, response.Code, response.Body.String())
				}
				if output != nil {
					if err := json.Unmarshal(response.Body.Bytes(), output); err != nil {
						t.Fatal(err)
					}
				}
			}
			var organizations tracker.Page[struct {
				ID tracker.OrganizationID `json:"organization_id"`
			}]
			api(http.MethodGet, "/api/v2/organizations", nil, &organizations)
			base := "/api/v2/organizations/" + string(organizations.Items[0].ID) + "/projects"
			var project tracker.NativeProject
			api(http.MethodPost, base, map[string]any{"idempotency_key": "project", "name": "Scheduled twin triage fixture", "grant_access": true, "states": []tracker.NativeState{{Name: "Backlog"}, {Name: "Blocked"}, {Name: "Triage"}, {Name: "Todo", Dispatchable: true}, {Name: "Done", Terminal: true}}}, &project)
			base += "/" + string(project.ID)
			api(http.MethodPost, base+"/integration/repository", map[string]string{"idempotency_key": "bind", "expected_revision": "1", "repository": repository}, nil)
			workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(definition + "\n## Scheduled CI repair contract\nNew verified GitHub Actions CI repair reports enter Todo with High priority.\n" + trustedRule + "\n" + strings.ReplaceAll(defaultCriteria, "## ", "### ")), Config: []byte("schema: 1\ntracker:\n  kind: hub_native\n  repository: " + repository + "\n  lanes:\n    - {name: Backlog, role: holding}\n    - {name: Blocked, role: holding}\n    - {name: Triage, role: holding}\n    - {name: Todo, role: active}\n    - {name: Done, role: terminal}\n"), HasConfig: true, ConfigPath: "detent.yaml"})
			if err != nil {
				t.Fatal(err)
			}
			workflow.Definition.Revision = sha
			descriptor, err := config.ResolvePolicy(workflow)
			if err != nil {
				t.Fatal(err)
			}
			api(http.MethodPut, base+"/policy", policy.Change{Policy: descriptor}, nil)
			evidence1 := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("d", 64), RunID: "125", RunAttempt: "1", JobID: "458", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/125/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/458", HeadSHA: sha, Conclusion: "failure"}
			body1 := issueorigin.Stamp(defaultCriteria+"\n\n## Diagnostic evidence\nSibling one.", issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence1.RunURL, Fingerprint: "scheduled-verify-twin"}) + evidence1.Stamp()
			evidence2 := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("e", 64), RunID: "126", RunAttempt: "1", JobID: "459", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/126/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/459", HeadSHA: sha, Conclusion: "failure"}
			body2 := issueorigin.Stamp(defaultCriteria+"\n\n## Diagnostic evidence\nSibling two.", issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence2.RunURL, Fingerprint: "scheduled-verify-twin"}) + evidence2.Stamp()
			sendIssueWebhook := func(delivery, action, nodeID string, number int, updatedAt, issueBody string, labels []string, addedLabel string) {
				t.Helper()
				webhookLabels := make([]map[string]string, 0, len(labels))
				for _, label := range labels {
					webhookLabels = append(webhookLabels, map[string]string{"name": label})
				}
				bodyMap := map[string]any{
					"action":     action,
					"repository": map[string]any{"node_id": "R_example", "name": name, "full_name": repository, "owner": map[string]string{"login": owner}},
					"issue":      map[string]any{"node_id": nodeID, "number": number, "title": "Scheduled Verify failure", "body": issueBody, "html_url": fmt.Sprintf("https://github.com/%s/issues/%d", repository, number), "state": "open", "user": map[string]string{"login": "github-actions[bot]"}, "labels": webhookLabels, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": updatedAt},
				}
				if addedLabel != "" {
					bodyMap["label"] = map[string]string{"name": addedLabel}
				}
				payload, err := json.Marshal(bodyMap)
				if err != nil {
					t.Fatal(err)
				}
				signature := hmac.New(sha256.New, []byte(secret))
				if _, err := signature.Write(payload); err != nil {
					t.Fatal(err)
				}
				request := httptest.NewRequest(http.MethodPost, "/api/v1/webhooks/github", bytes.NewReader(payload))
				request.Header.Set("X-GitHub-Delivery", delivery)
				request.Header.Set("X-GitHub-Event", "issues")
				request.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(signature.Sum(nil)))
				request.Header.Set("Content-Type", "application/json")
				response := httptest.NewRecorder()
				service.Handler().ServeHTTP(response, request)
				if response.Code != http.StatusAccepted {
					t.Fatalf("webhook %s: %d %s", delivery, response.Code, response.Body.String())
				}
			}
			maintain := func() {
				t.Helper()
				tenant := hubmaintenance.Tenant{Organization: "org_example", Generation: 1}
				pageBudget := hubmaintenance.Budget{Items: hubmaintenance.ItemLimit, Bytes: hubmaintenance.ByteLimit}
				for range 64 {
					worked, err := service.WorkItemPageMaintenanceFeature().Step(pageBudget.Context(t.Context(), tenant), tenant, pageBudget)
					if err != nil {
						t.Fatal(err)
					}
					if !worked.Progress {
						break
					}
				}
				var cursor tracker.NativeWorkItemID
				for range 64 {
					maintenanceContext := (hubmaintenance.Budget{Items: 10, Bytes: hubserver.BoardMaintenanceBytes}).Context(t.Context(), tenant)
					next, more, err := service.MaintainBoardRecord(maintenanceContext, "org_example", cursor)
					if err != nil {
						t.Fatal(err)
					}
					cursor = next
					if !more {
						return
					}
				}
			}
			sendIssueWebhook("open-twin-21", "opened", "I_twin_21", 21, "2026-10-01T00:00:00Z", body1, nil, "")
			sendIssueWebhook("open-twin-22", "opened", "I_twin_22", 22, "2026-10-01T00:01:00Z", body2, nil, "")
			maintain()

			sendIssueWebhook("label-twin-21", "labeled", "I_twin_21", 21, "2026-10-01T00:02:00Z", body1, []string{"detent:auto-fix"}, "detent:auto-fix")
			sendIssueWebhook("label-twin-22", "labeled", "I_twin_22", 22, "2026-10-01T00:03:00Z", body2, []string{"detent:auto-fix"}, "detent:auto-fix")
			maintain()

			var issues tracker.Page[tracker.NativeIssue]
			api(http.MethodGet, base+"/work-items", nil, &issues)
			if len(issues.Items) != 2 {
				t.Fatalf("work items = %d, want 2", len(issues.Items))
			}
			var admittedOwner tracker.NativeIssue
			admittedCount := 0
			for _, item := range issues.Items {
				var detail tracker.NativeIssue
				api(http.MethodGet, base+"/work-items/"+string(item.WorkItemID), nil, &detail)
				if detail.State == "Todo" {
					admittedCount++
					admittedOwner = detail
				}
			}
			if admittedCount != 1 {
				t.Fatalf("admitted Todo owners = %d, want 1", admittedCount)
			}
			var ownerComments tracker.Page[tracker.NativeComment]
			api(http.MethodGet, base+"/work-items/"+string(admittedOwner.WorkItemID)+"/comments", nil, &ownerComments)
			if len(ownerComments.Items) != 1 {
				t.Fatalf("admitted owner occurrence comments = %d, want 1", len(ownerComments.Items))
			}
			client.assertDone()
		})
	})
}

func newContentStore() entryauthority.ContentHandler {
	var contentMu sync.Mutex
	contentObjects := make(map[string][]byte)
	return func(ctx context.Context, request entryauthority.ContentRequest) ([]byte, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if err := request.Reference.Validate(request.Organization); err != nil {
			return nil, err
		}
		contentMu.Lock()
		defer contentMu.Unlock()
		if request.Write {
			contentObjects[request.Reference.Key] = bytes.Clone(request.Data)
			return nil, nil
		}
		data, found := contentObjects[request.Reference.Key]
		if !found {
			return nil, errors.New("archive unavailable")
		}
		return bytes.Clone(data), nil
	}
}
