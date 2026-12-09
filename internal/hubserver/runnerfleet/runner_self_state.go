package runnerfleet

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type RunnerSelfStateRequest struct {
	State            string `json:"state"`
	ExpectedRevision int64  `json:"expected_revision,omitempty"`
	IdempotencyKey   string `json:"idempotency_key,omitempty"`
}

func (d RoutingDeps) UpdateRunnerSelfState(c echo.Context) error {
	var request RunnerSelfStateRequest
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return d.InvalidRequest(c, err)
	}
	credential, ok := c.Get("hub_api_credential").(hubapi.APICredential)
	if !ok {
		return d.HTTPError(c, hubscope.RunnerUnauthorized())
	}
	runner, err := d.UpdateRunnerSelfStateCommand(
		c.Request().Context(),
		hubscope.NativeScope{Organization: tracker.OrganizationID(c.Param("organization")), Credential: credential},
		c.Param("runner"),
		request,
	)
	if err != nil {
		return d.HTTPError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, runner)
}

func (d RoutingDeps) UpdateRunnerSelfStateCommand(ctx context.Context, scope hubscope.NativeScope, resource string, request RunnerSelfStateRequest) (runnerauth.Runner, error) {
	credential := scope.Credential
	if credential.Hosted != nil || credential.EntryKey != nil || credential.Runner.RunnerID == "" {
		return runnerauth.Runner{}, hubscope.RunnerUnauthorized()
	}
	if credential.Runner.RunnerID != resource || credential.Runner.OrganizationID != scope.Organization {
		return runnerauth.Runner{}, hubapi.NativeNotFound()
	}
	request.State = strings.TrimSpace(request.State)
	request.IdempotencyKey = strings.TrimSpace(request.IdempotencyKey)
	if request.State != "active" && request.State != "draining" {
		return runnerauth.Runner{}, hubapi.NativePublicInvalid("Runner self state must be active or draining")
	}
	if len(request.IdempotencyKey) > 128 || request.ExpectedRevision < 0 {
		return runnerauth.Runner{}, hubapi.NativeInvalid("Invalid runner self state command")
	}
	hash, err := hubapi.CommandHash(struct {
		State string `json:"state"`
	}{State: request.State})
	if err != nil {
		return runnerauth.Runner{}, err
	}
	operation := "runner_self_state " + resource
	var prepared eventstore.Receipt
	if request.IdempotencyKey != "" {
		raw, err := json.Marshal(struct {
			RunnerID string `json:"runner_id"`
			State    string `json:"state"`
		}{RunnerID: resource, State: request.State})
		if err != nil {
			return runnerauth.Runner{}, err
		}
		content := eventstore.NewContent(d.Details())
		prepared, err = content.PrepareReceipt(ctx, eventstore.Receipt{
			OrganizationID: scope.Organization,
			ActorID:        credential.ID,
			Operation:      operation,
			CommandKey:     request.IdempotencyKey,
			RequestHash:    hash,
			CreatedAt:      d.Now().UTC(),
		}, raw)
		if err != nil {
			return runnerauth.Runner{}, err
		}
	}

	wroteState := false
	err = d.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(writer tenantstore.Writer) error {
		wroteState = false
		now := d.Now().UTC()
		current, err := writer.AccessCredential(ctx, credential.ID)
		if err != nil {
			return err
		}
		identity, err := writer.RunnerIdentityByCredential(ctx, credential.ID)
		if err != nil {
			return err
		}
		if current.OrganizationID != scope.Organization ||
			current.Scope != string(hubapi.APIScopeWorker) ||
			current.Kind != "service" ||
			!current.Valid(credential.Hash, now) ||
			!RunnerIdentityMatchesHeldLease(identity, scope.Organization, resource, credential.ID, credential.Runner.MachineID, now) ||
			!slices.Contains(identity.Operations, runnerauth.Heartbeat) ||
			!slices.Contains(identity.Operations, runnerauth.Read) {
			return accessstore.ErrDenied
		}
		if request.IdempotencyKey != "" {
			previous, err := writer.Receipt(ctx, credential.ID, operation, request.IdempotencyKey)
			if err == nil {
				if previous.RequestHash != hash {
					return hubapi.NativeConflict(0)
				}
				return nil
			}
			if !errors.Is(err, corestore.ErrNotFound) {
				return err
			}
		}
		if identity.State == "disabled" {
			return &hubapi.NativeError{
				Code:          "forbidden",
				Message:       "Runner is disabled by an operator; ask an administrator to re-enable it",
				Status:        http.StatusForbidden,
				PublicMessage: true,
			}
		}
		if request.ExpectedRevision > 0 && identity.Revision != request.ExpectedRevision {
			return hubapi.NativeConflict(tracker.Revision(identity.Revision))
		}
		if identity.State != request.State {
			expected := identity.Revision
			identity.State = request.State
			if err := writer.UpdateRunnerRouting(ctx, expected, identity); err != nil {
				return err
			}
			wroteState = true
		}
		if request.IdempotencyKey != "" {
			if _, err := writer.PutReceipt(ctx, prepared); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return runnerauth.Runner{}, hubapi.ProjectRecordError(err)
	}
	if wroteState && d.NotifyDispatch != nil {
		d.NotifyDispatch(scope.Organization)
	}
	return d.ReadRunnerRouting(ctx, scope, resource)
}
