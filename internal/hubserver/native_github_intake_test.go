package hubserver

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/coreimport"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres/neutralimport"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type linkedTestImporter struct{ snapshot tracker.GitHubIssueSnapshot }

func (i linkedTestImporter) FetchImportPage(_ context.Context, request GitHubImportRequest) (GitHubImportPage, error) {
	snapshot := i.snapshot
	if request.Stage == "issue" {
		return GitHubImportPage{Issue: &IssueSource{NodeID: snapshot.Provenance.ExternalID, Number: linkedSourceNumber(snapshot.URL), URL: snapshot.URL, Title: snapshot.Title, Body: snapshot.Body, AuthorID: snapshot.Provenance.AuthorID, CreatedAt: snapshot.Provenance.CreatedAt, UpdatedAt: snapshot.Provenance.UpdatedAt}}, nil
	}
	page := GitHubImportPage{}
	for _, comment := range snapshot.Comments {
		page.Records = append(page.Records, GitHubImportRecord{Kind: "comment", Body: comment.Body, Provenance: comment.Provenance})
	}
	return page, nil
}

func linkedWebhookPayload(t *testing.T, action string, snapshot tracker.GitHubIssueSnapshot, comment *githubWebhookComment) []byte {
	t.Helper()
	owner, repository, node, fullName := "acme", "orders", "R_repo", "acme/orders"
	number, state, author := 12, "open", snapshot.Provenance.AuthorID
	if action == "closed" {
		state = "closed"
	}
	created, err := json.Marshal(snapshot.Provenance.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	updated, err := json.Marshal(snapshot.Provenance.UpdatedAt)
	if err != nil {
		t.Fatal(err)
	}
	body, err := json.Marshal(snapshot.Body)
	if err != nil {
		t.Fatal(err)
	}
	payload := githubWebhookPayload{Repository: &githubWebhookRepository{NodeID: &node, Name: &repository, FullName: &fullName, Owner: &githubWebhookActor{Login: &owner}},
		Issue: &githubWebhookIssue{NodeID: &snapshot.Provenance.ExternalID, Number: &number, Title: &snapshot.Title, Body: body, HTMLURL: &snapshot.URL, State: &state, User: &githubWebhookActor{Login: &author}, Labels: json.RawMessage(`[]`), Assignees: json.RawMessage(`[]`), CreatedAt: created, UpdatedAt: updated}, Comment: comment}
	raw, err := json.Marshal(struct {
		githubWebhookPayload
		Action string `json:"action"`
	}{payload, action})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func applyLinkedWebhook(t *testing.T, f nativeFixture, action, event string, snapshot tracker.GitHubIssueSnapshot, comment *githubWebhookComment) {
	t.Helper()
	raw := linkedWebhookPayload(t, action, snapshot, comment)
	var payload githubWebhookPayload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	scope, err := f.service.githubImportService().IntegrationScope(t.Context(), f.project.OrganizationID, f.project.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), linkedSourceURLKey{}, "https://cloud.example")
	identity, err := hubapi.CommandHash(raw)
	if err != nil {
		t.Fatal(err)
	}
	row := projectstore.GitHubWebhook{DeliveryID: identity, EventType: event, Action: action, Repository: scope.IntegrationRepository, ReceivedAt: snapshot.Provenance.UpdatedAt}
	if err := f.service.applyGitHubWebhookRecord(ctx, scope, row, payload); err != nil {
		t.Fatal(err)
	}
}

func TestNativeGitHubWebhookIntake(t *testing.T) {
	t.Parallel()
	for _, test := range []struct{ name, body, author, action, wantState string }{
		{"public reporter", "A public report", "outside-reporter", "opened", "Triage"},
		{"empty body is not a spam signal", "", "reporter", "opened", "Triage"},
		{"unavailable author retains report", "Report", "", "opened", "Triage"},
		{"closed source awaiting intake", "Closed report" + issueContractTestSections, "reporter", "closed", "Todo"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := linkedFixture(t)
			snapshot := linkedSnapshot()
			snapshot.Body, snapshot.Provenance.AuthorID = test.body, test.author
			f.service.config.GitHubWebhookSecret = []byte(testWebhookSecret)
			if test.action == "closed" {
				pendingLinkedIssue(t, f)
			}
			payload := string(linkedWebhookPayload(t, test.action, snapshot, nil))
			for range 2 {
				requireNativeStatus(t, sendSignedWebhookRequest(t, f.service, "intake-delivery", "issues", payload), http.StatusAccepted)
			}
			applyLinkedWebhook(t, f, test.action, "issues", snapshot, nil)
			var source eventstore.LinkedSource
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				source, err = r.LinkedSourceByURL(t.Context(), f.project.ID, snapshot.URL)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			id := source.WorkItemID
			issue := readWorkItem(t, f, id, "")
			if issue.State != test.wantState || issue.LinkedSource.Status != "complete" || issue.Body != test.body || issue.Terminal || len(issue.Assignees) != 0 {
				t.Fatalf("intake = %+v", issue)
			}
			if test.author == "" {
				test.author = "unavailable"
			}
			if issue.Provenance.AuthorID != test.author {
				t.Fatalf("author = %+v", issue.Provenance)
			}
			manual := f.link(t, "manual-dedup")
			if manual.WorkItemID != issue.WorkItemID {
				t.Fatal("manual intake created a duplicate")
			}
			var count int
			if err := hostedPostgresAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM github_outbound WHERE organization_id=$1 AND project_id=$2", f.project.OrganizationID, f.project.ID).Scan(&count); err != nil || count != 0 {
				t.Fatalf("intake outbox rows = %d, %v", count, err)
			}
		})
	}
}

func TestNativeGitHubSourceUpdates(t *testing.T) {
	t.Parallel()
	for _, state := range []string{"Triage", "Todo", "Cancelled", "Done"} {
		t.Run(state, func(t *testing.T) {
			f := linkedFixture(t)
			snapshot := linkedSnapshot()
			applyLinkedWebhook(t, f, "opened", "issues", snapshot, nil)
			var source eventstore.LinkedSource
			if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				source, err = r.LinkedSourceByURL(t.Context(), f.project.ID, snapshot.URL)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			id := source.WorkItemID
			if err := f.service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				organization, err := w.AccessOrganization(t.Context())
				if err != nil {
					return err
				}
				return w.SetAccessOrganizationSlug(t.Context(), &organization.Slug, "local-organization")
			}); err != nil {
				t.Fatal(err)
			}
			issue := readWorkItem(t, f, id, "")
			destinations := []string{state}
			if state == "Done" {
				destinations = []string{"Todo", "Done"}
			}
			for index, destination := range destinations {
				if issue.State == destination {
					continue
				}
				request := tracker.Transition{Mutation: tracker.Mutation{IdempotencyKey: "source-update-state-" + strconv.Itoa(index)}, ExpectedRevision: issue.Revision, State: destination, Reason: "user_requested"}
				ctx := context.WithValue(t.Context(), linkedSourceURLKey{}, "https://cloud.example")
				response := httptest.NewRecorder()
				f.service.Handler().ServeHTTP(response, newHubAPIRequest(t, http.MethodPost, f.base+"/work-items/"+string(id)+"/workflow", f.token, request).WithContext(ctx))
				requireNativeStatus(t, response, http.StatusOK)
				decodeHubResponse(t, response, &issue)
			}
			for _, action := range []string{"closed", "reopened"} {
				snapshot.Provenance.UpdatedAt = snapshot.Provenance.UpdatedAt.Add(time.Second)
				applyLinkedWebhook(t, f, action, "issues", snapshot, nil)
				applyLinkedWebhook(t, f, action, "issues", snapshot, nil)
			}
			author := "commenter"
			comment := &githubWebhookComment{NodeID: "C_webhook", Body: "External discussion", User: &githubWebhookActor{Login: &author}, CreatedAt: snapshot.Provenance.UpdatedAt, UpdatedAt: snapshot.Provenance.UpdatedAt}
			applyLinkedWebhook(t, f, "created", "issue_comment", snapshot, comment)
			applyLinkedWebhook(t, f, "created", "issue_comment", snapshot, comment)
			issue = readWorkItem(t, f, id, "")
			if issue.State != state {
				t.Fatalf("state changed = %s", issue.State)
			}
			response := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/work-items/"+string(id)+"/comments", f.token, nil)
			requireNativeStatus(t, response, http.StatusOK)
			var comments tracker.Page[tracker.NativeComment]
			decodeHubResponse(t, response, &comments)
			if len(comments.Items) != 3 || comments.NextCursor != "" {
				t.Fatalf("comments = %+v", comments)
			}
			var closes int
			if err := hostedPostgresAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM github_outbound WHERE organization_id=$1 AND project_id=$2", f.project.OrganizationID, f.project.ID).Scan(&closes); err != nil {
				t.Fatal(err)
			}
			want := 0
			if state == "Cancelled" {
				want = 1
			}
			if closes != want {
				t.Fatalf("closes = %d, want %d", closes, want)
			}
			if state == "Cancelled" {
				var key string
				if err := hostedPostgresAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT command_key FROM github_outbound WHERE organization_id=$1 AND project_id=$2 AND work_item_id=$3", f.project.OrganizationID, f.project.ID, id).Scan(&key); err != nil {
					t.Fatal(err)
				}
				var outbound projectstore.GitHubOutbound
				if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
					var err error
					outbound, err = r.(projectstore.GitHubOutboxWriter).GitHubOutbound(t.Context(), key)
					return err
				}); err != nil {
					t.Fatal(err)
				}
				raw, err := eventstore.NewContent(f.service.RunDetailStore()).Receipt(t.Context(), outbound.Payload)
				if err != nil {
					t.Fatal(err)
				}
				var desired WorkpadDesired
				if err := json.Unmarshal(raw, &desired); err != nil {
					t.Fatal(err)
				}
				if desired.Body != "Cancelled in Detent: https://cloud.example/local-organization/linked/issues/1" || !desired.CloseSource || desired.StateReason != "not_planned" {
					t.Fatalf("cancellation summary = %+v", desired)
				}
				calls := make(chan OutboxItem, 1)
				f.service.config.OutboxBackend = githubOutboundSignal{calls: calls}
				if worked, err := f.service.ProcessOutbox(t.Context()); err != nil || !worked {
					t.Fatalf("outbox processing = %t, %v", worked, err)
				}
				select {
				case item := <-calls:
					if item.IssueNumber != 12 || item.Profile != "native" || item.RepositoryOwner != "acme" {
						t.Fatalf("outbox source routing = %+v", item)
					}
				default:
					t.Fatal("outbox processing did not deliver the source mutation")
				}
			}
			r := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/work-items/"+string(id)+"/comments", f.token, tracker.CreateComment{Mutation: tracker.Mutation{IdempotencyKey: "private"}, Body: "Private Cloud discussion"})
			requireNativeStatus(t, r, http.StatusOK)
			var total int
			if err := hostedPostgresAdmin(t, f.service).QueryRowContext(t.Context(), "SELECT count(*) FROM github_outbound WHERE organization_id=$1 AND project_id=$2", f.project.OrganizationID, f.project.ID).Scan(&total); err != nil || total != want {
				t.Fatalf("Cloud discussion mirrored: %d, %v", total, err)
			}
		})
	}
}

func pendingLinkedIssue(t *testing.T, f nativeFixture) tracker.NativeIssue {
	t.Helper()
	source := coreWorkItemNeutralFixtureBody(t, f.project.OrganizationID, f.project.ID, false, "")
	linked := newCoreNeutralFixture(t, f.project.OrganizationID, "linked_issue_sources")
	source.Tables["linked_issue_sources"] = linked.Tables["linked_issue_sources"]
	source.Add("linked_issue_sources", map[string]any{"work_item_id": "wi_core_import", "source_url": linkedSnapshot().URL, "title_supplied": false, "body_supplied": false, "snapshot_json": nil})
	source.Set("issues", map[string]string{"native_id": "wi_core_import"}, map[string]any{"assignees_json": "[]"})
	var originalPrevious, canonicalPrevious []byte
	versions := 0
	for _, row := range source.Records["collaboration_versions"] {
		if string(row.Values["record_id"].Data) != "wi_core_import" {
			continue
		}
		raw := row.Values["record_json"].Data
		if string(row.Values["encoding"].Data) == "patch" {
			var err error
			raw, err = neutralimport.ApplyVersionPatch(originalPrevious, raw)
			if err != nil {
				t.Fatal(err)
			}
		}
		originalPrevious = raw
		var historical tracker.NativeIssue
		if err := json.Unmarshal(raw, &historical); err != nil {
			t.Fatal(err)
		}
		historical.Assignees = nil
		historical.LinkedSource = &tracker.LinkedIssueSource{URL: linkedSnapshot().URL, Status: "pending"}
		raw, err := json.Marshal(historical)
		if err != nil {
			t.Fatal(err)
		}
		keys, fields, err := neutralimport.VersionObject(raw)
		if err != nil {
			t.Fatal(err)
		}
		raw, err = neutralimport.VersionObjectBytes(keys, fields)
		if err != nil {
			t.Fatal(err)
		}
		encoded, encoding, err := neutralimport.EncodeVersion(canonicalPrevious, "snapshot", raw, int64(historical.Revision))
		if err != nil {
			t.Fatalf("historical linked version encoding=%s error=%v", encoding, err)
		}
		source.Set("collaboration_versions", map[string]string{"record_id": "wi_core_import", "revision": strconv.FormatInt(int64(historical.Revision), 10)}, map[string]any{"encoding": encoding, "record_json": string(encoded)})
		canonicalPrevious = raw
		versions++
	}
	if versions != 2 {
		t.Fatalf("historical linked versions = %d, want 2", versions)
	}
	input := coreimport.CoreWorkItemImportSource{BundlePath: source.Write(), OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, Objects: f.service.RunDetailStore()}
	if count, err := coreimport.ImportCoreWorkItems(t.Context(), f.service.database.postgres, input); err != nil || count != 2 {
		t.Fatalf("historical pending source import = %d, %v", count, err)
	}
	other := readWorkItem(t, f, "wi_core_import_second", "")
	if other.State != "Todo" || other.Revision != 2 || other.Title != "Updated title" || other.Body != "" {
		t.Fatalf("historical companion issue = %+v", other)
	}
	issue := readWorkItem(t, f, "wi_core_import", "")
	if issue.State != "Todo" {
		t.Fatalf("historical pending source lane = %s, want Todo", issue.State)
	}
	if issue.LinkedSource == nil || issue.LinkedSource.Status != "pending" {
		t.Fatal("linked source must await intake")
	}
	return issue
}
