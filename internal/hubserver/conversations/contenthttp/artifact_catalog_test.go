package contenthttp_test

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/artifact/cataloghub"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations/contenthttp"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubauth"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestMain(m *testing.M) {
	hubtest.Main(m)
}

type memoryArtifactStorage struct{ objects sync.Map }

func (s *memoryArtifactStorage) Put(_ context.Context, key string, data []byte) (string, error) {
	if _, loaded := s.objects.LoadOrStore(key, bytes.Clone(data)); loaded {
		return "", artifact.ErrConflict
	}
	return "fixture-version", nil
}

func (s *memoryArtifactStorage) Get(_ context.Context, key, _ string, limit int64) ([]byte, error) {
	value, ok := s.objects.Load(key)
	if !ok {
		return nil, artifact.ErrMissing
	}
	data, ok := value.([]byte)
	if !ok || int64(len(data)) > limit {
		return nil, artifact.ErrIntegrity
	}
	return bytes.Clone(data), nil
}

func (s *memoryArtifactStorage) Delete(_ context.Context, key, _ string) error {
	s.objects.Delete(key)
	return nil
}

func (s *memoryArtifactStorage) Has(key string) bool {
	_, ok := s.objects.Load(key)
	return ok
}

type staticAllowances struct {
	mu     sync.RWMutex
	limits artifact.Limits
}

func (a *staticAllowances) Set(limits artifact.Limits) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.limits = limits
}

func (a *staticAllowances) Limits(_ context.Context, _ string) (artifact.Limits, error) {
	a.mu.RLock()
	defer a.mu.RUnlock()
	return a.limits, nil
}

func TestArtifactCatalogDowngradeAllowsReadsDeletionAndRetention(t *testing.T) {
	t.Parallel()

	clock := hubtest.NewClock(time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC))
	repo := hubtest.Repository(t, hubtest.WithClock(clock.Now))
	details := hubtest.NewDetails()

	org := hubtest.Organization(t, repo, hubtest.OrganizationOptions{Now: clock.Now()}).OrganizationID
	otherOrg := hubtest.Organization(t, repo, hubtest.OrganizationOptions{Now: clock.Now()}).OrganizationID
	project := hubtest.Project(t, repo, org, hubtest.ProjectOptions{})
	otherProject := hubtest.Project(t, repo, otherOrg, hubtest.ProjectOptions{})

	expiry := clock.Now().Add(48 * time.Hour)
	publisher := hubtest.Credential(t, repo, org, hubtest.CredentialOptions{
		Scope:     "worker",
		Projects:  []tracker.ProjectID{project.ID},
		Now:       clock.Now(),
		ExpiresAt: &expiry,
	})
	otherPublisher := hubtest.Credential(t, repo, otherOrg, hubtest.CredentialOptions{
		Scope:     "worker",
		Projects:  []tracker.ProjectID{otherProject.ID},
		Now:       clock.Now(),
		ExpiresAt: &expiry,
	})

	paidPlan := billingstore.Plan{
		OrganizationID: org,
		PlanReference:  billingstore.PlanReference{ID: "pro_artifacts", Version: 1},
		Name:           "Pro",
		Features:       []string{"hosted_artifacts"},
		Allowances: map[string]int64{
			"relay_bytes":                1 << 30,
			"artifact_retained_bytes":    64 << 20,
			"artifact_reserved_bytes":    32 << 20,
			"artifact_bytes":             8 << 20,
			"artifact_upload_bytes":      artifact.MaxChunkBytes,
			"artifact_retention_seconds": 3600,
		},
	}
	freePlan := billingstore.Plan{
		OrganizationID: org,
		PlanReference:  billingstore.PlanReference{ID: "free_downgraded", Version: 1},
		Name:           "Free",
		Features:       []string{"native_execution"},
		Allowances: map[string]int64{
			"relay_bytes": 1 << 20,
		},
	}
	hubtest.PlanCatalog(t, repo, org, []billingstore.Plan{paidPlan, freePlan})
	assignment := hubtest.PlanAssignment(t, repo, org, hubtest.PlanAssignmentOptions{
		Base: paidPlan.PlanReference,
	})

	serviceID := artifact.NewID("service")
	artPolicy := artifact.Policy{
		ID: "example",
		Limits: artifact.Limits{
			RetainedBytes:    64 << 20,
			ReservedBytes:    32 << 20,
			ArtifactBytes:    8 << 20,
			UploadBytes:      artifact.MaxChunkBytes,
			RetentionSeconds: 3600,
		},
		AbandonedUploadSeconds: 30,
		DeletionRecordSeconds:  7200,
		BackupSeconds:          3600,
	}
	if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		return w.BindArtifactService(t.Context(), project.ID, artifact.Binding{
			ServiceID:        serviceID,
			Origin:           "https://artifacts.example.test",
			Mode:             "hosted",
			HostedOptIn:      true,
			PublisherTokenID: publisher.ID,
		})
	}); err != nil {
		t.Fatal(err)
	}
	if err := repo.WriteArtifactCatalog(t.Context(), org, corestore.Serving, func(w postgres.ArtifactCatalogWriter) error {
		_, err := w.SetCatalogPolicy(t.Context(), project.ID, serviceID, artPolicy)
		return err
	}); err != nil {
		t.Fatal(err)
	}

	approved := hubtest.Policy(t, repo, details, project, hubtest.PolicyOptions{Now: clock.Now()})
	runner := hubtest.Runner(t, repo, org, hubtest.RunnerOptions{
		Projects: []tracker.ProjectID{project.ID},
		Now:      clock.Now(),
	})
	issue := hubtest.Issue(t, repo, details, project, hubtest.IssueOptions{Now: clock.Now()})
	lease := hubtest.Lease(t, repo, runner, issue, hubtest.LeaseOptions{
		PolicyID: approved.Descriptor.ID,
		TTL:      24 * time.Hour,
		Now:      clock.Now(),
	})
	clock.Set(lease.RenewedAt)
	attemptID := artifact.NewID("attempt")
	runID := artifact.NewID("run")
	if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.RecordAttempt(t.Context(), leasestore.AttemptEvent{
			ID:               attemptID,
			Fence:            leasestore.Fence{LeaseID: string(lease.ID), FencingToken: int64(lease.FencingToken)},
			RunID:            runID,
			Sequence:         1,
			Status:           "running",
			StartedAt:        clock.Now(),
			PayloadObjectKey: "example/start",
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}

	plansCfg := hostedplans.PilotPlans()
	plansCfg.WindowSeconds, plansCfg.RetentionWindows = 60, 10
	runtimeCfg := new(atomic.Pointer[hostedplans.RuntimeConfig])
	runtimeCfg.Store(&hostedplans.RuntimeConfig{Plans: plansCfg})
	plansService := hostedplans.New(hostedplans.Deps{
		Repository:   repo,
		Details:      details,
		Organization: org,
		Runtime:      runtimeCfg,
		Now:          clock.Now,
	})

	var catalogHTTP contenthttp.ArtifactCatalogHTTP
	harness := hubtest.NewHTTP(t, hubtest.HTTPOptions{
		Repository:   repo,
		Organization: org,
		Now:          clock.Now,
		Hosted:       &hubauth.Hosted{OrganizationID: string(org)},
	}, func(g *echo.Group, deps hubtest.HTTPDeps) {
		catalogHTTP = contenthttp.NewArtifactCatalogHTTP(contenthttp.ArtifactCatalogHTTPDeps{
			StorageAvailable: true,
			Hosted:           true,
			Now:              clock.Now,
			Organization:     func() tracker.OrganizationID { return org },
			APIError:         func(c echo.Context, err error, _ ...any) error { return deps.Error(c, err) },
			InvalidRequest:   func(c echo.Context, err error) error { return deps.Error(c, err) },
			Authenticate: func(c echo.Context) (hubapi.APICredential, int, error) {
				return hubscope.NativeCredentialResult(deps.Auth.AuthenticateRequest(c.Request().Context(), c))
			},
			Authorize: func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error {
				return hubapi.FromFeatureError(deps.Auth.Authorize(ctx, r, hubauth.Input{
					Organization: scope.Organization,
					Project:      scope.Project,
					Credential:   hubscope.AuthCredential(scope.Credential),
				}, write))
			},
			NewCatalog: func(policy cataloghub.PolicyResolver, options cataloghub.Options) (*cataloghub.Catalog, error) {
				return cataloghub.New(repo, policy, options)
			},
			Plans: func() *hostedplans.Service { return plansService },
			WriteCatalog: func(ctx context.Context, orgID tracker.OrganizationID, write func(postgres.ArtifactCatalogWriter) error) error {
				return repo.WriteArtifactCatalog(ctx, orgID, corestore.Serving, write)
			},
		})
		g.POST("/api/v2/organizations/:organization/artifact-services/:service/catalog", catalogHTTP.ArtifactCatalog)
		g.POST("/api/v2/organizations/:organization/projects/:project/artifact-services/:service/catalog", catalogHTTP.ArtifactCatalog)
	})

	hubServer := httptest.NewServer(harness.Echo)
	t.Cleanup(hubServer.Close)

	transport := &http.Transport{}
	t.Cleanup(transport.CloseIdleConnections)
	httpClient := &http.Client{Transport: transport}

	remote := &artifact.RemoteHub{
		Origin:         hubServer.URL,
		OrganizationID: string(org),
		ServiceID:      serviceID,
		PublisherToken: func() string { return publisher.Token },
		Client:         httpClient,
	}
	remoteCatalog := &artifact.RemoteCatalog{Hub: remote}
	allowances := &staticAllowances{}
	allowances.Set(artifact.Limits{
		RetainedBytes:    paidPlan.Allowances["artifact_retained_bytes"],
		ReservedBytes:    paidPlan.Allowances["artifact_reserved_bytes"],
		ArtifactBytes:    paidPlan.Allowances["artifact_bytes"],
		UploadBytes:      paidPlan.Allowances["artifact_upload_bytes"],
		RetentionSeconds: paidPlan.Allowances["artifact_retention_seconds"],
		RelayBytes:       paidPlan.Allowances["relay_bytes"],
		WindowSeconds:    plansCfg.WindowSeconds,
		TelemetrySeconds: plansCfg.WindowSeconds * plansCfg.RetentionWindows,
	})
	storage := &memoryArtifactStorage{}
	svcCfg := artifact.Config{
		OrganizationID: string(org),
		ServiceID:      serviceID,
		Mode:           "hosted",
		HostedOptIn:    true,
		Policy:         artPolicy,
		Catalog:        remoteCatalog,
	}
	svc, err := artifact.NewService(t.Context(), svcCfg, storage, allowances, artifact.ServiceOptions{Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = svc.Close() })

	baseReservation := func(key, kind string) artifact.Reservation {
		return artifact.Reservation{
			Scope: artifact.Scope{
				OrganizationID: string(org),
				ProjectID:      string(project.ID),
				WorkItemID:     string(issue.Row.NativeID),
				RunID:          runID,
				AttemptID:      attemptID,
			},
			ServiceID:    serviceID,
			Mode:         "hosted",
			HostedOptIn:  true,
			Key:          key,
			Kind:         kind,
			Bytes:        1 << 20,
			LeaseID:      string(lease.ID),
			FencingToken: int64(lease.FencingToken),
		}
	}

	authorizeUpload := func(r artifact.Reservation) artifact.Reservation {
		t.Helper()
		if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
			return w.AuthorizeArtifactUpload(t.Context(), r, clock.Now())
		}); err != nil {
			t.Fatalf("authorize upload %s: %v", r.Key, err)
		}
		return r
	}

	uploadAndFinalize := func(key string, payload []byte) (artifact.Upload, artifact.Object, artifact.Reference) {
		t.Helper()
		u, err := svc.Reserve(t.Context(), authorizeUpload(baseReservation(key, "log")))
		if err != nil {
			t.Fatalf("reserve %s: %v", key, err)
		}
		obj, err := svc.Append(t.Context(), u.ArtifactID, artifact.Part{
			Sequence:  0,
			MediaType: "text/plain; charset=utf-8",
			Data:      payload,
			SHA256:    artifact.Digest(payload),
		})
		if err != nil {
			t.Fatalf("append %s: %v", key, err)
		}
		ref, err := svc.Finalize(t.Context(), u.ArtifactID, "complete", nil)
		if err != nil {
			t.Fatalf("finalize %s: %v", key, err)
		}
		return u, obj, ref
	}

	keepPayload := []byte("unexpired hosted artifact content")
	keepUpload, keepObj, keepRef := uploadAndFinalize("keep-artifact", keepPayload)
	deleteUpload, deleteObj, _ := uploadAndFinalize("delete-artifact", []byte("artifact to delete after downgrade"))

	inFlight, err := svc.Reserve(t.Context(), authorizeUpload(baseReservation("in-flight-before-downgrade", "log")))
	if err != nil {
		t.Fatalf("reserve in-flight: %v", err)
	}
	rawInFlight, err := svc.Reserve(t.Context(), authorizeUpload(baseReservation("raw-in-flight-before-downgrade", "log")))
	if err != nil {
		t.Fatalf("reserve raw in-flight: %v", err)
	}
	inFlightScope := artifact.CatalogScope{OrganizationID: string(org), ProjectID: string(project.ID), ServiceID: serviceID}
	inFlightObj := artifact.CatalogObject{
		Object: artifact.Object{
			ID:        artifact.NewID("object"),
			Sequence:  0,
			MediaType: "text/plain; charset=utf-8",
			Size:      int64(len("pre-downgrade object")),
			SHA256:    artifact.Digest([]byte("pre-downgrade object")),
		},
	}
	if _, err := remoteCatalog.Execute(t.Context(), artifact.CatalogCommand{
		CatalogScope: inFlightScope,
		Operation:    "put_object",
		UploadID:     rawInFlight.ArtifactID,
		Object:       inFlightObj,
	}); err != nil {
		t.Fatalf("put_object before downgrade: %v", err)
	}
	inFlightIntent := artifact.CatalogIntent{
		ID:            artifact.NewID("intent"),
		Revision:      1,
		ManifestState: "complete",
		SHA256:        artifact.Digest([]byte("pre-downgrade manifest")),
		Bytes:         int64(len("pre-downgrade manifest")),
	}
	preparedIntent, err := remoteCatalog.Execute(t.Context(), artifact.CatalogCommand{
		CatalogScope: inFlightScope,
		Operation:    "prepare_manifest",
		UploadID:     rawInFlight.ArtifactID,
		Intent:       inFlightIntent,
	})
	if err != nil {
		t.Fatalf("prepare_manifest before downgrade: %v", err)
	}
	abandonedLog, err := svc.Reserve(t.Context(), authorizeUpload(baseReservation("abandoned-log-before-downgrade", "log")))
	if err != nil {
		t.Fatalf("reserve abandoned log: %v", err)
	}
	if _, err := svc.Append(t.Context(), abandonedLog.ArtifactID, artifact.Part{
		Sequence:  0,
		MediaType: "text/plain; charset=utf-8",
		Data:      []byte("partial log before downgrade"),
		SHA256:    artifact.Digest([]byte("partial log before downgrade")),
	}); err != nil {
		t.Fatalf("append abandoned log: %v", err)
	}

	if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		return w.SetBillingAssignment(t.Context(), billingstore.Assignment{
			OrganizationID: org,
			Base:           freePlan.PlanReference,
		}, assignment.Revision)
	}); err != nil {
		t.Fatal(err)
	}
	allowances.Set(artifact.Limits{
		RelayBytes:       freePlan.Allowances["relay_bytes"],
		WindowSeconds:    plansCfg.WindowSeconds,
		TelemetrySeconds: plansCfg.WindowSeconds * plansCfg.RetentionWindows,
	})

	t.Run("rejects_new_uploads_and_reservations", func(t *testing.T) {
		if _, err := svc.Reserve(t.Context(), authorizeUpload(baseReservation("after-downgrade-service", "log"))); !errors.Is(err, artifact.ErrQuota) {
			t.Fatalf("svc.Reserve after downgrade = %v, want %v", err, artifact.ErrQuota)
		}
		rawReserve := artifact.CatalogCommand{
			CatalogScope: artifact.CatalogScope{OrganizationID: string(org), ProjectID: string(project.ID), ServiceID: serviceID},
			Operation:    "reserve",
			Upload: artifact.Upload{
				ArtifactID:  artifact.NewID("artifact"),
				Reservation: authorizeUpload(baseReservation("after-downgrade-raw", "log")),
			},
		}
		if _, err := remoteCatalog.Execute(t.Context(), rawReserve); !errors.Is(err, artifact.ErrQuota) {
			t.Fatalf("catalog reserve after downgrade = %v, want %v", err, artifact.ErrQuota)
		}
		if _, err := svc.Append(t.Context(), inFlight.ArtifactID, artifact.Part{
			Sequence:  0,
			MediaType: "text/plain; charset=utf-8",
			Data:      []byte("blocked append"),
			SHA256:    artifact.Digest([]byte("blocked append")),
		}); !errors.Is(err, artifact.ErrQuota) {
			t.Fatalf("svc.Append after downgrade = %v, want %v", err, artifact.ErrQuota)
		}
		if _, err := svc.Finalize(t.Context(), inFlight.ArtifactID, "complete", nil); !errors.Is(err, artifact.ErrQuota) {
			t.Fatalf("svc.Finalize after downgrade = %v, want %v", err, artifact.ErrQuota)
		}
		blockedCommands := []struct {
			name    string
			command artifact.CatalogCommand
		}{
			{
				name: "put_object",
				command: artifact.CatalogCommand{
					CatalogScope: inFlightScope,
					Operation:    "put_object",
					UploadID:     rawInFlight.ArtifactID,
					Object: artifact.CatalogObject{
						Object: artifact.Object{
							ID:        artifact.NewID("object"),
							Sequence:  1,
							MediaType: "text/plain; charset=utf-8",
							Size:      int64(len("blocked object")),
							SHA256:    artifact.Digest([]byte("blocked object")),
						},
					},
				},
			},
			{
				name: "begin_object_write",
				command: artifact.CatalogCommand{
					CatalogScope: inFlightScope,
					Operation:    "begin_object_write",
					UploadID:     rawInFlight.ArtifactID,
					Object: artifact.CatalogObject{
						Object:  inFlightObj.Object,
						WriteID: artifact.NewID("write"),
					},
				},
			},
			{
				name: "prepare_manifest",
				command: artifact.CatalogCommand{
					CatalogScope: inFlightScope,
					Operation:    "prepare_manifest",
					UploadID:     rawInFlight.ArtifactID,
					Intent: artifact.CatalogIntent{
						ID:            artifact.NewID("intent"),
						Revision:      1,
						ManifestState: "complete",
						SHA256:        artifact.Digest([]byte("blocked manifest")),
						Bytes:         int64(len("blocked manifest")),
					},
				},
			},
			{
				name: "begin_manifest_write",
				command: artifact.CatalogCommand{
					CatalogScope: inFlightScope,
					Operation:    "begin_manifest_write",
					UploadID:     rawInFlight.ArtifactID,
					Intent: artifact.CatalogIntent{
						ID:      preparedIntent.Intent.ID,
						WriteID: artifact.NewID("write"),
					},
				},
			},
			{
				name: "commit",
				command: artifact.CatalogCommand{
					CatalogScope: inFlightScope,
					Operation:    "commit",
					UploadID:     rawInFlight.ArtifactID,
					Manifest: artifact.CatalogManifest{
						Reference: artifact.Reference{
							SchemaVersion: 1,
							Scope:         rawInFlight.Scope,
							ServiceID:     serviceID,
							ArtifactID:    rawInFlight.ArtifactID,
							ManifestID:    artifact.NewID("manifest"),
							Revision:      1,
							SHA256:        preparedIntent.Intent.SHA256,
							Kind:          "log",
							State:         "complete",
							Bytes:         inFlightObj.Size,
							Objects:       1,
							ExpiresAt:     rawInFlight.ExpiresAt,
						},
						BodyKey:           preparedIntent.Intent.BodyKey,
						BodyBytes:         preparedIntent.Intent.Bytes,
						CreatedAt:         rawInFlight.CreatedAt,
						RetentionPolicyID: artPolicy.ID,
					},
				},
			},
		}
		for _, tc := range blockedCommands {
			if _, err := remoteCatalog.Execute(t.Context(), tc.command); !errors.Is(err, artifact.ErrQuota) {
				t.Fatalf("catalog %s after downgrade = %v, want %v", tc.name, err, artifact.ErrQuota)
			}
		}
		if _, err := remoteCatalog.Execute(t.Context(), artifact.CatalogCommand{
			CatalogScope: inFlightScope,
			Operation:    "unknown_write",
		}); !errors.Is(err, artifact.ErrInvalid) {
			t.Fatalf("catalog unknown_write after downgrade = %v, want %v", err, artifact.ErrInvalid)
		}
	})

	t.Run("preserves_authorization_and_tenant_isolation", func(t *testing.T) {
		forgedReservation := baseReservation("forged-after-downgrade", "log")
		forgedReservation.FencingToken = int64(lease.FencingToken) + 999
		forgedReserve := artifact.CatalogCommand{
			CatalogScope: artifact.CatalogScope{OrganizationID: string(org), ProjectID: string(project.ID), ServiceID: serviceID},
			Operation:    "reserve",
			Upload: artifact.Upload{
				ArtifactID:  artifact.NewID("artifact"),
				Reservation: forgedReservation,
			},
		}
		if _, err := remoteCatalog.Execute(t.Context(), forgedReserve); !errors.Is(err, artifact.ErrDenied) {
			t.Fatalf("forged lease reserve after downgrade = %v, want %v", err, artifact.ErrDenied)
		}
		foreignCatalog := &artifact.RemoteCatalog{
			Hub: &artifact.RemoteHub{
				Origin:         hubServer.URL,
				OrganizationID: string(org),
				ServiceID:      serviceID,
				PublisherToken: func() string { return otherPublisher.Token },
				Client:         httpClient,
			},
		}
		if _, err := foreignCatalog.Execute(t.Context(), artifact.CatalogCommand{
			CatalogScope: artifact.CatalogScope{OrganizationID: string(org), ServiceID: serviceID},
			Operation:    "usage",
		}); !errors.Is(err, artifact.ErrDenied) {
			t.Fatalf("foreign tenant catalog read = %v, want %v", err, artifact.ErrDenied)
		}
	})

	t.Run("allows_reads_of_unexpired_artifacts", func(t *testing.T) {
		_, gotBytes, err := svc.ReadObject(t.Context(), keepUpload.ArtifactID, keepRef.Revision, keepObj.ID)
		if err != nil {
			t.Fatalf("ReadObject after downgrade: %v", err)
		}
		if !bytes.Equal(gotBytes, keepPayload) {
			t.Fatalf("ReadObject bytes = %q, want %q", gotBytes, keepPayload)
		}
		if _, err := svc.Usage(t.Context()); err != nil {
			t.Fatalf("Usage after downgrade: %v", err)
		}
	})

	t.Run("allows_explicit_deletion", func(t *testing.T) {
		deleteObjKey := string(org) + "/" + string(project.ID) + "/" + serviceID + "/" + deleteUpload.ArtifactID + "/" + deleteObj.ID
		if !storage.Has(deleteObjKey) {
			t.Fatalf("expected object %s in storage before delete", deleteObjKey)
		}
		if err := svc.Delete(t.Context(), deleteUpload.ArtifactID); err != nil {
			t.Fatalf("Delete after downgrade: %v", err)
		}
		deletedState, err := svc.Upload(t.Context(), deleteUpload.ArtifactID)
		if err != nil || deletedState.State != "deleted" {
			t.Fatalf("Upload state after Delete = %q (err=%v), want deleted", deletedState.State, err)
		}
		if storage.Has(deleteObjKey) {
			t.Fatalf("object %s still in storage after delete", deleteObjKey)
		}
	})

	t.Run("allows_retention_cleanup", func(t *testing.T) {
		clock.Advance(2 * time.Minute)
		if err := svc.Maintain(t.Context()); err != nil {
			t.Fatalf("Maintain for abandoned log after downgrade: %v", err)
		}
		abandonedState, err := svc.Upload(t.Context(), abandonedLog.ArtifactID)
		if err != nil || abandonedState.State != "interrupted" {
			t.Fatalf("abandoned log state = %q (err=%v), want interrupted", abandonedState.State, err)
		}

		keepObjKey := string(org) + "/" + string(project.ID) + "/" + serviceID + "/" + keepUpload.ArtifactID + "/" + keepObj.ID
		clock.Advance(2 * time.Hour)
		if err := svc.Maintain(t.Context()); err != nil {
			t.Fatalf("Maintain for expired artifact after downgrade: %v", err)
		}
		expiredState, err := svc.Upload(t.Context(), keepUpload.ArtifactID)
		if err != nil || expiredState.State != "deleted" {
			t.Fatalf("expired upload state = %q (err=%v), want deleted", expiredState.State, err)
		}
		if storage.Has(keepObjKey) {
			t.Fatalf("expired object %s still in storage after retention cleanup", keepObjKey)
		}
	})
}
