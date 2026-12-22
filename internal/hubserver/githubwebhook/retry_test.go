package githubwebhook

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMain(m *testing.M) { hubtest.Main(m) }
func retryFixture(t *testing.T) (*Service, *time.Time) {
	t.Helper()
	repository := hubtest.Repository(t)
	now := time.Date(2026, 11, 8, 0, 0, 0, 0, time.UTC)
	hubtest.Organization(t, repository, hubtest.OrganizationOptions{ID: "org", Now: now})
	for _, project := range []tracker.ProjectID{"first", "second"} {
		hubtest.Project(t, repository, "org", hubtest.ProjectOptions{ID: project})
		if err := repository.WriteTenant(t.Context(), "org", corestore.Serving, func(w tenantstore.Writer) error {
			record, err := w.ProjectRecord(t.Context(), project)
			if err != nil {
				return err
			}
			record.Settings.Repository, record.Settings.Intake = "example-org/example-project", "manual"
			_, err = w.UpdateProjectRecord(t.Context(), record)
			return err
		}); err != nil {
			t.Fatal(err)
		}
	}
	return New(Deps{Repository: repository, Organization: "org", Details: hubtest.NewDetails(), Now: func() time.Time { return now }, Integration: func(_ context.Context, organization tracker.OrganizationID, project tracker.ProjectID) (Integration, error) {
		return Integration{Scope: hubapi.NewScope(hubapi.Facts{Organization: organization, Project: project}, nil), Repository: "example-org/example-project"}, nil
	}}), &now
}
func retryEdit(t *testing.T, service *Service) (projectstore.GitHubWebhook, Payload) {
	t.Helper()
	raw := json.RawMessage(`{"action":"edited","repository":{"full_name":"example-org/example-project"},"issue":{"node_id":"I_source","number":1,"title":"Updated source","body":"Updated source body","html_url":"https://github.com/example-org/example-project/issues/1","state":"open","user":{"login":"source-author"},"created_at":"2026-11-01T00:00:00Z","updated_at":"2026-11-02T00:00:00Z","labels":[],"assignees":[]}}`)
	var payload Payload
	if err := json.Unmarshal(raw, &payload); err != nil {
		t.Fatal(err)
	}
	ref, err := eventstore.NewContent(service.deps.Details).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: "org"}, raw)
	if err != nil {
		t.Fatal(err)
	}
	return projectstore.GitHubWebhook{DeliveryID: "delivery", Repository: "example-org/example-project", EventType: "issues", Action: "edited", Payload: ref, ReceivedAt: service.deps.Now(), NextAttemptAt: service.deps.Now(), ExpiresAt: service.deps.Now().Add(time.Hour), Status: "pending"}, payload
}
func TestGitHubWebhookRetryJitter(t *testing.T) {
	service, now := retryFixture(t)
	row, payload := retryEdit(t, service)
	payload.Issue.NodeID = nil
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	row.Payload, err = eventstore.NewContent(service.deps.Details).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: "org"}, raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.deps.Repository.WriteTenant(t.Context(), "org", corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.(projectstore.GitHubIntakeWriter).CreateGitHubWebhook(t.Context(), row)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	for attempt, test := range []struct {
		jitter float64
		delay  time.Duration
	}{{0, time.Second}, {1, 4 * time.Second}, {0.5, 6 * time.Second}, {0.25, 10 * time.Second}, {0, 16 * time.Second}, {1, 64 * time.Second}, {0.5, 48 * time.Second}} {
		service.deps.Jitter = func() float64 { return test.jitter }
		if err := service.Process(t.Context(), row); err == nil {
			t.Fatal("invalid source accepted")
		}
		if err := service.deps.Repository.ReadTenant(t.Context(), "org", corestore.Serving, func(r tenantstore.Reader) error {
			var err error
			row, err = r.(projectstore.GitHubIntakeReader).GitHubWebhook(t.Context(), row.DeliveryID)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		if row.Attempts != int64(attempt+1) || !row.NextAttemptAt.Equal(now.Add(test.delay)) {
			t.Fatalf("attempt=%d next=%v want attempt=%d next=%v", row.Attempts, row.NextAttemptAt, attempt+1, now.Add(test.delay))
		}
		*now = now.Add(2 * time.Minute)
	}
}

type failingReceiptDetails struct {
	attachment.DetailStore
	key string
	err error
}

func (d failingReceiptDetails) ReadDetail(ctx context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Key == d.key {
		return nil, d.err
	}
	return d.DetailStore.ReadDetail(ctx, organization, ref)
}

func TestGitHubWebhookMissingPayloadDoesNotBlockQueue(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		expired      bool
		readErr      error
		wantStatus   string
		wantAttempts int64
	}{
		{name: "active_storage_error_backs_off_and_yields", expired: false, readErr: artifact.ErrStorage, wantStatus: "pending", wantAttempts: 1},
		{name: "active_invalid_error_backs_off_and_yields", expired: false, readErr: attachment.ErrInvalid, wantStatus: "pending", wantAttempts: 1},
		{name: "expired_storage_error_retires", expired: true, readErr: artifact.ErrStorage, wantStatus: "completed", wantAttempts: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			service, now := retryFixture(t)
			service.deps.Jitter = func() float64 { return 1 }

			poison, _ := retryEdit(t, service)
			poison.DeliveryID = "delivery-poison"
			if tc.expired {
				poison.ExpiresAt = (*now).Add(-time.Minute)
			}

			healthyRef, err := eventstore.NewContent(service.deps.Details).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: "org"}, json.RawMessage(`{"zen":"keep it simple"}`))
			if err != nil {
				t.Fatal(err)
			}
			healthy := projectstore.GitHubWebhook{
				DeliveryID:    "delivery-healthy",
				Repository:    "example-org/example-project",
				EventType:     "ping",
				Action:        "",
				Payload:       healthyRef,
				ReceivedAt:    (*now).Add(time.Second),
				NextAttemptAt: (*now).Add(time.Second),
				ExpiresAt:     (*now).Add(time.Hour),
				Status:        "pending",
			}
			service.deps.Details = failingReceiptDetails{DetailStore: service.deps.Details, key: poison.Payload.PayloadObjectKey, err: tc.readErr}

			if err := service.deps.Repository.WriteTenant(t.Context(), "org", corestore.Serving, func(w tenantstore.Writer) error {
				writer := w.(projectstore.GitHubIntakeWriter)
				if _, err := writer.CreateGitHubWebhook(t.Context(), poison); err != nil {
					return err
				}
				_, err := writer.CreateGitHubWebhook(t.Context(), healthy)
				return err
			}); err != nil {
				t.Fatal(err)
			}

			*now = (*now).Add(2 * time.Second)
			if err := service.Maintain(t.Context()); err == nil {
				t.Fatal("Maintain(poison) = nil, want error")
			}

			var storedPoison projectstore.GitHubWebhook
			if err := service.deps.Repository.ReadTenant(t.Context(), "org", corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				storedPoison, err = r.(projectstore.GitHubIntakeReader).GitHubWebhook(t.Context(), poison.DeliveryID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if storedPoison.Status != tc.wantStatus || storedPoison.Attempts != tc.wantAttempts {
				t.Fatalf("poison status=%q attempts=%d, want status=%q attempts=%d", storedPoison.Status, storedPoison.Attempts, tc.wantStatus, tc.wantAttempts)
			}
			if tc.wantStatus == "pending" && !storedPoison.NextAttemptAt.After(*now) {
				t.Fatalf("poison NextAttemptAt=%v, want after %v", storedPoison.NextAttemptAt, *now)
			}

			if err := service.Maintain(t.Context()); err != nil {
				t.Fatalf("Maintain(healthy) = %v, want nil", err)
			}
			if err := service.Maintain(t.Context()); err != nil {
				t.Fatalf("Maintain(healthy second project) = %v, want nil", err)
			}
			var storedHealthy projectstore.GitHubWebhook
			if err := service.deps.Repository.ReadTenant(t.Context(), "org", corestore.Serving, func(r tenantstore.Reader) error {
				var err error
				storedHealthy, err = r.(projectstore.GitHubIntakeReader).GitHubWebhook(t.Context(), healthy.DeliveryID)
				return err
			}); err != nil {
				t.Fatal(err)
			}
			if storedHealthy.Status != "completed" {
				t.Fatalf("healthy status=%q, want completed", storedHealthy.Status)
			}
		})
	}
}
