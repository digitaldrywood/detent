package hubserver

import (
	"bytes"
	"encoding/json"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

// Project actions end to end: the catalogue a
// project authors, the bounds that keep it a menu rather than a table nobody
// can read, and the write gate that decides who may add a command the whole
// project runs.

// actionFixture is the workspace fixture with the action endpoints wrapped, so
// the catalogue and the runs that need a workspace share one hub.
type actionFixture struct {
	*workspaceRunnerFixture
	nativeFixture
	ownerID string
}

func newActionFixture(t *testing.T) actionFixture {
	t.Helper()
	runner := newWorkspaceRunnerFixture(t)
	return actionFixture{workspaceRunnerFixture: runner, nativeFixture: runner.nativeFixture, ownerID: runner.ownerID}
}

func newActionAuthoringFixture(t *testing.T) actionFixture {
	t.Helper()
	f := newPostgresDefaultNativeFixture(t, Config{})
	credential, _, err := f.service.authenticateAPIToken(t.Context(), f.token, "", "")
	if err != nil {
		t.Fatal(err)
	}
	return actionFixture{nativeFixture: f, ownerID: credential.ID}
}

// execCapabilities is what a runner that serves project actions reports. The
// default fixture deliberately does not: exec is a surface a runner has to
// offer, exactly as the terminal is.
var execCapabilities = workspacesession.Capabilities{Files: true, Diff: true, Exec: true}

// postAction sends one POST /actions with its own idempotency key, because the
// key is scoped to the actor and the route: a shared one would replay the
// first action rather than author a second.
func (f actionFixture) postAction(t *testing.T, token string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	filled := map[string]any{"idempotency_key": hubapi.NewID("actkey")}
	maps.Copy(filled, body)
	return performHubAPIRequest(t, f.service, http.MethodPost, f.base+"/actions", token, filled)
}

func (f actionFixture) authored(t *testing.T, body map[string]any) workspacesession.Action {
	t.Helper()
	response := f.postAction(t, f.token, body)
	requireNativeStatus(t, response, http.StatusCreated)
	var action workspacesession.Action
	decodeHubResponse(t, response, &action)
	return action
}

func (f actionFixture) patchAction(t *testing.T, id string, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	filled := map[string]any{"idempotency_key": hubapi.NewID("actkey")}
	maps.Copy(filled, body)
	return performHubAPIRequest(t, f.service, http.MethodPatch, f.base+"/actions/"+id, f.token, filled)
}

func (f actionFixture) actions(t *testing.T) projectActionList {
	t.Helper()
	response := performHubAPIRequest(t, f.service, http.MethodGet, f.base+"/actions", f.token, nil)
	requireNativeStatus(t, response, http.StatusOK)
	var listing projectActionList
	decodeHubResponse(t, response, &listing)
	return listing
}

func (f actionFixture) requireRefusedAction(t *testing.T, method, actionID string, body map[string]any, reason string) {
	t.Helper()
	var logs bytes.Buffer
	config := f.service.config
	config.Hosted = &hostedplans.HostedConfig{OrganizationID: string(f.project.OrganizationID)}
	config.Logger = slog.New(hostedLogHandler{output: slog.NewJSONHandler(&logs, nil)})
	service := &Service{database: f.service.database, config: config, localOrganization: f.service.localOrganization}
	credential, _, err := f.service.authenticateAPIToken(t.Context(), f.token, "", "")
	if err != nil {
		t.Fatal(err)
	}
	filled := map[string]any{"idempotency_key": hubapi.NewID("actkey")}
	maps.Copy(filled, body)
	raw, err := json.Marshal(filled)
	if err != nil {
		t.Fatal(err)
	}
	response := httptest.NewRecorder()
	c := echo.New().NewContext(httptest.NewRequest(method, "/actions", bytes.NewReader(raw)).WithContext(t.Context()), response)
	c.SetPath(hubapi.NativeBase + "/actions")
	c.Set("native_scope", hubscope.NativeScope{Organization: f.project.OrganizationID, Project: f.project.ID, Credential: credential})
	handle := service.createProjectAction
	if method == http.MethodPatch {
		c.SetPath(hubapi.NativeBase + "/actions/:action")
		c.SetParamNames("action")
		c.SetParamValues(actionID)
		handle = service.patchProjectAction
	}
	if err := handle(c); err != nil {
		t.Fatal(err)
	}
	failure := requireNativeCode(t, response, http.StatusUnprocessableEntity, "invalid_request")
	var entry map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(logs.Bytes()), &entry); err != nil {
		t.Fatalf("expected exactly one JSON log entry: %v: %s", err, &logs)
	}
	if failure.Message != reason || entry["level"] != "WARN" || entry["refusal_code"] != "invalid_request" || entry["reason"] != reason || entry["error"] != reason || entry["route"] != c.Path() {
		t.Fatalf("refusal = %#v, log = %#v", failure, entry)
	}
	for _, private := range []string{"private-action-name", "private-token", "private-chord"} {
		if strings.Contains(logs.String(), private) || strings.Contains(response.Body.String(), private) {
			t.Fatalf("private action content escaped: %s", private)
		}
	}
}

// Every field the contract normalizes is refused through the API, not only in
// the normalizer: a field nobody routed to its normalizer would pass.
func TestProjectActionCreateRefusals(t *testing.T) {
	t.Parallel()
	f := newActionAuthoringFixture(t)
	action := f.authored(t, map[string]any{"name": "Example action", "command": "make test"})

	for _, test := range []struct {
		name   string
		body   map[string]any
		reason string
	}{
		{"an empty name", map[string]any{"name": "   ", "command": "go test ./..."}, "workspacesession: invalid project action: a name is required"},
		{"an empty command", map[string]any{"name": "Tests", "command": "  "}, "workspacesession: invalid project action: a command is required"},
		{"a command past the byte bound", map[string]any{"name": "Tests",
			"command": strings.Repeat("a", workspacesession.MaxExecCommandBytes+1)}, "workspacesession: invalid project action: command exceeds 4096 bytes"},
		{"a name past the byte bound", map[string]any{"command": "go test ./...",
			"name": strings.Repeat("n", workspacesession.MaxActionNameBytes+1)}, "workspacesession: invalid project action: name exceeds 80 bytes"},
		{"an unknown icon", map[string]any{"name": "Tests", "command": "go test ./...", "icon": "private-token"}, "Unprocessable Entity: invalid request"},
		{"a preview URL that is not http", map[string]any{"name": "Tests", "command": "go test ./...",
			"preview_url": "ftp://private-token.example.test"}, "workspacesession: invalid project action: preview_url must be http:// or https://"},
		{"a preview URL past the byte bound", map[string]any{"name": "Tests", "command": "go test ./...",
			"preview_url": "https://example.test/" + strings.Repeat("p", workspacesession.MaxActionPreviewURLBytes)}, "workspacesession: invalid project action: preview_url exceeds 2048 bytes"},
		{"a keybinding with whitespace in it", map[string]any{"name": "Tests", "command": "go test ./...",
			"keybinding": "private-chord t"}, "workspacesession: invalid project action: keybinding must be a single chord"},
		{"a keybinding past the byte bound", map[string]any{"name": "Tests", "command": "go test ./...",
			"keybinding": strings.Repeat("k", workspacesession.MaxActionKeybindingBytes+1)}, "workspacesession: invalid project action: keybinding exceeds 64 bytes"},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.requireRefusedAction(t, http.MethodPost, "", test.body, test.reason)
			patch := maps.Clone(test.body)
			patch["expected_revision"] = 1
			f.requireRefusedAction(t, http.MethodPatch, action.ID, patch, test.reason)
		})
	}

	t.Run("a chord another action already claims is refused without customer content", func(t *testing.T) {
		local := newActionAuthoringFixture(t)
		local.authored(t, map[string]any{"name": "private-action-name", "command": "go test ./...", "keybinding": "private-chord"})
		local.requireRefusedAction(t, http.MethodPost, "", map[string]any{
			"name": "Run example", "command": "private-token", "keybinding": "PRIVATE-CHORD"}, "The keybinding is already used by another action")
	})

	t.Run("two actions may both have no chord", func(t *testing.T) {
		// The unique index is partial for this reason: no shortcut is not a
		// shortcut two actions are fighting over.
		local := newActionAuthoringFixture(t)
		local.authored(t, map[string]any{"name": "One", "command": "make one"})
		local.authored(t, map[string]any{"name": "Two", "command": "make two"})
		if listing := local.actions(t); len(listing.Items) != 2 {
			t.Fatalf("listing = %#v, want both actions", listing.Items)
		}
	})
}

// A PATCH changes what it names and nothing else, bumps the revision, and is
// fenced by the revision the author read.
func TestProjectActionPatch(t *testing.T) {
	t.Parallel()
	f := newActionAuthoringFixture(t)

	t.Run("an absent field keeps what is stored and a present empty one clears it", func(t *testing.T) {
		action := f.authored(t, map[string]any{"name": "Run tests", "command": "go test ./...",
			"keybinding": "mod+1", "icon": "test", "run_on_worktree_creation": true})
		response := f.patchAction(t, action.ID, map[string]any{"expected_revision": 1, "name": "Run unit tests"})
		requireNativeStatus(t, response, http.StatusOK)
		var patched workspacesession.Action
		decodeHubResponse(t, response, &patched)
		if patched.Name != "Run unit tests" || patched.Revision != 2 {
			t.Fatalf("patched = %#v, want the new name at revision 2", patched)
		}
		// A dialog that only changed the name must not drop the chord the
		// author set last week.
		if patched.Keybinding != "mod+1" || patched.Icon != "test" || !patched.RunOnWorktreeCreation {
			t.Fatalf("patched = %#v, want every unnamed field kept", patched)
		}
		response = f.patchAction(t, action.ID, map[string]any{"expected_revision": 2,
			"keybinding": "", "run_on_worktree_creation": false})
		requireNativeStatus(t, response, http.StatusOK)
		// A fresh value, not the one above: a cleared chord is omitted from
		// the resource, and decoding over a struct that still held the old one
		// would read the old one back.
		var emptied workspacesession.Action
		decodeHubResponse(t, response, &emptied)
		if emptied.Keybinding != "" || emptied.RunOnWorktreeCreation || emptied.Revision != 3 {
			t.Fatalf("patched = %#v, want the chord and the flag cleared at revision 3", emptied)
		}
		if emptied.Name != "Run unit tests" || emptied.Icon != "test" {
			t.Fatalf("patched = %#v, want the unnamed fields still kept", emptied)
		}
	})

	t.Run("an action keeping its own chord is not a conflict with itself", func(t *testing.T) {
		action := f.authored(t, map[string]any{"name": "Lint", "command": "make lint", "keybinding": "mod+l"})
		requireNativeStatus(t, f.patchAction(t, action.ID, map[string]any{
			"expected_revision": 1, "command": "make lint-fix", "keybinding": "mod+l"}), http.StatusOK)
	})

	t.Run("a chord another action holds is refused", func(t *testing.T) {
		f.authored(t, map[string]any{"name": "private-action-name", "command": "make debug", "keybinding": "private-chord"})
		action := f.authored(t, map[string]any{"name": "Configure", "command": "make configure"})
		f.requireRefusedAction(t, http.MethodPatch, action.ID, map[string]any{
			"expected_revision": 1, "keybinding": "private-chord"}, "The keybinding is already used by another action")
	})

	t.Run("a stale expected_revision is a conflict that names the current one", func(t *testing.T) {
		action := f.authored(t, map[string]any{"name": "Build", "command": "make build"})
		requireNativeStatus(t, f.patchAction(t, action.ID, map[string]any{"expected_revision": 1, "name": "Build all"}), http.StatusOK)
		response := f.patchAction(t, action.ID, map[string]any{"expected_revision": 1, "name": "Build some"})
		requireNativeCode(t, response, http.StatusConflict, "revision_conflict")
		var failure hubapi.NativeError
		decodeHubResponse(t, response, &failure)
		if failure.CurrentRevision != 2 {
			t.Fatalf("current_revision = %d, want 2", failure.CurrentRevision)
		}
	})

	t.Run("a non-positive expected_revision is refused rather than treated as absent", func(t *testing.T) {
		action := f.authored(t, map[string]any{"name": "Test", "command": "make test"})
		requireNativeCode(t, f.patchAction(t, action.ID, map[string]any{"expected_revision": 0, "name": "Test all"}),
			http.StatusUnprocessableEntity, "invalid_request")
	})

	t.Run("an action of another project is not found", func(t *testing.T) {
		requireNativeCode(t, f.patchAction(t, hubapi.NewID("action"), map[string]any{
			"expected_revision": 1, "name": "Nothing"}), http.StatusNotFound, "not_found")
	})
}

// Authoring an action is a project write: it adds a command the whole project
// runs, so a reader and a viewer are refused exactly as they are for an issue.

func TestProjectActionHostedRunnerAuthorization(t *testing.T) {
	t.Parallel()
	seedReadyWorkspace := func(t *testing.T, f hostedSecurityFixture, owner hostedSecurityUser) string {
		t.Helper()
		item := f.seedIssue(t, 1)
		response := f.request(t, owner, http.MethodPost, f.base+"/workspaces", workspaceRequest{
			Mutation: tracker.Mutation{IdempotencyKey: hubapi.NewID("wskey")}, WorkItemID: string(item), Requires: []string{"files"},
		})
		requireNativeStatus(t, response, http.StatusCreated)
		var session workspacesession.Session
		decodeHubResponse(t, response, &session)
		if err := f.service.config.TenantRepository.WriteTenant(t.Context(), "org_security", corestore.Serving, func(writer tenantstore.Writer) error {
			wsOwner := writer.(postgres.WorkspaceWriter)
			record, err := wsOwner.WorkspaceSession(t.Context(), f.project, session.ID)
			if err != nil {
				return err
			}
			expected := record
			record.Capabilities = []string{workspacesession.CapabilityFiles, workspacesession.CapabilityExec}
			record.ReadOnly = false
			now := f.service.config.Clock()
			record.OpenedAt = &now
			_, err = updateWorkspaceState(t.Context(), wsOwner, record, expected, workspacesession.StateReady, "", now)
			return err
		}); err != nil {
			t.Fatal(err)
		}
		return session.ID
	}

	t.Run("manage_runner gate across create patch delete and run", func(t *testing.T) {
		t.Parallel()
		f := newHostedSecurityFixture(t, func(cfg *Config) {
			cfg.Workspace = &WorkspaceConfig{Enabled: true}
		})
		admin := f.user(t, "admin", "admin", "admin@example.test", "", "")
		workspaceID := seedReadyWorkspace(t, f, admin)

		writeOnly := f.user(t, "writer", "member", "writer@example.test", "write", "")
		runnerMember := f.user(t, "runner", "member", "runner@example.test", "write", "")
		f.grant(t, runnerMember, true, true)

		createResp := f.request(t, runnerMember, http.MethodPost, f.base+"/actions", projectActionRequest{
			Mutation: tracker.Mutation{IdempotencyKey: "runner-create"}, Name: "Tests", Command: "go test ./...",
		})
		requireNativeStatus(t, createResp, http.StatusCreated)
		var action workspacesession.Action
		decodeHubResponse(t, createResp, &action)

		requireNativeCode(t, f.request(t, writeOnly, http.MethodPost, f.base+"/actions", projectActionRequest{
			Mutation: tracker.Mutation{IdempotencyKey: "write-only-create"}, Name: "Denied", Command: "true",
		}), http.StatusForbidden, "forbidden")
		name := "Updated"
		requireNativeCode(t, f.request(t, writeOnly, http.MethodPatch, f.base+"/actions/"+action.ID, projectActionPatch{
			Mutation: tracker.Mutation{IdempotencyKey: "write-only-patch"}, ExpectedRevision: 1, Name: &name,
		}), http.StatusForbidden, "forbidden")
		requireNativeCode(t, f.request(t, writeOnly, http.MethodPost, f.base+"/actions/"+action.ID+"/runs", projectActionRunRequest{
			Mutation: tracker.Mutation{IdempotencyKey: "write-only-run"}, WorkspaceID: workspaceID,
		}), http.StatusForbidden, "forbidden")
		requireNativeCode(t, f.request(t, writeOnly, http.MethodDelete, f.base+"/actions/"+action.ID, nil), http.StatusForbidden, "forbidden")

		requireNativeStatus(t, f.request(t, runnerMember, http.MethodPatch, f.base+"/actions/"+action.ID, projectActionPatch{
			Mutation: tracker.Mutation{IdempotencyKey: "runner-patch"}, ExpectedRevision: 1, Name: &name,
		}), http.StatusOK)
		requireNativeStatus(t, f.request(t, runnerMember, http.MethodPost, f.base+"/actions/"+action.ID+"/runs", projectActionRunRequest{
			Mutation: tracker.Mutation{IdempotencyKey: "runner-run"}, WorkspaceID: workspaceID,
		}), http.StatusAccepted)
		requireNativeStatus(t, f.request(t, runnerMember, http.MethodDelete, f.base+"/actions/"+action.ID, nil), http.StatusNoContent)
	})

	t.Run("user isolation restricts actions to owner and admin", func(t *testing.T) {
		t.Parallel()
		f := newHostedSecurityFixture(t, func(cfg *Config) {
			cfg.Workspace = &WorkspaceConfig{Enabled: true, Terminal: WorkspaceTerminalConfig{Isolation: workspacesession.IsolationUser}}
		})
		admin := f.user(t, "admin", "admin", "admin@example.test", "", "")
		workspaceID := seedReadyWorkspace(t, f, admin)
		runnerMember := f.user(t, "runner", "member", "runner@example.test", "write", "")
		f.grant(t, runnerMember, true, true)

		createResp := f.request(t, admin, http.MethodPost, f.base+"/actions", projectActionRequest{
			Mutation: tracker.Mutation{IdempotencyKey: "admin-create"}, Name: "Tests", Command: "go test ./...",
		})
		requireNativeStatus(t, createResp, http.StatusCreated)
		var action workspacesession.Action
		decodeHubResponse(t, createResp, &action)

		requireNativeCode(t, f.request(t, runnerMember, http.MethodPost, f.base+"/actions", projectActionRequest{
			Mutation: tracker.Mutation{IdempotencyKey: "member-user-iso-create"}, Name: "Denied", Command: "true",
		}), http.StatusForbidden, "forbidden")
		requireNativeCode(t, f.request(t, runnerMember, http.MethodPost, f.base+"/actions/"+action.ID+"/runs", projectActionRunRequest{
			Mutation: tracker.Mutation{IdempotencyKey: "member-user-iso-run"}, WorkspaceID: workspaceID,
		}), http.StatusForbidden, "forbidden")
		requireNativeStatus(t, f.request(t, admin, http.MethodPost, f.base+"/actions/"+action.ID+"/runs", projectActionRunRequest{
			Mutation: tracker.Mutation{IdempotencyKey: "admin-user-iso-run"}, WorkspaceID: workspaceID,
		}), http.StatusAccepted)
	})

	t.Run("support sessions require container isolation", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name      string
			isolation string
			want      int
		}{
			{name: "sandbox isolation refuses support session", isolation: workspacesession.IsolationSandbox, want: http.StatusForbidden},
			{name: "container isolation allows support session", isolation: workspacesession.IsolationContainer, want: http.StatusCreated},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				f := newHostedSecurityFixture(t, func(cfg *Config) {
					cfg.Workspace = &WorkspaceConfig{Enabled: true, Terminal: WorkspaceTerminalConfig{Isolation: tc.isolation}}
				})
				supportOwner := f.user(t, "support_owner", "owner", "owner@example.test", "", "support@example.test")
				resp := f.request(t, supportOwner, http.MethodPost, f.base+"/actions", projectActionRequest{
					Mutation: tracker.Mutation{IdempotencyKey: "support-create"}, Name: "Tests", Command: "go test ./...",
				})
				requireNativeStatus(t, resp, tc.want)
			})
		}
	})
}
