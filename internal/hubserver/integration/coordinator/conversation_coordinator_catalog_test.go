package coordinator_test

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/cloudassert"
	"github.com/digitaldrywood/detent/internal/entryauthority"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestCoordinatorCatalogMatchesOperatorCatalog(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Postgres hubserver test in -short mode")
	}
	t.Parallel()
	var mu sync.Mutex
	counts := map[string]int{}
	t.Cleanup(func() {
		if t.Failed() {
			return
		}
		if counts["owner"] <= counts["viewer"] {
			t.Errorf("catalog did not follow role: %v", counts)
		}
	})
	for _, role := range []struct{ name, role, grant string }{
		{"owner", "owner", "write"}, {"admin", "admin", "write"}, {"member", "member", "write"}, {"viewer", "viewer", "read"},
	} {
		t.Run(role.name, func(t *testing.T) {
			t.Parallel()
			f, owner, conversationID := newCoordinatorReadFixture(t)
			user := f.User(t, "catalog-viewer", role.role, "catalog@example.test", role.grant, "")
			f.Grant(t, user, f.Project, role.role != "viewer", false)
			first := string(f.seedIssue(t, owner, 1))
			second := string(f.seedIssue(t, owner, 2))
			tools := f.viewerTools(t, conversationID, user)
			expected := hostedMCPCatalog(t, f.Hosted, user)
			result, err := tools.handle(t, runner.AgentToolCall{Name: coordinator.FindToolsName, Arguments: json.RawMessage(`{}`)})
			if err != nil || !result.Success {
				t.Fatalf("find_tools: %#v %v", result, err)
			}
			var listed struct {
				Tools []coordinator.CatalogEntry `json:"tools"`
			}
			if err := json.Unmarshal([]byte(result.Content), &listed); err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, entry := range listed.Tools {
				got = append(got, entry.Name)
			}
			slices.Sort(got)
			slices.Sort(expected)
			if !slices.Equal(got, expected) || len(got) == 0 {
				t.Fatalf("chat catalog diverged from the operator catalog:\n got %v\nwant %v", got, expected)
			}
			mu.Lock()
			counts[role.name] = len(got)
			mu.Unlock()

			result, err = tools.handle(t, runner.AgentToolCall{Name: coordinator.CallToolName, Arguments: json.RawMessage(fmt.Sprintf(`{"name":%q,"arguments":{"reference":%q}}`, operatortool.WorkItem, first))})
			if err != nil || !result.Success || !strings.Contains(result.Content, first) {
				t.Fatalf("catalog read: %#v %v", result, err)
			}
			for _, name := range []string{operatortool.WorkList, operatortool.MoveItem, operatortool.ActionResult} {
				result, err = tools.handle(t, runner.AgentToolCall{Name: coordinator.CallToolName, Arguments: json.RawMessage(fmt.Sprintf(`{"name":%q}`, name))})
				if err != nil || result.Success {
					t.Fatalf("%s ran through call_tool: %#v %v", name, result, err)
				}
			}

			propose := func(revision string) {
				t.Helper()
				write := fmt.Sprintf(`{"name":%q,"arguments":{"identifier":%q,"expected_revision":%q,"related":%q,"relationship_type":"related","operation":"add"}}`, operatortool.SetDependency, first, revision, second)
				result, err = tools.handle(t, runner.AgentToolCall{Name: coordinator.CallToolName, Arguments: json.RawMessage(write)})
				if err != nil {
					t.Fatal(err)
				}
			}
			propose("7")
			if role.role == "viewer" {
				if result.Success {
					t.Fatalf("viewer proposed a write: %s", result.Content)
				}
				return
			}
			if !result.Success || !strings.Contains(result.Content, "proposed") {
				t.Fatalf("write was not proposed: %#v", result)
			}
			staleAction := f.lastProposal(t, user, conversationID)
			staleAction.Status = chat.ActionApproved
			response := f.Request(t, user, http.MethodPost, f.Base+"/conversations/"+conversationID+"/actions", staleAction)
			hubfixture.RequireStatus(t, response, http.StatusConflict)
			if !strings.Contains(response.Body.String(), "current revision is 1") {
				t.Fatalf("stale confirmation did not name the conflict: %s", response.Body.String())
			}
			propose("1")
			response = f.Request(t, user, http.MethodGet, f.Base+"/conversations/"+conversationID+"/messages?limit=100", nil)
			hubfixture.RequireStatus(t, response, http.StatusOK)
			var page struct {
				Messages []struct {
					Data json.RawMessage `json:"data"`
				} `json:"messages"`
			}
			hubfixture.Decode(t, response, &page)
			messages := page.Messages
			var action chat.Action
			for _, message := range messages {
				var data struct {
					OperatorAction struct {
						Action chat.Action `json:"action"`
					} `json:"operator_action"`
				}
				if json.Unmarshal(message.Data, &data) == nil && data.OperatorAction.Action.ID != "" {
					action = data.OperatorAction.Action
				}
			}
			if string(action.Kind) != operatortool.SetDependency || action.ProjectID != string(f.Project) {
				t.Fatalf("incorrect proposal: %+v", action)
			}
			related := func() string {
				return string(hostedMCPCall(t, f.Hosted, user, operatortool.WorkRelationships, map[string]string{"project_id": string(f.Project), "reference": first}))
			}
			if strings.Contains(related(), second) {
				t.Fatal("proposal applied before confirmation")
			}
			action.Status = chat.ActionApproved
			hubfixture.RequireStatus(t, f.Request(t, user, http.MethodPost, f.Base+"/conversations/"+conversationID+"/actions", action), http.StatusOK)
			if !strings.Contains(related(), second) {
				t.Fatalf("confirmed catalog write did not apply: %s", related())
			}
			history := string(hostedMCPCall(t, f.Hosted, user, operatortool.WorkHistory, map[string]string{"project_id": string(f.Project), "reference": first}))
			if !strings.Contains(history, `"agent":"Luna"`) {
				t.Fatalf("chat write was not attributed to the agent: %s", history)
			}
		})
	}
}

func TestCoordinatorTurnOutlivesSharedBrowserAccessToken(t *testing.T) {
	t.Parallel()
	if testing.Short() {
		t.Skip("durable PostgreSQL integration")
	}
	for _, test := range []struct {
		name   string
		skew   time.Duration
		access bool
	}{
		{"fresh access token", 0, true},
		{"access token expires during the turn", 2 * time.Minute, true},
		{"turn outlasts its own budget", coordinator.TurnTimeout + time.Minute, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var skew atomic.Int64
			backend := &callbackBackend{}
			public, signer, err := ed25519.GenerateKey(nil)
			if err != nil {
				t.Fatal(err)
			}
			provider := hubfixture.NewHostedProvider()
			cfg := hubfixture.HostedSecurityConfig(provider)
			cfg.Hosted.SharedEntry = &hostedplans.HostedSharedEntry{Issuer: "entry", PublicKeys: []ed25519.PublicKey{public}, Generation: 1}
			cfg.Clock = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
			var contentMu sync.Mutex
			contentObjects := map[string][]byte{}
			cfg.Content = func(_ context.Context, req entryauthority.ContentRequest) ([]byte, error) {
				contentMu.Lock()
				defer contentMu.Unlock()
				if req.Write {
					contentObjects[req.Reference.Key] = bytes.Clone(req.Data)
					return nil, nil
				}
				data, ok := contentObjects[req.Reference.Key]
				if !ok {
					return nil, errors.New("conversation content missing")
				}
				return bytes.Clone(data), nil
			}
			cfg.Conversation = &hubserver.ConversationConfig{Enabled: true, Backend: backend, Workspace: t.TempDir(), ArchiveContents: &contents{objects: map[string][]byte{}}}
			h := hubfixture.OpenHosted(t, cfg)
			project := h.SeedProject(t, tracker.ProjectID("prj_security"), "Example project")
			h.Project, h.Base = project.ID, hubfixture.ProjectBase(h.Primary, project.ID)

			hubtest.Organization(t, h.Repository, hubtest.OrganizationOptions{ID: "org_other", Name: "Example other organization", Slug: "org-other", Now: h.Now()})
			if err := h.Repository.WriteTenant(t.Context(), "org_other", corestore.Serving, func(w tenantstore.Writer) error {
				_, err := w.CreateProjectRecord(t.Context(), projectstore.Record{Core: corestore.Project{OrganizationID: "org_other", ID: project.ID, Name: "Example other project", Profile: "native"}, States: project.States})
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if err := h.Repository.ReadTenant(t.Context(), "org_other", corestore.Serving, func(r tenantstore.Reader) error {
				other, err := r.ProjectRecord(t.Context(), project.ID)
				if err == nil && (other.Core.OrganizationID != "org_other" || other.Core.Name != "Example other project") {
					return fmt.Errorf("other tenant project was not isolated")
				}
				return err
			}); err != nil {
				t.Fatal(err)
			}

			owner := h.User(t, "owner", "owner", "owner@example.test", "", "")
			if err := h.Repository.WriteTenant(t.Context(), project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
				member, err := w.AccessMember(t.Context(), owner.Identity.Subject)
				if err != nil {
					return err
				}
				if err := w.SetAccessProjectGrant(t.Context(), accessstore.ProjectGrant{OrganizationID: project.OrganizationID, UserID: member.UserID, ProjectID: project.ID, CanWrite: true}); err != nil {
					return err
				}
				if err := w.SetAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: project.OrganizationID, TokenID: member.PrincipalID, ProjectID: project.ID}); err != nil {
					return err
				}
				record, err := w.ProjectRecord(t.Context(), project.ID)
				if err != nil {
					return err
				}
				record.Settings.Repository = "example-org/example-project"
				_, err = w.UpdateProjectRecord(t.Context(), record)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			results := make(chan runner.AgentToolResult, 1)
			backend.setRun(func(ctx context.Context, handle runner.AgentToolHandler, _ runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
				skew.Store(int64(test.skew))
				result, err := handle(ctx, runner.AgentToolCall{Name: coordinator.FindToolsName, Arguments: json.RawMessage(`{"query":"dependency"}`)})
				results <- result
				return runner.AgentTurnResult{}, err
			})

			commandKey := "access-" + strings.ReplaceAll(test.name, " ", "-")
			body := []byte(fmt.Sprintf(`{"key":%q,"first_message":{"key":%q,"text":"Link #1 and #2 as related"}}`, commandKey, commandKey))
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, h.Base+"/conversations", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			id, err := cloudassert.NewID()
			if err != nil {
				t.Fatal(err)
			}
			identity := owner.Identity.Hosted
			now := h.Now()
			audience := string(h.Primary)
			binding := "shared-" + identity.Subject
			csrf := cloudassert.CSRFToken(binding, audience)
			claims := cloudassert.Claims{
				Issuer:               "entry",
				Audience:             audience,
				Generation:           1,
				Kind:                 cloudassert.KindBrowser,
				Method:               http.MethodPost,
				Path:                 req.URL.RequestURI(),
				BodyDigest:           cloudassert.BodyDigest(body),
				IssuedAt:             now,
				ExpiresAt:            now.Add(20 * time.Second),
				ID:                   id,
				Subject:              identity.Subject,
				Email:                owner.Identity.Email,
				ProviderOrganization: identity.OrganizationID,
				ProviderSession:      identity.SessionID,
				SessionCreatedAt:     identity.CreatedAt,
				SessionExpiresAt:     identity.ExpiresAt,
				Role:                 "owner",
				AccessExpiresAt:      time.Now().Add(time.Minute),
				Binding:              cloudassert.AuthorizationBinding(binding, audience, identity.SessionID),
				CSRF:                 csrf,
			}
			assertion, err := cloudassert.Sign(signer, claims)
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set(cloudassert.Header, assertion)
			req.Header.Set("X-CSRF-Token", csrf)
			response := httptest.NewRecorder()
			h.Handler().ServeHTTP(response, req)
			hubfixture.RequireStatus(t, response, http.StatusCreated)
			select {
			case result := <-results:
				if result.Success != test.access {
					t.Fatalf("find_tools success = %v, want %v: %s", result.Success, test.access, result.Content)
				}
			case <-testenv.WaitContext(t, t.Context()).Done():
				t.Fatal("coordinator turn did not run")
			}
		})
	}
}
