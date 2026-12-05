package hubserver

import (
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workspacehub"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

var workspaceTestCapabilities = workspacesession.Capabilities{Files: true, Diff: true}

type workspaceWorkerIdentity = workspacehub.WorkerIdentity
type workspaceCheckout = workspacehub.Checkout
type workspaceBindResponse = workspacehub.BindResponse
type workspaceActionRunReport = workspacehub.ActionRunReport

type workspaceBindRequest struct {
	workspaceWorkerIdentity
	Capabilities workspacesession.Capabilities `json:"capabilities"`
	Isolation    string                        `json:"isolation,omitempty"`
}

func createsWorktree(record workspaceRecord, checkout workspaceCheckout) bool {
	return workspacehub.CreatesWorktree(workspacehub.Record(record), checkout)
}

func workspaceCapabilityNames(value workspacesession.Capabilities) []string {
	return workspacehub.CapabilityNames(value)
}

type workspaceFixture struct {
	nativeFixture
	ownerID string
	other   string
	otherID string
	policy  string
	issue   tracker.NativeIssue
}

func newWorkspaceFixture(t *testing.T, cfg *WorkspaceConfig, clocks ...func() time.Time) workspaceFixture {
	t.Helper()
	if cfg == nil {
		cfg = &WorkspaceConfig{Enabled: true}
	}
	config := Config{Workspace: cfg}
	if len(clocks) != 0 {
		config.Clock = clocks[0]
	}
	return workspaceFixtureOn(t, newDefaultNativeFixture(t, config))
}

func workspaceFixtureOn(t *testing.T, f nativeFixture) workspaceFixture {
	t.Helper()
	service := f.service
	credential, _, err := service.authenticateTenantAPIHash(t.Context(), f.project.OrganizationID, apikey.HashToken(f.token), "", "")
	if err != nil {
		t.Fatal(err)
	}
	ownerID := credential.ID
	token := hubapi.TokenResponse{ID: hubapi.NewID("credential"), Token: hubapi.NewID("token")}
	now := service.config.Clock().UTC().Truncate(time.Microsecond)
	if err := service.config.TenantRepository.WriteTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: f.project.OrganizationID, ID: token.ID, Name: "operator-workspace-other", Hash: apikey.HashToken(token.Token), Scope: "operator", NativeOnly: true, Kind: "service", ProjectAccess: "selected", CreatedAt: now, UpdatedAt: now}); err != nil {
			return err
		}
		return w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: f.project.OrganizationID, TokenID: token.ID, ProjectID: f.project.ID})
	}); err != nil {
		t.Fatal(err)
	}
	descriptor := hubTestPolicy()
	approveHubTestPolicy(t, service, f.base+"/policy", descriptor)
	return workspaceFixture{nativeFixture: f, ownerID: ownerID, other: token.Token, otherID: token.ID,
		policy: descriptor.ID, issue: f.create(t, "workspace-subject")}
}

func (f workspaceFixture) post(t *testing.T, token string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	filled := map[string]any{"idempotency_key": hubapi.NewID("wsk")}
	maps.Copy(filled, body)
	return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/workspaces", token, filled)
}

func (f workspaceFixture) opened(t *testing.T, token string, body map[string]any) workspacesession.Session {
	t.Helper()
	response := f.post(t, token, body)
	requireNativeStatus(t, response, http.StatusCreated)
	var session workspacesession.Session
	decodeHubResponse(t, response, &session)
	return session
}

func (f workspaceFixture) get(t *testing.T, token, id string) *httptest.ResponseRecorder {
	t.Helper()
	return performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/workspaces/"+id, token, nil)
}

func (f workspaceFixture) item(t *testing.T, workspaceID string) string {
	t.Helper()
	var item string
	if err := f.service.config.TenantRepository.ReadTenant(t.Context(), f.project.OrganizationID, corestore.Serving, func(r tenantstore.Reader) error {
		row, err := r.(postgres.WorkspaceReader).WorkspaceDispatchItem(t.Context(), f.project.ID, workspaceID)
		item = string(row.WorkItemID)
		return err
	}); err != nil {
		t.Fatalf("read workspace item for %s: %v", workspaceID, err)
	}
	return item
}

type workspaceRunnerFixture struct {
	workspaceFixture
	runner runnerFixture
}

func newWorkspaceRunnerFixture(t *testing.T) *workspaceRunnerFixture {
	t.Helper()
	return workspaceRunnerFixtureOn(t, newWorkspaceFixture(t, &WorkspaceConfig{Enabled: true, PersonMaxOpen: 50, PlanMaxOpen: 50}))
}

func workspaceRunnerFixtureOn(t *testing.T, f workspaceFixture) *workspaceRunnerFixture {
	t.Helper()
	r := prepareRunner(t, f.nativeFixture, runnerauth.Read, runnerauth.Collaborate, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	r.redemption.Capacity = 8
	r.enroll(t)
	report := map[string]any{"id": r.binding.MachineID, "hostname": "customer-host", "display_name": "Runner",
		"backend_isolation": r.redemption.BackendIsolation, "capacity": 8, "version": "test", "workspace_capabilities": workspaceTestCapabilities,
		"workspace_isolation": workspacesession.IsolationContainer}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/register", r.redemption.Credential, report), http.StatusOK)
	report["capacity_configuration"] = runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: f.service.config.Clock()}
	requireNativeStatus(t, performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/machines/"+string(r.binding.MachineID)+"/heartbeat", r.redemption.Credential, report), http.StatusOK)
	return &workspaceRunnerFixture{workspaceFixture: f, runner: r}
}

func (f *workspaceRunnerFixture) claim(t *testing.T, item string) tracker.NativeLease {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", f.runner.redemption.Credential,
		tracker.NativeClaim{PolicyID: f.policy, WorkItemID: tracker.NativeWorkItemID(item), MachineID: f.runner.binding.MachineID,
			SessionID: hubapi.NewID("session"), TTLSeconds: 600, ProtocolMajor: 2,
			Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}})
	requireNativeStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeHubResponse(t, response, &lease)
	return lease
}

func workspaceIdentity(lease tracker.NativeLease) workspaceWorkerIdentity {
	return workspaceWorkerIdentity{LeaseID: lease.ID, FencingToken: lease.FencingToken}
}

func (f *workspaceRunnerFixture) workerPost(t *testing.T, id, endpoint string, body any) *httptest.ResponseRecorder {
	t.Helper()
	return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/workspaces/"+id+"/worker/"+endpoint,
		f.runner.redemption.Credential, body)
}

func (f *workspaceRunnerFixture) requested(t *testing.T) (workspacesession.Session, tracker.NativeLease) {
	t.Helper()
	session := f.opened(t, f.token, map[string]any{"work_item_id": string(f.issue.WorkItemID)})
	return session, f.claim(t, f.item(t, session.ID))
}

func (f *workspaceRunnerFixture) bound(t *testing.T) (workspaceBindResponse, tracker.NativeLease) {
	t.Helper()
	session, lease := f.requested(t)
	response := f.workerPost(t, session.ID, "bind", workspaceBindRequest{
		workspaceWorkerIdentity: workspaceIdentity(lease), Capabilities: workspaceTestCapabilities,
		Isolation: workspacesession.IsolationContainer})
	requireNativeStatus(t, response, http.StatusOK)
	var bind workspaceBindResponse
	decodeHubResponse(t, response, &bind)
	return bind, lease
}

type relayFixture struct {
	nativeFixture
	mu               sync.Mutex
	clock            time.Time
	server           *httptest.Server
	runner           runnerFixture
	workspace        string
	lease            tracker.NativeLease
	item             string
	terminal         bool
	exec             bool
	readOnly         bool
	terminalDisabled bool
	noRecording      bool
	git              bool
}

func withExec(fixture *relayFixture) { fixture.exec = true }

const relayHubClockLag = time.Hour

func newRelayFixture(t *testing.T, options ...func(*relayFixture)) *relayFixture {
	t.Helper()
	fixture := &relayFixture{clock: time.Now().UTC().Truncate(time.Microsecond).Add(-relayHubClockLag)}
	for _, option := range options {
		option(fixture)
	}
	recording := !fixture.noRecording
	f := newDefaultNativeFixture(t, Config{
		Workspace: &WorkspaceConfig{Enabled: true,
			Terminal: WorkspaceTerminalConfig{
				Enabled: fixture.terminal && !fixture.terminalDisabled,
				Record:  &recording,
			}},
		Clock: func() time.Time {
			fixture.mu.Lock()
			defer fixture.mu.Unlock()
			return fixture.clock
		},
	})
	fixture.nativeFixture = f
	service := f.service
	policy := hubTestPolicy()
	approveHubTestPolicy(t, service, fixture.base+"/policy", policy)
	fixture.server = httptest.NewServer(service.echo)
	t.Cleanup(fixture.server.Close)

	fixture.runner = prepareRunner(t, fixture.nativeFixture, runnerauth.Read, runnerauth.Collaborate,
		runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events)
	fixture.runner.enroll(t)
	fixture.reportCapabilities(t, fixture.capabilities())

	issue := fixture.create(t, "subject")
	requires := []string{workspacesession.CapabilityFiles}
	if fixture.git {
		requires = append(requires, workspacesession.CapabilityGit)
	}
	fixture.workspace = fixture.open(t, map[string]any{
		"idempotency_key": "ws-1", "work_item_id": string(issue.WorkItemID), "requires": requires,
	})
	fixture.item = fixture.dispatchItem(t)
	fixture.lease = fixture.claim(t)
	fixture.bind(t)
	if fixture.readOnly {
		fixture.markReadOnly(t)
	}
	return fixture
}

func (f *relayFixture) capabilities() workspacesession.Capabilities {
	return workspacesession.Capabilities{
		Files: true, Diff: true, Terminal: f.terminal, Exec: f.exec, Git: f.git,
	}
}

func (f *relayFixture) markReadOnly(t *testing.T) {
	t.Helper()
	f.updateWorkspace(t, func(arg *postgres.WorkspaceUpdate) { arg.ReadOnly = true })
}

func (f *relayFixture) reportCapabilities(t *testing.T, capabilities workspacesession.Capabilities) {
	t.Helper()
	report := providercapacity.Report{Provider: "openai", Backend: "codex", AccountAlias: "relay",
		Models: []string{"test-model"}, MaxConcurrent: 4, Availability: "available", ObservedAt: f.at()}
	response := performHubAPIRequest(t, f.service, http.MethodPost,
		f.base+"/machines/"+string(f.runner.binding.MachineID)+"/heartbeat", f.runner.redemption.Credential,
		map[string]any{
			"display_name": "runner", "capacity": 8, "version": "test", "backend_isolation": f.runner.redemption.BackendIsolation,
			"provider_reports": []providercapacity.Report{report}, "workspace_capabilities": capabilities,
			"workspace_isolation":    workspacesession.IsolationContainer,
			"capacity_configuration": runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 8, ClientLimit: 8, RuntimeLimit: 8, Manageable: true, ObservedAt: f.at()},
		})
	requireNativeStatus(t, response, http.StatusOK)
}

func (f *relayFixture) at() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.clock
}

func (f *relayFixture) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.clock = f.clock.Add(d)
}

func (f *relayFixture) open(t *testing.T, body map[string]any) string {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/workspaces", f.token, body)
	requireNativeStatus(t, response, http.StatusCreated)
	var session workspacesession.Session
	decodeHubResponse(t, response, &session)
	return session.ID
}

func (f *relayFixture) dispatchItem(t *testing.T) string {
	t.Helper()
	var page claimstore.CandidatePage
	if err := f.service.AccessRead(t.Context(), f.project.OrganizationID, func(reader tenantstore.Reader) error {
		var err error
		page, err = reader.CandidatePage(t.Context(), claimstore.CandidateQuery{ProjectID: f.project.ID, WorkspaceLane: true, AvailableAt: f.at(), Limit: 1})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 {
		t.Fatalf("workspace dispatch candidates=%+v, want one", page.Items)
	}
	return string(page.Items[0].WorkItemID)
}

func (f *relayFixture) claim(t *testing.T) tracker.NativeLease {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/claims", f.runner.redemption.Credential,
		tracker.NativeClaim{PolicyID: hubTestPolicy().ID, WorkItemID: tracker.NativeWorkItemID(f.item),
			MachineID: f.runner.binding.MachineID, SessionID: "relay-session", TTLSeconds: 90, ProtocolMajor: 2,
			Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeWorkspaceCapability}})
	requireNativeStatus(t, response, http.StatusOK)
	var lease tracker.NativeLease
	decodeHubResponse(t, response, &lease)
	return lease
}

func (f *relayFixture) bind(t *testing.T) {
	t.Helper()
	identity := map[string]any{"lease_id": f.lease.ID, "fencing_token": strconv.FormatInt(int64(f.lease.FencingToken), 10)}
	body := map[string]any{
		"lease_id": identity["lease_id"], "fencing_token": identity["fencing_token"],
		"capabilities": f.capabilities(),
		"isolation":    workspacesession.IsolationContainer,
	}
	response := performHubAPIRequest(t, f.service, http.MethodPost,
		f.base+"/workspaces/"+f.workspace+"/worker/bind", f.runner.redemption.Credential, body)
	requireNativeStatus(t, response, http.StatusOK)
	body["state"] = workspacesession.StateReady
	body["head_sha"] = "abc123"
	response = performHubAPIRequest(t, f.service, http.MethodPost,
		f.base+"/workspaces/"+f.workspace+"/worker/heartbeat", f.runner.redemption.Credential, body)
	requireNativeStatus(t, response, http.StatusOK)
}

func (f *relayFixture) ticket(t *testing.T) string {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost,
		f.base+"/workspaces/"+f.workspace+"/relay-tickets", f.token, map[string]any{})
	requireNativeStatus(t, response, http.StatusCreated)
	var minted workspaceRelayTicketResponse
	decodeHubResponse(t, response, &minted)
	return minted.Ticket
}

func (f *relayFixture) socketURL(path string) string {
	return "ws" + strings.TrimPrefix(f.server.URL, "http") + path
}

func (f *relayFixture) dialPerson(t *testing.T) *relayClient {
	t.Helper()
	ticket := f.ticket(t)
	url := f.socketURL(f.base + "/workspaces/" + f.workspace + "/relay?ticket=" + ticket)
	before := f.attachedConnections()
	client := f.dial(t, url, http.Header{"Authorization": {"Bearer " + f.token}})
	f.awaitAttached(t, before)
	return client
}

func (f *relayFixture) dialRunner(t *testing.T) *relayClient {
	t.Helper()
	url := f.socketURL(f.base + "/workspaces/" + f.workspace + "/worker/relay")
	before := f.attachedConnections()
	client := f.dial(t, url, http.Header{
		"Authorization":          {"Bearer " + f.runner.redemption.Credential},
		"X-Detent-Lease":         {string(f.lease.ID)},
		"X-Detent-Fencing-Token": {strconv.FormatInt(int64(f.lease.FencingToken), 10)},
	})
	f.awaitAttached(t, before)
	return client
}

func (f *relayFixture) attachedConnections() uint64 {
	return f.service.workspaces.relay.Attachments()
}

func (f *relayFixture) awaitAttached(t *testing.T, before uint64) {
	t.Helper()
	testenv.WaitUntil(t, t.Context(), func() error {
		if f.attachedConnections() <= before {
			return errors.New("the dialled connection never joined the relay")
		}
		return nil
	})
}

func (f *relayFixture) dial(t *testing.T, url string, header http.Header) *relayClient {
	t.Helper()
	ctx := testenv.WaitContext(t, t.Context())
	socket, response, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: header})
	closeRelayDial(response)
	if err != nil {
		t.Fatalf("dial %s: %v", url, err)
	}
	socket.SetReadLimit(relayReadLimit)
	client := &relayClient{t: t, socket: socket}
	t.Cleanup(func() { _ = socket.Close(websocket.StatusNormalClosure, "test over") })
	return client
}

type relayClient struct {
	t      *testing.T
	socket *websocket.Conn
}

func (c *relayClient) send(frame workspacesession.Frame) {
	c.t.Helper()
	encoded, err := json.Marshal(frame)
	if err != nil {
		c.t.Fatal(err)
	}
	ctx := testenv.WaitContext(c.t, c.t.Context())
	if err := c.socket.Write(ctx, websocket.MessageText, encoded); err != nil {
		c.t.Fatalf("write frame: %v", err)
	}
}

func (c *relayClient) receive() workspacesession.Frame {
	c.t.Helper()
	ctx := testenv.WaitContext(c.t, c.t.Context())
	kind, data, err := c.socket.Read(ctx)
	if err != nil {
		c.t.Fatalf("read frame: %v", err)
	}
	if kind != websocket.MessageText {
		c.t.Fatalf("frame message type = %v, want text", kind)
	}
	var frame workspacesession.Frame
	if err := json.Unmarshal(data, &frame); err != nil {
		c.t.Fatalf("decode frame %q: %v", data, err)
	}
	return frame
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	testenv.WaitUntil(t, t.Context(), func() error {
		if condition() {
			return nil
		}
		return errors.New("the condition did not hold before the deadline")
	})
}

func errorPayload(t *testing.T, frame workspacesession.Frame) workspacesession.ErrorPayload {
	t.Helper()
	if frame.Type != workspacesession.TypeError {
		t.Fatalf("frame %+v is not an error", frame)
	}
	var payload workspacesession.ErrorPayload
	if err := json.Unmarshal(frame.Payload, &payload); err != nil {
		t.Fatal(err)
	}
	return payload
}

func closeRelayDial(response *http.Response) {
	if response == nil || response.Body == nil {
		return
	}
	response.Body.Close()
}

func (f *relayFixture) action(t *testing.T, name, command string) workspacesession.Action {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/actions", f.token,
		map[string]any{"idempotency_key": hubapi.NewID("actkey"), "name": name, "command": command})
	requireNativeStatus(t, response, http.StatusCreated)
	var authored workspacesession.Action
	decodeHubResponse(t, response, &authored)
	return authored
}

func (f *relayFixture) queuedRun(t *testing.T, action workspacesession.Action) string {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodPost,
		f.base+"/actions/"+action.ID+"/runs", f.token,
		map[string]any{"idempotency_key": hubapi.NewID("runkey"), "workspace_id": f.workspace})
	requireNativeStatus(t, response, http.StatusAccepted)
	var receipt projectActionRunReceipt
	decodeHubResponse(t, response, &receipt)
	return receipt.RunID
}

func (f *relayFixture) runRow(t *testing.T, runID string) actionRunRecord {
	t.Helper()
	var row postgres.ActionRun
	if err := f.service.AccessRead(t.Context(), f.project.OrganizationID, func(reader tenantstore.Reader) error {
		var err error
		row, err = reader.(postgres.RelayActionReader).ActionRun(t.Context(), postgres.ActionRunInput{OrganizationID: f.project.OrganizationID, ProjectID: f.project.ID, ID: runID})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	run, err := f.service.actionRunRecord(t.Context(), row, true)
	if err != nil {
		t.Fatalf("read run %s: %v", runID, err)
	}
	return run
}

func execRunFrame(runID string, action workspacesession.Action) workspacesession.Frame {
	payload, err := workspacesession.Encode(workspacesession.ExecRun{
		RunID: runID, ActionID: action.ID, Command: action.Command})
	if err != nil {
		panic(err)
	}
	return workspacesession.Frame{Channel: workspacesession.ChannelExec, Type: workspacesession.TypeExecRun, Payload: payload}
}

func execOutputFrame(stream string, output workspacesession.ExecOutput) workspacesession.Frame {
	payload, err := workspacesession.Encode(output)
	if err != nil {
		panic(err)
	}
	return workspacesession.Frame{Channel: workspacesession.ChannelExec, Stream: stream,
		Type: workspacesession.TypeExecOutput, Payload: payload}
}

func execExitedFrame(stream string, code int) workspacesession.Frame {
	payload, err := workspacesession.Encode(workspacesession.ExecExited{Code: code})
	if err != nil {
		panic(err)
	}
	return workspacesession.Frame{Channel: workspacesession.ChannelExec, Stream: stream,
		Type: workspacesession.TypeExecExited, Payload: payload}
}

func (f *relayFixture) updateWorkspace(t *testing.T, change func(*postgres.WorkspaceUpdate)) {
	t.Helper()
	if err := f.service.accessWrite(t.Context(), f.project.OrganizationID, func(writer tenantstore.Writer) error {
		owner := writer.(postgres.WorkspaceWriter)
		row, err := owner.WorkspaceSession(t.Context(), f.project.ID, f.workspace)
		if err != nil {
			return err
		}
		arg := postgres.WorkspaceUpdate{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ID: row.ID, ExpectedRevision: row.Revision, ExpectedRunnerID: row.RunnerID, ExpectedLeaseID: row.LeaseID, ExpectedFencingToken: row.FencingToken, State: row.State, Reason: row.Reason, RunnerID: row.RunnerID, MachineID: row.MachineID, LeaseID: row.LeaseID, FencingToken: row.FencingToken, HeadSHA: row.HeadSHA, Capabilities: row.Capabilities, Isolation: row.Isolation, Worktree: row.Worktree, MachineHostname: row.MachineHostname, WorktreePath: row.WorktreePath, ReadOnly: row.ReadOnly, OpenedAt: row.OpenedAt, LastActivityAt: row.LastActivityAt, LastHeartbeatAt: row.LastHeartbeatAt, RebindDeadline: row.RebindDeadline, UpdatedAt: f.at()}
		change(&arg)
		_, err = owner.UpdateWorkspaceSession(t.Context(), arg)
		return err
	}); err != nil {
		t.Fatal(err)
	}
}
