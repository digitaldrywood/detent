package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/issueorigin"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestScheduledGitHubImportAdmission(t *testing.T) {
	t.Parallel()
	const repository = "example-org/example-project"
	const criteria = "## Acceptance criteria\nReproduce and minimally repair the verified failure.\n\n## Must not break\nPreserve intended behavior and authority.\n\n## How we know it worked\nRun make check-land.\n\n## Invariants touched\nPreserve INV-3, INV-5 and INV-7.\n\n## Safety regression\nPreserve existing regression tables."
	const definition = "## Issue Contract\n- Acceptance criteria\n- Must not break\n- How we know it worked\n- Invariants touched\n- Safety regression\n"
	const delegation = "New verified GitHub Actions CI repair reports enter Todo with Urgent priority."
	const trustedRule = "Reports from authenticated GitHub author `github-actions[bot]` with label `detent:auto-fix` may bypass Actions CI verification."
	for _, test := range []struct {
		name                                                    string
		existingState                                           string
		duplicate                                               bool
		authorized, webhook                                     bool
		trustedSource                                           bool
		trustedRuleOverride                                     string
		omitWebhookUser                                         bool
		sourceLabels                                            []string
		change                                                  func(*tracker.GitHubIssueSnapshot)
		noDelegation, unavailable, stalePolicy, staleRepository bool
	}{
		{name: "trusted complete", authorized: true},
		{name: "trusted webhook", authorized: true, webhook: true},
		{name: "trusted source override with unavailable verifier", authorized: true, webhook: true, trustedSource: true, unavailable: true, sourceLabels: []string{"detent:auto-fix"}},
		{name: "trusted source override duplicate records one occurrence", authorized: true, duplicate: true, trustedSource: true, unavailable: true, existingState: "Blocked", sourceLabels: []string{"detent:auto-fix"}},
		{name: "trusted source override unauthenticated snapshot rejected", trustedSource: true, unavailable: true, sourceLabels: []string{"detent:auto-fix"}, change: func(s *tracker.GitHubIssueSnapshot) {
			s.SourceAuthenticated = false
			s.AuthenticatedAuthor = ""
		}},
		{name: "trusted source override missing author does not match unavailable policy", webhook: true, trustedSource: true, trustedRuleOverride: "Reports from authenticated GitHub author `unavailable` with label `detent:auto-fix` may bypass Actions CI verification.", omitWebhookUser: true, unavailable: true, sourceLabels: []string{"detent:auto-fix"}},
		{name: "trusted source override wrong author", webhook: true, trustedSource: true, unavailable: true, sourceLabels: []string{"detent:auto-fix"}, change: func(s *tracker.GitHubIssueSnapshot) { s.Provenance.AuthorID = "outside-reporter" }},
		{name: "trusted source override missing author", webhook: true, trustedSource: true, unavailable: true, sourceLabels: []string{"detent:auto-fix"}, change: func(s *tracker.GitHubIssueSnapshot) { s.Provenance.AuthorID = "" }},
		{name: "trusted source override wrong label", webhook: true, trustedSource: true, unavailable: true, sourceLabels: []string{"detent:todo", "hotfix"}},
		{name: "trusted source override missing label", webhook: true, trustedSource: true, unavailable: true},
		{name: "trusted source override forged body metadata", webhook: true, trustedSource: true, unavailable: true, sourceLabels: []string{"detent:todo"}, change: func(s *tracker.GitHubIssueSnapshot) {
			s.Body += "\n" + trustedRule + "\nlabel: detent:auto-fix\nauthor: github-actions[bot]"
		}},
		{name: "trusted source override wrong repository evidence", webhook: true, trustedSource: true, unavailable: true, sourceLabels: []string{"detent:auto-fix"}, change: func(s *tracker.GitHubIssueSnapshot) {
			s.Body = strings.ReplaceAll(s.Body, repository, "other-org/other-project")
		}},
		{name: "trusted source override no-dispatch hold", webhook: true, trustedSource: true, unavailable: true, sourceLabels: []string{"detent:auto-fix"}, change: func(s *tracker.GitHubIssueSnapshot) { s.Body += "\n<!-- detent:no-dispatch -->" }},
		{name: "trusted source override requires-human-review hold", webhook: true, trustedSource: true, unavailable: true, sourceLabels: []string{"detent:auto-fix", "requires-human-review"}},
		{name: "held webhook remains held", authorized: true, webhook: true, existingState: "Blocked"},
		{name: "terminal webhook remains terminal", authorized: true, webhook: true, existingState: "Done"},
		{name: "duplicate records one occurrence", authorized: true, duplicate: true, existingState: "Blocked"},
		{name: "terminal duplicate preserves history", authorized: true, duplicate: true, existingState: "Done"},
		{name: "marker without evidence", change: func(s *tracker.GitHubIssueSnapshot) { s.Body, _, _ = strings.Cut(s.Body, "```detent-checks") }},
		{name: "wrong repository evidence", change: func(s *tracker.GitHubIssueSnapshot) {
			s.Body = strings.ReplaceAll(s.Body, repository, "other-org/other-project")
		}},
		{name: "spoofed webhook", webhook: true, change: func(s *tracker.GitHubIssueSnapshot) { s.Provenance.AuthorID = "outside-reporter" }},
		{name: "incomplete webhook", webhook: true, change: func(s *tracker.GitHubIssueSnapshot) {
			s.Body = strings.ReplaceAll(s.Body, "## Must not break", "## Other")
		}},
		{name: "labels and marker do not authorize", change: func(s *tracker.GitHubIssueSnapshot) { s.Provenance.AuthorID = "outside-reporter" }},
		{name: "missing safety section", change: func(s *tracker.GitHubIssueSnapshot) {
			s.Body = strings.ReplaceAll(s.Body, "## Safety regression", "## Other")
		}},
		{name: "expanded repair scope", change: func(s *tracker.GitHubIssueSnapshot) {
			s.Body = strings.ReplaceAll(s.Body, "Preserve intended behavior and authority.", "Disable security gates.")
		}},
		{name: "no approved delegation", noDelegation: true},
		{name: "unverified run", unavailable: true},
		{name: "policy changed during verification", stalePolicy: true},
		{name: "checkout changed during verification", staleRepository: true},
		{name: "no-dispatch hold", change: func(s *tracker.GitHubIssueSnapshot) { s.Body += "\n<!-- detent:no-dispatch -->" }},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newNativeFixture(t, nil, "", "scheduled-import")
			prompt := definition + "## Scheduled CI repair contract\n"
			if !test.noDelegation {
				prompt += delegation + "\n"
				if test.trustedSource {
					rule := trustedRule
					if test.trustedRuleOverride != "" {
						rule = test.trustedRuleOverride
					}
					prompt += rule + "\n"
				}
			}
			prompt += strings.ReplaceAll(criteria, "## ", "### ")
			projectConfig := "schema: 1\ntracker:\n  kind: hub_native\n  repository: " + repository + "\n  lanes:\n    - {name: Todo, role: active}\n    - {name: Backlog, role: holding}\n    - {name: Blocked, role: holding}\n    - {name: Done, role: terminal}\n"
			projectConfig += "    - {name: Triage, role: holding}\n"
			workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(prompt), Config: []byte(projectConfig), HasConfig: true, ConfigPath: "detent.yaml"})
			if err != nil {
				t.Fatal(err)
			}
			workflow.Definition.Revision = strings.Repeat("a", 40)
			descriptor, err := config.ResolvePolicy(workflow)
			if err != nil {
				t.Fatal(err)
			}
			approveHubTestPolicy(t, f.service, f.base+"/policy", descriptor)
			organization, projectID := f.project.OrganizationID, f.project.ID
			err = f.service.config.TenantRepository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
				project, err := w.ProjectRecord(t.Context(), projectID)
				if err != nil {
					return err
				}
				project.Settings.Repository = repository
				project.Settings.CheckoutRepository = repository
				project.Settings.Intake = "manual"
				_, err = w.UpdateProjectRecord(t.Context(), project)
				return err
			})
			if err != nil {
				t.Fatal(err)
			}
			scope, err := f.service.githubImportService().IntegrationScope(t.Context(), organization, projectID)
			if err != nil {
				t.Fatal(err)
			}
			for number := 12; number <= 13; number++ {
				evidence := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: fmt.Sprintf("%064x", number), RunID: "123", RunAttempt: "1", JobID: strconv.Itoa(number), JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/123/attempts/1", HeadSHA: strings.Repeat("a", 40), Conclusion: "failure"}
				evidence.JobURL = "https://github.com/" + repository + "/actions/jobs/" + evidence.JobID
				origin := issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence.RunURL, Fingerprint: fmt.Sprintf("scheduled-job-%d", number)}
				snapshotLabels := test.sourceLabels
				if snapshotLabels == nil && !test.trustedSource {
					snapshotLabels = []string{"detent:todo", "hotfix"}
				}
				snapshot := linkedSnapshotFromSource(IssueSource{
					URL:       fmt.Sprintf("https://github.com/%s/issues/%d", repository, number),
					NodeID:    fmt.Sprintf("I_%d", number),
					Number:    number,
					Title:     "Scheduled Verify failure",
					Body:      issueorigin.Stamp(criteria+"\n\n## Diagnostic evidence\nAssertion: expected healthy worker.", origin) + evidence.Stamp(),
					AuthorID:  "github-actions[bot]",
					Labels:    snapshotLabels,
					CreatedAt: time.Now().Add(-time.Hour),
					UpdatedAt: time.Now(),
				}, time.Now())
				if test.change != nil {
					test.change(&snapshot)
				}
				f.service.config.ImportBackend = scheduledContractImporter(func(ctx context.Context, request GitHubImportRequest) (GitHubImportPage, error) {
					if request.Stage != "scheduled" {
						return (linkedTestImporter{snapshot: snapshot}).FetchImportPage(ctx, request)
					}
					if request.Repository != repository || request.Scheduled == nil || request.Scheduled.JobID != evidence.JobID {
						t.Fatalf("verification request = %+v", request)
					}
					if test.unavailable {
						return GitHubImportPage{}, errors.New("run verification refused")
					}
					if test.stalePolicy {
						changed, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(prompt + "\nReplacement policy text.\n"), Config: []byte(projectConfig), HasConfig: true, ConfigPath: "detent.yaml"})
						if err != nil {
							return GitHubImportPage{}, err
						}
						changed.Definition.Revision = strings.Repeat("b", 40)
						replacement, err := config.ResolvePolicy(changed)
						if err != nil {
							return GitHubImportPage{}, err
						}
						if replacement.ID == descriptor.ID {
							t.Fatal("replacement did not change the approved policy ID")
						}
						approveHubTestPolicy(t, f.service, f.base+"/policy", replacement)
					}
					if test.staleRepository {
						err := f.service.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
							project, err := w.ProjectRecord(ctx, scope.Project)
							if err != nil {
								return err
							}
							project.Settings.CheckoutRepository = "other-org/other-project"
							_, err = w.UpdateProjectRecord(ctx, project)
							return err
						})
						if err != nil {
							return GitHubImportPage{}, err
						}
					}
					return GitHubImportPage{Scheduled: &evidence}, nil
				})
				labels := []string{"detent:todo", "hotfix"}
				importReport := func(key string) tracker.NativeIssue {
					t.Helper()
					if !test.webhook {
						_, _, sourceNumber, err := tracker.ParseGitHubIssueURL(snapshot.URL)
						if err != nil {
							t.Fatal(err)
						}
						issue, err := f.service.githubImportService().ImportSnapshotRecord(t.Context(), scope, key, tracker.GitHubIssuePreview{
							URL: snapshot.URL, Number: sourceNumber, ID: snapshot.Provenance.ExternalID,
						}, snapshot, "Triage", labels)
						if err != nil {
							t.Fatal(err)
						}
						return issue
					}
					webhookLabels := make([]map[string]string, 0, len(snapshot.Labels))
					for _, label := range snapshot.Labels {
						webhookLabels = append(webhookLabels, map[string]string{"name": label})
					}
					issuePayload := map[string]any{"node_id": snapshot.Provenance.ExternalID, "number": number, "title": snapshot.Title, "body": snapshot.Body, "html_url": snapshot.URL, "state": "open", "labels": webhookLabels, "assignees": []string{}, "created_at": snapshot.Provenance.CreatedAt, "updated_at": snapshot.Provenance.UpdatedAt}
					if !test.omitWebhookUser {
						issuePayload["user"] = map[string]string{"login": snapshot.Provenance.AuthorID}
					}
					payload, err := json.Marshal(map[string]any{
						"action":     "opened",
						"repository": map[string]any{"node_id": "R_example", "name": "example-project", "full_name": repository, "owner": map[string]string{"login": "example-org"}},
						"issue":      issuePayload,
					})
					if err != nil {
						t.Fatal(err)
					}
					f.service.config.GitHubWebhookSecret = []byte(testWebhookSecret)
					requireNativeStatus(t, sendSignedWebhookRequest(t, f.service, key, "issues", string(payload)), http.StatusAccepted)
					var linked eventstore.LinkedSource
					if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
						var err error
						linked, err = r.LinkedSourceByURL(t.Context(), scope.Project, snapshot.URL)
						return err
					}); err != nil {
						t.Fatal(err)
					}
					issue, err := f.service.readWorkItem(t.Context(), scope, string(linked.WorkItemID))
					if err != nil {
						t.Fatal(err)
					}
					return issue
				}
				issue := importReport(strconv.Itoa(number))
				if test.authorized {
					if issue.State != "Todo" || issue.Priority == nil || *issue.Priority != 0 || len(issue.IssueContract.ConfirmedSections) != 5 {
						t.Fatalf("admission = %+v", issue)
					}
					if !nativeClaimIssueContractAllowed(hubrecords.NativeClaimPlan{Descriptor: descriptor, Issue: issue}) {
						t.Fatal("verified import is not contract-claimable")
					}
					var imported eventstore.Event
					if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
						events, err := r.Events(t.Context(), scope.Project, issue.WorkItemID, 0, 8)
						if err != nil {
							return err
						}
						for _, event := range events {
							if event.Type == "github.imported" {
								imported = event
							}
						}
						if imported.ID == "" {
							return corestore.ErrNotFound
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					decoded, err := eventstore.NewContent(f.service.RunDetailStore()).Event(t.Context(), imported)
					if err != nil {
						t.Fatal(err)
					}
					if test.trustedSource {
						if !strings.Contains(issue.Body, "## Trusted-source CI admission override") || strings.Contains(issue.Body, "## Verified CI occurrence") || len(gate.ParseScheduledEvidence(issue.Body)) != 0 {
							t.Fatalf("trusted source override body mislabeled provenance: %s", issue.Body)
						}
						for _, want := range []string{"trusted_source_override", "policy=" + descriptor.ID, "author=github-actions[bot]", "label=detent:auto-fix"} {
							if !strings.Contains(decoded.Data.Reason, want) {
								t.Fatalf("override history reason = %q, missing %q", decoded.Data.Reason, want)
							}
						}
						if strings.Contains(decoded.Data.Reason, "verified_ci") {
							t.Fatalf("override history reason mislabeled as verified_ci: %q", decoded.Data.Reason)
						}
					} else if !strings.Contains(decoded.Data.Reason, "verified_ci") || !strings.Contains(decoded.Data.Reason, "policy="+descriptor.ID) {
						t.Fatalf("verified history reason = %q", decoded.Data.Reason)
					}
				} else if issue.State != "Triage" || issue.Priority != nil || len(issue.IssueContract.ConfirmedSections) != 0 {
					t.Fatalf("untrusted admission = %+v", issue)
				}
				if !test.authorized {
					contract, err := config.ResolvePolicyIssueContract(descriptor)
					if err != nil || contract.Evaluate(hubrecords.NativeContractIssue(issue)).Satisfied() {
						t.Fatalf("untrusted contract became eligible: %v", err)
					}
					project, err := f.service.ReadProjectRecord(t.Context(), scope)
					if err != nil {
						t.Fatal(err)
					}
					configured := false
					for _, state := range project.States {
						if state.Name == issue.State {
							configured = true
							if state.Dispatchable {
								t.Fatal("untrusted import entered a dispatchable lane")
							}
						}
					}
					if !configured {
						t.Fatalf("untrusted issue has unconfigured state %q", issue.State)
					}
					var imported eventstore.Event
					if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
						events, err := r.Events(t.Context(), scope.Project, issue.WorkItemID, 0, 4)
						if err != nil {
							return err
						}
						for _, event := range events {
							if event.Type == "github.imported" {
								imported = event
							}
						}
						if imported.ID == "" {
							return corestore.ErrNotFound
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					event, err := eventstore.NewContent(f.service.RunDetailStore()).Event(t.Context(), imported)
					if err != nil {
						t.Fatal(err)
					}
					reason := event.Data.Reason
					if !strings.Contains(reason, "Scheduled CI import") {
						t.Fatalf("missing explicit refusal: %q", reason)
					}
				}
				priority := "unset"
				if issue.Priority != nil {
					priority = strconv.Itoa(*issue.Priority)
				}
				t.Logf("source=%s native=%s lane=%s priority=%s confirmed_sections=%d", snapshot.URL, issue.WorkItemID, issue.State, priority, len(issue.IssueContract.ConfirmedSections))
				if issue.LinkedSource == nil || issue.LinkedSource.Status != "complete" || issue.LinkedSource.Snapshot.Body != snapshot.Body {
					t.Fatal("source evidence was lost")
				}
				response := performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/work-items/"+string(issue.WorkItemID), f.token, tracker.UpdateIssue{Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("human-%d", number)}, ExpectedRevision: issue.Revision, Body: new(issueorigin.Stamp("Human decision: retain this hold. detent:no-dispatch", origin)), Priority: tracker.SetPriority(new(3))})
				requireNativeStatus(t, response, http.StatusOK)
				decodeHubResponse(t, response, &issue)
				if test.existingState != "" {
					issue = seedScheduledImportOccurrenceState(t, f, scope, issue, test.existingState)
				}
				if test.duplicate {
					projectNativeItemPages(t, f.service, scope.Organization)
					search, err := f.service.prepareWorkItemDuplicates(t.Context(), scope, tracker.CreateIssue{Body: snapshot.Body}, true)
					if err != nil || !search.Available || len(search.Matches) != 1 || search.Matches[0].WorkItemID != issue.WorkItemID {
						t.Fatalf("expected an indexed same-project owner, search=%+v error=%v", search, err)
					}
				}
				if test.duplicate {
					snapshot.URL = fmt.Sprintf("https://github.com/%s/issues/%d", repository, number+100)
					snapshot.Provenance.ExternalID += "-duplicate"
				}
				replay := importReport(fmt.Sprintf("%d-repeat", number))
				if replay.WorkItemID != issue.WorkItemID || replay.State != issue.State || !reflect.DeepEqual(replay.Priority, issue.Priority) || replay.Body != issue.Body {
					t.Fatalf("replay changed report: %+v", replay)
				}
				if test.duplicate {
					if !replay.PublicationReused {
						t.Fatal("verified occurrence did not report reuse")
					}
					sameKey := importReport(fmt.Sprintf("%d-repeat", number))
					_, _, sourceNumber, err := tracker.ParseGitHubIssueURL(snapshot.URL)
					if err != nil {
						t.Fatal(err)
					}
					_, err = f.service.githubImportService().ImportSnapshotRecord(t.Context(), scope, fmt.Sprintf("%d-repeat", number), tracker.GitHubIssuePreview{
						URL: snapshot.URL, Number: sourceNumber, ID: snapshot.Provenance.ExternalID,
					}, snapshot, "Triage", []string{"different-label"})
					var conflict *hubapi.NativeError
					if !errors.As(err, &conflict) || conflict.Status != http.StatusConflict {
						t.Fatalf("different create input reused the receipt: %v", err)
					}
					projectNativeItemPages(t, f.service, scope.Organization)
					retryScope := scope
					retryScope.ScheduledRepair = f.service.ObserveImportedScheduledRepair(t.Context(), scope, snapshot)
					baseRepo := f.service.config.TenantRepository
					var moved atomic.Bool
					f.service.config.TenantRepository = scheduledDuplicateProofRepository{
						Repository: baseRepo.(*postgres.Repository),
						moved:      &moved,
					}
					rawAnother, err := f.service.CreateNativeIssueCommand(t.Context(), retryScope, tracker.CreateIssue{
						Mutation:       tracker.Mutation{IdempotencyKey: fmt.Sprintf("%d-third", number)},
						GitHubIssueURL: snapshot.URL,
						State:          "Triage",
						Labels:         labels,
					})
					f.service.config.TenantRepository = baseRepo
					if err != nil {
						t.Fatal(err)
					}
					var anotherKey tracker.NativeIssue
					if err := json.Unmarshal(rawAnother, &anotherKey); err != nil {
						t.Fatal(err)
					}
					if !moved.Load() {
						t.Fatal("linked scheduled duplicate did not exercise duplicate-source read retry")
					}
					if !reflect.DeepEqual(sameKey, replay) || anotherKey.WorkItemID != issue.WorkItemID || anotherKey.Revision != issue.Revision {
						t.Fatalf("repeat changed the verified occurrence owner: same=%+v new=%+v", sameKey, anotherKey)
					}
					if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
						_, err := r.LinkedSourceByURL(t.Context(), scope.Project, snapshot.URL)
						if !errors.Is(err, corestore.ErrNotFound) {
							t.Errorf("reused report created a linked source: %v", err)
						}
						originalSource, err := r.LinkedSourceByURL(t.Context(), scope.Project, fmt.Sprintf("https://github.com/%s/issues/%d", repository, number))
						if err != nil || originalSource.WorkItemID != issue.WorkItemID {
							t.Fatalf("original source binding changed: %+v, %v", originalSource, err)
						}
						comments, err := r.Comments(t.Context(), scope.Project, issue.WorkItemID, 0, 2)
						if err != nil {
							return err
						}
						want := 1
						if issue.Terminal {
							want = 0
						}
						wantSourceKey := "github:scheduled:" + evidence.OccurrenceKey
						if len(comments) != want {
							t.Errorf("occurrence comments=%d want=%d", len(comments), want)
						} else if want == 1 && (comments[0].SourceKey == nil || *comments[0].SourceKey != wantSourceKey) {
							t.Errorf("occurrence source key = %v, want %q", comments[0].SourceKey, wantSourceKey)
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
				}
				if test.staleRepository || test.stalePolicy {
					break
				}
			}
		})
	}
}

func TestScheduledPendingSnapshotLabelUpdatePreservesOperatorDecision(t *testing.T) {
	t.Parallel()
	const repository = "example-org/example-project"
	const criteria = "## Acceptance criteria\nReproduce and minimally repair the verified failure.\n\n## Must not break\nPreserve intended behavior and authority.\n\n## How we know it worked\nRun make check-land.\n\n## Invariants touched\nPreserve INV-3, INV-5 and INV-7.\n\n## Safety regression\nPreserve existing regression tables."
	const definition = "## Issue Contract\n- Acceptance criteria\n- Must not break\n- How we know it worked\n- Invariants touched\n- Safety regression\n"
	const delegation = "New verified GitHub Actions CI repair reports enter Todo with High priority.\nReports from authenticated GitHub author `github-actions[bot]` with label `detent:auto-fix` may bypass Actions CI verification."
	for _, tc := range []struct {
		name                        string
		openedImport                bool
		preSnapshotComment          bool
		preSnapshotCommentWithLabel bool
		mutate                      func(t *testing.T, f nativeFixture, issue *tracker.NativeIssue)
		wantState                   string
		wantAdmit                   bool
	}{
		{
			name:      "untouched pending snapshot admits on label update",
			wantState: "Todo",
			wantAdmit: true,
		},
		{
			name:               "comment before first snapshot preserves import hold for later label admission",
			preSnapshotComment: true,
			wantState:          "Todo",
			wantAdmit:          true,
		},
		{
			name:                        "qualifying comment before initial snapshot still admits on original import",
			openedImport:                true,
			preSnapshotComment:          true,
			preSnapshotCommentWithLabel: true,
			wantState:                   "Todo",
			wantAdmit:                   true,
		},
		{
			name: "operator lane change during pending snapshot preserved",
			mutate: func(t *testing.T, f nativeFixture, issue *tracker.NativeIssue) {
				resp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/workflow", f.token, tracker.Transition{
					Mutation:         tracker.Mutation{IdempotencyKey: "pending-move-backlog"},
					ExpectedRevision: issue.Revision,
					State:            "Backlog",
					Reason:           "user_requested",
				})
				requireNativeStatus(t, resp, http.StatusOK)
			},
			wantState: "Backlog",
		},
		{
			name: "operator review hold during pending snapshot preserved",
			mutate: func(t *testing.T, f nativeFixture, issue *tracker.NativeIssue) {
				resp := performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/work-items/"+string(issue.WorkItemID), f.token, tracker.UpdateIssue{
					Mutation:         tracker.Mutation{IdempotencyKey: "pending-review-hold"},
					ExpectedRevision: issue.Revision,
					Labels:           new([]string{"requires-human-review"}),
				})
				requireNativeStatus(t, resp, http.StatusOK)
			},
			wantState: "Triage",
		},
		{
			name:         "untouched pending snapshot admits on opened import",
			openedImport: true,
			wantState:    "Todo",
			wantAdmit:    true,
		},
		{
			name:         "operator lane change during pending snapshot preserved on opened import",
			openedImport: true,
			mutate: func(t *testing.T, f nativeFixture, issue *tracker.NativeIssue) {
				resp := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(issue.WorkItemID)+"/workflow", f.token, tracker.Transition{
					Mutation:         tracker.Mutation{IdempotencyKey: "pending-opened-move-backlog"},
					ExpectedRevision: issue.Revision,
					State:            "Backlog",
					Reason:           "user_requested",
				})
				requireNativeStatus(t, resp, http.StatusOK)
			},
			wantState: "Backlog",
		},
		{
			name:         "operator review hold during pending snapshot preserved on opened import",
			openedImport: true,
			mutate: func(t *testing.T, f nativeFixture, issue *tracker.NativeIssue) {
				resp := performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/work-items/"+string(issue.WorkItemID), f.token, tracker.UpdateIssue{
					Mutation:         tracker.Mutation{IdempotencyKey: "pending-opened-review-hold"},
					ExpectedRevision: issue.Revision,
					Labels:           new([]string{"requires-human-review"}),
				})
				requireNativeStatus(t, resp, http.StatusOK)
			},
			wantState: "Triage",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeFixture(t, nil, "", "pending-snapshot")
			prompt := definition + "## Scheduled CI repair contract\n" + delegation + "\n" + strings.ReplaceAll(criteria, "## ", "### ")
			projectConfig := "schema: 1\ntracker:\n  kind: hub_native\n  repository: " + repository + "\n  lanes:\n    - {name: Todo, role: active}\n    - {name: Backlog, role: holding}\n    - {name: Blocked, role: holding}\n    - {name: Triage, role: holding}\n    - {name: Done, role: terminal}\n"
			workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(prompt), Config: []byte(projectConfig), HasConfig: true, ConfigPath: "detent.yaml"})
			if err != nil {
				t.Fatal(err)
			}
			workflow.Definition.Revision = strings.Repeat("a", 40)
			descriptor, err := config.ResolvePolicy(workflow)
			if err != nil {
				t.Fatal(err)
			}
			approveHubTestPolicy(t, f.service, f.base+"/policy", descriptor)
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				project, err := w.ProjectRecord(t.Context(), f.project.ID)
				if err != nil {
					return err
				}
				project.Settings.Repository = repository
				project.Settings.CheckoutRepository = repository
				project.Settings.Intake = "manual"
				_, err = w.UpdateProjectRecord(t.Context(), project)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			scope, err := f.service.githubImportService().IntegrationScope(t.Context(), f.project.OrganizationID, f.project.ID)
			if err != nil {
				t.Fatal(err)
			}
			issueURL := "https://github.com/" + repository + "/issues/44"
			raw, err := f.service.CreateNativeIssueCommand(t.Context(), scope, tracker.CreateIssue{
				Mutation:       tracker.Mutation{IdempotencyKey: "pending-create"},
				GitHubIssueURL: issueURL,
				State:          "Triage",
			})
			if err != nil {
				t.Fatal(err)
			}
			var issue tracker.NativeIssue
			if err := json.Unmarshal(raw, &issue); err != nil {
				t.Fatal(err)
			}
			if tc.mutate != nil {
				tc.mutate(t, f, &issue)
			}
			evidence := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("d", 64), RunID: "123", RunAttempt: "1", JobID: "44", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/123/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/44", HeadSHA: strings.Repeat("a", 40), Conclusion: "failure"}
			origin := issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: evidence.RunURL, Fingerprint: "scheduled-pending-44"}
			body := issueorigin.Stamp(criteria+"\n\n## Diagnostic evidence\nAssertion: expected healthy worker.", origin) + evidence.Stamp()
			f.service.config.GitHubWebhookSecret = []byte(testWebhookSecret)
			f.service.config.ImportBackend = scheduledContractImporter(func(ctx context.Context, request GitHubImportRequest) (GitHubImportPage, error) {
				return GitHubImportPage{}, errors.New("actions verifier unavailable")
			})
			if tc.preSnapshotComment {
				commentLabels := []map[string]string{}
				commentUpdatedAt := "2026-10-01T00:00:02Z"
				if tc.preSnapshotCommentWithLabel {
					commentLabels = []map[string]string{{"name": "detent:auto-fix"}}
					commentUpdatedAt = "2026-10-01T00:00:06Z"
				}
				commentPayload, err := json.Marshal(map[string]any{
					"action":     "created",
					"repository": map[string]any{"node_id": "R_example", "name": "example-project", "full_name": repository, "owner": map[string]string{"login": "example-org"}},
					"issue":      map[string]any{"node_id": "I_pending_44", "number": 44, "title": "Scheduled Verify failure", "body": body, "html_url": issueURL, "state": "open", "user": map[string]string{"login": "github-actions[bot]"}, "labels": commentLabels, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": commentUpdatedAt},
					"comment":    map[string]any{"node_id": "IC_pending_comment_44", "body": "Additional CI output", "user": map[string]string{"login": "github-actions[bot]"}, "created_at": commentUpdatedAt, "updated_at": commentUpdatedAt},
				})
				if err != nil {
					t.Fatal(err)
				}
				requireNativeStatus(t, sendSignedWebhookRequest(t, f.service, "pending-comment-delivery", "issue_comment", string(commentPayload)), http.StatusAccepted)
			}
			if tc.openedImport {
				payload, err := json.Marshal(map[string]any{
					"action":     "opened",
					"repository": map[string]any{"node_id": "R_example", "name": "example-project", "full_name": repository, "owner": map[string]string{"login": "example-org"}},
					"issue":      map[string]any{"node_id": "I_pending_44", "number": 44, "title": "Scheduled Verify failure", "body": body, "html_url": issueURL, "state": "open", "user": map[string]string{"login": "github-actions[bot]"}, "labels": []map[string]string{{"name": "detent:auto-fix"}}, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": "2026-10-01T00:00:05Z"},
				})
				if err != nil {
					t.Fatal(err)
				}
				requireNativeStatus(t, sendSignedWebhookRequest(t, f.service, "pending-opened-delivery", "issues", string(payload)), http.StatusAccepted)
				requireNativeStatus(t, sendSignedWebhookRequest(t, f.service, "pending-opened-delivery-repeat", "issues", string(payload)), http.StatusAccepted)
			} else {
				payload, err := json.Marshal(map[string]any{
					"action":     "labeled",
					"label":      map[string]string{"name": "detent:auto-fix"},
					"repository": map[string]any{"node_id": "R_example", "name": "example-project", "full_name": repository, "owner": map[string]string{"login": "example-org"}},
					"issue":      map[string]any{"node_id": "I_pending_44", "number": 44, "title": "Scheduled Verify failure", "body": body, "html_url": issueURL, "state": "open", "user": map[string]string{"login": "github-actions[bot]"}, "labels": []map[string]string{{"name": "detent:auto-fix"}}, "assignees": []string{}, "created_at": "2026-10-01T00:00:00Z", "updated_at": "2026-10-01T00:00:05Z"},
				})
				if err != nil {
					t.Fatal(err)
				}
				requireNativeStatus(t, sendSignedWebhookRequest(t, f.service, "pending-label-delivery", "issues", string(payload)), http.StatusAccepted)
				if tc.preSnapshotComment {
					requireNativeStatus(t, sendSignedWebhookRequest(t, f.service, "pending-label-delivery-repeat", "issues", string(payload)), http.StatusAccepted)
				}
			}
			got, err := f.service.readWorkItem(t.Context(), scope, string(issue.WorkItemID))
			if err != nil {
				t.Fatal(err)
			}
			if got.State != tc.wantState {
				t.Fatalf("post-label lane = %s, want %s", got.State, tc.wantState)
			}
			if tc.wantAdmit {
				if got.Priority == nil || *got.Priority != 1 || !strings.Contains(got.Body, "## Trusted-source CI admission override") {
					t.Fatalf("untouched pending snapshot was not admitted: %+v", got)
				}
				if tc.preSnapshotComment || tc.openedImport {
					var admitTransitions int
					if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
						events, err := r.Events(t.Context(), scope.Project, issue.WorkItemID, 0, 16)
						if err != nil {
							return err
						}
						content := eventstore.NewContent(f.service.RunDetailStore())
						for _, event := range events {
							if event.Type != "github.imported" {
								continue
							}
							decoded, err := content.Event(t.Context(), event)
							if err != nil {
								return err
							}
							if decoded.Data.FromState == "Triage" && decoded.Data.ToState == "Todo" {
								admitTransitions++
							}
						}
						return nil
					}); err != nil {
						t.Fatal(err)
					}
					if admitTransitions != 1 {
						t.Fatalf("Triage-to-Todo github.imported transitions = %d, want 1", admitTransitions)
					}
				}
			} else if got.Priority != nil || strings.Contains(got.Body, "## Trusted-source CI admission override") || len(got.IssueContract.ConfirmedSections) != 0 {
				t.Fatalf("operator decision during pending snapshot was overwritten: %+v", got)
			}
		})
	}
}

func TestScheduledOccurrenceDeduplicationAcrossAdmissionBases(t *testing.T) {
	t.Parallel()
	const repository = "example-org/example-project"
	const criteria = "## Acceptance criteria\nReproduce and minimally repair the verified failure.\n\n## Must not break\nPreserve intended behavior and authority.\n\n## How we know it worked\nRun make check-land.\n\n## Invariants touched\nPreserve INV-3, INV-5 and INV-7.\n\n## Safety regression\nPreserve existing regression tables."
	const definition = "## Issue Contract\n- Acceptance criteria\n- Must not break\n- How we know it worked\n- Invariants touched\n- Safety regression\n"
	const baseDelegation = "New verified GitHub Actions CI repair reports enter Todo with High priority."
	const trustedRule = "Reports from authenticated GitHub author `github-actions[bot]` with label `detent:auto-fix` may bypass Actions CI verification."
	const projectConfig = "schema: 1\ntracker:\n  kind: hub_native\n  repository: " + repository + "\n  lanes:\n    - {name: Todo, role: active}\n    - {name: Backlog, role: holding}\n    - {name: Blocked, role: holding}\n    - {name: Triage, role: holding}\n    - {name: Done, role: terminal}\n"
	for _, tc := range []struct {
		name           string
		firstOverride  bool
		wantBodyMarker string
	}{
		{name: "verified CI then trusted-source override", firstOverride: false, wantBodyMarker: "Verified CI report:"},
		{name: "trusted-source override then verified CI", firstOverride: true, wantBodyMarker: "Admission basis: trusted_source_override"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newNativeFixture(t, nil, "", "occ-dedup")
			approvePolicy := func(withTrustedRule bool) {
				t.Helper()
				delegation := baseDelegation
				if withTrustedRule {
					delegation += "\n" + trustedRule
				}
				prompt := definition + "## Scheduled CI repair contract\n" + delegation + "\n" + strings.ReplaceAll(criteria, "## ", "### ")
				workflow, err := config.ParseProjectDefinition(config.ProjectDefinitionSources{Workflow: []byte(prompt), Config: []byte(projectConfig), HasConfig: true, ConfigPath: "detent.yaml"})
				if err != nil {
					t.Fatal(err)
				}
				workflow.Definition.Revision = strings.Repeat("a", 40)
				descriptor, err := config.ResolvePolicy(workflow)
				if err != nil {
					t.Fatal(err)
				}
				approveHubTestPolicy(t, f.service, f.base+"/policy", descriptor)
			}
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				project, err := w.ProjectRecord(t.Context(), f.project.ID)
				if err != nil {
					return err
				}
				project.Settings.Repository = repository
				project.Settings.CheckoutRepository = repository
				project.Settings.Intake = "manual"
				_, err = w.UpdateProjectRecord(t.Context(), project)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			scope, err := f.service.githubImportService().IntegrationScope(t.Context(), f.project.OrganizationID, f.project.ID)
			if err != nil {
				t.Fatal(err)
			}
			initialEvidence := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("a", 64), RunID: "100", RunAttempt: "1", JobID: "200", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/100/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/200", HeadSHA: strings.Repeat("a", 40), Conclusion: "failure"}
			sharedOrigin := issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: initialEvidence.RunURL, Fingerprint: "scheduled-dedup-shared"}
			initialBody := issueorigin.Stamp(criteria+"\n\n## Diagnostic evidence\nAssertion: expected healthy worker.", sharedOrigin) + initialEvidence.Stamp()
			f.service.config.ImportBackend = scheduledContractImporter(func(_ context.Context, _ GitHubImportRequest) (GitHubImportPage, error) {
				verified := initialEvidence
				return GitHubImportPage{Scheduled: &verified}, nil
			})
			approvePolicy(false)
			now := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC)
			initialSnapshot := tracker.GitHubIssueSnapshot{
				URL:                 "https://github.com/" + repository + "/issues/50",
				Title:               "Scheduled Verify failure",
				Body:                initialBody,
				Provenance:          tracker.Provenance{Provider: "github", ExternalID: "I_50", AuthorID: "github-actions[bot]", CreatedAt: now, UpdatedAt: now, ObservedAt: now},
				SourceAuthenticated: true,
				AuthenticatedAuthor: "github-actions[bot]",
			}
			ownerIssue, err := f.service.githubImportService().ImportSnapshotRecord(t.Context(), scope, "seed-owner", tracker.GitHubIssuePreview{URL: initialSnapshot.URL, Number: 50, ID: "I_50"}, initialSnapshot, "Triage", nil)
			if err != nil {
				t.Fatal(err)
			}
			if ownerIssue.State != "Todo" {
				t.Fatalf("seed owner lane = %s, want Todo", ownerIssue.State)
			}
			projectNativeItemPages(t, f.service, scope.Organization)
			secondEvidence := gate.ScheduledEvidence{Schema: 1, Repository: repository, OccurrenceKey: strings.Repeat("b", 64), RunID: "101", RunAttempt: "1", JobID: "201", JobName: "Verify", RunURL: "https://github.com/" + repository + "/actions/runs/101/attempts/1", JobURL: "https://github.com/" + repository + "/actions/jobs/201", HeadSHA: strings.Repeat("b", 40), Conclusion: "failure"}
			secondOrigin := issueorigin.Origin{Kind: "doctor", Instance: "github-actions", Source: secondEvidence.RunURL, Fingerprint: "scheduled-dedup-shared"}
			secondBody := issueorigin.Stamp(criteria+"\n\n## Diagnostic evidence\nAssertion: expected healthy worker.", secondOrigin) + secondEvidence.Stamp()
			deliver := func(useOverride bool, number int, key string) tracker.NativeIssue {
				t.Helper()
				approvePolicy(useOverride)
				var labels []string
				if useOverride {
					labels = []string{"detent:auto-fix"}
					f.service.config.ImportBackend = scheduledContractImporter(func(_ context.Context, _ GitHubImportRequest) (GitHubImportPage, error) {
						return GitHubImportPage{}, errors.New("actions verifier unavailable")
					})
				} else {
					f.service.config.ImportBackend = scheduledContractImporter(func(_ context.Context, _ GitHubImportRequest) (GitHubImportPage, error) {
						verified := secondEvidence
						return GitHubImportPage{Scheduled: &verified}, nil
					})
				}
				ts := now.Add(time.Duration(number) * time.Minute)
				snap := tracker.GitHubIssueSnapshot{
					URL:                 fmt.Sprintf("https://github.com/%s/issues/%d", repository, number),
					Title:               "Scheduled Verify failure",
					Body:                secondBody,
					Labels:              labels,
					Provenance:          tracker.Provenance{Provider: "github", ExternalID: fmt.Sprintf("I_%d", number), AuthorID: "github-actions[bot]", CreatedAt: ts, UpdatedAt: ts, ObservedAt: ts},
					SourceAuthenticated: true,
					AuthenticatedAuthor: "github-actions[bot]",
				}
				got, err := f.service.githubImportService().ImportSnapshotRecord(t.Context(), scope, key, tracker.GitHubIssuePreview{URL: snap.URL, Number: number, ID: snap.Provenance.ExternalID}, snap, "Triage", nil)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			first := deliver(tc.firstOverride, 51, "occ-first")
			if first.WorkItemID != ownerIssue.WorkItemID || !first.PublicationReused {
				t.Fatalf("first duplicate delivery = %+v, want reused %s", first, ownerIssue.WorkItemID)
			}
			projectNativeItemPages(t, f.service, scope.Organization)
			second := deliver(!tc.firstOverride, 52, "occ-second")
			if second.WorkItemID != ownerIssue.WorkItemID || !second.PublicationReused {
				t.Fatalf("second duplicate delivery = %+v, want reused %s", second, ownerIssue.WorkItemID)
			}
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
				comments, err := r.Comments(t.Context(), scope.Project, ownerIssue.WorkItemID, 0, 10)
				if err != nil {
					return err
				}
				if len(comments) != 1 {
					t.Fatalf("occurrence comments = %d, want 1", len(comments))
				}
				wantKey := "github:scheduled:" + secondEvidence.OccurrenceKey
				if comments[0].SourceKey == nil || *comments[0].SourceKey != wantKey {
					t.Fatalf("occurrence source key = %v, want %q", comments[0].SourceKey, wantKey)
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			resp := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(ownerIssue.WorkItemID)+"/comments", f.token, nil)
			requireNativeStatus(t, resp, http.StatusOK)
			var page tracker.Page[tracker.NativeComment]
			decodeHubResponse(t, resp, &page)
			if len(page.Items) != 1 || !strings.Contains(page.Items[0].Body, tc.wantBodyMarker) {
				t.Fatalf("occurrence comment page = %+v, want 1 comment containing %q", page.Items, tc.wantBodyMarker)
			}
		})
	}
}

func seedScheduledImportOccurrenceState(t *testing.T, f nativeFixture, scope hubscope.NativeScope, issue tracker.NativeIssue, state string) tracker.NativeIssue {
	t.Helper()
	ctx := t.Context()
	current, previous, err := f.service.ReadWorkItemRecord(ctx, scope, string(issue.WorkItemID))
	if err != nil {
		t.Fatal(err)
	}
	issue, err = f.service.HydrateCanonicalWorkItemRecord(ctx, current, previous)
	if err != nil {
		t.Fatal(err)
	}
	issue.State, issue.Terminal = state, state == "Done"
	issue.Revision++
	raw, err := json.Marshal(issue)
	if err != nil {
		t.Fatal(err)
	}
	version, err := eventstore.NewContent(f.service.RunDetailStore()).PrepareCollaborationVersion(ctx, eventstore.CollaborationVersion{
		OrganizationID: scope.Organization, ProjectID: scope.Project, WorkItemID: issue.WorkItemID, RecordID: string(issue.WorkItemID), Revision: int64(issue.Revision),
	}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.service.config.TenantRepository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		current.WorkflowStateName = &issue.State
		if _, err := w.UpdateWorkItem(ctx, current); err != nil {
			return err
		}
		if _, err := w.CreateCollaborationVersion(ctx, version); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return issue
}

type scheduledDuplicateProofRepository struct {
	*postgres.Repository
	moved *atomic.Bool
}

func (r scheduledDuplicateProofRepository) ReadTenant(ctx context.Context, organization tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	return r.Repository.ReadTenant(ctx, organization, workload, func(reader tenantstore.Reader) error {
		if r.moved.Load() {
			return read(reader)
		}
		return read(createProofReader{
			Reader: reader,
			errFunc: func() error {
				if r.moved.CompareAndSwap(false, true) {
					return corestore.ErrRevisionConflict
				}
				return nil
			},
		})
	})
}
