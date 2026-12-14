package conversation_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/agentoverride"
	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/genkitbackend"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func reportConversationModels(t *testing.T, p hubfixture.Native, models ...string) {
	t.Helper()
	runner := hubfixture.PrepareRunner(t, p, runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	runner.Enroll(t)
	hubfixture.PublishCapacity(t, p, runner, providercapacity.Report{
		Provider: "openai", Backend: "codex", AccountAlias: "primary", Models: models,
		MaxConcurrent: 2, Availability: "available", ObservedAt: p.Hub.Now(),
	})
}

func conversationPatch(t *testing.T, p hubfixture.Native, id string, body map[string]any) conversations.ConversationResource {
	t.Helper()
	response := p.Request(t, http.MethodPatch, p.Base+"/conversations/"+id, body)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var updated conversations.ConversationResource
	hubfixture.Decode(t, response, &updated)
	return updated
}

func conversationModelChoicesForTest(t *testing.T, h *hubfixture.Hub, cfg conversations.ConversationConfig, project tracker.ProjectID) []conversations.ConversationModel {
	t.Helper()
	service := &conversations.ConversationService{Config: cfg}
	service.Server = conversations.NewServer(conversations.Deps{
		Config: func() conversations.Config {
			return conversations.Config{
				TenantRepository: h.Repository,
				Now:              h.Config.Clock,
			}
		},
		Organization:  func() string { return string(h.Primary) },
		Conversations: func() *conversations.ConversationService { return service },
	})
	var models []conversations.ConversationModel
	if err := h.Repository.ReadTenant(t.Context(), h.Primary, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		models, err = service.Server.ConversationModelChoices(t.Context(), reader, []tracker.ProjectID{project}, h.Now())
		return err
	}); err != nil {
		t.Fatalf("ConversationModelChoices() error = %v", err)
	}
	return models
}

func TestConversationModelChoicesFallBackToTheDefault(t *testing.T) {
	t.Parallel()
	convCfg := conversations.ConversationConfig{Enabled: true, Model: conversationPreferencesModel, ArchiveContents: &conversationContentFixture{}}
	h := hubfixture.Open(t, hubfixture.Config{Conversation: &convCfg})
	p := hubfixture.NewNative(t, h, h.Primary, "Default models")
	models := conversationModelChoicesForTest(t, h, convCfg, p.Project.ID)
	if len(models) != 1 || models[0].ID != conversationPreferencesModel {
		t.Fatalf("models = %v, want only the configured default", models)
	}
	record := createRouteConversation(t, p, "Default")
	updated := conversationPatch(t, p, record.ID, map[string]any{"preferences": map[string]any{"model": conversationPreferencesModel}})
	if updated.Preferences.Model != conversationPreferencesModel {
		t.Fatalf("preferences = %#v", updated.Preferences)
	}
}

func TestConversationModelChoicesOfferLunaEfforts(t *testing.T) {
	t.Parallel()
	backend, err := genkitbackend.NewOpenAI("test-key")
	if err != nil {
		t.Fatal(err)
	}
	convCfg := conversations.ConversationConfig{
		Enabled:         true,
		Backend:         backend,
		Model:           genkitbackend.Model,
		ReasoningEffort: "low",
		ArchiveContents: &conversationContentFixture{},
	}
	plans := hostedplans.CapacityPlans()
	plans.Base = hostedplans.PlanReference{ID: "starter", Version: 1}
	cfg := hubfixture.HostedSecurityConfig(hubfixture.NewHostedProvider())
	cfg.Hosted.Plans = &plans
	cfg.Conversation = &convCfg
	hosted := hubfixture.OpenHosted(t, cfg)
	h := hosted.Hub
	projectID := tracker.ProjectID(hubapi.NewID("prj"))
	project := hosted.SeedProject(t, projectID, "Luna efforts")
	base := hubfixture.ProjectBase(h.Primary, project.ID)
	owner := hosted.User(t, "luna-owner", "owner", "owner@example.test", "", "")
	hosted.Grant(t, owner, project.ID, true, true)
	orgBase := hubfixture.OrganizationBase(h.Primary)
	enrollResp := hosted.Request(t, owner, http.MethodPost, orgBase+"/runner-enrollments", runnerauth.EnrollmentRequest{
		ProjectIDs: []tracker.ProjectID{project.ID},
		Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events},
		TTLSeconds: 900,
	})
	hubfixture.RequireStatus(t, enrollResp, http.StatusCreated)
	var enrollment runnerauth.Enrollment
	hubfixture.Decode(t, enrollResp, &enrollment)
	credential, err := apikey.GenerateToken()
	if err != nil {
		t.Fatal(err)
	}
	binding := runnerauth.NewBinding()
	redemption := runnerauth.Redemption{Binding: binding, Credential: credential, Hostname: "example-host", DisplayName: "Luna runner", Capacity: 2, Version: "test"}
	native := hubfixture.Native{Hub: h, Project: project, Base: base}
	enrolled := hubfixture.Runner{Native: native, Binding: binding, Enrollment: enrollment, Redemption: redemption, OrgBase: orgBase}
	enrolled.Enroll(t)
	hubfixture.PublishCapacity(t, native, enrolled, providercapacity.Report{
		Provider: "openai", Backend: "codex", AccountAlias: "primary", Models: []string{"gpt-6-astra"},
		MaxConcurrent: 2, Availability: "available", ObservedAt: h.Now(),
	})

	models := conversationModelChoicesForTest(t, h, convCfg, project.ID)
	if len(models) != 2 || models[0].ID != "gpt-6-astra" || models[1].ID != genkitbackend.Model || models[1].Provider != "openai" ||
		models[1].DefaultEffort != "low" || !slices.Equal(models[1].Efforts, []string{"low", "medium"}) {
		t.Fatalf("models = %+v", models)
	}
	createResp := hosted.Request(t, owner, http.MethodPost, base+"/conversations", conversations.ConversationCreateRequest{Key: hubapi.NewID("create"), Title: "General chat"})
	hubfixture.RequireStatus(t, createResp, http.StatusCreated)
	var created conversations.ConversationCreatedResponse
	hubfixture.Decode(t, createResp, &created)
	record := created.Conversation
	response := hosted.Request(t, owner, http.MethodPatch, base+"/conversations/"+record.ID, map[string]any{"preferences": map[string]any{"model": "gpt-6-astra"}})
	hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
	response = hosted.Request(t, owner, http.MethodPatch, base+"/conversations/"+record.ID, map[string]any{"preferences": map[string]any{"reasoning_effort": "high"}})
	hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")

	billing := hostedplans.New(hostedplans.Deps{Repository: h.Repository, Details: h.Config.RunDetails, Organization: h.Primary})
	if err := hubapi.FromFeatureError(billing.ConfigurePlans(t.Context(), hostedplans.PlansInput(cfg.Hosted))); err != nil {
		t.Fatal(err)
	}
	for _, granted := range []bool{false, true} {
		if granted {
			if err := hubapi.FromFeatureError(billing.ApplyPlanCommand(t.Context(), hubfixture.AdminCredentialID, hostedplans.PlanCommand{
				ID: "grant-model", Action: "grant", ExpectedRevision: 1, GrantID: "model", Plan: plans.Base, Scope: []string{"model_choice"}, Reason: "approved model choice",
			})); err != nil {
				t.Fatal(err)
			}
		}
		response = hosted.Request(t, owner, http.MethodPatch, base+"/conversations/"+record.ID, map[string]any{"preferences": map[string]any{"model": "unknown-model"}})
		hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
		response = hosted.Request(t, owner, http.MethodPatch, base+"/conversations/"+record.ID, map[string]any{"preferences": map[string]any{"model": "gpt-6-astra", "reasoning_effort": "high"}})
		if !granted {
			hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
			continue
		}
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var chosen conversations.ConversationResource
		hubfixture.Decode(t, response, &chosen)
		if chosen.Preferences.Model != "gpt-6-astra" || chosen.Preferences.ReasoningEffort != "high" {
			t.Fatalf("granted preferences = %#v", chosen.Preferences)
		}
	}
	hubfixture.RequireStatus(t, hosted.Request(t, owner, http.MethodPatch, base+"/conversations/"+record.ID, map[string]any{"preferences": map[string]any{"model": "auto", "reasoning_effort": "low"}}), http.StatusOK)
	if err := hubapi.FromFeatureError(billing.ApplyPlanCommand(t.Context(), hubfixture.AdminCredentialID, hostedplans.PlanCommand{
		ID: "revoke-model", Action: "revoke", ExpectedRevision: 2, GrantID: "model", Reason: "revoked model choice",
	})); err != nil {
		t.Fatal(err)
	}
	response = hosted.Request(t, owner, http.MethodPost, base+"/conversations/"+record.ID+"/link", map[string]any{
		"key": "link-luna-choices", "share_history": true,
		"issue": map[string]any{"title": "Linked runner work", "description": "Keep runner choices" + hubfixture.IssueContractSections},
	})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	response = hosted.Request(t, owner, http.MethodPatch, base+"/conversations/"+record.ID, map[string]any{"preferences": map[string]any{"model": genkitbackend.Model}})
	hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
	linkedPatch := hosted.Request(t, owner, http.MethodPatch, base+"/conversations/"+record.ID, map[string]any{"preferences": map[string]any{"model": "gpt-6-astra"}})
	hubfixture.RequireStatus(t, linkedPatch, http.StatusOK)
	var updated conversations.ConversationResource
	hubfixture.Decode(t, linkedPatch, &updated)
	if updated.Preferences.Model != "gpt-6-astra" {
		t.Fatalf("linked preferences = %#v", updated.Preferences)
	}
}

func TestConversationPreferencesReachTheIssue(t *testing.T) {
	t.Parallel()
	h := openConversationTestHub(t)
	p := hubfixture.NewNative(t, h, h.Primary, "Preferences handoff")
	reportConversationModels(t, p, conversationPreferencesModel)
	record := createRouteConversation(t, p, "Handoff")
	conversationPatch(t, p, record.ID, map[string]any{"preferences": map[string]any{"model": conversationPreferencesModel, "reasoning_effort": "high"}})

	response := p.Request(t, http.MethodPost, p.Base+"/conversations/"+record.ID+"/link", map[string]any{
		"key": "link-preferences", "share_history": true,
		"issue": map[string]any{"title": "Fix the renewal", "description": "From the chat" + hubfixture.IssueContractSections},
	})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var linked conversations.ConversationLinkResult
	hubfixture.Decode(t, response, &linked)

	issue := readConversationIssue(t, p, linked.Issue.ID)
	override, found, err := agentoverride.FromIssueBody(issue.Body)
	if err != nil || !found {
		t.Fatalf("FromIssueBody() = %#v found %t error %v", override, found, err)
	}
	if override.Model != "" || override.Effort != conversation.EffortHigh {
		t.Fatalf("override = %#v, want the effort and no block-level model", override)
	}
	if issue.Revision != 1 {
		t.Fatalf("revision = %d, want the block written with the first revision", issue.Revision)
	}

	conversationPatch(t, p, record.ID, map[string]any{"preferences": map[string]any{"reasoning_effort": "low"}})
	changed := readConversationIssue(t, p, linked.Issue.ID)
	override, _, err = agentoverride.FromIssueBody(changed.Body)
	if err != nil {
		t.Fatalf("FromIssueBody() error = %v", err)
	}
	if override.Effort != conversation.EffortLow || override.Model != "" {
		t.Fatalf("override after the change = %#v", override)
	}
	if changed.Revision != issue.Revision+1 {
		t.Fatalf("revision = %d, want exactly one update", changed.Revision)
	}
	if !strings.Contains(changed.Body, "Conversation: "+record.ID) {
		t.Fatalf("body lost its conversation line: %q", changed.Body)
	}

	conversationPatch(t, p, record.ID, map[string]any{"preferences": map[string]any{"reasoning_effort": "low"}})
	again := readConversationIssue(t, p, linked.Issue.ID)
	if again.Revision != changed.Revision {
		t.Fatalf("revision = %d, want the unchanged %d", again.Revision, changed.Revision)
	}

	conversationPatch(t, p, record.ID, map[string]any{"preferences": map[string]any{"model": "auto", "reasoning_effort": "auto"}})
	cleared := readConversationIssue(t, p, linked.Issue.ID)
	if _, found, _ := agentoverride.FromIssueBody(cleared.Body); found {
		t.Fatalf("body still carries a detent-agent block: %q", cleared.Body)
	}
}

func readConversationIssue(t *testing.T, p hubfixture.Native, id string) tracker.NativeIssue {
	t.Helper()
	response := p.Request(t, http.MethodGet, p.Base+"/work-items/"+id, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	return issue
}

func TestConversationSettleSweep(t *testing.T) {
	t.Parallel()
	window := time.Hour
	h := hubfixture.Open(t, hubfixture.Config{Conversation: &conversations.ConversationConfig{Enabled: true, SettleWindow: window, ArchiveContents: &conversationContentFixture{}}})
	p := hubfixture.NewNative(t, h, h.Primary, "Settle sweep")
	idle := createRouteConversation(t, p, "Idle")
	fresh := createRouteConversation(t, p, "Fresh")
	running := createRouteConversation(t, p, "Running")
	setConversationExecution(t, p, running.ID, conversation.ExecutionRunning)
	backdateConversation(t, p, idle.ID, 2*window)
	backdateConversation(t, p, running.ID, 2*window)

	now := h.Now().UTC().Truncate(time.Microsecond)
	sweeper := newConversationSweeper(h.Repository, h.Primary, h.Config.Clock)
	sweeper.Config.SettleWindow = window
	settled, err := sweeper.SettleIdleConversationsPG(t.Context(), h.Primary, now)
	if err != nil {
		t.Fatalf("SettleIdleConversationsPG() error = %v", err)
	}
	if settled != 1 {
		t.Fatalf("settled = %d, want only the idle conversation", settled)
	}
	if got := readRouteConversation(t, p, idle.ID).Conversation.Status; got != conversation.StatusSettled {
		t.Fatalf("idle status = %q, want settled", got)
	}
	for _, record := range []conversations.ConversationResource{fresh, running} {
		if got := readRouteConversation(t, p, record.ID).Conversation.Status; got != conversation.StatusActive {
			t.Fatalf("%s status = %q, want active", record.Title, got)
		}
	}

	if !conversationEmitted(t, p, idle.ID, conversation.EventConversationUpdated) {
		t.Fatal("settling emitted no conversation.updated event")
	}

	hubfixture.RequireStatus(t, p.Request(t, http.MethodPost, p.Base+"/conversations/"+idle.ID+"/commands", conversation.Command{Key: "wake", Kind: conversation.CommandMessage, Text: "Still here?"}), http.StatusOK)
	if got := readRouteConversation(t, p, idle.ID).Conversation.Status; got != conversation.StatusActive {
		t.Fatalf("status after a message = %q, want active", got)
	}
	settled, err = sweeper.SettleIdleConversationsPG(t.Context(), h.Primary, now)
	if err != nil {
		t.Fatalf("SettleIdleConversationsPG() error = %v", err)
	}
	if settled != 0 {
		t.Fatalf("settled = %d, want none after the wake", settled)
	}
}

func setConversationExecution(t *testing.T, p hubfixture.Native, id string, status conversation.ExecutionStatus) {
	t.Helper()
	if err := p.Hub.Repository.WriteTenant(t.Context(), p.Organization(), corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.LockConversation(t.Context(), p.Project.ID, id)
		if err != nil {
			return err
		}
		record.Execution.Status = status
		record.ContentReference = ""
		_, err = w.UpdateConversation(t.Context(), record, record.Revision)
		return err
	}); err != nil {
		t.Fatalf("set execution: %v", err)
	}
}

func backdateConversation(t *testing.T, p hubfixture.Native, id string, age time.Duration) {
	t.Helper()
	now := p.Hub.Now().UTC().Truncate(time.Microsecond)
	if err := p.Hub.Repository.WriteTenant(t.Context(), p.Organization(), corestore.Serving, func(w tenantstore.Writer) error {
		record, err := w.LockConversation(t.Context(), p.Project.ID, id)
		if err != nil {
			return err
		}
		record.UpdatedAt = now.Add(-age)
		record.LastMessageAt = nil
		_, err = w.UpdateConversation(t.Context(), record, record.Revision)
		return err
	}); err != nil {
		t.Fatalf("backdate conversation: %v", err)
	}
}

func conversationEmitted(t *testing.T, p hubfixture.Native, id string, want conversation.EventType) bool {
	t.Helper()
	found := false
	if err := p.Hub.Repository.ReadTenant(t.Context(), p.Organization(), corestore.Serving, func(r tenantstore.Reader) error {
		var after int64
		for {
			page, err := r.ConversationEvents(t.Context(), id, after, 100)
			if err != nil {
				return err
			}
			for _, event := range page.Items {
				if event.Type == want {
					found = true
					return nil
				}
			}
			if page.Next == 0 {
				return nil
			}
			after = page.Next
		}
	}); err != nil {
		t.Fatalf("read events: %v", err)
	}
	return found
}

func TestConversationHandoffNextStep(t *testing.T) {
	t.Parallel()
	h := openConversationTestHub(t)
	p := hubfixture.NewNative(t, h, h.Primary, "Handoff next step")
	link := func(t *testing.T, title string, next map[string]any) conversations.ConversationLinkResult {
		t.Helper()
		record := createRouteConversation(t, p, title)
		body := map[string]any{
			"key": "link-" + title, "share_history": true,
			"issue": map[string]any{"title": title, "description": "From the chat" + hubfixture.IssueContractSections},
		}
		if next != nil {
			body["next"] = next
		}
		response := p.Request(t, http.MethodPost, p.Base+"/conversations/"+record.ID+"/link", body)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var result conversations.ConversationLinkResult
		hubfixture.Decode(t, response, &result)
		return result
	}
	for _, test := range []struct {
		name         string
		next         map[string]any
		wantState    string
		wantDispatch string
		wantPriority *int
	}{
		{name: "absent", wantState: "Todo", wantDispatch: conversations.ConversationDispatchNow},
		{name: "dispatch-now", next: map[string]any{"dispatch": "now"}, wantState: "Todo", wantDispatch: conversations.ConversationDispatchNow},
		{name: "dispatch-later-without-backlog", next: map[string]any{"dispatch": "later"}, wantState: "Todo", wantDispatch: conversations.ConversationDispatchLater},
		{name: "explicit-state", next: map[string]any{"state": "In Progress"}, wantState: "In Progress", wantDispatch: conversations.ConversationDispatchNow},
		{name: "priority", next: map[string]any{"priority": 1}, wantState: "Todo", wantDispatch: conversations.ConversationDispatchNow, wantPriority: conversationRank1()},
	} {
		t.Run(test.name, func(t *testing.T) {
			result := link(t, test.name, test.next)
			if result.Next.State != test.wantState || result.Next.Dispatch != test.wantDispatch {
				t.Fatalf("next = %#v", result.Next)
			}
			if result.Issue.State != test.wantState {
				t.Fatalf("issue state = %q, want %q", result.Issue.State, test.wantState)
			}
			switch {
			case test.wantPriority == nil && result.Next.Priority != nil:
				t.Fatalf("priority = %d, want none", *result.Next.Priority)
			case test.wantPriority != nil && (result.Next.Priority == nil || *result.Next.Priority != *test.wantPriority):
				t.Fatalf("priority = %v, want %d", result.Next.Priority, *test.wantPriority)
			}
		})
	}
	t.Run("unknown state is refused", func(t *testing.T) {
		record := createRouteConversation(t, p, "Bad state")
		response := p.Request(t, http.MethodPost, p.Base+"/conversations/"+record.ID+"/link", map[string]any{
			"key": "link-bad-state", "share_history": true,
			"issue": map[string]any{"title": "Bad state", "description": "From the chat" + hubfixture.IssueContractSections},
			"next":  map[string]any{"state": "Nowhere"},
		})
		hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
	})
	t.Run("unknown dispatch is refused", func(t *testing.T) {
		record := createRouteConversation(t, p, "Bad dispatch")
		response := p.Request(t, http.MethodPost, p.Base+"/conversations/"+record.ID+"/link", map[string]any{
			"key": "link-bad-dispatch", "share_history": true,
			"issue": map[string]any{"title": "Bad dispatch", "description": "From the chat" + hubfixture.IssueContractSections},
			"next":  map[string]any{"dispatch": "eventually"},
		})
		hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
	})
}

func conversationRank1() *int {
	rank := 1
	return &rank
}

func TestConversationHandoffLaterUsesBacklog(t *testing.T) {
	t.Parallel()
	h := openConversationTestHub(t)
	organization := h.Primary
	states := []tracker.NativeState{
		{Name: "backlog", Transitions: []string{"Todo"}},
		{Name: "Todo", Dispatchable: true, Transitions: []string{"backlog", "Done"}},
		{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
	}
	response := h.Request(t, http.MethodPost, "/api/v2/organizations/"+string(organization)+"/projects", h.AdminToken(),
		map[string]any{"idempotency_key": "project-backlog", "name": "backlog-project", "states": states})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var project tracker.NativeProject
	hubfixture.Decode(t, response, &project)
	base := hubfixture.ProjectBase(organization, project.ID)
	descriptor := hubfixture.Policy()
	descriptor.Workflow = &policy.Workflow{Source: "detent.yaml", States: states}
	hubfixture.ApprovePolicy(t, h, base+"/policy", descriptor.WithID())

	response = h.Request(t, http.MethodPost, base+"/conversations", h.AdminToken(), map[string]any{"key": "create-backlog", "title": "Later"})
	hubfixture.RequireStatus(t, response, http.StatusCreated)
	var created conversations.ConversationCreatedResponse
	hubfixture.Decode(t, response, &created)
	response = h.Request(t, http.MethodPost, base+"/conversations/"+created.Conversation.ID+"/link", h.AdminToken(), map[string]any{
		"key": "link-later", "share_history": true,
		"issue": map[string]any{"title": "Later", "description": "From the chat"},
		"next":  map[string]any{"state": "Todo", "dispatch": "later"},
	})
	hubfixture.RequireCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
	if !strings.Contains(response.Body.String(), "Acceptance criteria") || !strings.Contains(response.Body.String(), "File into Backlog") {
		t.Fatalf("validation error = %s", response.Body.String())
	}
	response = h.Request(t, http.MethodGet, base+"/conversations/"+created.Conversation.ID, h.AdminToken(), nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var unlinked conversations.ConversationSnapshot
	hubfixture.Decode(t, response, &unlinked)
	if unlinked.Conversation.WorkItemID != nil || unlinked.Conversation.Visibility != conversation.VisibilityPrivate {
		t.Fatalf("failed submission changed conversation = %#v", unlinked.Conversation)
	}

	response = h.Request(t, http.MethodPost, base+"/conversations/"+created.Conversation.ID+"/link", h.AdminToken(), map[string]any{
		"key": "link-later", "share_history": true,
		"issue": map[string]any{"title": "Later", "description": "From the chat" + hubfixture.IssueContractSections},
		"next":  map[string]any{"dispatch": "later"},
	})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var result conversations.ConversationLinkResult
	hubfixture.Decode(t, response, &result)
	if result.Next.State != "backlog" || result.Next.Dispatch != conversations.ConversationDispatchLater {
		t.Fatalf("next = %#v, want the Backlog lane", result.Next)
	}
	if result.Issue.State != "backlog" {
		t.Fatalf("issue state = %q", result.Issue.State)
	}
	if result.Conversation.WorkItemID == nil || *result.Conversation.WorkItemID != string(result.Issue.WorkItemID) || !strings.Contains(result.Issue.Body, "Conversation: "+created.Conversation.ID) {
		t.Fatalf("Backlog issue lost originating conversation: %#v", result)
	}
}
