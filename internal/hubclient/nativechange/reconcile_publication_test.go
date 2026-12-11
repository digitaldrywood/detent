package nativechange

import (
	"context"
	"errors"
	"net/http"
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
	for _, moved := range []bool{false, true} {
		name := "committed_ref"
		if moved {
			name = "moved_ref"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			h := newNativeChangeHub(t, true)
			previousPolicy := h.descriptor.ID
			h.descriptor.Gates.GitHubPullRequest = true
			h.descriptor = h.descriptor.WithID()
			if _, err := h.admin.ApproveProjectPolicy(t.Context(), policy.Change{ExpectedID: previousPolicy, Policy: h.descriptor}); err != nil {
				t.Fatal(err)
			}
			issue := h.createInProgress(t, "Reconcile uncertain publication "+name)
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

			observedHead := ""
			e.SetPublicationSource(func(ctx context.Context, version tracker.ChangeVersion, opts workspace.LandOptions) (workspace.GitHubPublication, error) {
				observedHead = version.HeadSHA
				if moved {
					return workspace.GitHubPublication{}, &workspace.LandRefusal{Kind: workspace.LandRefusalHeadMoved, Reason: "remote ref moved"}
				}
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
			if moved {
				if !errors.Is(err, runner.ErrNativeRecoveryRequired) || observedHead != published.HeadSHA {
					t.Fatalf("ReconcilePublication(moved) = %v (observed=%q), want ErrNativeRecoveryRequired on %q", err, observedHead, published.HeadSHA)
				}
				return
			}
			if err != nil || observedHead != published.HeadSHA {
				t.Fatalf("ReconcilePublication(committed) = %v (observed=%q), want nil on %q", err, observedHead, published.HeadSHA)
			}
			if e.data.Handoff.UncertainForgeEffect() {
				t.Fatalf("expected confirmed handoff after reconciliation, got %+v", e.data.Handoff)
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
	if phaserecovery.MustImplement(e.Recovery(), time.Time{}, false, false, false) {
		t.Fatalf("stale cached recovery unexpectedly required implementation before refresh")
	}
	if !phaserecovery.MustImplement(refreshed, time.Time{}, false, false, false) {
		t.Fatalf("refreshed recovery with post-prepare human comment did not require implementation")
	}
}
