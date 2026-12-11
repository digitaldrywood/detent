package nativechange

import (
	"context"
	"errors"
	"fmt"

	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (e *nativeExecution) ReconcilePublication(ctx context.Context, checkpoint tracker.NativeCheckpoint) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	if !checkpoint.UncertainForgeEffect() || checkpoint.Change == nil || checkpoint.Change.ChangeID == "" || checkpoint.Change.VersionID == "" || checkpoint.HeadSHA == "" {
		return fmt.Errorf("%w: uncertain publication requires change version and head identity", runner.ErrNativeRecoveryRequired)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.publicationSource == nil {
		return fmt.Errorf("%w: publication reconciliation source is unavailable", runner.ErrNativeRecoveryRequired)
	}
	if e.lastDiff == nil || e.lastDiff.HeadSHA != checkpoint.HeadSHA {
		return fmt.Errorf("%w: publication reconciliation requires a verified diff matching checkpoint head", runner.ErrNativeRecoveryRequired)
	}
	change := &runner.NativeChange{
		Changed:   true,
		ChangeID:  checkpoint.Change.ChangeID,
		VersionID: checkpoint.Change.VersionID,
		HeadSHA:   checkpoint.HeadSHA,
	}
	previousSequence := e.data.Sequence
	previousHandoff := e.data.Handoff
	previousRecovered := e.recoveredSource
	previousPublication := e.publication
	cpCopy := checkpoint
	refCopy := *checkpoint.Change
	e.data.Handoff = &cpCopy
	e.recoveredSource = &refCopy
	e.publication = nil
	err := e.preparePRPublication(ctx, change)
	if err != nil {
		if e.data.Sequence == previousSequence {
			e.data.Handoff = previousHandoff
			e.recoveredSource = previousRecovered
			e.publication = previousPublication
		}
		return errors.Join(runner.ErrNativeRecoveryRequired, err)
	}
	if e.publication == nil || e.data.Handoff == nil || e.data.Handoff.UncertainForgeEffect() {
		if e.data.Sequence == previousSequence {
			e.data.Handoff = previousHandoff
			e.recoveredSource = previousRecovered
			e.publication = previousPublication
		}
		return fmt.Errorf("%w: remote publication reconciliation did not confirm ref", runner.ErrNativeRecoveryRequired)
	}
	return nil
}
