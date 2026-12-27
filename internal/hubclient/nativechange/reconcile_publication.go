package nativechange

import (
	"context"
	"fmt"

	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func (e *nativeExecution) ReconcilePublication(ctx context.Context, checkpoint tracker.NativeCheckpoint) error {
	if err := e.Validate(ctx); err != nil {
		return err
	}
	if !checkpoint.UncertainForgeEffect() || checkpoint.EffectID == "" || checkpoint.Change == nil || checkpoint.Change.ChangeID == "" || checkpoint.Change.VersionID == "" || checkpoint.HeadSHA == "" {
		return fmt.Errorf("%w: uncertain publication requires effect, change version and head identity", runner.ErrNativeRecoveryRequired)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.publicationSource == nil {
		return fmt.Errorf("%w: publication reconciliation source is unavailable", runner.ErrNativeRecoveryRequired)
	}
	if (e.lastDiff == nil || e.lastDiff.HeadSHA != checkpoint.HeadSHA) && e.diffSource != nil {
		diff, ok, changed := e.readDiffSourceLocked(ctx)
		if changed {
			return fmt.Errorf("%w: attempt diff source changed during publication reconciliation", runner.ErrNativeRecoveryRequired)
		}
		if ok && diff.CommitBound && diff.HeadSHA == checkpoint.HeadSHA {
			e.lastDiff = &diff
		}
	}
	if e.lastDiff == nil || e.lastDiff.HeadSHA != checkpoint.HeadSHA {
		return fmt.Errorf("%w: publication reconciliation requires a verified diff matching checkpoint head", runner.ErrNativeRecoveryRequired)
	}
	if isConfirmedPRForSource(e.data.Handoff, checkpoint) {
		if e.data.Handoff.Publication == nil {
			return fmt.Errorf("%w: confirmed PR handoff lacks publication receipt; reconcile confirmed PR before replaying earlier effect", runner.ErrNativeRecoveryRequired)
		}
		if e.data.Handoff.EffectID != e.data.Handoff.Publication.EffectID("pr_create") || !incomingEffectMatchesPublication(checkpoint, *e.data.Handoff.Publication) {
			return fmt.Errorf("%w: incoming publication checkpoint differs from confirmed PR identity", runner.ErrNativeRecoveryRequired)
		}
		if e.publication == nil {
			e.publication = e.data.Handoff.Publication
		}
		return nil
	}
	if isConfirmedPushForSource(e.data.Handoff, checkpoint) && e.data.Handoff.EffectID != checkpoint.EffectID {
		return fmt.Errorf("%w: incoming push checkpoint differs from confirmed push identity", runner.ErrNativeRecoveryRequired)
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
	previousSource := e.publicationSource
	cpCopy := checkpoint
	refCopy := *checkpoint.Change
	enforceConfirmedHead := ""
	if isConfirmedPushForSource(e.data.Handoff, checkpoint) {
		enforceConfirmedHead = e.data.Handoff.HeadSHA
	} else if !isUncertainPRForSource(e.data.Handoff, checkpoint) {
		e.data.Handoff = &cpCopy
	}
	e.publicationSource = func(ctx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
		if enforceConfirmedHead != "" {
			opts.UnresolvedEffect = true
			opts.ExpectedPublicationHead = enforceConfirmedHead
		}
		matchesPushIdentity := func(pub workspace.GitHubPublication) bool {
			if checkpoint.ExternalEffect != "git_push" || checkpoint.EffectID == "" {
				return true
			}
			binding := tracker.NativePRPublication{
				ChangeID:        change.ChangeID,
				VersionID:       version.ID,
				Repository:      pub.Repository,
				HeadSHA:         pub.HeadSHA,
				BaseRef:         pub.BaseRef,
				Branch:          pub.Branch,
				PolicyID:        version.PolicyID,
				SourceVersion:   tracker.NativeChangeReference{ChangeID: change.ChangeID, VersionID: version.ID, HeadSHA: version.HeadSHA},
				SourceAttemptID: version.AttemptID,
			}
			return binding.EffectID("git_push") == checkpoint.EffectID
		}
		origEffect := opts.PublicationEffect
		if origEffect != nil && checkpoint.ExternalEffect == "git_push" && checkpoint.EffectID != "" {
			opts.PublicationEffect = func(effectCtx context.Context, kind, state string, pub workspace.GitHubPublication) error {
				if !matchesPushIdentity(pub) {
					return fmt.Errorf("%w: publication effect differs from incoming push checkpoint identity", runner.ErrNativeRecoveryRequired)
				}
				return origEffect(effectCtx, kind, state, pub)
			}
		}
		pub, err := previousSource(ctx, version, opts)
		if err != nil {
			return workspace.GitHubPublication{}, err
		}
		if !matchesPushIdentity(pub) {
			return workspace.GitHubPublication{}, fmt.Errorf("%w: publication result differs from incoming push checkpoint identity", runner.ErrNativeRecoveryRequired)
		}
		return pub, nil
	}
	defer func() {
		e.publicationSource = previousSource
	}()
	e.recoveredSource = &refCopy
	e.publication = nil
	err := e.preparePRPublication(ctx, change)
	if err != nil {
		if e.data.Sequence == previousSequence {
			e.data.Handoff = previousHandoff
			e.recoveredSource = previousRecovered
			e.publication = previousPublication
		}
		return fmt.Errorf("%w: %w", runner.ErrNativeRecoveryRequired, err)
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

func isConfirmedPRForSource(current *tracker.NativeCheckpoint, incoming tracker.NativeCheckpoint) bool {
	if current == nil || current.Change == nil || incoming.Change == nil {
		return false
	}
	if *current.Change != *incoming.Change || current.HeadSHA != incoming.HeadSHA {
		return false
	}
	return current.ExternalEffect == "pr_create" && current.EffectState == "confirmed"
}

func incomingEffectMatchesPublication(incoming tracker.NativeCheckpoint, pub tracker.NativePRPublication) bool {
	if incoming.EffectID == "" {
		return false
	}
	unresolved := pub
	unresolved.External = tracker.ChangeExternalReference{}
	if incoming.EffectID == unresolved.EffectID(incoming.ExternalEffect) {
		return true
	}
	return incoming.ExternalEffect == "pr_create" && incoming.EffectID == pub.EffectID("pr_create")
}

func isConfirmedPushForSource(current *tracker.NativeCheckpoint, incoming tracker.NativeCheckpoint) bool {
	if current == nil || current.Change == nil || incoming.Change == nil {
		return false
	}
	if *current.Change != *incoming.Change || current.HeadSHA != incoming.HeadSHA {
		return false
	}
	return current.ExternalEffect == "git_push" && current.EffectState == "confirmed" && incoming.ExternalEffect == "git_push" && incoming.UncertainForgeEffect()
}

func isUncertainPRForSource(current *tracker.NativeCheckpoint, incoming tracker.NativeCheckpoint) bool {
	if current == nil || current.Change == nil || incoming.Change == nil {
		return false
	}
	if *current.Change != *incoming.Change || current.HeadSHA != incoming.HeadSHA {
		return false
	}
	return current.ExternalEffect == "pr_create" && current.UncertainForgeEffect() && incoming.ExternalEffect == "git_push"
}
