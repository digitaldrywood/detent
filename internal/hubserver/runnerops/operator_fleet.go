package runnerops

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	chatpkg "github.com/digitaldrywood/detent/internal/chat"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerupdate"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/mutation"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func FleetTool(name string) bool {
	if name == operatortool.Activity || name == operatortool.AnalyticsDashboard || name == operatortool.TimeSeries || name == operatortool.Reports || name == operatortool.ReportsExport || name == operatortool.GetUrgentRunnerUpdate || name == operatortool.MarkUrgentRunnerUpdate {
		return true
	}
	return slices.Contains([]string{operatortool.UpdateApply, operatortool.GetRunnerUpdate, operatortool.InstanceHealth, operatortool.NativeCapabilities, operatortool.CreateRunnerEnrollment, operatortool.RevokeRunnerEnrollment, operatortool.RevokeRunnerIdentity, operatortool.GetRunnerRouting, operatortool.ListRunnerRouting, operatortool.UpdateRunnerRouting, operatortool.UpdateRunnerHost, operatortool.GetRunnerCapacity, operatortool.UpdateRunnerCapacity, operatortool.CapacityClear, operatortool.HostedFleet, operatortool.GitHubRequestCounts}, name)
}

func FleetRequirement(name string) operatortool.Requirement {
	if name == operatortool.Activity || name == operatortool.AnalyticsDashboard || name == operatortool.TimeSeries || name == operatortool.Reports || name == operatortool.ReportsExport || name == operatortool.HostedFleet || name == operatortool.InstanceHealth || name == operatortool.NativeCapabilities {
		return operatortool.Requirement{Scope: apikey.ScopeRead}
	}
	return operatortool.Requirement{Scope: apikey.ScopeAdmin, ResourceKind: "runners"}
}

func CurrentOperator(ctx context.Context) (hubapi.APICredential, error) {
	resolve, ok := ctx.Value(OperatorResolverKey{}).(func(context.Context) (hubapi.APICredential, error))
	if !ok {
		return hubapi.APICredential{}, operatortool.ErrAccessDenied
	}
	return resolve(ctx)
}

func OperatorResult(value any) (operatortool.Result, error) {
	raw, err := json.Marshal(value)
	if err != nil || len(raw) > operatortool.MaxResultBytes {
		return operatortool.Result{}, ErrOperatorUnavailable
	}
	return operatortool.Result{Content: raw}, nil
}

func (s *Service) OpenFleetConnection(ctx context.Context) error {
	if _, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead}); err != nil {
		return err
	}
	return s.deps.OperatorChat.AttachConnection(ctx)
}

func (s *Service) ListFleetTools(ctx context.Context) ([]operatortool.Definition, error) {
	if _, err := s.deps.AuthorizeCatalog(ctx, operatortool.Requirement{Scope: apikey.ScopeRead}); err != nil {
		return nil, err
	}
	result := []operatortool.Definition{}
	credential, err := s.deps.CatalogCredential(ctx)
	if err != nil {
		return nil, operatortool.ErrAccessDenied
	}
	for _, d := range operatortool.CommandCatalog() {
		if !s.FleetReadPermitted(d.Name, credential) {
			continue
		}
		if d.Name == operatortool.ConnectionInfo || d.Name == operatortool.ActionResult {
			if s.deps.HostedEnabled {
				result = append(result, d)
			}
			continue
		}
		if !FleetTool(d.Name) || d.Name == operatortool.GetRunnerRouting && s.deps.HostedEnabled || d.Name == operatortool.HostedFleet && (credential.SessionHash == "" || !s.deps.HostedEnabled) || d.Name == operatortool.GitHubRequestCounts && s.deps.HostedEnabled || !d.Annotations.ReadOnly && s.deps.CredentialMaintenance {
			continue
		}
		if _, err := s.deps.AuthorizeCatalog(ctx, FleetRequirement(d.Name)); err == nil {
			result = append(result, d)
		}
	}
	return result, nil
}

type hubRunnerRouting struct {
	runnerauth.Runner
	Leases []hubRunnerLease `json:"leases"`
}

type hubRunnerLease struct {
	runnerauth.RunnerLease
	Policy hubRoutingPolicy `json:"policy"`
}

type hubRoutingPolicy struct {
	Schema         int                 `json:"schema"`
	ID             string              `json:"policy_id"`
	SourceRevision string              `json:"source_revision"`
	SourceDigest   string              `json:"source_digest"`
	ConfigDigest   string              `json:"config_digest"`
	Profile        string              `json:"profile,omitempty"`
	Requirements   policy.Requirements `json:"requirements"`
	Gates          policy.Gates        `json:"gates"`
}

func hubRunnerRoutingProjection(runner runnerauth.Runner) hubRunnerRouting {
	result := hubRunnerRouting{Runner: runner, Leases: make([]hubRunnerLease, len(runner.Leases))}
	for i, lease := range runner.Leases {
		pinned := lease.Policy
		result.Leases[i] = hubRunnerLease{RunnerLease: lease, Policy: hubRoutingPolicy{
			Schema: pinned.Schema, ID: pinned.ID, SourceRevision: pinned.SourceRevision,
			SourceDigest: pinned.SourceDigest, ConfigDigest: pinned.ConfigDigest, Profile: pinned.Profile,
			Requirements: pinned.Requirements, Gates: pinned.Gates,
		}}
	}
	return result
}

func hubFleetReceiptProjection(name string, raw json.RawMessage) (json.RawMessage, error) {
	if name != operatortool.UpdateRunnerRouting {
		return raw, nil
	}
	var runner runnerauth.Runner
	if err := json.Unmarshal(raw, &runner); err != nil {
		return nil, ErrOperatorUnavailable
	}
	projected, err := json.Marshal(hubRunnerRoutingProjection(runner))
	if err != nil {
		return nil, ErrOperatorUnavailable
	}
	return projected, nil
}

func (s *Service) ExecuteFleetTool(ctx context.Context, call operatortool.Call) (result operatortool.Result, resultErr error) {
	defer func() {
		if resultErr != nil {
			resultErr = fmt.Errorf("%s: %w", strings.ReplaceAll(call.Name, "_", " "), resultErr)
		}
	}()
	if call.Name == operatortool.ConnectionInfo {
		if operatortool.DecodeArguments(call.Arguments, &struct{}{}) != nil {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
		if err := s.deps.OperatorChat.CheckConnection(ctx); err != nil {
			return operatortool.Result{}, err
		}
		c := s.deps.OperatorChat.Conversation(operatortool.CurrentConnection(ctx).ID)
		return OperatorResult(struct {
			ID           string `json:"connection_id"`
			Organization string `json:"organization_id"`
		}{c.ConnectionID, c.OrganizationID})
	}
	if call.Name == operatortool.ActionResult {
		var r operatortool.ActionResultArguments
		if operatortool.DecodeArguments(call.Arguments, &r) != nil || r.ActionID == "" || len(r.ActionID) > 256 {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
		if err := s.deps.OperatorChat.CheckConnection(ctx); err != nil {
			return operatortool.Result{}, err
		}
		a, ok := s.deps.OperatorChat.Action(operatortool.CurrentConnection(ctx).ID, r.ActionID)
		if !ok {
			return operatortool.Result{}, ErrOperatorUnavailable
		}
		if _, err := operatortool.AuthorizeCurrent(ctx, FleetRequirement(string(a.Kind))); err != nil {
			return operatortool.Result{}, err
		}
		return s.FleetActionResult(ctx, a)
	}
	if !FleetTool(call.Name) {
		return operatortool.NewAuthorizedExecutor(nil).Execute(ctx, call)
	}
	if call.Name == operatortool.Activity {
		return s.deps.ExecuteActivityRead(ctx, call)
	}
	if call.Name == operatortool.AnalyticsDashboard || call.Name == operatortool.TimeSeries || call.Name == operatortool.Reports || call.Name == operatortool.ReportsExport {
		return s.deps.ExecuteAnalyticsRead(ctx, call)
	}
	if err := operatortool.ValidateFleetArguments(call.Name, call.Arguments); err != nil {
		return operatortool.Result{}, err
	}
	var r operatortool.HubFleetArguments
	if operatortool.DecodeArguments(call.Arguments, &r) != nil {
		return operatortool.Result{}, operatortool.ErrInvalidArguments
	}
	ctx, err := operatortool.AuthorizeCurrent(ctx, FleetRequirement(call.Name))
	if err != nil {
		return operatortool.Result{}, err
	}
	credential, err := CurrentOperator(ctx)
	if err != nil {
		return operatortool.Result{}, operatortool.ErrAccessDenied
	}
	if !s.FleetReadPermitted(call.Name, credential) {
		return operatortool.Result{}, operatortool.ErrAccessDenied
	}
	if r.ProjectID != "" {
		if _, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead, ProjectID: r.ProjectID}); err != nil {
			return operatortool.Result{}, err
		}
	}

	d, _ := operatortool.FleetDefinition(call.Name)
	if d.Annotations.ReadOnly {
		if r.Limit == 0 {
			r.Limit = 100
		}
		var value any
		switch call.Name {
		case operatortool.InstanceHealth:
			value, _ = s.deps.ReadInstanceHealth(ctx)
		case operatortool.NativeCapabilities:
			value, err = s.deps.ReadNativeCapabilities(ctx)
		case operatortool.HostedFleet:
			if !s.deps.HostedEnabled || credential.SessionHash == "" {
				return operatortool.Result{}, operatortool.ErrAccessDenied
			}
			fleet, readErr := s.ReadHostedFleet(ctx, credential)
			err = readErr
			end := min(len(fleet.Runners), r.Offset+r.Limit)
			start := min(r.Offset, len(fleet.Runners))
			more := end < len(fleet.Runners)
			fleet.Runners = fleet.Runners[start:end]
			value = struct {
				Fleet      HostedFleetResponse `json:"fleet"`
				HasMore    bool                `json:"has_more"`
				ObservedAt time.Time           `json:"observed_at"`
			}{fleet, more, s.deps.Clock()}
		case operatortool.GetRunnerUpdate:
			value, err = s.deps.ReadRunnerUpdate(ctx, hubscope.NativeScope{Organization: tracker.OrganizationID(operatortool.ConnectionIdentity(ctx).OrganizationID), Credential: credential}, r.RunnerID)
		case operatortool.GetUrgentRunnerUpdate:
			value, err = s.deps.ReadUrgentRunnerUpdate(ctx, hubscope.NativeScope{Organization: tracker.OrganizationID(operatortool.ConnectionIdentity(ctx).OrganizationID), Credential: credential})
		case operatortool.GetRunnerCapacity:
			value, err = s.deps.ReadRunnerCapacity(ctx, hubscope.NativeScope{Organization: tracker.OrganizationID(operatortool.ConnectionIdentity(ctx).OrganizationID), Credential: credential}, r.RunnerID, r.Backend)
		case operatortool.GetRunnerRouting:
			var runner runnerauth.Runner
			runner, err = s.deps.ReadRunnerRouting(ctx, hubscope.NativeScope{Organization: tracker.OrganizationID(operatortool.ConnectionIdentity(ctx).OrganizationID), Credential: credential}, r.RunnerID)
			value = hubRunnerRoutingProjection(runner)
		case operatortool.ListRunnerRouting:
			runners, readErr := s.deps.ListRunnerRoutingData(ctx, tracker.OrganizationID(operatortool.ConnectionIdentity(ctx).OrganizationID), r.Limit+1, r.Offset)
			if readErr != nil {
				return operatortool.Result{}, ErrOperatorUnavailable
			}
			more := len(runners) > r.Limit
			if more {
				runners = runners[:r.Limit]
			}
			canViewAccountLabels := hubscope.CanViewProviderAccountLabels(credential)
			projected := make([]hubRunnerRouting, len(runners))
			for i, runner := range runners {
				if !canViewAccountLabels {
					hubscope.RedactRunnerProviderAccountLabels(&runner)
				}
				projected[i] = hubRunnerRoutingProjection(runner)
			}
			value = struct {
				Runners    []hubRunnerRouting `json:"runners"`
				HasMore    bool               `json:"has_more"`
				ObservedAt time.Time          `json:"observed_at"`
			}{projected, more, s.deps.Clock()}
		case operatortool.GitHubRequestCounts:
			if s.deps.HostedEnabled || credential.NativeOnly || credential.Scope != hubapi.APIScopeAdmin {
				return operatortool.Result{}, operatortool.ErrAccessDenied
			}
			value = s.deps.GitHubRequestCounts()
		}
		if err != nil {
			return operatortool.Result{}, ErrOperatorUnavailable
		}
		resourceURL := "/fleet"
		switch call.Name {
		case operatortool.InstanceHealth:
			resourceURL = "/health"
		case operatortool.NativeCapabilities:
			resourceURL = "/api/v2/capabilities"
		}
		return OperatorResult(struct {
			Data       any       `json:"data"`
			ObservedAt time.Time `json:"observed_at"`
			URL        string    `json:"url"`
		}{value, s.deps.Clock(), resourceURL})
	}
	if s.deps.CredentialMaintenance {
		return operatortool.Result{}, ErrOperatorUnavailable
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(call.Arguments, &fields) != nil || fields == nil {
		return operatortool.Result{}, operatortool.ErrInvalidArguments
	}
	delete(fields, "request_id")
	if call.Name == operatortool.UpdateApply {
		var change runnerupdate.Change
		if operatortool.DecodeArguments(r.Change, &change) != nil {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
		fields["change"], err = json.Marshal(change)
		if err != nil {
			return operatortool.Result{}, operatortool.ErrInvalidArguments
		}
	}
	encoded, err := json.Marshal(fields)
	if err != nil {
		return operatortool.Result{}, operatortool.ErrInvalidArguments
	}
	arguments := json.RawMessage(encoded)
	if prior, found, err := s.deps.OperatorChat.RetryResult(ctx, chatpkg.ActionKind(call.Name), r.RequestID, arguments); found || err != nil {
		if err != nil {
			if call.Name == operatortool.UpdateApply && errors.Is(err, operatortool.ErrInvalidArguments) {
				return operatortool.Result{}, &operatortool.ConflictError{Code: "idempotency_conflict", Message: "The request_id was already used with different content"}
			}
			return operatortool.Result{}, err
		}
		return s.FleetActionResult(ctx, prior)
	}
	identity := operatortool.ConnectionIdentity(ctx)
	m := mutation.Metadata{PrincipalID: identity.PrincipalID, OrganizationID: identity.OrganizationID, ProjectID: r.ProjectID, Action: call.Name, Source: "mcp", Confirmation: "none", CorrelationID: hubapi.NewID("mcp")}
	defer func() {
		s.deps.Logger.InfoContext(ctx, "operator mutation request", "principal_id", m.PrincipalID, "organization_id", m.OrganizationID, "action", m.Action, "correlation_id", m.CorrelationID)
	}()
	m, err = m.Bind(r.RequestID, arguments)
	if err != nil {
		return operatortool.Result{}, operatortool.ErrInvalidArguments
	}
	replayCtx := mutation.WithContext(ctx, m)
	if raw, found, replayErr := s.deps.ReadHostedOperation(replayCtx, HostedCommand{Actor: identity.PrincipalID, Operation: "mcp " + call.Name, Key: r.RequestID, Input: arguments}); found || replayErr != nil {
		if replayErr != nil {
			return operatortool.Result{}, safeHubOperatorError(replayErr)
		}
		var outcome struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(raw, &outcome); err != nil {
			return operatortool.Result{}, ErrOperatorUnavailable
		}
		status := "succeeded"
		if outcome.Status == "rejected" {
			status = "rejected"
		} else {
			raw, err = hubFleetReceiptProjection(call.Name, raw)
			if err != nil {
				return operatortool.Result{}, err
			}
		}
		return OperatorResult(struct {
			Status        string          `json:"status"`
			CorrelationID string          `json:"correlation_id"`
			Receipt       json.RawMessage `json:"receipt"`
		}{status, m.CorrelationID, raw})
	}
	action, err := s.ProposeFleetAction(ctx, call.Name, arguments)
	if err != nil {
		return operatortool.Result{}, err
	}
	m.ResourceID = action.IssueID
	action.RequestID, action.Arguments, action.Mutation = r.RequestID, arguments, m
	action, err = s.deps.OperatorChat.Submit(ctx, action)
	if err != nil {
		return operatortool.Result{}, safeHubOperatorError(err)
	}
	return s.FleetActionResult(ctx, action)
}

func runnerRevisionConflict(current int64) error {
	return &operatortool.ConflictError{Code: "revision_conflict", Message: "Runner has changed; read its current revision before retrying", CurrentRevision: current}
}

func safeHubOperatorError(err error) error {
	var conflict *operatortool.ConflictError
	if errors.As(err, &conflict) {
		return err
	}
	var problem *hubapi.NativeError
	if errors.As(err, &problem) && problem.Code == "revision_conflict" {
		message := "Resource has changed; read its current revision before retrying"
		if problem.PublicMessage {
			message = problem.Message
		}
		return &operatortool.ConflictError{Code: problem.Code, Message: message, CurrentRevision: int64(problem.CurrentRevision)}
	}
	if errors.As(err, &problem) && problem.Code == "invalid_request" && problem.PublicMessage {
		return &operatortool.RequestError{Code: problem.Code, Message: problem.Message}
	}
	if errors.As(err, &problem) && problem.Code == "idempotency_conflict" {
		return &operatortool.ConflictError{Code: problem.Code, Message: "The request_id was already used with different content"}
	}
	if errors.As(err, &problem) && problem.Status == http.StatusUnprocessableEntity && problem.PublicMessage {
		return &operatortool.RequestError{Code: problem.Code, Message: problem.Message}
	}
	if errors.Is(err, mutation.ErrConflict) {
		return &operatortool.ConflictError{Code: "idempotency_conflict", Message: "The request_id was already used with different content"}
	}
	if errors.Is(err, mutation.ErrUncertain) {
		return mutation.ErrUncertain
	}
	if errors.Is(err, operatortool.ErrAccessDenied) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrOperatorUnavailable, err)
}

func (s *Service) ProposeFleetAction(ctx context.Context, name string, arguments json.RawMessage) (chatpkg.Action, error) {
	var r operatortool.HubFleetArguments
	if operatortool.DecodeArguments(arguments, &r) != nil {
		return chatpkg.Action{}, operatortool.ErrInvalidArguments
	}
	credential, err := CurrentOperator(ctx)
	if err != nil {
		return chatpkg.Action{}, operatortool.ErrAccessDenied
	}
	ctx, err = operatortool.AuthorizeCurrent(ctx, FleetRequirement(name))
	if err != nil {
		return chatpkg.Action{}, err
	}
	org := operatortool.ConnectionIdentity(ctx).OrganizationID
	a := chatpkg.Action{Kind: chatpkg.ActionKind(name), ProjectID: r.ProjectID, Title: name, Description: string(arguments), ResourceURL: "/fleet"}
	switch name {
	case operatortool.MarkUrgentRunnerUpdate:
		var change runnerupdate.UrgentChange
		if operatortool.DecodeArguments(r.Change, &change) != nil {
			return a, operatortool.ErrInvalidArguments
		}
		current, err := s.deps.ReadUrgentRunnerUpdate(ctx, hubscope.NativeScope{Organization: tracker.OrganizationID(org), Credential: credential})
		if err != nil {
			return a, safeHubOperatorError(err)
		}
		urgent, ok := current.(runnerupdate.UrgentUpdate)
		if !ok {
			return a, ErrOperatorUnavailable
		}
		if change.ExpectedRevision != urgent.Revision {
			return a, ErrOperatorUnavailable
		}
		a.IssueID = "urgent_runner_update"
		a.Identifier = "urgent_runner_update"
		a.CurrentState = strconv.FormatInt(urgent.Revision, 10)
		a.MaterialChange = true
	case operatortool.UpdateApply, operatortool.UpdateRunnerRouting, operatortool.UpdateRunnerCapacity, operatortool.RevokeRunnerIdentity:
		runner, err := s.deps.ReadRunnerRouting(ctx, hubscope.NativeScope{Organization: tracker.OrganizationID(org), Credential: credential}, r.RunnerID)
		if errors.Is(err, sql.ErrNoRows) || hubapi.IsNativeNotFound(err) {
			return a, &operatortool.RequestError{Code: "not_found", Message: "runner_id: no runner with this ID exists in this organization"}
		}
		if err != nil {
			return a, ErrOperatorUnavailable
		}
		a.IssueID = r.RunnerID
		a.Identifier = r.RunnerID
		a.CurrentState = strconv.FormatInt(runner.Revision, 10)
		switch runner.ConnectionHealth {
		case "revoked", "expired":
			a.CurrentState += ":" + runner.ConnectionHealth
		}

		if name == operatortool.UpdateApply {
			var change runnerupdate.Change
			if r.RunnerID == "" || r.Release || r.FromRelease || operatortool.DecodeArguments(r.Change, &change) != nil || change.Delivery("validate", s.deps.Clock()).Validate() != nil {
				return a, operatortool.ErrInvalidArguments
			}
			if err := hubapi.FromFeatureError(runnerupdate.Ready(runner, change, s.deps.Clock())); err != nil {
				return a, safeHubOperatorError(err)
			}
			a.MaterialChange = true
		}
		if name == operatortool.UpdateRunnerCapacity {
			var change runnerfleet.RunnerCapacityChange
			if operatortool.DecodeArguments(r.Change, &change) != nil || change.Validate() != nil {
				return a, operatortool.ErrInvalidArguments
			}
			if change.ExpectedRevision != runner.Revision {
				return a, runnerRevisionConflict(runner.Revision)
			}
			a.MaterialChange = true
		}
		if name == operatortool.UpdateRunnerRouting {
			var change runnerfleet.RunnerRoutingRequest
			if operatortool.DecodeArguments(r.Change, &change) != nil {
				return a, operatortool.ErrInvalidArguments
			}
			effective, err := change.Effective(runner)
			if err != nil || effective.Validate() != nil {
				return a, operatortool.ErrInvalidArguments
			}
			if change.ExpectedRevision != runner.Revision {
				return a, runnerRevisionConflict(runner.Revision)
			}
			a.MaterialChange = operatortool.RoutingRequiresApproval(runner.Routing, effective.Routing) || runner.CapacityRequiresApplication(change.CapacityLimit)
		}
	case operatortool.UpdateRunnerHost:
		var change runnerauth.HostChange
		if operatortool.DecodeArguments(r.Change, &change) != nil || strings.TrimSpace(change.DisplayName) == "" || len(change.DisplayName) > 200 || strings.ContainsAny(change.DisplayName, "\r\n\x00") {
			return a, operatortool.ErrInvalidArguments
		}
		var machine leasestore.Machine
		err := s.deps.Repository.ReadTenant(ctx, tracker.OrganizationID(org), corestore.Serving, func(reader tenantstore.Reader) error {
			var err error
			machine, err = reader.Machine(ctx, r.MachineID)
			return err
		})
		if err != nil {
			return a, safeHubOperatorError(err)
		}
		a.IssueID, a.Identifier = r.MachineID, r.MachineID
		a.CurrentState = strconv.FormatInt(change.ExpectedRevision, 10)
		a.MaterialChange = machine.Capacity != int64(change.Capacity)
	case operatortool.RevokeRunnerEnrollment:
		var enrollment runnerstore.Enrollment
		err := s.deps.Repository.ReadTenant(ctx, tracker.OrganizationID(org), corestore.Serving, func(reader tenantstore.Reader) error {
			var err error
			enrollment, err = reader.RunnerEnrollment(ctx, r.EnrollmentID)
			return err
		})
		if err != nil {
			return a, safeHubOperatorError(err)
		}
		if enrollment.RevokedAt != nil || enrollment.RedeemedAt != nil {
			return a, ErrOperatorUnavailable
		}
		a.IssueID, a.Identifier = r.EnrollmentID, r.EnrollmentID
		a.CurrentState = hubapi.FormatHubTime(enrollment.ExpiresAt)
	case operatortool.CreateRunnerEnrollment:
		if !r.Enrollment.Valid() && !r.Enrollment.Unbound() || !runnerauth.ValidOperations(r.Enrollment.Operations) {
			return a, operatortool.ErrInvalidArguments
		}
	case operatortool.CapacityClear:
		_, normalizedScope, err := runnerfleet.ParseCapacityClearScope(r.Scope)
		if err != nil {
			return a, operatortool.ErrInvalidArguments
		}
		recovery, err := runnerfleet.NormalizeCapacityClearRecovery(r.Recovery)
		if err != nil {
			return a, operatortool.ErrInvalidArguments
		}
		a.IssueID = "capacity_clear"
		a.Identifier = "capacity_clear"
		a.CurrentState = normalizedScope + ":" + recovery
		a.MaterialChange = true
	}
	return a, nil
}

func (s *Service) ExecuteFleetAction(ctx context.Context, a chatpkg.Action) (chatpkg.ActionExecution, error) {
	ctx, err := operatortool.AuthorizeCurrent(ctx, FleetRequirement(string(a.Kind)))
	if err != nil {
		return chatpkg.ActionExecution{}, err
	}
	identity := operatortool.ConnectionIdentity(ctx)
	bound, err := a.Mutation.Bind(a.RequestID, a.Arguments)
	if err != nil || a.Mutation.PrincipalID != identity.PrincipalID || a.Mutation.OrganizationID != identity.OrganizationID || a.Mutation.Action != string(a.Kind) || bound.InputHash != a.Mutation.InputHash || bound.RetryIdentity != a.Mutation.RetryIdentity {
		return chatpkg.ActionExecution{}, operatortool.ErrAccessDenied
	}
	ctx = mutation.WithContext(ctx, a.Mutation)
	command := HostedCommand{Actor: identity.PrincipalID, Operation: "mcp " + string(a.Kind), Key: a.RequestID, Input: a.Arguments}
	claimed, replay, err := s.deps.ClaimHostedOperation(ctx, command)
	if err != nil {
		return chatpkg.ActionExecution{}, safeHubOperatorError(err)
	}
	if claimed {
		current, err := s.ProposeFleetAction(ctx, string(a.Kind), a.Arguments)
		if err != nil {
			return chatpkg.ActionExecution{}, err
		}
		if current.IssueID != a.IssueID || current.CurrentState != a.CurrentState || current.MaterialChange != a.MaterialChange {
			return chatpkg.ActionExecution{}, ErrOperatorUnavailable
		}
		value, err := s.executeCommand(ctx, a)
		if err != nil {
			return chatpkg.ActionExecution{}, safeHubOperatorError(err)
		}
		completed, err := s.deps.CompleteHostedOperation(ctx, command, value)
		if err != nil {
			return chatpkg.ActionExecution{}, ErrOperatorUnavailable
		}
		replay = completed
	}
	if string(a.Kind) == operatortool.CreateRunnerEnrollment {
		var receipt runnerauth.Enrollment
		if json.Unmarshal(replay, &receipt) != nil || receipt.ID == "" {
			return chatpkg.ActionExecution{}, ErrOperatorUnavailable
		}
		a.IssueID, a.Identifier = receipt.ID, receipt.ID
	}
	return chatpkg.ActionExecution{Message: "Action completed.", ResourceID: a.IssueID, Identifier: a.Identifier, URL: a.ResourceURL}, nil
}

func (s *Service) executeCommand(ctx context.Context, a chatpkg.Action) (any, error) {
	credential, err := CurrentOperator(ctx)
	if err != nil {
		return nil, err
	}
	scope := hubscope.NativeScope{Organization: tracker.OrganizationID(a.OrganizationID), Credential: credential}
	var r operatortool.HubFleetArguments
	if operatortool.DecodeArguments(a.Arguments, &r) != nil {
		return nil, operatortool.ErrInvalidArguments
	}
	switch string(a.Kind) {
	case operatortool.MarkUrgentRunnerUpdate:
		var change runnerupdate.UrgentChange
		if operatortool.DecodeArguments(r.Change, &change) != nil {
			return nil, operatortool.ErrInvalidArguments
		}
		change.Confirm = true
		change.IdempotencyKey = a.RequestID
		return s.deps.MarkUrgentRunnerUpdate(ctx, scope, change)
	case operatortool.CreateRunnerEnrollment:
		return s.deps.CreateRunnerEnrollment(ctx, scope, r.Enrollment)
	case operatortool.RevokeRunnerEnrollment:
		return s.deps.RevokeRunnerEnrollment(ctx, scope, r.EnrollmentID)
	case operatortool.RevokeRunnerIdentity:
		return s.deps.RevokeRunnerIdentity(ctx, scope, r.RunnerID)
	case operatortool.UpdateApply:
		var change runnerupdate.Change
		if operatortool.DecodeArguments(r.Change, &change) != nil {
			return nil, operatortool.ErrInvalidArguments
		}
		change.Confirm = true
		change.IdempotencyKey = a.RequestID
		return s.deps.ApplyRunnerUpdate(ctx, scope, r.RunnerID, change)
	case operatortool.UpdateRunnerCapacity:
		var change runnerfleet.RunnerCapacityChange
		if operatortool.DecodeArguments(r.Change, &change) != nil {
			return nil, operatortool.ErrInvalidArguments
		}
		change.IdempotencyKey = a.RequestID
		return s.deps.UpdateRunnerCapacity(ctx, scope, r.RunnerID, change)
	case operatortool.CapacityClear:
		return s.deps.ClearCapacityOutages(ctx, scope, runnerfleet.CapacityClearRequest{
			ProjectID:      r.ProjectID,
			Scope:          r.Scope,
			Recovery:       r.Recovery,
			IdempotencyKey: a.RequestID,
		})
	case operatortool.UpdateRunnerRouting:
		var change runnerfleet.RunnerRoutingRequest
		if operatortool.DecodeArguments(r.Change, &change) != nil {
			return nil, operatortool.ErrInvalidArguments
		}
		change.IdempotencyKey = a.RequestID
		return s.deps.UpdateRunnerRouting(ctx, scope, r.RunnerID, change)
	case operatortool.UpdateRunnerHost:
		var change runnerauth.HostChange
		if operatortool.DecodeArguments(r.Change, &change) != nil {
			return nil, operatortool.ErrInvalidArguments
		}
		return s.deps.UpdateRunnerHost(ctx, scope, r.MachineID, change)
	}
	return nil, operatortool.ErrUnknownTool
}

func (s *Service) FleetActionResult(ctx context.Context, a chatpkg.Action) (operatortool.Result, error) {
	var receipt json.RawMessage
	if a.Status == chatpkg.ActionSucceeded {
		ctx = mutation.WithContext(ctx, a.Mutation)
		raw, found, err := s.deps.ReadHostedOperation(ctx, HostedCommand{Actor: a.Mutation.PrincipalID, Operation: "mcp " + string(a.Kind), Key: a.RequestID, Input: a.Arguments})
		if err != nil {
			return operatortool.Result{}, safeHubOperatorError(err)
		}
		if !found {
			return operatortool.Result{}, ErrOperatorUnavailable
		}
		receipt, err = hubFleetReceiptProjection(string(a.Kind), raw)
		if err != nil {
			return operatortool.Result{}, err
		}
	}
	return OperatorResult(struct {
		Action     chatpkg.Action       `json:"preview"`
		ID         string               `json:"action_id"`
		Status     chatpkg.ActionStatus `json:"status"`
		ResultTool string               `json:"result_tool"`
		Receipt    json.RawMessage      `json:"receipt,omitempty"`
	}{a, a.ID, a.Status, operatortool.ActionResult, receipt})
}

func (s *Service) AuditFleetAction(ctx context.Context, a chatpkg.Action, outcome string) {
	m := a.Mutation
	m.ResourceID = a.IssueID
	m.RetryIdentity = ""
	m.InputHash = ""
	if outcome == "approved" || outcome == "rejected" {
		m.Confirmation = outcome
	}
	s.deps.Logger.InfoContext(ctx, "operator mutation", "audit", m, "outcome", outcome)
	if outcome == "rejected" {
		persistCtx, cancel := context.WithTimeout(mutation.WithContext(context.WithoutCancel(ctx), a.Mutation), 2*time.Second)
		defer cancel()
		command := HostedCommand{Actor: a.Mutation.PrincipalID, Operation: "mcp " + string(a.Kind), Key: a.RequestID, Input: a.Arguments}
		claimed, _, err := s.deps.ClaimHostedOperation(persistCtx, command)
		if err == nil && claimed {
			_, err = s.deps.CompleteHostedOperation(persistCtx, command, struct {
				Status string `json:"status"`
			}{"rejected"})
		}
		if err != nil {
			s.deps.Logger.WarnContext(ctx, "operator rejection receipt unavailable")
		}
	}
	if s.deps.HostedEnabled {
		credential, err := CurrentOperator(ctx)
		if err != nil {
			return
		}
		auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancel()
		if err := s.deps.HostedAudit(mutation.WithContext(auditCtx, m), credential.Hosted, "action", "mcp "+string(a.Kind)+" "+outcome, a.ProjectID, 0); err != nil {
			s.deps.Logger.WarnContext(ctx, "operator mutation audit unavailable")
		}
	}
}

func (s *Service) FleetReadPermitted(name string, _ hubapi.APICredential) bool {
	switch name {
	case operatortool.Activity, operatortool.AnalyticsDashboard, operatortool.TimeSeries, operatortool.Reports, operatortool.ReportsExport:
		return s.deps.HostedEnabled && s.deps.HasDatabase
	case operatortool.InstanceHealth, operatortool.NativeCapabilities:
		return !s.deps.HostedEnabled
	default:
		return true
	}
}
