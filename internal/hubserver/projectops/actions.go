package projectops

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/postgres"
	"github.com/digitaldrywood/detent/internal/hubserver/receiptstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workspacehub"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspacesession"
)

type ProjectActionList struct {
	Items []workspacesession.Action `json:"items"`
}

type ProjectActionRequest struct {
	tracker.Mutation
	Name                  string `json:"name"`
	Command               string `json:"command"`
	Keybinding            string `json:"keybinding,omitempty"`
	Icon                  string `json:"icon,omitempty"`
	PreviewURL            string `json:"preview_url,omitempty"`
	OpenPreview           bool   `json:"open_preview,omitempty"`
	RunOnWorktreeCreation bool   `json:"run_on_worktree_creation,omitempty"`
}

type ProjectActionPatch struct {
	tracker.Mutation
	ExpectedRevision tracker.Revision `json:"expected_revision"`
	Name             *string          `json:"name,omitempty"`
	Command          *string          `json:"command,omitempty"`
	Keybinding       *string          `json:"keybinding,omitempty"`
	Icon             *string          `json:"icon,omitempty"`
	PreviewURL       *string          `json:"preview_url,omitempty"`

	OpenPreview           *bool `json:"open_preview,omitempty"`
	RunOnWorktreeCreation *bool `json:"run_on_worktree_creation,omitempty"`
}

type ProjectActionRunRequest struct {
	tracker.Mutation
	WorkspaceID            string           `json:"workspace_id"`
	ExpectedActionRevision tracker.Revision `json:"expected_action_revision,omitempty"`
}

type ProjectActionRunList struct {
	ChangeSequence int64                  `json:"change_sequence"`
	Items          []workspacesession.Run `json:"items"`
}

type ProjectActionRunReceipt struct {
	RunID string `json:"run_id"`
}

type ActionDeps struct {
	Repository                   tenantstore.Repository
	AccessRepository             tenantstore.Repository
	Clock                        func() time.Time
	RunDetailStore               func() attachment.DetailStore
	ContentContext               func(ctx context.Context) context.Context
	InvalidAPIRequest            func(c echo.Context, err error) error
	NativeAPIError               func(c echo.Context, err error, attributes ...any) error
	AuthorizeAccessScope         func(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope, write bool) error
	RecheckProjectRecordMutation func(ctx context.Context, scope hubscope.NativeScope) error
	NativeOperation              func(scope hubscope.NativeScope, method, suffix string) string
	WorkItemRecordReceipt        func(ctx context.Context, scope hubscope.NativeScope, operation, key, hash string) (eventstore.Receipt, bool, error)
	RequireFeatureRecord         func(ctx context.Context, w tenantstore.Writer, feature string, now time.Time) error
	ChargeProjectCommand         func(ctx context.Context, w tenantstore.Writer, scope hubscope.NativeScope, operation, key string) error
	AccessRead                   func(ctx context.Context, organization tracker.OrganizationID, fn func(tenantstore.Reader) error) error
	AccessWrite                  func(ctx context.Context, organization tracker.OrganizationID, fn func(tenantstore.Writer) error) error
	RelayArchiveReference        func(ctx context.Context, org tracker.OrganizationID, ref attachment.ArchiveReference) (attachment.ArchiveReference, error)
	RetainRelayArchive           func(ctx context.Context, w tenantstore.Writer, org tracker.OrganizationID, project tracker.ProjectID, ownerID, kind string, ref attachment.ArchiveReference, now time.Time) error
	RequireWorkspaces            func() error
	TerminalIsolation            func() string
	ReadRelayWorkspaceForActor   func(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope, workspaceID string) (workspacehub.Record, error)
	CommandCreateAction          func(ctx context.Context, scope hubscope.NativeScope, request ProjectActionRequest) (json.RawMessage, error)
	CommandPatchAction           func(ctx context.Context, scope hubscope.NativeScope, id string, request ProjectActionPatch) (json.RawMessage, error)
	CommandDeleteAction          func(ctx context.Context, scope hubscope.NativeScope, id string) (json.RawMessage, error)
	CommandRunAction             func(ctx context.Context, scope hubscope.NativeScope, id string, request ProjectActionRunRequest) (json.RawMessage, error)
}

type ActionService struct {
	deps ActionDeps
}

func NewActions(deps ActionDeps) *ActionService {
	return &ActionService{deps: deps}
}

func actionKeybindingTaken() error {
	return hubapi.NativePublicInvalid("The keybinding is already used by another action")
}

func actionRunReadOnly() error {
	return &hubapi.NativeError{
		Code: "read_only", Message: "A run is refused while the attempt is still using this worktree",
		Status:        http.StatusConflict,
		PublicMessage: true,
	}
}

func actionRunCapabilityMissing() error {
	return &hubapi.NativeError{
		Code: "capability_missing", Message: "The workspace does not serve project actions",
		Status:        http.StatusConflict,
		PublicMessage: true,
	}
}

func actionRunnerForbidden(message string) error {
	return &hubapi.NativeError{
		Code:          "forbidden",
		Message:       message,
		Status:        http.StatusForbidden,
		PublicMessage: true,
	}
}

func (a *ActionService) terminalIsolation() string {
	if a.deps.TerminalIsolation == nil {
		return ""
	}
	return a.deps.TerminalIsolation()
}

func (a *ActionService) authorizeActionRunnerRead(ctx context.Context, scope hubscope.NativeScope) error {
	if scope.Credential.Hosted == nil {
		return nil
	}
	read := a.deps.AccessRead
	if read == nil {
		read = func(ctx context.Context, organization tracker.OrganizationID, fn func(tenantstore.Reader) error) error {
			return a.deps.Repository.ReadTenant(ctx, organization, corestore.Serving, fn)
		}
	}
	return hubapi.ProjectRecordError(read(ctx, scope.Organization, func(r tenantstore.Reader) error {
		return a.authorizeActionRunner(ctx, r, scope)
	}))
}

func (a *ActionService) authorizeActionRunner(ctx context.Context, r accessstore.Reader, scope hubscope.NativeScope) error {
	if scope.Credential.Hosted == nil {
		return nil
	}
	role := scope.Credential.HostedRole
	if scope.Credential.EntryKey == nil || scope.Credential.EntryKey.Kind != "service" {
		member, err := r.AccessMember(ctx, scope.Credential.Hosted.Subject)
		if errors.Is(err, corestore.ErrNotFound) || (err == nil && !member.Active) {
			return actionRunnerForbidden("Project actions require the project's runner grant")
		}
		if err != nil {
			return err
		}
		role = accessstore.LesserRole(member.Role, scope.Credential.HostedRole)
	}
	grant, err := r.AccessProjectGrant(ctx, scope.Credential.Hosted.Subject, scope.Project, role)
	if errors.Is(err, corestore.ErrNotFound) || (err == nil && !grant.ManageRunner) {
		return actionRunnerForbidden("Project actions require the project's runner grant")
	}
	if err != nil {
		return err
	}
	isolation := a.terminalIsolation()
	if isolation == workspacesession.IsolationUser && role != "owner" && role != "admin" {
		return actionRunnerForbidden("This organization runs workspace commands as the runner's own user, which only an owner or admin may use")
	}
	if (scope.Credential.Hosted.SupportReason != "" || scope.Credential.Hosted.SupportActor != "") && isolation != workspacesession.IsolationContainer {
		return actionRunnerForbidden("A support session may use project actions only at container isolation")
	}
	return nil
}

func (a *ActionService) ListProjectActions(c echo.Context) error {
	if err := hubapi.ValidateNativeQuery(c.QueryParams()); err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	value, err := a.ReadActionRecords(c.Request().Context(), hubscope.NativeRequestScope(c))
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusOK, value)
}

func (a *ActionService) CreateProjectAction(c echo.Context) error {
	var request ProjectActionRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return a.deps.InvalidAPIRequest(c, err)
	}
	value, err := a.deps.CommandCreateAction(c.Request().Context(), hubscope.NativeRequestScope(c), request)
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusCreated, value)
}

func (a *ActionService) PatchProjectAction(c echo.Context) error {
	var request ProjectActionPatch
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return a.deps.InvalidAPIRequest(c, err)
	}
	value, err := a.deps.CommandPatchAction(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("action"), request)
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusOK, value)
}

func (a *ActionService) DeleteProjectAction(c echo.Context) error {
	_, err := a.deps.CommandDeleteAction(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("action"))
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.NoContent(http.StatusNoContent)
}

func (a *ActionService) CreateProjectActionRun(c echo.Context) error {
	var request ProjectActionRunRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return a.deps.InvalidAPIRequest(c, err)
	}
	value, err := a.deps.CommandRunAction(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("action"), request)
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusAccepted, value)
}

func (a *ActionService) ListProjectActionRuns(c echo.Context) error {
	if err := hubapi.ValidateNativeQuery(c.QueryParams()); err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	limit, err := hubapi.ParsePageLimit(c.QueryParam("limit"))
	if err != nil {
		return a.deps.NativeAPIError(c, hubapi.NativePublicInvalid("Page limit is invalid"))
	}
	value, err := a.ReadActionRuns(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("action"), limit)
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.JSONBlob(http.StatusOK, value)
}

func (a *ActionService) GetProjectActionRun(c echo.Context) error {
	run, err := a.readActionRunForRequest(c)
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.JSON(http.StatusOK, run.Resource())
}

func (a *ActionService) GetProjectActionRunOutput(c echo.Context) error {
	run, err := a.readActionRunForRequest(c)
	if err != nil {
		return a.deps.NativeAPIError(c, err)
	}
	return c.Blob(http.StatusOK, "text/plain; charset=utf-8", []byte(run.Output))
}

func (a *ActionService) readActionRunForRequest(c echo.Context) (ActionRunRecord, error) {
	if err := hubapi.ValidateNativeQuery(c.QueryParams()); err != nil {
		return ActionRunRecord{}, err
	}
	return a.ReadActionRun(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("action"), c.Param("run"))
}

func ActionRunReasonFor(workspaceReason string) string {
	if workspaceReason == workspacesession.ReasonLeaseLost {
		return workspacesession.RunReasonLeaseLost
	}
	return workspacesession.RunReasonWorkspaceEnd
}

func ValidActionRunReason(value string) bool {
	switch value {
	case workspacesession.RunReasonLeaseLost, workspacesession.RunReasonStreamClosed,
		workspacesession.RunReasonKilled, workspacesession.RunReasonWorkspaceEnd:
		return true
	}
	return false
}

func ForwardRunStatus(from, to string) bool {
	if !workspacesession.ValidRunStatus(to) || workspacesession.TerminalRunStatus(from) {
		return false
	}
	switch from {
	case workspacesession.RunQueued:
		return true
	case workspacesession.RunRunning:
		return to != workspacesession.RunQueued
	}
	return false
}

var ErrActionRunClaimed = errors.New("the action run is already claimed")

func (a *ActionService) ReadActionRuns(ctx context.Context, scope hubscope.NativeScope, actionID string, limit int) (json.RawMessage, error) {
	var rows []postgres.ActionRun
	var sequence int64
	repository, ok := a.deps.AccessRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return nil, hubapi.NativeWorkItemStorageUnavailable()
	}
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
		if err := a.deps.AuthorizeAccessScope(ctx, reader, scope, false); err != nil {
			return err
		}
		owner, ok := reader.(postgres.RelayActionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if _, err := owner.ProjectAction(ctx, scope.Project, actionID); err != nil {
			return err
		}
		head, err := reader.BoardSequence(ctx, scope.Project)
		sequence = head.Sequence
		if err != nil {
			return err
		}
		rows, err = owner.RecentActionRuns(ctx, scope.Project, actionID, nil, limit)
		return err
	})
	if err != nil {
		return nil, hubapi.ProjectRecordError(err)
	}
	response := ProjectActionRunList{ChangeSequence: sequence, Items: make([]workspacesession.Run, 0, len(rows))}
	for _, row := range rows {
		record, err := a.ActionRunRecord(ctx, row, false)
		if err != nil {
			return nil, err
		}
		response.Items = append(response.Items, record.Resource())
	}
	return json.Marshal(response)
}

func (a *ActionService) ReadActionRun(ctx context.Context, scope hubscope.NativeScope, actionID, runID string) (ActionRunRecord, error) {
	var row postgres.ActionRun
	err := a.deps.AccessRead(ctx, scope.Organization, func(reader tenantstore.Reader) error {
		if err := a.deps.AuthorizeAccessScope(ctx, reader, scope, false); err != nil {
			return err
		}
		owner, ok := reader.(postgres.RelayActionReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		if _, err := owner.ProjectAction(ctx, scope.Project, actionID); err != nil {
			return err
		}
		var err error
		row, err = owner.ActionRun(ctx, postgres.ActionRunInput{OrganizationID: scope.Organization, ProjectID: scope.Project, ID: runID})
		return err
	})
	if err != nil {
		return ActionRunRecord{}, hubapi.ProjectRecordError(err)
	}
	if row.ActionID != actionID {
		return ActionRunRecord{}, hubapi.NativeNotFound()
	}
	return a.ActionRunRecord(ctx, row, true)
}

func (a *ActionService) ActionRunRecord(ctx context.Context, row postgres.ActionRun, output bool) (ActionRunRecord, error) {
	command := attachment.ArchiveReference{Key: row.CommandObjectKey, SHA256: row.CommandSha256, CompressedSize: row.CommandBytes, UncompressedSize: row.CommandContentBytes, Codec: "gzip", SchemaVersion: 1, Kind: "archive", Retention: attachment.ArchiveRetention}
	if command.Validate(string(row.OrganizationID)) != nil || command.UncompressedSize > workspacesession.MaxExecCommandBytes || a.deps.RunDetailStore() == nil {
		return ActionRunRecord{}, artifact.ErrIntegrity
	}
	raw, err := a.deps.RunDetailStore().ReadDetail(ctx, string(row.OrganizationID), command)
	if err != nil {
		return ActionRunRecord{}, err
	}
	record := ActionRunRecord{OrganizationID: row.OrganizationID, ProjectID: row.ProjectID, ID: row.ID, ActionID: row.ActionID, WorkspaceID: row.WorkspaceID, Command: string(raw), Status: row.Status, Reason: row.Reason, StartedAt: row.StartedAt, FinishedAt: row.FinishedAt, OutputBytes: row.OutputContentBytes, Truncated: row.Truncated, ClaimedBy: row.ClaimedBy, Revision: row.Revision, CreatedBy: row.CreatedBy, CreatedAt: row.CreatedAt, UpdatedAt: row.UpdatedAt}
	if row.ExitCode.Valid {
		record.ExitCode = new(int(row.ExitCode.Int32))
	}
	if row.OutputObjectKey != nil {
		ref := attachment.ArchiveReference{Key: *row.OutputObjectKey, SHA256: row.OutputSha256, CompressedSize: row.OutputBytes, UncompressedSize: row.OutputContentBytes, Codec: "gzip", SchemaVersion: 1, Kind: "archive", Retention: attachment.ArchiveRetention}
		if ref.Validate(string(row.OrganizationID)) != nil || ref.UncompressedSize > workspacesession.MaxExecOutputBytes {
			return ActionRunRecord{}, artifact.ErrIntegrity
		}
		if output {
			ref, err = a.deps.RelayArchiveReference(ctx, row.OrganizationID, ref)
			if err != nil {
				return ActionRunRecord{}, err
			}
			raw, err := hubcontent.ReadChangeContent(a.deps.ContentContext(ctx), string(row.OrganizationID), ref)
			if err != nil {
				return ActionRunRecord{}, err
			}
			record.Output = string(raw)
		}
	} else if row.OutputContentBytes != 0 || row.OutputBytes != 0 || row.OutputSha256 != "" {
		return ActionRunRecord{}, artifact.ErrIntegrity
	}
	record.OutputArtifact = actionRunOutputPath(record)
	return record, nil
}

func (a *ActionService) QueueActionRunRecord(ctx context.Context, scope hubscope.NativeScope, actionID string, request ProjectActionRunRequest) (json.RawMessage, error) {
	if strings.TrimSpace(request.IdempotencyKey) == "" || len(request.IdempotencyKey) > 128 {
		return nil, hubapi.NativePublicInvalid("An idempotency key of at most 128 bytes is required")
	}
	if err := a.deps.RecheckProjectRecordMutation(ctx, scope); err != nil {
		return nil, err
	}
	if err := a.authorizeActionRunnerRead(ctx, scope); err != nil {
		return nil, err
	}
	operation := a.deps.NativeOperation(scope, "POST", "/actions/"+url.PathEscape(actionID)+"/runs")
	hash, err := hubapi.CommandHash(request)
	if err != nil {
		return nil, err
	}
	content := eventstore.NewContent(a.deps.RunDetailStore())
	if receipt, found, err := a.deps.WorkItemRecordReceipt(ctx, scope, operation, request.IdempotencyKey, hash); found || err != nil {
		if err != nil {
			return nil, err
		}
		return content.Receipt(ctx, receipt)
	}
	if err := a.deps.RequireWorkspaces(); err != nil {
		return nil, err
	}
	id := hubapi.NewID("actionrun")
	raw, err := json.Marshal(ProjectActionRunReceipt{RunID: id})
	if err != nil {
		return nil, err
	}
	now := a.deps.Clock().UTC()
	receipt, err := content.PrepareReceipt(ctx, eventstore.Receipt{OrganizationID: scope.Organization, ActorID: scope.Credential.ID, Operation: operation, CommandKey: request.IdempotencyKey, RequestHash: hash, CreatedAt: now, ResponseReplayUntilNs: now.Add(receiptstore.ReplayRetention).UnixNano()}, raw)
	if err != nil {
		return nil, err
	}
	var replay *eventstore.Receipt
	err = a.deps.AccessWrite(ctx, scope.Organization, func(writer tenantstore.Writer) error {
		if err := a.deps.AuthorizeAccessScope(ctx, writer, scope, true); err != nil {
			return err
		}
		if err := a.authorizeActionRunner(ctx, writer, scope); err != nil {
			return err
		}
		if err := writer.LockWorkItemProject(ctx, scope.Project); err != nil {
			return err
		}
		stored, err := writer.Receipt(ctx, scope.Credential.ID, operation, request.IdempotencyKey)
		if err == nil {
			if stored.RequestHash != hash {
				return hubapi.NativeConflict(0)
			}
			replay = &stored
			return nil
		}
		if !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		if err := hubapi.FromFeatureError(a.deps.RequireFeatureRecord(ctx, writer, "collaboration", a.deps.Clock())); err != nil {
			return err
		}
		owner, ok := writer.(postgres.RelayActionWriter)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		action, err := owner.ProjectAction(ctx, scope.Project, actionID)
		if err != nil {
			return err
		}
		if request.ExpectedActionRevision != 0 && int64(request.ExpectedActionRevision) != action.Action.Revision {
			return hubapi.NativeConflict(tracker.Revision(action.Action.Revision))
		}
		workspace, err := a.deps.ReadRelayWorkspaceForActor(ctx, writer, scope, strings.TrimSpace(request.WorkspaceID))
		if err != nil {
			return err
		}
		if !workspacesession.Bound(workspace.State) {
			return hubapi.NativeStaleExecution("The workspace is not bound to a runner")
		}
		if workspace.ReadOnly {
			return actionRunReadOnly()
		}
		if workspace.Capabilities == nil || !workspace.Capabilities.Has(workspacesession.CapabilityExec) {
			return actionRunCapabilityMissing()
		}
		run, err := owner.CreateActionRun(ctx, postgres.CreateActionRunInput{OrganizationID: scope.Organization, ProjectID: scope.Project, ID: id, ActionID: actionID, WorkspaceID: workspace.ID, CreatedBy: scope.Actor().PrincipalID, CreatedAt: now})
		if err != nil {
			return err
		}
		if run.CommandObjectKey != action.Command.Key || run.CommandSha256 != action.Command.SHA256 {
			return artifact.ErrIntegrity
		}
		if err := a.deps.RetainRelayArchive(ctx, writer, scope.Organization, scope.Project, id, "project-action-run-command", action.Command, now); err != nil {
			return err
		}
		_, err = writer.PutReceipt(ctx, receipt)
		return err
	})
	if err != nil {
		return nil, hubapi.ProjectRecordError(err)
	}
	if replay != nil {
		return content.Receipt(ctx, *replay)
	}
	return raw, nil
}
