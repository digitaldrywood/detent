package hubserver

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPostgresEntryKeyBulkWorkTools(t *testing.T) {
	t.Parallel()
	admin := postgresStartupTemplate.Database(t)
	connection := startupConnection(t, admin, "detent_runtime_v2", "")
	key := hostedSharedKey(64)
	clock := time.Now().UTC().Truncate(time.Microsecond)
	states := append(humanWorkflowFixtureStates(), tracker.NativeState{Name: "Backlog", Transitions: []string{"Todo", "Cancelled"}})
	states = append(states, tracker.NativeState{Name: "Triage", Transitions: []string{"Todo", "Cancelled"}}, tracker.NativeState{Name: "Review", Transitions: []string{"Merging", "Rework", "Cancelled"}}, tracker.NativeState{Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Rework"}})
	states = hubrecords.NativeTriageStates(states)
	descriptor := hubTestPolicy()
	descriptor.Workflow = &policy.Workflow{Source: "example-workflow.yaml", Revision: descriptor.SourceRevision, States: states}
	descriptor = descriptor.WithID()
	permissions := map[string]apikey.Scope{
		"owner":    apikey.ScopeAdmin,
		"member":   apikey.ScopeWrite,
		"reporter": apikey.ScopeWrite,
		"viewer":   apikey.ScopeWrite,
		"reader":   apikey.ScopeRead,
	}
	roles := map[string]string{
		"owner":    "owner",
		"member":   "member",
		"reporter": "reporter",
		"viewer":   "viewer",
		"reader":   "owner",
	}
	cfg := startupConfig(connection)
	cfg.Hosted.WorkOSOrganizationID = "provider_" + cfg.Hosted.OrganizationID
	cfg.Clock = func() time.Time { return clock }
	cfg.SecretKeys = secretTestKeys(t, "1", "1")
	plans := hostedplans.CapacityPlans()
	cfg.Hosted.Plans = &plans
	cfg.Hosted.SharedEntry = &hostedplans.HostedSharedEntry{Issuer: "entry", PublicKeys: []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}, Generation: 1}
	resolver := func(organization string) entryauthority.Resolver {
		return func(_ context.Context, origin entryauthority.Origin) (cloudassert.Claims, error) {
			return cloudassert.Claims{
				Issuer:               origin.Issuer,
				Generation:           origin.Generation,
				Audience:             organization,
				ProviderOrganization: "provider_" + organization,
				Subject:              origin.Subject,
				Role:                 roles[origin.Subject],
				Kind:                 cloudassert.KindKey,
				ExpiresAt:            clock.Add(time.Minute),
				Key: &apikey.KeyAuthority{
					ID:                origin.KeyID,
					CredentialBinding: origin.CredentialBinding,
					Kind:              "personal",
					Permission:        permissions[origin.Subject],
					ProjectContext:    apikey.ProjectContext{Access: "all"},
				},
			}, nil
		}
	}
	cfg.Hosted.SharedEntry.ResolveKey = resolver("org_startup")
	store, err := openDatabase(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	for _, organization := range []tracker.OrganizationID{"org_startup", "org_other"} {
		binding := *cfg.Hosted
		binding.OrganizationID, binding.WorkOSOrganizationID = string(organization), "provider_"+string(organization)
		seedStartupOrganization(t, store.postgres, organization, &binding)
		prepared, err := eventstore.NewContent(cfg.RunDetails).PrepareProjectPolicy(t.Context(), organization, descriptor)
		if err != nil {
			t.Fatal(err)
		}
		rules := defaultChangeReviewPolicy(descriptor)
		rules.RequireReview = true
		rules.ID = changerequest.PolicyID(rules)
		if err := store.postgres.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
			cursor, err := cfg.SecretKeys.Seal(bytes.Repeat([]byte{0x36}, 32), accessstore.SecretAAD(organization, "", accessstore.NativeCursorKeyKind))
			if err != nil {
				return err
			}
			if err := w.StoreAccessSecret(t.Context(), accessstore.Secret{OrganizationID: organization, Kind: accessstore.NativeCursorKeyKind, Envelope: cursor, UpdatedAt: clock}, accessstore.SecretAudit{OrganizationID: organization, Kind: accessstore.NativeCursorKeyKind, Actor: "migration", Event: "import", KeyVersion: cursor.Version, RecordedAt: clock}); err != nil {
				return err
			}
			for _, user := range []string{"owner", "member", "reporter", "viewer", "reader"} {
				id := "credential_" + user
				if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: id, Name: "Example " + user, Hash: apikey.HashToken(string(organization) + user), Scope: "operator", NativeOnly: true, CreatedAt: clock, UpdatedAt: clock, UserID: user, MembershipID: "membership_" + user, ProjectAccess: "selected", Kind: "personal"}); err != nil {
					return err
				}
				if err := w.CreateAccessMember(t.Context(), accessstore.Member{OrganizationID: organization, UserID: user, Email: user + "@example.test", MembershipID: "membership_" + user, Role: roles[user], Active: true, PrincipalID: id, CreatedAt: clock, UpdatedAt: clock}); err != nil {
					return err
				}
			}
			for _, projectID := range []tracker.ProjectID{"project_example", "project_foreign"} {
				if _, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: organization, ID: projectID, Name: "Example " + string(projectID), Slug: strings.ReplaceAll(string(projectID), "_", "-"), Profile: "native"}, States: states}); err != nil {
					return err
				}
				projectPolicy := prepared
				projectPolicy.ProjectID, projectPolicy.ApprovedBy, projectPolicy.ApprovedAt = projectID, "credential_owner", clock
				if err := w.ApproveProjectPolicy(t.Context(), projectPolicy, ""); err != nil {
					return err
				}
				reviewPolicy, err := eventstore.NewContent(cfg.RunDetails).PrepareReviewPolicy(t.Context(), eventstore.ReviewPolicy{OrganizationID: organization, ProjectID: projectID, PolicyRevisionID: descriptor.ID, Revision: 1, UpdatedBy: "credential_owner", UpdatedAt: clock}, rules)
				if err != nil {
					return err
				}
				if err := w.SetReviewPolicy(t.Context(), reviewPolicy, ""); err != nil {
					return err
				}
			}
			for _, user := range []string{"owner", "member", "reporter", "viewer", "reader"} {
				if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization, TokenID: "credential_" + user, ProjectID: "project_example"}); err != nil {
					return err
				}
				if err := w.CreateAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: organization, UserID: user, ProjectID: "project_example", CanWrite: true}); err != nil {
					return err
				}
			}
			if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization, ID: "machine_example", Hostname: "example", Capacity: 2, Version: "test"}); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	service, err := Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.stopGitHubWebhookMaintenance(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := service.Close(); err != nil {
			t.Error(err)
		}
	})
	service.config.Hosted.SharedEntry.Verifier().Now = cfg.Clock

	otherCfg := startupConfig(connection)
	otherCfg.Hosted.OrganizationID = "org_other"
	otherCfg.Hosted.WorkOSOrganizationID = "provider_org_other"
	otherCfg.Clock = cfg.Clock
	otherCfg.SecretKeys = cfg.SecretKeys
	otherCfg.RunDetails = cfg.RunDetails
	otherCfg.Hosted.Plans = &plans
	otherCfg.Hosted.SharedEntry = &hostedplans.HostedSharedEntry{Issuer: "entry", PublicKeys: []ed25519.PublicKey{key.Public().(ed25519.PublicKey)}, Generation: 1, ResolveKey: resolver("org_other")}
	otherService, err := Open(t.Context(), otherCfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := otherService.stopGitHubWebhookMaintenance(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := otherService.Close(); err != nil {
			t.Error(err)
		}
	})
	otherService.config.Hosted.SharedEntry.Verifier().Now = cfg.Clock

	requestFor := func(target *Service, user, path string, body any) *httptest.ResponseRecorder {
		t.Helper()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		id, err := cloudassert.NewID()
		if err != nil {
			t.Fatal(err)
		}
		claims := cloudassert.Claims{
			Issuer:               "entry",
			Audience:             target.config.Hosted.OrganizationID,
			ProviderOrganization: "provider_" + target.config.Hosted.OrganizationID,
			Subject:              user,
			Role:                 roles[user],
			Generation:           1,
			Kind:                 cloudassert.KindKey,
			Method:               http.MethodPost,
			Path:                 path,
			BodyDigest:           cloudassert.BodyDigest(raw),
			IssuedAt:             clock,
			ExpiresAt:            clock.Add(20 * time.Second),
			ID:                   id,
			Key: &apikey.KeyAuthority{
				ID:                "key_" + user,
				CredentialBinding: strings.Repeat("a", 64),
				Kind:              "personal",
				Permission:        permissions[user],
				ProjectContext:    apikey.ProjectContext{Access: "all"},
			},
		}
		assertion, err := cloudassert.Sign(key, claims)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(cloudassert.Header, assertion)
		response := httptest.NewRecorder()
		target.Handler().ServeHTTP(response, req)
		return response
	}
	createIssue := func(t *testing.T, target *Service, org, project, user, keyID, state string, labels []string) tracker.NativeIssue {
		t.Helper()
		path := fmt.Sprintf("/api/v2/organizations/%s/projects/%s/work-items", org, project)
		response := requestFor(target, user, path, tracker.CreateIssue{
			Mutation:  tracker.Mutation{IdempotencyKey: keyID},
			Title:     "Example " + keyID,
			Body:      workItemRecordBody,
			State:     state,
			Type:      "bug",
			Labels:    labels,
			Assignees: []string{"example-user"},
			Priority:  new(2),
		})
		requireNativeStatus(t, response, http.StatusOK)
		var issue tracker.NativeIssue
		decodeHubResponse(t, response, &issue)
		return issue
	}
	callTool := func(target *Service, user, toolName string, args any) *httptest.ResponseRecorder {
		t.Helper()
		return requestFor(target, user, "/internal/v1/keys/call", map[string]any{
			"name":          toolName,
			"arguments":     args,
			"connection_id": "bulk_" + user,
		})
	}
	decodeBulk := func(t *testing.T, response *httptest.ResponseRecorder) BulkOperationResponse {
		t.Helper()
		requireNativeStatus(t, response, http.StatusOK)
		var result BulkOperationResponse
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
			t.Fatalf("decode bulk response: %v body=%s", err, response.Body.String())
		}
		return result
	}
	readIssue := func(t *testing.T, target *Service, project string, id tracker.NativeWorkItemID) tracker.NativeIssue {
		t.Helper()
		resp := callTool(target, "owner", operatortool.WorkItem, map[string]any{"project_id": project, "reference": string(id)})
		requireNativeStatus(t, resp, http.StatusOK)
		var out struct {
			Data tracker.NativeIssue `json:"data"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode work_item: %v body=%s", err, resp.Body.String())
		}
		return out.Data
	}
	countEvents := func(t *testing.T, target *Service, project string, id tracker.NativeWorkItemID) int {
		t.Helper()
		resp := callTool(target, "owner", operatortool.WorkHistory, map[string]any{"project_id": project, "reference": string(id)})
		requireNativeStatus(t, resp, http.StatusOK)
		var out struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(resp.Body.Bytes(), &out); err != nil {
			t.Fatalf("decode work_history: %v body=%s", err, resp.Body.String())
		}
		return len(out.Items)
	}

	t.Run("bulk_move_items success and idempotent replay", func(t *testing.T) {
		first := createIssue(t, service, "org_startup", "project_example", "member", "bm-1", "Backlog", []string{"triage"})
		second := createIssue(t, service, "org_startup", "project_example", "member", "bm-2", "Backlog", []string{"triage"})

		args := map[string]any{
			"project_id":    "project_example",
			"request_id":    "bulk-move-replay-1",
			"target_state":  "Todo",
			"reason_detail": "Batch triage promotion",
			"items": []map[string]any{
				{"identifier": string(first.WorkItemID), "expected_revision": fmt.Sprintf("%d", first.Revision)},
				{"identifier": string(second.WorkItemID), "expected_revision": second.Revision, "target_state": "Cancelled", "reason_detail": "Duplicate report"},
			},
		}
		res := decodeBulk(t, callTool(service, "member", operatortool.BulkMoveItems, args))
		if res.SucceededCount != 2 || res.FailedCount != 0 || len(res.Results) != 2 {
			t.Fatalf("unexpected bulk move summary: %+v", res)
		}
		if res.Results[0].Status != "ok" || res.Results[0].State != "Todo" || res.Results[0].Revision != 2 {
			t.Fatalf("unexpected first result: %+v", res.Results[0])
		}
		if res.Results[1].Status != "ok" || res.Results[1].State != "Cancelled" || res.Results[1].Revision != 2 {
			t.Fatalf("unexpected second result: %+v", res.Results[1])
		}
		eventsFirst := countEvents(t, service, "project_example", first.WorkItemID)
		eventsSecond := countEvents(t, service, "project_example", second.WorkItemID)

		replay := decodeBulk(t, callTool(service, "member", operatortool.BulkMoveItems, args))
		if replay.SucceededCount != 2 || replay.FailedCount != 0 {
			t.Fatalf("unexpected replay summary: %+v", replay)
		}
		if replay.Results[0].Revision != 2 || replay.Results[1].Revision != 2 {
			t.Fatalf("replay changed revisions: %+v", replay.Results)
		}
		if countEvents(t, service, "project_example", first.WorkItemID) != eventsFirst || countEvents(t, service, "project_example", second.WorkItemID) != eventsSecond {
			t.Fatalf("idempotent replay duplicated events")
		}
	})

	t.Run("bulk_move_items partial failure isolates valid items", func(t *testing.T) {
		valid := createIssue(t, service, "org_startup", "project_example", "member", "bm-pf-1", "Backlog", nil)
		stale := createIssue(t, service, "org_startup", "project_example", "member", "bm-pf-2", "Backlog", nil)
		disallowed := createIssue(t, service, "org_startup", "project_example", "member", "bm-pf-3", "Backlog", nil)

		args := map[string]any{
			"project_id":   "project_example",
			"request_id":   "bulk-move-partial-1",
			"target_state": "Todo",
			"items": []map[string]any{
				{"identifier": string(valid.WorkItemID), "expected_revision": fmt.Sprintf("%d", valid.Revision)},
				{"identifier": string(stale.WorkItemID), "expected_revision": "99"},
				{"identifier": string(disallowed.WorkItemID), "expected_revision": fmt.Sprintf("%d", disallowed.Revision), "target_state": "Done"},
			},
		}
		res := decodeBulk(t, callTool(service, "member", operatortool.BulkMoveItems, args))
		if res.SucceededCount != 1 || res.FailedCount != 2 {
			t.Fatalf("partial move counts = (%d, %d), want (1, 2); results=%+v", res.SucceededCount, res.FailedCount, res.Results)
		}
		if res.Results[0].Status != "ok" || res.Results[0].State != "Todo" {
			t.Fatalf("valid item failed: %+v", res.Results[0])
		}
		if res.Results[1].Status != "error" || res.Results[1].Error == nil || res.Results[1].Error.Code != "revision_conflict" || res.Results[1].Error.CurrentRevision != int64(stale.Revision) {
			t.Fatalf("stale item error mismatch: %+v", res.Results[1])
		}
		if res.Results[2].Status != "error" || res.Results[2].Error == nil || res.Results[2].Error.Code == "" {
			t.Fatalf("disallowed transition error mismatch: %+v", res.Results[2])
		}
		if got := readIssue(t, service, "project_example", valid.WorkItemID); got.State != "Todo" || got.Revision != 2 {
			t.Fatalf("valid item not persisted: %+v", got)
		}
		if got := readIssue(t, service, "project_example", stale.WorkItemID); got.State != "Backlog" || got.Revision != 1 {
			t.Fatalf("stale item mutated: %+v", got)
		}
	})

	t.Run("bulk_edit_items success, add/remove labels, partial failure, and idempotent replay", func(t *testing.T) {
		replaceItem := createIssue(t, service, "org_startup", "project_example", "member", "be-1", "Backlog", []string{"old"})
		deltaItem := createIssue(t, service, "org_startup", "project_example", "member", "be-2", "Backlog", []string{"keep", "drop"})
		staleItem := createIssue(t, service, "org_startup", "project_example", "member", "be-3", "Backlog", []string{"keep"})

		args := map[string]any{
			"project_id": "project_example",
			"request_id": "bulk-edit-1",
			"items": []map[string]any{
				{
					"identifier":        string(replaceItem.WorkItemID),
					"expected_revision": fmt.Sprintf("%d", replaceItem.Revision),
					"labels":            []string{"replaced"},
					"priority":          0,
					"assignees":         []string{"alice"},
					"type":              "change_request",
					"title":             "Renamed title",
					"body":              workItemRecordBody,
				},
				{
					"identifier":        string(deltaItem.WorkItemID),
					"expected_revision": deltaItem.Revision,
					"add_labels":        []string{"added", "keep"},
					"remove_labels":     []string{"drop"},
					"priority":          1,
				},
				{
					"identifier":        string(staleItem.WorkItemID),
					"expected_revision": "42",
					"priority":          3,
				},
			},
		}
		res := decodeBulk(t, callTool(service, "member", operatortool.BulkEditItems, args))
		if res.SucceededCount != 2 || res.FailedCount != 1 {
			t.Fatalf("bulk edit counts = (%d, %d), want (2, 1); results=%+v", res.SucceededCount, res.FailedCount, res.Results)
		}
		gotReplace := readIssue(t, service, "project_example", replaceItem.WorkItemID)
		if gotReplace.Title != "Renamed title" || gotReplace.Type != "change_request" || !slices.Equal(gotReplace.Labels, []string{"replaced"}) || !slices.Equal(gotReplace.Assignees, []string{"alice"}) || gotReplace.Priority == nil || *gotReplace.Priority != 0 {
			t.Fatalf("replace edit mismatch: %+v", gotReplace)
		}
		gotDelta := readIssue(t, service, "project_example", deltaItem.WorkItemID)
		if !slices.Equal(gotDelta.Labels, []string{"keep", "added"}) || gotDelta.Priority == nil || *gotDelta.Priority != 1 {
			t.Fatalf("delta edit mismatch: %+v", gotDelta)
		}
		if res.Results[2].Status != "error" || res.Results[2].Error == nil || res.Results[2].Error.Code != "revision_conflict" {
			t.Fatalf("stale edit error mismatch: %+v", res.Results[2])
		}
		eventsBeforeReplay := countEvents(t, service, "project_example", deltaItem.WorkItemID)

		replay := decodeBulk(t, callTool(service, "member", operatortool.BulkEditItems, args))
		if replay.SucceededCount != 2 || replay.FailedCount != 1 {
			t.Fatalf("bulk edit replay counts = (%d, %d), want (2, 1)", replay.SucceededCount, replay.FailedCount)
		}
		if replay.Results[0].Revision != 2 || replay.Results[1].Revision != 2 {
			t.Fatalf("bulk edit replay changed revisions: %+v", replay.Results)
		}
		if countEvents(t, service, "project_example", deltaItem.WorkItemID) != eventsBeforeReplay {
			t.Fatalf("bulk edit replay duplicated events")
		}

		changedArgs := map[string]any{
			"project_id": "project_example",
			"request_id": "bulk-edit-1",
			"items": []map[string]any{
				{
					"identifier":        string(replaceItem.WorkItemID),
					"expected_revision": fmt.Sprintf("%d", replaceItem.Revision),
					"priority":          3,
				},
			},
		}
		conflictRes := decodeBulk(t, callTool(service, "member", operatortool.BulkEditItems, changedArgs))
		if conflictRes.FailedCount != 1 || conflictRes.Results[0].Error == nil || conflictRes.Results[0].Error.Code != "revision_conflict" || conflictRes.Results[0].Error.CurrentRevision != 0 {
			t.Fatalf("reused request_id with changed content = %+v, want idempotency conflict (revision_conflict current_revision=0)", conflictRes.Results[0])
		}
		replayAfterConflict := decodeBulk(t, callTool(service, "member", operatortool.BulkEditItems, args))
		if replayAfterConflict.SucceededCount != 2 || replayAfterConflict.Results[0].Status != "ok" || replayAfterConflict.Results[0].Revision != 2 {
			t.Fatalf("original replay after conflict failed: %+v", replayAfterConflict)
		}
	})

	t.Run("batch cap rejection produces zero mutations", func(t *testing.T) {
		item := createIssue(t, service, "org_startup", "project_example", "member", "bm-cap-1", "Backlog", nil)
		oversized := make([]map[string]any, operatortool.MaxBulkItems+1)
		for i := range oversized {
			oversized[i] = map[string]any{"identifier": string(item.WorkItemID), "expected_revision": "1"}
		}
		for _, tc := range []struct {
			name string
			tool string
			args map[string]any
		}{
			{"move empty", operatortool.BulkMoveItems, map[string]any{"project_id": "project_example", "request_id": "cap-move-empty", "target_state": "Todo", "items": []map[string]any{}}},
			{"move over 50", operatortool.BulkMoveItems, map[string]any{"project_id": "project_example", "request_id": "cap-move-51", "target_state": "Todo", "items": oversized}},
			{"edit empty", operatortool.BulkEditItems, map[string]any{"project_id": "project_example", "request_id": "cap-edit-empty", "items": []map[string]any{}}},
			{"edit over 50", operatortool.BulkEditItems, map[string]any{"project_id": "project_example", "request_id": "cap-edit-51", "items": func() []map[string]any {
				items := make([]map[string]any, operatortool.MaxBulkItems+1)
				for i := range items {
					items[i] = map[string]any{"identifier": string(item.WorkItemID), "expected_revision": "1", "priority": 1}
				}
				return items
			}()}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				resp := callTool(service, "member", tc.tool, tc.args)
				if resp.Code < 400 || resp.Code >= 500 {
					t.Fatalf("status = %d, want 4xx; body=%s", resp.Code, resp.Body.String())
				}
				if !strings.Contains(resp.Body.String(), "invalid_request") {
					t.Fatalf("body = %s, want invalid_request", resp.Body.String())
				}
			})
		}
		if got := readIssue(t, service, "project_example", item.WorkItemID); got.State != "Backlog" || got.Revision != 1 {
			t.Fatalf("item mutated despite batch cap rejection: %+v", got)
		}
	})

	t.Run("authorization enforcement denies reader, viewer, reporter, and ungranted project", func(t *testing.T) {
		item := createIssue(t, service, "org_startup", "project_example", "member", "bm-auth-1", "Backlog", nil)
		moveArgs := map[string]any{
			"project_id":   "project_example",
			"request_id":   "auth-move-1",
			"target_state": "Todo",
			"items":        []map[string]any{{"identifier": string(item.WorkItemID), "expected_revision": "1"}},
		}
		editArgs := map[string]any{
			"project_id": "project_example",
			"request_id": "auth-edit-1",
			"items":      []map[string]any{{"identifier": string(item.WorkItemID), "expected_revision": "1", "priority": 0}},
		}
		for _, user := range []string{"reader", "viewer", "reporter"} {
			for _, tool := range []struct {
				name string
				args map[string]any
			}{
				{operatortool.BulkMoveItems, moveArgs},
				{operatortool.BulkEditItems, editArgs},
			} {
				resp := callTool(service, user, tool.name, tool.args)
				requireNativeStatus(t, resp, http.StatusForbidden)
			}
		}
		foreignProjectMove := map[string]any{
			"project_id":   "project_foreign",
			"request_id":   "auth-foreign-proj",
			"target_state": "Todo",
			"items":        []map[string]any{{"identifier": string(item.WorkItemID), "expected_revision": "1"}},
		}
		requireNativeStatus(t, callTool(service, "member", operatortool.BulkMoveItems, foreignProjectMove), http.StatusForbidden)
		if got := readIssue(t, service, "project_example", item.WorkItemID); got.State != "Backlog" || got.Revision != 1 {
			t.Fatalf("item mutated despite denied callers: %+v", got)
		}
	})

	t.Run("multi-entity isolation across two orgs and two projects in same Postgres DB", func(t *testing.T) {
		startupItem := createIssue(t, service, "org_startup", "project_example", "owner", "iso-startup-1", "Backlog", nil)
		foreignProjItem := createIssue(t, service, "org_startup", "project_foreign", "owner", "iso-foreign-proj-1", "Backlog", nil)
		otherOrgItem := createIssue(t, otherService, "org_other", "project_example", "owner", "iso-other-org-1", "Backlog", nil)

		sameRequestID := "shared-batch-request-id"
		startupRes := decodeBulk(t, callTool(service, "owner", operatortool.BulkMoveItems, map[string]any{
			"project_id":   "project_example",
			"request_id":   sameRequestID,
			"target_state": "Todo",
			"items": []map[string]any{
				{"identifier": string(startupItem.WorkItemID), "expected_revision": "1"},
				{"identifier": string(foreignProjItem.WorkItemID), "expected_revision": "1"},
				{"identifier": string(otherOrgItem.WorkItemID), "expected_revision": "1"},
			},
		}))
		if startupRes.SucceededCount != 1 || startupRes.FailedCount != 2 {
			t.Fatalf("startup isolation counts = (%d, %d), want (1, 2); results=%+v", startupRes.SucceededCount, startupRes.FailedCount, startupRes.Results)
		}
		if startupRes.Results[1].Status != "error" || startupRes.Results[2].Status != "error" {
			t.Fatalf("cross-project/cross-org items should fail: %+v", startupRes.Results)
		}
		if got := readIssue(t, service, "project_foreign", foreignProjItem.WorkItemID); got.State != "Backlog" || got.Revision != 1 {
			t.Fatalf("foreign project item mutated: %+v", got)
		}
		if got := readIssue(t, otherService, "project_example", otherOrgItem.WorkItemID); got.State != "Backlog" || got.Revision != 1 {
			t.Fatalf("other org item mutated: %+v", got)
		}

		otherRes := decodeBulk(t, callTool(otherService, "owner", operatortool.BulkMoveItems, map[string]any{
			"project_id":   "project_example",
			"request_id":   sameRequestID,
			"target_state": "Todo",
			"items": []map[string]any{
				{"identifier": string(otherOrgItem.WorkItemID), "expected_revision": "1"},
			},
		}))
		if otherRes.SucceededCount != 1 || otherRes.FailedCount != 0 {
			t.Fatalf("other org bulk move failed: %+v", otherRes)
		}
		if got := readIssue(t, otherService, "project_example", otherOrgItem.WorkItemID); got.State != "Todo" || got.Revision != 2 {
			t.Fatalf("other org item not moved: %+v", got)
		}
	})

	t.Run("definitive per-item failure replays without mutating on identical batch replay", func(t *testing.T) {
		editTarget := createIssue(t, service, "org_startup", "project_example", "member", "be-fail-replay-1", "Backlog", []string{"init"})
		editArgs := map[string]any{
			"project_id": "project_example",
			"request_id": "bulk-edit-fail-replay-1",
			"items": []map[string]any{
				{"identifier": string(editTarget.WorkItemID), "expected_revision": "2", "priority": 0},
				{"identifier": string(editTarget.WorkItemID), "expected_revision": "1", "priority": 1},
			},
		}
		firstEdit := decodeBulk(t, callTool(service, "member", operatortool.BulkEditItems, editArgs))
		if firstEdit.SucceededCount != 1 || firstEdit.FailedCount != 1 {
			t.Fatalf("first edit counts = (%d, %d), want (1, 1); results=%+v", firstEdit.SucceededCount, firstEdit.FailedCount, firstEdit.Results)
		}
		if firstEdit.Results[0].Status != "error" || firstEdit.Results[0].Error == nil || firstEdit.Results[0].Error.Code != "revision_conflict" || firstEdit.Results[0].Error.CurrentRevision != 1 {
			t.Fatalf("first edit index 0 = %+v, want revision_conflict current_revision=1", firstEdit.Results[0])
		}
		if firstEdit.Results[1].Status != "ok" || firstEdit.Results[1].Revision != 2 {
			t.Fatalf("first edit index 1 = %+v, want ok revision=2", firstEdit.Results[1])
		}
		editEventsBefore := countEvents(t, service, "project_example", editTarget.WorkItemID)

		replayEdit := decodeBulk(t, callTool(service, "member", operatortool.BulkEditItems, editArgs))
		if replayEdit.SucceededCount != 1 || replayEdit.FailedCount != 1 {
			t.Fatalf("replay edit counts = (%d, %d), want (1, 1); results=%+v", replayEdit.SucceededCount, replayEdit.FailedCount, replayEdit.Results)
		}
		if replayEdit.Results[0].Status != "error" || replayEdit.Results[0].Error == nil || replayEdit.Results[0].Error.Code != "revision_conflict" || replayEdit.Results[0].Error.CurrentRevision != 1 {
			t.Fatalf("replay edit index 0 = %+v, want replayed revision_conflict", replayEdit.Results[0])
		}
		if replayEdit.Results[1].Status != "ok" || replayEdit.Results[1].Revision != 2 {
			t.Fatalf("replay edit index 1 = %+v, want replayed ok revision=2", replayEdit.Results[1])
		}
		gotEdit := readIssue(t, service, "project_example", editTarget.WorkItemID)
		if gotEdit.Revision != 2 || gotEdit.Priority == nil || *gotEdit.Priority != 1 {
			t.Fatalf("item mutated during replay: %+v", gotEdit)
		}
		if countEvents(t, service, "project_example", editTarget.WorkItemID) != editEventsBefore {
			t.Fatalf("replay duplicated edit events")
		}

		moveTarget := createIssue(t, service, "org_startup", "project_example", "member", "bm-fail-replay-1", "Backlog", nil)
		moveArgs := map[string]any{
			"project_id": "project_example",
			"request_id": "bulk-move-fail-replay-1",
			"items": []map[string]any{
				{"identifier": string(moveTarget.WorkItemID), "expected_revision": "2", "target_state": "Cancelled"},
				{"identifier": string(moveTarget.WorkItemID), "expected_revision": "1", "target_state": "Todo"},
			},
		}
		firstMove := decodeBulk(t, callTool(service, "member", operatortool.BulkMoveItems, moveArgs))
		if firstMove.SucceededCount != 1 || firstMove.FailedCount != 1 {
			t.Fatalf("first move counts = (%d, %d), want (1, 1); results=%+v", firstMove.SucceededCount, firstMove.FailedCount, firstMove.Results)
		}
		moveEventsBefore := countEvents(t, service, "project_example", moveTarget.WorkItemID)

		replayMove := decodeBulk(t, callTool(service, "member", operatortool.BulkMoveItems, moveArgs))
		if replayMove.SucceededCount != 1 || replayMove.FailedCount != 1 {
			t.Fatalf("replay move counts = (%d, %d), want (1, 1); results=%+v", replayMove.SucceededCount, replayMove.FailedCount, replayMove.Results)
		}
		if replayMove.Results[0].Status != "error" || replayMove.Results[0].Error == nil || replayMove.Results[0].Error.Code != "revision_conflict" {
			t.Fatalf("replay move index 0 = %+v, want replayed revision_conflict", replayMove.Results[0])
		}
		gotMove := readIssue(t, service, "project_example", moveTarget.WorkItemID)
		if gotMove.Revision != 2 || gotMove.State != "Todo" {
			t.Fatalf("move target mutated during replay: %+v", gotMove)
		}
		if countEvents(t, service, "project_example", moveTarget.WorkItemID) != moveEventsBefore {
			t.Fatalf("replay duplicated move events")
		}
	})
}
