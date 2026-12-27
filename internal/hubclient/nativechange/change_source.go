package nativechange

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/digitaldrywood/detent/internal/hubclient/changesource"
	"github.com/digitaldrywood/detent/internal/hubclient/checkpoint"

	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func (e *nativeExecution) SetChangeSource(source func(context.Context, string, string) (tracker.ChangeSourceCapture, error)) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.changeSourceGen++
	e.changeSource = source
	if source != nil {
		e.sourceRequired = true
	}
}

func (e *nativeExecution) retainChangeSource(ctx context.Context, diff tracker.AttemptDiffRequest) error {
	required := e.sourceRequired
	current := e.retainedSource
	captureSource := e.changeSource
	changeGen := e.changeSourceGen
	diffGen := e.diffSourceGen
	if !required || diff.HeadSHA == diff.BaseSHA {
		return nil
	}
	if current != nil && current.Source.BaseSHA == diff.BaseSHA && current.Source.HeadSHA == diff.HeadSHA {
		return current.Source.Validate(diff.BaseSHA, diff.HeadSHA, current.Bundle)
	}
	if captureSource == nil {
		return errors.New("the finalized Change source capture is unavailable")
	}
	result, err := func() (changesource.Retention, error) {
		e.sourceCaptureActive++
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			e.sourceCaptureActive--
		}()
		return changesource.Retain(ctx, required, nil, diff, captureSource)
	}()
	if err != nil {
		return err
	}
	if e.changeSourceGen != changeGen || e.diffSourceGen != diffGen {
		return errors.New("the finalized Change source changed during capture")
	}
	if result.Capture != nil {
		e.retainedSource = result.Capture
	}
	return nil
}

func (e *nativeExecution) RecoverChangeSource(ctx context.Context) (workspace.ChangeSource, error) {
	if err := e.Validate(ctx); err != nil {
		return workspace.ChangeSource{}, err
	}
	e.mu.Lock()
	if e.change != nil && e.change.NoChange != nil {
		version := e.noChangeVersion()
		e.mu.Unlock()
		return workspace.ChangeSource{Version: version}, nil
	}
	phase := e.phaseSource
	e.mu.Unlock()
	return changesource.Recover(ctx, e.claim.source.NativeClient(), e.claim.lease.WorkItemID, sourceAuthority{e}, phase)
}

func (e *nativeExecution) PriorChangeDiff(ctx context.Context, version tracker.ChangeVersion) string {
	if version.AttemptID == "" {
		return ""
	}
	diff, err := e.claim.source.NativeClient().StoredDiff(ctx, e.claim.lease.WorkItemID, version.AttemptID, tracker.DiffSourceAttempt, 0)
	if err != nil || diff == nil || diff.BaseSHA != version.BaseSHA || diff.HeadSHA != version.HeadSHA {
		return ""
	}
	const limit = 16 << 10
	var body strings.Builder
	for _, file := range diff.Files {
		if len(file.Patch) > 4<<10 {
			file.Patch = ""
			file.Truncated = true
		}
		raw, err := json.Marshal(file)
		if err != nil || body.Len()+len(raw)+1 > limit {
			break
		}
		body.Write(raw)
		body.WriteByte('\n')
	}
	return body.String()
}

func publishedChangeSourceSupersedes(detail tracker.ChangeDetail, selected string, recovery tracker.NativeRecovery) bool {
	return checkpoint.SourceSupersedes(detail, selected, recovery)
}

func (e *nativeExecution) requireRecoveredSource(detail tracker.ChangeDetail, diff tracker.AttemptDiffRequest) error {
	if e.recoveredSource == nil || detail.Change.ID == e.recoveredSource.ChangeID && detail.Change.CurrentVersion == e.recoveredSource.VersionID {
		return nil
	}
	if detail.Change.ID != e.recoveredSource.ChangeID {
		return errors.New("the current Change version differs from the recovered source; reconcile the newer version before publishing")
	}
	expectedBase := diff.BaseSHA
	if diff.HeadSHA != "" && diff.HeadSHA == diff.BaseSHA && len(diff.Files) == 0 {
		for _, recovered := range detail.Versions {
			if recovered.ID == e.recoveredSource.VersionID && recovered.HeadSHA == diff.HeadSHA && recovered.BaseSHA != "" && recovered.BaseSHA != recovered.HeadSHA {
				expectedBase = recovered.BaseSHA
				break
			}
		}
	}
	for _, version := range detail.Versions {
		if version.ID == detail.Change.CurrentVersion && version.AttemptID == e.data.AttemptID && version.RunID == e.data.RunID &&
			version.HeadSHA == diff.HeadSHA && version.BaseSHA == expectedBase && version.PolicyID == e.data.PolicyID {
			return nil
		}
	}
	return errors.New("the current Change version differs from the recovered source; reconcile the newer version before publishing")
}

func (e *nativeExecution) recoverLocalChangeSource(ctx context.Context, version tracker.ChangeVersion) (tracker.ChangeSourceCapture, error) {
	if e.changeSource == nil {
		return tracker.ChangeSourceCapture{}, errors.New("exact local Change source is unavailable")
	}
	capture, err := e.changeSource(ctx, version.BaseSHA, version.HeadSHA)
	if err != nil {
		return capture, err
	}
	if err := capture.Source.Validate(version.BaseSHA, version.HeadSHA, capture.Bundle); err != nil {
		return capture, err
	}
	if version.Source != nil && capture.Source.DiffSHA256 != version.Source.DiffSHA256 {
		return capture, errors.New("local source differs from the immutable Change version")
	}
	if err := e.Validate(ctx); err != nil {
		return capture, err
	}
	return capture, nil
}

func (e *nativeExecution) verifiedEmptyRework(diff tracker.AttemptDiffRequest) bool {
	if e.executionRole() != runner.RoleRework || diff.BaseSHA == diff.HeadSHA || len(diff.Files) != 0 {
		return false
	}
	if phase := e.phaseSource; phase != nil && e.claim.recovery.Change != nil && (phase.Phase == "implement" || phase.Phase == "project_gate") &&
		phase.HeadSHA == diff.HeadSHA && phase.PolicyID == e.data.PolicyID {
		return true
	}
	return e.recoveredSource != nil && e.sourceRequired && e.retainedSource != nil &&
		e.retainedSource.Source.Validate(diff.BaseSHA, diff.HeadSHA, e.retainedSource.Bundle) == nil &&
		e.retainedSource.Source.DiffSHA256 == tracker.ChangeSourceDigest(nil)
}

type sourceAuthority struct{ *nativeExecution }

func (a sourceAuthority) Selection(detail tracker.ChangeDetail, recovery tracker.NativeRecovery) (string, string, bool) {
	e := a.nativeExecution
	e.mu.Lock()
	defer e.mu.Unlock()
	selected, selectedChange := recovery.SourceVersionID, detail.Change.ID
	if e.change != nil && e.change.VersionID != "" {
		selected, selectedChange = e.change.VersionID, e.change.ChangeID
	} else if e.recoveredSource != nil {
		selected, selectedChange = e.recoveredSource.VersionID, e.recoveredSource.ChangeID
	} else if recovery.Change != nil && recovery.Change.VersionID == selected {
		selectedChange = recovery.Change.ChangeID
	}
	canAdvance := e.change == nil && e.retainedSource == nil && publishedChangeSourceSupersedes(detail, selected, recovery)

	return selected, selectedChange, canAdvance
}
func (a sourceAuthority) Recapture(ctx context.Context, version tracker.ChangeVersion) (tracker.ChangeSourceCapture, error) {
	return a.recoverLocalChangeSource(ctx, version)
}
func (a sourceAuthority) Accept(source tracker.NativeChangeReference) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.recoveredSource = &source
}
