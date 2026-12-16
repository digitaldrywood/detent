package nativechange

import (
	"context"
	"encoding/json"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubclient/api/validationclient"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (e *nativeExecution) PublishValidationEvidence(ctx context.Context, files []runner.ValidationEvidence) error {
	if len(files) == 0 {
		return nil
	}
	if err := e.Validate(ctx); err != nil {
		return err
	}
	content, err := json.Marshal(files)
	if err != nil {
		return err
	}
	return validationclient.New(e.claim.source.NativeClient()).PublishValidationEvidence(ctx, e.claim.lease.WorkItemID, tracker.Mutation{IdempotencyKey: e.data.AttemptID + ":validation-evidence:" + policy.Digest(content), LeaseID: e.claim.lease.ID, FencingToken: e.claim.lease.FencingToken}, files)
}

func (e *nativeExecution) RecordSourceValidation(ctx context.Context, result gate.CommandResult) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	e.RecordPipelineTiming(result.PipelineTiming("finalization"))
	copied := result
	e.mu.Lock()
	e.validation = &copied
	if e.change != nil && e.change.NoChange != nil {
		noChangeValidation := result
		e.change.NoChange.Validation = &noChangeValidation
	}
	e.mu.Unlock()
	if err := e.ObserveRuntime(ctx, tracker.NativeRuntimeObservation{Validation: &result}); err != nil {
		return err
	}
	return nil
}
