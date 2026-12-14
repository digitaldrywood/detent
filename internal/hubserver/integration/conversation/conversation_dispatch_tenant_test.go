package conversation_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/conversationstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubtest"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type conversationDispatchLockProbe struct {
	mu    sync.Mutex
	probe func() error
}

func (p *conversationDispatchLockProbe) setProbe(fn func() error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.probe = fn
}

func (p *conversationDispatchLockProbe) currentProbe() func() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.probe
}

func (p *conversationDispatchLockProbe) RequestDispatch(ctx context.Context, writer tenantstore.Writer, project tracker.ProjectID, item string, fence leasestore.Fence, at time.Time) error {
	if fn := p.currentProbe(); fn != nil {
		writer = conversationDispatchProbeWriter{Writer: writer, DispatchWriter: writer.(tenantstore.DispatchWriter), probe: fn}
	}
	return conversations.RequestDispatch(ctx, writer, project, item, fence, at, false, func() error { return errors.New("dispatch unavailable") })
}

func (p *conversationDispatchLockProbe) QueueDispatch(ctx context.Context, writer tenantstore.Writer, project tracker.ProjectID, item string, fence leasestore.Fence, at time.Time) error {
	if fn := p.currentProbe(); fn != nil {
		writer = conversationDispatchProbeWriter{Writer: writer, DispatchWriter: writer.(tenantstore.DispatchWriter), probe: fn}
	}
	return conversations.RequestDispatch(ctx, writer, project, item, fence, at, true, func() error { return errors.New("dispatch unavailable") })
}

type conversationDispatchProbeWriter struct {
	tenantstore.Writer
	tenantstore.DispatchWriter
	probe func() error
}

func (w conversationDispatchProbeWriter) LatestAttempt(ctx context.Context, id int64) (leasestore.Attempt, error) {
	if err := w.probe(); err != nil {
		return leasestore.Attempt{}, err
	}
	return w.Writer.LatestAttempt(ctx, id)
}

func TestPostgresConversationDispatchReachesFencedRunner(t *testing.T) {
	t.Parallel()
	clock := hubtest.NewClock(time.Now().UTC().Truncate(time.Microsecond))
	dispatchProbe := &conversationDispatchLockProbe{}
	h := hubfixture.Open(t, hubfixture.Config{
		Clock:                clock.Now,
		ConversationDispatch: dispatchProbe,
		Conversation:         &conversations.ConversationConfig{Enabled: true, ArchiveContents: &conversationContentFixture{}},
	})
	repository, admin, organization := h.Repository, h.Admin, h.Primary
	projectPath := "/api/v2/organizations/" + string(organization) + "/projects"
	projectResponse := h.Request(t, http.MethodPost, projectPath, h.AdminToken(), map[string]any{
		"idempotency_key": "runtime-project", "name": "Example project", "states": hubfixture.States(),
	})
	hubfixture.RequireStatus(t, projectResponse, http.StatusOK)
	var project tracker.NativeProject
	hubfixture.Decode(t, projectResponse, &project)
	descriptor := hubfixture.Policy()
	policyRevision, err := eventstore.NewContent(h.Config.RunDetails).PrepareProjectPolicy(t.Context(), organization, descriptor)
	if err != nil {
		t.Fatal(err)
	}
	policyRevision.ProjectID = project.ID
	policyRevision.ApprovedBy = hubfixture.AdminCredentialID
	policyRevision.ApprovedAt = clock.Now().UTC()
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.ApproveProjectPolicy(t.Context(), policyRevision, "")
	}); err != nil {
		t.Fatal(err)
	}
	itemPath := projectPath + "/" + string(project.ID) + "/work-items"
	body := "Example body" + hubfixture.IssueContractSections
	issueResponse := h.Request(t, http.MethodPost, itemPath, h.AdminToken(), tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "runtime-item"}, Title: "Example issue", Body: body, State: "Todo",
	})
	hubfixture.RequireStatus(t, issueResponse, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, issueResponse, &issue)
	otherResponse := h.Request(t, http.MethodPost, itemPath, h.AdminToken(), tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: "runtime-other-item"}, Title: "Other issue", Body: body, State: "Todo",
	})
	hubfixture.RequireStatus(t, otherResponse, http.StatusOK)

	startedAt := clock.Now().UTC()
	binding := runnerauth.NewBinding()
	runnerID, machineID := binding.RunnerID, binding.MachineID
	const credentialID = "credential_runtime_example"
	const enrollmentID = "enrollment_runtime_example"
	const token = "example_runtime_runner_token"
	tokenHash := apikey.HashToken(token)
	expires := startedAt.Add(time.Hour)
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{OrganizationID: organization, ID: credentialID, Name: "Example runner", Hash: tokenHash, Fingerprint: hubapi.TokenFingerprint(tokenHash), Scope: "worker", NativeOnly: true, CreatedAt: startedAt, UpdatedAt: startedAt, ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service"}); err != nil {
			return err
		}
		if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{OrganizationID: organization, TokenID: credentialID, ProjectID: project.ID}); err != nil {
			return err
		}
		if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{OrganizationID: organization, ID: enrollmentID, RunnerID: runnerID, MachineID: machineID, TokenHash: apikey.HashToken("example_runtime_enrollment"), Scope: "projects", ProjectIDs: []tracker.ProjectID{project.ID}, Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events}, CreatedAt: startedAt, ExpiresAt: expires, CreatedBy: "example-admin"}); err != nil {
			return err
		}
		if err := w.RedeemRunnerEnrollment(t.Context(), enrollmentID, runnerID, machineID, startedAt); err != nil {
			return err
		}
		if err := w.RegisterMachine(t.Context(), leasestore.Machine{OrganizationID: organization, ID: string(machineID), Hostname: "example-host", Capacity: 1, Version: "example"}); err != nil {
			return err
		}
		if err := w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{OrganizationID: organization, RunnerID: runnerID, MachineID: machineID, TokenID: credentialID, EnrollmentID: enrollmentID, Scope: "projects", State: "active", Operations: []string{runnerauth.Read, runnerauth.Claim, runnerauth.Heartbeat, runnerauth.Events}, DisplayName: "Example runner", CapacityLimit: 1, ReportedCapacity: 1, ProjectIDs: []tracker.ProjectID{project.ID}, Availability: runnerstore.Availability{Timezone: "UTC", Windows: []string{"Mon-Sun 00:00-24:00"}}, CreatedAt: startedAt, ExpiresAt: expires, LastHeartbeatAt: startedAt}); err != nil {
			return err
		}
		if err := w.ReplaceRunnerBackendIsolation(t.Context(), runnerID, isolation.Report{"codex": {isolation.NativeTrusted, isolation.Sandbox}}); err != nil {
			return err
		}
		return w.UpdateRunnerCapacityConfig(t.Context(), runnerID, runnerauth.CapacityConfig{Revision: strings.Repeat("c", 64), LocalLimit: 1, ClientLimit: 1, RuntimeLimit: 1, Manageable: true, ObservedAt: startedAt})
	}); err != nil {
		t.Fatal(err)
	}

	now := clock.Now()
	conversationID := conversation.NewConversationID()
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		_, err := w.CreateConversation(t.Context(), conversationstore.Conversation{
			OrganizationID: organization, ProjectID: project.ID, ID: conversationID, CreationKey: "dispatch-conversation", CreationHash: "example",
			OwnerPrincipalID: hubfixture.AdminCredentialID, Title: "Example continuation", Visibility: conversation.VisibilityPrivate, Status: conversation.StatusActive,
			WorkItemID: string(issue.WorkItemID), LinkedAt: &now, CreatedAt: now, UpdatedAt: now,
		})
		return err
	}); err != nil {
		t.Fatal(err)
	}
	commandPath := projectPath + "/" + string(project.ID) + "/conversations/" + conversationID + "/commands"
	command := conversation.Command{Key: "continue-dispatch", Kind: conversation.CommandContinue, Text: "Continue the example"}
	hubfixture.RequireStatus(t, conversationCommandWithBlockedItem(t, h, admin, organization, project.ID, issue.WorkItemID, conversationID, commandPath, command), http.StatusOK)
	hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, commandPath, h.AdminToken(), command), http.StatusOK)

	claimPath := projectPath + "/" + string(project.ID) + "/claims"
	claim := func(sessionID string) (tracker.NativeLease, int) {
		t.Helper()
		request := tracker.NativeClaim{PolicyID: descriptor.ID, WorkItemID: issue.WorkItemID, MachineID: machineID, SessionID: sessionID, TTLSeconds: 300, ProtocolMajor: tracker.NativeProtocolMajor, Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}}
		resp := h.Request(t, http.MethodPost, claimPath, token, request)
		if resp.Code != http.StatusOK {
			return tracker.NativeLease{}, resp.Code
		}
		var lease tracker.NativeLease
		hubfixture.Decode(t, resp, &lease)
		return lease, resp.Code
	}
	publicLease, status := claim("dispatch-session")
	if status != http.StatusOK {
		t.Fatalf("claim status=%d want 200", status)
	}
	started := hubfixture.StartedEvent(publicLease)
	eventPath := itemPath + "/" + string(issue.WorkItemID) + "/events"
	hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, eventPath, token, started), http.StatusOK)
	if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
		attempt, err := r.Attempt(t.Context(), started.Data.AttemptID)
		if err != nil {
			return err
		}
		if attempt.ClaimDisposition == nil || *attempt.ClaimDisposition != "" {
			t.Fatalf("current attempt did not record known claim disposition: %+v", attempt)
		}
		if attempt.DispatchGeneration != 1 || attempt.WorkItemRevision != int64(issue.Revision) {
			t.Fatalf("runner capture = %+v", attempt)
		}
		state, err := r.(tenantstore.DispatchReader).IssueDispatchState(t.Context(), project.ID, issue.WorkItemID)
		if err == nil && state.Generation != 1 {
			t.Fatalf("replay advanced dispatch = %+v", state)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	finished := started
	finished.IdempotencyKey = "dispatch-finished"
	finished.Type = "run.finished"
	finished.Data.Sequence = 2
	finished.Data.Outcome = "succeeded"
	hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, eventPath, token, finished), http.StatusOK)
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		if _, err := w.Release(t.Context(), leasestore.Fence{LeaseID: string(publicLease.ID), FencingToken: int64(publicLease.FencingToken)}, "completed"); err != nil {
			return err
		}
		current, err := w.LockConversation(t.Context(), project.ID, conversationID)
		if err != nil {
			return err
		}
		current.Execution = conversation.Execution{Status: conversation.ExecutionCompleted, Settled: true, Owner: conversation.Owner{AttemptID: started.Data.AttemptID, LeaseID: string(publicLease.ID), FencingToken: int64(publicLease.FencingToken)}, UpdatedAt: now}
		_, err = w.UpdateConversation(t.Context(), current, current.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return dispatchProbe.RequestDispatch(t.Context(), w, project.ID, string(issue.WorkItemID), leasestore.Fence{LeaseID: string(publicLease.ID), FencingToken: int64(publicLease.FencingToken) + 1}, clock.Now())
	}); !errors.Is(err, tracker.ErrStaleFencingToken) {
		t.Fatalf("participant replaced a nonempty stale fence: %v", err)
	}
	if _, status := claim("dispatch-without-request"); status != http.StatusNoContent && status != http.StatusConflict {
		t.Fatalf("consumed generation claim status=%d want 204/409", status)
	}
	command.Key = "continue-finished"
	command.Expected.AttemptID = started.Data.AttemptID
	hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, commandPath, h.AdminToken(), command), http.StatusOK)
	var retryID string
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		messages, err := w.Messages(t.Context(), conversationID, 0, 20)
		if err != nil {
			return err
		}
		message := messages.Items[0]
		retryID = message.ID
		message.Delivery = conversation.DeliveryFailed
		_, err = w.UpdateMessage(t.Context(), message, message.Revision)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	retry := conversation.Command{Key: "retry-dispatch", Kind: conversation.CommandRetry, MessageID: retryID}
	resolved := 0
	dispatchProbe.setProbe(func() error {
		resolved++
		probe, err := admin.BeginTx(t.Context(), nil)
		if err != nil {
			return err
		}
		var id int64
		lockErr := probe.QueryRowContext(t.Context(), `SELECT id FROM issues WHERE organization_id=$1 AND native_id=$2 FOR UPDATE NOWAIT`, organization, issue.WorkItemID).Scan(&id)
		rollbackErr := probe.Rollback()
		if rollbackErr != nil {
			return rollbackErr
		}
		var refused *pgconn.PgError
		if !errors.As(lockErr, &refused) || refused.Code != "55P03" {
			return fmt.Errorf("linked issue was not locked during fence resolution: %w", lockErr)
		}
		return nil
	})
	hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, commandPath, h.AdminToken(), retry), http.StatusOK)
	dispatchProbe.setProbe(nil)
	if resolved != 1 {
		t.Fatalf("current retry fence resolutions=%d want 1", resolved)
	}
	hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, commandPath, h.AdminToken(), retry), http.StatusOK)
	retryLease, status := claim("dispatch-retry-session")
	if status != http.StatusOK {
		t.Fatalf("retry claim status=%d want 200", status)
	}
	retryStarted := hubfixture.StartedEvent(retryLease)
	retryStarted.IdempotencyKey = "retry-start"
	hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, eventPath, token, retryStarted), http.StatusOK)
	if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
		attempt, err := r.Attempt(t.Context(), retryStarted.Data.AttemptID)
		if err == nil && attempt.DispatchGeneration != 3 {
			t.Fatalf("retry runner generation = %d", attempt.DispatchGeneration)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if err := repository.WriteTenant(t.Context(), organization, corestore.Serving, func(w tenantstore.Writer) error {
		return w.RevokeAccessCredential(t.Context(), hubfixture.AdminCredentialID, clock.Now())
	}); err != nil {
		t.Fatal(err)
	}
	command.Key = "continue-revoked"
	hubfixture.RequireStatus(t, h.Request(t, http.MethodPost, commandPath, h.AdminToken(), command), http.StatusUnauthorized)
	if err := repository.ReadTenant(t.Context(), organization, corestore.Serving, func(r tenantstore.Reader) error {
		state, err := r.(tenantstore.DispatchReader).IssueDispatchState(t.Context(), project.ID, issue.WorkItemID)
		if err == nil && state.Generation != 3 {
			t.Fatalf("revoked command changed dispatch = %+v", state)
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}
}

func conversationCommandWithBlockedItem(t *testing.T, h *hubfixture.Hub, admin *sql.DB, organization tracker.OrganizationID, project tracker.ProjectID, item tracker.NativeWorkItemID, conversationID, path string, command conversation.Command) *httptest.ResponseRecorder {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	blocker, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	var itemID int64
	if err := blocker.QueryRowContext(ctx, `SELECT id FROM issues WHERE organization_id=$1 AND project_id=$2 AND native_id=$3 FOR UPDATE`, organization, project, item).Scan(&itemID); err != nil {
		t.Fatal(err)
	}
	request := hubfixture.NewRequest(t, http.MethodPost, path, h.AdminToken(), command).WithContext(ctx)
	response := httptest.NewRecorder()
	finished := make(chan struct{})
	joined := false
	defer func() {
		blocker.Rollback()
		cancel()
		if !joined {
			<-finished
		}
	}()
	go func() {
		defer close(finished)
		h.Handler().ServeHTTP(response, request)
	}()
	testenv.WaitUntil(t, ctx, func() error {
		select {
		case <-finished:
			joined = true
			t.Fatalf("conversation command did not wait for linked work item: %d %s", response.Code, response.Body.String())
			return nil
		default:
		}
		var waiting int
		err := blocker.QueryRowContext(ctx, `SELECT count(*) FROM pg_locks WHERE locktype = 'transactionid' AND NOT granted`).Scan(&waiting)
		if err != nil {
			return err
		}
		if waiting == 0 {
			return errors.New("waiting for lock on issues")
		}
		return nil
	})
	var lockedConversation string
	if err := blocker.QueryRowContext(ctx, `SELECT id FROM conversations WHERE organization_id=$1 AND project_id=$2 AND id=$3 FOR UPDATE NOWAIT`, organization, project, conversationID).Scan(&lockedConversation); err != nil {
		t.Fatalf("conversation command locked conversation before work item: %v", err)
	}
	if err := blocker.Commit(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-finished:
		joined = true
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	return response
}
