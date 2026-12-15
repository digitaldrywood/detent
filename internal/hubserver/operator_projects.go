package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/digitaldrywood/detent/internal/apikey"
	chatpkg "github.com/digitaldrywood/detent/internal/chat"
	workflowconfig "github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/projecticon"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type hubProjectExecutor struct{ service *Service }

func (e hubProjectExecutor) OpenConnection(ctx context.Context) error {
	if _, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead}); err != nil {
		return err
	}
	return e.service.operatorChat.AttachConnection(ctx)
}
func projectToolScope(name string, read bool) apikey.Scope {
	if read {
		return apikey.ScopeRead
	}
	switch name {
	case "apply_local_project_policy", "resume_local_project", "drain_local_project", "detach_local_project", "command_git_hub_batch", "create_native_project", "create_hosted_project", "rename_project", "set_project_icon", "set_organization_logo", "update_project_integration", "bind_native_repository", "cutover_project", "approve_project_policy", "revoke_project_policy", "remove_project_secret", "import_sprite_usage", operatortool.UpdateSpritePool, operatortool.UpdateProjectSpriteAllocation, operatortool.PauseProject, operatortool.UnpauseProject:
		return apikey.ScopeAdmin
	}
	return apikey.ScopeWrite
}
func (e hubProjectExecutor) ListTools(ctx context.Context) ([]operatortool.Definition, error) {
	if _, err := e.service.authorizeCatalog(ctx, operatortool.Requirement{Scope: apikey.ScopeRead}); err != nil {
		return nil, err
	}
	defs := []operatortool.Definition{}
	for _, d := range append(operatortool.ProjectCatalog(), operatortool.LocalProjectCatalog()...) {
		if operatortool.IsModelSelection(d.Name) && !e.modelSelectionCatalogAllowed(ctx, d) {
			continue
		}
		if d.Name == "project_settings" || d.Name == "demo_setup_scenarios" {
			continue
		}
		if e.service.config.Hosted == nil && d.Name == "create_hosted_project" || e.service.config.Hosted != nil && d.Name == "create_native_project" {
			continue
		}
		requirement := operatortool.Requirement{Scope: projectToolScope(d.Name, d.Annotations.ReadOnly)}
		if d.Name == "set_organization_logo" {
			requirement.OrganizationWide = true
		}
		if d.Name == "resume_local_project" {
			requirement.ResourceKind = "runners"
		}
		if requirement.Scope == apikey.ScopeWrite {
			requirement.ResourceKind = "project"
		}
		if _, err := e.service.authorizeCatalog(ctx, requirement); err == nil {
			defs = append(defs, d)
		}
	}
	for _, d := range operatortool.CommandCatalog() {
		if d.Name == operatortool.ActionResult || d.Name == operatortool.ConnectionInfo {
			defs = append(defs, d)
		}
	}
	return defs, nil
}
func (e hubProjectExecutor) Execute(ctx context.Context, call operatortool.Call) (result operatortool.Result, resultErr error) {
	ctx = e.service.database.policyContext(ctx)
	d, known := operatortool.Lookup(call.Name)
	if !known {
		return result, operatortool.ErrUnknownTool
	}
	if call.Name == operatortool.ConnectionInfo || call.Name == operatortool.ActionResult {
		return e.connectionRead(ctx, call)
	}
	if operatortool.IsLocalProjectTool(call.Name) {
		r, err := operatortool.DecodeLocalProjectArguments(call.Name, call.Arguments, true)
		if err != nil {
			return result, err
		}
		scope := apikey.ScopeAdmin
		if d.Annotations.ReadOnly {
			scope = apikey.ScopeRead
		}
		requirement := operatortool.Requirement{Scope: scope, ProjectID: r.ProjectID}
		if call.Name == "resume_local_project" {
			requirement.ResourceKind = "runners"
		}
		if _, err := operatortool.AuthorizeCurrent(ctx, requirement); err != nil {
			if call.Name == "resume_local_project" {
				return result, fmt.Errorf("%w: resume_local_project requires runner administration (manage_runner) and admin scope", err)
			}
			return result, err
		}
		if !d.Annotations.ReadOnly {
			connection := operatortool.CurrentConnection(ctx)
			metadata, err := (mutation.Metadata{PrincipalID: connection.Identity.PrincipalID, OrganizationID: connection.Identity.OrganizationID, ProjectID: r.ProjectID, Action: call.Name, Source: "mcp", CorrelationID: hubapi.NewID("mcp"), Confirmation: "none"}).Bind(r.RequestID, call.Arguments)
			if err != nil {
				return result, operatortool.ErrInvalidArguments
			}
			defer func() {
				outcome := "submitted"
				if resultErr != nil {
					outcome = "failed"
				}
				e.AuditAction(ctx, chatpkg.Action{Mutation: metadata}, outcome)
			}()
		}
		if call.Name == operatortool.RunnerProjectDiagnostics {
			return e.runnerProjectDiagnostics(ctx, r)
		}
		return e.localProjectConfiguration(ctx, call.Name, r)
	}
	if d.Meta.Toolset != "projects" {
		return operatortool.NewAuthorizedExecutor(nil).Execute(ctx, call)
	}
	if call.Name == "monthly_usage_costs" {
		return e.monthlyUsageCosts(ctx, call.Arguments)
	}
	if call.Name == "sprite_usage_costs" {
		return e.spriteUsageCosts(ctx, call.Arguments)
	}
	if d.Annotations.ReadOnly {
		return e.read(ctx, call)
	}
	connection := operatortool.CurrentConnection(ctx)
	m := mutation.Metadata{PrincipalID: connection.Identity.PrincipalID, OrganizationID: connection.Identity.OrganizationID, Action: call.Name, Source: "mcp", CorrelationID: hubapi.NewID("mcp"), Confirmation: "none"}
	defer func() {
		outcome := "submitted"
		if resultErr != nil {
			outcome = "failed"
		}
		if errors.Is(resultErr, operatortool.ErrAccessDenied) {
			outcome = "denied"
		}
		e.AuditAction(ctx, chatpkg.Action{Mutation: m}, outcome)
	}()
	if call.Name == "rename_project" {
		var args operatortool.RenameProjectArguments
		if err := operatortool.DecodeProjectArguments(call.Arguments, &args); err != nil {
			return result, err
		}
		if args.OrganizationID != connection.Identity.OrganizationID {
			return result, operatortool.ErrAccessDenied
		}
		raw, err := json.Marshal(operatortool.ProjectRequest[operatortool.RenameProjectInput]{ProjectID: args.ProjectID, RequestID: args.RequestID, Input: operatortool.RenameProjectInput{Name: args.Name, ExpectedRevision: args.ExpectedRevision}})
		if err != nil {
			return result, err
		}
		call.Arguments = raw
	}
	if call.Name == "set_organization_logo" {
		var args operatortool.SetOrganizationLogoArguments
		if err := operatortool.DecodeProjectArguments(call.Arguments, &args); err != nil {
			return result, err
		}
		if args.OrganizationID != connection.Identity.OrganizationID {
			return result, operatortool.ErrAccessDenied
		}
		if args.Remove && len(args.Content) != 0 {
			return result, operatortool.ErrInvalidArguments
		}
		if !args.Remove {
			content, err := projecticon.Normalize(args.Content)
			if err != nil {
				return result, operatortool.ErrInvalidArguments
			}
			args.Content = content
		}
		raw, err := json.Marshal(operatortool.ProjectRequest[operatortool.SetOrganizationLogoInput]{RequestID: args.RequestID, Input: operatortool.SetOrganizationLogoInput{Content: args.Content, Remove: args.Remove, ExpectedRevision: args.ExpectedRevision}})
		if err != nil {
			return result, err
		}
		call.Arguments = raw
	}

	if call.Name == "set_project_icon" {
		var args operatortool.SetProjectIconArguments
		if err := operatortool.DecodeProjectArguments(call.Arguments, &args); err != nil {
			return result, err
		}
		if args.OrganizationID != connection.Identity.OrganizationID {
			return result, operatortool.ErrAccessDenied
		}
		if args.Icon.Kind == "image" {
			normalized, err := projecticon.Normalize(args.Content)
			if err != nil {
				return result, operatortool.ErrInvalidArguments
			}
			args.Content = normalized
		}
		raw, err := json.Marshal(operatortool.ProjectRequest[operatortool.SetProjectIconInput]{ProjectID: args.ProjectID, RequestID: args.RequestID, Input: operatortool.SetProjectIconInput{Icon: args.Icon, Content: args.Content, ExpectedRevision: args.ExpectedRevision}})
		if err != nil {
			return result, err
		}
		call.Arguments = raw
	}

	var selector struct {
		ProjectID string          `json:"project_id"`
		RequestID string          `json:"request_id"`
		Input     json.RawMessage `json:"input"`
	}
	selectorErr := operatortool.DecodeProjectArguments(call.Arguments, &selector)
	if call.Name == "set_project_icon" || call.Name == "set_organization_logo" {
		selectorErr = json.Unmarshal(call.Arguments, &selector)
	}
	if err := selectorErr; err != nil {
		return result, err
	}
	if strings.TrimSpace(selector.RequestID) == "" {
		return result, &operatortool.RequestError{Code: "invalid_request", Message: "request_id: a nonempty business retry key is required"}
	}
	if len(selector.Input) == 0 || selector.Input[0] != '{' {
		return result, &operatortool.RequestError{Code: "invalid_request", Message: "input: must be an object"}
	}
	if strings.TrimSpace(selector.ProjectID) == "" && call.Name != "create_native_project" && call.Name != "create_hosted_project" && !operatortool.IsOrganizationModelSelection(call.Name) && call.Name != operatortool.UpdateSpritePool && call.Name != "set_organization_logo" {
		return result, &operatortool.RequestError{Code: "invalid_request", Message: "project_id: is required"}
	}
	if (call.Name == "create_native_project" || call.Name == "create_hosted_project") && selector.ProjectID != "" {
		return result, &operatortool.RequestError{Code: "invalid_request", Message: "project_id: must be omitted when creating a project"}
	}
	ctx, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: projectToolScope(call.Name, false), ProjectID: selector.ProjectID})
	if err != nil {
		return result, err
	}
	// Decode the concrete command before it can appear in an approval preview.
	if _, err := e.command(ctx, call, projectCommandPreview); err != nil {
		return result, projectToolError(err)
	}
	if err := e.service.operatorChat.CheckConnection(ctx); err != nil {
		return result, err
	}
	if previous, found, err := e.service.operatorChat.RetryResult(ctx, chatpkg.ActionKind(call.Name), selector.RequestID, call.Arguments); err != nil {
		return result, err
	} else if found {
		if err := e.authorizeCreatedProjectResult(ctx, string(previous.Kind), json.RawMessage(previous.Result), previous.Status); err != nil {
			return result, err
		}
		return e.actionResult(previous)
	}
	m.ProjectID = selector.ProjectID
	m, err = m.Bind(selector.RequestID, call.Arguments)
	if err != nil {
		return result, operatortool.ErrInvalidArguments
	}
	if replay, err := e.command(ctx, call, projectCommandReplay); err != nil {
		return result, projectToolError(err)
	} else if replay != nil {
		if err := e.authorizeCreatedProjectResult(ctx, call.Name, replay, chatpkg.ActionSucceeded); err != nil {
			return result, err
		}
		replay, err = safeProjectCommandResult(call.Name, replay)
		if err != nil {
			return result, err
		}
		return e.actionResult(chatpkg.Action{Kind: chatpkg.ActionKind(call.Name), OrganizationID: connection.Identity.OrganizationID, ProjectID: selector.ProjectID, RequestID: selector.RequestID, Status: chatpkg.ActionSucceeded, Result: string(replay)})
	}
	action, err := e.service.operatorChat.Submit(ctx, chatpkg.Action{Kind: chatpkg.ActionKind(call.Name), ProjectID: selector.ProjectID, RequestID: selector.RequestID, Arguments: call.Arguments, Title: strings.ReplaceAll(call.Name, "_", " "), Mutation: m})
	if err != nil {
		return result, projectToolError(err)
	}
	return e.actionResult(action)
}
func (e hubProjectExecutor) actionResult(action chatpkg.Action) (operatortool.Result, error) {
	if action.Kind == "approve_project_policy" {
		action.Arguments = nil
		if action.Status == chatpkg.ActionSucceeded {
			raw, err := safeProjectCommandResult(string(action.Kind), json.RawMessage(action.Result))
			if err != nil {
				return operatortool.Result{}, err
			}
			action.Result = string(raw)
		}
	}
	return hubProjectResult(struct {
		chatpkg.Action
		ResultTool string `json:"result_tool"`
	}{action, operatortool.ActionResult})
}

func hubProjectResult(value any) (operatortool.Result, error) {
	return operatortool.EncodeResult(value)
}
func projectToolError(err error) error {
	if errors.Is(err, operatortool.ErrAccessDenied) || errors.Is(err, operatortool.ErrInvalidArguments) || errors.Is(err, mutation.ErrConflict) {
		return err
	}
	if errors.Is(err, accessstore.ErrDenied) {
		return operatortool.ErrAccessDenied
	}
	var failure *hubapi.NativeError
	if errors.As(err, &failure) && (failure.Status == 401 || failure.Status == 403 || failure.Status == 404) {
		return operatortool.ErrAccessDenied
	}
	if errors.As(err, &failure) && failure.Status == http.StatusUnprocessableEntity && failure.PublicMessage {
		return &operatortool.RequestError{Code: failure.Code, Message: failure.Message}
	}
	if errors.As(err, &failure) && (failure.Code == "revision_conflict" || failure.Code == "idempotency_conflict") {
		return mutation.ErrConflict
	}
	return hubSafeChangeError(err)
}
func (e hubProjectExecutor) ExecuteAction(ctx context.Context, action chatpkg.Action) (chatpkg.ActionExecution, error) {
	ctx, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: projectToolScope(string(action.Kind), false), OrganizationID: action.OrganizationID, ProjectID: action.ProjectID})
	if err != nil {
		return chatpkg.ActionExecution{}, err
	}
	ctx = mutation.WithContext(ctx, action.Mutation)
	result, err := e.command(ctx, operatortool.Call{Name: string(action.Kind), Arguments: action.Arguments}, projectCommandExecute)
	if err != nil {
		if action.Kind == "rename_project" || action.Kind == "set_project_icon" || action.Kind == "set_organization_logo" {
			if conflict := operatorNativeConflict(err); conflict != nil {
				return chatpkg.ActionExecution{}, conflict
			}
		}
		return chatpkg.ActionExecution{}, projectToolError(err)
	}
	if err := e.authorizeCreatedProjectResult(ctx, string(action.Kind), result, chatpkg.ActionSucceeded); err != nil {
		return chatpkg.ActionExecution{}, err
	}
	result, err = safeProjectCommandResult(string(action.Kind), result)
	if err != nil {
		return chatpkg.ActionExecution{}, err
	}
	return chatpkg.ActionExecution{Message: string(result)}, nil
}
func (e hubProjectExecutor) AuditAction(ctx context.Context, action chatpkg.Action, outcome string) {
	m := action.Mutation
	m.RetryIdentity, m.InputHash = "", ""
	if outcome == "approved" || outcome == "rejected" {
		m.Confirmation = outcome
	}
	raw, _ := json.Marshal(struct { //nolint:errcheck // Audit metadata and outcome contain only strings.
		mutation.Metadata
		Outcome string `json:"outcome"`
	}{m, outcome})
	e.service.config.Logger.InfoContext(ctx, "operator mutation", "audit", string(raw))
}
func (e hubProjectExecutor) connectionRead(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	var request struct {
		ActionID string `json:"action_id,omitempty"`
	}
	if operatortool.DecodeProjectArguments(call.Arguments, &request) != nil {
		return operatortool.Result{}, operatortool.ErrInvalidArguments
	}
	if _, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead}); err != nil {
		return operatortool.Result{}, err
	}
	if err := e.service.operatorChat.CheckConnection(ctx); err != nil {
		return operatortool.Result{}, err
	}
	c := operatortool.CurrentConnection(ctx)
	if call.Name == operatortool.ConnectionInfo {
		if request.ActionID != "" {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
		return hubProjectResult(struct {
			ConnectionID string `json:"connection_id"`
		}{c.ID})
	}
	if request.ActionID == "" {
		return operatortool.Result{}, operatortool.ErrInvalidArguments
	}
	action, ok := e.service.operatorChat.Action(c.ID, request.ActionID)
	if !ok {
		return operatortool.Result{}, hubapi.ErrProjectServiceUnavailable
	}
	if _, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: projectToolScope(string(action.Kind), false), ProjectID: action.ProjectID}); err != nil {
		return operatortool.Result{}, err
	}
	if operatortool.IsModelSelection(string(action.Kind)) {
		if _, err := e.modelSelectionCommand(ctx, operatortool.Call{Name: string(action.Kind), Arguments: action.Arguments}, projectCommandPreview); err != nil {
			return operatortool.Result{}, err
		}
	}
	if err := e.authorizeCreatedProjectResult(ctx, string(action.Kind), json.RawMessage(action.Result), action.Status); err != nil {
		return operatortool.Result{}, err
	}
	return e.actionResult(action)
}

func projectCommandInput[T any](raw json.RawMessage) (operatortool.ProjectRequest[T], error) {
	var r operatortool.ProjectRequest[T]
	err := operatortool.DecodeProjectArguments(raw, &r)
	return r, err
}

type projectCommandMode int

const (
	projectCommandPreview projectCommandMode = iota
	projectCommandReplay
	projectCommandExecute
)

func (e hubProjectExecutor) command(ctx context.Context, call operatortool.Call, mode projectCommandMode) (json.RawMessage, error) {
	if operatortool.IsModelSelection(call.Name) {
		return e.modelSelectionCommand(ctx, call, mode)
	}
	s := e.service
	scope, err := e.projectScope(ctx)
	if err != nil {
		return nil, err
	}
	var input any
	var projectID, requestID, resourceID string
	feature := "collaboration"
	switch call.Name {
	case "import_sprite_usage":
		r, err := projectCommandInput[operatortool.SpriteUsageInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if !hubscope.CanManageProjectSecrets(scope.Credential) {
			return nil, operatortool.ErrAccessDenied
		}
		request := spriteUsageRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, Observations: r.Input.Observations}
		if err := validateSpriteUsageRequest(&request, s.config.Clock()); err != nil {
			return nil, operatortool.ErrInvalidArguments
		}
		if mode == projectCommandPreview {
			return nil, nil
		}
		scope.Project, scope.RequireHostedAdmin = tracker.ProjectID(r.ProjectID), true
		if mode == projectCommandReplay {
			raw, _, err := s.nativeCommandReplay(ctx, scope, "sprite_usage.import", r.RequestID, request)
			return raw, err
		}
		return s.importSpriteUsageCommand(ctx, scope, request)
	case operatortool.UpdateSpritePool:
		r, err := projectCommandInput[operatortool.SpritePoolInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if !hubscope.CanManageProjectSecrets(scope.Credential) {
			return nil, operatortool.ErrAccessDenied
		}
		if mode == projectCommandPreview {
			return nil, nil
		}
		scope.Project = tracker.ProjectID(r.ProjectID)
		command := spritePoolCommand{
			Mutation:           tracker.Mutation{IdempotencyKey: r.RequestID},
			PoolSettings:       spritePoolSettings{Placement: r.Input.Placement, MinRunners: r.Input.MinRunners, MaxRunners: r.Input.MaxRunners, IdleSeconds: r.Input.IdleSeconds, Revision: r.Input.Revision},
			Bootstrap:          r.Input.Bootstrap,
			IsolationTier:      r.Input.IsolationTier,
			ShareIdleCapacity:  r.Input.ShareIdleCapacity,
			TemplateSprite:     r.Input.TemplateSprite,
			SourceCheckpointID: r.Input.SourceCheckpointID,
		}
		if mode == projectCommandReplay {
			scope.Project, scope.RequireHostedAdmin = "", true
			raw, _, err := s.nativeCommandReplay(ctx, scope, "set_sprite_pool", r.RequestID, command)
			return raw, err
		}
		view, err := s.projectSpriteOps().SetSpritePoolCommand(ctx, scope, command)
		if err != nil {
			return nil, err
		}
		return json.Marshal(view)
	case operatortool.UpdateProjectSpriteAllocation:
		r, err := projectCommandInput[operatortool.SpriteAllocationInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if !hubscope.CanManageProjectSecrets(scope.Credential) {
			return nil, operatortool.ErrAccessDenied
		}
		if mode == projectCommandPreview {
			return nil, nil
		}
		scope.Project, scope.RequireHostedAdmin = tracker.ProjectID(r.ProjectID), true
		request := projectSpriteAllocationRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, ExpectedRevision: r.Input.ExpectedRevision, DesiredCount: r.Input.DesiredCount}
		options := hubapi.NativeCommandOptions{OperationID: projectOperationID(scope, "PUT", "/sprite-pool/allocation"), Feature: "collaboration"}
		if mode == projectCommandReplay {
			raw, _, err := s.nativeCommandReplay(ctx, scope, options.OperationID, r.RequestID, request)
			return raw, err
		}
		raw, err := s.projectSpriteOps().SetProjectSpriteAllocationRecord(ctx, scope, options.OperationID, request)
		if err != nil {
			return nil, err
		}
		s.startSpritePoolForQueue(ctx, scope)
		return raw, nil
	case operatortool.PauseProject:
		r, err := projectCommandInput[operatortool.PauseProjectInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if mode == projectCommandPreview {
			return nil, nil
		}
		scope.Project, scope.RequireHostedAdmin = tracker.ProjectID(r.ProjectID), true
		request := pauseProjectRequest{
			Mutation:  tracker.Mutation{IdempotencyKey: r.RequestID},
			Reason:    r.Input.Reason,
			ExitAt:    r.Input.ExitAt,
			ExitIssue: r.Input.ExitIssue,
		}
		if mode == projectCommandReplay {
			raw, _, err := s.nativeCommandReplay(ctx, scope, projectOperationID(scope, "PUT", "/pause"), r.RequestID, request)
			return raw, err
		}
		return s.pauseProjectCommand(ctx, scope, request)
	case operatortool.UnpauseProject:
		r, err := projectCommandInput[operatortool.UnpauseProjectInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if mode == projectCommandPreview {
			return nil, nil
		}
		scope.Project, scope.RequireHostedAdmin = tracker.ProjectID(r.ProjectID), true
		request := unpauseProjectRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}}
		if mode == projectCommandReplay {
			raw, _, err := s.nativeCommandReplay(ctx, scope, projectOperationID(scope, "DELETE", "/pause"), r.RequestID, request)
			return raw, err
		}
		return s.unpauseProjectCommand(ctx, scope, request)
	case "create_native_project":
		if s.config.Hosted != nil {
			return nil, hubapi.ErrProjectServiceUnavailable
		}
		r, err := projectCommandInput[operatortool.ProjectCreateInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		projectID, requestID = r.ProjectID, r.RequestID
		if strings.TrimSpace(r.Input.Name) == "" || len(r.Input.Name) > 200 || hubrecords.ValidateNativeStates(r.Input.States) != nil {
			return nil, operatortool.ErrInvalidArguments
		}
		request := createNativeProjectRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, Name: r.Input.Name, States: r.Input.States, RequireDependencies: r.Input.RequireDependencies}
		input = request
	case "create_hosted_project":
		if s.config.Hosted == nil || scope.Credential.Hosted == nil {
			return nil, hubapi.ErrProjectServiceUnavailable
		}
		r, err := projectCommandInput[operatortool.HostedProjectCreateInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		projectID, requestID = r.ProjectID, r.RequestID
		if !r.Input.GrantAccess || strings.TrimSpace(r.Input.Name) == "" || len(r.Input.Name) > 120 {
			return nil, operatortool.ErrInvalidArguments
		}
		input = r.Input

	case "save_onboarding":
		r, err := projectCommandInput[operatortool.OnboardingInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		request := saveOnboardingRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, Progress: r.Input.Progress}
		if request.Progress.Validate() != nil || request.Progress.Revision < 0 {
			return nil, operatortool.ErrInvalidArguments
		}
		if mode == projectCommandPreview {
			return nil, nil
		}
		scope.Project = tracker.ProjectID(r.ProjectID)
		scope.RequireHostedAdmin = projectToolScope(call.Name, false) == apikey.ScopeAdmin
		operationID := projectOperationID(scope, "PUT", "/onboarding")
		if mode == projectCommandReplay {
			raw, _, err := s.nativeCommandReplay(ctx, scope, operationID, r.RequestID, request)
			return raw, err
		}
		return s.saveOnboardingProgressCommand(ctx, scope, operationID, request)
	case "rename_project":
		r, err := projectCommandInput[operatortool.RenameProjectInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		projectID, requestID = r.ProjectID, r.RequestID
		request := renameProjectRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, Name: r.Input.Name, ExpectedRevision: r.Input.ExpectedRevision}
		input = request
	case "set_organization_logo":
		if _, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeAdmin, OrganizationWide: true}); err != nil {
			return nil, err
		}
		r, err := projectCommandInput[operatortool.SetOrganizationLogoInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if r.ProjectID != "" || !hubscope.CanManageProjectSecrets(scope.Credential) {
			return nil, operatortool.ErrAccessDenied
		}
		scope.Project, scope.RequireHostedAdmin = "", true
		if mode == projectCommandPreview {
			return nil, nil
		}
		request := setOrganizationLogoRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, Content: r.Input.Content, Remove: r.Input.Remove, ExpectedRevision: r.Input.ExpectedRevision}
		if mode == projectCommandReplay {
			raw, _, err := s.nativeCommandReplay(ctx, scope, organizationLogoOperationID(scope), r.RequestID, request)
			return raw, err
		}
		return s.setOrganizationLogoCommand(ctx, scope, request)

	case "set_project_icon":
		r, err := projectCommandInput[operatortool.SetProjectIconInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if mode == projectCommandPreview {
			return nil, nil
		}
		scope.Project = tracker.ProjectID(r.ProjectID)
		scope.RequireHostedAdmin = true
		request := setProjectIconRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, Icon: r.Input.Icon, Content: r.Input.Content, ExpectedRevision: r.Input.ExpectedRevision}
		if mode == projectCommandReplay {
			raw, _, err := s.nativeCommandReplay(ctx, scope, projectOperationID(scope, "PUT", "/icon"), r.RequestID, request)
			return raw, err
		}
		return s.setProjectIconCommand(ctx, scope, request)

	case "update_project_integration":
		r, err := projectCommandInput[operatortool.IntegrationInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		projectID, requestID = r.ProjectID, r.RequestID
		feature = "github_integration"
		request := updateProjectIntegrationRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, ExpectedRevision: r.Input.ExpectedRevision, Intake: r.Input.Intake, Projection: r.Input.Projection, RepositoryEnabled: r.Input.RepositoryEnabled, DuplicateChallenge: r.Input.DuplicateChallenge, States: r.Input.States, WorkflowMarkdown: r.Input.WorkflowMarkdown}
		input = request
	case "start_git_hub_import":
		r, err := projectCommandInput[operatortool.ImportStartInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		projectID, requestID = r.ProjectID, r.RequestID
		feature = "github_integration"
		request := startGitHubImportRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, IssueNumber: r.Input.IssueNumber, Restart: r.Input.Restart, ExpectedRevision: r.Input.ExpectedRevision}
		input = request
	case "cutover_project":
		r, err := projectCommandInput[operatortool.CutoverInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		projectID, requestID = r.ProjectID, r.RequestID
		feature = "github_integration"
		request := CutoverRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, ClosedState: r.Input.ClosedState, DryRun: r.Input.DryRun, Checkpoint: r.Input.Checkpoint, AcceptPartial: r.Input.AcceptPartial, CloseSource: r.Input.CloseSource, DestinationURL: r.Input.DestinationURL, States: r.Input.States, InitialState: r.Input.InitialState}
		input = request
	case "command_git_hub_batch":
		r, err := projectCommandInput[operatortool.GitHubBatchInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if r.Input.Action != "discover" && r.Input.Action != "more" && r.Input.Action != "apply" && r.Input.Action != "retry" {
			return nil, operatortool.ErrInvalidArguments
		}
		projectID, requestID = r.ProjectID, r.RequestID
		request := tracker.GitHubBatchCommand{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, Revision: r.Input.Revision, Action: r.Input.Action, RunnerID: r.Input.RunnerID, Labels: r.Input.Labels, IncludeClosed: r.Input.IncludeClosed, Numbers: r.Input.Numbers, Destination: r.Input.Destination, AllowDispatch: r.Input.AllowDispatch, LabelLanes: r.Input.LabelLanes}
		input = request
	case "approve_project_policy":
		r, err := projectCommandInput[operatortool.PolicyApprovalInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if r.Input.ObservedPolicyID == "" && r.Input.Policy.Validate() != nil {
			return nil, &operatortool.RequestError{Code: "invalid_request", Message: "Policy descriptor is invalid or its identity digest does not match. Pass the entire local_project_configuration.selected_policy object unchanged as input.policy, including authored, profile, configuration, workflow and gates.human_review when returned"}
		}
		if r.Input.ObservedPolicyID == "" && workflowconfig.ValidateSharedPolicy(r.Input.Policy) != nil {
			return nil, &operatortool.RequestError{Code: "invalid_request", Message: "Policy configuration is invalid or its digest does not match the descriptor"}
		}
		if s.config.TenantRepository == nil {
			return nil, hubapi.NativeWorkItemStorageUnavailable()
		}
		scope.Project = tracker.ProjectID(r.ProjectID)
		if mode == projectCommandPreview {
			return nil, nil
		}
		change := policy.Change{ExpectedID: r.Input.ExpectedID, ObservedPolicyID: r.Input.ObservedPolicyID, Policy: r.Input.Policy}
		hash, err := hubapi.CommandHash(struct {
			Change           policy.Change
			RepositoryPolicy bool
		}{change, r.Input.RepositoryPolicy})
		if err != nil {
			return nil, err
		}
		operation := projectOperationID(scope, "PUT", "/policy")
		raw, found, err := s.AuthorizedChangeRecordReceipt(ctx, scope, operation, r.RequestID, hash)
		if err != nil || found {
			return raw, err
		}
		if mode == projectCommandReplay {
			return nil, nil
		}
		if r.Input.RepositoryPolicy {
			var record projectstore.Metadata
			err := s.config.TenantRepository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(reader tenantstore.Reader) error {
				if err := s.AuthorizeAccessScope(ctx, reader, scope, false); err != nil {
					return err
				}
				var err error
				record, err = reader.ProjectMetadata(ctx, scope.Project)
				return err
			})
			if err != nil {
				return nil, err
			}
			if record.Core.Profile != "native" || record.Settings.CheckoutRepository == "" {
				return nil, &operatortool.RequestError{Code: "invalid_request", Message: "Project has no linked repository policy; use repository_policy:false for its project policy"}
			}
		}
		approval, err := s.approveTenantProjectPolicyWithReceipt(ctx, scope, scope.Credential.ID, change, &tenantPolicyCommandReceipt{Operation: operation, Key: r.RequestID, Hash: hash})
		if err != nil {
			return nil, err
		}
		return json.Marshal(approval)
	case "revoke_project_policy":
		r, err := projectCommandInput[operatortool.PolicyRevokeInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		projectID, requestID = r.ProjectID, r.RequestID
		input = r.Input

	case "remove_project_secret":
		r, err := projectCommandInput[struct{}](call.Arguments)
		if err != nil {
			return nil, err
		}
		projectID, requestID = r.ProjectID, r.RequestID
		input = r.Input
		if !hubscope.CanManageProjectSecrets(scope.Credential) {
			return nil, operatortool.ErrAccessDenied
		}

	case "project_native_summary":
		r, err := projectCommandInput[operatortool.SummaryInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		projectID, requestID, resourceID = r.ProjectID, r.RequestID, r.Input.ItemID
		request := projectNativeSummaryRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, Body: r.Input.Body}
		input = request
	case "bind_native_repository":
		r, err := projectCommandInput[operatortool.RepositoryInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if !validCheckoutRepository(r.Input.Repository) {
			if r.Input.Source == "runner_checkout" {
				return nil, repositoryBindingRefusal("repository_invalid", "Repository must be owner/name")
			}
			return nil, operatortool.ErrInvalidArguments
		}
		if r.Input.Source != "" && r.Input.Source != "runner_checkout" {
			return nil, operatortool.ErrInvalidArguments
		}
		if mode == projectCommandPreview {
			return nil, nil
		}
		scope.Project = tracker.ProjectID(r.ProjectID)
		scope.RequireHostedAdmin = true
		request := bindNativeRepositoryRequest{Mutation: tracker.Mutation{IdempotencyKey: r.RequestID}, ExpectedRevision: r.Input.ExpectedRevision, Repository: r.Input.Repository, Source: r.Input.Source}
		suffix, feature := "/integration/repository", "github_integration"
		if r.Input.Source == "runner_checkout" {
			suffix, feature = "/onboarding/repository", "collaboration"
		}
		options := hubapi.NativeCommandOptions{OperationID: projectOperationID(scope, "POST", suffix), Feature: feature}
		if mode == projectCommandReplay {
			raw, _, err := s.nativeCommandReplay(ctx, scope, options.OperationID, r.RequestID, request)
			return raw, err
		}
		result, err := s.bindNativeRepositoryCommand(ctx, scope, options, request)
		if request.Source == "runner_checkout" {
			var refusal *hubapi.NativeError
			if errors.As(err, &refusal) && refusal.Code == "revision_conflict" {
				return nil, &operatortool.ConflictError{Code: refusal.Code, Message: "Repository binding changed; refresh project integration and retry with its current revision", CurrentRevision: int64(refusal.CurrentRevision)}
			}
		}
		return result, err
	case "advance_git_hub_import":
		r, err := projectCommandInput[operatortool.ImportAdvanceInput](call.Arguments)
		if err != nil {
			return nil, err
		}
		if r.Input.ImportID == "" {
			return nil, operatortool.ErrInvalidArguments
		}
		if mode == projectCommandPreview {
			return nil, nil
		}
		scope.Project = tracker.ProjectID(r.ProjectID)
		if mode == projectCommandReplay {
			input := struct {
				ExpectedRevision tracker.Revision `json:"expected_revision,string"`
			}{r.Input.ExpectedRevision}
			raw, _, err := s.nativeCommandReplay(ctx, scope, projectOperationID(scope, "POST", "/imports/"+r.Input.ImportID+"/advance"), r.RequestID, input)
			return raw, err
		}
		return s.githubImportService().AdvanceImportRecord(ctx, scope, r.Input.ImportID, r.Input.ExpectedRevision, r.RequestID)
	default:
		return nil, hubapi.ErrProjectServiceUnavailable
	}
	if mode == projectCommandPreview {
		return nil, nil
	}
	scope.Project = tracker.ProjectID(projectID)
	scope.RequireHostedAdmin = projectToolScope(call.Name, false) == apikey.ScopeAdmin
	suffix := map[string]string{"command_git_hub_batch": "/onboarding/issue-intake", "create_native_project": "", "create_hosted_project": "", "save_onboarding": "/onboarding", "update_project_integration": "/integration", "start_git_hub_import": "/imports", "cutover_project": "/integration/cutover", "approve_project_policy": "/policy", "revoke_project_policy": "/policy", "remove_project_secret": "/secrets/" + flySpritesToken, "project_native_summary": "/work-items/" + resourceID + "/projection"}[call.Name]
	method := "POST"
	switch call.Name {
	case "rename_project":
		method = "PATCH"
	case "save_onboarding", "update_project_integration", "approve_project_policy":
		method = "PUT"
	case "revoke_project_policy", "remove_project_secret":
		method = "DELETE"
	}
	if mode == projectCommandReplay {
		raw, _, err := s.nativeCommandReplay(ctx, scope, projectOperationID(scope, method, suffix), requestID, input)
		return raw, err
	}
	operation := projectOperationID(scope, method, suffix)
	if call.Name == "revoke_project_policy" {
		if err := s.RecheckProjectRecordMutation(ctx, scope); err != nil {
			return nil, err
		}
		return nil, &hubapi.NativeError{Code: "operation_retired", Message: "Repository configuration does not require execution approval; pause the runner or remove project access to stop work", Status: http.StatusGone, PublicMessage: true}
	}
	if call.Name == "remove_project_secret" {
		return s.TenantReceiptMutation(ctx, scope, operation, tracker.Mutation{IdempotencyKey: requestID}, input, projectSecretStatus{Kind: flySpritesToken}, func(w tenantstore.Writer) error {
			old, err := w.AccessSecret(ctx, scope.Project, flySpritesToken)
			if errors.Is(err, corestore.ErrNotFound) {
				return nil
			}
			if err != nil {
				return err
			}
			return w.DeleteAccessSecret(ctx, scope.Project, flySpritesToken, s.accessSecretAudit(scope, "remove", old.Envelope.Version))
		})
	}
	return s.executeNativeMutation(ctx, scope, hubapi.NativeCommandOptions{OperationID: operation, Feature: feature, Item: resourceID, RequireLease: call.Name == "project_native_summary"}, tracker.Mutation{IdempotencyKey: requestID}, input, nil)
}
func projectOperationID(scope hubscope.NativeScope, method, suffix string) string {
	path := "/api/v2/organizations/" + string(scope.Organization) + "/projects"
	if scope.Project != "" {
		path += "/" + string(scope.Project)
	}
	return method + " " + path + suffix
}

func safeProjectCommandResult(name string, raw json.RawMessage) (json.RawMessage, error) {
	if name == "approve_project_policy" {
		var approval policy.Approval
		if json.Unmarshal(raw, &approval) != nil {
			return nil, hubapi.ErrProjectServiceUnavailable
		}
		approval.History, approval.HistoryNext = nil, ""
		return json.Marshal(approval)
	}
	if name == "command_git_hub_batch" {
		var view githubBatchView
		if json.Unmarshal(raw, &view) != nil {
			return nil, hubapi.ErrProjectServiceUnavailable
		}
		page, err := boundedProjectBatch(view, operatortool.ProjectReadRequest{Limit: 200})
		if err != nil {
			return nil, err
		}
		return json.Marshal(page)
	}
	if name != "advance_git_hub_import" && name != "start_git_hub_import" {
		return raw, nil
	}
	var job GitHubImport
	if err := json.Unmarshal(raw, &job); err != nil {
		return nil, hubapi.ErrProjectServiceUnavailable
	}
	if job.LastError != "" {
		job.LastError = "Import transport is unavailable"
	}
	return json.Marshal(job)
}

func (e hubProjectExecutor) authorizeCreatedProjectResult(ctx context.Context, name string, raw json.RawMessage, status chatpkg.ActionStatus) error {
	if status != chatpkg.ActionSucceeded || name != "create_native_project" && name != "create_hosted_project" {
		return nil
	}
	var project tracker.NativeProject
	if json.Unmarshal(raw, &project) != nil || project.ID == "" {
		return hubapi.ErrProjectServiceUnavailable
	}
	_, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead, ProjectID: string(project.ID)})
	return err
}

func (e hubProjectExecutor) projectScope(ctx context.Context) (hubscope.NativeScope, error) {
	resolve, ok := ctx.Value(hubscope.NativeOperatorScopeKey{}).(func(context.Context) (hubscope.NativeScope, error))
	if !ok {
		return hubscope.NativeScope{}, operatortool.ErrAccessDenied
	}
	scope, err := resolve(ctx)
	if err != nil {
		return hubscope.NativeScope{}, operatortool.ErrAccessDenied
	}
	return scope, nil
}
