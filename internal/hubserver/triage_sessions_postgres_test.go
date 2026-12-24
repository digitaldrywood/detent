package hubserver

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/changerequest"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubLunaTriageBackend struct {
	response string
	err      error
}

func (b stubLunaTriageBackend) RunTurn(_ context.Context, _ runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	if b.err != nil {
		return runner.AgentTurnResult{}, b.err
	}
	if onUpdate != nil {
		if err := onUpdate(runner.AgentUpdate{
			Type:  runner.AgentUpdateMessageDelta,
			Delta: b.response,
		}); err != nil {
			return runner.AgentTurnResult{}, err
		}
	}
	return runner.AgentTurnResult{}, nil
}

func TestPostgresTriageSessionsEndToEnd(t *testing.T) {
	t.Parallel()
	admin := postgresStartupTemplate.Database(t)
	connection := startupConnection(t, admin, "detent_runtime_v2", "")
	key := hostedSharedKey(64)
	clock := time.Now().UTC().Truncate(time.Microsecond)
	states := append(humanWorkflowFixtureStates(), tracker.NativeState{Name: "Backlog", Transitions: []string{"Todo", "Cancelled"}})
	states = append(states, tracker.NativeState{Name: "Triage", Transitions: []string{"Todo", "Cancelled"}})
	states = hubrecords.NativeTriageStates(states)
	descriptor := hubTestPolicy()
	descriptor.Workflow = &policy.Workflow{Source: "example-workflow.yaml", Revision: descriptor.SourceRevision, States: states}
	descriptor = descriptor.WithID()

	permissions := map[string]apikey.Scope{
		"owner":    apikey.ScopeAdmin,
		"member":   apikey.ScopeWrite,
		"reporter": apikey.ScopeWrite,
		"reader":   apikey.ScopeRead,
	}
	roles := map[string]string{
		"owner":    "owner",
		"member":   "member",
		"reporter": "reporter",
		"reader":   "owner",
	}

	cfg := startupConfig(connection)
	cfg.Hosted.WorkOSOrganizationID = "provider_" + cfg.Hosted.OrganizationID
	cfg.Clock = func() time.Time { return clock }
	cfg.SecretKeys = secretTestKeys(t, "1", "1")
	plans := hostedplans.CapacityPlans()
	cfg.Hosted.Plans = &plans
	cfg.Hosted.SharedEntry = &hostedplans.HostedSharedEntry{
		Issuer:     "entry",
		PublicKeys: []ed25519.PublicKey{key.Public().(ed25519.PublicKey)},
		Generation: 1,
	}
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
			for _, user := range []string{"owner", "member", "reporter", "reader"} {
				id := "credential_" + user
				if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: id, Name: "Example " + user, Hash: apikey.HashToken(string(organization) + user), Scope: "operator", NativeOnly: true, CreatedAt: clock, UpdatedAt: clock, UserID: user, MembershipID: "membership_" + user, ProjectAccess: "selected", Kind: "personal"}); err != nil {
					return err
				}
				if err := w.CreateAccessMember(t.Context(), accessstore.Member{OrganizationID: organization, UserID: user, Email: user + "@example.test", MembershipID: "membership_" + user, Role: roles[user], Active: true, PrincipalID: id, CreatedAt: clock, UpdatedAt: clock}); err != nil {
					return err
				}
			}
			for _, projectID := range []tracker.ProjectID{"project_example", "project_other"} {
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
			for _, user := range []string{"owner", "member", "reporter", "reader"} {
				if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization, TokenID: "credential_" + user, ProjectID: "project_example"}); err != nil {
					return err
				}
				if err := w.CreateAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: organization, UserID: user, ProjectID: "project_example", CanWrite: true}); err != nil {
					return err
				}
			}
			if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization, TokenID: "credential_owner", ProjectID: "project_other"}); err != nil {
				return err
			}
			if err := w.CreateAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: organization, UserID: "owner", ProjectID: "project_other", CanWrite: true}); err != nil {
				return err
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

	assertionSeq := 0
	postEntry := func(target *Service, user, path string, payload any) *httptest.ResponseRecorder {
		t.Helper()
		assertionSeq++
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		claims := cloudassert.Claims{
			Issuer:               "entry",
			Audience:             target.config.Hosted.OrganizationID,
			ProviderOrganization: target.config.Hosted.WorkOSOrganizationID,
			Subject:              user,
			Role:                 roles[user],
			Generation:           1,
			Kind:                 cloudassert.KindKey,
			Method:               http.MethodPost,
			Path:                 path,
			BodyDigest:           cloudassert.BodyDigest(body),
			IssuedAt:             clock,
			ExpiresAt:            clock.Add(20 * time.Second),
			ID:                   "assert_" + user + "_" + string(rune('a'+(assertionSeq%26))) + "_" + time.Duration(assertionSeq).String(),
			Key: &apikey.KeyAuthority{
				ID:                "credential_" + user,
				CredentialBinding: apikey.HashToken(target.config.Hosted.OrganizationID + user),
				Kind:              "personal",
				Permission:        permissions[user],
				ProjectContext:    apikey.ProjectContext{Access: "all"},
			},
		}
		assertion, err := cloudassert.Sign(key, claims)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(cloudassert.Header, assertion)
		rec := httptest.NewRecorder()
		target.Handler().ServeHTTP(rec, req)
		return rec
	}

	callTool := func(target *Service, user, name string, args map[string]any) *httptest.ResponseRecorder {
		t.Helper()
		return postEntry(target, user, "/internal/v1/keys/call", map[string]any{
			"name":          name,
			"arguments":     args,
			"connection_id": "triage_" + user,
		})
	}

	listTools := func(t *testing.T, target *Service, user string) []string {
		t.Helper()
		rec := postEntry(target, user, "/internal/v1/keys/catalog", map[string]any{})
		requireNativeStatus(t, rec, http.StatusOK)
		var tools []struct {
			Name string `json:"name"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &tools); err != nil {
			t.Fatalf("decode tools: %v (%s)", err, rec.Body.String())
		}
		names := make([]string, 0, len(tools))
		for _, tool := range tools {
			names = append(names, tool.Name)
		}
		return names
	}

	decodeToolResult := func(t *testing.T, rec *httptest.ResponseRecorder, dst any) {
		t.Helper()
		requireNativeStatus(t, rec, http.StatusOK)
		if err := json.Unmarshal(rec.Body.Bytes(), dst); err != nil {
			t.Fatalf("decode tool json: %v (%s)", err, rec.Body.String())
		}
	}

	createIssue := func(target *Service, projectID, reqID, title string, prio int) tracker.NativeIssue {
		t.Helper()
		rec := callTool(target, "owner", operatortool.FileIssue, map[string]any{
			"project_id":  projectID,
			"request_id":  reqID,
			"title":       title,
			"description": "## Problem\nNeed triage\n\n## Acceptance criteria\n- Done\n",
			"state":       "Backlog",
			"priority":    prio,
		})
		var out struct {
			Data tracker.NativeIssue `json:"data"`
		}
		decodeToolResult(t, rec, &out)
		return out.Data
	}

	issue1 := createIssue(service, "project_example", "file-1", "Backlog item one", 1)
	issue2 := createIssue(service, "project_example", "file-2", "Backlog item two", 2)
	issue3 := createIssue(service, "project_example", "file-3", "Backlog item three", 3)
	issueOtherOrg := createIssue(otherService, "project_example", "file-other-1", "Other org backlog item", 1)

	ownerScope := hubscope.NativeScope{
		Organization: "org_startup",
		Project:      "project_example",
		Credential: hubapi.APICredential{
			ID:                  "credential_owner",
			Hash:                apikey.HashToken("org_startupowner"),
			Scope:               hubapi.APIScopeAdmin,
			HostedRole:          "owner",
			HostedMembership:    "membership_owner",
			HostedPrincipal:     "owner",
			HostedKeyKind:       "personal",
			HostedKeyScope:      apikey.ScopeAdmin,
			HostedProjectAccess: hubapi.HostedProjectAccess("all"),
			EntryKey: &apikey.KeyAuthority{
				ID:                "credential_owner",
				CredentialBinding: apikey.HashToken("org_startupowner"),
				Kind:              "personal",
				Permission:        apikey.ScopeAdmin,
				ProjectContext:    apikey.ProjectContext{Access: "all"},
			},
			Hosted: &auth.HostedIdentity{
				Subject:        "owner",
				OrganizationID: "org_startup",
				SessionID:      "sess_owner",
				CreatedAt:      clock,
				ExpiresAt:      clock.Add(time.Hour),
			},
		},
	}

	t.Run("reporter and read-only keys cannot see or call triage MCP tools", func(t *testing.T) {
		allTriageTools := []string{
			operatortool.CreateTriageSession,
			operatortool.UpdateTriageSession,
			operatortool.UpsertTriageItems,
			operatortool.UpdateTriageItemStage,
			operatortool.ClearTriageBucket,
			operatortool.ApplyTriageSession,
			operatortool.AnalyzeTriageSession,
			operatortool.GetTriageSession,
			operatortool.ListTriageSessions,
		}
		for _, deniedUser := range []string{"reporter", "reader"} {
			listedTools := listTools(t, service, deniedUser)
			for _, tool := range allTriageTools {
				for _, listed := range listedTools {
					if listed == tool {
						t.Fatalf("%s unexpectedly saw triage tool %s", deniedUser, tool)
					}
				}
			}
		}
		memberTools := listTools(t, service, "member")
		found := 0
		for _, listed := range memberTools {
			if operatortool.IsTriageTool(listed) {
				found++
			}
		}
		if found != len(allTriageTools) {
			t.Fatalf("member saw %d triage tools, want %d", found, len(allTriageTools))
		}
		deniedCalls := []struct {
			tool string
			args map[string]any
		}{
			{
				tool: operatortool.CreateTriageSession,
				args: map[string]any{"project_id": "project_example", "request_id": "denied-create-1", "title": "Forbidden"},
			},
			{
				tool: operatortool.ListTriageSessions,
				args: map[string]any{"project_id": "project_example"},
			},
			{
				tool: operatortool.UpdateTriageSession,
				args: map[string]any{"project_id": "project_example", "session_id": "ts_missing", "title": "Nope"},
			},
			{
				tool: operatortool.UpdateTriageItemStage,
				args: map[string]any{"project_id": "project_example", "session_id": "ts_missing", "work_item_id": string(issue1.WorkItemID), "staged_action": "todo"},
			},
			{
				tool: operatortool.ClearTriageBucket,
				args: map[string]any{"project_id": "project_example", "session_id": "ts_missing", "bucket_key": "ready"},
			},
			{
				tool: operatortool.ApplyTriageSession,
				args: map[string]any{"project_id": "project_example", "request_id": "denied-apply-1", "session_id": "ts_missing"},
			},
			{
				tool: operatortool.AnalyzeTriageSession,
				args: map[string]any{"project_id": "project_example", "session_id": "ts_missing"},
			},
		}
		for _, deniedUser := range []string{"reporter", "reader"} {
			for _, tc := range deniedCalls {
				rec := callTool(service, deniedUser, tc.tool, tc.args)
				requireNativeStatus(t, rec, http.StatusForbidden)
			}
		}
	})

	t.Run("MCP create, upsert pre-staging, preserve user_edited, idempotent replay, and multi-org/multi-project isolation", func(t *testing.T) {
		var created TriageSessionResponse
		decodeToolResult(t, callTool(service, "member", operatortool.CreateTriageSession, map[string]any{
			"project_id":  "project_example",
			"request_id":  "create-1",
			"title":       "Weekly Backlog Triage",
			"source_kind": "local_ai",
		}), &created)
		if created.Session.Status != corestore.TriageStatusWaiting {
			t.Fatalf("status = %q, want waiting", created.Session.Status)
		}

		// Idempotent replay returns exact same session.
		var replayed TriageSessionResponse
		decodeToolResult(t, callTool(service, "member", operatortool.CreateTriageSession, map[string]any{
			"project_id":  "project_example",
			"request_id":  "create-1",
			"title":       "Weekly Backlog Triage",
			"source_kind": "local_ai",
		}), &replayed)
		if replayed.Session.ID != created.Session.ID {
			t.Fatalf("replayed id = %q, want %q", replayed.Session.ID, created.Session.ID)
		}

		// Upsert batch pre-stages ai_recommendation -> staged_action with decision_origin=ai_proposed.
		var upserted TriageUpsertItemsResponse
		decodeToolResult(t, callTool(service, "member", operatortool.UpsertTriageItems, map[string]any{
			"project_id": "project_example",
			"request_id": "upsert-1",
			"session_id": created.Session.ID,
			"items": []map[string]any{
				{
					"work_item_id":      string(issue1.WorkItemID),
					"bucket_key":        "ready",
					"bucket_label":      "Ready to Ship",
					"bucket_order":      0,
					"item_order":        0,
					"ai_summary":        "Well-scoped bug fix",
					"ai_recommendation": "todo",
					"ai_rationale":      "Clear repro and acceptance criteria",
					"staged_priority":   1,
				},
				{
					"work_item_id":      string(issue2.WorkItemID),
					"bucket_key":        "stale",
					"bucket_label":      "Stale / Obsolete",
					"bucket_order":      1,
					"item_order":        0,
					"ai_summary":        "Superseded work",
					"ai_recommendation": "cancel",
					"ai_rationale":      "Already addressed in main",
				},
			},
		}), &upserted)
		if upserted.Session.Status != corestore.TriageStatusActive {
			t.Fatalf("status after upsert = %q, want active", upserted.Session.Status)
		}
		if upserted.UpsertedCount != 2 || upserted.Session.TotalItems != 2 {
			t.Fatalf("upserted = %d total = %d, want 2", upserted.UpsertedCount, upserted.Session.TotalItems)
		}

		var fetched TriageSessionResponse
		decodeToolResult(t, callTool(service, "member", operatortool.GetTriageSession, map[string]any{
			"project_id": "project_example",
			"session_id": created.Session.ID,
		}), &fetched)
		if len(fetched.Items) != 2 {
			t.Fatalf("fetched items = %d, want 2", len(fetched.Items))
		}
		if fetched.Items[0].StagedAction != corestore.TriageActionTodo || fetched.Items[0].DecisionOrigin != corestore.TriageOriginAIProposed {
			t.Fatalf("item[0] staged = (%q, %q), want (todo, ai_proposed)", fetched.Items[0].StagedAction, fetched.Items[0].DecisionOrigin)
		}
		if fetched.Items[0].Issue == nil || fetched.Items[0].Issue.Title == "" || fetched.Items[0].Issue.Body != "" {
			t.Fatalf("MCP get_triage_session should return compact issue without body: %+v", fetched.Items[0].Issue)
		}

		// User edits item 1 -> decision_origin = user_edited.
		edited, err := service.triageSessions().UpdateItemStage(t.Context(), ownerScope, created.Session.ID, string(issue1.WorkItemID), TriageStageEditRequest{
			StagedAction: corestore.TriageActionBacklog,
			StagedNote:   "Wait for next sprint",
		})
		if err != nil {
			t.Fatalf("update stage: %v", err)
		}
		if edited.DecisionOrigin != corestore.TriageOriginUserEdited || edited.StagedAction != corestore.TriageActionBacklog {
			t.Fatalf("edited = (%q, %q), want (user_edited, backlog)", edited.DecisionOrigin, edited.StagedAction)
		}

		// Re-upserting from AI must NOT clobber user_edited override!
		var reupserted TriageUpsertItemsResponse
		decodeToolResult(t, callTool(service, "member", operatortool.UpsertTriageItems, map[string]any{
			"project_id": "project_example",
			"request_id": "upsert-2",
			"session_id": created.Session.ID,
			"items": []map[string]any{
				{
					"work_item_id":      string(issue1.WorkItemID),
					"bucket_key":        "ready",
					"bucket_label":      "Ready to Ship",
					"ai_summary":        "Updated summary",
					"ai_recommendation": "cancel",
					"ai_rationale":      "Changed mind",
				},
			},
		}), &reupserted)
		if reupserted.UpsertedCount != 1 || reupserted.Session.TotalItems != 2 || reupserted.Session.EditedItems != 1 {
			t.Fatalf("reupserted summary = %+v", reupserted)
		}
		var refetched TriageSessionResponse
		decodeToolResult(t, callTool(service, "member", operatortool.GetTriageSession, map[string]any{
			"project_id": "project_example",
			"session_id": created.Session.ID,
		}), &refetched)
		if refetched.Items[0].StagedAction != corestore.TriageActionBacklog || refetched.Items[0].DecisionOrigin != corestore.TriageOriginUserEdited || refetched.Items[0].StagedNote != "Wait for next sprint" {
			t.Fatalf("user_edited override was clobbered: %+v", refetched.Items[0])
		}
		if refetched.Items[0].AISummary != "Updated summary" {
			t.Fatalf("ai_summary was not refreshed: %q", refetched.Items[0].AISummary)
		}

		// Multi-project isolation: member without grant on project_other cannot read/mutate project_other,
		// and owner reading project_other cannot see project_example's session.
		foreignMemberRec := callTool(service, "member", operatortool.GetTriageSession, map[string]any{
			"project_id": "project_other",
			"session_id": created.Session.ID,
		})
		requireNativeStatus(t, foreignMemberRec, http.StatusForbidden)

		foreignOwnerRec := callTool(service, "owner", operatortool.GetTriageSession, map[string]any{
			"project_id": "project_other",
			"session_id": created.Session.ID,
		})
		if foreignOwnerRec.Code == http.StatusOK {
			t.Fatalf("expected error reading project_example session from project_other, got %s", foreignOwnerRec.Body.String())
		}

		// Multi-org isolation: org_other creates its own session independently and cannot see org_startup's session.
		var otherCreated TriageSessionResponse
		decodeToolResult(t, callTool(otherService, "owner", operatortool.CreateTriageSession, map[string]any{
			"project_id": "project_example",
			"request_id": "other-create-1",
			"title":      "Other Org Triage",
		}), &otherCreated)
		var otherUpserted TriageUpsertItemsResponse
		decodeToolResult(t, callTool(otherService, "owner", operatortool.UpsertTriageItems, map[string]any{
			"project_id": "project_example",
			"request_id": "other-upsert-1",
			"session_id": otherCreated.Session.ID,
			"items": []map[string]any{
				{
					"work_item_id":      string(issueOtherOrg.WorkItemID),
					"bucket_key":        "other",
					"bucket_label":      "Other",
					"ai_recommendation": "todo",
				},
			},
		}), &otherUpserted)
		if otherUpserted.UpsertedCount != 1 {
			t.Fatalf("other org upsert = %d, want 1", otherUpserted.UpsertedCount)
		}
		var otherList TriageSessionListResponse
		decodeToolResult(t, callTool(otherService, "owner", operatortool.ListTriageSessions, map[string]any{
			"project_id": "project_example",
		}), &otherList)
		if len(otherList.Sessions) != 1 || otherList.Sessions[0].ID != otherCreated.Session.ID {
			t.Fatalf("org_other list leaked sessions: %+v", otherList.Sessions)
		}
	})

	t.Run("Luna analysis populates bounded slice with pre-staged ai_proposed items", func(t *testing.T) {
		lunaResp, err := json.Marshal([]LunaTriageProposal{
			{
				WorkItemID:       string(issue1.WorkItemID),
				BucketKey:        "quick_wins",
				BucketLabel:      "Quick Wins",
				AISummary:        "Ready for Todo",
				AIRecommendation: "todo",
				AIRationale:      "High impact, small diff",
				StagedPriority:   new(0),
			},
			{
				WorkItemID:       string(issue3.WorkItemID),
				BucketKey:        "cleanup",
				BucketLabel:      "Cleanup",
				AISummary:        "Duplicate",
				AIRecommendation: "cancel",
				AIRationale:      "Duplicate of #1",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		prevConv := service.config.Conversation
		service.config.Conversation = &conversations.ConversationConfig{
			Backend: stubLunaTriageBackend{response: "```json\n" + string(lunaResp) + "\n```"},
		}
		defer func() { service.config.Conversation = prevConv }()

		created, err := service.triageSessions().Create(t.Context(), ownerScope, TriageCreateRequest{
			RequestID:  "luna-create-1",
			Title:      "Luna Triage",
			SourceKind: corestore.TriageSourceLuna,
			LunaScope:  "all",
			LunaLimit:  10,
			LunaFocus:  "Prioritize quick wins",
		})
		if err != nil {
			t.Fatalf("create luna session: %v", err)
		}
		if created.Session.Status != corestore.TriageStatusActive || len(created.Items) != 2 {
			t.Fatalf("luna session = %+v, items=%d", created.Session, len(created.Items))
		}
		if created.Items[0].DecisionOrigin != corestore.TriageOriginAIProposed || created.Items[0].StagedAction != corestore.TriageActionTodo {
			t.Fatalf("luna item[0] = %+v", created.Items[0])
		}
	})

	t.Run("Batch Apply commits valid items, isolates stale-revision failure, and recovers on retry", func(t *testing.T) {
		manual, err := service.triageSessions().Create(t.Context(), ownerScope, TriageCreateRequest{
			RequestID:     "manual-apply-1",
			Title:         "Manual Batch Apply",
			SourceKind:    corestore.TriageSourceManual,
			ManualGroupBy: "priority",
		})
		if err != nil {
			t.Fatalf("create manual session: %v", err)
		}
		if len(manual.Items) < 3 {
			t.Fatalf("manual items = %d, want >= 3", len(manual.Items))
		}

		// Stage issue1 -> todo, issue2 -> cancel, issue3 -> transfer to project_other.
		if _, err := service.triageSessions().UpdateItemStage(t.Context(), ownerScope, manual.Session.ID, string(issue1.WorkItemID), TriageStageEditRequest{
			StagedAction:   corestore.TriageActionTodo,
			StagedPriority: new(0),
			StagedNote:     "Promoting to Todo",
		}); err != nil {
			t.Fatalf("stage issue1: %v", err)
		}
		if _, err := service.triageSessions().UpdateItemStage(t.Context(), ownerScope, manual.Session.ID, string(issue2.WorkItemID), TriageStageEditRequest{
			StagedAction: corestore.TriageActionCancel,
			StagedNote:   "No longer needed",
		}); err != nil {
			t.Fatalf("stage issue2: %v", err)
		}
		if _, err := service.triageSessions().UpdateItemStage(t.Context(), ownerScope, manual.Session.ID, string(issue3.WorkItemID), TriageStageEditRequest{
			StagedAction:          corestore.TriageActionTransfer,
			StagedTargetProjectID: "project_other",
			StagedNote:            "Belongs in other project",
		}); err != nil {
			t.Fatalf("stage issue3: %v", err)
		}

		// Pass a stale revision for issue2 so issue2 fails with revision_conflict while issue1 & issue3 succeed!
		applyRes, err := service.triageSessions().Apply(t.Context(), ownerScope, manual.Session.ID, TriageApplyRequest{
			RequestID: "apply-batch-1",
			Revisions: map[string]int64{
				string(issue1.WorkItemID): int64(issue1.Revision),
				string(issue2.WorkItemID): 999999,
				string(issue3.WorkItemID): int64(issue3.Revision),
			},
		})
		if err != nil {
			t.Fatalf("apply batch: %v", err)
		}
		if applyRes.SucceededCount != 2 || applyRes.FailedCount != 1 {
			for _, r := range applyRes.Results {
				if r.Error != nil {
					t.Logf("item %s (%s) err: %+v", r.WorkItemID, r.Action, *r.Error)
				}
			}
			t.Fatalf("apply counts = (%d succeeded, %d failed), want (2, 1)", applyRes.SucceededCount, applyRes.FailedCount)
		}
		if applyRes.Session.FailedItems != 1 || applyRes.Session.AppliedItems != 2 {
			t.Fatalf("session counts = (applied=%d, failed=%d), want (2, 1)", applyRes.Session.AppliedItems, applyRes.Session.FailedItems)
		}

		// Retry failed only using fresh revision from Hub -> recovers cleanly and marks session completed!
		retryRes, err := service.triageSessions().Apply(t.Context(), ownerScope, manual.Session.ID, TriageApplyRequest{
			RequestID:       "apply-batch-retry-1",
			RetryFailedOnly: true,
		})
		if err != nil {
			t.Fatalf("retry failed: %v", err)
		}
		if retryRes.SucceededCount != 1 || retryRes.FailedCount != 0 {
			t.Fatalf("retry counts = (%d succeeded, %d failed), want (1, 0): %+v", retryRes.SucceededCount, retryRes.FailedCount, retryRes.Results)
		}
		if retryRes.Session.Status != corestore.TriageStatusCompleted {
			t.Fatalf("session status after retry = %q, want completed", retryRes.Session.Status)
		}
	})

	t.Run("issues moved out of Backlog elsewhere leave the session and are never applied", func(t *testing.T) {
		moved := createIssue(service, "project_example", "file-moved", "Moved from the board", 1)
		kept := createIssue(service, "project_example", "file-kept", "Still in Backlog", 2)
		created, err := service.triageSessions().Create(t.Context(), ownerScope, TriageCreateRequest{
			RequestID: "manual-moved-1", SourceKind: corestore.TriageSourceManual, ManualGroupBy: "priority",
		})
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		for _, issue := range []tracker.NativeIssue{moved, kept} {
			if _, err := service.triageSessions().UpdateItemStage(t.Context(), ownerScope, created.Session.ID, string(issue.WorkItemID), TriageStageEditRequest{StagedAction: corestore.TriageActionCancel}); err != nil {
				t.Fatalf("stage: %v", err)
			}
		}
		if _, err := service.transitionNativeIssueCommand(t.Context(), ownerScope, string(moved.WorkItemID), tracker.Transition{
			Mutation: tracker.Mutation{IdempotencyKey: "board-move-1"}, State: "Todo", Reason: "user_requested", ExpectedRevision: moved.Revision,
		}); err != nil {
			t.Fatalf("move on board: %v", err)
		}

		view, err := service.triageSessions().Get(t.Context(), ownerScope, created.Session.ID)
		if err != nil {
			t.Fatalf("get session: %v", err)
		}
		left := map[tracker.NativeWorkItemID]bool{}
		for _, item := range view.Items {
			left[item.WorkItemID] = item.LeftBacklog
		}
		if !left[moved.WorkItemID] || left[kept.WorkItemID] {
			t.Fatalf("left backlog = %v, want only %s", left, moved.WorkItemID)
		}
		if view.Session.MovedItems != 1 || view.Session.PendingItems != created.Session.PendingItems-1 || view.Session.DecidedItems != 1 {
			t.Fatalf("session counts = %+v", view.Session)
		}
		listed, err := service.triageSessions().List(t.Context(), ownerScope, corestore.TriageStatusActive, 10)
		if err != nil {
			t.Fatalf("list sessions: %v", err)
		}
		found := false
		for _, session := range listed.Sessions {
			if session.ID == created.Session.ID {
				found = true
				if session != view.Session {
					t.Fatalf("listed session = %+v, want %+v", session, view.Session)
				}
			}
		}
		if !found {
			t.Fatalf("session %s missing from list", created.Session.ID)
		}

		applied, err := service.triageSessions().Apply(t.Context(), ownerScope, created.Session.ID, TriageApplyRequest{RequestID: "apply-moved-1"})
		if err != nil {
			t.Fatalf("apply: %v", err)
		}
		if len(applied.Results) != 1 || applied.Results[0].WorkItemID != kept.WorkItemID || applied.SucceededCount != 1 {
			t.Fatalf("apply results = %+v, want only %s", applied.Results, kept.WorkItemID)
		}
		live, err := service.readWorkItem(t.Context(), ownerScope, string(moved.WorkItemID))
		if err != nil {
			t.Fatalf("read moved issue: %v", err)
		}
		if live.State != "Todo" {
			t.Fatalf("moved issue state = %q, want Todo", live.State)
		}
	})

	t.Run("MCP upsert_triage_items and get_triage_session stay under 256 KiB with 260 items", func(t *testing.T) {
		const totalItems = 260
		const batchSize = 50
		issueBody := "## Problem\n" + strings.Repeat("Detailed backlog context for issue body. ", 40) + "\n\n## Acceptance criteria\n- Verified\n"
		issueIDs := make([]tracker.NativeWorkItemID, 0, totalItems)
		for i := range totalItems {
			prio := i % 4
			raw, err := service.CreateNativeIssueCommand(t.Context(), ownerScope, tracker.CreateIssue{
				Mutation: tracker.Mutation{IdempotencyKey: fmt.Sprintf("bulk-triage-seed-%d", i)},
				Title:    fmt.Sprintf("Large backlog triage item %03d", i),
				Body:     issueBody,
				State:    "Backlog",
				Priority: &prio,
			})
			if err != nil {
				t.Fatalf("seed issue %d: %v", i, err)
			}
			var seeded tracker.NativeIssue
			if err := json.Unmarshal(raw, &seeded); err != nil {
				t.Fatalf("decode seeded issue %d: %v", i, err)
			}
			issueIDs = append(issueIDs, seeded.WorkItemID)
		}

		var created TriageSessionResponse
		decodeToolResult(t, callTool(service, "member", operatortool.CreateTriageSession, map[string]any{
			"project_id":  "project_example",
			"request_id":  "large-create-1",
			"title":       "260-Item Backlog Triage",
			"source_kind": "local_ai",
		}), &created)

		buckets := []struct {
			key   string
			label string
			order int
		}{
			{key: "ready", label: "Ready to Ship", order: 0},
			{key: "needs_info", label: "Needs Info", order: 1},
			{key: "stale", label: "Stale / Obsolete", order: 2},
			{key: "cleanup", label: "Cleanup", order: 3},
		}

		expectedBucketCounts := make(map[string]int, len(buckets))
		for start := 0; start < totalItems; start += batchSize {
			end := min(start+batchSize, totalItems)
			batch := make([]map[string]any, 0, end-start)
			for i := start; i < end; i++ {
				b := buckets[i%len(buckets)]
				expectedBucketCounts[b.key]++
				batch = append(batch, map[string]any{
					"work_item_id":      string(issueIDs[i]),
					"bucket_key":        b.key,
					"bucket_label":      b.label,
					"bucket_order":      b.order,
					"item_order":        i,
					"ai_summary":        fmt.Sprintf("Summary for item %03d: %s", i, strings.Repeat("concise triage summary ", 10)),
					"ai_recommendation": "todo",
					"ai_rationale":      fmt.Sprintf("Rationale for item %03d: %s", i, strings.Repeat("clear scope and criteria ", 10)),
					"staged_priority":   i % 4,
				})
			}
			reqID := fmt.Sprintf("large-upsert-batch-%d", start/batchSize)
			rec := callTool(service, "member", operatortool.UpsertTriageItems, map[string]any{
				"project_id": "project_example",
				"request_id": reqID,
				"session_id": created.Session.ID,
				"items":      batch,
			})
			if rec.Body.Len() >= operatortool.MaxResultBytes {
				t.Fatalf("upsert batch %d response size = %d, want < %d", start/batchSize, rec.Body.Len(), operatortool.MaxResultBytes)
			}
			var upserted TriageUpsertItemsResponse
			decodeToolResult(t, rec, &upserted)
			if upserted.UpsertedCount != len(batch) {
				t.Fatalf("batch %d upserted_count = %d, want %d", start/batchSize, upserted.UpsertedCount, len(batch))
			}
			if upserted.Session.TotalItems != end {
				t.Fatalf("batch %d session total_items = %d, want %d", start/batchSize, upserted.Session.TotalItems, end)
			}
			if upserted.Session.Status != corestore.TriageStatusActive {
				t.Fatalf("batch %d session status = %q, want active", start/batchSize, upserted.Session.Status)
			}
		}

		// Idempotent replay of the last batch stays compact and returns the same counts.
		lastBatchStart := 250
		lastBatch := make([]map[string]any, 0, totalItems-lastBatchStart)
		for i := lastBatchStart; i < totalItems; i++ {
			b := buckets[i%len(buckets)]
			lastBatch = append(lastBatch, map[string]any{
				"work_item_id":      string(issueIDs[i]),
				"bucket_key":        b.key,
				"bucket_label":      b.label,
				"bucket_order":      b.order,
				"item_order":        i,
				"ai_summary":        fmt.Sprintf("Summary for item %03d: %s", i, strings.Repeat("concise triage summary ", 10)),
				"ai_recommendation": "todo",
				"ai_rationale":      fmt.Sprintf("Rationale for item %03d: %s", i, strings.Repeat("clear scope and criteria ", 10)),
				"staged_priority":   i % 4,
			})
		}
		replayRec := callTool(service, "member", operatortool.UpsertTriageItems, map[string]any{
			"project_id": "project_example",
			"request_id": "large-upsert-batch-5",
			"session_id": created.Session.ID,
			"items":      lastBatch,
		})
		if replayRec.Body.Len() >= operatortool.MaxResultBytes {
			t.Fatalf("replayed upsert size = %d, want < %d", replayRec.Body.Len(), operatortool.MaxResultBytes)
		}
		var replayedUpsert TriageUpsertItemsResponse
		decodeToolResult(t, replayRec, &replayedUpsert)
		if replayedUpsert.UpsertedCount != 10 || replayedUpsert.Session.TotalItems != totalItems {
			t.Fatalf("replayed upsert = %+v", replayedUpsert)
		}

		// Paginate all 260 items over MCP get_triage_session.
		seen := make(map[tracker.NativeWorkItemID]struct{}, totalItems)
		var cursor string
		pages := 0
		for {
			args := map[string]any{
				"project_id": "project_example",
				"session_id": created.Session.ID,
			}
			if cursor != "" {
				args["cursor"] = cursor
			}
			rec := callTool(service, "member", operatortool.GetTriageSession, args)
			if rec.Body.Len() >= operatortool.MaxResultBytes {
				t.Fatalf("get_triage_session page %d size = %d, want < %d", pages, rec.Body.Len(), operatortool.MaxResultBytes)
			}
			var page TriageSessionResponse
			decodeToolResult(t, rec, &page)
			pages++
			if page.Session.TotalItems != totalItems {
				t.Fatalf("page %d total_items = %d, want %d", pages, page.Session.TotalItems, totalItems)
			}
			for _, item := range page.Items {
				if _, dup := seen[item.WorkItemID]; dup {
					t.Fatalf("duplicate work_item_id %s on page %d", item.WorkItemID, pages)
				}
				seen[item.WorkItemID] = struct{}{}
				if item.Issue == nil || item.Issue.Title == "" {
					t.Fatalf("page %d item %s missing compact issue summary", pages, item.WorkItemID)
				}
				if item.Issue.Body != "" {
					t.Fatalf("page %d item %s unexpectedly included full issue body over MCP", pages, item.WorkItemID)
				}
			}
			if !page.HasMore {
				if page.NextCursor != "" {
					t.Fatalf("final page unexpectedly returned next_cursor %q", page.NextCursor)
				}
				break
			}
			if page.NextCursor == "" {
				t.Fatalf("page %d had has_more=true without next_cursor", pages)
			}
			cursor = page.NextCursor
			if pages > 20 {
				t.Fatalf("pagination did not terminate after %d pages", pages)
			}
		}
		if len(seen) != totalItems {
			t.Fatalf("paginated unique items = %d, want %d across %d pages", len(seen), totalItems, pages)
		}

		// Filter by bucket_key with smaller page limit and cursor.
		bucketSeen := make(map[tracker.NativeWorkItemID]struct{})
		cursor = ""
		for {
			args := map[string]any{
				"project_id": "project_example",
				"session_id": created.Session.ID,
				"bucket_key": "ready",
				"limit":      25,
			}
			if cursor != "" {
				args["cursor"] = cursor
			}
			rec := callTool(service, "member", operatortool.GetTriageSession, args)
			if rec.Body.Len() >= operatortool.MaxResultBytes {
				t.Fatalf("filtered get_triage_session size = %d, want < %d", rec.Body.Len(), operatortool.MaxResultBytes)
			}
			var page TriageSessionResponse
			decodeToolResult(t, rec, &page)
			for _, item := range page.Items {
				if item.BucketKey != "ready" {
					t.Fatalf("filtered item bucket_key = %q, want ready", item.BucketKey)
				}
				bucketSeen[item.WorkItemID] = struct{}{}
			}
			if !page.HasMore {
				break
			}
			cursor = page.NextCursor
		}
		if len(bucketSeen) != expectedBucketCounts["ready"] {
			t.Fatalf("bucket ready count = %d, want %d", len(bucketSeen), expectedBucketCounts["ready"])
		}

		// Byte-budget truncation: 50 items with near-max AI text fields still stay under 256 KiB.
		heavyText := strings.Repeat("x", 1900)
		for batchIdx := range 5 {
			start := batchIdx * 10
			heavyBatch := make([]map[string]any, 0, 10)
			for i := start; i < start+10; i++ {
				heavyBatch = append(heavyBatch, map[string]any{
					"work_item_id":      string(issueIDs[i]),
					"bucket_key":        "heavy",
					"bucket_label":      "Heavy Text",
					"bucket_order":      0,
					"item_order":        i,
					"ai_summary":        heavyText,
					"ai_recommendation": "todo",
					"ai_rationale":      heavyText,
					"staged_note":       heavyText,
				})
			}
			heavyUpsertRec := callTool(service, "member", operatortool.UpsertTriageItems, map[string]any{
				"project_id": "project_example",
				"request_id": fmt.Sprintf("heavy-upsert-%d", batchIdx),
				"session_id": created.Session.ID,
				"items":      heavyBatch,
			})
			if heavyUpsertRec.Body.Len() >= operatortool.MaxResultBytes {
				t.Fatalf("heavy upsert %d size = %d, want < %d", batchIdx, heavyUpsertRec.Body.Len(), operatortool.MaxResultBytes)
			}
			requireNativeStatus(t, heavyUpsertRec, http.StatusOK)
		}

		heavySeen := make(map[tracker.NativeWorkItemID]struct{}, batchSize)
		cursor = ""
		heavyPages := 0
		for {
			args := map[string]any{
				"project_id": "project_example",
				"session_id": created.Session.ID,
				"bucket_key": "heavy",
				"limit":      50,
			}
			if cursor != "" {
				args["cursor"] = cursor
			}
			rec := callTool(service, "member", operatortool.GetTriageSession, args)
			if rec.Body.Len() >= operatortool.MaxResultBytes {
				t.Fatalf("heavy get page %d size = %d, want < %d", heavyPages, rec.Body.Len(), operatortool.MaxResultBytes)
			}
			var page TriageSessionResponse
			decodeToolResult(t, rec, &page)
			heavyPages++
			for _, item := range page.Items {
				heavySeen[item.WorkItemID] = struct{}{}
			}
			if !page.HasMore {
				break
			}
			cursor = page.NextCursor
		}
		if heavyPages < 2 || len(heavySeen) != batchSize {
			t.Fatalf("heavy bucket pagination = %d items across %d pages, want %d items across >=2 pages", len(heavySeen), heavyPages, batchSize)
		}

		// 128-byte bucket_key with JSON-escaped characters must still produce a cursor accepted by get_triage_session.
		escapedBucketKey := strings.Repeat("&", 128)
		escapedUpsertRec := callTool(service, "member", operatortool.UpsertTriageItems, map[string]any{
			"project_id": "project_example",
			"request_id": "escaped-bucket-upsert-1",
			"session_id": created.Session.ID,
			"items": []map[string]any{
				{
					"work_item_id":      string(issueIDs[0]),
					"bucket_key":        escapedBucketKey,
					"bucket_label":      "Escaped Bucket",
					"bucket_order":      9,
					"item_order":        0,
					"ai_recommendation": "todo",
				},
				{
					"work_item_id":      string(issueIDs[1]),
					"bucket_key":        escapedBucketKey,
					"bucket_label":      "Escaped Bucket",
					"bucket_order":      9,
					"item_order":        1,
					"ai_recommendation": "todo",
				},
			},
		})
		requireNativeStatus(t, escapedUpsertRec, http.StatusOK)

		escapedSeen := make(map[tracker.NativeWorkItemID]struct{}, 2)
		cursor = ""
		for range 3 {
			args := map[string]any{
				"project_id": "project_example",
				"session_id": created.Session.ID,
				"bucket_key": escapedBucketKey,
				"limit":      1,
			}
			if cursor != "" {
				args["cursor"] = cursor
			}
			rec := callTool(service, "member", operatortool.GetTriageSession, args)
			var page TriageSessionResponse
			decodeToolResult(t, rec, &page)
			for _, item := range page.Items {
				escapedSeen[item.WorkItemID] = struct{}{}
			}
			if !page.HasMore {
				break
			}
			if len(page.NextCursor) > 1024 {
				t.Fatalf("escaped bucket next_cursor length = %d, want <= 1024", len(page.NextCursor))
			}
			cursor = page.NextCursor
		}
		if len(escapedSeen) != 2 {
			t.Fatalf("escaped bucket paginated items = %d, want 2", len(escapedSeen))
		}

		// HTTP/UI full session read still returns all items with full issue bodies.
		fullView, err := service.triageSessions().Get(t.Context(), ownerScope, created.Session.ID)
		if err != nil {
			t.Fatalf("full getTriageSessionCommand: %v", err)
		}
		if len(fullView.Items) != totalItems || fullView.HasMore || fullView.NextCursor != "" {
			t.Fatalf("full view = (%d items, has_more=%v, next_cursor=%q), want (%d, false, \"\")", len(fullView.Items), fullView.HasMore, fullView.NextCursor, totalItems)
		}
		if fullView.Items[0].Issue == nil || fullView.Items[0].Issue.Body == "" {
			t.Fatalf("HTTP/UI full view should retain issue body: %+v", fullView.Items[0].Issue)
		}

		// All 5 newly exposed management commands stay compact (<256 KiB) on this 260-item session.
		updateRec := callTool(service, "member", operatortool.UpdateTriageSession, map[string]any{
			"project_id": "project_example",
			"session_id": created.Session.ID,
			"title":      "260-Item Renamed",
		})
		if updateRec.Body.Len() >= operatortool.MaxResultBytes {
			t.Fatalf("update_triage_session size = %d, want < %d", updateRec.Body.Len(), operatortool.MaxResultBytes)
		}
		var updatedResp struct {
			Session corestore.TriageSession `json:"session"`
		}
		decodeToolResult(t, updateRec, &updatedResp)
		if updatedResp.Session.Title != "260-Item Renamed" {
			t.Fatalf("updated title = %q, want 260-Item Renamed", updatedResp.Session.Title)
		}

		stageRec := callTool(service, "member", operatortool.UpdateTriageItemStage, map[string]any{
			"project_id":      "project_example",
			"session_id":      created.Session.ID,
			"work_item_id":    string(issueIDs[0]),
			"staged_action":   "backlog",
			"staged_priority": 2,
			"staged_note":     "Keep in backlog for now",
		})
		if stageRec.Body.Len() >= operatortool.MaxResultBytes {
			t.Fatalf("update_triage_item_stage size = %d, want < %d", stageRec.Body.Len(), operatortool.MaxResultBytes)
		}
		var stageResp struct {
			Item corestore.TriageSessionItem `json:"item"`
		}
		decodeToolResult(t, stageRec, &stageResp)
		if stageResp.Item.StagedAction != corestore.TriageActionBacklog || stageResp.Item.DecisionOrigin != corestore.TriageOriginUserEdited {
			t.Fatalf("staged item = (%q, %q), want (backlog, user_edited)", stageResp.Item.StagedAction, stageResp.Item.DecisionOrigin)
		}

		clearRec := callTool(service, "member", operatortool.ClearTriageBucket, map[string]any{
			"project_id": "project_example",
			"session_id": created.Session.ID,
			"bucket_key": "cleanup",
		})
		if clearRec.Body.Len() >= operatortool.MaxResultBytes {
			t.Fatalf("clear_triage_bucket size = %d, want < %d", clearRec.Body.Len(), operatortool.MaxResultBytes)
		}
		var clearResp struct {
			Session   corestore.TriageSession `json:"session"`
			BucketKey string                  `json:"bucket_key"`
		}
		decodeToolResult(t, clearRec, &clearResp)
		if clearResp.BucketKey != "cleanup" || clearResp.Session.TotalItems != totalItems {
			t.Fatalf("clear bucket resp = %+v", clearResp)
		}

		// Bounded apply_triage_session processes at most 25 items per call and reports remaining_count/has_more.
		applyRec := callTool(service, "member", operatortool.ApplyTriageSession, map[string]any{
			"project_id": "project_example",
			"request_id": "large-apply-batch-1",
			"session_id": created.Session.ID,
			"bucket_key": "ready",
		})
		if applyRec.Body.Len() >= operatortool.MaxResultBytes {
			t.Fatalf("apply_triage_session size = %d, want < %d", applyRec.Body.Len(), operatortool.MaxResultBytes)
		}
		var applyResp TriageApplyResponse
		decodeToolResult(t, applyRec, &applyResp)
		if len(applyResp.Results) != corestore.TriageApplyBatchMax || applyResp.SucceededCount != corestore.TriageApplyBatchMax || !applyResp.HasMore || applyResp.RemainingCount <= 0 {
			t.Fatalf("bounded apply = (results=%d, succeeded=%d, has_more=%v, remaining=%d)", len(applyResp.Results), applyResp.SucceededCount, applyResp.HasMore, applyResp.RemainingCount)
		}

		// Idempotent replay of apply_triage_session returns exact same result without re-applying.
		applyReplayRec := callTool(service, "member", operatortool.ApplyTriageSession, map[string]any{
			"project_id": "project_example",
			"request_id": "large-apply-batch-1",
			"session_id": created.Session.ID,
			"bucket_key": "ready",
		})
		var applyReplay TriageApplyResponse
		decodeToolResult(t, applyReplayRec, &applyReplay)
		if applyReplay.SucceededCount != applyResp.SucceededCount || applyReplay.RemainingCount != applyResp.RemainingCount || len(applyReplay.Results) != len(applyResp.Results) {
			t.Fatalf("replayed apply mismatch: got %+v, want %+v", applyReplay, applyResp)
		}

		// analyze_triage_session returns compact summary (<256 KiB) and preserves user_edited item.
		lunaResp, err := json.Marshal([]LunaTriageProposal{
			{
				WorkItemID:       string(issueIDs[0]),
				BucketKey:        "ready",
				BucketLabel:      "Ready to Ship",
				AISummary:        "Luna updated summary",
				AIRecommendation: "cancel",
				AIRationale:      "Luna recommends cancel",
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		prevConv := service.config.Conversation
		service.config.Conversation = &conversations.ConversationConfig{
			Backend: stubLunaTriageBackend{response: string(lunaResp)},
		}
		defer func() { service.config.Conversation = prevConv }()

		analyzeRec := callTool(service, "member", operatortool.AnalyzeTriageSession, map[string]any{
			"project_id": "project_example",
			"session_id": created.Session.ID,
			"scope":      "all",
			"limit":      10,
			"focus":      "Prioritize urgent fixes",
		})
		if analyzeRec.Body.Len() >= operatortool.MaxResultBytes {
			t.Fatalf("analyze_triage_session size = %d, want < %d", analyzeRec.Body.Len(), operatortool.MaxResultBytes)
		}
		var analyzeResp TriageAnalyzeSummaryResponse
		decodeToolResult(t, analyzeRec, &analyzeResp)
		if analyzeResp.Session.ID != created.Session.ID || analyzeResp.AnalyzedCount == 0 {
			t.Fatalf("analyze resp = %+v", analyzeResp)
		}
	})

	t.Run("MCP update_triage_session, update_triage_item_stage, clear_triage_bucket, apply_triage_session conflicts, and analyze_triage_session unavailable", func(t *testing.T) {
		itemA := createIssue(service, "project_example", "mcp-mgmt-a", "MCP management item A", 1)
		itemB := createIssue(service, "project_example", "mcp-mgmt-b", "MCP management item B", 2)

		var created TriageSessionResponse
		decodeToolResult(t, callTool(service, "member", operatortool.CreateTriageSession, map[string]any{
			"project_id":  "project_example",
			"request_id":  "mcp-mgmt-create-1",
			"title":       "MCP Management Session",
			"source_kind": "local_ai",
		}), &created)

		var upserted TriageUpsertItemsResponse
		decodeToolResult(t, callTool(service, "member", operatortool.UpsertTriageItems, map[string]any{
			"project_id": "project_example",
			"request_id": "mcp-mgmt-upsert-1",
			"session_id": created.Session.ID,
			"items": []map[string]any{
				{
					"work_item_id":      string(itemA.WorkItemID),
					"bucket_key":        "promote",
					"bucket_label":      "Promote",
					"ai_recommendation": "todo",
				},
				{
					"work_item_id":      string(itemB.WorkItemID),
					"bucket_key":        "drop",
					"bucket_label":      "Drop",
					"ai_recommendation": "cancel",
				},
			},
		}), &upserted)

		// update_triage_item_stage marks user_edited and survives subsequent AI upsert.
		var stageOut struct {
			Item corestore.TriageSessionItem `json:"item"`
		}
		decodeToolResult(t, callTool(service, "member", operatortool.UpdateTriageItemStage, map[string]any{
			"project_id":      "project_example",
			"session_id":      created.Session.ID,
			"work_item_id":    string(itemA.WorkItemID),
			"staged_action":   "todo",
			"staged_priority": 0,
			"staged_note":     "Urgent ship",
		}), &stageOut)
		if stageOut.Item.DecisionOrigin != corestore.TriageOriginUserEdited || stageOut.Item.StagedPriority == nil || *stageOut.Item.StagedPriority != 0 {
			t.Fatalf("unexpected staged item: %+v", stageOut.Item)
		}

		// clear_triage_bucket clears itemB in "drop" bucket.
		var clearOut struct {
			Session   corestore.TriageSession `json:"session"`
			BucketKey string                  `json:"bucket_key"`
		}
		decodeToolResult(t, callTool(service, "member", operatortool.ClearTriageBucket, map[string]any{
			"project_id": "project_example",
			"session_id": created.Session.ID,
			"bucket_key": "drop",
		}), &clearOut)
		if clearOut.Session.DecidedItems != 1 {
			t.Fatalf("decided_items after clear_triage_bucket = %d, want 1", clearOut.Session.DecidedItems)
		}

		// apply_triage_session enforces expected_actions conflict check.
		var conflictResp TriageApplyResponse
		decodeToolResult(t, callTool(service, "member", operatortool.ApplyTriageSession, map[string]any{
			"project_id":       "project_example",
			"request_id":       "mcp-mgmt-apply-conflict",
			"session_id":       created.Session.ID,
			"work_item_ids":    []string{string(itemA.WorkItemID)},
			"expected_actions": map[string]string{string(itemA.WorkItemID): "cancel"},
		}), &conflictResp)
		if conflictResp.FailedCount != 1 || len(conflictResp.Results) != 1 || conflictResp.Results[0].Error == nil || conflictResp.Results[0].Error.Code != "decision_conflict" {
			t.Fatalf("expected decision_conflict, got %+v", conflictResp)
		}

		// apply_triage_session succeeds with matching expected_actions and string revision.
		var okResp TriageApplyResponse
		decodeToolResult(t, callTool(service, "member", operatortool.ApplyTriageSession, map[string]any{
			"project_id":       "project_example",
			"request_id":       "mcp-mgmt-apply-ok",
			"session_id":       created.Session.ID,
			"work_item_ids":    []string{string(itemA.WorkItemID)},
			"revisions":        map[string]any{string(itemA.WorkItemID): fmt.Sprintf("%d", itemA.Revision)},
			"expected_actions": map[string]string{string(itemA.WorkItemID): "todo"},
		}), &okResp)
		if okResp.SucceededCount != 1 || okResp.FailedCount != 0 || okResp.Results[0].State != "Todo" {
			t.Fatalf("expected apply ok, got %+v", okResp)
		}

		// Reusing the same request_id with different arguments returns conflict.
		mismatchRec := callTool(service, "member", operatortool.ApplyTriageSession, map[string]any{
			"project_id":    "project_example",
			"request_id":    "mcp-mgmt-apply-ok",
			"session_id":    created.Session.ID,
			"work_item_ids": []string{string(itemB.WorkItemID)},
		})
		if mismatchRec.Code == http.StatusOK {
			t.Fatalf("expected conflict on mismatched request_id replay, got 200: %s", mismatchRec.Body.String())
		}

		// analyze_triage_session without Luna configured returns safe unavailable error.
		prevConv := service.config.Conversation
		service.config.Conversation = nil
		defer func() { service.config.Conversation = prevConv }()
		unavailRec := callTool(service, "member", operatortool.AnalyzeTriageSession, map[string]any{
			"project_id": "project_example",
			"session_id": created.Session.ID,
		})
		if unavailRec.Code == http.StatusOK || !strings.Contains(unavailRec.Body.String(), "luna_unavailable") {
			t.Fatalf("analyze without Luna = (%d, %s), want non-200 luna_unavailable", unavailRec.Code, unavailRec.Body.String())
		}

		// update_triage_session transitions session to archived and blocks further apply.
		var archivedOut struct {
			Session corestore.TriageSession `json:"session"`
		}
		decodeToolResult(t, callTool(service, "member", operatortool.UpdateTriageSession, map[string]any{
			"project_id": "project_example",
			"session_id": created.Session.ID,
			"status":     "archived",
		}), &archivedOut)
		if archivedOut.Session.Status != corestore.TriageStatusArchived {
			t.Fatalf("status = %q, want archived", archivedOut.Session.Status)
		}
		archivedApplyRec := callTool(service, "member", operatortool.ApplyTriageSession, map[string]any{
			"project_id": "project_example",
			"request_id": "mcp-mgmt-apply-archived",
			"session_id": created.Session.ID,
		})
		if archivedApplyRec.Code == http.StatusOK {
			t.Fatalf("expected error applying archived session, got 200: %s", archivedApplyRec.Body.String())
		}
	})

	t.Run("Batch Apply bounds per-request items over HTTP with 30s deadline across 80 items", func(t *testing.T) {
		const totalItems = 80
		createdIssues := make([]tracker.NativeIssue, 0, totalItems)
		for i := range totalItems {
			createdIssues = append(createdIssues, createIssue(
				service,
				"project_example",
				fmt.Sprintf("file-chunk-%d", i),
				fmt.Sprintf("Chunked backlog item %d", i+1),
				2,
			))
		}

		sessionResp, err := service.triageSessions().Create(t.Context(), ownerScope, TriageCreateRequest{
			RequestID:  "chunk-session-create",
			Title:      "Chunked Apply Session",
			SourceKind: corestore.TriageSourceLocalAI,
		})
		if err != nil {
			t.Fatalf("create session: %v", err)
		}

		allIDs := make([]string, 0, totalItems)
		for offset := 0; offset < totalItems; offset += corestore.TriageUpsertBatchMax {
			end := min(offset+corestore.TriageUpsertBatchMax, totalItems)
			upsertInputs := make([]TriageUpsertItemInput, 0, end-offset)
			for i := offset; i < end; i++ {
				iss := createdIssues[i]
				allIDs = append(allIDs, string(iss.WorkItemID))
				upsertInputs = append(upsertInputs, TriageUpsertItemInput{
					WorkItemID:       string(iss.WorkItemID),
					BucketKey:        "bulk",
					BucketLabel:      "Bulk Cleanup",
					BucketOrder:      0,
					ItemOrder:        i,
					AIRecommendation: corestore.TriageActionTodo,
				})
			}
			if _, err := service.triageSessions().UpsertItems(t.Context(), ownerScope, sessionResp.Session.ID, TriageUpsertItemsRequest{
				RequestID: fmt.Sprintf("chunk-session-upsert-%d", offset),
				Items:     upsertInputs,
			}); err != nil {
				t.Fatalf("upsert items [%d:%d]: %v", offset, end, err)
			}
		}

		applyPath := fmt.Sprintf("/api/v2/organizations/%s/projects/project_example/triage-sessions/%s/apply", service.config.Hosted.OrganizationID, sessionResp.Session.ID)
		postApplyHTTP := func(t *testing.T, payload TriageApplyRequest) *httptest.ResponseRecorder {
			t.Helper()
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			claims := cloudassert.Claims{
				Issuer:               "entry",
				Audience:             service.config.Hosted.OrganizationID,
				Generation:           1,
				Kind:                 cloudassert.KindBrowser,
				Method:               http.MethodPost,
				Path:                 applyPath,
				BodyDigest:           cloudassert.BodyDigest(body),
				IssuedAt:             clock,
				ExpiresAt:            clock.Add(cloudassert.MaxLifetime),
				ID:                   hubapi.NewID("assert"),
				Subject:              "owner",
				Email:                "owner@example.test",
				ProviderOrganization: service.config.Hosted.WorkOSOrganizationID,
				ProviderSession:      "session_owner",
				SessionCreatedAt:     clock,
				SessionExpiresAt:     clock.Add(time.Hour),
				AccessExpiresAt:      clock.Add(time.Hour),
				Role:                 "owner",
				Binding:              strings.Repeat("b", 64),
				CSRF:                 strings.Repeat("c", 64),
			}
			assertion, err := cloudassert.Sign(key, claims)
			if err != nil {
				t.Fatal(err)
			}
			reqCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, applyPath, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-CSRF-Token", claims.CSRF)
			req.Header.Set(cloudassert.Header, assertion)
			rec := httptest.NewRecorder()
			service.Handler().ServeHTTP(rec, req)
			return rec
		}

		// Explicit work_item_ids above TriageApplyBatchMax is rejected with 400 invalid_request.
		oversizedRec := postApplyHTTP(t, TriageApplyRequest{
			RequestID:   "chunk-too-large",
			WorkItemIDs: allIDs,
		})
		if oversizedRec.Code != http.StatusBadRequest {
			t.Fatalf("oversized work_item_ids status = %d, want 400 (%s)", oversizedRec.Code, oversizedRec.Body.String())
		}
		var errBody hubapi.APIErrorResponse
		if err := json.Unmarshal(oversizedRec.Body.Bytes(), &errBody); err != nil {
			t.Fatalf("decode oversized error body: %v (%s)", err, oversizedRec.Body.String())
		}
		if errBody.Code != "invalid_request" {
			t.Fatalf("oversized error code = %q, want invalid_request", errBody.Code)
		}

		decodeApply := func(t *testing.T, rec *httptest.ResponseRecorder) TriageApplyResponse {
			t.Helper()
			requireNativeStatus(t, rec, http.StatusOK)
			var out TriageApplyResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
				t.Fatalf("decode apply response: %v (%s)", err, rec.Body.String())
			}
			return out
		}

		// Unfiltered apply caps at TriageApplyBatchMax (25) and reports remaining_count=55, has_more=true.
		firstChunk := decodeApply(t, postApplyHTTP(t, TriageApplyRequest{
			RequestID: "chunk-apply-1",
			BucketKey: "bulk",
		}))
		if firstChunk.SucceededCount != corestore.TriageApplyBatchMax || firstChunk.FailedCount != 0 {
			t.Fatalf("first chunk counts = (%d succeeded, %d failed), want (%d, 0)", firstChunk.SucceededCount, firstChunk.FailedCount, corestore.TriageApplyBatchMax)
		}
		if firstChunk.RemainingCount != totalItems-corestore.TriageApplyBatchMax || !firstChunk.HasMore {
			t.Fatalf("first chunk partial progress = (remaining=%d, has_more=%v), want (%d, true)", firstChunk.RemainingCount, firstChunk.HasMore, totalItems-corestore.TriageApplyBatchMax)
		}
		if firstChunk.Session.Status != corestore.TriageStatusActive || firstChunk.Session.AppliedItems != 25 || firstChunk.Session.PendingItems != 55 {
			t.Fatalf("session after first chunk = %+v, want active with 25 applied and 55 pending", firstChunk.Session)
		}

		// Replaying chunk-apply-1 with the same payload returns the stored receipt without applying items 26..50.
		replayedFirstChunk := decodeApply(t, postApplyHTTP(t, TriageApplyRequest{
			RequestID: "chunk-apply-1",
			BucketKey: "bulk",
		}))
		if replayedFirstChunk.SucceededCount != corestore.TriageApplyBatchMax || replayedFirstChunk.FailedCount != 0 || replayedFirstChunk.RemainingCount != totalItems-corestore.TriageApplyBatchMax || !replayedFirstChunk.HasMore {
			t.Fatalf("replayed first chunk = (succeeded=%d, failed=%d, remaining=%d, has_more=%v), want (%d, 0, %d, true)", replayedFirstChunk.SucceededCount, replayedFirstChunk.FailedCount, replayedFirstChunk.RemainingCount, replayedFirstChunk.HasMore, corestore.TriageApplyBatchMax, totalItems-corestore.TriageApplyBatchMax)
		}
		if replayedFirstChunk.Session.Status != corestore.TriageStatusActive || replayedFirstChunk.Session.AppliedItems != 25 || replayedFirstChunk.Session.PendingItems != 55 {
			t.Fatalf("session from replayed first chunk = %+v, want active with 25 applied and 55 pending", replayedFirstChunk.Session)
		}
		afterReplay, err := service.triageSessions().Get(t.Context(), ownerScope, sessionResp.Session.ID)
		if err != nil {
			t.Fatalf("get session after replay: %v", err)
		}
		if afterReplay.Session.AppliedItems != 25 || afterReplay.Session.PendingItems != 55 {
			t.Fatalf("persisted session after replay = (applied=%d, pending=%d), want (25, 55)", afterReplay.Session.AppliedItems, afterReplay.Session.PendingItems)
		}
		conflictRec := postApplyHTTP(t, TriageApplyRequest{
			RequestID: "chunk-apply-1",
			BucketKey: "different-bucket",
		})
		if conflictRec.Code != http.StatusConflict {
			t.Fatalf("reused request_id with different payload status = %d, want 409 (%s)", conflictRec.Code, conflictRec.Body.String())
		}

		// Second chunk (25..50) via explicit work_item_ids succeeds cleanly within the 30s HTTP deadline.
		secondChunk := decodeApply(t, postApplyHTTP(t, TriageApplyRequest{
			RequestID:   "chunk-apply-2",
			BucketKey:   "bulk",
			WorkItemIDs: allIDs[25:50],
		}))
		if secondChunk.SucceededCount != 25 || secondChunk.FailedCount != 0 || secondChunk.RemainingCount != 0 || secondChunk.HasMore {
			t.Fatalf("second chunk = (succeeded=%d, failed=%d, remaining=%d, has_more=%v), want (25, 0, 0, false)", secondChunk.SucceededCount, secondChunk.FailedCount, secondChunk.RemainingCount, secondChunk.HasMore)
		}
		if secondChunk.Session.Status != corestore.TriageStatusActive || secondChunk.Session.AppliedItems != 50 || secondChunk.Session.PendingItems != 30 {
			t.Fatalf("session after second chunk = %+v, want active with 50 applied and 30 pending", secondChunk.Session)
		}

		// Third chunk (50..75) via unfiltered bucket apply caps at 25 and reports 5 remaining.
		thirdChunk := decodeApply(t, postApplyHTTP(t, TriageApplyRequest{
			RequestID: "chunk-apply-3",
			BucketKey: "bulk",
		}))
		if thirdChunk.SucceededCount != 25 || thirdChunk.FailedCount != 0 || thirdChunk.RemainingCount != 5 || !thirdChunk.HasMore {
			t.Fatalf("third chunk = (succeeded=%d, failed=%d, remaining=%d, has_more=%v), want (25, 0, 5, true)", thirdChunk.SucceededCount, thirdChunk.FailedCount, thirdChunk.RemainingCount, thirdChunk.HasMore)
		}
		if thirdChunk.Session.Status != corestore.TriageStatusActive || thirdChunk.Session.AppliedItems != 75 || thirdChunk.Session.PendingItems != 5 {
			t.Fatalf("session after third chunk = %+v, want active with 75 applied and 5 pending", thirdChunk.Session)
		}

		// Fourth chunk applies remaining 5 items with a stale revision on the last item -> 4 succeed, 1 fails.
		remainingIDs := allIDs[75:]
		lastIssue := createdIssues[totalItems-1]
		fourthChunk := decodeApply(t, postApplyHTTP(t, TriageApplyRequest{
			RequestID:   "chunk-apply-4",
			BucketKey:   "bulk",
			WorkItemIDs: remainingIDs,
			Revisions: map[string]int64{
				string(lastIssue.WorkItemID): 999999,
			},
		}))
		if fourthChunk.SucceededCount != 4 || fourthChunk.FailedCount != 1 || fourthChunk.RemainingCount != 0 || fourthChunk.HasMore {
			t.Fatalf("fourth chunk = (succeeded=%d, failed=%d, remaining=%d, has_more=%v), want (4, 1, 0, false)", fourthChunk.SucceededCount, fourthChunk.FailedCount, fourthChunk.RemainingCount, fourthChunk.HasMore)
		}
		if fourthChunk.Session.Status != corestore.TriageStatusActive || fourthChunk.Session.AppliedItems != totalItems-1 || fourthChunk.Session.PendingItems != 1 || fourthChunk.Session.FailedItems != 1 {
			t.Fatalf("session after fourth chunk = %+v", fourthChunk.Session)
		}

		// Retry only the remaining failed item -> session transitions to completed.
		finalChunk := decodeApply(t, postApplyHTTP(t, TriageApplyRequest{
			RequestID:       "chunk-apply-5",
			WorkItemIDs:     []string{string(lastIssue.WorkItemID)},
			RetryFailedOnly: true,
			Revisions: map[string]int64{
				string(lastIssue.WorkItemID): int64(lastIssue.Revision),
			},
		}))
		if finalChunk.SucceededCount != 1 || finalChunk.FailedCount != 0 {
			t.Fatalf("final chunk counts = (%d, %d), want (1, 0)", finalChunk.SucceededCount, finalChunk.FailedCount)
		}
		if finalChunk.Session.Status != corestore.TriageStatusCompleted || finalChunk.Session.PendingItems != 0 || finalChunk.Session.AppliedItems != totalItems {
			t.Fatalf("session after final chunk = %+v, want completed with %d applied", finalChunk.Session, totalItems)
		}
	})

	t.Run("interrupted apply before final receipt persistence does not apply extra candidates on replay", func(t *testing.T) {
		const totalItems = 55
		createdIssues := make([]tracker.NativeIssue, 0, totalItems)
		for i := range totalItems {
			iss := createIssue(service, "project_example", fmt.Sprintf("interrupt-file-%d", i), fmt.Sprintf("Interrupted apply issue %d", i), 2)
			createdIssues = append(createdIssues, iss)
		}

		sessionResp, err := service.triageSessions().Create(t.Context(), ownerScope, TriageCreateRequest{
			RequestID:  "interrupt-session-create",
			Title:      "Interrupted Apply Session",
			SourceKind: corestore.TriageSourceLocalAI,
		})
		if err != nil {
			t.Fatalf("create session: %v", err)
		}

		for offset := 0; offset < totalItems; offset += corestore.TriageUpsertBatchMax {
			end := min(offset+corestore.TriageUpsertBatchMax, totalItems)
			upsertInputs := make([]TriageUpsertItemInput, 0, end-offset)
			for i := offset; i < end; i++ {
				upsertInputs = append(upsertInputs, TriageUpsertItemInput{
					WorkItemID:       string(createdIssues[i].WorkItemID),
					BucketKey:        "bulk",
					BucketLabel:      "Bulk Cleanup",
					BucketOrder:      0,
					ItemOrder:        i,
					AIRecommendation: corestore.TriageActionTodo,
				})
			}
			if _, err := service.triageSessions().UpsertItems(t.Context(), ownerScope, sessionResp.Session.ID, TriageUpsertItemsRequest{
				RequestID: fmt.Sprintf("interrupt-session-upsert-%d", offset),
				Items:     upsertInputs,
			}); err != nil {
				t.Fatalf("upsert items [%d:%d]: %v", offset, end, err)
			}
		}

		applyPath := fmt.Sprintf("/api/v2/organizations/%s/projects/project_example/triage-sessions/%s/apply", service.config.Hosted.OrganizationID, sessionResp.Session.ID)
		postApplyHTTP := func(t *testing.T, payload TriageApplyRequest) *httptest.ResponseRecorder {
			t.Helper()
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			claims := cloudassert.Claims{
				Issuer:               "entry",
				Audience:             service.config.Hosted.OrganizationID,
				Generation:           1,
				Kind:                 cloudassert.KindBrowser,
				Method:               http.MethodPost,
				Path:                 applyPath,
				BodyDigest:           cloudassert.BodyDigest(body),
				IssuedAt:             clock,
				ExpiresAt:            clock.Add(cloudassert.MaxLifetime),
				ID:                   hubapi.NewID("assert"),
				Subject:              "owner",
				Email:                "owner@example.test",
				ProviderOrganization: service.config.Hosted.WorkOSOrganizationID,
				ProviderSession:      "session_owner",
				SessionCreatedAt:     clock,
				SessionExpiresAt:     clock.Add(time.Hour),
				AccessExpiresAt:      clock.Add(time.Hour),
				Role:                 "owner",
				Binding:              strings.Repeat("b", 64),
				CSRF:                 strings.Repeat("c", 64),
			}
			assertion, err := cloudassert.Sign(key, claims)
			if err != nil {
				t.Fatal(err)
			}
			reqCtx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, applyPath, bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("X-CSRF-Token", claims.CSRF)
			req.Header.Set(cloudassert.Header, assertion)
			rec := httptest.NewRecorder()
			service.Handler().ServeHTTP(rec, req)
			return rec
		}

		origRepo := service.config.TenantRepository
		pgRepo, ok := origRepo.(*postgres.Repository)
		if !ok {
			t.Fatalf("expected *postgres.Repository, got %T", origRepo)
		}
		faultRepo := &triageApplyCompleteFailRepository{
			Repository: pgRepo,
			targetKey:  "chunk-interrupted-1",
		}
		faultRepo.failCompleteOnce.Store(true)
		service.config.TenantRepository = faultRepo
		t.Cleanup(func() {
			service.config.TenantRepository = origRepo
		})

		// First request commits 25 items, then fails before final receipt persistence.
		interruptedRec := postApplyHTTP(t, TriageApplyRequest{
			RequestID: "chunk-interrupted-1",
			BucketKey: "bulk",
		})
		if !faultRepo.failedComplete.Load() {
			t.Fatal("expected injected CompleteReceipt failure to trigger")
		}
		if interruptedRec.Code != http.StatusConflict {
			t.Fatalf("interrupted apply status = %d, want 409 (%s)", interruptedRec.Code, interruptedRec.Body.String())
		}
		var interruptedErr hubapi.APIErrorResponse
		if err := json.Unmarshal(interruptedRec.Body.Bytes(), &interruptedErr); err != nil {
			t.Fatalf("decode interrupted error: %v (%s)", err, interruptedRec.Body.String())
		}
		if interruptedErr.Code != "idempotency_in_progress" {
			t.Fatalf("interrupted error code = %q, want idempotency_in_progress", interruptedErr.Code)
		}

		afterInterrupt, err := service.triageSessions().Get(t.Context(), ownerScope, sessionResp.Session.ID)
		if err != nil {
			t.Fatalf("get session after interrupt: %v", err)
		}
		if afterInterrupt.Session.AppliedItems != corestore.TriageApplyBatchMax || afterInterrupt.Session.PendingItems != totalItems-corestore.TriageApplyBatchMax {
			var firstCode, firstMsg string
			if len(afterInterrupt.Items) > 0 {
				firstCode = afterInterrupt.Items[0].LastErrorCode
				firstMsg = afterInterrupt.Items[0].LastErrorMessage
			}
			t.Fatalf("session after interrupt = (applied=%d, pending=%d, failed=%d, moved=%d, item0=%s:%s), want (%d, %d)", afterInterrupt.Session.AppliedItems, afterInterrupt.Session.PendingItems, afterInterrupt.Session.FailedItems, afterInterrupt.Session.MovedItems, firstCode, firstMsg, corestore.TriageApplyBatchMax, totalItems-corestore.TriageApplyBatchMax)
		}

		// Replaying the identical bucket-only request must NOT select or apply the next 25 candidates.
		replayRec := postApplyHTTP(t, TriageApplyRequest{
			RequestID: "chunk-interrupted-1",
			BucketKey: "bulk",
		})
		if replayRec.Code != http.StatusConflict {
			t.Fatalf("replay after interrupt status = %d, want 409 (%s)", replayRec.Code, replayRec.Body.String())
		}
		var replayErr hubapi.APIErrorResponse
		if err := json.Unmarshal(replayRec.Body.Bytes(), &replayErr); err != nil {
			t.Fatalf("decode replay error: %v (%s)", err, replayRec.Body.String())
		}
		if replayErr.Code != "idempotency_in_progress" {
			t.Fatalf("replay error code = %q, want idempotency_in_progress", replayErr.Code)
		}
		afterReplay, err := service.triageSessions().Get(t.Context(), ownerScope, sessionResp.Session.ID)
		if err != nil {
			t.Fatalf("get session after replay: %v", err)
		}
		if afterReplay.Session.AppliedItems != corestore.TriageApplyBatchMax || afterReplay.Session.PendingItems != totalItems-corestore.TriageApplyBatchMax {
			t.Fatalf("session after replay = (applied=%d, pending=%d), want (%d, %d) with no additional candidates applied", afterReplay.Session.AppliedItems, afterReplay.Session.PendingItems, corestore.TriageApplyBatchMax, totalItems-corestore.TriageApplyBatchMax)
		}

		// Reusing the same request_id with a different payload still returns 409 conflict without applying items.
		mismatchRec := postApplyHTTP(t, TriageApplyRequest{
			RequestID: "chunk-interrupted-1",
			BucketKey: "other-bucket",
		})
		if mismatchRec.Code != http.StatusConflict {
			t.Fatalf("mismatched replay status = %d, want 409 (%s)", mismatchRec.Code, mismatchRec.Body.String())
		}

		// A fresh request_id proceeds normally and applies the next 25 remaining items.
		nextRec := postApplyHTTP(t, TriageApplyRequest{
			RequestID: "chunk-after-interrupted-2",
			BucketKey: "bulk",
		})
		requireNativeStatus(t, nextRec, http.StatusOK)
		var nextResp TriageApplyResponse
		if err := json.Unmarshal(nextRec.Body.Bytes(), &nextResp); err != nil {
			t.Fatalf("decode next chunk: %v (%s)", err, nextRec.Body.String())
		}
		if nextResp.SucceededCount != corestore.TriageApplyBatchMax || nextResp.RemainingCount != totalItems-2*corestore.TriageApplyBatchMax || !nextResp.HasMore {
			t.Fatalf("next chunk = (succeeded=%d, remaining=%d, has_more=%v), want (%d, %d, true)", nextResp.SucceededCount, nextResp.RemainingCount, nextResp.HasMore, corestore.TriageApplyBatchMax, totalItems-2*corestore.TriageApplyBatchMax)
		}
		if nextResp.Session.AppliedItems != 2*corestore.TriageApplyBatchMax || nextResp.Session.PendingItems != totalItems-2*corestore.TriageApplyBatchMax {
			t.Fatalf("session after next chunk = (applied=%d, pending=%d), want (%d, %d)", nextResp.Session.AppliedItems, nextResp.Session.PendingItems, 2*corestore.TriageApplyBatchMax, totalItems-2*corestore.TriageApplyBatchMax)
		}
	})
}

type triageApplyCompleteFailRepository struct {
	*postgres.Repository
	targetKey        string
	failCompleteOnce atomic.Bool
	failedComplete   atomic.Bool
}

func (r *triageApplyCompleteFailRepository) WriteTenant(ctx context.Context, org tracker.OrganizationID, class corestore.Workload, fn func(tenantstore.Writer) error) error {
	return r.Repository.WriteTenant(ctx, org, class, func(w tenantstore.Writer) error {
		receipts, ok := w.(receiptstore.Writer)
		if !ok {
			return fn(w)
		}
		triageWriter, _ := w.(corestore.TriageSessionWriter)
		dispatchWriter, _ := w.(tenantstore.DispatchWriter)
		unreleasedLocker, _ := w.(leasestore.UnreleasedIssueLeaseLocker)
		fencedLocker, _ := w.(leasestore.FencedLeaseLocker)
		decisionWriter, _ := w.(corestore.DecisionRequestWriter)
		githubOutbox, _ := w.(projectstore.GitHubOutboxWriter)
		return fn(triageApplyCompleteFailWriter{
			Writer:                     w,
			TriageSessionWriter:        triageWriter,
			DispatchWriter:             dispatchWriter,
			UnreleasedIssueLeaseLocker: unreleasedLocker,
			FencedLeaseLocker:          fencedLocker,
			DecisionRequestWriter:      decisionWriter,
			GitHubOutboxWriter:         githubOutbox,
			receipts:                   receipts,
			repo:                       r,
		})
	})
}

type triageApplyCompleteFailWriter struct {
	tenantstore.Writer
	corestore.TriageSessionWriter
	tenantstore.DispatchWriter
	leasestore.UnreleasedIssueLeaseLocker
	leasestore.FencedLeaseLocker
	corestore.DecisionRequestWriter
	projectstore.GitHubOutboxWriter
	receipts receiptstore.Writer
	repo     *triageApplyCompleteFailRepository
}

func (w triageApplyCompleteFailWriter) ClaimReceipt(ctx context.Context, record receiptstore.Record) (receiptstore.Record, bool, error) {
	return w.receipts.ClaimReceipt(ctx, record)
}

func (w triageApplyCompleteFailWriter) CompleteReceipt(ctx context.Context, record receiptstore.Record) (receiptstore.Record, error) {
	if record.CommandKey == w.repo.targetKey && w.repo.failCompleteOnce.CompareAndSwap(true, false) {
		w.repo.failedComplete.Store(true)
		return receiptstore.Record{}, errors.New("injected triage apply CompleteReceipt failure")
	}
	return w.receipts.CompleteReceipt(ctx, record)
}

func (w triageApplyCompleteFailWriter) AbandonReceipt(ctx context.Context, actor, operation, key, hash string) error {
	return w.receipts.AbandonReceipt(ctx, actor, operation, key, hash)
}
