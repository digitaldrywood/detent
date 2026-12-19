package nativechange

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runner/phaserecovery"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestNativeExecutionReconcilePublicationCommittedAndMoved(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name                      string
		moved                     bool
		missingDiff               bool
		partialFailure            bool
		staleAfterConfirmed       bool
		staleDifferentBranch      bool
		confirmedPRWithoutReceipt bool
		confirmedPushDiverge      bool
	}{
		{name: "committed_ref"},
		{name: "moved_ref", moved: true},
		{name: "missing_diff", missingDiff: true},
		{name: "partial_failure_preserves_committed_checkpoint", partialFailure: true},
		{name: "stale_replay_after_confirmed_pr_preserves_receipt", staleAfterConfirmed: true},
		{name: "stale_replay_different_branch_rejected_without_altering_confirmed_pr", staleDifferentBranch: true},
		{name: "confirmed_pr_without_receipt_refuses_stale_push_without_regressing_hub", confirmedPRWithoutReceipt: true},
		{name: "confirmed_push_replay_enforces_expected_head_on_diverged_ref", confirmedPushDiverge: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t, true)
			previousPolicy := h.descriptor.ID
			h.descriptor.Gates.GitHubPullRequest = true
			h.descriptor = h.descriptor.WithID()
			if _, err := h.admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: previousPolicy, Policy: h.descriptor}); err != nil {
				t.Fatal(err)
			}
			issue := h.createInProgress(t, "Reconcile uncertain publication "+tc.name)
			_ = h.claim(t, issue.ID)
			e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
			e.SetRepository(nativeChangeRepository)
			e.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
				return nativeChangeSourceFixture(ctx, t, base, head), nil
			})
			if err := e.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
				t.Fatal(err)
			}
			base := nativeChangeFixtureHead("a")
			head := nativeChangeFixtureHead("b")
			e.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
				return tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: head, Files: []tracker.AttemptDiffFile{{Path: "main.go", Status: "modified", Additions: 1}}}, true
			})
			if err := e.Checkpoint(t.Context(), tracker.NativeCheckpoint{Resume: "fresh_checkout", Storage: "local_only", Availability: "available", WorktreeState: "clean", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
				t.Fatal(err)
			}
			e.SetPublicationSource(func(ctx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
				pub := workspace.GitHubPublication{Repository: nativeChangeRepository, BaseRef: "main", HeadSHA: version.HeadSHA, Branch: "detent/test", External: tracker.ChangeExternalReference{Provider: "github", ID: "42", URL: nativeChangeRepository + "/pull/42"}}
				if opts.PublicationEffect != nil {
					if err := opts.PublicationEffect(ctx, "git_push", "confirmed", pub); err != nil {
						return workspace.GitHubPublication{}, err
					}
					if err := opts.PublicationEffect(ctx, "pr_create", "confirmed", pub); err != nil {
						return workspace.GitHubPublication{}, err
					}
				}
				return pub, nil
			})
			if err := e.PrepareFinish(t.Context(), "succeeded", "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", nil); err != nil {
				t.Fatal(err)
			}
			published := e.NativeChange()
			if published == nil || published.ChangeID == "" || published.VersionID == "" {
				t.Fatalf("expected published change, got %+v", published)
			}
			e.mu.Lock()
			e.data.Handoff = nil
			e.publication = nil
			e.mu.Unlock()
			if tc.missingDiff {
				e.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
					return tracker.AttemptDiffRequest{}, false
				})
				e.mu.Lock()
				e.lastDiff = nil
				e.mu.Unlock()
				if err := e.Checkpoint(t.Context(), tracker.NativeCheckpoint{Resume: "fresh_checkout", Storage: "local_only", Availability: "available", WorktreeState: "clean", HeadSHA: published.HeadSHA, ExternalEffect: "none", EffectState: "none"}); err != nil {
					t.Fatal(err)
				}
			}

			observedHead := ""
			e.SetPublicationSource(func(ctx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
				observedHead = version.HeadSHA
				if tc.moved {
					return workspace.GitHubPublication{}, &workspace.LandRefusal{Kind: workspace.LandRefusalHeadMoved, Reason: "remote ref moved"}
				}
				pub := workspace.GitHubPublication{Repository: nativeChangeRepository, BaseRef: "main", HeadSHA: version.HeadSHA, Branch: "detent/test", External: tracker.ChangeExternalReference{Provider: "github", ID: "42", URL: nativeChangeRepository + "/pull/42"}}
				if tc.partialFailure {
					if opts.PublicationEffect != nil {
						if err := opts.PublicationEffect(ctx, "git_push", "confirmed", pub); err != nil {
							return workspace.GitHubPublication{}, err
						}
						pendingPub := pub
						pendingPub.External = tracker.ChangeExternalReference{}
						if err := opts.PublicationEffect(ctx, "pr_create", "pending", pendingPub); err != nil {
							return workspace.GitHubPublication{}, err
						}
					}
					return workspace.GitHubPublication{}, errors.New("simulated PR create timeout")
				}
				if tc.confirmedPushDiverge {
					if opts.PublicationEffect != nil {
						pendingPush := pub
						pendingPush.External = tracker.ChangeExternalReference{}
						pendingPush.ExpectedHeadSHA = base
						if err := opts.PublicationEffect(ctx, "git_push", "pending", pendingPush); err != nil {
							return workspace.GitHubPublication{}, err
						}
						if err := opts.PublicationEffect(ctx, "git_push", "confirmed", pub); err != nil {
							return workspace.GitHubPublication{}, err
						}
					}
					return workspace.GitHubPublication{}, errors.New("simulated interruption before PR lookup")
				}
				if tc.confirmedPRWithoutReceipt {
					if opts.PublicationEffect != nil {
						if err := opts.PublicationEffect(ctx, "git_push", "confirmed", pub); err != nil {
							return workspace.GitHubPublication{}, err
						}
						if err := opts.PublicationEffect(ctx, "pr_create", "confirmed", pub); err != nil {
							return workspace.GitHubPublication{}, err
						}
					}
					return workspace.GitHubPublication{}, errors.New("simulated interruption before final receipt checkpoint")
				}
				if opts.PublicationEffect != nil {
					if err := opts.PublicationEffect(ctx, "git_push", "confirmed", pub); err != nil {
						return workspace.GitHubPublication{}, err
					}
					if err := opts.PublicationEffect(ctx, "pr_create", "confirmed", pub); err != nil {
						return workspace.GitHubPublication{}, err
					}
				}
				return pub, nil
			})
			unresolved := tracker.NativePRPublication{
				ChangeID:        published.ChangeID,
				VersionID:       published.VersionID,
				Repository:      nativeChangeRepository,
				HeadSHA:         published.HeadSHA,
				BaseRef:         "main",
				Branch:          "detent/test",
				PolicyID:        e.data.PolicyID,
				SourceVersion:   tracker.NativeChangeReference{ChangeID: published.ChangeID, VersionID: published.VersionID, HeadSHA: published.HeadSHA},
				SourceAttemptID: e.data.AttemptID,
			}
			checkpoint := tracker.NativeCheckpoint{
				Resume:         "fresh_checkout",
				Availability:   "available",
				Storage:        "local_only",
				WorktreeState:  "clean",
				HeadSHA:        published.HeadSHA,
				ExternalEffect: "git_push",
				EffectID:       unresolved.EffectID("git_push"),
				EffectState:    "ambiguous",
				Change:         &tracker.NativeChangeReference{ChangeID: published.ChangeID, VersionID: published.VersionID, HeadSHA: published.HeadSHA},
			}
			err := e.ReconcilePublication(t.Context(), checkpoint)
			if tc.missingDiff {
				if !errors.Is(err, runner.ErrNativeRecoveryRequired) || observedHead != "" {
					t.Fatalf("ReconcilePublication(missing_diff) = %v (observed=%q), want ErrNativeRecoveryRequired without publication call", err, observedHead)
				}
				return
			}
			if tc.moved {
				if !errors.Is(err, runner.ErrNativeRecoveryRequired) || observedHead != published.HeadSHA {
					t.Fatalf("ReconcilePublication(moved) = %v (observed=%q), want ErrNativeRecoveryRequired on %q", err, observedHead, published.HeadSHA)
				}
				return
			}
			if tc.partialFailure {
				if !errors.Is(err, runner.ErrNativeRecoveryRequired) {
					t.Fatalf("ReconcilePublication(partial_failure) = %v, want ErrNativeRecoveryRequired", err)
				}
				if e.data.Handoff == nil || e.data.Handoff.ExternalEffect != "pr_create" || e.data.Handoff.EffectState != "pending" {
					t.Fatalf("partial failure reverted committed checkpoint; got handoff %+v", e.data.Handoff)
				}
				recovery, recErr := h.admin.Recovery(t.Context(), tracker.NativeWorkItemID(issue.ID))
				if recErr != nil || len(recovery.Attempts) == 0 || recovery.Attempts[0].Handoff == nil {
					t.Fatalf("Hub recovery missing committed handoff: %+v, err=%v", recovery.Attempts, recErr)
				}
				if recovery.Attempts[0].Handoff.ExternalEffect != "pr_create" || recovery.Attempts[0].Handoff.EffectState != "pending" {
					t.Fatalf("Hub handoff %+v disagrees with local handoff %+v", recovery.Attempts[0].Handoff, e.data.Handoff)
				}
				emptyEffectCheckpoint := checkpoint
				emptyEffectCheckpoint.EffectID = ""
				seqBeforeEmpty := e.data.Sequence
				emptyCalls := 0
				e.SetPublicationSource(func(_ context.Context, _ tracker.ChangeVersion, _ workspace.LandOptions) (workspace.GitHubPublication, error) {
					emptyCalls++
					return workspace.GitHubPublication{}, errors.New("should not invoke publisher on empty EffectID")
				})
				if emptyErr := e.ReconcilePublication(t.Context(), emptyEffectCheckpoint); !errors.Is(emptyErr, runner.ErrNativeRecoveryRequired) || emptyCalls != 0 || e.data.Sequence != seqBeforeEmpty {
					t.Fatalf("empty EffectID at pr_create/pending = %v (calls=%d seq=%d want %d), want ErrNativeRecoveryRequired with 0 calls and unchanged sequence", emptyErr, emptyCalls, e.data.Sequence, seqBeforeEmpty)
				}
				otherBranch := unresolved
				otherBranch.Branch = "detent/other-branch"
				otherCheckpoint := checkpoint
				otherCheckpoint.EffectID = otherBranch.EffectID("git_push")
				seqBeforeMismatch := e.data.Sequence
				mismatchCalls := 0
				var mismatchEffectErr error
				e.SetPublicationSource(func(ctx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
					mismatchCalls++
					pub := workspace.GitHubPublication{Repository: nativeChangeRepository, BaseRef: "main", HeadSHA: version.HeadSHA, Branch: "detent/test", External: tracker.ChangeExternalReference{Provider: "github", ID: "42", URL: nativeChangeRepository + "/pull/42"}}
					if opts.PublicationEffect != nil {
						if err := opts.PublicationEffect(ctx, "git_push", "confirmed", pub); err != nil {
							mismatchEffectErr = err
							return workspace.GitHubPublication{}, err
						}
						if err := opts.PublicationEffect(ctx, "pr_create", "confirmed", pub); err != nil {
							return workspace.GitHubPublication{}, err
						}
					}
					return pub, nil
				})
				if mismatchErr := e.ReconcilePublication(t.Context(), otherCheckpoint); !errors.Is(mismatchErr, runner.ErrNativeRecoveryRequired) || mismatchCalls != 1 || !errors.Is(mismatchEffectErr, runner.ErrNativeRecoveryRequired) || e.data.Sequence != seqBeforeMismatch {
					t.Fatalf("different branch at pr_create/pending = %v (calls=%d effectErr=%v seq=%d want %d), want stateless callback fence refusal with unchanged sequence", mismatchErr, mismatchCalls, mismatchEffectErr, e.data.Sequence, seqBeforeMismatch)
				}
				if e.data.Handoff == nil || e.data.Handoff.ExternalEffect != "pr_create" || e.data.Handoff.EffectState != "pending" {
					t.Fatalf("mismatched replay altered local pending PR handoff to %+v", e.data.Handoff)
				}
				prLookupErr := errors.New("simulated PR lookup failure on retry")
				e.SetPublicationSource(func(ctx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
					pub := workspace.GitHubPublication{Repository: nativeChangeRepository, BaseRef: "main", HeadSHA: version.HeadSHA, Branch: "detent/test", External: tracker.ChangeExternalReference{Provider: "github", ID: "42", URL: nativeChangeRepository + "/pull/42"}}
					if opts.PublicationEffect != nil {
						if err := opts.PublicationEffect(ctx, "git_push", "confirmed", pub); err != nil {
							return workspace.GitHubPublication{}, err
						}
					}
					return workspace.GitHubPublication{}, prLookupErr
				})
				retryErr := e.ReconcilePublication(t.Context(), checkpoint)
				if !errors.Is(retryErr, runner.ErrNativeRecoveryRequired) || !errors.Is(retryErr, prLookupErr) {
					t.Fatalf("second ReconcilePublication(partial_failure) = %v, want ErrNativeRecoveryRequired wrapping prLookupErr", retryErr)
				}
				if public := (tracker.NativeTerminalFailure{Error: retryErr.Error()}).Public().Error; !strings.Contains(public, prLookupErr.Error()) {
					t.Fatalf("public diagnostic = %q, want %q preserved on line 1", public, prLookupErr.Error())
				}
				if e.data.Handoff == nil || e.data.Handoff.ExternalEffect != "pr_create" || e.data.Handoff.EffectState != "pending" {
					t.Fatalf("second retry regressed local handoff to %+v", e.data.Handoff)
				}
				recoveryAfterRetry, recErr := h.admin.Recovery(t.Context(), tracker.NativeWorkItemID(issue.ID))
				if recErr != nil || len(recoveryAfterRetry.Attempts) == 0 || recoveryAfterRetry.Attempts[0].Handoff == nil {
					t.Fatalf("Hub recovery after second retry missing handoff: %+v, err=%v", recoveryAfterRetry.Attempts, recErr)
				}
				if recoveryAfterRetry.Attempts[0].Handoff.ExternalEffect != "pr_create" || recoveryAfterRetry.Attempts[0].Handoff.EffectState != "pending" {
					t.Fatalf("second retry regressed Hub handoff to %+v", recoveryAfterRetry.Attempts[0].Handoff)
				}
				return
			}
			if tc.confirmedPRWithoutReceipt {
				if !errors.Is(err, runner.ErrNativeRecoveryRequired) {
					t.Fatalf("first ReconcilePublication(confirmed_pr_without_receipt) = %v, want ErrNativeRecoveryRequired", err)
				}
				if e.data.Handoff == nil || e.data.Handoff.ExternalEffect != "pr_create" || e.data.Handoff.EffectState != "confirmed" || e.data.Handoff.Publication != nil {
					t.Fatalf("expected pr_create/confirmed without receipt after interruption, got %+v", e.data.Handoff)
				}
				seqBeforeRetry := e.data.Sequence
				retryCalls := 0
				e.SetPublicationSource(func(ctx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
					retryCalls++
					pub := workspace.GitHubPublication{Repository: nativeChangeRepository, BaseRef: "main", HeadSHA: version.HeadSHA, Branch: "detent/test", External: tracker.ChangeExternalReference{Provider: "github", ID: "42", URL: nativeChangeRepository + "/pull/42"}}
					if opts.PublicationEffect != nil {
						if err := opts.PublicationEffect(ctx, "git_push", "confirmed", pub); err != nil {
							return workspace.GitHubPublication{}, err
						}
					}
					return workspace.GitHubPublication{}, errors.New("should not invoke publisher on receiptless confirmed PR")
				})
				retryErr := e.ReconcilePublication(t.Context(), checkpoint)
				if !errors.Is(retryErr, runner.ErrNativeRecoveryRequired) || retryCalls != 0 || e.data.Sequence != seqBeforeRetry {
					t.Fatalf("second ReconcilePublication(confirmed_pr_without_receipt) = %v (calls=%d seq=%d want %d), want ErrNativeRecoveryRequired with 0 calls and unchanged sequence", retryErr, retryCalls, e.data.Sequence, seqBeforeRetry)
				}
				if e.data.Handoff == nil || e.data.Handoff.ExternalEffect != "pr_create" || e.data.Handoff.EffectState != "confirmed" {
					t.Fatalf("stale replay regressed local confirmed PR handoff: %+v", e.data.Handoff)
				}
				recoveryAfterRetry, recErr := h.admin.Recovery(t.Context(), tracker.NativeWorkItemID(issue.ID))
				if recErr != nil || len(recoveryAfterRetry.Attempts) == 0 || recoveryAfterRetry.Attempts[0].Handoff == nil {
					t.Fatalf("Hub recovery after stale replay missing handoff: %+v, err=%v", recoveryAfterRetry.Attempts, recErr)
				}
				if recoveryAfterRetry.Attempts[0].Handoff.ExternalEffect != "pr_create" || recoveryAfterRetry.Attempts[0].Handoff.EffectState != "confirmed" {
					t.Fatalf("stale replay regressed Hub handoff to %+v", recoveryAfterRetry.Attempts[0].Handoff)
				}
				return
			}
			if tc.confirmedPushDiverge {
				if !errors.Is(err, runner.ErrNativeRecoveryRequired) {
					t.Fatalf("first ReconcilePublication(confirmed_push) = %v, want ErrNativeRecoveryRequired", err)
				}
				if e.data.Handoff == nil || e.data.Handoff.ExternalEffect != "git_push" || e.data.Handoff.EffectState != "confirmed" || e.data.Handoff.ExpectedHeadSHA != base {
					t.Fatalf("expected git_push/confirmed handoff retaining pre-push ExpectedHeadSHA=%q, got %+v", base, e.data.Handoff)
				}
				otherBranch := unresolved
				otherBranch.Branch = "detent/other-branch"
				otherCheckpoint := checkpoint
				otherCheckpoint.EffectID = otherBranch.EffectID("git_push")
				mismatchCalls := 0
				e.SetPublicationSource(func(_ context.Context, _ tracker.ChangeVersion, _ workspace.LandOptions) (workspace.GitHubPublication, error) {
					mismatchCalls++
					return workspace.GitHubPublication{}, errors.New("should not invoke publisher on mismatched branch")
				})
				if mismatchErr := e.ReconcilePublication(t.Context(), otherCheckpoint); !errors.Is(mismatchErr, runner.ErrNativeRecoveryRequired) || mismatchCalls != 0 {
					t.Fatalf("different branch at git_push/confirmed = %v (calls=%d), want ErrNativeRecoveryRequired with 0 calls", mismatchErr, mismatchCalls)
				}
				var retryOpts workspace.LandOptions
				e.SetPublicationSource(func(_ context.Context, _ tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
					retryOpts = opts
					return workspace.GitHubPublication{}, &workspace.LandRefusal{Kind: workspace.LandRefusalHeadMoved, Reason: "remote ref returned to pre-push base SHA"}
				})
				retryErr := e.ReconcilePublication(t.Context(), checkpoint)
				var refusal *workspace.LandRefusal
				if !errors.Is(retryErr, runner.ErrNativeRecoveryRequired) || !errors.As(retryErr, &refusal) || refusal.Kind != workspace.LandRefusalHeadMoved {
					t.Fatalf("second ReconcilePublication(diverged) = %v, want ErrNativeRecoveryRequired + LandRefusalHeadMoved", retryErr)
				}
				if !retryOpts.UnresolvedEffect || retryOpts.ExpectedPublicationHead != published.HeadSHA {
					t.Fatalf("second ReconcilePublication passed UnresolvedEffect=%v ExpectedPublicationHead=%q, want true and %q (not base %q)", retryOpts.UnresolvedEffect, retryOpts.ExpectedPublicationHead, published.HeadSHA, base)
				}
				return
			}
			if err != nil || observedHead != published.HeadSHA {
				t.Fatalf("ReconcilePublication(committed) = %v (observed=%q), want nil on %q", err, observedHead, published.HeadSHA)
			}
			if e.data.Handoff.UncertainForgeEffect() {
				t.Fatalf("expected confirmed handoff after reconciliation, got %+v", e.data.Handoff)
			}
			if tc.staleDifferentBranch {
				otherBranch := unresolved
				otherBranch.Branch = "detent/other-branch"
				otherCheckpoint := checkpoint
				otherCheckpoint.EffectID = otherBranch.EffectID("git_push")
				mismatchErr := e.ReconcilePublication(t.Context(), otherCheckpoint)
				if !errors.Is(mismatchErr, runner.ErrNativeRecoveryRequired) {
					t.Fatalf("ReconcilePublication(different_branch) = %v, want ErrNativeRecoveryRequired", mismatchErr)
				}
				if e.data.Handoff == nil || e.data.Handoff.ExternalEffect != "pr_create" || e.data.Handoff.EffectState != "confirmed" || e.data.Handoff.Publication == nil || e.data.Handoff.Publication.Branch != "detent/test" {
					t.Fatalf("mismatched branch replay altered local confirmed PR handoff: %+v", e.data.Handoff)
				}
				recoveryAfterMismatch, recErr := h.admin.Recovery(t.Context(), tracker.NativeWorkItemID(issue.ID))
				if recErr != nil || len(recoveryAfterMismatch.Attempts) == 0 || recoveryAfterMismatch.Attempts[0].Handoff == nil {
					t.Fatalf("Hub recovery after mismatched branch replay missing handoff: %+v, err=%v", recoveryAfterMismatch.Attempts, recErr)
				}
				hHandoff := recoveryAfterMismatch.Attempts[0].Handoff
				if hHandoff.ExternalEffect != "pr_create" || hHandoff.EffectState != "confirmed" || hHandoff.Publication == nil || hHandoff.Publication.Branch != "detent/test" {
					t.Fatalf("mismatched branch replay altered Hub confirmed PR handoff: %+v", hHandoff)
				}
				return
			}
			if tc.staleAfterConfirmed {
				prLookupErr := errors.New("simulated PR lookup failure on stale replay")
				e.SetPublicationSource(func(ctx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
					pub := workspace.GitHubPublication{Repository: nativeChangeRepository, BaseRef: "main", HeadSHA: version.HeadSHA, Branch: "detent/test", External: tracker.ChangeExternalReference{Provider: "github", ID: "42", URL: nativeChangeRepository + "/pull/42"}}
					if opts.PublicationEffect != nil {
						if err := opts.PublicationEffect(ctx, "git_push", "confirmed", pub); err != nil {
							return workspace.GitHubPublication{}, err
						}
					}
					return workspace.GitHubPublication{}, prLookupErr
				})
				if replayErr := e.ReconcilePublication(t.Context(), checkpoint); replayErr != nil {
					t.Fatalf("stale replay after confirmed PR returned error = %v, want nil", replayErr)
				}
				if e.data.Handoff == nil || e.data.Handoff.ExternalEffect != "pr_create" || e.data.Handoff.EffectState != "confirmed" || e.data.Handoff.Publication == nil || e.publication == nil {
					t.Fatalf("stale replay regressed local confirmed PR state: handoff=%+v pub=%+v", e.data.Handoff, e.publication)
				}
				recoveryAfterReplay, recErr := h.admin.Recovery(t.Context(), tracker.NativeWorkItemID(issue.ID))
				if recErr != nil || len(recoveryAfterReplay.Attempts) == 0 || recoveryAfterReplay.Attempts[0].Handoff == nil {
					t.Fatalf("Hub recovery after stale replay missing handoff: %+v, err=%v", recoveryAfterReplay.Attempts, recErr)
				}
				hHandoff := recoveryAfterReplay.Attempts[0].Handoff
				if hHandoff.ExternalEffect != "pr_create" || hHandoff.EffectState != "confirmed" || hHandoff.Publication == nil {
					t.Fatalf("stale replay regressed Hub confirmed PR handoff: %+v", hHandoff)
				}
			}
		})
	}
}

func TestNativeExecutionRefreshRecoveryDetectsPostPrepareHumanCommentWithReviewDisabled(t *testing.T) {
	t.Parallel()
	h := newNativeChangeHub(t, true)
	previousPolicy := h.descriptor.ID
	h.descriptor.Gates.AutomatedReview = gate.AutomatedReviewOff
	h.descriptor.Gates.Validator = false
	h.descriptor = h.descriptor.WithID()
	if _, err := h.admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: previousPolicy, Policy: h.descriptor}); err != nil {
		t.Fatal(err)
	}
	issue := h.createInProgress(t, "Detect post-prepare human comment with review disabled")
	_ = h.claim(t, issue.ID)
	e := h.scheduler.RunExecution(issue.ID).(*nativeExecution)
	e.SetRepository(nativeChangeRepository)
	e.SetChangeSource(func(ctx context.Context, base, head string) (tracker.ChangeSourceCapture, error) {
		return nativeChangeSourceFixture(ctx, t, base, head), nil
	})
	if err := e.Start(t.Context(), tracker.NativeExecutionIdentity{Role: runner.RoleCode, Backend: "codex", Model: "test"}); err != nil {
		t.Fatal(err)
	}
	base := nativeChangeFixtureHead("a")
	head := nativeChangeFixtureHead("b")
	e.SetDiffSource(func(context.Context) (tracker.AttemptDiffRequest, bool) {
		return tracker.AttemptDiffRequest{BaseSHA: base, HeadSHA: head, Files: []tracker.AttemptDiffFile{{Path: "main.go", Status: "modified", Additions: 1}}}, true
	})
	if err := e.Checkpoint(t.Context(), tracker.NativeCheckpoint{Resume: "fresh_checkout", Storage: "local_only", Availability: "available", WorktreeState: "clean", HeadSHA: head, ExternalEffect: "none", EffectState: "none"}); err != nil {
		t.Fatal(err)
	}
	if err := e.PrepareFinish(t.Context(), "succeeded", "```detent-status\nschema: 1\nstatus: complete\nblockers: []\nhuman_action: null\n```", nil); err != nil {
		t.Fatal(err)
	}
	published := e.NativeChange()
	if published == nil || published.ChangeID == "" || published.VersionID == "" {
		t.Fatalf("expected published change, got %+v", published)
	}
	ref := tracker.NativeChangeReference{ChangeID: published.ChangeID, VersionID: published.VersionID, HeadSHA: published.HeadSHA}
	if err := e.PrepareReview(t.Context(), ref); err != nil {
		t.Fatalf("PrepareReview() error = %v", err)
	}
	if len(e.Recovery().Discussion) != 0 {
		t.Fatalf("expected empty cached discussion before human comment, got %+v", e.Recovery().Discussion)
	}
	beforeComment, err := e.RefreshRecovery(t.Context())
	if err != nil {
		t.Fatalf("RefreshRecovery() before comment error = %v", err)
	}
	if beforeComment.Lease.ID != e.claim.lease.ID || beforeComment.Lease.PolicyID != e.claim.lease.PolicyID {
		t.Fatalf("RefreshRecovery() lost active claim lease: got=%+v want=%+v", beforeComment.Lease, e.claim.lease)
	}
	if phaserecovery.MustImplement(beforeComment, time.Time{}, false, false, false) {
		t.Fatalf("refreshed recovery without comments unexpectedly required implementation: read=%+v", beforeComment.Read)
	}
	commentPath := "/api/v2/organizations/" + string(h.organization) + "/projects/" + string(h.project) + "/work-items/" + issue.ID + "/comments"
	var created tracker.NativeComment
	if err := h.admin.Transport().Request(t.Context(), http.MethodPost, commentPath, map[string]any{
		"body":            "Please also cover empty input after PrepareReview.",
		"idempotency_key": "human-post-prepare-1",
	}, &created); err != nil {
		t.Fatalf("post human comment error = %v", err)
	}
	refreshed, err := e.RefreshRecovery(t.Context())
	if err != nil {
		t.Fatalf("RefreshRecovery() error = %v", err)
	}
	found := false
	for _, c := range refreshed.Discussion {
		if c.Body == "Please also cover empty input after PrepareReview." && c.Actor.Kind == "human" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("RefreshRecovery() did not return live post-prepare human comment: %+v", refreshed.Discussion)
	}
	if eval := phaserecovery.EvaluatePhase(e.Recovery(), time.Time{}, phaserecovery.EvaluateOptions{}); eval.NeedsSession() {
		t.Fatalf("stale cached recovery unexpectedly required session before refresh: %+v", eval)
	}
	if eval := phaserecovery.EvaluatePhase(refreshed, time.Time{}, phaserecovery.EvaluateOptions{}); eval.Action != phaserecovery.PhaseActionPreserve || eval.Direction.Empty() {
		t.Fatalf("refreshed recovery with post-prepare human comment did not preserve evidence with direction: %+v", eval)
	}

	largeBody := strings.Repeat("a", 60000)
	for i := 2; i <= 20; i++ {
		if err := h.admin.Transport().Request(t.Context(), http.MethodPost, commentPath, map[string]any{
			"body":            largeBody,
			"idempotency_key": fmt.Sprintf("human-post-prepare-%d", i),
		}, &created); err != nil {
			t.Fatalf("post large comment %d error = %v", i, err)
		}
	}
	omittedRefresh, err := e.RefreshRecovery(t.Context())
	if err != nil {
		t.Fatalf("RefreshRecovery() with large discussion error = %v", err)
	}
	if omittedRefresh.Read != nil && slices.Contains(omittedRefresh.Read.Omitted, "discussion") {
		t.Fatalf("expected RefreshRecovery to hydrate omitted discussion on >1MiB thread, got read=%+v len(discussion)=%d", omittedRefresh.Read, len(omittedRefresh.Discussion))
	}
	if len(omittedRefresh.Discussion) < 20 {
		t.Fatalf("expected RefreshRecovery to return all large thread comments, got len=%d", len(omittedRefresh.Discussion))
	}
	if eval := phaserecovery.EvaluatePhase(omittedRefresh, time.Time{}, phaserecovery.EvaluateOptions{}); eval.Action != phaserecovery.PhaseActionPreserve || len(eval.Direction.Comments) < 20 {
		t.Fatalf("refreshed recovery with hydrated human comments did not preserve evidence with direction: %+v", eval)
	}
}
