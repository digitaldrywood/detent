package hubserver

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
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
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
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

	t.Run("reporter cannot see or call triage MCP tools", func(t *testing.T) {
		reporterTools := listTools(t, service, "reporter")
		for _, tool := range []string{operatortool.CreateTriageSession, operatortool.UpsertTriageItems, operatortool.GetTriageSession, operatortool.ListTriageSessions} {
			for _, listed := range reporterTools {
				if listed == tool {
					t.Fatalf("reporter unexpectedly saw triage tool %s", tool)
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
		if found != 4 {
			t.Fatalf("member saw %d triage tools, want 4", found)
		}
		rec := callTool(service, "reporter", operatortool.CreateTriageSession, map[string]any{
			"project_id": "project_example",
			"request_id": "rep-create-1",
			"title":      "Forbidden",
		})
		requireNativeStatus(t, rec, http.StatusForbidden)
		rec = callTool(service, "reporter", operatortool.ListTriageSessions, map[string]any{
			"project_id": "project_example",
		})
		requireNativeStatus(t, rec, http.StatusForbidden)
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
		if upserted.UpsertedCount != 2 || len(upserted.Items) != 2 {
			t.Fatalf("upserted = %d items = %d, want 2", upserted.UpsertedCount, len(upserted.Items))
		}
		if upserted.Items[0].StagedAction != corestore.TriageActionTodo || upserted.Items[0].DecisionOrigin != corestore.TriageOriginAIProposed {
			t.Fatalf("item[0] staged = (%q, %q), want (todo, ai_proposed)", upserted.Items[0].StagedAction, upserted.Items[0].DecisionOrigin)
		}

		// User edits item 1 -> decision_origin = user_edited.
		edited, err := service.updateTriageSessionItemStageCommand(t.Context(), ownerScope, created.Session.ID, string(issue1.WorkItemID), TriageStageEditRequest{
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
		if reupserted.Items[0].StagedAction != corestore.TriageActionBacklog || reupserted.Items[0].DecisionOrigin != corestore.TriageOriginUserEdited || reupserted.Items[0].StagedNote != "Wait for next sprint" {
			t.Fatalf("user_edited override was clobbered: %+v", reupserted.Items[0])
		}
		if reupserted.Items[0].AISummary != "Updated summary" {
			t.Fatalf("ai_summary was not refreshed: %q", reupserted.Items[0].AISummary)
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
		lunaResp, err := json.Marshal([]lunaTriageProposal{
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

		created, err := service.createTriageSessionCommand(t.Context(), ownerScope, TriageCreateRequest{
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
		manual, err := service.createTriageSessionCommand(t.Context(), ownerScope, TriageCreateRequest{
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
		if _, err := service.updateTriageSessionItemStageCommand(t.Context(), ownerScope, manual.Session.ID, string(issue1.WorkItemID), TriageStageEditRequest{
			StagedAction:   corestore.TriageActionTodo,
			StagedPriority: new(0),
			StagedNote:     "Promoting to Todo",
		}); err != nil {
			t.Fatalf("stage issue1: %v", err)
		}
		if _, err := service.updateTriageSessionItemStageCommand(t.Context(), ownerScope, manual.Session.ID, string(issue2.WorkItemID), TriageStageEditRequest{
			StagedAction: corestore.TriageActionCancel,
			StagedNote:   "No longer needed",
		}); err != nil {
			t.Fatalf("stage issue2: %v", err)
		}
		if _, err := service.updateTriageSessionItemStageCommand(t.Context(), ownerScope, manual.Session.ID, string(issue3.WorkItemID), TriageStageEditRequest{
			StagedAction:          corestore.TriageActionTransfer,
			StagedTargetProjectID: "project_other",
			StagedNote:            "Belongs in other project",
		}); err != nil {
			t.Fatalf("stage issue3: %v", err)
		}

		// Pass a stale revision for issue2 so issue2 fails with revision_conflict while issue1 & issue3 succeed!
		applyRes, err := service.applyTriageSessionCommand(t.Context(), ownerScope, manual.Session.ID, TriageApplyRequest{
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
		retryRes, err := service.applyTriageSessionCommand(t.Context(), ownerScope, manual.Session.ID, TriageApplyRequest{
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
		created, err := service.createTriageSessionCommand(t.Context(), ownerScope, TriageCreateRequest{
			RequestID: "manual-moved-1", SourceKind: corestore.TriageSourceManual, ManualGroupBy: "priority",
		})
		if err != nil {
			t.Fatalf("create session: %v", err)
		}
		for _, issue := range []tracker.NativeIssue{moved, kept} {
			if _, err := service.updateTriageSessionItemStageCommand(t.Context(), ownerScope, created.Session.ID, string(issue.WorkItemID), TriageStageEditRequest{StagedAction: corestore.TriageActionCancel}); err != nil {
				t.Fatalf("stage: %v", err)
			}
		}
		if _, err := service.transitionNativeIssueCommand(t.Context(), ownerScope, string(moved.WorkItemID), tracker.Transition{
			Mutation: tracker.Mutation{IdempotencyKey: "board-move-1"}, State: "Todo", Reason: "user_requested", ExpectedRevision: moved.Revision,
		}); err != nil {
			t.Fatalf("move on board: %v", err)
		}

		view, err := service.getTriageSessionCommand(t.Context(), ownerScope, created.Session.ID)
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
		listed, err := service.listTriageSessionsCommand(t.Context(), ownerScope, corestore.TriageStatusActive, 10)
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

		applied, err := service.applyTriageSessionCommand(t.Context(), ownerScope, created.Session.ID, TriageApplyRequest{RequestID: "apply-moved-1"})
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
}
