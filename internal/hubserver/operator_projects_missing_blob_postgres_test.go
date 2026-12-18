package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type missingBlobDetailStore struct {
	base    *memoryRunDetails
	mu      sync.Mutex
	errors  map[string]error
	readKey []string
}

func (s *missingBlobDetailStore) StoreDetail(ctx context.Context, organization string, raw []byte) (attachment.ArchiveReference, error) {
	return s.base.StoreDetail(ctx, organization, raw)
}

func (s *missingBlobDetailStore) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	s.mu.Lock()
	s.readKey = append(s.readKey, ref.Key)
	injected := s.errors[ref.Key]
	s.mu.Unlock()
	if injected != nil {
		return nil, injected
	}
	return s.base.ReadDetail(ctx, organization, ref)
}

func (s *missingBlobDetailStore) setError(key string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.errors == nil {
		s.errors = map[string]error{}
	}
	if err == nil {
		delete(s.errors, key)
		return
	}
	s.errors[key] = err
}

func (s *missingBlobDetailStore) clearReads() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.readKey = nil
}

func (s *missingBlobDetailStore) readKeys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.readKey))
	copy(out, s.readKey)
	return out
}

func TestListProjectsAndDashboardIsolateMissingProjectSettingsBlobs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 18, 8, 0, 0, 0, time.UTC)
	details := &missingBlobDetailStore{base: &memoryRunDetails{}}
	f := newHostedSecurityFixture(t, func(cfg *Config) {
		cfg.Clock = func() time.Time { return now }
		cfg.RunDetails = details
	})

	org := tracker.OrganizationID("org_security")
	healthyID := f.project
	brokenID := tracker.ProjectID("prj_broken")
	states := []tracker.NativeState{
		{Name: "Todo", Dispatchable: true},
		{Name: "In Progress", Dispatchable: true},
		{Name: "Done", Terminal: true},
	}

	content := eventstore.NewContent(details)
	storeJSON := func(value any) eventstore.Receipt {
		t.Helper()
		raw, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		ref, err := content.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: org}, raw)
		if err != nil {
			t.Fatal(err)
		}
		return ref
	}

	healthyModelRaw, err := workflowconfig.MarshalStoredModelSelection(workflowconfig.ModelSelection{
		Stages: map[string]workflowconfig.ModelSelectionStage{
			"code": {Effort: new("high")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	healthyModelRef, err := content.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: org}, healthyModelRaw)
	if err != nil {
		t.Fatal(err)
	}
	healthyWorkflowRef := storeJSON("# Healthy workflow\n")

	brokenModelRaw, err := workflowconfig.MarshalStoredModelSelection(workflowconfig.ModelSelection{
		Stages: map[string]workflowconfig.ModelSelectionStage{
			"code": {Effort: new("low")},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	brokenModelRef, err := content.PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: org}, brokenModelRaw)
	if err != nil {
		t.Fatal(err)
	}
	brokenWorkflowRef := storeJSON("# Broken workflow\n")

	if err := f.service.config.TenantRepository.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		healthy, err := w.ProjectRecord(t.Context(), healthyID)
		if err != nil {
			return err
		}
		healthy.States = states
		healthy.Settings.ModelKey = healthyModelRef.PayloadObjectKey
		healthy.Settings.ModelSHA256 = healthyModelRef.PayloadSHA256
		healthy.Settings.ModelBytes = healthyModelRef.PayloadBytes
		healthy.Settings.ModelContentBytes = healthyModelRef.PayloadContentBytes
		healthy.Settings.WorkflowKey = healthyWorkflowRef.PayloadObjectKey
		healthy.Settings.WorkflowSHA256 = healthyWorkflowRef.PayloadSHA256
		healthy.Settings.WorkflowBytes = healthyWorkflowRef.PayloadBytes
		healthy.Settings.WorkflowContentBytes = healthyWorkflowRef.PayloadContentBytes
		healthy, err = w.UpdateProjectRecord(t.Context(), healthy)
		if err != nil {
			return err
		}
		healthy.Settings.ModelKey = healthyModelRef.PayloadObjectKey
		healthy.Settings.ModelSHA256 = healthyModelRef.PayloadSHA256
		healthy.Settings.ModelBytes = healthyModelRef.PayloadBytes
		healthy.Settings.ModelContentBytes = healthyModelRef.PayloadContentBytes
		if err := w.UpdateProjectModel(t.Context(), healthy.Settings); err != nil {
			return err
		}
		broken, err := w.CreateProjectRecord(t.Context(), projectstore.Record{
			Core: corestore.Project{
				OrganizationID: org,
				ID:             brokenID,
				Name:           "broken-settings-project",
				Profile:        "native",
			},
			States: states,
		})
		if err != nil {
			return err
		}
		broken.Settings.WorkflowKey = brokenWorkflowRef.PayloadObjectKey
		broken.Settings.WorkflowSHA256 = brokenWorkflowRef.PayloadSHA256
		broken.Settings.WorkflowBytes = brokenWorkflowRef.PayloadBytes
		broken.Settings.WorkflowContentBytes = brokenWorkflowRef.PayloadContentBytes
		broken, err = w.UpdateProjectRecord(t.Context(), broken)
		if err != nil {
			return err
		}
		broken.Settings.ModelKey = brokenModelRef.PayloadObjectKey
		broken.Settings.ModelSHA256 = brokenModelRef.PayloadSHA256
		broken.Settings.ModelBytes = brokenModelRef.PayloadBytes
		broken.Settings.ModelContentBytes = brokenModelRef.PayloadContentBytes
		return w.UpdateProjectModel(t.Context(), broken.Settings)
	}); err != nil {
		t.Fatal(err)
	}

	seedAnalyticsTestWorkItem(t, f.service, org, healthyID, "healthy-item", 1, "healthy item", "Todo", now.Add(-5*time.Minute))

	admin := f.user(t, "admin", "admin", "admin@example.test", "", "")
	memberOnlyHealthy := f.user(t, "member", "member", "member@example.test", "", "")
	f.grant(t, memberOnlyHealthy, false, false)

	callMCP := func(user hostedSecurityUser, name string, args map[string]any) (*httptest.ResponseRecorder, struct {
		Result struct {
			IsError bool            `json:"isError"`
			Data    json.RawMessage `json:"structuredContent"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}) {
		t.Helper()
		payload := map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name":      name,
				"arguments": args,
				"_meta":     json.RawMessage(fleetProtocolMeta),
			},
		}
		raw, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", "tools/call")
		req.Header.Set("Mcp-Name", name)
		req.AddCookie(&http.Cookie{Name: hostedCookie, Value: user.token})
		req.Header.Set("X-CSRF-Token", hostedCSRF(user.token))
		rec := httptest.NewRecorder()
		f.service.Handler().ServeHTTP(rec, req)
		var envelope struct {
			Result struct {
				IsError bool            `json:"isError"`
				Data    json.RawMessage `json:"structuredContent"`
			} `json:"result"`
			Error *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil {
			t.Fatalf("decode %s response: %v body=%s", name, err, rec.Body.String())
		}
		return rec, envelope
	}

	s3NoSuchKey := errors.Join(artifact.ErrStorage, fmt.Errorf("open object: %w", artifact.ErrMissing))
	realOutage := fmt.Errorf("object storage dial tcp timeout: %w", artifact.ErrStorage)

	for _, tc := range []struct {
		name       string
		missingErr error
		missingKey string
	}{
		{name: "missing model_key with direct ErrMissing", missingErr: artifact.ErrMissing, missingKey: brokenModelRef.PayloadObjectKey},
		{name: "missing model_key with S3 NoSuchKey joined ErrStorage+ErrMissing", missingErr: s3NoSuchKey, missingKey: brokenModelRef.PayloadObjectKey},
		{name: "missing workflow_key with S3 NoSuchKey joined ErrStorage+ErrMissing", missingErr: s3NoSuchKey, missingKey: brokenWorkflowRef.PayloadObjectKey},
	} {
		t.Run(tc.name, func(t *testing.T) {
			details.setError(brokenModelRef.PayloadObjectKey, nil)
			details.setError(brokenWorkflowRef.PayloadObjectKey, nil)
			details.setError(tc.missingKey, tc.missingErr)
			details.clearReads()
			t.Cleanup(func() {
				details.setError(brokenModelRef.PayloadObjectKey, nil)
				details.setError(brokenWorkflowRef.PayloadObjectKey, nil)
			})

			rec, env := callMCP(admin, "list_projects", map[string]any{})
			if rec.Code != http.StatusOK || env.Error != nil || env.Result.IsError {
				t.Fatalf("list_projects failed: status=%d body=%s", rec.Code, rec.Body.String())
			}
			attemptedMissing := false
			for _, key := range details.readKeys() {
				if key == tc.missingKey {
					attemptedMissing = true
					break
				}
			}
			if !attemptedMissing {
				t.Fatalf("list_projects did not attempt to read missing key %q; reads=%v", tc.missingKey, details.readKeys())
			}
			var listed struct {
				Data operatorProjectPage `json:"data"`
			}
			if err := json.Unmarshal(env.Result.Data, &listed); err != nil {
				t.Fatalf("unmarshal list_projects: %v", err)
			}
			byID := map[tracker.ProjectID]tracker.NativeProject{}
			for _, p := range listed.Data.Projects {
				byID[p.ID] = p
			}
			healthy, ok := byID[healthyID]
			if !ok {
				t.Fatalf("healthy project %s missing from list_projects: %+v", healthyID, listed.Data.Projects)
			}
			if healthy.WorkflowMarkdown != "# Healthy workflow\n" {
				t.Fatalf("healthy workflow = %q, want # Healthy workflow", healthy.WorkflowMarkdown)
			}
			if _, ok := byID[brokenID]; !ok {
				t.Fatalf("broken project %s missing from list_projects: %+v", brokenID, listed.Data.Projects)
			}

			rec, env = callMCP(admin, operatortool.Dashboard, map[string]any{})
			if rec.Code != http.StatusOK || env.Error != nil || env.Result.IsError {
				t.Fatalf("dashboard failed: status=%d body=%s", rec.Code, rec.Body.String())
			}
			var board nativeBoardResult
			if err := json.Unmarshal(env.Result.Data, &board); err != nil {
				t.Fatalf("unmarshal dashboard: %v", err)
			}
			foundHealthy := false
			foundBroken := false
			for _, p := range board.Projects {
				if p.Project.ID == healthyID {
					foundHealthy = true
					if p.Project.WorkflowMarkdown != "# Healthy workflow\n" {
						t.Fatalf("dashboard healthy workflow = %q, want # Healthy workflow", p.Project.WorkflowMarkdown)
					}
				}
				if p.Project.ID == brokenID {
					foundBroken = true
				}
			}
			if !foundHealthy {
				t.Fatalf("healthy project %s missing from dashboard: %+v", healthyID, board.Projects)
			}
			if !foundBroken {
				t.Fatalf("broken project %s missing from dashboard: %+v", brokenID, board.Projects)
			}

			rec, env = callMCP(admin, "get_native_project", map[string]any{"project_id": string(healthyID)})
			if rec.Code != http.StatusOK || env.Error != nil || env.Result.IsError {
				t.Fatalf("get_native_project healthy failed: status=%d body=%s", rec.Code, rec.Body.String())
			}
			rec, env = callMCP(admin, "get_project_model_selection", map[string]any{"project_id": string(healthyID)})
			if rec.Code != http.StatusOK || env.Error != nil || env.Result.IsError {
				t.Fatalf("get_project_model_selection healthy failed: status=%d body=%s", rec.Code, rec.Body.String())
			}
		})
	}

	t.Run("org-wide dashboard skips unauthorized project before hydrating blobs", func(t *testing.T) {
		details.setError(brokenModelRef.PayloadObjectKey, realOutage)
		details.setError(brokenWorkflowRef.PayloadObjectKey, realOutage)
		details.clearReads()
		t.Cleanup(func() {
			details.setError(brokenModelRef.PayloadObjectKey, nil)
			details.setError(brokenWorkflowRef.PayloadObjectKey, nil)
		})

		rec, env := callMCP(memberOnlyHealthy, operatortool.Dashboard, map[string]any{})
		if rec.Code != http.StatusOK || env.Error != nil || env.Result.IsError {
			t.Fatalf("member dashboard failed: status=%d body=%s", rec.Code, rec.Body.String())
		}
		var board nativeBoardResult
		if err := json.Unmarshal(env.Result.Data, &board); err != nil {
			t.Fatalf("unmarshal member dashboard: %v", err)
		}
		if len(board.Projects) != 1 || board.Projects[0].Project.ID != healthyID {
			t.Fatalf("member dashboard projects = %+v, want only %s", board.Projects, healthyID)
		}
		for _, key := range details.readKeys() {
			if key == brokenModelRef.PayloadObjectKey || key == brokenWorkflowRef.PayloadObjectKey {
				t.Fatalf("member dashboard hydrated unauthorized project blob %q", key)
			}
		}
	})

	t.Run("real storage outage fails closed with 503 storage_unreachable", func(t *testing.T) {
		details.setError(brokenModelRef.PayloadObjectKey, realOutage)
		t.Cleanup(func() {
			details.setError(brokenModelRef.PayloadObjectKey, nil)
		})

		scope := hubscope.NativeScope{
			Organization: org,
			Credential:   hubapi.APICredential{Hosted: admin.identity.Hosted, HostedRole: "admin"},
		}
		_, listErr := f.service.operatorProjectList(t.Context(), scope, operatortool.ProjectReadRequest{})
		if !errors.Is(listErr, artifact.ErrStorage) {
			t.Fatalf("operatorProjectList outage error = %v, want artifact.ErrStorage", listErr)
		}

		e := echo.New()
		req := httptest.NewRequest(http.MethodGet, "/api/v2/projects", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)
		if err := f.service.NativeAPIError(c, listErr); err != nil {
			t.Fatalf("NativeAPIError: %v", err)
		}
		if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), `"storage_unreachable"`) {
			t.Fatalf("list outage API response = %d %s, want 503 storage_unreachable", rec.Code, rec.Body.String())
		}

		mcpRec, env := callMCP(admin, "list_projects", map[string]any{})
		if mcpRec.Code == http.StatusOK && env.Error == nil && !env.Result.IsError {
			t.Fatalf("list_projects succeeded during real storage outage: %s", mcpRec.Body.String())
		}

		mcpRec, env = callMCP(admin, operatortool.Dashboard, map[string]any{})
		if mcpRec.Code == http.StatusOK && env.Error == nil && !env.Result.IsError {
			t.Fatalf("dashboard succeeded during real storage outage: %s", mcpRec.Body.String())
		}
	})
}
