package orgsettings_test

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/orgsettings"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/projectsettings"
	"github.com/digitaldrywood/detent/internal/runner/agentselect"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestCloudModelSelection(t *testing.T) {
	t.Parallel()
	h := hubfixture.NewHostedSecurity(t)
	actors := map[string]hubfixture.HostedUser{
		"owner":  h.User(t, "owner", "owner", "owner@example.test", "", ""),
		"viewer": h.User(t, "viewer", "viewer", "viewer@example.test", "read", ""),
	}
	api := func(t *testing.T, actor, method, path string, input any, want int) *httptest.ResponseRecorder {
		t.Helper()
		response := h.Request(t, actors[actor], method, path, input)
		hubfixture.RequireStatus(t, response, want)
		return response
	}

	org := hubfixture.OrganizationBase(h.Primary) + "/model-selection"
	project := h.Base + "/model-selection"
	api(t, "viewer", http.MethodGet, project, nil, http.StatusOK)
	var initial projectsettings.ModelSelection
	hubfixture.Decode(t, api(t, "owner", http.MethodGet, org, nil, http.StatusOK), &initial)
	if initial.Effective.Stages["code"].Model == nil || *initial.Effective.Stages["code"].Model != "gpt-6.1-sol" || initial.Effective.Stages["plan"].Model == nil || *initial.Effective.Stages["plan"].Model != "gpt-6-astra" || *initial.Effective.Stages["plan"].Effort != "low" || *initial.Effective.Stages["validator"].Effort != "medium" {
		t.Fatalf("migration default = %+v", initial.Effective)
	}
	for _, test := range []struct {
		name, path, actor string
		selection         *config.ModelSelection
		status            int
	}{
		{"viewer cannot edit org", org, "viewer", &config.ModelSelection{Enabled: new(false)}, http.StatusForbidden},
		{"viewer cannot edit project", project, "viewer", &config.ModelSelection{Enabled: new(false)}, http.StatusForbidden},
		{"invalid org rejected", org, "owner", &config.ModelSelection{Enabled: new(true)}, http.StatusUnprocessableEntity},
		{"organization default", org, "owner", func() *config.ModelSelection {
			p := *initial.Selection
			p.Stages = map[string]config.ModelSelectionStage{"code": {Model: new("organization-model"), Effort: new("high")}}
			return &p
		}(), http.StatusOK},
		{"partial project override", project, "owner", &config.ModelSelection{Stages: map[string]config.ModelSelectionStage{"code": {Model: new("project-model")}}}, http.StatusOK},
		{"remove override", project, "owner", nil, http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			var current projectsettings.ModelSelection
			hubfixture.Decode(t, api(t, "owner", http.MethodGet, test.path, nil, http.StatusOK), &current)
			body := orgsettings.ModelRequest{ExpectedRevision: current.Revision, Selection: test.selection}
			body.IdempotencyKey = test.name
			response := api(t, test.actor, http.MethodPut, test.path, body, test.status)
			if test.status != http.StatusOK {
				var unchanged projectsettings.ModelSelection
				hubfixture.Decode(t, api(t, "owner", http.MethodGet, test.path, nil, http.StatusOK), &unchanged)
				if unchanged.Revision != current.Revision {
					t.Fatal("rejected mutation changed model selection")
				}
				return
			}
			var saved projectsettings.ModelSelection
			hubfixture.Decode(t, response, &saved)
			if saved.Revision != current.Revision+1 {
				t.Fatalf("revision = %d", saved.Revision)
			}
			want := "organization-model"
			if test.name == "partial project override" {
				want = "project-model"
			}
			var delivered struct {
				ModelSelection config.ModelSelection `json:"model_selection"`
			}
			hubfixture.Decode(t, api(t, "owner", http.MethodGet, h.Base, nil, http.StatusOK), &delivered)
			if delivered.ModelSelection.Stages["code"].Model == nil || *delivered.ModelSelection.Stages["code"].Model != want || delivered.ModelSelection.Stages["plan"].Effort == nil || *delivered.ModelSelection.Stages["plan"].Effort != "low" {
				t.Fatalf("runner delivery = %+v", delivered.ModelSelection)
			}
			api(t, "owner", http.MethodPut, test.path, body, http.StatusOK)
			body.IdempotencyKey += "-stale"
			api(t, "owner", http.MethodPut, test.path, body, http.StatusConflict)
		})
	}
	var current projectsettings.ModelSelection
	hubfixture.Decode(t, api(t, "owner", http.MethodGet, project, nil, http.StatusOK), &current)
	if current.Selection != nil {
		t.Fatal("project did not restore org inheritance")
	}
}

func TestCloudModelSelectionLegacyReadAndStrictMutation(t *testing.T) {
	t.Parallel()
	h := hubfixture.NewHostedSecurity(t)
	owner := h.User(t, "owner", "owner", "owner@example.test", "", "")

	orgPayload := []byte(`{
		"enabled": true,
		"normal_model": "gpt-6.1-sol",
		"complex_model": "gpt-6-astra",
		"default_level": "normal",
		"levels": {"normal": {"model": "normal", "effort": "high"}},
		"stages": {
			"plan": {"model": "complex", "effort": "low", "issue_complexity": false},
			"code": {"issue_complexity": true}
		}
	}`)
	projectPayload := []byte(`{"stages":{"plan":{"model":"complex"}}}`)

	content := eventstore.NewContent(h.Config.RunDetails)
	orgReceipt, err := content.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: h.Primary}, orgPayload)
	if err != nil {
		t.Fatalf("PrepareReceipt(org) error = %v", err)
	}
	projectReceipt, err := content.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: h.Primary}, projectPayload)
	if err != nil {
		t.Fatalf("PrepareReceipt(project) error = %v", err)
	}
	if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
			OrganizationID: h.Primary,
			Revision:       1,
			Payload:        eventstore.Reference(orgReceipt.PayloadObjectKey, orgReceipt.PayloadSHA256, orgReceipt.PayloadBytes, orgReceipt.PayloadContentBytes),
		}, 0); err != nil {
			return err
		}
		rec, err := w.ProjectRecord(t.Context(), h.Project)
		if err != nil {
			return err
		}
		rec.Settings.ModelKey = projectReceipt.PayloadObjectKey
		rec.Settings.ModelSHA256 = projectReceipt.PayloadSHA256
		rec.Settings.ModelBytes = projectReceipt.PayloadBytes
		rec.Settings.ModelContentBytes = projectReceipt.PayloadContentBytes
		return w.UpdateProjectModel(t.Context(), rec.Settings)
	}); err != nil {
		t.Fatalf("seed legacy model selection: %v", err)
	}

	orgPath := hubfixture.OrganizationBase(h.Primary) + "/model-selection"
	projectPath := h.Base + "/model-selection"

	var orgGot projectsettings.ModelSelection
	orgRes := h.Request(t, owner, http.MethodGet, orgPath, nil)
	hubfixture.RequireStatus(t, orgRes, http.StatusOK)
	hubfixture.Decode(t, orgRes, &orgGot)
	if orgGot.Effective.Stages["code"].Model == nil || *orgGot.Effective.Stages["code"].Model != "gpt-6.1-sol" || orgGot.Effective.Stages["code"].Effort == nil || *orgGot.Effective.Stages["code"].Effort != "high" {
		t.Fatalf("org legacy code stage = %+v", orgGot.Effective.Stages["code"])
	}

	var projectGot projectsettings.ModelSelection
	projectRes := h.Request(t, owner, http.MethodGet, projectPath, nil)
	hubfixture.RequireStatus(t, projectRes, http.StatusOK)
	hubfixture.Decode(t, projectRes, &projectGot)
	if projectGot.Selection == nil || projectGot.Selection.Stages["plan"].Model == nil || *projectGot.Selection.Stages["plan"].Model != "gpt-6-astra" {
		t.Fatalf("project legacy override plan stage = %+v, want resolved gpt-6-astra", projectGot.Selection)
	}
	if projectGot.Effective.Stages["plan"].Model == nil || *projectGot.Effective.Stages["plan"].Model != "gpt-6-astra" || projectGot.Effective.Stages["plan"].Effort == nil || *projectGot.Effective.Stages["plan"].Effort != "low" {
		t.Fatalf("project legacy effective plan stage = %+v, want gpt-6-astra/low", projectGot.Effective.Stages["plan"])
	}

	// Current HTTP mutations reject legacy ladder fields and invalid disabled stage rows without advancing revision.
	for _, tc := range []struct {
		name      string
		path      string
		rev       tracker.Revision
		selection json.RawMessage
	}{
		{"org mutation rejects legacy preset", orgPath, orgGot.Revision, json.RawMessage(`{"enabled":true,"preset":"sol_first"}`)},
		{"project mutation rejects legacy preset", projectPath, projectGot.Revision, json.RawMessage(`{"enabled":true,"preset":"sol_first"}`)},
		{"org mutation rejects disabled invalid stage and backend", orgPath, orgGot.Revision, json.RawMessage(`{"enabled":false,"stages":{"bogus":{"backend":"unknown_backend"}}}`)},
		{"project mutation rejects disabled invalid stage and backend", projectPath, projectGot.Revision, json.RawMessage(`{"enabled":false,"stages":{"bogus":{"backend":"unknown_backend"}}}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reqBody := map[string]any{
				"idempotency_key":   "strict-reject-" + tc.name,
				"expected_revision": strconv.FormatInt(int64(tc.rev), 10),
				"selection":         tc.selection,
			}
			res := h.Request(t, owner, http.MethodPut, tc.path, reqBody)
			hubfixture.RequireStatus(t, res, http.StatusUnprocessableEntity)
			var after projectsettings.ModelSelection
			afterRes := h.Request(t, owner, http.MethodGet, tc.path, nil)
			hubfixture.RequireStatus(t, afterRes, http.StatusOK)
			hubfixture.Decode(t, afterRes, &after)
			if after.Revision != tc.rev {
				t.Fatalf("revision advanced on rejected mutation: got %d, want %d", after.Revision, tc.rev)
			}
		})
	}

	t.Run("project legacy alias against unsaved org defaults", func(t *testing.T) {
		defaultHub := hubfixture.NewHostedSecurity(t)
		defaultOwner := defaultHub.User(t, "owner", "owner", "owner@example.test", "", "")
		defaultContent := eventstore.NewContent(defaultHub.Config.RunDetails)
		receipt, err := defaultContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: defaultHub.Primary}, []byte(`{"stages":{"plan":{"model":"complex"}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(default-org project) error = %v", err)
		}
		if err := defaultHub.Repository.WriteTenant(t.Context(), defaultHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.ProjectRecord(t.Context(), defaultHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = receipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = receipt.PayloadSHA256
			rec.Settings.ModelBytes = receipt.PayloadBytes
			rec.Settings.ModelContentBytes = receipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed project legacy alias without org record: %v", err)
		}
		var got projectsettings.ModelSelection
		res := defaultHub.Request(t, defaultOwner, http.MethodGet, defaultHub.Base+"/model-selection", nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &got)
		if got.Selection == nil || got.Selection.Stages["plan"].Model == nil || *got.Selection.Stages["plan"].Model != "gpt-6-astra" {
			t.Fatalf("project legacy override against default org = %+v, want plan model gpt-6-astra", got.Selection)
		}
		if got.Effective.Stages["plan"].Model == nil || *got.Effective.Stages["plan"].Model != "gpt-6-astra" || got.Effective.Stages["plan"].Effort == nil || *got.Effective.Stages["plan"].Effort != "low" {
			t.Fatalf("project effective plan against default org = %+v, want gpt-6-astra/low", got.Effective.Stages["plan"])
		}
	})

	t.Run("project level-only override preserves inherited plan model and effort", func(t *testing.T) {
		defaultHub := hubfixture.NewHostedSecurity(t)
		defaultOwner := defaultHub.User(t, "owner", "owner", "owner@example.test", "", "")
		defaultContent := eventstore.NewContent(defaultHub.Config.RunDetails)
		receipt, err := defaultContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: defaultHub.Primary}, []byte(`{"stages":{"plan":{"level":"normal"}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(level-only project) error = %v", err)
		}
		if err := defaultHub.Repository.WriteTenant(t.Context(), defaultHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.ProjectRecord(t.Context(), defaultHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = receipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = receipt.PayloadSHA256
			rec.Settings.ModelBytes = receipt.PayloadBytes
			rec.Settings.ModelContentBytes = receipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed project level-only override: %v", err)
		}
		var got projectsettings.ModelSelection
		res := defaultHub.Request(t, defaultOwner, http.MethodGet, defaultHub.Base+"/model-selection", nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &got)
		if got.Effective.Stages["plan"].Model == nil || *got.Effective.Stages["plan"].Model != "gpt-6-astra" || got.Effective.Stages["plan"].Effort == nil || *got.Effective.Stages["plan"].Effort != "low" {
			t.Fatalf("project level-only effective plan = %+v, want gpt-6-astra/low", got.Effective.Stages["plan"])
		}
	})

	loadRunnerWorkflow := func(t *testing.T, selection config.ModelSelection) config.Workflow {
		t.Helper()
		baseCfg := config.Default().ForNativeTracker()
		shared := config.Workflow{
			Config:       baseCfg,
			Prompt:       "Server instructions.",
			SharedPrompt: "## Issue Contract\n\n- Acceptance criteria\n- Execution evidence\n",
		}
		descriptor, err := config.ResolvePolicy(shared)
		if err != nil {
			t.Fatalf("ResolvePolicy() error = %v", err)
		}
		execution, err := config.NewExecutionConfiguration(shared, descriptor, selection)
		if err != nil {
			t.Fatalf("NewExecutionConfiguration() error = %v", err)
		}
		localCfg := config.Default().ForNativeTracker()
		localCfg.Agents.Backends = []config.AgentBackend{{ID: "codex-main", Kind: config.AgentBackendCodex, Protocol: "app-server", Command: "codex app-server"}}
		local := config.Workflow{Config: localCfg}
		resolved, err := config.ApplyExecutionConfiguration(local, descriptor, execution)
		if err != nil {
			t.Fatalf("ApplyExecutionConfiguration() error = %v", err)
		}
		return resolved
	}

	t.Run("project empty stages override loads through runner and retains sol at high", func(t *testing.T) {
		defaultHub := hubfixture.NewHostedSecurity(t)
		defaultOwner := defaultHub.User(t, "owner", "owner", "owner@example.test", "", "")
		defaultContent := eventstore.NewContent(defaultHub.Config.RunDetails)
		receipt, err := defaultContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: defaultHub.Primary}, []byte(`{"default_level":"normal","stages":{}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(empty-stages project) error = %v", err)
		}
		if err := defaultHub.Repository.WriteTenant(t.Context(), defaultHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.ProjectRecord(t.Context(), defaultHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = receipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = receipt.PayloadSHA256
			rec.Settings.ModelBytes = receipt.PayloadBytes
			rec.Settings.ModelContentBytes = receipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed project empty-stages override: %v", err)
		}
		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := defaultHub.Request(t, defaultOwner, http.MethodGet, defaultHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: resolved.Config.Agents.Backends[0],
		})
		if sel.Err != nil {
			t.Fatalf("agentselect.Resolve(code) error = %v", sel.Err)
		}
		if sel.Model != "gpt-6.1-sol" || sel.Effort != "high" {
			t.Fatalf("default Codex Code selection = %q/%q, want gpt-6.1-sol/high", sel.Model, sel.Effort)
		}
	})

	t.Run("project cleared backend_kinds override disables automatic selection for code", func(t *testing.T) {
		defaultHub := hubfixture.NewHostedSecurity(t)
		defaultOwner := defaultHub.User(t, "owner", "owner", "owner@example.test", "", "")
		defaultContent := eventstore.NewContent(defaultHub.Config.RunDetails)
		receipt, err := defaultContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: defaultHub.Primary}, []byte(`{"backend_kinds":[]}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(cleared-backend-kinds project) error = %v", err)
		}
		if err := defaultHub.Repository.WriteTenant(t.Context(), defaultHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.ProjectRecord(t.Context(), defaultHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = receipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = receipt.PayloadSHA256
			rec.Settings.ModelBytes = receipt.PayloadBytes
			rec.Settings.ModelContentBytes = receipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed project cleared backend_kinds override: %v", err)
		}
		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := defaultHub.Request(t, defaultOwner, http.MethodGet, defaultHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: resolved.Config.Agents.Backends[0],
		})
		if sel.Err != nil {
			t.Fatalf("agentselect.Resolve(code) error = %v", sel.Err)
		}
		if sel.Model != "" || sel.Effort != "" {
			t.Fatalf("cleared backend_kinds Code selection = %q/%q, want empty model and effort", sel.Model, sel.Effort)
		}
	})

	t.Run("project pinning code backend over legacy org with cleared backend_kinds inherits org level model and effort", func(t *testing.T) {
		pinHub := hubfixture.NewHostedSecurity(t)
		pinOwner := pinHub.User(t, "owner", "owner", "owner@example.test", "", "")
		pinContent := eventstore.NewContent(pinHub.Config.RunDetails)
		orgClearedReceipt, err := pinContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: pinHub.Primary}, []byte(`{"enabled":true,"backend_kinds":[],"levels":{"normal":{"model":"gpt-6-astra","effort":"medium"}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(org cleared backend_kinds) error = %v", err)
		}
		projectPinReceipt, err := pinContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: pinHub.Primary}, []byte(`{"stages":{"code":{"backend":"codex"}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(project code backend pin) error = %v", err)
		}
		if err := pinHub.Repository.WriteTenant(t.Context(), pinHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
				OrganizationID: pinHub.Primary,
				Revision:       1,
				Payload:        eventstore.Reference(orgClearedReceipt.PayloadObjectKey, orgClearedReceipt.PayloadSHA256, orgClearedReceipt.PayloadBytes, orgClearedReceipt.PayloadContentBytes),
			}, 0); err != nil {
				return err
			}
			rec, err := w.ProjectRecord(t.Context(), pinHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = projectPinReceipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = projectPinReceipt.PayloadSHA256
			rec.Settings.ModelBytes = projectPinReceipt.PayloadBytes
			rec.Settings.ModelContentBytes = projectPinReceipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed org cleared backend_kinds and project code backend pin: %v", err)
		}

		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := pinHub.Request(t, pinOwner, http.MethodGet, pinHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		codeSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: resolved.Config.Agents.Backends[0],
		})
		if codeSel.Err != nil {
			t.Fatalf("agentselect.Resolve(code) error = %v", codeSel.Err)
		}
		if codeSel.Model != "gpt-6-astra" || codeSel.Effort != "medium" {
			t.Fatalf("pinned Code selection = %q/%q, want gpt-6-astra/medium", codeSel.Model, codeSel.Effort)
		}
		for _, inactiveRole := range []string{"plan", "rework"} {
			inactiveSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
				Role:          inactiveRole,
				Config:        resolved.Config,
				BackendConfig: resolved.Config.Agents.Backends[0],
			})
			if inactiveSel.Err != nil {
				t.Fatalf("agentselect.Resolve(%s) error = %v", inactiveRole, inactiveSel.Err)
			}
			if inactiveSel.Model != "" || inactiveSel.Effort != "" {
				t.Fatalf("unpinned %s selection = %q/%q, want empty model and effort", inactiveRole, inactiveSel.Model, inactiveSel.Effort)
			}
		}

		orgModelPath := hubfixture.OrganizationBase(pinHub.Primary) + "/model-selection"
		for _, edit := range []struct {
			stage string
			model string
		}{
			{stage: "plan", model: "gpt-6.2-sol"},
			{stage: "validator", model: "gpt-6.2-astra"},
		} {
			t.Run("organization edits only "+edit.stage, func(t *testing.T) {
				var current projectsettings.ModelSelection
				response := pinHub.Request(t, pinOwner, http.MethodGet, orgModelPath, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &current)
				draft := current.Effective
				draft.Stages[edit.stage] = config.ModelSelectionStage{Model: new(edit.model), Effort: new("low")}
				save := orgsettings.ModelRequest{
					Mutation:         tracker.Mutation{IdempotencyKey: "pin-org-edit-" + edit.stage},
					ExpectedRevision: current.Revision,
					Selection:        &draft,
				}
				hubfixture.RequireStatus(t, pinHub.Request(t, pinOwner, http.MethodPut, orgModelPath, save), http.StatusOK)

				var saved projectsettings.ModelSelection
				response = pinHub.Request(t, pinOwner, http.MethodGet, orgModelPath, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &saved)
				if saved.Effective.Active() {
					t.Fatal("organization model selection became active without changing the switch")
				}
				if stage := saved.Effective.Stages[edit.stage]; stage.Model == nil || *stage.Model != edit.model {
					t.Fatalf("saved organization %s = %+v, want model %s", edit.stage, stage, edit.model)
				}

				var reloaded struct {
					ModelSelection config.ModelSelection `json:"model_selection"`
				}
				response = pinHub.Request(t, pinOwner, http.MethodGet, pinHub.Base, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				hubfixture.Decode(t, response, &reloaded)
				workflow := loadRunnerWorkflow(t, reloaded.ModelSelection)
				code := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "code",
					Config:        workflow.Config,
					BackendConfig: workflow.Config.Agents.Backends[0],
				})
				if code.Err != nil || code.Model != "gpt-6-astra" || code.Effort != "medium" {
					t.Fatalf("pinned Code after organization edit = %q/%q, error %v, want gpt-6-astra/medium", code.Model, code.Effort, code.Err)
				}
			})
		}

		t.Run("literal org code stage preserved across unrelated org saves", func(t *testing.T) {
			literalHub := hubfixture.NewHostedSecurity(t)
			literalOwner := literalHub.User(t, "owner", "owner", "owner@example.test", "", "")
			literalContent := eventstore.NewContent(literalHub.Config.RunDetails)
			orgLiteralReceipt, err := literalContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: literalHub.Primary}, []byte(`{"enabled":true,"backend_kinds":[],"levels":{"normal":{"model":"gpt-6-astra","effort":"medium"}},"stages":{"code":{"model":"gpt-6.2-sol","effort":"low"}}}`))
			if err != nil {
				t.Fatalf("PrepareReceipt(org cleared backend_kinds literal code) error = %v", err)
			}
			projPinReceipt, err := literalContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: literalHub.Primary}, []byte(`{"stages":{"code":{"backend":"codex"}}}`))
			if err != nil {
				t.Fatalf("PrepareReceipt(project code pin) error = %v", err)
			}
			if err := literalHub.Repository.WriteTenant(t.Context(), literalHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				if err := w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
					OrganizationID: literalHub.Primary,
					Revision:       1,
					Payload:        eventstore.Reference(orgLiteralReceipt.PayloadObjectKey, orgLiteralReceipt.PayloadSHA256, orgLiteralReceipt.PayloadBytes, orgLiteralReceipt.PayloadContentBytes),
				}, 0); err != nil {
					return err
				}
				rec, err := w.ProjectRecord(t.Context(), literalHub.Project)
				if err != nil {
					return err
				}
				rec.Settings.ModelKey = projPinReceipt.PayloadObjectKey
				rec.Settings.ModelSHA256 = projPinReceipt.PayloadSHA256
				rec.Settings.ModelBytes = projPinReceipt.PayloadBytes
				rec.Settings.ModelContentBytes = projPinReceipt.PayloadContentBytes
				return w.UpdateProjectModel(t.Context(), rec.Settings)
			}); err != nil {
				t.Fatalf("seed literal org code stage and project pin: %v", err)
			}

			assertCode := func(t *testing.T, label string) {
				t.Helper()
				var del struct {
					ModelSelection config.ModelSelection `json:"model_selection"`
				}
				resp := literalHub.Request(t, literalOwner, http.MethodGet, literalHub.Base, nil)
				hubfixture.RequireStatus(t, resp, http.StatusOK)
				hubfixture.Decode(t, resp, &del)
				wf := loadRunnerWorkflow(t, del.ModelSelection)
				got := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "code",
					Config:        wf.Config,
					BackendConfig: wf.Config.Agents.Backends[0],
				})
				if got.Err != nil || got.Model != "gpt-6.2-sol" || got.Effort != "low" {
					t.Fatalf("%s: pinned Code = %q/%q, error %v, want gpt-6.2-sol/low", label, got.Model, got.Effort, got.Err)
				}
			}

			assertCode(t, "before org save")

			literalOrgPath := hubfixture.OrganizationBase(literalHub.Primary) + "/model-selection"
			for _, edit := range []struct {
				stage string
				model string
			}{
				{stage: "plan", model: "gpt-6.2-astra"},
				{stage: "validator", model: "gpt-6.2-astra"},
			} {
				var cur projectsettings.ModelSelection
				resp := literalHub.Request(t, literalOwner, http.MethodGet, literalOrgPath, nil)
				hubfixture.RequireStatus(t, resp, http.StatusOK)
				hubfixture.Decode(t, resp, &cur)
				draft := cur.Effective
				draft.Stages[edit.stage] = config.ModelSelectionStage{Model: new(edit.model), Effort: new("low")}
				save := orgsettings.ModelRequest{
					Mutation:         tracker.Mutation{IdempotencyKey: "literal-org-edit-" + edit.stage},
					ExpectedRevision: cur.Revision,
					Selection:        &draft,
				}
				hubfixture.RequireStatus(t, literalHub.Request(t, literalOwner, http.MethodPut, literalOrgPath, save), http.StatusOK)
				assertCode(t, "after organization "+edit.stage+" edit")
			}
		})

		projectModelPath := pinHub.Base + "/model-selection"
		for _, tc := range []struct {
			name           string
			enabled        *bool
			stage          config.ModelSelectionStage
			plan           *config.ModelSelectionStage
			wantModel      string
			wantEffort     string
			wantPlanModel  string
			wantPlanEffort string
		}{
			{
				name:       "flat PUT omitting enabled inherits org level model and effort",
				stage:      config.ModelSelectionStage{Backend: new(config.AgentBackendCodex)},
				wantModel:  "gpt-6-astra",
				wantEffort: "medium",
			},
			{
				name:       "flat PUT omitting enabled with explicit model and effort",
				stage:      config.ModelSelectionStage{Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol"), Effort: new("high")},
				wantModel:  "gpt-6.2-sol",
				wantEffort: "high",
			},
			{
				name:       "flat PUT with enabled true inherits org level model and effort",
				enabled:    new(true),
				stage:      config.ModelSelectionStage{Backend: new(config.AgentBackendCodex)},
				wantModel:  "gpt-6-astra",
				wantEffort: "medium",
			},
			{
				name:       "flat PUT with enabled true and explicit model and effort",
				enabled:    new(true),
				stage:      config.ModelSelectionStage{Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol"), Effort: new("high")},
				wantModel:  "gpt-6.2-sol",
				wantEffort: "high",
			},
			{
				name:           "flat PUT with pinned code and explicit plan on default backend preserves plan",
				enabled:        new(true),
				stage:          config.ModelSelectionStage{Backend: new(config.AgentBackendCodex), Model: new("gpt-6.2-sol"), Effort: new("high")},
				plan:           &config.ModelSelectionStage{Backend: new(""), Model: new("gpt-6.1-sol"), Effort: new("low")},
				wantModel:      "gpt-6.2-sol",
				wantEffort:     "high",
				wantPlanModel:  "gpt-6.1-sol",
				wantPlanEffort: "low",
			},
		} {
			var cur projectsettings.ModelSelection
			curRes := pinHub.Request(t, pinOwner, http.MethodGet, projectModelPath, nil)
			hubfixture.RequireStatus(t, curRes, http.StatusOK)
			hubfixture.Decode(t, curRes, &cur)

			stages := map[string]config.ModelSelectionStage{
				"code": tc.stage,
			}
			if tc.plan != nil {
				stages["plan"] = *tc.plan
			}
			putReq := orgsettings.ModelRequest{
				Mutation:         tracker.Mutation{IdempotencyKey: "pin-flat-" + tc.name},
				ExpectedRevision: cur.Revision,
				Selection: &config.ModelSelection{
					Enabled: tc.enabled,
					Stages:  stages,
				},
			}
			putRes := pinHub.Request(t, pinOwner, http.MethodPut, projectModelPath, putReq)
			hubfixture.RequireStatus(t, putRes, http.StatusOK)

			var afterDelivered struct {
				ModelSelection config.ModelSelection `json:"model_selection"`
			}
			reloadRes := pinHub.Request(t, pinOwner, http.MethodGet, pinHub.Base, nil)
			hubfixture.RequireStatus(t, reloadRes, http.StatusOK)
			hubfixture.Decode(t, reloadRes, &afterDelivered)

			if afterDelivered.ModelSelection.Stages["code"].Backend == nil || *afterDelivered.ModelSelection.Stages["code"].Backend != config.AgentBackendCodex {
				t.Fatalf("%s: reloaded code backend = %v, want %q", tc.name, afterDelivered.ModelSelection.Stages["code"].Backend, config.AgentBackendCodex)
			}
			afterResolved := loadRunnerWorkflow(t, afterDelivered.ModelSelection)
			codexBackendCfg := afterResolved.Config.Agents.Backends[0]
			backendSet := agentselect.BackendSet[struct{}]{
				Backends:       map[string]struct{}{codexBackendCfg.ID: {}},
				BackendConfigs: map[string]config.AgentBackend{codexBackendCfg.ID: codexBackendCfg},
				BackendOrder:   []string{codexBackendCfg.ID},
				ModelSelection: afterResolved.Config.EffectiveModelSelection(),
			}
			for _, check := range []struct {
				role       string
				wantModel  string
				wantEffort string
			}{
				{role: "code", wantModel: tc.wantModel, wantEffort: tc.wantEffort},
				{role: "plan", wantModel: tc.wantPlanModel, wantEffort: tc.wantPlanEffort},
				{role: "rework", wantModel: "", wantEffort: ""},
			} {
				routeSel, _, routeCfg, err := agentselect.SelectRequestBackend(backendSet, agentselect.SelectionRequest{}, selector.Context{}, check.role)
				if err != nil {
					t.Fatalf("%s: SelectRequestBackend(%s) error = %v", tc.name, check.role, err)
				}
				if routeCfg.Kind != config.AgentBackendCodex {
					t.Fatalf("%s: SelectRequestBackend(%s) kind = %q, want %q", tc.name, check.role, routeCfg.Kind, config.AgentBackendCodex)
				}
				sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					BaseModel:     routeSel.Model,
					Role:          check.role,
					Config:        afterResolved.Config,
					BackendConfig: routeCfg,
				})
				if sel.Err != nil {
					t.Fatalf("%s: agentselect.Resolve(%s) error = %v", tc.name, check.role, sel.Err)
				}
				if sel.Model != check.wantModel || sel.Effort != check.wantEffort {
					t.Fatalf("%s: %s selection (routeModel=%q) = %q/%q, want %q/%q", tc.name, check.role, routeSel.Model, sel.Model, sel.Effort, check.wantModel, check.wantEffort)
				}
			}
		}

		var beforeInvalid projectsettings.ModelSelection
		beforeInvalidRes := pinHub.Request(t, pinOwner, http.MethodGet, projectModelPath, nil)
		hubfixture.RequireStatus(t, beforeInvalidRes, http.StatusOK)
		hubfixture.Decode(t, beforeInvalidRes, &beforeInvalid)

		invalidPutReq := orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "pin-flat-misspelled-stage"},
			ExpectedRevision: beforeInvalid.Revision,
			Selection: &config.ModelSelection{
				Stages: map[string]config.ModelSelectionStage{
					"code": {Backend: new(config.AgentBackendCodex)},
					"pla":  {Model: new("gpt-6.1-sol")},
				},
			},
		}
		invalidPutRes := pinHub.Request(t, pinOwner, http.MethodPut, projectModelPath, invalidPutReq)
		hubfixture.RequireStatus(t, invalidPutRes, http.StatusUnprocessableEntity)

		var afterInvalid projectsettings.ModelSelection
		afterInvalidRes := pinHub.Request(t, pinOwner, http.MethodGet, projectModelPath, nil)
		hubfixture.RequireStatus(t, afterInvalidRes, http.StatusOK)
		hubfixture.Decode(t, afterInvalidRes, &afterInvalid)
		if afterInvalid.Revision != beforeInvalid.Revision {
			t.Fatalf("misspelled stage PUT advanced revision: got %d, want %d", afterInvalid.Revision, beforeInvalid.Revision)
		}
	})

	t.Run("legacy codex-only org policy applies to codex and leaves claude_code route to choose its own model", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			projectPayload string
			wantCodeEffort string
		}{
			{
				name:           "org policy only",
				wantCodeEffort: "high",
			},
			{
				name:           "legacy project code effort override",
				projectPayload: `{"stages":{"code":{"effort":"low"}}}`,
				wantCodeEffort: "low",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				codexOnlyHub := hubfixture.NewHostedSecurity(t)
				codexOnlyOwner := codexOnlyHub.User(t, "owner", "owner", "owner@example.test", "", "")
				codexOnlyContent := eventstore.NewContent(codexOnlyHub.Config.RunDetails)
				orgCodexReceipt, err := codexOnlyContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: codexOnlyHub.Primary}, []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","backend_kinds":["codex"],"default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"code":{"issue_complexity":true}}}`))
				if err != nil {
					t.Fatalf("PrepareReceipt(org codex-only) error = %v", err)
				}
				var projectReceipt eventstore.Receipt
				if tc.projectPayload != "" {
					projectReceipt, err = codexOnlyContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: codexOnlyHub.Primary}, []byte(tc.projectPayload))
					if err != nil {
						t.Fatalf("PrepareReceipt(project legacy override) error = %v", err)
					}
				}
				if err := codexOnlyHub.Repository.WriteTenant(t.Context(), codexOnlyHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
					if err := w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
						OrganizationID: codexOnlyHub.Primary,
						Revision:       1,
						Payload:        eventstore.Reference(orgCodexReceipt.PayloadObjectKey, orgCodexReceipt.PayloadSHA256, orgCodexReceipt.PayloadBytes, orgCodexReceipt.PayloadContentBytes),
					}, 0); err != nil {
						return err
					}
					if tc.projectPayload == "" {
						return nil
					}
					rec, err := w.ProjectRecord(t.Context(), codexOnlyHub.Project)
					if err != nil {
						return err
					}
					rec.Settings.ModelKey = projectReceipt.PayloadObjectKey
					rec.Settings.ModelSHA256 = projectReceipt.PayloadSHA256
					rec.Settings.ModelBytes = projectReceipt.PayloadBytes
					rec.Settings.ModelContentBytes = projectReceipt.PayloadContentBytes
					return w.UpdateProjectModel(t.Context(), rec.Settings)
				}); err != nil {
					t.Fatalf("seed org codex-only policy: %v", err)
				}

				codexBackend := config.AgentBackend{ID: "codex-main", Kind: config.AgentBackendCodex}
				claudeBackend := config.AgentBackend{ID: "claude-main", Kind: config.AgentBackendClaudeCode}
				claudeRoute := staticRoleRouter{selection: agentselect.RouteSelection{BackendID: claudeBackend.ID, RouteName: "code-claude"}}
				selectCodeBackend := func(t *testing.T, modelSelection config.ModelSelection) (agentselect.RouteSelection, config.AgentBackend) {
					t.Helper()
					routeSel, _, selectedBackend, err := agentselect.SelectBackendForRole(agentselect.BackendSet[string]{
						Backends:       map[string]string{codexBackend.ID: "codex", claudeBackend.ID: "claude"},
						BackendConfigs: map[string]config.AgentBackend{codexBackend.ID: codexBackend, claudeBackend.ID: claudeBackend},
						BackendOrder:   []string{codexBackend.ID, claudeBackend.ID},
						Router:         claudeRoute,
						ModelSelection: modelSelection,
					}, connector.Issue{}, selector.Context{}, "code")
					if err != nil {
						t.Fatalf("agentselect.SelectBackendForRole(code) error = %v", err)
					}
					return routeSel, selectedBackend
				}

				var delivered struct {
					ModelSelection config.ModelSelection `json:"model_selection"`
				}
				res := codexOnlyHub.Request(t, codexOnlyOwner, http.MethodGet, codexOnlyHub.Base, nil)
				hubfixture.RequireStatus(t, res, http.StatusOK)
				hubfixture.Decode(t, res, &delivered)

				resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
				beforeRouteSel, beforeBackend := selectCodeBackend(t, resolved.Config.EffectiveModelSelection())
				if beforeRouteSel.BackendID != claudeBackend.ID || beforeBackend.Kind != config.AgentBackendClaudeCode {
					t.Fatalf("before plan edit SelectBackendForRole(code) = %q (%q), want %q (%q)", beforeRouteSel.BackendID, beforeBackend.Kind, claudeBackend.ID, config.AgentBackendClaudeCode)
				}
				codexSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "code",
					Config:        resolved.Config,
					BackendConfig: codexBackend,
				})
				if codexSel.Err != nil {
					t.Fatalf("agentselect.Resolve(code, codex) error = %v", codexSel.Err)
				}
				if codexSel.Model != "gpt-6.1-sol" || codexSel.Effort != tc.wantCodeEffort {
					t.Fatalf("codex-only Code on Codex = %q/%q, want gpt-6.1-sol/%s", codexSel.Model, codexSel.Effort, tc.wantCodeEffort)
				}
				claudeSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "code",
					Config:        resolved.Config,
					BackendConfig: claudeBackend,
				})
				if claudeSel.Err != nil {
					t.Fatalf("agentselect.Resolve(code, claude_code) error = %v", claudeSel.Err)
				}
				if claudeSel.Model != "" || claudeSel.Effort != "" {
					t.Fatalf("codex-only Code on Claude Code = %q/%q, want empty model and effort", claudeSel.Model, claudeSel.Effort)
				}

				// Simulate the Cloud editor submitting the full effective table with only Plan edited.
				orgModelPath := hubfixture.OrganizationBase(codexOnlyHub.Primary) + "/model-selection"
				var orgCurrent projectsettings.ModelSelection
				orgGetRes := codexOnlyHub.Request(t, codexOnlyOwner, http.MethodGet, orgModelPath, nil)
				hubfixture.RequireStatus(t, orgGetRes, http.StatusOK)
				hubfixture.Decode(t, orgGetRes, &orgCurrent)

				draft := orgCurrent.Effective
				draft.Stages = maps.Clone(orgCurrent.Effective.Stages)
				draft.Stages["plan"] = config.ModelSelectionStage{Model: new("gpt-6.2-astra"), Effort: new("medium")}
				orgPutReq := orgsettings.ModelRequest{
					Mutation:         tracker.Mutation{IdempotencyKey: "codex-only-edit-plan"},
					ExpectedRevision: orgCurrent.Revision,
					Selection:        &draft,
				}
				orgPutRes := codexOnlyHub.Request(t, codexOnlyOwner, http.MethodPut, orgModelPath, orgPutReq)
				hubfixture.RequireStatus(t, orgPutRes, http.StatusOK)

				var afterDelivered struct {
					ModelSelection config.ModelSelection `json:"model_selection"`
				}
				afterRes := codexOnlyHub.Request(t, codexOnlyOwner, http.MethodGet, codexOnlyHub.Base, nil)
				hubfixture.RequireStatus(t, afterRes, http.StatusOK)
				hubfixture.Decode(t, afterRes, &afterDelivered)

				afterResolved := loadRunnerWorkflow(t, afterDelivered.ModelSelection)
				afterRouteSel, afterBackend := selectCodeBackend(t, afterResolved.Config.EffectiveModelSelection())
				if afterRouteSel.BackendID != claudeBackend.ID || afterBackend.Kind != config.AgentBackendClaudeCode {
					t.Fatalf("after plan edit SelectBackendForRole(code) = %q (%q), want %q (%q)", afterRouteSel.BackendID, afterBackend.Kind, claudeBackend.ID, config.AgentBackendClaudeCode)
				}
				afterCodexSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "code",
					Config:        afterResolved.Config,
					BackendConfig: codexBackend,
				})
				if afterCodexSel.Err != nil {
					t.Fatalf("after plan edit agentselect.Resolve(code, codex) error = %v", afterCodexSel.Err)
				}
				if afterCodexSel.Model != "gpt-6.1-sol" || afterCodexSel.Effort != tc.wantCodeEffort {
					t.Fatalf("after plan edit Code on Codex = %q/%q, want gpt-6.1-sol/%s", afterCodexSel.Model, afterCodexSel.Effort, tc.wantCodeEffort)
				}
				afterClaudeSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "code",
					Config:        afterResolved.Config,
					BackendConfig: claudeBackend,
				})
				if afterClaudeSel.Err != nil {
					t.Fatalf("after plan edit agentselect.Resolve(code, claude_code) error = %v", afterClaudeSel.Err)
				}
				if afterClaudeSel.Model != "" || afterClaudeSel.Effort != "" {
					t.Fatalf("after plan edit Code on Claude Code = %q/%q, want empty model and effort", afterClaudeSel.Model, afterClaudeSel.Effort)
				}

				// Toggle Automatic selection off and back on; recovered provider restriction must survive both PUTs.
				for _, toggle := range []struct {
					key     string
					enabled bool
				}{
					{key: "codex-only-disable", enabled: false},
					{key: "codex-only-reenable", enabled: true},
				} {
					var cur projectsettings.ModelSelection
					curRes := codexOnlyHub.Request(t, codexOnlyOwner, http.MethodGet, orgModelPath, nil)
					hubfixture.RequireStatus(t, curRes, http.StatusOK)
					hubfixture.Decode(t, curRes, &cur)

					toggleDraft := cur.Effective
					toggleDraft.Enabled = new(toggle.enabled)
					toggleDraft.Stages = maps.Clone(cur.Effective.Stages)
					togglePutRes := codexOnlyHub.Request(t, codexOnlyOwner, http.MethodPut, orgModelPath, orgsettings.ModelRequest{
						Mutation:         tracker.Mutation{IdempotencyKey: toggle.key},
						ExpectedRevision: cur.Revision,
						Selection:        &toggleDraft,
					})
					hubfixture.RequireStatus(t, togglePutRes, http.StatusOK)
				}

				var toggledDelivered struct {
					ModelSelection config.ModelSelection `json:"model_selection"`
				}
				toggledRes := codexOnlyHub.Request(t, codexOnlyOwner, http.MethodGet, codexOnlyHub.Base, nil)
				hubfixture.RequireStatus(t, toggledRes, http.StatusOK)
				hubfixture.Decode(t, toggledRes, &toggledDelivered)

				toggledResolved := loadRunnerWorkflow(t, toggledDelivered.ModelSelection)
				toggledCodexSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "code",
					Config:        toggledResolved.Config,
					BackendConfig: codexBackend,
				})
				if toggledCodexSel.Err != nil {
					t.Fatalf("after org toggle agentselect.Resolve(code, codex) error = %v", toggledCodexSel.Err)
				}
				if toggledCodexSel.Model != "gpt-6.1-sol" || toggledCodexSel.Effort != tc.wantCodeEffort {
					t.Fatalf("after org toggle Code on Codex = %q/%q, want gpt-6.1-sol/%s", toggledCodexSel.Model, toggledCodexSel.Effort, tc.wantCodeEffort)
				}
				toggledClaudeSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "code",
					Config:        toggledResolved.Config,
					BackendConfig: claudeBackend,
				})
				if toggledClaudeSel.Err != nil {
					t.Fatalf("after org toggle agentselect.Resolve(code, claude_code) error = %v", toggledClaudeSel.Err)
				}
				if toggledClaudeSel.Model != "" || toggledClaudeSel.Effort != "" {
					t.Fatalf("after org toggle Code on Claude Code = %q/%q, want empty model and effort", toggledClaudeSel.Model, toggledClaudeSel.Effort)
				}
			})
		}
	})

	t.Run("legacy multi-backend org policy preserves excluded provider restriction across flat plan edit", func(t *testing.T) {
		multiHub := hubfixture.NewHostedSecurity(t)
		multiOwner := multiHub.User(t, "owner", "owner", "owner@example.test", "", "")
		multiContent := eventstore.NewContent(multiHub.Config.RunDetails)
		orgMultiReceipt, err := multiContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: multiHub.Primary}, []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","backend_kinds":["codex","claude_code"],"default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"code":{"issue_complexity":true}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(org multi-backend) error = %v", err)
		}
		if err := multiHub.Repository.WriteTenant(t.Context(), multiHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			return w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
				OrganizationID: multiHub.Primary,
				Revision:       1,
				Payload:        eventstore.Reference(orgMultiReceipt.PayloadObjectKey, orgMultiReceipt.PayloadSHA256, orgMultiReceipt.PayloadBytes, orgMultiReceipt.PayloadContentBytes),
			}, 0)
		}); err != nil {
			t.Fatalf("seed org multi-backend policy: %v", err)
		}

		codexBackend := config.AgentBackend{ID: "codex-main", Kind: config.AgentBackendCodex}
		claudeBackend := config.AgentBackend{ID: "claude-main", Kind: config.AgentBackendClaudeCode}
		agyBackend := config.AgentBackend{ID: "agy-main", Kind: config.AgentBackendAntigravity}

		assertCodeResolution := func(t *testing.T, label string, cfg config.Config) {
			t.Helper()
			for _, allowedBackend := range []config.AgentBackend{codexBackend, claudeBackend} {
				sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "code",
					Config:        cfg,
					BackendConfig: allowedBackend,
				})
				if sel.Err != nil {
					t.Fatalf("%s agentselect.Resolve(code, %s) error = %v", label, allowedBackend.Kind, sel.Err)
				}
				if sel.Model != "gpt-6.1-sol" || sel.Effort != "high" {
					t.Fatalf("%s Code on %s = %q/%q, want gpt-6.1-sol/high", label, allowedBackend.Kind, sel.Model, sel.Effort)
				}
			}
			agySel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
				Role:          "code",
				Config:        cfg,
				BackendConfig: agyBackend,
			})
			if agySel.Err != nil {
				t.Fatalf("%s agentselect.Resolve(code, antigravity) error = %v", label, agySel.Err)
			}
			if agySel.Model != "" || agySel.Effort != "" {
				t.Fatalf("%s Code on Antigravity = %q/%q, want empty model and effort", label, agySel.Model, agySel.Effort)
			}
		}

		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := multiHub.Request(t, multiOwner, http.MethodGet, multiHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)
		assertCodeResolution(t, "before plan edit", loadRunnerWorkflow(t, delivered.ModelSelection).Config)

		orgModelPath := hubfixture.OrganizationBase(multiHub.Primary) + "/model-selection"
		var orgCurrent projectsettings.ModelSelection
		orgGetRes := multiHub.Request(t, multiOwner, http.MethodGet, orgModelPath, nil)
		hubfixture.RequireStatus(t, orgGetRes, http.StatusOK)
		hubfixture.Decode(t, orgGetRes, &orgCurrent)

		draft := orgCurrent.Effective
		draft.Stages = maps.Clone(orgCurrent.Effective.Stages)
		draft.Stages["plan"] = config.ModelSelectionStage{Model: new("gpt-6.2-astra"), Effort: new("medium")}
		orgPutReq := orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "multi-backend-edit-plan"},
			ExpectedRevision: orgCurrent.Revision,
			Selection:        &draft,
		}
		orgPutRes := multiHub.Request(t, multiOwner, http.MethodPut, orgModelPath, orgPutReq)
		hubfixture.RequireStatus(t, orgPutRes, http.StatusOK)

		var afterDelivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		afterRes := multiHub.Request(t, multiOwner, http.MethodGet, multiHub.Base, nil)
		hubfixture.RequireStatus(t, afterRes, http.StatusOK)
		hubfixture.Decode(t, afterRes, &afterDelivered)
		assertCodeResolution(t, "after plan edit", loadRunnerWorkflow(t, afterDelivered.ModelSelection).Config)

		// Analogous project write path: a project override narrowed to Codex must keep excluding Claude Code across off/on PUTs.
		projectCodexReceipt, err := multiContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: multiHub.Primary}, []byte(`{"enabled":true,"backend_kinds":["codex"],"stages":{"code":{"model":"gpt-6.1-sol","effort":"high"}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(project codex-only) error = %v", err)
		}
		if err := multiHub.Repository.WriteTenant(t.Context(), multiHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.ProjectRecord(t.Context(), multiHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = projectCodexReceipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = projectCodexReceipt.PayloadSHA256
			rec.Settings.ModelBytes = projectCodexReceipt.PayloadBytes
			rec.Settings.ModelContentBytes = projectCodexReceipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed project codex-only override: %v", err)
		}

		projectModelPath := multiHub.Base + "/model-selection"
		for _, toggle := range []struct {
			key     string
			enabled bool
		}{
			{key: "project-codex-only-disable", enabled: false},
			{key: "project-codex-only-reenable", enabled: true},
		} {
			var cur projectsettings.ModelSelection
			curRes := multiHub.Request(t, multiOwner, http.MethodGet, projectModelPath, nil)
			hubfixture.RequireStatus(t, curRes, http.StatusOK)
			hubfixture.Decode(t, curRes, &cur)

			toggleDraft := cur.Effective
			toggleDraft.Enabled = new(toggle.enabled)
			toggleDraft.Stages = maps.Clone(cur.Effective.Stages)
			togglePutRes := multiHub.Request(t, multiOwner, http.MethodPut, projectModelPath, orgsettings.ModelRequest{
				Mutation:         tracker.Mutation{IdempotencyKey: toggle.key},
				ExpectedRevision: cur.Revision,
				Selection:        &toggleDraft,
			})
			hubfixture.RequireStatus(t, togglePutRes, http.StatusOK)
		}

		var projectToggledDelivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		projectToggledRes := multiHub.Request(t, multiOwner, http.MethodGet, multiHub.Base, nil)
		hubfixture.RequireStatus(t, projectToggledRes, http.StatusOK)
		hubfixture.Decode(t, projectToggledRes, &projectToggledDelivered)

		projectToggledCfg := loadRunnerWorkflow(t, projectToggledDelivered.ModelSelection).Config
		projectCodexSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        projectToggledCfg,
			BackendConfig: codexBackend,
		})
		if projectCodexSel.Err != nil {
			t.Fatalf("after project toggle agentselect.Resolve(code, codex) error = %v", projectCodexSel.Err)
		}
		if projectCodexSel.Model != "gpt-6.1-sol" || projectCodexSel.Effort != "high" {
			t.Fatalf("after project toggle Code on Codex = %q/%q, want gpt-6.1-sol/high", projectCodexSel.Model, projectCodexSel.Effort)
		}
		for _, excluded := range []config.AgentBackend{claudeBackend, agyBackend} {
			excludedSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
				Role:          "code",
				Config:        projectToggledCfg,
				BackendConfig: excluded,
			})
			if excludedSel.Err != nil {
				t.Fatalf("after project toggle agentselect.Resolve(code, %s) error = %v", excluded.Kind, excludedSel.Err)
			}
			if excludedSel.Model != "" || excludedSel.Effort != "" {
				t.Fatalf("after project toggle Code on %s = %q/%q, want empty model and effort", excluded.Kind, excludedSel.Model, excludedSel.Effort)
			}
		}
	})

	t.Run("revision-zero organization defaults apply to codex and leave claude_code route to choose its own model", func(t *testing.T) {
		defaultHub := hubfixture.NewHostedSecurity(t)
		defaultOwner := defaultHub.User(t, "owner", "owner", "owner@example.test", "", "")

		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := defaultHub.Request(t, defaultOwner, http.MethodGet, defaultHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		codexSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: config.AgentBackend{ID: "codex-main", Kind: config.AgentBackendCodex},
		})
		if codexSel.Err != nil {
			t.Fatalf("agentselect.Resolve(code, codex) error = %v", codexSel.Err)
		}
		if codexSel.Model != "gpt-6.1-sol" || codexSel.Effort != "high" {
			t.Fatalf("revision-zero Code on Codex = %q/%q, want gpt-6.1-sol/high", codexSel.Model, codexSel.Effort)
		}
		claudeSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: config.AgentBackend{ID: "claude-main", Kind: config.AgentBackendClaudeCode},
		})
		if claudeSel.Err != nil {
			t.Fatalf("agentselect.Resolve(code, claude_code) error = %v", claudeSel.Err)
		}
		if claudeSel.Model != "" || claudeSel.Effort != "" {
			t.Fatalf("revision-zero Code on Claude Code = %q/%q, want empty model and effort", claudeSel.Model, claudeSel.Effort)
		}

		// Save an explicit Code edit on Default backend at revision zero; Code must apply on Claude Code while untouched Rework stays Codex-only.
		orgModelPath := hubfixture.OrganizationBase(defaultHub.Primary) + "/model-selection"
		var orgCurrent projectsettings.ModelSelection
		orgGetRes := defaultHub.Request(t, defaultOwner, http.MethodGet, orgModelPath, nil)
		hubfixture.RequireStatus(t, orgGetRes, http.StatusOK)
		hubfixture.Decode(t, orgGetRes, &orgCurrent)

		draft := orgCurrent.Effective
		draft.Stages = maps.Clone(orgCurrent.Effective.Stages)
		draft.Stages["code"] = config.ModelSelectionStage{
			Backend: new(""),
			Model:   new("claude-sonnet-4-6"),
			Effort:  new("medium"),
		}
		orgPutRes := defaultHub.Request(t, defaultOwner, http.MethodPut, orgModelPath, orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "revision-zero-edit-code-claude"},
			ExpectedRevision: orgCurrent.Revision,
			Selection:        &draft,
		})
		hubfixture.RequireStatus(t, orgPutRes, http.StatusOK)

		var afterDelivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		afterRes := defaultHub.Request(t, defaultOwner, http.MethodGet, defaultHub.Base, nil)
		hubfixture.RequireStatus(t, afterRes, http.StatusOK)
		hubfixture.Decode(t, afterRes, &afterDelivered)

		afterResolved := loadRunnerWorkflow(t, afterDelivered.ModelSelection)
		editedClaudeCodeSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        afterResolved.Config,
			BackendConfig: config.AgentBackend{ID: "claude-main", Kind: config.AgentBackendClaudeCode},
		})
		if editedClaudeCodeSel.Err != nil {
			t.Fatalf("after revision-zero edit agentselect.Resolve(code, claude_code) error = %v", editedClaudeCodeSel.Err)
		}
		if editedClaudeCodeSel.Model != "claude-sonnet-4-6" || editedClaudeCodeSel.Effort != "medium" {
			t.Fatalf("after revision-zero edit Code on Claude Code = %q/%q, want claude-sonnet-4-6/medium", editedClaudeCodeSel.Model, editedClaudeCodeSel.Effort)
		}

		untouchedCodexReworkSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "rework",
			Config:        afterResolved.Config,
			BackendConfig: config.AgentBackend{ID: "codex-main", Kind: config.AgentBackendCodex},
		})
		if untouchedCodexReworkSel.Err != nil {
			t.Fatalf("after revision-zero edit agentselect.Resolve(rework, codex) error = %v", untouchedCodexReworkSel.Err)
		}
		if untouchedCodexReworkSel.Model != "gpt-6.1-sol" || untouchedCodexReworkSel.Effort != "high" {
			t.Fatalf("after revision-zero edit Rework on Codex = %q/%q, want gpt-6.1-sol/high", untouchedCodexReworkSel.Model, untouchedCodexReworkSel.Effort)
		}

		untouchedClaudeReworkSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "rework",
			Config:        afterResolved.Config,
			BackendConfig: config.AgentBackend{ID: "claude-main", Kind: config.AgentBackendClaudeCode},
		})
		if untouchedClaudeReworkSel.Err != nil {
			t.Fatalf("after revision-zero edit agentselect.Resolve(rework, claude_code) error = %v", untouchedClaudeReworkSel.Err)
		}
		if untouchedClaudeReworkSel.Model != "" || untouchedClaudeReworkSel.Effort != "" {
			t.Fatalf("after revision-zero edit Rework on Claude Code = %q/%q, want empty model and effort", untouchedClaudeReworkSel.Model, untouchedClaudeReworkSel.Effort)
		}
	})

	t.Run("saved legacy review stage with explicit level and inherited backend retains level model on codex", func(t *testing.T) {
		reviewLevelHub := hubfixture.NewHostedSecurity(t)
		reviewLevelOwner := reviewLevelHub.User(t, "owner", "owner", "owner@example.test", "", "")
		reviewLevelContent := eventstore.NewContent(reviewLevelHub.Config.RunDetails)
		receipt, err := reviewLevelContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: reviewLevelHub.Primary}, []byte(`{"stages":{"review":{"level":"very_complex"}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(review explicit level) error = %v", err)
		}
		if err := reviewLevelHub.Repository.WriteTenant(t.Context(), reviewLevelHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.ProjectRecord(t.Context(), reviewLevelHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = receipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = receipt.PayloadSHA256
			rec.Settings.ModelBytes = receipt.PayloadBytes
			rec.Settings.ModelContentBytes = receipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed project review explicit level override: %v", err)
		}

		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := reviewLevelHub.Request(t, reviewLevelOwner, http.MethodGet, reviewLevelHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		codexSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "review",
			Config:        resolved.Config,
			BackendConfig: config.AgentBackend{ID: "codex-main", Kind: config.AgentBackendCodex},
		})
		if codexSel.Err != nil {
			t.Fatalf("agentselect.Resolve(review, codex) error = %v", codexSel.Err)
		}
		if codexSel.Model != "gpt-6-astra" || codexSel.Effort != "medium" {
			t.Fatalf("saved legacy review level on Codex = %q/%q, want gpt-6-astra/medium", codexSel.Model, codexSel.Effort)
		}
		claudeSel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "review",
			Config:        resolved.Config,
			BackendConfig: config.AgentBackend{ID: "claude-main", Kind: config.AgentBackendClaudeCode},
		})
		if claudeSel.Err != nil {
			t.Fatalf("agentselect.Resolve(review, claude_code) error = %v", claudeSel.Err)
		}
		if claudeSel.Model != "" || claudeSel.Effort != "" {
			t.Fatalf("saved legacy review level on Claude Code = %q/%q, want empty model and effort", claudeSel.Model, claudeSel.Effort)
		}
	})

	t.Run("saving only org plan preserves legacy project custom level code model and effort", func(t *testing.T) {
		for _, tc := range []struct {
			name             string
			orgLegacyRaw     []byte
			projectLegacyRaw []byte
			wantCodeModel    string
			wantCodeEffort   string
		}{
			{
				name:             "literal model in custom level",
				orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","levels":{"build":{"model":"gpt-6.2-sol","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"issue_complexity":true}}}`),
				projectLegacyRaw: []byte(`{"stages":{"code":{"level":"build"}}}`),
				wantCodeModel:    "gpt-6.2-sol",
				wantCodeEffort:   "medium",
			},
			{
				name:             "normal alias in custom level with project normal_model override",
				orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","levels":{"build":{"model":"normal","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"issue_complexity":true}}}`),
				projectLegacyRaw: []byte(`{"normal_model":"gpt-6.2-sol","stages":{"code":{"level":"build"}}}`),
				wantCodeModel:    "gpt-6.2-sol",
				wantCodeEffort:   "medium",
			},
			{
				name:             "direct normal alias on org code stage with project normal_model override",
				orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","stages":{"plan":{"model":"complex","effort":"low"},"code":{"model":"normal","effort":"medium"}}}`),
				projectLegacyRaw: []byte(`{"normal_model":"gpt-6.2-sol"}`),
				wantCodeModel:    "gpt-6.2-sol",
				wantCodeEffort:   "medium",
			},
			{
				name:             "org stage level very_complex inherited by project with normal_model override",
				orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"},"very_complex":{"model":"complex","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"level":"very_complex"}}}`),
				projectLegacyRaw: []byte(`{"normal_model":"gpt-6.2-sol"}`),
				wantCodeModel:    "gpt-6-astra",
				wantCodeEffort:   "medium",
			},
			{
				name:             "org stage level very_complex with explicit model and effort preserved for project clearing code fields",
				orgLegacyRaw:     []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"},"very_complex":{"model":"complex","effort":"medium"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"level":"very_complex","model":"gpt-6.2-sol","effort":"high"}}}`),
				projectLegacyRaw: []byte(`{"stages":{"code":{"model":"","effort":""}}}`),
				wantCodeModel:    "gpt-6-astra",
				wantCodeEffort:   "medium",
			},
			{
				name:             "revision zero org with seeded defaults preserves project normal_model override",
				projectLegacyRaw: []byte(`{"normal_model":"gpt-6.2-sol"}`),
				wantCodeModel:    "gpt-6.2-sol",
				wantCodeEffort:   "high",
			},
			{
				name:             "saved org with only backend_kinds preserves project normal_model override",
				orgLegacyRaw:     []byte(`{"backend_kinds":["codex"]}`),
				projectLegacyRaw: []byte(`{"normal_model":"gpt-6.2-sol"}`),
				wantCodeModel:    "gpt-6.2-sol",
				wantCodeEffort:   "high",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				customLevelHub := hubfixture.NewHostedSecurity(t)
				customLevelOwner := customLevelHub.User(t, "owner", "owner", "owner@example.test", "", "")
				customLevelContent := eventstore.NewContent(customLevelHub.Config.RunDetails)
				var orgReceipt eventstore.Receipt
				if len(tc.orgLegacyRaw) > 0 {
					var err error
					orgReceipt, err = customLevelContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: customLevelHub.Primary}, tc.orgLegacyRaw)
					if err != nil {
						t.Fatalf("PrepareReceipt(legacy org custom level) error = %v", err)
					}
				}
				projectReceipt, err := customLevelContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: customLevelHub.Primary}, tc.projectLegacyRaw)
				if err != nil {
					t.Fatalf("PrepareReceipt(legacy project custom level) error = %v", err)
				}
				if err := customLevelHub.Repository.WriteTenant(t.Context(), customLevelHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
					if len(tc.orgLegacyRaw) > 0 {
						row := policystore.OrganizationModels{
							OrganizationID: customLevelHub.Primary,
							Revision:       1,
							Payload:        eventstore.Reference(orgReceipt.PayloadObjectKey, orgReceipt.PayloadSHA256, orgReceipt.PayloadBytes, orgReceipt.PayloadContentBytes),
						}
						if err := w.SetOrganizationModels(t.Context(), row, 0); err != nil {
							return err
						}
					}
					rec, err := w.ProjectRecord(t.Context(), customLevelHub.Project)
					if err != nil {
						return err
					}
					rec.Settings.ModelKey = projectReceipt.PayloadObjectKey
					rec.Settings.ModelSHA256 = projectReceipt.PayloadSHA256
					rec.Settings.ModelBytes = projectReceipt.PayloadBytes
					rec.Settings.ModelContentBytes = projectReceipt.PayloadContentBytes
					return w.UpdateProjectModel(t.Context(), rec.Settings)
				}); err != nil {
					t.Fatalf("seed legacy org and project custom level: %v", err)
				}

				projectModelPath := customLevelHub.Base + "/model-selection"
				orgModelPath := hubfixture.OrganizationBase(customLevelHub.Primary) + "/model-selection"

				readProjectModels := func(label string) projectsettings.ModelSelection {
					t.Helper()
					var got projectsettings.ModelSelection
					res := customLevelHub.Request(t, customLevelOwner, http.MethodGet, projectModelPath, nil)
					hubfixture.RequireStatus(t, res, http.StatusOK)
					hubfixture.Decode(t, res, &got)
					if got.Effective.Stages["code"].Model == nil || *got.Effective.Stages["code"].Model != tc.wantCodeModel ||
						got.Effective.Stages["code"].Effort == nil || *got.Effective.Stages["code"].Effort != tc.wantCodeEffort {
						t.Fatalf("%s: effective code = %+v, want %s/%s", label, got.Effective.Stages["code"], tc.wantCodeModel, tc.wantCodeEffort)
					}
					return got
				}

				before := readProjectModels("before org plan edit")
				if before.Effective.Stages["plan"].Model == nil || *before.Effective.Stages["plan"].Model != "gpt-6-astra" {
					t.Fatalf("before org plan edit: effective plan = %+v, want gpt-6-astra", before.Effective.Stages["plan"])
				}

				var orgCurrent projectsettings.ModelSelection
				orgGetRes := customLevelHub.Request(t, customLevelOwner, http.MethodGet, orgModelPath, nil)
				hubfixture.RequireStatus(t, orgGetRes, http.StatusOK)
				hubfixture.Decode(t, orgGetRes, &orgCurrent)
				if len(tc.orgLegacyRaw) == 0 && orgCurrent.Revision != 0 {
					t.Fatalf("expected revision 0 organization before first save, got %d", orgCurrent.Revision)
				}

				draft := orgCurrent.Effective
				draft.Stages = maps.Clone(orgCurrent.Effective.Stages)
				draft.Stages["plan"] = config.ModelSelectionStage{
					Backend: new(""),
					Model:   new("claude-sonnet-4-6"),
					Effort:  new("low"),
				}
				orgPutRes := customLevelHub.Request(t, customLevelOwner, http.MethodPut, orgModelPath, orgsettings.ModelRequest{
					Mutation:         tracker.Mutation{IdempotencyKey: "custom-level-edit-plan-only"},
					ExpectedRevision: orgCurrent.Revision,
					Selection:        &draft,
				})
				hubfixture.RequireStatus(t, orgPutRes, http.StatusOK)
				var orgUpdated projectsettings.ModelSelection
				hubfixture.Decode(t, orgPutRes, &orgUpdated)

				afterFirst := readProjectModels("after first org plan edit")
				if afterFirst.Effective.Stages["plan"].Model == nil || *afterFirst.Effective.Stages["plan"].Model != "claude-sonnet-4-6" {
					t.Fatalf("after first org plan edit: effective plan = %+v, want claude-sonnet-4-6", afterFirst.Effective.Stages["plan"])
				}

				secondDraft := orgUpdated.Effective
				secondDraft.Stages = maps.Clone(orgUpdated.Effective.Stages)
				secondDraft.Stages["review"] = config.ModelSelectionStage{
					Backend: new(""),
					Effort:  new("medium"),
				}
				secondPutRes := customLevelHub.Request(t, customLevelOwner, http.MethodPut, orgModelPath, orgsettings.ModelRequest{
					Mutation:         tracker.Mutation{IdempotencyKey: "custom-level-second-org-edit"},
					ExpectedRevision: orgUpdated.Revision,
					Selection:        &secondDraft,
				})
				hubfixture.RequireStatus(t, secondPutRes, http.StatusOK)

				readProjectModels("after second org edit")
			})
		}
	})

	t.Run("stored configured backend id agy-review survives org and project plan edits and project override removal while rejecting new unknown ids", func(t *testing.T) {
		backendHub := hubfixture.NewHostedSecurity(t)
		backendOwner := backendHub.User(t, "owner", "owner", "owner@example.test", "", "")
		backendContent := eventstore.NewContent(backendHub.Config.RunDetails)
		orgLegacyRaw := []byte(`{"enabled":true,"normal_model":"gpt-6.1-sol","complex_model":"gpt-6-astra","default_level":"normal","levels":{"normal":{"model":"normal","effort":"high"}},"stages":{"plan":{"model":"complex","effort":"low"},"code":{"issue_complexity":false},"review":{"backend":"agy-review","model":"gemini-4-neon-medium"}}}`)
		projectOverrideRaw := []byte(`{"stages":{"code":{"model":"gpt-6.2-sol","effort":"medium"}}}`)
		orgReceipt, err := backendContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: backendHub.Primary}, orgLegacyRaw)
		if err != nil {
			t.Fatalf("PrepareReceipt(legacy org agy-review) error = %v", err)
		}
		projectReceipt, err := backendContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: backendHub.Primary}, projectOverrideRaw)
		if err != nil {
			t.Fatalf("PrepareReceipt(project override) error = %v", err)
		}
		if err := backendHub.Repository.WriteTenant(t.Context(), backendHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			row := policystore.OrganizationModels{
				OrganizationID: backendHub.Primary,
				Revision:       1,
				Payload:        eventstore.Reference(orgReceipt.PayloadObjectKey, orgReceipt.PayloadSHA256, orgReceipt.PayloadBytes, orgReceipt.PayloadContentBytes),
			}
			if err := w.SetOrganizationModels(t.Context(), row, 0); err != nil {
				return err
			}
			rec, err := w.ProjectRecord(t.Context(), backendHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = projectReceipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = projectReceipt.PayloadSHA256
			rec.Settings.ModelBytes = projectReceipt.PayloadBytes
			rec.Settings.ModelContentBytes = projectReceipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed org agy-review and project override: %v", err)
		}

		orgModelPath := hubfixture.OrganizationBase(backendHub.Primary) + "/model-selection"
		projectModelPath := backendHub.Base + "/model-selection"

		assertReviewRoute := func(label string, sel config.ModelSelection) {
			t.Helper()
			review := sel.Stages["review"]
			if review.Backend == nil || *review.Backend != "agy-review" || review.Model == nil || *review.Model != "gemini-4-neon-medium" {
				t.Fatalf("%s: effective review = %+v, want backend=agy-review model=gemini-4-neon-medium", label, review)
			}
		}

		var orgGot projectsettings.ModelSelection
		res := backendHub.Request(t, backendOwner, http.MethodGet, orgModelPath, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &orgGot)
		assertReviewRoute("org GET", orgGot.Effective)

		var projGot projectsettings.ModelSelection
		res = backendHub.Request(t, backendOwner, http.MethodGet, projectModelPath, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &projGot)
		assertReviewRoute("project GET", projGot.Effective)

		orgDraft := orgGot.Effective
		orgDraft.Stages = maps.Clone(orgGot.Effective.Stages)
		orgDraft.Stages["plan"] = config.ModelSelectionStage{
			Backend: new(""),
			Model:   new("claude-sonnet-4-6"),
			Effort:  new("low"),
		}
		res = backendHub.Request(t, backendOwner, http.MethodPut, orgModelPath, orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "agy-review-org-plan-only"},
			ExpectedRevision: orgGot.Revision,
			Selection:        &orgDraft,
		})
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &orgGot)
		assertReviewRoute("org Plan-only PUT", orgGot.Effective)
		if orgGot.Effective.Stages["plan"].Model == nil || *orgGot.Effective.Stages["plan"].Model != "claude-sonnet-4-6" {
			t.Fatalf("org Plan-only PUT: effective plan = %+v, want claude-sonnet-4-6", orgGot.Effective.Stages["plan"])
		}

		projDraft := config.ModelSelection{
			Enabled: new(true),
			Stages: map[string]config.ModelSelectionStage{
				"plan": {Model: new("gpt-6-astra"), Effort: new("medium")},
			},
		}
		res = backendHub.Request(t, backendOwner, http.MethodPut, projectModelPath, orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "agy-review-project-plan-only"},
			ExpectedRevision: projGot.Revision,
			Selection:        &projDraft,
		})
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &projGot)
		assertReviewRoute("project Plan-only PUT", projGot.Effective)
		if projGot.Effective.Stages["plan"].Model == nil || *projGot.Effective.Stages["plan"].Model != "gpt-6-astra" || projGot.Effective.Stages["plan"].Effort == nil || *projGot.Effective.Stages["plan"].Effort != "medium" {
			t.Fatalf("project Plan-only PUT: effective plan = %+v, want gpt-6-astra/medium", projGot.Effective.Stages["plan"])
		}

		projFullDraft := projGot.Effective
		projFullDraft.Stages = maps.Clone(projGot.Effective.Stages)
		projFullDraft.Stages["plan"] = config.ModelSelectionStage{
			Backend: new(""),
			Model:   new("claude-sonnet-4-6"),
			Effort:  new("low"),
		}
		res = backendHub.Request(t, backendOwner, http.MethodPut, projectModelPath, orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "agy-review-project-full-table-plan-only"},
			ExpectedRevision: projGot.Revision,
			Selection:        &projFullDraft,
		})
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &projGot)
		assertReviewRoute("project full-table Plan-only PUT", projGot.Effective)

		res = backendHub.Request(t, backendOwner, http.MethodPut, projectModelPath, orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "agy-review-project-remove-override"},
			ExpectedRevision: projGot.Revision,
			Selection:        nil,
		})
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &projGot)
		if projGot.Selection != nil {
			t.Fatalf("project override removal: selection = %+v, want nil", projGot.Selection)
		}
		assertReviewRoute("project override removal", projGot.Effective)

		badOrgUnknown := orgGot.Effective
		badOrgUnknown.Stages = maps.Clone(orgGot.Effective.Stages)
		badOrgUnknown.Stages["review"] = config.ModelSelectionStage{Backend: new("bogus-backend"), Model: new("gemini-4-neon-medium")}
		res = backendHub.Request(t, backendOwner, http.MethodPut, orgModelPath, orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "agy-review-org-reject-unknown"},
			ExpectedRevision: orgGot.Revision,
			Selection:        &badOrgUnknown,
		})
		hubfixture.RequireStatus(t, res, http.StatusUnprocessableEntity)

		badOrgMoved := orgGot.Effective
		badOrgMoved.Stages = maps.Clone(orgGot.Effective.Stages)
		badOrgMoved.Stages["plan"] = config.ModelSelectionStage{Backend: new("agy-review"), Model: new("gemini-4-neon-medium")}
		res = backendHub.Request(t, backendOwner, http.MethodPut, orgModelPath, orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "agy-review-org-reject-moved"},
			ExpectedRevision: orgGot.Revision,
			Selection:        &badOrgMoved,
		})
		hubfixture.RequireStatus(t, res, http.StatusUnprocessableEntity)

		badProjUnknown := config.ModelSelection{
			Enabled: new(true),
			Stages: map[string]config.ModelSelectionStage{
				"review": {Backend: new("bogus-backend"), Model: new("gemini-4-neon-medium")},
			},
		}
		res = backendHub.Request(t, backendOwner, http.MethodPut, projectModelPath, orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "agy-review-project-reject-unknown"},
			ExpectedRevision: projGot.Revision,
			Selection:        &badProjUnknown,
		})
		hubfixture.RequireStatus(t, res, http.StatusUnprocessableEntity)

		badProjMoved := config.ModelSelection{
			Enabled: new(true),
			Stages: map[string]config.ModelSelectionStage{
				"plan": {Backend: new("agy-review"), Model: new("gemini-4-neon-medium")},
			},
		}
		res = backendHub.Request(t, backendOwner, http.MethodPut, projectModelPath, orgsettings.ModelRequest{
			Mutation:         tracker.Mutation{IdempotencyKey: "agy-review-project-reject-moved"},
			ExpectedRevision: projGot.Revision,
			Selection:        &badProjMoved,
		})
		hubfixture.RequireStatus(t, res, http.StatusUnprocessableEntity)

		var orgAfterReject projectsettings.ModelSelection
		res = backendHub.Request(t, backendOwner, http.MethodGet, orgModelPath, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &orgAfterReject)
		if orgAfterReject.Revision != orgGot.Revision {
			t.Fatalf("rejected org mutations changed revision: got %d, want %d", orgAfterReject.Revision, orgGot.Revision)
		}
		assertReviewRoute("org GET after rejected writes", orgAfterReject.Effective)

		var projAfterReject projectsettings.ModelSelection
		res = backendHub.Request(t, backendOwner, http.MethodGet, projectModelPath, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &projAfterReject)
		if projAfterReject.Revision != projGot.Revision {
			t.Fatalf("rejected project mutations changed revision: got %d, want %d", projAfterReject.Revision, projGot.Revision)
		}
		assertReviewRoute("project GET after rejected writes", projAfterReject.Effective)
	})

	for _, tc := range []struct {
		name         string
		seedCodeRow  bool
		assertStages []string
	}{
		{
			name:         "pre-upgrade project page with level rows and zero stage rows loads through runner and retains sol at high",
			seedCodeRow:  false,
			assertStages: []string{"code", "plan", "validator"},
		},
		{
			name:         "pre-upgrade project page with level rows and single code stage row loads through runner and retains sol at high for plan and validator",
			seedCodeRow:  true,
			assertStages: []string{"code", "plan", "validator"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pageHub := hubfixture.NewHostedSecurity(t)
			pageOwner := pageHub.User(t, "owner", "owner", "owner@example.test", "", "")
			pageContent := eventstore.NewContent(pageHub.Config.RunDetails)
			receipt, err := pageContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: pageHub.Primary}, []byte(`{"default_level":"normal","stages":{}}`))
			if err != nil {
				t.Fatalf("PrepareReceipt(empty-stages project) error = %v", err)
			}
			var updatedRec struct {
				revision       int64
				modelRevision  int64
				orgRevision    int64
				workflowSHA256 string
				modelSHA256    string
				policyID       string
			}
			if err := pageHub.Repository.WriteTenant(t.Context(), pageHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
				rec, err := w.ProjectRecord(t.Context(), pageHub.Project)
				if err != nil {
					return err
				}
				rec.Settings.ModelKey = receipt.PayloadObjectKey
				rec.Settings.ModelSHA256 = receipt.PayloadSHA256
				rec.Settings.ModelBytes = receipt.PayloadBytes
				rec.Settings.ModelContentBytes = receipt.PayloadContentBytes
				if err := w.UpdateProjectModel(t.Context(), rec.Settings); err != nil {
					return err
				}
				rec, err = w.ProjectRecord(t.Context(), pageHub.Project)
				if err != nil {
					return err
				}
				orgModels, err := w.OrganizationModels(t.Context())
				if err != nil {
					return err
				}
				if policy, err := w.ProjectPolicy(t.Context(), pageHub.Project); err == nil {
					updatedRec.policyID = policy.PolicyID
				}
				updatedRec.revision = int64(rec.Settings.Revision)
				updatedRec.modelRevision = int64(rec.Settings.ModelRevision)
				updatedRec.orgRevision = int64(orgModels.Revision)
				updatedRec.workflowSHA256 = rec.Settings.WorkflowSHA256
				updatedRec.modelSHA256 = rec.Settings.ModelSHA256
				return nil
			}); err != nil {
				t.Fatalf("seed project empty-stages override: %v", err)
			}
			if _, err := pageHub.Admin.ExecContext(t.Context(), `INSERT INTO project_page_read_model(organization_id,project_id,revision,source_generation,organization_revision,workflow_sha256,model_sha256,source_at,body,policy_id,reporter_bug,reporter_change_request)
 VALUES($1,$2,$3,$4,$5,$6,$7,now(),'pre-upgrade-page-body',$8,'{}','{}')`,
				string(pageHub.Primary), string(pageHub.Project), updatedRec.revision, updatedRec.modelRevision, updatedRec.orgRevision, updatedRec.workflowSHA256, updatedRec.modelSHA256, updatedRec.policyID); err != nil {
				t.Fatalf("seed pre-upgrade project_page_read_model: %v", err)
			}
			if _, err := pageHub.Admin.ExecContext(t.Context(), `INSERT INTO project_model_page_parts(organization_id,project_id,ordinal,kind,name,parent,edge,enabled,normal_model,complex_model,default_level,levels_present,stages_present,rules_present,disabled)
 VALUES($1,$2,0,'model','',0,'',true,'gpt-6.1-sol','gpt-6-astra','normal',true,true,false,false)`,
				string(pageHub.Primary), string(pageHub.Project)); err != nil {
				t.Fatalf("seed pre-upgrade project_model_page_parts model row: %v", err)
			}
			if _, err := pageHub.Admin.ExecContext(t.Context(), `INSERT INTO project_model_page_parts(organization_id,project_id,ordinal,kind,name,parent,edge,model,effort,levels_present,stages_present,rules_present,disabled)
 VALUES($1,$2,1,'level','normal',0,'','normal','high',false,false,false,false)`,
				string(pageHub.Primary), string(pageHub.Project)); err != nil {
				t.Fatalf("seed pre-upgrade project_model_page_parts level row: %v", err)
			}
			if _, err := pageHub.Admin.ExecContext(t.Context(), `INSERT INTO project_model_page_parts(organization_id,project_id,ordinal,kind,name,parent,edge,model,levels_present,stages_present,rules_present,disabled)
 VALUES($1,$2,2,'source','enabled',0,'','default',false,false,false,false)`,
				string(pageHub.Primary), string(pageHub.Project)); err != nil {
				t.Fatalf("seed pre-upgrade project_model_page_parts source row: %v", err)
			}
			if tc.seedCodeRow {
				if _, err := pageHub.Admin.ExecContext(t.Context(), `INSERT INTO project_model_page_parts(organization_id,project_id,ordinal,kind,name,parent,edge,issue_complexity,levels_present,stages_present,rules_present,disabled)
 VALUES($1,$2,3,'stage','code',0,'',true,false,false,false,false)`,
					string(pageHub.Primary), string(pageHub.Project)); err != nil {
					t.Fatalf("seed pre-upgrade project_model_page_parts stage row: %v", err)
				}
			}

			var delivered struct {
				WorkflowMarkdown string                `json:"workflow_markdown"`
				ModelSelection   config.ModelSelection `json:"model_selection"`
			}
			res := pageHub.Request(t, pageOwner, http.MethodGet, pageHub.Base, nil)
			hubfixture.RequireStatus(t, res, http.StatusOK)
			hubfixture.Decode(t, res, &delivered)
			if delivered.WorkflowMarkdown != "pre-upgrade-page-body" {
				t.Fatalf("workflow_markdown = %q, want pre-upgrade project page body", delivered.WorkflowMarkdown)
			}

			resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
			for _, role := range tc.assertStages {
				sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          role,
					Config:        resolved.Config,
					BackendConfig: resolved.Config.Agents.Backends[0],
				})
				if sel.Err != nil {
					t.Fatalf("agentselect.Resolve(%s) error = %v", role, sel.Err)
				}
				if sel.Model != "gpt-6.1-sol" || sel.Effort != "high" {
					t.Fatalf("pre-upgrade project page %s selection = %q/%q, want gpt-6.1-sol/high", role, sel.Model, sel.Effort)
				}
			}
		})
	}

	t.Run("org empty stages with project very_complex default_level loads through runner and resolves code to astra at medium", func(t *testing.T) {
		splitHub := hubfixture.NewHostedSecurity(t)
		splitOwner := splitHub.User(t, "owner", "owner", "owner@example.test", "", "")
		splitContent := eventstore.NewContent(splitHub.Config.RunDetails)
		orgEmptyReceipt, err := splitContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: splitHub.Primary}, []byte(`{"stages":{}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(org empty stages) error = %v", err)
		}
		projectLevelReceipt, err := splitContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: splitHub.Primary}, []byte(`{"default_level":"very_complex"}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(project very_complex) error = %v", err)
		}
		if err := splitHub.Repository.WriteTenant(t.Context(), splitHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
				OrganizationID: splitHub.Primary,
				Revision:       1,
				Payload:        eventstore.Reference(orgEmptyReceipt.PayloadObjectKey, orgEmptyReceipt.PayloadSHA256, orgEmptyReceipt.PayloadBytes, orgEmptyReceipt.PayloadContentBytes),
			}, 0); err != nil {
				return err
			}
			rec, err := w.ProjectRecord(t.Context(), splitHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = projectLevelReceipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = projectLevelReceipt.PayloadSHA256
			rec.Settings.ModelBytes = projectLevelReceipt.PayloadBytes
			rec.Settings.ModelContentBytes = projectLevelReceipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed split org empty stages and project default_level: %v", err)
		}
		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := splitHub.Request(t, splitOwner, http.MethodGet, splitHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: resolved.Config.Agents.Backends[0],
		})
		if sel.Err != nil {
			t.Fatalf("agentselect.Resolve(code) error = %v", sel.Err)
		}
		if sel.Model != "gpt-6-astra" || sel.Effort != "medium" {
			t.Fatalf("split org/project Code selection = %q/%q, want gpt-6-astra/medium", sel.Model, sel.Effort)
		}
	})

	t.Run("project re-enabling disabled legacy org with empty stages loads through runner and resolves code to sol at high", func(t *testing.T) {
		reenableHub := hubfixture.NewHostedSecurity(t)
		reenableOwner := reenableHub.User(t, "owner", "owner", "owner@example.test", "", "")
		reenableContent := eventstore.NewContent(reenableHub.Config.RunDetails)
		orgDisabledReceipt, err := reenableContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: reenableHub.Primary}, []byte(`{"enabled":false,"default_level":"normal","stages":{}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(org disabled empty stages) error = %v", err)
		}
		projectEnableReceipt, err := reenableContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: reenableHub.Primary}, []byte(`{"enabled":true}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(project enabled) error = %v", err)
		}
		if err := reenableHub.Repository.WriteTenant(t.Context(), reenableHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
				OrganizationID: reenableHub.Primary,
				Revision:       1,
				Payload:        eventstore.Reference(orgDisabledReceipt.PayloadObjectKey, orgDisabledReceipt.PayloadSHA256, orgDisabledReceipt.PayloadBytes, orgDisabledReceipt.PayloadContentBytes),
			}, 0); err != nil {
				return err
			}
			rec, err := w.ProjectRecord(t.Context(), reenableHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = projectEnableReceipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = projectEnableReceipt.PayloadSHA256
			rec.Settings.ModelBytes = projectEnableReceipt.PayloadBytes
			rec.Settings.ModelContentBytes = projectEnableReceipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed disabled org empty stages and re-enabled project: %v", err)
		}
		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := reenableHub.Request(t, reenableOwner, http.MethodGet, reenableHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: resolved.Config.Agents.Backends[0],
		})
		if sel.Err != nil {
			t.Fatalf("agentselect.Resolve(code) error = %v", sel.Err)
		}
		if sel.Model != "gpt-6.1-sol" || sel.Effort != "high" {
			t.Fatalf("re-enabled project Code selection = %q/%q, want gpt-6.1-sol/high", sel.Model, sel.Effort)
		}
	})

	t.Run("project review backend-only override against org defaults preserves inherited normal model and effort", func(t *testing.T) {
		reviewHub := hubfixture.NewHostedSecurity(t)
		reviewOwner := reviewHub.User(t, "owner", "owner", "owner@example.test", "", "")
		reviewContent := eventstore.NewContent(reviewHub.Config.RunDetails)
		receipt, err := reviewContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: reviewHub.Primary}, []byte(`{"stages":{"review":{"backend":"codex"}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(review backend-only project) error = %v", err)
		}
		if err := reviewHub.Repository.WriteTenant(t.Context(), reviewHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.ProjectRecord(t.Context(), reviewHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = receipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = receipt.PayloadSHA256
			rec.Settings.ModelBytes = receipt.PayloadBytes
			rec.Settings.ModelContentBytes = receipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed project review backend-only override: %v", err)
		}
		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := reviewHub.Request(t, reviewOwner, http.MethodGet, reviewHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		codexBackend := resolved.Config.Agents.Backends[0]
		routeSel, _, selectedBackend, err := agentselect.SelectBackendForRole(agentselect.BackendSet[string]{
			Backends:       map[string]string{codexBackend.ID: "codex"},
			BackendConfigs: map[string]config.AgentBackend{codexBackend.ID: codexBackend},
			BackendOrder:   []string{codexBackend.ID},
			ModelSelection: resolved.Config.EffectiveModelSelection(),
		}, connector.Issue{}, selector.Context{}, "review")
		if err != nil {
			t.Fatalf("agentselect.SelectBackendForRole(review) error = %v", err)
		}
		if selectedBackend.Kind != config.AgentBackendCodex || routeSel.BackendID != codexBackend.ID {
			t.Fatalf("resolved review backend = %q (%q), want codex (%q)", selectedBackend.Kind, routeSel.BackendID, codexBackend.ID)
		}
		sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "review",
			Config:        resolved.Config,
			BackendConfig: selectedBackend,
		})
		if sel.Err != nil {
			t.Fatalf("agentselect.Resolve(review) error = %v", sel.Err)
		}
		if sel.Model != "gpt-6.1-sol" || sel.Effort != "high" {
			t.Fatalf("resolved Review selection = %q/%q, want gpt-6.1-sol/high", sel.Model, sel.Effort)
		}
	})

	t.Run("project explicit empty legacy effort clamps xhigh to level ceiling", func(t *testing.T) {
		defaultHub := hubfixture.NewHostedSecurity(t)
		defaultOwner := defaultHub.User(t, "owner", "owner", "owner@example.test", "", "")
		defaultContent := eventstore.NewContent(defaultHub.Config.RunDetails)
		receipt, err := defaultContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: defaultHub.Primary}, []byte(`{"stages":{"code":{"level":"normal","effort":""}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(empty-effort project) error = %v", err)
		}
		if err := defaultHub.Repository.WriteTenant(t.Context(), defaultHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.ProjectRecord(t.Context(), defaultHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = receipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = receipt.PayloadSHA256
			rec.Settings.ModelBytes = receipt.PayloadBytes
			rec.Settings.ModelContentBytes = receipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed project empty-effort override: %v", err)
		}
		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := defaultHub.Request(t, defaultOwner, http.MethodGet, defaultHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			SelectionRequest: agentselect.SelectionRequest{
				Issue: connector.Issue{
					Description: "```detent-agent\nschema: 1\neffort: xhigh\n```",
				},
			},
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: resolved.Config.Agents.Backends[0],
		})
		if sel.Err != nil {
			t.Fatalf("agentselect.Resolve(code, xhigh) error = %v", sel.Err)
		}
		if sel.Model != "gpt-6.1-sol" || sel.Effort != "high" || sel.Selection.EffortClampedFrom != "xhigh" {
			t.Fatalf("Codex Code selection = %q/%q (clampedFrom=%q), want gpt-6.1-sol/high (clampedFrom=xhigh)", sel.Model, sel.Effort, sel.Selection.EffortClampedFrom)
		}
	})

	t.Run("project explicit empty legacy level clears org stage level back to normal default", func(t *testing.T) {
		clearHub := hubfixture.NewHostedSecurity(t)
		clearOwner := clearHub.User(t, "owner", "owner", "owner@example.test", "", "")
		clearContent := eventstore.NewContent(clearHub.Config.RunDetails)
		orgLevelReceipt, err := clearContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: clearHub.Primary}, []byte(`{"stages":{"code":{"level":"very_complex"}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(org very_complex code level) error = %v", err)
		}
		projectClearReceipt, err := clearContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: clearHub.Primary}, []byte(`{"stages":{"code":{"level":""}}}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(project clear code level) error = %v", err)
		}
		if err := clearHub.Repository.WriteTenant(t.Context(), clearHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			if err := w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
				OrganizationID: clearHub.Primary,
				Revision:       1,
				Payload:        eventstore.Reference(orgLevelReceipt.PayloadObjectKey, orgLevelReceipt.PayloadSHA256, orgLevelReceipt.PayloadBytes, orgLevelReceipt.PayloadContentBytes),
			}, 0); err != nil {
				return err
			}
			rec, err := w.ProjectRecord(t.Context(), clearHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = projectClearReceipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = projectClearReceipt.PayloadSHA256
			rec.Settings.ModelBytes = projectClearReceipt.PayloadBytes
			rec.Settings.ModelContentBytes = projectClearReceipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed org very_complex code level and project clear level: %v", err)
		}
		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := clearHub.Request(t, clearOwner, http.MethodGet, clearHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: resolved.Config.Agents.Backends[0],
		})
		if sel.Err != nil {
			t.Fatalf("agentselect.Resolve(code) error = %v", sel.Err)
		}
		if sel.Model != "gpt-6.1-sol" || sel.Effort != "high" {
			t.Fatalf("cleared level Code selection = %q/%q, want gpt-6.1-sol/high", sel.Model, sel.Effort)
		}
	})

	t.Run("project explicit empty review model clears org review model", func(t *testing.T) {
		for _, tc := range []struct {
			name           string
			orgPayload     string
			projectPayload string
			wantModel      string
		}{
			{
				name:           "review model without backend",
				orgPayload:     `{"stages":{"review":{"model":"claude-fable-5-2"}}}`,
				projectPayload: `{"stages":{"review":{"model":""}}}`,
			},
			{
				name:           "review backend and model cleared together",
				orgPayload:     `{"stages":{"review":{"backend":"claude_code","model":"claude-fable-5-2"}}}`,
				projectPayload: `{"stages":{"review":{"backend":"","model":""}}}`,
			},
			{
				name:           "review backend-only clear drops synthesized org normal model",
				orgPayload:     `{"stages":{"review":{"backend":"codex","issue_complexity":false}}}`,
				projectPayload: `{"stages":{"review":{"backend":""}}}`,
			},
			{
				name:           "review backend-only clear preserves explicitly inherited org model",
				orgPayload:     `{"stages":{"review":{"backend":"codex","model":"claude-fable-5-2","issue_complexity":false}}}`,
				projectPayload: `{"stages":{"review":{"backend":""}}}`,
				wantModel:      "claude-fable-5-2",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reviewClearHub := hubfixture.NewHostedSecurity(t)
				reviewClearOwner := reviewClearHub.User(t, "owner", "owner", "owner@example.test", "", "")
				reviewClearContent := eventstore.NewContent(reviewClearHub.Config.RunDetails)
				orgReceipt, err := reviewClearContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: reviewClearHub.Primary}, []byte(tc.orgPayload))
				if err != nil {
					t.Fatalf("PrepareReceipt(org) error = %v", err)
				}
				projectReceipt, err := reviewClearContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: reviewClearHub.Primary}, []byte(tc.projectPayload))
				if err != nil {
					t.Fatalf("PrepareReceipt(project) error = %v", err)
				}
				if err := reviewClearHub.Repository.WriteTenant(t.Context(), reviewClearHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
					if err := w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
						OrganizationID: reviewClearHub.Primary,
						Revision:       1,
						Payload:        eventstore.Reference(orgReceipt.PayloadObjectKey, orgReceipt.PayloadSHA256, orgReceipt.PayloadBytes, orgReceipt.PayloadContentBytes),
					}, 0); err != nil {
						return err
					}
					rec, err := w.ProjectRecord(t.Context(), reviewClearHub.Project)
					if err != nil {
						return err
					}
					rec.Settings.ModelKey = projectReceipt.PayloadObjectKey
					rec.Settings.ModelSHA256 = projectReceipt.PayloadSHA256
					rec.Settings.ModelBytes = projectReceipt.PayloadBytes
					rec.Settings.ModelContentBytes = projectReceipt.PayloadContentBytes
					return w.UpdateProjectModel(t.Context(), rec.Settings)
				}); err != nil {
					t.Fatalf("seed org/project review clear: %v", err)
				}

				var got projectsettings.ModelSelection
				res := reviewClearHub.Request(t, reviewClearOwner, http.MethodGet, reviewClearHub.Base+"/model-selection", nil)
				hubfixture.RequireStatus(t, res, http.StatusOK)
				hubfixture.Decode(t, res, &got)
				gotModel := ""
				if got.Effective.Stages["review"].Model != nil {
					gotModel = *got.Effective.Stages["review"].Model
				}
				if gotModel != tc.wantModel {
					t.Fatalf("effective review model = %q, want %q", gotModel, tc.wantModel)
				}
				if got.Effective.Stages["review"].Backend != nil && *got.Effective.Stages["review"].Backend != "" {
					t.Fatalf("effective review backend = %q, want empty", *got.Effective.Stages["review"].Backend)
				}

				var delivered struct {
					ModelSelection config.ModelSelection `json:"model_selection"`
				}
				deliveredRes := reviewClearHub.Request(t, reviewClearOwner, http.MethodGet, reviewClearHub.Base, nil)
				hubfixture.RequireStatus(t, deliveredRes, http.StatusOK)
				hubfixture.Decode(t, deliveredRes, &delivered)

				resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
				runnerReview := resolved.Config.EffectiveModelSelection().Stages["review"]
				if runnerReview.Backend != nil && *runnerReview.Backend != "" {
					t.Fatalf("runner effective review backend = %q, want empty", *runnerReview.Backend)
				}
				runnerReviewModel := ""
				if runnerReview.Model != nil {
					runnerReviewModel = *runnerReview.Model
				}
				if runnerReviewModel != tc.wantModel {
					t.Fatalf("runner effective review model = %q, want %q", runnerReviewModel, tc.wantModel)
				}
				sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
					Role:          "review",
					Config:        resolved.Config,
					BackendConfig: resolved.Config.Agents.Backends[0],
				})
				if sel.Err != nil {
					t.Fatalf("agentselect.Resolve(review) error = %v", sel.Err)
				}
				if sel.Model != tc.wantModel {
					t.Fatalf("resolved Review model = %q, want %q", sel.Model, tc.wantModel)
				}
			})
		}
	})

	t.Run("partial legacy org stages retain custom normal model on omitted code stage", func(t *testing.T) {
		partialOrgPayload := []byte(`{
			"enabled": true,
			"normal_model": "gpt-6.2-custom",
			"default_level": "normal",
			"levels": {"normal": {"model": "normal", "effort": "high"}},
			"stages": {
				"plan": {"model": "complex", "effort": "low", "issue_complexity": false}
			}
		}`)
		partialReceipt, err := content.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: h.Primary}, partialOrgPayload)
		if err != nil {
			t.Fatalf("PrepareReceipt(partial org) error = %v", err)
		}
		if err := h.Repository.WriteTenant(t.Context(), h.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			return w.SetOrganizationModels(t.Context(), policystore.OrganizationModels{
				OrganizationID: h.Primary,
				Revision:       int64(orgGot.Revision) + 1,
				Payload:        eventstore.Reference(partialReceipt.PayloadObjectKey, partialReceipt.PayloadSHA256, partialReceipt.PayloadBytes, partialReceipt.PayloadContentBytes),
			}, int64(orgGot.Revision))
		}); err != nil {
			t.Fatalf("seed partial legacy org model selection: %v", err)
		}
		var partialGot projectsettings.ModelSelection
		res := h.Request(t, owner, http.MethodGet, orgPath, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &partialGot)
		if partialGot.Effective.Stages["code"].Model == nil || *partialGot.Effective.Stages["code"].Model != "gpt-6.2-custom" || partialGot.Effective.Stages["code"].Effort == nil || *partialGot.Effective.Stages["code"].Effort != "high" {
			t.Fatalf("partial legacy org omitted code stage = %+v, want gpt-6.2-custom/high", partialGot.Effective.Stages["code"])
		}
		if partialGot.Effective.Stages["plan"].Model == nil || *partialGot.Effective.Stages["plan"].Model != "gpt-6-astra" || partialGot.Effective.Stages["plan"].Effort == nil || *partialGot.Effective.Stages["plan"].Effort != "low" {
			t.Fatalf("partial legacy org plan stage = %+v, want gpt-6-astra/low", partialGot.Effective.Stages["plan"])
		}
		orgGot = partialGot
	})

	t.Run("current flat project write round-trips literal normal model ID", func(t *testing.T) {
		orgPutBody := orgsettings.ModelRequest{
			ExpectedRevision: orgGot.Revision,
			Selection: &config.ModelSelection{
				Enabled: new(true),
				Stages: map[string]config.ModelSelectionStage{
					"code": {Model: new("org-code-model"), Effort: new("high")},
				},
			},
		}
		orgPutBody.IdempotencyKey = "flat-org-code-model"
		hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPut, orgPath, orgPutBody), http.StatusOK)

		var currentProject projectsettings.ModelSelection
		hubfixture.Decode(t, h.Request(t, owner, http.MethodGet, projectPath, nil), &currentProject)
		projectPutBody := orgsettings.ModelRequest{
			ExpectedRevision: currentProject.Revision,
			Selection: &config.ModelSelection{
				Stages: map[string]config.ModelSelectionStage{
					"code": {Model: new("normal")},
				},
			},
		}
		projectPutBody.IdempotencyKey = "flat-project-literal-normal"
		hubfixture.RequireStatus(t, h.Request(t, owner, http.MethodPut, projectPath, projectPutBody), http.StatusOK)

		var afterGet projectsettings.ModelSelection
		getRes := h.Request(t, owner, http.MethodGet, projectPath, nil)
		hubfixture.RequireStatus(t, getRes, http.StatusOK)
		hubfixture.Decode(t, getRes, &afterGet)
		if afterGet.Selection == nil || afterGet.Selection.Stages["code"].Model == nil || *afterGet.Selection.Stages["code"].Model != "normal" {
			t.Fatalf("project flat selection code model = %+v, want literal normal", afterGet.Selection)
		}
		if afterGet.Effective.Stages["code"].Model == nil || *afterGet.Effective.Stages["code"].Model != "normal" {
			t.Fatalf("project flat effective code model = %+v, want literal normal", afterGet.Effective.Stages["code"])
		}
	})

	t.Run("flat org literal complex code model survives legacy project default_level override through runner", func(t *testing.T) {
		mixedHub := hubfixture.NewHostedSecurity(t)
		mixedOwner := mixedHub.User(t, "owner", "owner", "owner@example.test", "", "")
		mixedOrgPath := "/api/v2/organizations/" + string(mixedHub.Primary) + "/model-selection"
		mixedProjectPath := mixedHub.Base + "/model-selection"

		var initialOrg projectsettings.ModelSelection
		hubfixture.Decode(t, mixedHub.Request(t, mixedOwner, http.MethodGet, mixedOrgPath, nil), &initialOrg)

		orgPutBody := orgsettings.ModelRequest{
			ExpectedRevision: initialOrg.Revision,
			Selection: &config.ModelSelection{
				Enabled: new(true),
				Stages: map[string]config.ModelSelectionStage{
					"code": {Model: new("complex"), Effort: new("high")},
				},
			},
		}
		orgPutBody.IdempotencyKey = "flat-org-literal-complex"
		hubfixture.RequireStatus(t, mixedHub.Request(t, mixedOwner, http.MethodPut, mixedOrgPath, orgPutBody), http.StatusOK)

		mixedContent := eventstore.NewContent(mixedHub.Config.RunDetails)
		legacyProjectReceipt, err := mixedContent.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: mixedHub.Primary}, []byte(`{"default_level":"normal"}`))
		if err != nil {
			t.Fatalf("PrepareReceipt(legacy project default_level) error = %v", err)
		}
		if err := mixedHub.Repository.WriteTenant(t.Context(), mixedHub.Primary, corestore.Serving, func(w tenantstore.Writer) error {
			rec, err := w.ProjectRecord(t.Context(), mixedHub.Project)
			if err != nil {
				return err
			}
			rec.Settings.ModelKey = legacyProjectReceipt.PayloadObjectKey
			rec.Settings.ModelSHA256 = legacyProjectReceipt.PayloadSHA256
			rec.Settings.ModelBytes = legacyProjectReceipt.PayloadBytes
			rec.Settings.ModelContentBytes = legacyProjectReceipt.PayloadContentBytes
			return w.UpdateProjectModel(t.Context(), rec.Settings)
		}); err != nil {
			t.Fatalf("seed legacy project default_level override: %v", err)
		}

		var projectView projectsettings.ModelSelection
		projectRes := mixedHub.Request(t, mixedOwner, http.MethodGet, mixedProjectPath, nil)
		hubfixture.RequireStatus(t, projectRes, http.StatusOK)
		hubfixture.Decode(t, projectRes, &projectView)
		if projectView.Effective.Stages["code"].Model == nil || *projectView.Effective.Stages["code"].Model != "complex" {
			t.Fatalf("project endpoint effective code stage = %+v, want literal complex", projectView.Effective.Stages["code"])
		}
		if projectView.Effective.Stages["plan"].Model == nil || *projectView.Effective.Stages["plan"].Model != "gpt-6-astra" {
			t.Fatalf("project endpoint effective plan stage = %+v, want gpt-6-astra", projectView.Effective.Stages["plan"])
		}

		var delivered struct {
			ModelSelection config.ModelSelection `json:"model_selection"`
		}
		res := mixedHub.Request(t, mixedOwner, http.MethodGet, mixedHub.Base, nil)
		hubfixture.RequireStatus(t, res, http.StatusOK)
		hubfixture.Decode(t, res, &delivered)

		resolved := loadRunnerWorkflow(t, delivered.ModelSelection)
		sel := agentselect.Resolve(t.Context(), agentselect.ResolveRequest[struct{}]{
			Role:          "code",
			Config:        resolved.Config,
			BackendConfig: resolved.Config.Agents.Backends[0],
		})
		if sel.Err != nil {
			t.Fatalf("agentselect.Resolve(code) error = %v", sel.Err)
		}
		if sel.Model != "complex" || sel.Effort != "high" {
			t.Fatalf("runner Code selection = %q/%q, want complex/high", sel.Model, sel.Effort)
		}
	})
}

type staticRoleRouter struct {
	selection agentselect.RouteSelection
}

func (r staticRoleRouter) HasRole(string) bool { return false }

func (r staticRoleRouter) RouteForRole(connector.Issue, selector.Context, string) (agentselect.RouteSelection, error) {
	return r.selection, nil
}

func modelSelectionTestCredential(t *testing.T, h *hubfixture.Hub, organization tracker.OrganizationID, scope string) string {
	t.Helper()
	token := hubapi.NewID("example_token")
	if err := h.Repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		now := h.Now().UTC()
		return w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: hubapi.NewID("example_credential"), Name: hubapi.NewID("example_credential_name"), Hash: apikey.HashToken(token), Scope: scope, CreatedAt: now, UpdatedAt: now, KeyScope: "admin", ProjectAccess: "all", Kind: "service"})
	}); err != nil {
		t.Fatal(err)
	}
	return token
}

func TestSelfHostedModelSelection(t *testing.T) {
	t.Parallel()
	f := hubfixture.NewDefaultNative(t, hubfixture.Config{})
	other := hubfixture.NewNative(t, f.Hub, f.Organization(), "inheriting-project")
	org := hubfixture.OrganizationBase(f.Organization()) + "/model-selection"
	read := func(t *testing.T, path, token string) projectsettings.ModelSelection {
		t.Helper()
		response := f.Hub.Request(t, http.MethodGet, path, token, nil)
		hubfixture.RequireStatus(t, response, http.StatusOK)
		var value projectsettings.ModelSelection
		hubfixture.Decode(t, response, &value)
		return value
	}
	initial := read(t, org, f.Hub.AdminToken())
	selection := *initial.Selection
	selection.Stages["code"] = config.ModelSelectionStage{Model: new("organization-model"), Effort: new("high")}
	request := orgsettings.ModelRequest{ExpectedRevision: initial.Revision, Selection: &selection}
	request.IdempotencyKey = "organization-default"
	worker := modelSelectionTestCredential(t, f.Hub, f.Organization(), "worker")
	operator := modelSelectionTestCredential(t, f.Hub, f.Organization(), "operator")
	for _, test := range []struct {
		name, token string
		status      int
	}{
		{"unauthenticated", "", http.StatusUnauthorized},
		{"worker", worker, http.StatusForbidden},
		{"project operator", f.Token, http.StatusForbidden},
		{"organization operator", operator, http.StatusForbidden},
		{"administrator", f.Hub.AdminToken(), http.StatusOK},
	} {
		t.Run(test.name, func(t *testing.T) {
			request.ExpectedRevision = read(t, org, f.Hub.AdminToken()).Revision
			request.IdempotencyKey = "organization-default-" + test.name
			for _, method := range []string{http.MethodGet, http.MethodPut} {
				hubfixture.RequireStatus(t, f.Hub.Request(t, method, org, test.token, request), test.status)
			}
		})
	}
	if saved := read(t, org, f.Hub.AdminToken()); saved.Revision != initial.Revision+1 || saved.Effective.Stages["code"].Model == nil || *saved.Effective.Stages["code"].Model != "organization-model" {
		t.Fatalf("organization default = %+v", saved)
	}
	for _, test := range []struct {
		name, model string
		selection   *config.ModelSelection
	}{
		{"override", "project-model", &config.ModelSelection{Stages: map[string]config.ModelSelectionStage{"code": {Model: new("project-model")}}}},
		{"inherit", "organization-model", nil},
	} {
		t.Run(test.name, func(t *testing.T) {
			current := read(t, f.Base+"/model-selection", f.Token)
			body := orgsettings.ModelRequest{ExpectedRevision: current.Revision, Selection: test.selection}
			body.IdempotencyKey = test.name
			hubfixture.RequireStatus(t, f.Hub.Request(t, http.MethodPut, f.Base+"/model-selection", f.Token, body), http.StatusOK)
			for _, project := range []struct {
				fixture hubfixture.Native
				model   string
			}{{f, test.model}, {other, "organization-model"}} {
				response := project.fixture.Request(t, http.MethodGet, project.fixture.Base, nil)
				hubfixture.RequireStatus(t, response, http.StatusOK)
				var delivered struct {
					ModelSelection config.ModelSelection `json:"model_selection"`
				}
				hubfixture.Decode(t, response, &delivered)
				if delivered.ModelSelection.Stages["code"].Model == nil || *delivered.ModelSelection.Stages["code"].Model != project.model || delivered.ModelSelection.Stages["plan"].Effort == nil || delivered.ModelSelection.Stages["validator"].Effort == nil || *delivered.ModelSelection.Stages["plan"].Effort != "low" || *delivered.ModelSelection.Stages["validator"].Effort != "medium" {
					t.Fatalf("runner selection = %+v", delivered.ModelSelection)
				}
			}
		})
	}
}
