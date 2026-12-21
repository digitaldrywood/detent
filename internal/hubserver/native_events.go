package hubserver

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/attemptworkers"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func validateNativeRunEvent(request tracker.NativeRunEvent) error {
	if request.SchemaVersion != 1 || !slices.Contains([]string{"run.started", "run.finished", "run.checkpointed", "run.observed"}, request.Type) {
		return nativeRejection(hubapi.NativeInvalid("Unsupported event type or schema version"), "event_validation", "")
	}
	if request.WorkerCleanup != nil {
		return nativeRejection(attemptworkers.ValidateAcknowledgment(request), "event_validation", "worker_cleanup")
	}
	data := request.Data
	if request.Worker != nil && (request.Type != "run.started" && request.Type != "run.observed" || !request.Worker.Valid()) {
		return nativeRejection(hubapi.NativeInvalid("Worker identity requires a complete launch on start or observe"), "event_validation", "worker")
	}
	if data.Sequence == 1 && data.Runtime != nil && data.Runtime.WorkerLaunch != nil && data.Runtime.WorkerLaunch.Bootstrap &&
		(request.Type != "run.started" || request.Worker == nil) {
		return nativeRejection(hubapi.NativeInvalid("Worker bootstrap requires a fenced start"), "event_validation", "worker")
	}
	if data.Runtime != nil && data.Sequence <= 0 || request.Type == "run.observed" && data.Runtime == nil {
		return nativeRejection(hubapi.NativeInvalid("Runtime evidence requires an ordered observation"), "event_validation", "data")
	}
	if !hubapi.ValidID(data.RunID, "run") || !hubapi.ValidID(data.AttemptID, "attempt") || !hubapi.ValidID(data.PolicyID, "policy") || data.FencingToken <= 0 || data.LeaseID == "" {
		return nativeRejection(hubapi.NativeInvalid("Typed run, attempt, policy and current lease references are required"), "event_validation", "data")
	}
	if request.Type == "run.finished" {
		if !slices.Contains([]string{"succeeded", "failed", "cancelled", "interrupted"}, data.Outcome) {
			return nativeRejection(hubapi.NativeInvalid("Run outcome is invalid"), "event_validation", "data.outcome")
		}
	} else if data.Outcome != "" {
		return nativeRejection(hubapi.NativeInvalid("Only a finished run has an outcome"), "event_validation", "data.outcome")
	}
	if len(data.ArtifactIDs) > 20 || request.Type != "run.checkpointed" && len(data.ArtifactIDs) != 0 {
		return nativeRejection(hubapi.NativeInvalid("Artifact references require a checkpoint and are limited to 20"), "event_validation", "data.artifact_ids")
	}
	for _, id := range data.ArtifactIDs {
		if !hubapi.ValidID(id, "artifact") {
			return nativeRejection(hubapi.NativeInvalid("Artifact references must be typed IDs"), "event_validation", "data.artifact_ids")
		}
	}
	if err := validateNativeRunUsage(request); err != nil {
		return nativeRejection(err, "usage_validation", "data.usage")
	}
	if err := validateNativeRuntime(data.Runtime); err != nil {
		return err
	}
	return validateNativeExecution(data, request.Type)
}

func (s *Service) appendNativeRunEvent(c echo.Context) error {
	var request tracker.NativeRunEvent
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return s.invalidNativeEventRequest(c, err)
	}
	if err := validateNativeRunEvent(request); err != nil {
		return s.nativeRunEventError(c, request, err)
	}
	if request.WorkerCleanup != nil {
		if s.config.TenantRepository == nil {
			return s.nativeRunEventError(c, request, hubapi.NativeRunEventStorageUnavailable())
		}
		err := attemptworkers.Acknowledge(c.Request().Context(), hubscope.NativeRequestScope(c), tracker.NativeWorkItemID(c.Param("item")), request, s.config.Clock, s.writeNativeClaimCommand)
		if errors.Is(err, leasestore.ErrAttemptConflict) {
			err = nativeExecutionConflict("Worker cleanup no longer matches the recorded owner")
		}
		if err != nil {
			return s.nativeRunEventError(c, request, err)
		}
		return c.JSON(http.StatusOK, map[string]bool{"accepted": true})
	}
	result, err := s.appendNativeRunEventTenant(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("item"), request)
	if err != nil {
		return s.nativeRunEventError(c, request, err)
	}
	if request.Data.Handoff != nil && request.Data.Handoff.Publication != nil || request.Data.Finalization != nil && request.Data.Finalization.Publication != nil {
		s.pullRequests.invalidate(pullRequestCacheKey(hubscope.NativeRequestScope(c), c.Param("item")))
	}
	return c.JSONBlob(http.StatusOK, result)
}

func (s *Service) invalidNativeEventRequest(c echo.Context, err error) error {
	var maxBytes *http.MaxBytesError
	if errors.As(err, &maxBytes) {
		return s.InvalidAPIRequest(c, err)
	}
	field := ""
	var typeError *json.UnmarshalTypeError
	if errors.As(err, &typeError) && (runnerauth.PublicationRejection{Category: "body_decode", Field: typeError.Field}).Valid() {
		field = typeError.Field
	}
	return s.nativeRunEventError(c, tracker.NativeRunEvent{}, nativeRejection(hubapi.NativeInvalid("Request body is invalid"), "body_decode", field))
}

func (s *Service) nativeRunEventError(c echo.Context, request tracker.NativeRunEvent, err error) error {
	var fence *leasestore.FenceError
	if errors.As(err, &fence) {
		return s.RefusedAPIError(c, http.StatusConflict, "stale_fencing_token", "Lease fencing token is stale", hubapi.APIErrorResponse{Code: "stale_fencing_token", Message: "Lease fencing token is stale"}, "fence_check", fence.Check)
	}
	var attributes []any
	var failure *hubapi.NativeError
	if errors.As(err, &failure) && failure.Status == http.StatusUnprocessableEntity {
		rejection, ok := failure.Details["rejection"].(runnerauth.PublicationRejection)
		if !ok || !rejection.Valid() {
			rejection = runnerauth.PublicationRejection{Category: "event_validation"}
			err = nativeRejection(err, rejection.Category, rejection.Field)
		}
		attempt := request.Data.AttemptID
		if !hubapi.ValidID(attempt, "attempt") {
			attempt = ""
		}
		scope := hubscope.NativeRequestScope(c)
		item := c.Param("item")
		if !hubapi.ValidID(item, "wi") {
			item = ""
		}
		attributes = []any{"category", rejection.Category, "field", rejection.Field,
			"organization", scope.Organization, "project", scope.Project, "work_item", item, "attempt", attempt}
	} else if failure != nil && failure.Status == http.StatusConflict && failure.Code == "run_sequence_conflict" {
		attempt := request.Data.AttemptID
		if !hubapi.ValidID(attempt, "attempt") {
			attempt = ""
		}
		scope := hubscope.NativeRequestScope(c)
		item := c.Param("item")
		if !hubapi.ValidID(item, "wi") {
			item = ""
		}
		eventType := ""
		switch request.Type {
		case "run.started", "run.observed", "run.checkpointed", "run.finished":
			eventType = request.Type
		}
		var firstPriorSeq int64
		if len(request.PriorEvents) > 0 {
			firstPriorSeq = request.PriorEvents[0].Data.Sequence
		}
		hasRuntime := request.Data.Runtime != nil
		hasRuntimeHeartbeat := hasRuntime && !request.Data.Runtime.HeartbeatAt.IsZero()
		attributes = []any{
			"organization", scope.Organization, "project", scope.Project, "work_item", item, "attempt", attempt,
			"event_type", eventType, "sequence", request.Data.Sequence, "prior_count", len(request.PriorEvents),
			"first_prior_sequence", firstPriorSeq, "has_runtime", hasRuntime, "has_runtime_heartbeat", hasRuntimeHeartbeat,
			"conflict_reason", failure.Message,
		}
	}
	return s.NativeAPIError(c, err, attributes...)
}
