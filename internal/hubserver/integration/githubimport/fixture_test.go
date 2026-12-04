package githubimport_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/auth"
	"github.com/digitaldrywood/detent/internal/hubmaintenance"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/githubcontract"
	"github.com/digitaldrywood/detent/internal/hubserver/githubimport"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/internal/hubdeps"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const githubBatchMaintenanceLimit = 100

type memoryRunDetails struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (m *memoryRunDetails) StoreDetail(_ context.Context, organization string, data []byte) (attachment.ArchiveReference, error) {
	ref, _, err := attachment.PrepareArchive(organization, 1, bytes.NewReader(data))
	if err != nil {
		return ref, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.data == nil {
		m.data = map[string][]byte{}
	}
	m.data[ref.Key] = bytes.Clone(data)
	return ref, nil
}

func (m *memoryRunDetails) ReadDetail(_ context.Context, organization string, ref attachment.ArchiveReference) ([]byte, error) {
	if ref.Validate(organization) != nil {
		return nil, attachment.ErrInvalid
	}
	m.mu.Lock()
	data, ok := m.data[ref.Key]
	m.mu.Unlock()
	if !ok {
		return nil, artifact.ErrMissing
	}
	return bytes.Clone(data), nil
}

type recordingOutboxBackend struct {
	mu    sync.Mutex
	calls []githubcontract.OutboxItem
}

func (r *recordingOutboxBackend) Execute(_ context.Context, item githubcontract.OutboxItem) error {
	r.mu.Lock()
	r.calls = append(r.calls, item)
	r.mu.Unlock()
	return nil
}

func (r *recordingOutboxBackend) VerifyAndExecute(ctx context.Context, item githubcontract.OutboxItem) error {
	return r.Execute(ctx, item)
}

type testGitHubBatchRecord struct {
	tracker.GitHubBatch
	RequireAdminKey  bool                           `json:"require_admin_key,omitempty"`
	Issuer           *hubscope.OperatorChatIdentity `json:"issuer,omitempty"`
	FallbackRunnerID string                         `json:"fallback_runner_id,omitempty"`
}

type batchFixture struct {
	commandToken  string
	sessionCookie string
	provider      *hubfixture.HostedProvider
	hosted        *hubfixture.Hosted
	hubfixture.Native
	runner   hubtest.SeededRunner
	details  *memoryRunDetails
	batch    *tracker.GitHubBatch
	sequence int
	backend  *batchSourceFixture
	clock    *hubtest.Clock
}

type batchSourceFixture struct {
	mu             sync.Mutex
	pages          map[string]tracker.GitHubDiscoveryPage
	snapshots      map[int]tracker.GitHubIssueSnapshot
	failures       map[int]error
	discoveryError error
	discoveryGaps  bool
	partial        map[int]bool
	calls          []githubcontract.GitHubImportRequest
	beforeFetch    func(githubcontract.GitHubImportRequest)
	customFetch    func(context.Context, githubcontract.GitHubImportRequest) (githubcontract.GitHubImportPage, error)
}

func (backend *batchSourceFixture) FetchImportPage(ctx context.Context, request githubcontract.GitHubImportRequest) (githubcontract.GitHubImportPage, error) {
	backend.mu.Lock()
	backend.calls = append(backend.calls, request)
	hook := backend.beforeFetch
	custom := backend.customFetch
	backend.mu.Unlock()
	if hook != nil {
		hook(request)
	}
	if custom != nil {
		return custom(ctx, request)
	}
	if err := ctx.Err(); err != nil {
		return githubcontract.GitHubImportPage{}, err
	}
	backend.mu.Lock()
	defer backend.mu.Unlock()
	if request.Stage == "batch" {
		if backend.discoveryError != nil {
			return githubcontract.GitHubImportPage{}, backend.discoveryError
		}
		page, ok := backend.pages[request.Discovery.Cursor]
		if !ok {
			return githubcontract.GitHubImportPage{}, errors.New("unexpected discovery cursor")
		}
		if backend.discoveryGaps {
			return githubcontract.GitHubImportPage{BatchPage: &page, Gaps: []string{"partial page"}}, nil
		}
		return githubcontract.GitHubImportPage{BatchPage: &page}, nil
	}
	if backend.partial[request.IssueNumber] {
		return githubcontract.GitHubImportPage{Gaps: []string{"partial discussion"}}, nil
	}
	if err := backend.failures[request.IssueNumber]; err != nil {
		return githubcontract.GitHubImportPage{}, err
	}
	snapshot, ok := backend.snapshots[request.IssueNumber]
	if !ok {
		return githubcontract.GitHubImportPage{}, errors.New("source context unavailable")
	}
	switch request.Stage {
	case "issue":
		return githubcontract.GitHubImportPage{Issue: &githubcontract.IssueSource{Number: request.IssueNumber, URL: snapshot.URL, NodeID: snapshot.Provenance.ExternalID, Title: snapshot.Title, Body: snapshot.Body, AuthorID: snapshot.Provenance.AuthorID, CreatedAt: snapshot.Provenance.CreatedAt, UpdatedAt: snapshot.Provenance.UpdatedAt}}, nil
	case "comments":
		start := 0
		if request.Cursor != "" {
			var err error
			start, err = strconv.Atoi(request.Cursor)
			if err != nil {
				return githubcontract.GitHubImportPage{}, err
			}
		}
		page := githubcontract.GitHubImportPage{}
		for _, comment := range snapshot.Comments[start:min(start+30, len(snapshot.Comments))] {
			page.Records = append(page.Records, githubcontract.GitHubImportRecord{Kind: "comment", Body: comment.Body, Provenance: comment.Provenance})
		}
		if start+30 < len(snapshot.Comments) {
			page.NextCursor = strconv.Itoa(start + 30)
		}
		return page, nil
	}
	return githubcontract.GitHubImportPage{}, errors.New("unexpected import stage")
}

func newBatchSourceFixture() *batchSourceFixture {
	return &batchSourceFixture{
		pages:     map[string]tracker.GitHubDiscoveryPage{},
		snapshots: map[int]tracker.GitHubIssueSnapshot{},
		failures:  map[int]error{},
		partial:   map[int]bool{},
	}
}

func newBatchFixture(t *testing.T) *batchFixture {
	t.Helper()
	return newBatchFixtureWith(t, true, nil)
}

func newWorkerBatchFixture(t *testing.T) *batchFixture {
	t.Helper()
	return newBatchFixtureWith(t, false, nil)
}

func noBackgroundMaintenanceDeps() hubdeps.Deps {
	return hubdeps.Deps{
		RunMaintenance: func(context.Context, *hubmaintenance.Scheduler, func(error)) error { return nil },
	}
}

func newBatchFixtureWith(t *testing.T, withBackend bool, configure func(*hubfixture.Config)) *batchFixture {
	t.Helper()
	clock := hubtest.NewClock(time.Now().UTC().Add(24 * time.Hour).Truncate(time.Microsecond))
	details := &memoryRunDetails{}
	backend := newBatchSourceFixture()
	cfg := hubfixture.Config{
		RunDetails: details,
		Clock:      clock.Now,
	}
	if withBackend {
		cfg.ImportBackend = backend
	}
	if configure != nil {
		configure(&cfg)
	}
	h := hubfixture.OpenDeps(t, cfg, noBackgroundMaintenanceDeps())
	native := hubfixture.NewNative(t, h, h.Primary, "Example batch")
	f := configureBatchFixture(t, native, backend, details, clock)
	return f
}

func configureBatchFixture(t *testing.T, native hubfixture.Native, backend *batchSourceFixture, details *memoryRunDetails, clock *hubtest.Clock) *batchFixture {
	t.Helper()
	if err := native.Hub.Repository.WriteTenant(t.Context(), native.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
		project, err := writer.ProjectRecord(t.Context(), native.Project.ID)
		if err != nil {
			return err
		}
		project.Settings.RepositoryEnabled = true
		project.Settings.Repository, project.Settings.CheckoutRepository, project.Settings.Intake = "example-org/example-project", "example-org/example-project", "manual"
		project.States = hubrecords.NativeTriageStates(append(project.States, tracker.NativeState{Name: "Backlog", OperatorOnly: true, Transitions: []string{"Todo"}}, tracker.NativeState{Name: "Blocked", Transitions: []string{"Todo", "Backlog"}}))
		_, err = writer.UpdateProjectRecord(t.Context(), project)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	runner := hubtest.Runner(t, native.Hub.Repository, native.Project.OrganizationID, hubtest.RunnerOptions{
		Projects:    []tracker.ProjectID{native.Project.ID},
		Operations:  []string{runnerauth.Read, runnerauth.Heartbeat},
		DisplayName: "runner",
		Capacity:    1,
		Now:         clock.Now(),
	})
	fixture := &batchFixture{Native: native, runner: runner, backend: backend, details: details, clock: clock}
	fixture.heartbeat(t)
	return fixture
}

func newHostedBatchFixture(t *testing.T, withBackend bool, plans ...*hostedplans.HostedPlansConfig) *batchFixture {
	t.Helper()
	return newHostedBatchFixtureWithURL(t, withBackend, "https://hub.example.test", plans...)
}

func newHostedBatchFixtureWithURL(t *testing.T, withBackend bool, publicURL string, plans ...*hostedplans.HostedPlansConfig) *batchFixture {
	t.Helper()
	clock := hubtest.NewClock(time.Now().UTC().Add(24 * time.Hour).Truncate(time.Microsecond))
	details := &memoryRunDetails{}
	backend := newBatchSourceFixture()
	provider := hubfixture.NewHostedSecurityProvider()
	hostedCfg := &hostedplans.HostedConfig{
		OrganizationID:       "org_first",
		WorkOSOrganizationID: "provider_org_first",
		PublicURL:            publicURL,
		Provider:             provider,
	}
	if len(plans) > 0 && plans[0] != nil {
		hostedCfg.Plans = plans[0]
	}
	cfg := hubfixture.Config{
		RunDetails:                 details,
		Clock:                      clock.Now,
		Hosted:                     hostedCfg,
		WebhookMaintenanceInterval: 24 * time.Hour,
	}
	if withBackend {
		cfg.ImportBackend = backend
	}
	h := hubfixture.OpenHosted(t, hubserver.WithDeps(cfg, noBackgroundMaintenanceDeps()))
	owner := h.User(t, "org_first", "owner", "owner@example.test", "", "")
	native := hubfixture.NewNative(t, h.Hub, h.Primary, "Example hosted batch")
	h.Grant(t, owner, native.Project.ID, true, false)
	f := configureBatchFixture(t, native, backend, details, clock)
	f.provider = provider
	f.hosted = h
	return f
}

func (f *batchFixture) maintain(t *testing.T, ctx context.Context) error {
	t.Helper()
	return runGitHubIntakeMaintenance(t, f.Hub.Service, ctx)
}

func runGitHubIntakeMaintenance(t *testing.T, service *hubserver.Service, ctx context.Context) error {
	t.Helper()
	for _, feature := range service.ReadModelMaintenanceFeatures() {
		if feature.Name == "github-intake" {
			tenant := service.MaintenanceTenant()
			budget := hubmaintenance.Budget{Items: 1, Bytes: feature.Bytes}
			_, err := feature.Step(budget.Context(ctx, tenant), tenant, budget)
			return err
		}
	}
	t.Fatal("github-intake maintenance feature not found")
	return nil
}

func (f *batchFixture) refresh(t *testing.T) {
	t.Helper()
	token := f.commandToken
	if token == "" {
		token = hubfixture.AdminToken
	}
	var response *httptest.ResponseRecorder
	if f.sessionCookie != "" {
		req := httptest.NewRequest(http.MethodGet, f.Base+"/onboarding/issue-intake", nil).WithContext(t.Context())
		req.AddCookie(&http.Cookie{Name: hubfixture.HostedCookie, Value: f.sessionCookie})
		response = httptest.NewRecorder()
		f.Hub.Handler().ServeHTTP(response, req)
	} else {
		response = hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, f.Base+"/onboarding/issue-intake", token, nil)
	}
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var view githubimport.BatchView
	hubfixture.Decode(t, response, &view)
	f.batch = view.Batch
}

func (f *batchFixture) advanceNoRefresh(t *testing.T, ctx context.Context) error {
	t.Helper()
	if f.Hub.Config.ImportBackend == nil {
		cfg := f.Hub.Config
		cfg.ImportBackend = f.backend
		service, err := hubserver.Open(t.Context(), cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = service.Close() }()
		return runGitHubIntakeMaintenance(t, service, ctx)
	}
	return f.maintain(t, ctx)
}

func (f *batchFixture) advance(t *testing.T) error {
	t.Helper()
	err := f.advanceNoRefresh(t, t.Context())
	f.refresh(t)
	return err
}

func (f *batchFixture) advanceWithContext(t *testing.T, ctx context.Context) error {
	t.Helper()
	err := f.advanceNoRefresh(t, ctx)
	f.refresh(t)
	return err
}

func (f *batchFixture) command(t *testing.T, request tracker.GitHubBatchCommand, status int) {
	t.Helper()
	f.sequence++
	request.IdempotencyKey = fmt.Sprint("command-", f.sequence)
	if f.batch != nil {
		request.Revision = f.batch.Revision
	}
	token := f.commandToken
	if token == "" {
		token = hubfixture.AdminToken
	}
	var response *httptest.ResponseRecorder
	if f.sessionCookie != "" {
		raw, err := json.Marshal(request)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, f.Base+"/onboarding/issue-intake", bytes.NewReader(raw)).WithContext(t.Context())
		req.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
		req.Header.Set("X-CSRF-Token", hubfixture.HostedCSRF(f.sessionCookie))
		req.AddCookie(&http.Cookie{Name: hubfixture.HostedCookie, Value: f.sessionCookie})
		response = httptest.NewRecorder()
		f.Hub.Handler().ServeHTTP(response, req)
	} else {
		response = hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/onboarding/issue-intake", token, request)
	}
	hubfixture.RequireStatus(t, response, status)
	if status == http.StatusOK {
		var view githubimport.BatchView
		hubfixture.Decode(t, response, &view)
		f.batch = view.Batch
	}
}

func (f *batchFixture) heartbeat(t *testing.T) *tracker.GitHubBatchTask {
	t.Helper()
	response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/machines/"+string(f.runner.Identity.MachineID)+"/heartbeat", f.runner.Credential.Token, map[string]any{"version": "test", "capacity": 1, "display_name": "runner", "checkout_repository": "example-org/example-project", "local_checks": runnerauth.LocalChecks{Checkout: "passed", Doctor: "passed", Provider: "passed", ProviderKinds: []string{"codex"}}})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var routing runnerauth.RoutingSnapshot
	hubfixture.Decode(t, response, &routing)
	return routing.GitHubIntake
}

func previewIssue(number int, closed bool) tracker.GitHubIssuePreview {
	return tracker.GitHubIssuePreview{Number: number, ID: fmt.Sprint("I_", number), URL: fmt.Sprintf("https://github.com/example-org/example-project/issues/%d", number), Title: fmt.Sprint("Source ", number), Body: "Preview", Closed: closed, Labels: []string{"enhancement"}}
}

func linkedSnapshot() tracker.GitHubIssueSnapshot {
	created := time.Date(2026, time.October, 1, 10, 0, 0, 0, time.UTC)
	updated := created.Add(time.Hour)
	return tracker.GitHubIssueSnapshot{
		URL:   "https://github.com/example-org/example-project/issues/12",
		Title: "Linked source issue",
		Body:  "Linked source body" + hubfixture.IssueContractSections,
		Provenance: tracker.Provenance{
			Provider:   "github",
			ExternalID: "I_12",
			AuthorID:   "example-author",
			CreatedAt:  created,
			UpdatedAt:  updated,
			ObservedAt: updated,
		},
		Comments: []tracker.GitHubIssueComment{{
			Body: "Imported discussion comment",
			Provenance: tracker.Provenance{
				Provider:   "github",
				ExternalID: "C_12",
				AuthorID:   "example-commenter",
				CreatedAt:  created,
				UpdatedAt:  updated,
				ObservedAt: updated,
			},
		}},
	}
}

func batchSnapshot(number int) tracker.GitHubIssueSnapshot {
	snapshot := linkedSnapshot()
	snapshot.URL = previewIssue(number, false).URL
	snapshot.Provenance.ExternalID = previewIssue(number, false).ID
	snapshot.Comments[0].Provenance.ExternalID = fmt.Sprint("C_", number)
	return snapshot
}

func (f *batchFixture) preview(t *testing.T, closed bool) {
	t.Helper()
	f.backend.pages[""] = tracker.GitHubDiscoveryPage{Total: 3, Issues: []tracker.GitHubIssuePreview{previewIssue(12, false), previewIssue(13, closed), previewIssue(14, false)}}
	for _, number := range []int{12, 13, 14} {
		f.backend.snapshots[number] = batchSnapshot(number)
	}
	f.command(t, tracker.GitHubBatchCommand{Action: "discover", IncludeClosed: closed}, http.StatusOK)
	if !f.batch.HubOwned || f.heartbeat(t) != nil {
		t.Fatalf("batch escaped Hub ownership: %+v", f.batch)
	}
	if err := f.advance(t); err != nil {
		t.Fatal(err)
	}
	if f.batch.Status != "preview" || len(f.batch.Page.Issues) != 3 {
		t.Fatalf("preview=%+v", f.batch)
	}
}

func (f *batchFixture) issue(t *testing.T, id tracker.NativeWorkItemID) tracker.NativeIssue {
	t.Helper()
	token := f.Token
	if f.commandToken != "" {
		token = f.commandToken
	}
	response := hubfixture.Request(t, f.Hub.Handler(), http.MethodGet, f.Base+"/work-items/"+string(id), token, nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	return issue
}

func (f *batchFixture) itemCount(t *testing.T) int {
	t.Helper()
	count := 0
	var after int64
	for {
		var rows []corestore.WorkItem
		if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
			var err error
			rows, err = reader.WorkItems(t.Context(), f.Project.ID, after, 200)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		count += len(rows)
		if len(rows) < 200 {
			return count
		}
		after = rows[len(rows)-1].ID
	}
}

func (f *batchFixture) commentCount(t *testing.T, id tracker.NativeWorkItemID) int {
	t.Helper()
	var rows []corestore.Comment
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(reader tenantstore.Reader) error {
		var err error
		rows, err = reader.SelectComments(t.Context(), f.Project.ID, id, 0, false, 200)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return len(rows)
}

func (f *batchFixture) loadBatchState(t *testing.T) *testGitHubBatchRecord {
	t.Helper()
	var row projectstore.IntakeBatch
	if err := f.Hub.Repository.ReadTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		row, err = r.(projectstore.IntakeBatchReader).ProjectIntakeBatch(t.Context(), f.Project.ID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := eventstore.NewContent(f.details).Receipt(t.Context(), row.Payload)
	if err != nil {
		t.Fatal(err)
	}
	var batch testGitHubBatchRecord
	if err := json.Unmarshal(raw, &batch); err != nil {
		t.Fatal(err)
	}
	return &batch
}

func (f *batchFixture) save(t *testing.T) {
	t.Helper()
	current := f.loadBatchState(t)
	record := testGitHubBatchRecord{
		GitHubBatch:      *f.batch,
		RequireAdminKey:  current.RequireAdminKey,
		Issuer:           current.Issuer,
		FallbackRunnerID: current.FallbackRunnerID,
	}
	expected := record.Revision
	record.Revision++
	f.batch.Revision = record.Revision
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := eventstore.NewContent(f.details).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: f.Project.OrganizationID}, raw)
	if err != nil {
		t.Fatal(err)
	}
	row := projectstore.IntakeBatch{
		ProjectID: f.Project.ID,
		ID:        record.ID,
		Revision:  record.Revision,
		Status:    record.Status,
		HubOwned:  record.HubOwned,
		Payload:   payload,
	}
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Background, func(w tenantstore.Writer) error {
		return w.(projectstore.IntakeBatchWriter).SaveProjectIntakeBatch(t.Context(), row, expected)
	}); err != nil {
		t.Fatal(err)
	}
}

func (f *batchFixture) reopen(t *testing.T, mutateCfg func(*hubfixture.Config)) {
	t.Helper()
	cfg := f.Hub.Config
	if mutateCfg != nil {
		mutateCfg(&cfg)
	}
	service, err := hubserver.Open(t.Context(), hubserver.WithDeps(cfg, noBackgroundMaintenanceDeps()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	f.Hub.Service = service
	f.Hub.Config = cfg
	f.refresh(t)
}

func (f *batchFixture) restart(t *testing.T) {
	t.Helper()
	f.reopen(t, nil)
}

func (f *batchFixture) report(t *testing.T, request tracker.GitHubBatchResult, status int) tracker.GitHubBatchReceipt {
	t.Helper()
	f.sequence++
	if request.IdempotencyKey == "" {
		request.IdempotencyKey = fmt.Sprint("worker-result-", f.sequence)
	}
	request.BatchID, request.Revision = f.batch.ID, f.batch.Revision
	response := hubfixture.Request(t, f.Hub.Handler(), http.MethodPost, f.Base+"/onboarding/issue-intake/result", f.runner.Credential.Token, request)
	hubfixture.RequireStatus(t, response, status)
	var receipt tracker.GitHubBatchReceipt
	if status == http.StatusOK {
		hubfixture.Decode(t, response, &receipt)
		f.refresh(t)
		if receipt.Revision != f.batch.Revision || receipt.Status != f.batch.Status {
			t.Fatalf("worker receipt lost batch checkpoint: %+v batch=%+v", receipt, f.batch)
		}
	}
	return receipt
}

func (f *batchFixture) workerPreview(t *testing.T) {
	t.Helper()
	f.command(t, tracker.GitHubBatchCommand{Action: "discover", RunnerID: f.runner.Identity.RunnerID}, http.StatusOK)
	task := f.heartbeat(t)
	if task == nil || task.Discovery == nil || task.BatchID != f.batch.ID {
		t.Fatalf("worker discovery missing: %+v", task)
	}
	f.report(t, tracker.GitHubBatchResult{Page: &tracker.GitHubDiscoveryPage{Total: 3, Issues: []tracker.GitHubIssuePreview{previewIssue(12, false), previewIssue(13, false), previewIssue(14, false)}}}, http.StatusOK)
}

func seedBatchServiceKey(t *testing.T, f *batchFixture, ttl ...time.Duration) string {
	t.Helper()
	token := hubapi.NewID("service_token")
	id := hubapi.NewID("service")
	now := f.Hub.Config.Clock()
	lifetime := 24 * time.Hour
	if len(ttl) != 0 {
		lifetime = ttl[0]
	}
	expires := now.Add(lifetime)
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
		member, err := writer.AccessMember(t.Context(), "user_"+string(f.Project.OrganizationID))
		if err != nil {
			return err
		}
		if err := writer.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: f.Project.OrganizationID, ID: id, Name: "Example intake service " + id, Hash: apikey.HashToken(token), Scope: "operator", Kind: "service", KeyScope: "admin", UserID: member.UserID, MembershipID: member.MembershipID, NativeOnly: true, ProjectAccess: "selected", CreatedAt: now, UpdatedAt: now, ExpiresAt: &expires}); err != nil {
			return err
		}
		return writer.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.Project.OrganizationID, TokenID: id, ProjectID: f.Project.ID})
	}); err != nil {
		t.Fatal(err)
	}
	return token
}

func seedBatchPersonalWriteKey(t *testing.T, f *batchFixture) string {
	t.Helper()
	token := hubapi.NewID("personal_token")
	id := hubapi.NewID("personal")
	now := f.Hub.Config.Clock()
	expires := now.Add(24 * time.Hour)
	if err := f.Hub.Repository.WriteTenant(t.Context(), f.Project.OrganizationID, corestore.Serving, func(writer tenantstore.Writer) error {
		member, err := writer.AccessMember(t.Context(), "user_"+string(f.Project.OrganizationID))
		if err != nil {
			return err
		}
		if err := writer.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: f.Project.OrganizationID, ID: id, Name: "Example personal write key", Hash: apikey.HashToken(token), Scope: "operator", Kind: "personal", KeyScope: "write", UserID: member.UserID, MembershipID: member.MembershipID, NativeOnly: true, ProjectAccess: "selected", CreatedAt: now, UpdatedAt: now, ExpiresAt: &expires}); err != nil {
			return err
		}
		return writer.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.Project.OrganizationID, TokenID: id, ProjectID: f.Project.ID})
	}); err != nil {
		t.Fatal(err)
	}
	return token
}

func createBatchSession(t *testing.T, f *batchFixture) string {
	t.Helper()
	now := f.Hub.Config.Clock()
	subject := "user_" + string(f.Project.OrganizationID)
	identity := auth.Identity{
		Subject:       subject,
		Email:         "operator@example.test",
		EmailVerified: true,
		Hosted: &auth.HostedIdentity{
			Subject:        subject,
			OrganizationID: f.Hub.Config.Hosted.WorkOSOrganizationID,
			SessionID:      "session_" + string(f.Project.ID),
			CreatedAt:      now,
			ExpiresAt:      now.Add(24 * time.Hour),
		},
	}
	return f.hosted.Session(t, identity)
}

func openSecondHostedBatchFixture(t *testing.T, first *batchFixture, withBackend bool, publicURL string) *batchFixture {
	t.Helper()
	const org = tracker.OrganizationID("org_first_second")
	const providerOrg = "provider_org_first_second"
	hosted := &hostedplans.HostedConfig{
		OrganizationID:       string(org),
		WorkOSOrganizationID: providerOrg,
		PublicURL:            publicURL,
		Provider:             first.provider,
	}
	now := first.clock.Now().UTC().Truncate(time.Microsecond)
	deployment, generation := hosted.Deployment()
	repo := hubtest.RepositoryOn(t, first.Hub.Admin, hubtest.WithClock(first.clock.Now))
	if err := repo.WriteTenant(t.Context(), org, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessOrganization(t.Context(), accessstore.Organization{OrganizationID: org, Name: "Second hosted organization", Slug: "second-hosted-org", CreatedAt: now}); err != nil {
			return err
		}
		if err := w.AddAccessOrganizationSlug(t.Context(), "second-hosted-org"); err != nil {
			return err
		}
		return w.CreateAccessTenant(t.Context(), accessstore.Tenant{OrganizationID: org, ProviderID: providerOrg, BootstrapSubject: hosted.BootstrapSubject, Deployment: deployment, PublicURL: publicURL, AllocationGeneration: generation})
	}); err != nil {
		t.Fatal(err)
	}
	hubfixture.SeedAdmin(t, repo, org, hubfixture.AdminToken, now)
	backend := newBatchSourceFixture()
	cfg := first.Hub.Config
	cfg.Hosted = hosted
	cfg.TenantRepository = repo
	cfg.AccessRepository = repo
	cfg.BillingRepository = repo
	if withBackend {
		cfg.ImportBackend = backend
	} else {
		cfg.ImportBackend = nil
	}
	service, err := hubserver.Open(t.Context(), hubserver.WithDeps(cfg, noBackgroundMaintenanceDeps()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = service.Close() })
	secondHub := &hubfixture.Hub{
		Service:    service,
		Config:     cfg,
		Admin:      first.Hub.Admin,
		Repository: repo,
		Primary:    org,
	}
	secondHosted := &hubfixture.Hosted{Hub: secondHub, Provider: first.provider}
	owner := secondHosted.User(t, "org_first_second", "owner", "owner2@example.test", "", "")
	native := hubfixture.NewNative(t, secondHub, org, "Example second batch")
	secondHosted.Grant(t, owner, native.Project.ID, true, false)
	f := configureBatchFixture(t, native, backend, first.details, first.clock)
	f.provider = first.provider
	f.hosted = secondHosted
	return f
}

func (f *batchFixture) prepareBatchRow(t *testing.T, projectID tracker.ProjectID, issuer *hubscope.OperatorChatIdentity, batch *tracker.GitHubBatch) projectstore.IntakeBatch {
	t.Helper()
	record := testGitHubBatchRecord{
		GitHubBatch: *batch,
		Issuer:      issuer,
	}
	raw, err := json.Marshal(record)
	if err != nil {
		t.Fatal(err)
	}
	payload, err := eventstore.NewContent(f.details).PrepareReceipt(t.Context(), eventstore.Receipt{OrganizationID: f.Project.OrganizationID}, raw)
	if err != nil {
		t.Fatal(err)
	}
	return projectstore.IntakeBatch{
		ProjectID: projectID,
		ID:        batch.ID,
		Revision:  batch.Revision,
		Status:    batch.Status,
		HubOwned:  batch.HubOwned,
		Payload:   payload,
	}
}
