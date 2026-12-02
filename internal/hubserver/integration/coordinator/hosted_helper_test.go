package coordinator_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/chat"
	convpkg "github.com/digitaldrywood/detent/internal/conversation"
	"github.com/digitaldrywood/detent/internal/hubserver"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/conversations"
	"github.com/digitaldrywood/detent/internal/hubserver/coordinator"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/integration/hubfixture"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type turnCall struct {
	call   runner.AgentToolCall
	result chan turnCallResult
}

type turnCallResult struct {
	value runner.AgentToolResult
	err   error
}

type turnSession struct {
	request runner.AgentTurnRequest
	catalog []runner.AgentTool
	calls   chan turnCall
	closeCh chan struct{}
	done    chan struct{}
	once    sync.Once
}

func (s *turnSession) close() {
	s.once.Do(func() { close(s.closeCh) })
	<-s.done
}

func (s *turnSession) tools() []runner.AgentTool {
	return s.catalog
}

func (s *turnSession) handle(t *testing.T, call runner.AgentToolCall) (runner.AgentToolResult, error) {
	t.Helper()
	resCh := make(chan turnCallResult, 1)
	select {
	case s.calls <- turnCall{call: call, result: resCh}:
	case <-s.done:
		t.Fatalf("coordinator turn ended before handling %s", call.Name)
	case <-t.Context().Done():
		t.Fatalf("timed out sending tool call %s: %v", call.Name, t.Context().Err())
	}
	select {
	case res := <-resCh:
		return res.value, res.err
	case <-s.done:
		t.Fatalf("coordinator turn ended while handling %s", call.Name)
	case <-t.Context().Done():
		t.Fatalf("timed out waiting for tool call %s: %v", call.Name, t.Context().Err())
	}
	return runner.AgentToolResult{}, nil
}

type interactiveBackend struct {
	sessions chan *turnSession
}

func newInteractiveBackend() *interactiveBackend {
	return &interactiveBackend{sessions: make(chan *turnSession, 1)}
}

func (b *interactiveBackend) RunTurn(context.Context, runner.AgentTurnRequest, runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return runner.AgentTurnResult{}, errors.New("expected RunTurnWithTools")
}

func (b *interactiveBackend) RunTurnWithTools(ctx context.Context, req runner.AgentTurnRequest, tools []runner.AgentTool, handle runner.AgentToolHandler, _ runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	s := &turnSession{
		request: req,
		catalog: tools,
		calls:   make(chan turnCall),
		closeCh: make(chan struct{}),
		done:    make(chan struct{}),
	}
	defer close(s.done)
	select {
	case b.sessions <- s:
	case <-ctx.Done():
		return runner.AgentTurnResult{}, ctx.Err()
	}
	for {
		select {
		case req := <-s.calls:
			value, err := handle(ctx, req.call)
			req.result <- turnCallResult{value: value, err: err}
		case <-s.closeCh:
			return runner.AgentTurnResult{ThreadID: "thread-tools", TurnID: "turn-tools"}, nil
		case <-ctx.Done():
			return runner.AgentTurnResult{}, ctx.Err()
		}
	}
}

type callbackBackend struct {
	mu  sync.Mutex
	run func(context.Context, runner.AgentToolHandler, runner.AgentUpdateHandler) (runner.AgentTurnResult, error)
}

func (b *callbackBackend) setRun(fn func(context.Context, runner.AgentToolHandler, runner.AgentUpdateHandler) (runner.AgentTurnResult, error)) {
	b.mu.Lock()
	b.run = fn
	b.mu.Unlock()
}

func (b *callbackBackend) RunTurn(ctx context.Context, _ runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	return b.RunTurnWithTools(ctx, runner.AgentTurnRequest{}, nil, nil, onUpdate)
}

func (b *callbackBackend) RunTurnWithTools(ctx context.Context, _ runner.AgentTurnRequest, _ []runner.AgentTool, handle runner.AgentToolHandler, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	b.mu.Lock()
	fn := b.run
	b.mu.Unlock()
	if fn == nil {
		return runner.AgentTurnResult{}, nil
	}
	return fn(ctx, handle, onUpdate)
}

type coordinatorFixture struct {
	*hubfixture.Hosted
	backend *interactiveBackend
}

func newCoordinatorReadFixture(t *testing.T) (coordinatorFixture, hubfixture.HostedUser, string) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	backend := newInteractiveBackend()
	h := hubfixture.NewHostedSecurity(t, func(cfg *hubfixture.Config) {
		cfg.Clock = func() time.Time { return now }
		cfg.Conversation = &hubserver.ConversationConfig{
			Enabled:         true,
			Backend:         backend,
			Workspace:       t.TempDir(),
			ArchiveContents: &contents{objects: map[string][]byte{}},
		}
		cfg.Version = "v0.117.99"
	})
	owner := h.User(t, "screen-owner", "owner", "owner@example.test", "write", "")
	f := coordinatorFixture{Hosted: h, backend: backend}
	f.writeTenant(t, func(w tenantstore.Writer) error {
		row, err := w.ProjectRecord(t.Context(), f.Project)
		if err != nil {
			return err
		}
		row.Settings.Repository = "example/repo"
		row.Settings.CheckoutRepository = "example/repo"
		row.Settings.RepositoryEnabled = false
		_, err = w.UpdateProjectRecord(t.Context(), row)
		return err
	})
	response := f.Request(t, owner, http.MethodPost, f.Base+"/conversations", map[string]any{"key": "screen-chat"})
	hubfixture.RequireStatus(t, response, http.StatusCreated)
	var created conversations.ConversationCreatedResponse
	hubfixture.Decode(t, response, &created)
	f.writeTenant(t, func(w tenantstore.Writer) error {
		row, err := w.Conversation(t.Context(), f.Project, created.Conversation.ID)
		if err != nil {
			return err
		}
		row.Visibility = convpkg.VisibilityShared
		_, err = w.UpdateConversation(t.Context(), row, row.Revision)
		return err
	})
	return f, owner, created.Conversation.ID
}

func (f coordinatorFixture) writeTenant(t *testing.T, fn func(tenantstore.Writer) error) {
	t.Helper()
	if err := f.Repository.WriteTenant(t.Context(), f.Primary, corestore.Serving, fn); err != nil {
		t.Fatal(err)
	}
}

func (f coordinatorFixture) updateRunnerRouting(t *testing.T, id string, mutate func(*runnerstore.Identity)) {
	t.Helper()
	f.writeTenant(t, func(w tenantstore.Writer) error {
		row, err := w.RunnerIdentity(t.Context(), id)
		if err != nil {
			return err
		}
		mutate(&row)
		return w.UpdateRunnerRouting(t.Context(), row.Revision, row)
	})
}

func (f coordinatorFixture) readRunner(t *testing.T, id string) runnerstore.FleetRecord {
	t.Helper()
	var record runnerstore.RoutingRecord
	if err := f.Repository.ReadTenant(t.Context(), f.Primary, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		record, err = r.(runnerstore.RoutingReader).RunnerRoutingRecord(t.Context(), id, f.Now())
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return record.Record
}

func (f coordinatorFixture) seedIssue(t *testing.T, owner hubfixture.HostedUser, number int) tracker.NativeWorkItemID {
	t.Helper()
	key := hubapi.NewID("wi-seed")
	response := f.Request(t, owner, http.MethodPost, f.Base+"/work-items", tracker.CreateIssue{
		Mutation: tracker.Mutation{IdempotencyKey: key},
		Title:    "private-issue-sentinel " + testenv.DistinctText(key, 6),
		Body:     testenv.DistinctText(key+"/body", 24) + "\n" + hubfixture.IssueBody(),
		State:    "Todo",
	})
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var issue tracker.NativeIssue
	hubfixture.Decode(t, response, &issue)
	return issue.WorkItemID
}

func (f coordinatorFixture) viewerTools(t *testing.T, conversationID string, user hubfixture.HostedUser) *turnSession {
	t.Helper()
	var origMember accessstore.Member
	var origGrant accessstore.ProjectGrant
	var hasGrant bool
	var origReadAudience string
	if err := f.Repository.ReadTenant(t.Context(), f.Primary, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		origMember, err = r.AccessMember(t.Context(), user.Identity.Subject)
		if err != nil {
			return err
		}
		origGrant, err = r.AccessProjectGrant(t.Context(), user.Identity.Subject, f.Project, accessstore.NoRoleCeiling)
		if err == nil {
			hasGrant = true
		} else if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		conv, err := r.Conversation(t.Context(), f.Project, conversationID)
		if err != nil {
			return err
		}
		origReadAudience = conv.ReadAudience
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	elevated := origMember.Role == "viewer" || (hasGrant && !origGrant.CanWrite)
	if elevated {
		if origMember.Role == "viewer" {
			f.Provider.Mu.Lock()
			for id, m := range f.Provider.Members {
				if m.UserID == user.Identity.Subject {
					m.Role.Slug = "member"
					f.Provider.Members[id] = m
				}
			}
			f.Provider.Mu.Unlock()
		}
		f.writeTenant(t, func(w tenantstore.Writer) error {
			if origMember.Role == "viewer" {
				updated := origMember
				updated.Role = "member"
				if err := w.UpdateAccessMember(t.Context(), updated); err != nil {
					return err
				}
			}
			if hasGrant && !origGrant.CanWrite {
				updated := origGrant
				updated.CanWrite = true
				if err := w.SetAccessProjectGrant(t.Context(), updated); err != nil {
					return err
				}
			}
			return nil
		})
	}
	restore := func() {
		if elevated && origMember.Role == "viewer" {
			f.Provider.Mu.Lock()
			for id, m := range f.Provider.Members {
				if m.UserID == user.Identity.Subject {
					m.Role.Slug = origMember.Role
					f.Provider.Members[id] = m
				}
			}
			f.Provider.Mu.Unlock()
		}
		f.writeTenant(t, func(w tenantstore.Writer) error {
			if elevated && origMember.Role == "viewer" {
				if err := w.UpdateAccessMember(t.Context(), origMember); err != nil {
					return err
				}
			}
			if elevated && hasGrant && !origGrant.CanWrite {
				if err := w.SetAccessProjectGrant(t.Context(), origGrant); err != nil {
					return err
				}
			}
			conv, err := w.Conversation(t.Context(), f.Project, conversationID)
			if err != nil {
				return err
			}
			if conv.ReadAudience != origReadAudience {
				conv.ReadAudience = origReadAudience
				if _, err := w.UpdateConversation(t.Context(), conv, conv.Revision); err != nil {
					return err
				}
			}
			return nil
		})
	}
	response := f.Request(t, user, http.MethodPost, f.Base+"/conversations/"+conversationID+"/commands", map[string]any{
		"key":  hubapi.NewID("turn"),
		"kind": "message",
		"text": "Read project screens",
	})
	if response.Code != http.StatusOK {
		restore()
	}
	hubfixture.RequireStatus(t, response, http.StatusOK)
	select {
	case session := <-f.backend.sessions:
		restore()
		t.Cleanup(session.close)
		return session
	case <-testenv.WaitContext(t, t.Context()).Done():
		restore()
		t.Fatal("coordinator turn did not start")
		return nil
	}
}

func (f coordinatorFixture) seedRunner(t *testing.T, id string, project tracker.ProjectID, organization bool) {
	t.Helper()
	f.writeTenant(t, func(w tenantstore.Writer) error {
		now := f.Now()
		expires := now.Add(time.Hour)
		token := "tok_" + id
		machine := "machine_" + id
		enrollment := "enr_" + id
		scope := "projects"
		projects := []tracker.ProjectID{project}
		if organization {
			scope = "organization"
			projects = nil
		}
		if err := w.CreateAccessCredential(t.Context(), accessstore.Credential{
			OrganizationID: f.Primary, ID: token, Name: token, Hash: apikey.HashToken(token),
			Fingerprint: id, Scope: "worker", NativeOnly: true, CreatedAt: now, UpdatedAt: now,
			ExpiresAt: &expires, ProjectAccess: "selected", Kind: "service",
		}); err != nil {
			return err
		}
		if !organization {
			if err := w.CreateAccessTokenGrant(t.Context(), accessstore.TokenGrant{
				OrganizationID: f.Primary, TokenID: token, ProjectID: project,
			}); err != nil {
				return err
			}
		}
		if err := w.RegisterMachine(t.Context(), leasestore.Machine{
			OrganizationID: f.Primary, ID: machine, Hostname: id, DisplayName: id, Capacity: 1, Version: "v0.117.99",
		}); err != nil {
			return err
		}
		if err := w.CreateRunnerEnrollment(t.Context(), runnerstore.Enrollment{
			OrganizationID: f.Primary, ID: enrollment, TokenHash: apikey.HashToken(enrollment),
			Scope: scope, Operations: []string{runnerauth.Claim}, ProjectIDs: projects,
			CreatedAt: now, ExpiresAt: expires, CreatedBy: token,
		}); err != nil {
			return err
		}
		if err := w.RedeemRunnerEnrollment(t.Context(), enrollment, id, tracker.MachineID(machine), now); err != nil {
			return err
		}
		return w.CreateRunnerIdentity(t.Context(), runnerstore.Identity{
			OrganizationID: f.Primary, RunnerID: id, MachineID: tracker.MachineID(machine),
			TokenID: token, EnrollmentID: enrollment, Scope: scope, Operations: []string{runnerauth.Claim},
			ProjectIDs: projects, CreatedAt: now, ExpiresAt: expires, DisplayName: id,
			CapacityLimit: 1, ReportedCapacity: 1, OS: "linux", Architecture: "arm64", LastHeartbeatAt: now,
		})
	})
}

func (f coordinatorFixture) lastProposal(t *testing.T, user hubfixture.HostedUser, conversationID string) chat.Action {
	t.Helper()
	response := f.Request(t, user, http.MethodGet, f.Base+"/conversations/"+conversationID+"/messages?limit=100", nil)
	hubfixture.RequireStatus(t, response, http.StatusOK)
	var page struct {
		Messages []struct {
			Data json.RawMessage `json:"data"`
		} `json:"messages"`
	}
	hubfixture.Decode(t, response, &page)
	var action chat.Action
	for _, message := range page.Messages {
		var data struct {
			OperatorAction struct {
				Action chat.Action `json:"action"`
			} `json:"operator_action"`
		}
		if json.Unmarshal(message.Data, &data) == nil && data.OperatorAction.Action.ID != "" {
			action = data.OperatorAction.Action
		}
	}
	if action.ID == "" {
		t.Fatal("no confirmable action proposal")
	}
	return action
}

func hostedMCPRequest(t *testing.T, h *hubfixture.Hosted, user hubfixture.HostedUser, method, name string, args any) hubfixture.MCPReply {
	t.Helper()
	params := map[string]any{"_meta": json.RawMessage(hubfixture.MCPProtocolMeta)}
	if method == "tools/call" {
		params["name"], params["arguments"] = name, args
	} else if args != nil {
		params["cursor"] = args
	}
	frame, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, hubfixture.MCPPath(h.Primary), bytes.NewReader(frame))
	request.Header.Set("Content-Type", "application/json")
	request.Header.Set("Mcp-Protocol-Version", hubfixture.MCPProtocolVersion)
	request.Header.Set("Mcp-Method", method)
	if method == "tools/call" && name != "" {
		request.Header.Set("Mcp-Name", name)
	}
	if user.Token != "" {
		request.AddCookie(&http.Cookie{Name: hubfixture.HostedCookie, Value: user.Token, Secure: true, HttpOnly: true, SameSite: http.SameSiteStrictMode})
		request.Header.Set("X-CSRF-Token", hubfixture.HostedCSRF(user.Token))
	}
	response := httptest.NewRecorder()
	h.Handler().ServeHTTP(response, request)
	var reply hubfixture.MCPReply
	if err := json.Unmarshal(response.Body.Bytes(), &reply); err != nil {
		t.Fatalf("protocol response (status %d): %s: %v", response.Code, response.Body.Bytes(), err)
	}
	return reply
}

func hostedMCPCall(t *testing.T, h *hubfixture.Hosted, user hubfixture.HostedUser, name string, args any) json.RawMessage {
	t.Helper()
	return hubfixture.MCPData(t, hostedMCPRequest(t, h, user, "tools/call", name, args), false)
}

func hostedMCPCatalog(t *testing.T, h *hubfixture.Hosted, user hubfixture.HostedUser) []string {
	t.Helper()
	var names []string
	var cursor any
	for {
		reply := hostedMCPRequest(t, h, user, "tools/list", "", cursor)
		if len(reply.Error) > 0 {
			t.Fatalf("tools/list error: %s", reply.Error)
		}
		var page struct {
			Tools []struct {
				Name string `json:"name"`
			} `json:"tools"`
			NextCursor string `json:"nextCursor"`
		}
		if err := json.Unmarshal(reply.Result, &page); err != nil {
			t.Fatalf("decode tools/list: %s: %v", reply.Result, err)
		}
		for _, tool := range page.Tools {
			if !coordinator.CatalogExcluded(tool.Name) {
				names = append(names, tool.Name)
			}
		}
		if page.NextCursor == "" {
			break
		}
		cursor = page.NextCursor
	}
	return names
}

func isFleetTool(name string) bool {
	return name == operatortool.UpdateRunnerCapacity || name == operatortool.UpdateRunnerRouting
}
