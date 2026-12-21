package orchestrator

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/connector/github"
	"github.com/digitaldrywood/detent/internal/forgeavailability"
	runpkg "github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/store"
	"github.com/digitaldrywood/detent/internal/telemetry"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workpad"
	"github.com/digitaldrywood/detent/internal/workspace"
)

func TestNativeLandingRunCompletion(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git native landing integration test in -short mode")
	}
	t.Parallel()
	hosted := []connector.WorkflowState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Blocked", "Human Review", "Merging", "Done"}},
		{Name: "Blocked", Transitions: []string{"Todo", "In Progress", "Done"}},
		{Name: "Human Review", Transitions: []string{"Done", "In Progress", "Blocked", "Merging"}},
		{Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Blocked", "Human Review", "In Progress"}},
		{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
	}
	unreachableRework := append(append([]connector.WorkflowState(nil), hosted...), connector.WorkflowState{Name: "Rework", Dispatchable: true})
	undispatchedRework := append(append([]connector.WorkflowState(nil), hosted...), connector.WorkflowState{Name: "Rework"})
	undispatchedRework[4].Transitions = append(append([]string(nil), hosted[4].Transitions...), "Rework")
	fallback := []connector.WorkflowState{
		{Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Merging", "Private", "Private Review", "Working", "Awaiting Review"}},
		{Name: "Done", Terminal: true, Dispatchable: true},
		{Name: "Private", Dispatchable: true, OperatorOnly: true},
		{Name: "Private Review", OperatorOnly: true},
		{Name: "Working", Dispatchable: true},
		{Name: "Awaiting Review"},
	}
	workflow := []connector.WorkflowState{
		{Name: "Todo", Dispatchable: true, Transitions: []string{"In Progress", "Done"}},
		{Name: "In Progress", Dispatchable: true, Transitions: []string{"Todo", "Human Review", "Done"}},
		{Name: "Human Review", Transitions: []string{"Done", "In Progress", "Merging"}},
		{Name: "Merging", Dispatchable: true, Transitions: []string{"Done", "Human Review", "Blocked", "Rework", "Refresh"}},
		{Name: "Rework", Dispatchable: true, Transitions: []string{"Human Review", "Merging"}},
		{Name: "Refresh", Dispatchable: true, Transitions: []string{"Human Review", "Merging"}},
		{Name: "Blocked", Transitions: []string{"Todo"}},
		{Name: "Done", Terminal: true, Transitions: []string{"Todo"}},
	}
	noBlocked := append(append([]connector.WorkflowState(nil), workflow[:6]...), workflow[7:]...)
	head := strings.Repeat("c", 40)
	landed := &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, Landed: true, MergeSHA: strings.Repeat("e", 40), BaseRef: "main", Method: "squash"}
	refused := &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, RefusalKind: "base_protected", Refusal: "the base branch main refused the push: GH006. Allow the runner to push to main, or enable GitHub pull request mode for this project."}
	conflict := &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, RefusalKind: workspace.LandRefusalConflict, Refusal: "GitHub refused the merge (HTTP 405); source merge of exact reviewed head and current base conflicts"}
	unproven := &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head}
	waiting := *unproven
	waiting.RefusalKind = workspace.LandRefusalBaseMoved
	waiting.Refusal = "GitHub refused PUT repos/example/repo/pulls/7/merge: status 405: Pull Request has merge conflicts; current source is unproven"
	for _, test := range []struct {
		absorbed           bool
		alreadyContains    string
		name               string
		finalMessage       string
		landing            *runpkg.NativeLanding
		hubState           string
		states             []connector.WorkflowState
		statesErr          error
		updateErr          error
		plain              bool
		noHumanReview      bool
		optout             bool
		reworkState        string
		wantState          string
		wantMoves          int
		wantComment        string
		wantDeferred       bool
		wantContinue       bool
		err                error
		wantInfrastructure bool
		mergeMessage       string
		mergeStatus        int
		sourceConflict     bool
		currentBase        bool
		wantRecovered      bool
		wantLandingWait    bool
		codingLane         bool
		priorOutage        string
		baseMoves          int
		protectedPush      bool
	}{
		{name: "confirmed pull request policy requests a delivery decision and resumes the reviewed version", protectedPush: true, hubState: "Merging", states: workflow, wantState: "Blocked"},
		{name: "absorbed Rework uses the existing landing completion owner", absorbed: true, landing: landed, hubState: "Done", states: workflow, wantState: "Done", wantComment: "Landed Change Request change_1", wantMoves: 0},
		{name: "landed receipt retries an unavailable terminal transition", landing: landed, hubState: "Merging", states: workflow, updateErr: errors.New("hub unavailable"), wantDeferred: true},
		{name: "landed receipt retries unavailable workflow evidence", landing: landed, hubState: "Merging", statesErr: errors.New("hub unavailable"), wantDeferred: true},
		{name: "landed receipt completes a same lane Hub response", landing: landed, hubState: "Merging", states: workflow, wantState: "Done", wantMoves: 1, wantComment: "Landed Change Request change_1"},
		{name: "a landed version is finished by the hub", landing: landed, hubState: "Done", states: workflow, wantState: "Done", wantComment: "Landed Change Request change_1", wantMoves: 0},
		{name: "failed configured CI returns to Rework", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, RefusalKind: workspace.LandRefusalProtected, Refusal: "Full CI failed", CI: &tracker.NativeLandingCIReceipt{HeadSHA: head, State: "failure", FailedChecks: []string{"Full CI"}}}, hubState: "Merging", states: workflow, wantState: "Rework", wantComment: "Full CI failed", wantMoves: 1},
		{name: "trigger permission refusal overrides pending CI", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, RefusalKind: workspace.LandRefusalProtected, Refusal: "Resource not accessible", CI: &tracker.NativeLandingCIReceipt{HeadSHA: head, State: "pending"}}, hubState: "Merging", states: workflow, wantState: "Rework", wantComment: "Resource not accessible", wantMoves: 1},
		{name: "a red gate returns to Rework with failing output", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, GateFailed: true, Refusal: "short-test-failure-sentinel"}, hubState: "Merging", states: workflow, wantState: "Rework", wantComment: "short-test-failure-sentinel", wantMoves: 1},
		{name: "a refused landing returns to review with the reason", landing: refused, hubState: "Merging", states: workflow, wantState: "Rework", wantComment: "enable GitHub pull request mode", wantMoves: 1},
		{name: "unresolved review conversations enter Rework with the findings", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, RefusalKind: workspace.LandRefusalProtected, Refusal: workspace.ReviewConversationsRefusalText + " review-thread-finding-sentinel"}, hubState: "Merging", states: workflow, wantState: "Rework", wantComment: "review-thread-finding-sentinel", wantMoves: 1},
		{name: "a conflict enters rework without human review", landing: conflict, hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "was not landed", wantMoves: 1},
		{name: "a conflict enters configured rework with human review", landing: conflict, hubState: "Merging", states: workflow, reworkState: "Refresh", wantState: "Refresh", wantComment: "was not landed", wantMoves: 1},
		{name: "a hosted conflict returns to In Progress", landing: conflict, hubState: "Merging", states: hosted, wantState: "In Progress", wantComment: "was not landed", wantMoves: 1},
		{name: "a hosted conflict returns to In Progress without human review", landing: conflict, hubState: "Merging", states: hosted, noHumanReview: true, wantState: "In Progress", wantComment: "was not landed", wantMoves: 1},
		{name: "a conflict skips unreachable configured rework", landing: conflict, hubState: "Merging", states: unreachableRework, wantState: "In Progress", wantComment: "was not landed", wantMoves: 1},
		{name: "a conflict skips non-dispatchable configured rework", landing: conflict, hubState: "Merging", states: undispatchedRework, wantState: "In Progress", wantComment: "was not landed", wantMoves: 1},
		{name: "a conflict skips operator-only configured rework", landing: conflict, hubState: "Merging", states: fallback, reworkState: "Private", wantState: "Working", wantComment: "was not landed", wantMoves: 1},
		{name: "a conflict uses the workflow coding lane", landing: conflict, hubState: "Merging", states: fallback, wantState: "Working", wantComment: "was not landed", wantMoves: 1},
		{name: "a refusal uses the workflow review lane", landing: refused, hubState: "Merging", states: fallback, wantState: "Working", wantComment: "was not landed", wantMoves: 1},
		{name: "a refusal uses the workflow review lane without human review", landing: refused, hubState: "Merging", states: fallback, noHumanReview: true, wantState: "Working", wantComment: "was not landed", wantMoves: 1},
		{name: "a protected refusal prefers Blocked without human review", landing: refused, hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "was not landed", wantMoves: 1},
		{name: "a moved head prefers Blocked without human review", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, RefusalKind: workspace.LandRefusalHeadMoved, Refusal: "Head branch was modified"}, hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "Head branch was modified", wantMoves: 1},
		{name: "a missing head prefers Blocked without human review", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, RefusalKind: workspace.LandRefusalMissingHead, Refusal: "the reviewed head is missing"}, hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "the reviewed head is missing", wantMoves: 1},
		{name: "unproven identical content retains rework", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, RefusalKind: workspace.LandRefusalNothing, Refusal: "the base branch already contains everything"}, hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "already contains everything", wantMoves: 1},
		{name: "AlreadyContains ancestor completes through landing", alreadyContains: "ancestor", hubState: "Done", states: workflow, noHumanReview: true, wantState: "Done", wantComment: "Landed"},
		{name: "AlreadyContains squash trailer completes through landing", alreadyContains: "squash", hubState: "Done", states: workflow, noHumanReview: true, wantState: "Done", wantComment: "Landed"},
		{name: "a refusal falls back to Human Review without Blocked", landing: refused, hubState: "Merging", states: noBlocked, noHumanReview: true, wantState: "Rework", wantComment: "was not landed", wantMoves: 1},
		{name: "an opted out refusal prefers Human Review over Blocked", landing: refused, hubState: "Merging", states: workflow, noHumanReview: true, optout: true, wantState: "Rework", wantComment: "was not landed", wantMoves: 1},
		{name: "red barrier retains Merging without Rework", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, Waiting: true, Refusal: "waiting for rolling barrier repair"}, hubState: "Merging", states: workflow, noHumanReview: true, wantLandingWait: true},
		{name: "direct capacity wait retains source and automatic merge retry", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, Waiting: true, Refusal: "Project landing capacity is full"}, hubState: "In Progress", states: []connector.WorkflowState{{Name: "In Progress", Dispatchable: true, Transitions: []string{"Done"}}, {Name: "Done", Terminal: true}}, noHumanReview: true, wantLandingWait: true, codingLane: true},
		{name: "rebase conflict without retained workspace enters rework with conflict files", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, BaseSHA: strings.Repeat("d", 40), Path: "merge_resolution_pending", RefusalKind: workspace.LandRefusalConflict, Refusal: "rebasing the reviewed head conflicts: feature.txt", ConflictFiles: []string{"feature.txt"}}, hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "feature.txt", wantMoves: 1},
		{name: "batch member conflict enters rework with conflict files", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, BaseSHA: strings.Repeat("d", 40), Path: "batch_member", RefusalKind: workspace.LandRefusalConflict, Refusal: "batch member conflicts: feature.txt", ConflictFiles: []string{"feature.txt"}}, hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "feature.txt", wantMoves: 1},
		{name: "conflict with Waiting flag still enters rework", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, BaseSHA: strings.Repeat("d", 40), Waiting: true, RefusalKind: workspace.LandRefusalConflict, Refusal: "source conflict: feature.txt", ConflictFiles: []string{"feature.txt"}}, hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "feature.txt", wantMoves: 1},
		{name: "failed merge resolution returns to implementation with conflict files", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, Path: "merge_resolution_failed", RefusalKind: workspace.LandRefusalConflict, Refusal: "merge resolution did not complete; conflict files: feature.txt", ConflictFiles: []string{"feature.txt"}}, hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "feature.txt", wantMoves: 1},
		{name: "pending configured CI retains the existing landing retry", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, Refusal: "waiting for Full CI", CI: &tracker.NativeLandingCIReceipt{HeadSHA: head, State: "pending", Triggered: true}}, hubState: "Merging", states: workflow, noHumanReview: true, wantLandingWait: true},
		{name: "unproven conflict retains landing retry without coding rework", landing: &waiting, hubState: "Merging", states: workflow, noHumanReview: true, wantLandingWait: true},
		{name: "target advance after a green gate stays in landing", baseMoves: 1, mergeStatus: http.StatusOK, currentBase: true, hubState: "Merging", states: workflow, noHumanReview: true, wantLandingWait: true},
		{name: "repeated target advances after green gates stay in landing", baseMoves: 3, mergeStatus: http.StatusOK, currentBase: true, hubState: "Merging", states: workflow, noHumanReview: true, wantLandingWait: true},
		{name: "known advanced base retains landing retry without coding rework", landing: &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head, BaseSHA: strings.Repeat("d", 40), RefusalKind: workspace.LandRefusalBaseMoved, Refusal: "the base branch changed after landing validation"}, hubState: "Merging", states: workflow, noHumanReview: true, wantLandingWait: true},
		{name: "stale base projection with current conflict enters configured rework", mergeMessage: "Pull Request has merge conflicts", sourceConflict: true, hubState: "Merging", states: workflow, reworkState: "Refresh", wantState: "Refresh", wantComment: "was not landed", wantMoves: 1},
		{name: "current base projection with clean source retains landing wait", currentBase: true, mergeMessage: "Pull Request has merge conflicts", hubState: "Merging", states: workflow, noHumanReview: true, wantLandingWait: true},
		{name: "responsive clean projection clears only old synthetic outage", currentBase: true, mergeMessage: "Pull Request has merge conflicts", hubState: "Merging", states: workflow, wantLandingWait: true, priorOutage: "projection"},
		{name: "proven conflict clears only old synthetic outage", mergeMessage: "Pull Request has merge conflicts", sourceConflict: true, hubState: "Merging", states: workflow, wantState: "Rework", wantComment: "was not landed", wantMoves: 1, priorOutage: "projection"},
		{name: "responsive clean projection preserves genuine server outage", currentBase: true, mergeMessage: "Pull Request has merge conflicts", hubState: "Merging", states: workflow, wantLandingWait: true, priorOutage: forgeavailability.ClassServer},
		{name: "responsive clean projection preserves genuine transport outage", currentBase: true, mergeMessage: "Pull Request has merge conflicts", hubState: "Merging", states: workflow, wantLandingWait: true, priorOutage: forgeavailability.ClassTransport},
		{name: "stale base lands without rework or human review", mergeMessage: "Base branch was modified. Review and try the merge again.", hubState: "Done", states: workflow, noHumanReview: true, wantState: "Done", wantComment: "Landed", wantRecovered: true},
		{name: "stale base lands without rework with human review", mergeMessage: "Base branch was modified. Review and try the merge again.", hubState: "Done", states: workflow, wantState: "Done", wantComment: "Landed", wantRecovered: true},
		{name: "conflicted landing rebases cleanly without a rework session", mergeMessage: "Pull Request has merge conflicts", hubState: "Done", states: hosted, noHumanReview: true, wantState: "Done", wantComment: "Landed", wantRecovered: true},
		{name: "genuine server outage retains native version and host backoff", mergeMessage: "Service Unavailable", mergeStatus: http.StatusServiceUnavailable, landing: unproven, hubState: "Merging", states: workflow, wantInfrastructure: true},
		{name: "strict head protection returns to review", mergeMessage: "Head branch is out of date. Review and try the merge again.", hubState: "Merging", states: workflow, wantState: "Rework", wantComment: "Head branch is out of date", wantMoves: 1},
		{name: "strict head protection blocks without human review", mergeMessage: "Head branch is out of date. Review and try the merge again.", hubState: "Merging", states: workflow, noHumanReview: true, wantState: "Rework", wantComment: "Head branch is out of date", wantMoves: 1},
		{name: "a conflict with absent configured rework uses reachable rework", landing: conflict, hubState: "Merging", states: workflow, reworkState: "Missing", wantState: "Rework", wantComment: "was not landed", wantMoves: 1},
		{name: "a conflict without a coding transition retries without holding the attempt", landing: conflict, hubState: "Merging", states: []connector.WorkflowState{{Name: "Merging", Dispatchable: true, Transitions: []string{"Done"}}, {Name: "Done", Terminal: true}}, wantState: "Merging", wantComment: "was not landed"},
		{name: "a conflict with unreachable rework retries in its current lane", landing: conflict, hubState: "Merging", states: []connector.WorkflowState{{Name: "Merging", Dispatchable: true, Transitions: []string{"Human Review", "Done"}}, {Name: "Human Review"}, {Name: "Rework", Dispatchable: true}, {Name: "Done", Terminal: true}}, wantState: "Merging", wantComment: "was not landed"},
		{name: "a conflict cannot enter operator-only rework", landing: conflict, hubState: "Merging", states: []connector.WorkflowState{{Name: "Merging", Dispatchable: true, Transitions: []string{"Rework"}}, {Name: "Rework", Dispatchable: true, OperatorOnly: true}}, wantState: "Merging", wantComment: "was not landed"},
		{name: "a conflict cannot complete through terminal rework", landing: conflict, hubState: "Merging", states: []connector.WorkflowState{{Name: "Merging", Dispatchable: true, Transitions: []string{"Rework"}}, {Name: "Rework", Terminal: true}}, wantState: "Merging", wantComment: "was not landed"},
		{name: "typed success retains landing authority over final question", landing: landed, hubState: "Done", states: workflow, finalMessage: "May I merge?", wantState: "Done", wantComment: "Landed Change Request change_1"},
		{name: "typed refusal retains review destination over final question", landing: refused, hubState: "Merging", states: workflow, finalMessage: "May I merge?", wantState: "Rework", wantComment: "enable GitHub pull request mode", wantMoves: 1},
		{name: "typed refusal is not replaced by prose success", landing: refused, hubState: "Merging", states: workflow, finalMessage: "Landed the change successfully.", wantState: "Rework", wantComment: "was not landed", wantMoves: 1},
		{name: "prose landing without typed evidence never lands", hubState: "Merging", states: workflow, finalMessage: "Landed the change successfully.", wantContinue: true},
		{name: "a refusal without a review lane retries in its current lane", landing: refused, hubState: "Merging", states: []connector.WorkflowState{{Name: "Merging", Dispatchable: true, Transitions: []string{"Done"}}, {Name: "Done", Terminal: true}}, wantState: "Merging", wantComment: "was not landed"},
		{name: "an unreadable workflow is handed off", landing: refused, hubState: "Merging", statesErr: errors.New("hub unavailable"), wantDeferred: true},
		{name: "a refused lane write is handed off", landing: refused, hubState: "Merging", states: workflow, updateErr: errors.New("stale fencing token"), wantDeferred: true},
		{name: "no landing keeps the ordinary path", hubState: "Merging", states: workflow, wantContinue: true},
		{name: "a connector without a workflow keeps the ordinary path", landing: landed, hubState: "Done", plain: true, wantContinue: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			issue := completionTransitionIssue("Merging", "")
			issue.NativeLandingHeadSHA = strings.Repeat("a", 40)
			if test.codingLane {
				issue.State = "In Progress"
			}
			if test.optout {
				issue.Labels = append(issue.Labels, "requires-human-review")
			}
			var journey *nativeLandingJourney
			var result runpkg.RunResult
			runErr := test.err
			branch := "detent/land"
			landingHead := head
			landed := *landed
			if test.protectedPush {
				journey = newNativeLandingJourney(t, issue, "", 0, false, true)
				journey.target.GitHubPullRequest = false
				journey.execution.target = journey.target
				hook := filepath.Join(journey.remote, "hooks", "pre-receive")
				if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'GH013: Repository rule violations: Changes must be made through a pull request.' >&2\nexit 1\n"), 0o700); err != nil {
					t.Fatal(err)
				}
				result, runErr = journey.run(t)
				if runErr != nil || result.NativeLanding.RefusalKind != workspace.LandRefusalProtected || !strings.Contains(result.NativeLanding.Refusal, "GH013") {
					t.Fatalf("protected push was not classified: %#v, %v", result, runErr)
				}
				test.landing = result.NativeLanding
			} else if test.alreadyContains != "" {
				journey = newNativeLandingJourney(t, issue, "", 0, false, false)
				journey.target.GitHubPullRequest = false
				journey.execution.target = journey.target
				landingHead = journey.target.HeadSHA
				journey.merge = landingHead
				if test.alreadyContains == "squash" {
					message := fmt.Sprintf("Prior delivery\n\nChange Request %s, round 1, head %s.", journey.target.ChangeID, landingHead)
					journey.merge = nativeLandingGit(t, t.Context(), journey.source, "commit-tree", landingHead+"^{tree}", "-p", journey.base, "-m", message)
				}
				nativeLandingGit(t, t.Context(), journey.source, "push", "origin", journey.merge+":refs/heads/main")
				result, runErr = journey.run(t)
				if runErr != nil || result.Output != runpkg.RunOutputNativeLanded || !result.NativeLanding.Landed || result.NativeLanding.RefusalKind != "" || result.NativeLanding.BaseSHA != journey.merge || result.NativeLanding.Method != "squash" || result.NativeLanding.BaseRef != "main" || len(journey.execution.recorded) != 1 || journey.provider.calls.Load() != 0 || journey.mergeCalls.Load() != 0 {
					t.Fatalf("existing delivery did not use normal landing completion: result=%#v error=%v", result, runErr)
				}
				branch, test.landing = result.WorkspaceBranch, result.NativeLanding
			} else if test.mergeMessage != "" || test.baseMoves > 0 {
				journey = newNativeLandingJourney(t, issue, test.mergeMessage, test.mergeStatus, test.sourceConflict, test.currentBase)
				if test.baseMoves > 0 {
					nativeLandingGit(t, t.Context(), journey.remote, "config", "core.logAllRefUpdates", "true")
					remaining := test.baseMoves
					journey.afterGate = func() {
						if remaining == 0 {
							return
						}
						remaining--
						if err := os.WriteFile(filepath.Join(journey.source, "parallel.txt"), []byte(fmt.Sprintf("parallel landing %d\n", remaining)), 0o600); err != nil {
							t.Fatal(err)
						}
						nativeLandingGit(t, t.Context(), journey.source, "add", ".")
						nativeLandingGit(t, t.Context(), journey.source, "commit", "-m", "parallel landing")
						nativeLandingGit(t, t.Context(), journey.source, "push", "origin", "main")
						base := nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main")
						tree := nativeLandingGit(t, t.Context(), journey.source, "merge-tree", "--write-tree", base, journey.target.HeadSHA)
						journey.merge = nativeLandingGit(t, t.Context(), journey.source, "commit-tree", tree, "-p", base, "-m", "land reviewed feature")
					}
				}
				result, runErr = journey.run(t)
				branch, landingHead = result.WorkspaceBranch, journey.target.HeadSHA
				landed.HeadSHA = landingHead
				if test.wantRecovered {
					if runErr != nil || !result.NativeLanding.Landed || !result.NativeLanding.Rebased || len(journey.execution.recorded) != 1 || journey.provider.calls.Load() != 0 || journey.execution.started != 1 || journey.mergeCalls.Load() != 2 {
						t.Fatalf("clean rebase did not land in one merge run: %#v, %v", result, runErr)
					}
					test.landing = result.NativeLanding
				} else if test.baseMoves > 0 {
					if runErr != nil || result.NativeLanding.RefusalKind != workspace.LandRefusalBaseMoved || result.NativeLanding.BaseSHA != nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main") || result.NativeLanding.Gate == nil || result.NativeLanding.Gate.ExitCode != 0 || result.NativeLanding.Gate.TreeSHA == "" || journey.mergeCalls.Load() != 0 || len(journey.execution.recorded) != 0 {
						t.Fatalf("obsolete combined tree was accepted: %#v, %v", result.NativeLanding, runErr)
					}
					test.landing = result.NativeLanding
				} else if test.wantInfrastructure {
					var status *github.StatusError
					wantError := connector.ErrPullRequestBaseOutOfDate
					base := journey.base
					statusCode := http.StatusMethodNotAllowed
					if test.mergeStatus >= http.StatusInternalServerError {
						wantError = forgeavailability.ErrUnavailable
						statusCode = test.mergeStatus
					}
					if test.mergeMessage == "Pull Request has merge conflicts" {
						wantError = forgeavailability.ErrUnavailable
						base = nativeLandingGit(t, t.Context(), journey.info.Path, "rev-parse", "refs/remotes/origin/main")
						if base == journey.base || base != nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main") {
							t.Fatal("conflict verification did not refresh the advanced base")
						}
					}
					if !errors.Is(runErr, wantError) || !errors.As(runErr, &status) || status.StatusCode != statusCode || !strings.Contains(status.Body, test.mergeMessage) || test.mergeStatus < 500 && (!strings.Contains(runErr.Error(), "PUT repos/example/repo/pulls/7/merge") || !strings.Contains(runErr.Error(), base) || !strings.Contains(runErr.Error(), landingHead)) || len(journey.execution.recorded) != 0 {
						t.Fatalf("landing wait lost refusal evidence or fabricated landing: result %#v, error %v", result, runErr)
					}
				} else {
					wantRefusal := workspace.LandRefusalProtected
					if test.wantLandingWait || !test.sourceConflict && test.mergeMessage == "Pull Request has merge conflicts" && (test.wantState == "Rework" || test.wantState == "In Progress") {
						wantRefusal = workspace.LandRefusalBaseMoved
						base := nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main")
						if (!test.currentBase && base == journey.base) || (result.NativeLanding.BaseSHA != "") == test.wantLandingWait || !test.wantLandingWait && result.NativeLanding.BaseSHA != base || !strings.Contains(result.NativeLanding.Refusal, base) || !strings.Contains(result.NativeLanding.Refusal, landingHead) {
							t.Fatalf("landing wait lost source and refusal evidence: %#v, error %v", result.NativeLanding, runErr)
						}
					}
					if test.sourceConflict {
						wantRefusal = workspace.LandRefusalConflict
						base := nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main")
						if base == journey.base || !strings.Contains(result.NativeLanding.Refusal, base) || !strings.Contains(result.NativeLanding.Refusal, landingHead) {
							t.Fatalf("conflict lost current Git base or reviewed head: %#v, %v", result.NativeLanding, runErr)
						}
					}
					if runErr != nil || result.Output != runpkg.RunOutputNativeLandingRefused || result.NativeLanding.RefusalKind != wantRefusal || !strings.Contains(result.NativeLanding.Refusal, test.mergeMessage) || !strings.Contains(result.NativeLanding.Refusal, "status 405") || result.NativeLanding.Landed || result.NativeLanding.MergeSHA != "" || len(journey.execution.recorded) != 0 || journey.provider.calls.Load() != 0 || journey.execution.started != 1 {
						t.Fatalf("landing lost refusal ownership or fabricated landing: landing %#v, error %v", result.NativeLanding, runErr)
					}
					test.landing = result.NativeLanding
				}
			}
			hubIssue := cloneIssue(issue)
			hubIssue.State = test.hubState
			tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{hubIssue}, updateErr: test.updateErr}
			nativeTracker := &nativeLandingReasonConnector{nativeWorkflowConnector: &nativeWorkflowConnector{autoPromoteTickConnector: tick, states: test.states, statesErr: test.statesErr}}
			var tracker connector.Connector = nativeTracker
			if test.plain {
				tracker = tick
			}
			cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress", "Merging"}, TerminalStates: []string{"Done"}})
			cfg.AutoPromote.SourceState = "Human Review"
			if test.noHumanReview {
				humanReview := false
				cfg.AutoPromote.HumanReview = &humanReview
			}
			cfg.AutoPromote.ReworkState = test.reworkState
			cfg.Policy.Gates.GitHubPullRequest = test.wantInfrastructure || test.wantLandingWait || journey != nil && test.alreadyContains == "" && !test.protectedPush
			attempts := &recordingWorkAttemptStore{}
			scheduling := &hubSchedulingSource{}
			var logs strings.Builder
			orch := &Orchestrator{cfg: cfg, connector: tracker, workAttempts: attempts, scheduling: scheduling, logger: slog.New(slog.NewTextHandler(&logs, nil))}
			state := newState(cfg)
			now := time.Date(2026, 9, 29, 1, 0, 0, 0, time.UTC)
			state.Running[issue.ID] = Running{Issue: issue, Attempt: 1, WorkAttemptID: 42, Mode: runpkg.RunModeMerge, DispatchSourceState: "Merging", StartedAt: now.Add(-time.Minute)}
			state.Claimed[issue.ID] = Claimed{Issue: issue, ClaimedAt: now.Add(-time.Minute)}
			var priorCondition ForgeCondition
			if test.priorOutage != "" {
				class := test.priorOutage
				cause := errors.New("connection reset by peer")
				switch class {
				case "projection":
					class = forgeavailability.ClassServer
					cause = fmt.Errorf("GitHub refused PUT repos/example/repo/pulls/7/merge: %w", &github.StatusError{Err: github.ErrUnexpectedStatus, StatusCode: 405, Body: `{"message":"Pull Request has merge conflicts"}`})
				case forgeavailability.ClassServer:
					cause = &github.StatusError{Err: github.ErrUnexpectedStatus, StatusCode: 503, Body: `{"message":"Service Unavailable"}`}
				}
				priorCondition = orch.registerForgeUnavailable(&state, forgeavailability.NewError(forgeavailability.Scope{Host: "github.com", Operation: "github.update_pull_request repos/example/repo/pulls/7/merge"}, class, cause), state.Running[issue.ID], now.Add(-time.Minute))
				priorCondition.ProbeIssueID = issue.ID
				priorCondition.NextProbeAt = time.Time{}
				priorCondition.ProbeAttempts = 1
				state.ForgeUnavailable["github.com"] = priorCondition
				running := state.Running[issue.ID]
				running.ForgeProbeHost = "github.com"
				state.Running[issue.ID] = running
			}
			output := runpkg.RunOutputNativeLanded
			if test.landing != nil && !test.landing.Landed {
				output = runpkg.RunOutputNativeLandingRefused
			}
			if journey == nil {
				result = runpkg.RunResult{FinalState: FinalStateCompleted, FinalMessage: test.finalMessage, Output: output, NativeLanding: test.landing, WorkspaceBranch: branch}
				if test.absorbed {
					result.NativeLanding = nil
					result.NativeChange = &runpkg.NativeChange{Changed: true, ChangeID: landed.ChangeID, VersionID: landed.VersionID, HeadSHA: landed.HeadSHA, Reviewed: true, Landing: &landed}
				}
			}
			orch.handleRunResult(t.Context(), &state, runpkg.Completion{
				IssueID: issue.ID, CompletedAt: now,
				Request: runpkg.RunRequest{Mode: runpkg.RunModeMerge},
				Result:  result,
				Err:     runErr,
			})
			retry, retried := state.Retry[issue.ID]
			_, deferred := state.deferredCompletions[issue.ID]
			if test.protectedPush {
				held, blocked := state.Blocked[issue.ID]
				signal, typed := workpad.SignalFromComment(nativeTracker.reasonDetail, "", "")
				if !blocked || retried || deferred || len(tick.updates) != 1 || tick.updates[0].state != "Blocked" || !typed || signal.Invalid != nil || signal.Status != workpad.StatusBlocked {
					t.Fatalf("protected landing did not request human permission: blocked=%t retry=%t deferred=%t updates=%#v detail=%s", blocked, retried, deferred, tick.updates, nativeTracker.reasonDetail)
				}
				if len(attempts.completions) != 1 {
					t.Fatalf("protected landing did not settle one attempt: %#v", attempts.completions)
				}
				var metadata map[string]any
				if err := json.Unmarshal([]byte(attempts.completions[0].WorkerMetadataJSON), &metadata); err != nil {
					t.Fatal(err)
				}
				if held.RecoveryTarget != "Merging" || held.Recovery.TargetState != "Merging" || metadata["native_version_id"] != journey.target.VersionID || metadata["native_head_sha"] != journey.target.HeadSHA || metadata["human_action"] == nil {
					t.Fatalf("human hold lost reviewed landing recovery: target=%s recovery=%#v metadata=%#v", held.RecoveryTarget, held.Recovery, metadata)
				}
				for _, want := range []string{journey.target.Repository, "main", "Should this project use pull requests", "direct delivery authorized"} {
					if !strings.Contains(signal.HumanAction, want) {
						t.Fatalf("human_action %q lacks %q", signal.HumanAction, want)
					}
				}
				if len(state.Running) != 0 || len(state.Claimed) != 0 || scheduling.releases != 1 || journey.provider.calls.Load() != 0 || len(journey.execution.recorded) != 0 || nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main") != journey.base {
					t.Fatal("protected landing retained execution, called a provider, or moved the base")
				}
				restarted := newState(cfg)
				plan := newDispatchPlanner(cfg).plan(&restarted, []connector.Issue{held.Issue}, now, dispatchPlanHooks{})
				if len(plan.Dispatches) != 0 {
					t.Fatalf("human-held landing dispatched after restart: %#v", plan.Dispatches)
				}
				if err := os.Remove(filepath.Join(journey.remote, "hooks", "pre-receive")); err != nil {
					t.Fatal(err)
				}
				resumed := cloneIssue(held.Issue)
				resumed.State, resumed.WorkpadSignal = held.RecoveryTarget, nil
				if orch.dispatchMode(t.Context(), &restarted, resumed) != runpkg.RunModeMerge {
					t.Fatal("resumed reviewed version requested implementation")
				}
				landed, err := journey.run(t)
				if err != nil || !landed.NativeLanding.Landed || journey.provider.calls.Load() != 0 || journey.execution.started != 2 || len(journey.execution.recorded) != 1 || journey.execution.recorded[0].HeadSHA != test.landing.HeadSHA || journey.execution.recorded[0].VersionID != test.landing.VersionID {
					t.Fatalf("same reviewed version did not land without implementation: %#v, %v", landed, err)
				}
				tick.stateIssues[0].State = "Done"
				restarted.Running[issue.ID] = Running{Issue: resumed, WorkAttemptID: 43, Mode: runpkg.RunModeMerge, StartedAt: now}
				restarted.Claimed[issue.ID] = Claimed{Issue: resumed}
				orch.handleRunResult(t.Context(), &restarted, runpkg.Completion{IssueID: issue.ID, CompletedAt: now.Add(time.Second), Request: runpkg.RunRequest{Mode: runpkg.RunModeMerge}, Result: landed})
				if restarted.Completed[issue.ID].Issue.State != "Done" || len(attempts.completions) != 2 || len(tick.updates) != 1 {
					t.Fatalf("resumed landing did not complete: %#v", restarted.Completed)
				}
				return
			}
			if test.wantLandingWait {
				if !retried || retry.ForgeUnavailable || retry.ForgeRetry != nil || retry.Attempt != 2 || retry.Issue.State != issue.State || retry.DueAt.Sub(now) < 2*cfg.FailureRetryBaseDelay-2*cfg.FailureRetryBaseDelay/8 || retry.DueAt.Sub(now) > 2*cfg.FailureRetryBaseDelay || orch.dispatchMode(t.Context(), &state, retry.Issue) != runpkg.RunModeMerge || len(tick.updates) != 0 || len(tick.comments) != 0 || len(state.Completed) != 0 || len(state.Blocked) != 0 || scheduling.releases != 1 || len(state.Claimed) != 0 || len(state.Running) != 0 {
					t.Fatalf("unexpected state after completion: retry=%+v blocked=%+v", state.Retry, state.Blocked)
				}
				peer := completionTransitionIssue("Merging", "")
				peer.ID = "unrelated-merge"
				peerBlocked := forgeAvailabilityBlocks(&state, peer, Retry{}, "github.com", now)
				genuineOutage := test.priorOutage != "" && test.priorOutage != "projection"
				if peerBlocked != genuineOutage || (len(state.ForgeUnavailable) != 0) != genuineOutage {
					t.Fatalf("projection changed unrelated merge admission: blocked %v, conditions %#v", peerBlocked, state.ForgeUnavailable)
				}
				if genuineOutage {
					condition := state.ForgeUnavailable["github.com"]
					if condition.ErrorClass != priorCondition.ErrorClass || condition.LastError != priorCondition.LastError || !condition.LastObservedAt.Equal(priorCondition.LastObservedAt) || condition.ProbeIssueID != "" {
						t.Fatalf("responsive refusal replaced genuine outage authority: %#v", condition)
					}
				}
				if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalSuccess || attempts.completions[0].Phase != "waiting" || attempts.completions[0].ErrorClass != "" {
					t.Fatalf("projection wait consumed failure/capacity: %#v", attempts.completions)
				}
				var metadata map[string]any
				if err := json.Unmarshal([]byte(attempts.completions[0].WorkerMetadataJSON), &metadata); err != nil {
					t.Fatal(err)
				}
				var wantRefusal any
				if test.landing.RefusalKind != "" {
					wantRefusal = test.landing.RefusalKind
				}
				if metadata["native_landed"] != false || metadata["native_version_id"] != unproven.VersionID || metadata["native_head_sha"] != landingHead || metadata["native_landing_refusal"] != wantRefusal || metadata["forge_wait"] != nil || metadata["native_merge_sha"] != nil {
					t.Fatalf("continuation lost immutable reviewed identity: %#v", metadata)
				}
				if test.landing.BaseSHA != "" && metadata["native_base_sha"] != test.landing.BaseSHA {
					t.Fatalf("continuation lost advanced base evidence: %#v", metadata)
				}
				if journey != nil && !genuineOutage {
					previousTree := result.NativeLanding.Gate
					for cycle := 1; cycle < test.baseMoves; cycle++ {
						retryResult, err := journey.run(t)
						landing := retryResult.NativeLanding
						if err != nil || landing.RefusalKind != workspace.LandRefusalBaseMoved || landing.BaseSHA != nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main") || landing.Landed || landing.Gate == nil || landing.Gate.ExitCode != 0 || landing.Gate.TreeSHA == previousTree.TreeSHA || journey.mergeCalls.Load() != 0 || len(journey.execution.recorded) != 0 || journey.provider.calls.Load() != 0 {
							t.Fatalf("repeated base movement bypassed validation or source identity: %#v, %v", landing, err)
						}
						previousTree = landing.Gate
						state.Running[issue.ID] = Running{Issue: issue, Attempt: retry.Attempt, WorkAttemptID: int64(42 + cycle), Mode: runpkg.RunModeMerge, DispatchSourceState: "Merging", StartedAt: retry.DueAt}
						state.Claimed[issue.ID] = Claimed{Issue: issue}
						orch.handleRunResult(t.Context(), &state, runpkg.Completion{IssueID: issue.ID, CompletedAt: retry.DueAt.Add(time.Second), Request: runpkg.RunRequest{Mode: runpkg.RunModeMerge}, Result: retryResult})
						retry = state.Retry[issue.ID]
						if retry.Attempt != cycle+2 || retry.Issue.State != "Merging" || orch.dispatchMode(t.Context(), &state, retry.Issue) != runpkg.RunModeMerge || len(state.Claimed) != 0 || len(state.Running) != 0 || len(state.Retry) != 1 || len(state.Completed) != 0 || len(state.Blocked) != 0 || len(tick.updates) != 0 || scheduling.releases != cycle+1 || len(attempts.completions) != cycle+1 {
							t.Fatalf("unexpected state after completion: retry=%+v blocked=%+v", state.Retry, state.Blocked)
						}
						completion := attempts.completions[cycle]
						if completion.TerminalState != store.WorkAttemptTerminalSuccess || completion.Phase != "waiting" || completion.ErrorClass != "" {
							t.Fatalf("base movement consumed issue failure allowance: %#v", completion)
						}
					}
					latestBase := nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main")
					retryResult, err := journey.run(t)
					if err != nil || !retryResult.NativeLanding.Landed || journey.execution.target.HeadSHA != landingHead || len(journey.execution.recorded) != 1 || journey.provider.calls.Load() != 0 {
						t.Fatalf("same-version continuation failed to land: %#v, %v", retryResult, err)
					}
					if test.baseMoves > 0 && (retryResult.NativeLanding.BaseSHA != latestBase || retryResult.NativeLanding.Gate == nil || retryResult.NativeLanding.Gate.ExitCode != 0 || retryResult.NativeLanding.Gate.TreeSHA == previousTree.TreeSHA || retryResult.NativeLanding.Gate.TreeSHA != nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main^{tree}") || journey.mergeCalls.Load() != 1) {
						t.Fatalf("final landing did not validate the latest combined tree: %#v", retryResult.NativeLanding)
					}
					tick.stateIssues[0].State = "Done"
					state.Running[issue.ID] = Running{Issue: issue, Attempt: 1, WorkAttemptID: int64(43 + max(0, test.baseMoves-1)), Mode: runpkg.RunModeMerge, DispatchSourceState: "Merging", StartedAt: retry.DueAt}
					state.Claimed[issue.ID] = Claimed{Issue: issue}
					orch.handleRunResult(t.Context(), &state, runpkg.Completion{IssueID: issue.ID, CompletedAt: retry.DueAt.Add(time.Second), Request: runpkg.RunRequest{Mode: runpkg.RunModeMerge}, Result: retryResult})
					if len(state.ForgeUnavailable) != 0 || state.Completed[issue.ID].Issue.State != "Done" || len(attempts.completions) != max(2, test.baseMoves+1) || len(tick.updates) != 0 {
						t.Fatalf("same-version continuation failed to settle: %#v", state)
					}
				}
				return
			}
			if test.wantInfrastructure {
				if !retried || !retry.ForgeUnavailable || retry.Attempt != 1 || retry.Issue.State != "Merging" || orch.dispatchMode(t.Context(), &state, retry.Issue) != runpkg.RunModeMerge || len(tick.updates) != 0 || len(tick.comments) != 0 || len(state.Completed) != 0 || len(state.Blocked) != 0 || scheduling.releases != 1 {
					t.Fatalf("unexpected state after completion: retry=%+v blocked=%+v", state.Retry, state.Blocked)
				}
				message := "Pull Request has merge conflicts"
				if test.mergeMessage != "" {
					message = test.mergeMessage
				}
				if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalCapacity || !strings.Contains(attempts.completions[0].ErrorMessage, message) {
					t.Fatalf("original refusal not preserved: %#v", attempts.completions)
				}
				var metadata map[string]any
				if err := json.Unmarshal([]byte(attempts.completions[0].WorkerMetadataJSON), &metadata); err != nil {
					t.Fatal(err)
				}
				if metadata["native_landed"] != false || metadata["native_change_id"] != unproven.ChangeID || metadata["native_version_id"] != unproven.VersionID || metadata["native_head_sha"] != landingHead || metadata["native_merge_sha"] != nil || metadata["native_landing_refusal"] != nil {
					t.Fatalf("landing deferral lost identity or manufactured source conflict: %#v", metadata)
				}
				completion := attempts.completions[0]
				receipt := store.WorkAttempt{ID: 42, IssueID: issue.ID, Identifier: issue.Identifier, Lane: "Merging", AttemptNumber: 1, Status: store.WorkAttemptStatusTerminal, TerminalState: completion.TerminalState, ErrorClass: completion.ErrorClass, ErrorMessage: completion.ErrorMessage, WorkerMetadataJSON: completion.WorkerMetadataJSON, CompletedAt: now}
				wait, valid := forgeWaitMetadataFromAttempt(receipt)
				if !valid || wait.Branch != branch {
					t.Fatalf("landing wait cannot survive restart: %#v", wait)
				}
				restarted := newState(cfg)
				orch.recoverForgeAvailabilityWaits(t.Context(), &restarted, []store.WorkAttempt{receipt}, now.Add(time.Second))
				if restored := restarted.Retry[issue.ID]; !restored.ForgeUnavailable || restored.Attempt != 1 || restored.Issue.State != "Merging" || !restored.DueAt.Equal(retry.DueAt) {
					t.Fatalf("restart lost landing retry ownership: %#v", restored)
				}
				if _, reserved := reserveForgeAvailabilityProbe(&state, issue.ID, retry, retry.DueAt); !reserved {
					t.Fatal("landing retry cannot use the existing forge probe")
				}
				retryResult := runpkg.RunResult{FinalState: FinalStateCompleted, Output: runpkg.RunOutputNativeLanded, NativeLanding: &landed, ForgeWriteCompleted: true}
				if journey != nil {
					var err error
					retryResult, err = journey.run(t)
					if err != nil || retryResult.NativeLanding == nil || !retryResult.NativeLanding.Landed || len(journey.execution.recorded) != 1 || !reflect.DeepEqual(journey.execution.target, journey.target) || journey.provider.calls.Load() != 0 || journey.execution.started != 2 {
						t.Fatalf("fresh-base retry did not land the unchanged reviewed version: result %#v, error %v", retryResult, err)
					}
				}
				tick.stateIssues[0].State = "Done"
				state.Running[issue.ID] = Running{Issue: issue, Attempt: 1, WorkAttemptID: 43, Mode: runpkg.RunModeMerge, DispatchSourceState: "Merging", ForgeProbeHost: "github.com", StartedAt: retry.DueAt}
				state.Claimed[issue.ID] = Claimed{Issue: issue}
				orch.handleRunResult(t.Context(), &state, runpkg.Completion{IssueID: issue.ID, CompletedAt: retry.DueAt.Add(time.Second), Request: runpkg.RunRequest{Mode: runpkg.RunModeMerge}, Result: retryResult})
				if len(state.ForgeUnavailable) != 0 || state.Completed[issue.ID].Issue.State != "Done" || len(attempts.completions) != 2 || attempts.completions[1].TerminalState != store.WorkAttemptTerminalSuccess || len(tick.updates) != 0 {
					t.Fatalf("same-version landing retry failed to settle: conditions %#v, completions %#v, updates %#v", state.ForgeUnavailable, attempts.completions, tick.updates)
				}
				return
			}
			if deferred != test.wantDeferred || test.wantDeferred && !retry.CompletionDeferred {
				t.Fatalf("deferred = %t (retry %#v), want %t", deferred, retry, test.wantDeferred)
			}
			if test.wantContinue {
				if _, completedByLanding := state.Completed[issue.ID]; completedByLanding && retried && !retry.CompletionDeferred {
					t.Fatalf("the landing path completed an ordinary run")
				}
				for _, comment := range tick.comments {
					if strings.Contains(comment.body, "Landed Change Request") {
						t.Fatalf("the landing path commented on an ordinary run: %#v", tick.comments)
					}
				}
				return
			}
			if test.wantDeferred {

				if test.updateErr == nil && len(tick.updates) != 0 || len(attempts.completions) != 0 {
					t.Fatalf("a handed-off landing moved or completed: updates %#v, attempts %#v", tick.updates, attempts.completions)
				}
				if len(tick.comments) != 0 {
					t.Fatalf("a handed-off item was commented on: %#v", tick.comments)
				}
				return
			}
			if journey != nil && !test.wantRecovered && test.alreadyContains == "" && (len(state.ForgeUnavailable) != 0 || nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main") == journey.merge) {
				t.Fatalf("strict protection retained a base wait or landed without a receipt: retry %#v, state %#v", retry, state)
			}
			if len(tick.updates) != test.wantMoves || test.wantMoves == 1 && tick.updates[0].state != test.wantState {
				t.Fatalf("lane updates = %#v, want %d to %s", tick.updates, test.wantMoves, test.wantState)
			}
			if test.sourceConflict {
				for _, file := range []string{"internal/web/templates/work_templ.go", "internal/store/sqlc/db.go"} {
					if !strings.Contains(nativeTracker.reasonDetail, file) {
						t.Fatalf("transition reason_detail lost conflicting file %s: %s", file, nativeTracker.reasonDetail)
					}
				}
			}
			if len(tick.comments) != 1 || !strings.Contains(tick.comments[0].body, test.wantComment) {
				t.Fatalf("comments = %#v, want one containing %q", tick.comments, test.wantComment)
			}
			if _, claimed := state.Claimed[issue.ID]; claimed || scheduling.releases != 1 {
				t.Fatalf("claim retained = %t, releases = %d", claimed, scheduling.releases)
			}
			completed, ok := state.Completed[issue.ID]
			if test.landing.Landed {
				if !ok || completed.Issue.State != test.wantState || retried {
					t.Fatalf("completed = %#v, present = %t, retried = %t", completed, ok, retried)
				}
				before := state.Completed[issue.ID]
				orch.recordCompletedActiveReviewTransition(&state, before.Issue, before, before.Issue.State)
				if !reflect.DeepEqual(before, state.Completed[issue.ID]) {
					t.Fatal("same lane landing completion cleared terminal result")
				}
				orch.handleRunResult(t.Context(), &state, runpkg.Completion{IssueID: issue.ID, CompletedAt: now.Add(time.Second), Result: result})
				if !reflect.DeepEqual(before, state.Completed[issue.ID]) || len(tick.comments) != 1 || len(attempts.completions) != 1 {
					t.Fatal("repeated landing replayed delivery")
				}
				plan := newDispatchPlanner(cfg).plan(&state, []connector.Issue{state.Completed[issue.ID].Issue}, now, dispatchPlanHooks{})
				if len(plan.Dispatches) != 0 {
					t.Fatalf("landed issue dispatched again: %+v", plan.Dispatches)
				}
			} else if ok || !retried || retry.Issue.State != test.wantState || !retry.DueAt.After(now) || retry.DueAt.After(now.Add(orch.cfg.MaxRetryBackoff)) {
				t.Fatalf("landing refusal lost capped retry: completed=%t retry=%+v", ok, retry)
			}
			if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalSuccess {
				t.Fatalf("attempt completions = %#v", attempts.completions)
			}
			var metadata map[string]any
			if err := json.Unmarshal([]byte(attempts.completions[0].WorkerMetadataJSON), &metadata); err != nil {
				t.Fatal(err)
			}
			if metadata["native_landed"] != test.landing.Landed || metadata["native_version_id"] != test.landing.VersionID || metadata["native_change_id"] != test.landing.ChangeID {
				t.Fatalf("landing identity = %#v", metadata)
			}
			if len(test.landing.ConflictFiles) > 0 {
				wantFiles := make([]any, len(test.landing.ConflictFiles))
				for i, file := range test.landing.ConflictFiles {
					wantFiles[i] = file
				}
				if !reflect.DeepEqual(metadata["native_conflict_files"], wantFiles) {
					t.Fatalf("conflict files lost from completion: %#v", metadata)
				}
			}
			if (test.landing.Path == "merge_resolution_failed" || test.landing.Path == "merge_resolution_pending") && orch.dispatchMode(t.Context(), &state, retry.Issue) != runpkg.RunModeImplement {
				t.Fatalf("merge resolution refusal did not return to implementation: %#v", retry)
			}
			if journey != nil && metadata["native_head_sha"] != landingHead {
				t.Fatalf("protection refusal lost reviewed head: %#v", metadata)
			}
			if test.wantRecovered && metadata["rebased"] != true {
				t.Fatalf("retry evidence missing: %#v", metadata)
			}
			if test.landing.GateFailed && metadata["native_gate_failed"] != true {
				t.Fatalf("missing gate failure evidence: %#v", metadata)
			}
			if !test.landing.Landed && (metadata["native_landing_refusal"] != test.landing.RefusalKind && !test.landing.GateFailed || metadata["native_merge_sha"] != nil) {
				t.Fatalf("refusal became landing evidence: %#v", metadata)
			}
		})
	}
}

func TestDirectLandingWaitsForRequiredChecksWithoutAHumanAction(t *testing.T) {
	t.Parallel()
	issue := completionTransitionIssue("Merging", "")
	journey := newNativeLandingJourney(t, issue, "", 0, false, true)
	journey.target.GitHubPullRequest = false
	journey.execution.target = journey.target
	hook := filepath.Join(journey.remote, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho 'GH013: 1 of 1 required status checks is expected' >&2\nexit 1\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	result, err := journey.run(t)
	if err != nil || result.NativeLanding == nil || !result.NativeLanding.Waiting || result.NativeLanding.Landed || result.NativeLanding.RefusalKind != workspace.LandRefusalChecksPending ||
		!strings.Contains(result.NativeLanding.Refusal, "required status checks") || runpkg.NativeDispositionFromMessage(result.FinalMessage) != nil ||
		len(journey.execution.recorded) != 0 || nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main") != journey.base {
		t.Fatalf("pending check did not preserve reviewed landing: %#v, %v", result, err)
	}
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	result, err = journey.run(t)
	if err != nil || result.NativeLanding == nil || !result.NativeLanding.Landed || result.NativeLanding.HeadSHA != journey.target.HeadSHA || len(journey.execution.recorded) != 1 {
		t.Fatalf("reviewed version was not delivered after required checks cleared: %#v, %v", result, err)
	}
}

func TestNativeLandingConfiguredCI(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping real-git native landing CI integration test in -short mode")
	}
	t.Parallel()
	for _, outcome := range []string{"success", "failure"} {
		t.Run(outcome, func(t *testing.T) {
			t.Parallel()
			ci := &nativeLandingCIState{}
			journey := newNativeLandingJourney(t, connector.Issue{ID: "issue_1", Identifier: "DD-1", State: "Merging"}, "", http.StatusOK, false, true, ci)
			waiting, err := journey.run(t)
			if err != nil || waiting.NativeLanding.CI == nil || waiting.NativeLanding.CI.State != "pending" || !waiting.NativeLanding.CI.Triggered || waiting.NativeLanding.Landed || len(journey.execution.recorded) != 0 || ci.triggers != 1 {
				t.Fatalf("missing CI did not produce native waiting receipt: %+v, %v", waiting, err)
			}
			journey.execution.target.CI = waiting.NativeLanding.CI
			ci.label, ci.state = false, "pending"
			pending, err := journey.run(t)
			if err != nil || pending.NativeLanding.CI.State != "pending" || pending.NativeLanding.Landed || ci.triggers != 1 || len(journey.execution.recorded) != 0 {
				t.Fatalf("pending CI lost waiting or retriggered auto-removed label: %+v, %v", pending, err)
			}
			ci.state = outcome
			final, err := journey.run(t)
			if err != nil || final.NativeLanding.CI.State != outcome || final.NativeLanding.HeadSHA != waiting.NativeLanding.HeadSHA || final.NativeLanding.VersionID != waiting.NativeLanding.VersionID || journey.provider.calls.Load() != 0 {
				t.Fatalf("native CI outcome lost fenced source: %+v, %v", final, err)
			}
			if outcome == "failure" {
				if final.NativeLanding.Landed || final.NativeLanding.RefusalKind != workspace.LandRefusalProtected || len(journey.execution.recorded) != 0 || nativeLandingGit(t, t.Context(), journey.remote, "rev-parse", "refs/heads/main") != journey.base {
					t.Fatalf("failed CI fabricated landing: %+v", final)
				}
			} else if !final.NativeLanding.Landed || len(journey.execution.recorded) != 1 || journey.execution.recorded[0].CI == nil || journey.execution.recorded[0].CI.HeadSHA != journey.target.HeadSHA || journey.execution.recorded[0].CI.State != "success" {
				t.Fatalf("green CI did not produce native delivery receipt: %+v", final)
			}
		})
	}
}

func TestNativeLandingComment(t *testing.T) {
	t.Parallel()
	landed := nativeLandingComment(&runpkg.NativeLanding{ChangeID: "change_1", HeadSHA: "0123456789abcdef", Landed: true, MergeSHA: "fedcba9876543210", BaseRef: "main", Method: "squash"}, "Merging", "Done")
	for _, want := range []string{"change_1", "head 0123456789ab", "on main as fedcba987654", "by squash", "Merging to Done"} {
		if !strings.Contains(landed, want) {
			t.Fatalf("landed comment %q does not contain %q", landed, want)
		}
	}
	refused := nativeLandingComment(&runpkg.NativeLanding{ChangeID: "change_1", HeadSHA: "0123456789abcdef", RefusalKind: "conflict", Refusal: "squashing conflicts."}, "Merging", "Human Review")
	for _, want := range []string{"was not landed: squashing conflicts.", "Merging to Human Review"} {
		if !strings.Contains(refused, want) {
			t.Fatalf("refused comment %q does not contain %q", refused, want)
		}
	}
}

func TestNativeCandidateStatesExcludeTheLandingLane(t *testing.T) {
	t.Parallel()
	cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress", "Merging"}, TerminalStates: []string{"Done"}})
	tick := &autoPromoteTickConnector{}
	orch := &Orchestrator{cfg: cfg, connector: &nativeWorkflowConnector{autoPromoteTickConnector: tick}}
	state := newState(cfg)
	if got := strings.Join(orch.candidateFetchStatesForTick(&state), ","); got != "todo,in progress" {
		t.Fatalf("native candidate states = %s", got)
	}
	for _, test := range []struct {
		name, head, label, mode string
	}{
		{name: "missing approval", label: "requires-human-review", mode: runpkg.RunModeImplement},
		{name: "reviewed head", head: "reviewed-head", mode: runpkg.RunModeMerge},
		{name: "human approved", head: "reviewed-head", label: "requires-human-review", mode: runpkg.RunModeMerge},
	} {
		t.Run(test.name, func(t *testing.T) {
			issue := dispatchTestIssue("historical-landing", "Merging")
			issue.NativeLandingHeadSHA = test.head
			if test.label != "" {
				issue.Labels = []string{test.label}
			}
			state := newState(cfg)
			orch := &Orchestrator{cfg: cfg, connector: orch.connector, supervisor: newTestSupervisor(t, FakeRunner{}, cfg), runResults: make(chan runpkg.Completion, 1)}
			if !orch.dispatchIssue(t.Context(), &state, issue, 0, time.Now(), "") {
				t.Fatal("dispatch refused the candidate")
			}
			active := state.Running[issue.ID]
			defer active.cancel()
			result := <-orch.runResults
			<-active.done
			if result.Request.Mode != test.mode {
				t.Fatalf("dispatched mode %q, want %q", result.Request.Mode, test.mode)
			}
		})
	}
}

var nextNativeLandingQuotaToken atomic.Int64

func TestNativeLandingQuotaWait(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name              string
		status            int
		reset             bool
		retryAfter        string
		remaining         string
		finishUnavailable bool
		missingPublisher  bool
	}{
		{name: "primary 403", status: 403, reset: true},
		{name: "secondary 429", status: 429, retryAfter: "120"},
		{name: "secondary 429 with healthy primary reset", status: 429, retryAfter: "120", reset: true, remaining: "4990"},
		{name: "body-only 403", status: 403},
		{name: "native Finish outage retains completion", status: 429, retryAfter: "120", finishUnavailable: true},
		{name: "restart without native publisher rejects completion", status: 429, retryAfter: "120", finishUnavailable: true, missingPublisher: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			now := time.Now().UTC()
			reset := now.Add(time.Hour).Truncate(time.Second)
			client, err := github.NewClient(github.ClientConfig{
				Endpoint:    "https://" + strings.ReplaceAll(test.name, " ", "-") + ".test/graphql",
				TokenSource: github.StaticTokenSource(fmt.Sprintf("native-landing-%d", nextNativeLandingQuotaToken.Add(1))),
				HTTPClient: restRecoveryHTTPClient(func(*http.Request) (*http.Response, error) {
					headers := make(http.Header)
					if test.reset {
						headers.Set("X-RateLimit-Limit", "5000")
						if test.remaining == "" {
							headers.Set("X-RateLimit-Remaining", "0")
						} else {
							headers.Set("X-RateLimit-Remaining", test.remaining)
						}
						headers.Set("X-RateLimit-Reset", strconv.FormatInt(reset.Unix(), 10))
					}
					if test.retryAfter != "" {
						headers.Set("Retry-After", test.retryAfter)
					}
					return &http.Response{StatusCode: test.status, Header: headers, Body: io.NopCloser(strings.NewReader(`{"message":"API rate limit exceeded for user585100"}`))}, nil
				}),
			})
			if err != nil {
				t.Fatal(err)
			}
			err = client.REST(t.Context(), "GET", "/repos/example/repo/pulls?state=all", nil, nil)
			if !errors.Is(err, github.ErrRateLimited) {
				t.Fatalf("response = %v", err)
			}
			usage := client.FlushRESTRateLimitUsage()
			issue := completionTransitionIssue("Merging", "")
			issue.NativeLandingHeadSHA = strings.Repeat("a", 40)
			cfg := normalizeConfig(Config{ActiveStates: []string{"Todo", "In Progress", "Merging"}, TerminalStates: []string{"Done"}, MaxConcurrentAgents: 4})
			cfg.Policy.Gates.GitHubPullRequest = true
			tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			tracker := &nativeWorkflowConnector{autoPromoteTickConnector: tick}
			attempts := &recordingWorkAttemptStore{}
			scheduling := &hubSchedulingSource{execution: &nativeLandingJourneyExecution{}}
			if test.finishUnavailable {
				scheduling.releaseError = errors.Join(ErrSchedulingUnavailable, errors.New("native Finish publication unavailable"))
			}
			orch := &Orchestrator{cfg: cfg, connector: tracker, workAttempts: attempts, scheduling: scheduling}
			state := newState(cfg)
			head := strings.Repeat("c", 40)
			landing := &runpkg.NativeLanding{ChangeID: "change_1", VersionID: "version_1", HeadSHA: head}
			state.Running[issue.ID] = Running{Issue: issue, Attempt: 4, WorkAttemptID: 42, Mode: runpkg.RunModeMerge, DispatchSourceState: "Merging", StartedAt: now.Add(-time.Minute)}
			state.Claimed[issue.ID] = Claimed{Issue: issue}
			orch.handleRunResult(t.Context(), &state, runpkg.Completion{
				IssueID: issue.ID, CompletedAt: now, Err: err,
				Request: runpkg.RunRequest{Mode: runpkg.RunModeMerge},
				Result:  runpkg.RunResult{NativeLanding: landing, GitHubRESTUsage: &usage, GitHubRESTConsumer: telemetry.RESTConsumerWorker},
			})
			if test.finishUnavailable {
				deferred, retained := state.deferredCompletions[issue.ID]
				_, claimed := state.Claimed[issue.ID]
				if !retained || !state.Retry[issue.ID].CompletionDeferred || !claimed || len(attempts.completions) != 0 || scheduling.releases != 1 || deferred.Result.NativeLanding == nil || !reflect.DeepEqual(*deferred.Result.NativeLanding, *landing) {
					t.Fatalf("Finish outage lost completion ownership: deferred=%t claim=%t retry=%#v completions=%#v releases=%d", retained, claimed, state.Retry[issue.ID], attempts.completions, scheduling.releases)
				}
				// Replay the persisted JSON, including typed response evidence.
				data, marshalErr := json.Marshal(deferred)
				if marshalErr != nil {
					t.Fatal(marshalErr)
				}
				var recovered deferredCompletion
				if unmarshalErr := json.Unmarshal(data, &recovered); unmarshalErr != nil {
					t.Fatal(unmarshalErr)
				}
				recovered.Persisted = true
				state.deferredCompletions[issue.ID] = recovered
				scheduling.releaseError = nil
				if test.missingPublisher {
					// A fresh scheduler has no original prepared execution.
					scheduling = &hubSchedulingSource{releaseError: runpkg.ErrExecutionAuthorityUnavailable}
					orch.scheduling = scheduling
				}
				if !orch.retryDeferredCompletions(t.Context(), &state, state.Retry[issue.ID].DueAt.Add(time.Second)) || len(state.deferredCompletions) != 0 || state.Retry[issue.ID].CompletionDeferred {
					t.Fatal("settled Finish did not resume the original quota completion")
				}
			}
			if test.missingPublisher {
				_, claimed := state.Claimed[issue.ID]
				if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalAbandoned || len(state.Retry) != 0 || claimed || len(state.Running) != 0 || len(tick.updates) != 0 {
					t.Fatalf("unexpected state after completion: retry=%+v blocked=%+v", state.Retry, state.Blocked)
				}
				return
			}
			if len(attempts.completions) != 1 || attempts.completions[0].TerminalState != store.WorkAttemptTerminalCapacity {
				t.Fatalf("completions = %#v", attempts.completions)
			}
			completion := attempts.completions[0]
			attempt := store.WorkAttempt{ID: 42, IssueID: issue.ID, Identifier: issue.Identifier, Lane: "Merging", AttemptNumber: 4, Status: store.WorkAttemptStatusTerminal, TerminalState: completion.TerminalState, ErrorClass: completion.ErrorClass, WorkerMetadataJSON: completion.WorkerMetadataJSON, CompletedAt: now}
			wait, ok := githubRESTWaitMetadataFromAttempt(attempt)
			if !ok || wait.Reserve != 0 || wait.NativeLanding == nil || !reflect.DeepEqual(*wait.NativeLanding, *landing) || wait.RateLimitKind == "" {
				t.Fatalf("wait = %#v, valid %t", wait, ok)
			}
			if test.reset != !wait.ResetAt.IsZero() || test.retryAfter != "" && wait.RetryAfter != 120*time.Second {
				t.Fatalf("response evidence = %#v", wait)
			}
			retry, ok := state.Retry[issue.ID]
			if test.remaining != "" && !retry.DueAt.Before(reset) {
				t.Fatal("secondary wait used healthy primary reset")
			}
			if !ok || retry.Attempt != 4 || retry.Issue.State != "Merging" || len(tick.updates) != 0 || len(tick.comments) != 0 || len(state.Blocked) != 0 || len(state.Completed) != 0 {
				t.Fatalf("quota completion changed item: retry %#v state %#v", retry, state.Blocked)
			}
			// ReleaseClaim settles deferred native Finish and frees the durable
			// lease; a local retry cannot stand in for that completion.
			_, claimed := state.Claimed[issue.ID]
			wantReleases := 1
			if test.finishUnavailable {
				wantReleases++
			}
			if scheduling.releases != wantReleases || claimed {
				t.Fatalf("unexpected state after completion: retry=%+v blocked=%+v", state.Retry, state.Blocked)
			}
			if orch.adaptivePollInterval(&state, now) > cfg.PollInterval {
				t.Fatal("landing quota lengthened native polling")
			}
			if _, signaled := orch.currentGitHubLookupSignal(&state, now); signaled {
				t.Fatal("landing quota paused native tracker reads")
			}
			if state.RateLimits.RESTUsage == nil || !state.RateLimits.RESTUsage.RateLimited || state.RateLimits.RESTUsage.TotalRequests != 1 {
				t.Fatalf("REST metrics = %#v", state.RateLimits)
			}
			restarted := newState(cfg)
			orch.recoverGitHubRESTCapacityWaits(t.Context(), &restarted, []store.WorkAttempt{attempt}, now.Add(time.Second))
			if restored := restarted.Retry[issue.ID]; restored.Attempt != 4 || restored.Issue.State != "Merging" || !restored.DueAt.Equal(retry.DueAt) {
				t.Fatalf("restart lost wait: %#v", restored)
			}
			restarted.RateLimits.GitHubRESTBudgets = append(restarted.RateLimits.GitHubRESTBudgets, telemetry.RESTBudget{
				Consumer: telemetry.RESTConsumerWorker, CredentialIdentity: wait.CredentialIdentity, EndpointFamily: "worker credential", Resource: "core", Remaining: 5000, Limit: 5000, MinRemainingReserve: 1000, ResetAt: &reset, ObservedAt: timePointer(now.Add(time.Second)),
			})
			orch.syncGitHubRESTCapacityOutage(&restarted, now.Add(time.Second))
			if _, active := activeGitHubRESTCapacityOutage(&restarted, now.Add(time.Second)); !active {
				t.Fatal("restart lost outage")
			}
			coding := completionTransitionIssue("In Progress", "")
			coding.ID = "coding"
			if !orch.dispatchPlanner().dispatchableIssueDecision(coding, &restarted, false, now.Add(time.Second), "").dispatchable {
				t.Fatal("quota outage blocked native coding dispatch")
			}
			if _, allowed, reason := orch.dispatchPlanner().retryAction(&restarted, coding, Retry{Issue: coding, DueAt: now}, now.Add(time.Second)); !allowed {
				t.Fatalf("quota outage blocked native coding retry: %s", reason)
			}
			if orch.handleGitHubRESTCapacityCompletion(t.Context(), &restarted, runpkg.Completion{CompletedAt: now.Add(time.Second)}, Running{Issue: coding}) {
				t.Fatal("quota outage absorbed successful coding completion")
			}
			if _, allowed, reason := orch.dispatchPlanner().retryAction(&restarted, issue, restarted.Retry[issue.ID], now.Add(time.Second)); allowed || reason != dispatchSkipGitHubRESTCapacity {
				t.Fatalf("landing did not retain wait: %t %s", allowed, reason)
			}
			if _, allowed, reason := orch.dispatchPlanner().retryAction(&restarted, issue, restarted.Retry[issue.ID], retry.DueAt); !allowed {
				t.Fatalf("landing retry did not resume: %s", reason)
			}
			freshAt := retry.DueAt.Add(time.Second)
			landed := *landing
			landed.Landed, landed.MergeSHA, landed.BaseRef = true, strings.Repeat("d", 40), "main"
			freshUsage := connector.RESTRateLimitUsage{HasRateLimit: true, Budgets: []connector.RESTRateLimitBudget{{CredentialIdentity: wait.CredentialIdentity, EndpointFamily: "pull requests", RateLimit: connector.RESTRateLimit{Remaining: 4999, Limit: 5000, UpdatedAt: freshAt}}}}
			tick.stateIssues[0].State = "Done"
			restarted.Running[issue.ID] = Running{Issue: issue, Attempt: 4, WorkAttemptID: 43, Mode: runpkg.RunModeMerge, StartedAt: retry.DueAt}
			restarted.Claimed[issue.ID] = Claimed{Issue: issue}
			orch.handleRunResult(t.Context(), &restarted, runpkg.Completion{IssueID: issue.ID, CompletedAt: freshAt, Request: runpkg.RunRequest{Mode: runpkg.RunModeMerge}, Result: runpkg.RunResult{FinalState: runpkg.FinalStateCompleted, NativeLanding: &landed, GitHubRESTUsage: &freshUsage}})
			if done := restarted.Completed[issue.ID]; done.Issue.State != "Done" || len(attempts.completions) != 2 || attempts.completions[1].TerminalState != store.WorkAttemptTerminalSuccess {
				t.Fatalf("retry completion = %#v / %#v", done, attempts.completions)
			}
			if _, _, exists := githubRESTCapacityOutage(restarted.BackendOutages); exists {
				t.Fatal("fresh same-credential landing retained outage")
			}
			if bytes, err := json.Marshal(wait); err != nil || !strings.Contains(string(bytes), head) {
				t.Fatalf("durable exact head = %s, %v", bytes, err)
			}
		})
	}
}

type nativeLandingReasonConnector struct {
	*nativeWorkflowConnector
	reasonDetail string
}

func (c *nativeLandingReasonConnector) UpdateIssueState(ctx context.Context, id, state string) error {
	c.reasonDetail = connector.LaneTransitionReasonDetail(ctx)
	return c.nativeWorkflowConnector.UpdateIssueState(ctx, id, state)
}

type restRecoveryHTTPClient func(*http.Request) (*http.Response, error)

func (f restRecoveryHTTPClient) Do(r *http.Request) (*http.Response, error) { return f(r) }

func TestNativeLandingConflictContinuesHeldAttempt(t *testing.T) {
	cfg := normalizeConfig(Config{ActiveStates: []string{"In Progress", "Merging"}, TerminalStates: []string{"Done"}})
	issue := completionTransitionIssue("Merging", "")
	tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
	native := &nativeWorkflowConnector{autoPromoteTickConnector: tick, states: []connector.WorkflowState{
		{Name: "Merging", Dispatchable: true, Transitions: []string{"Done"}},
		{Name: "Done", Terminal: true},
	}}
	supervisor, err := runpkg.NewSupervisor(FakeRunner{}, runpkg.SupervisorConfig{})
	if err != nil {
		t.Fatal(err)
	}
	releases := 0
	scheduling := &nativeCompletionScheduling{hubSchedulingSource: &hubSchedulingSource{}, release: func() { releases++ }}
	orch := &Orchestrator{cfg: cfg, connector: native, scheduling: scheduling, supervisor: supervisor, runResults: make(chan runpkg.Completion, 1), modelPermitRequests: make(chan modelPermitRequest)}
	state := newState(cfg)
	now := time.Now()
	running := Running{Issue: issue, Mode: runpkg.RunModeMerge, Attempt: 1, WorkAttemptID: 42, Generation: 7, CompletionOwnershipReleased: true, StartedAt: now}
	state.Running[issue.ID] = running
	state.Claimed[issue.ID] = Claimed{Issue: issue, ClaimedAt: now}
	lease := tracker.NativeLease{ID: "lease_example", WorkItemID: tracker.NativeWorkItemID(issue.ID), FencingToken: 4}
	execution := &nativeLandingReworkExecution{nativeLandingJourneyExecution: nativeLandingJourneyExecution{recovery: tracker.NativeRecovery{Lease: lease}}}
	event := runpkg.Completion{IssueID: issue.ID, CompletedAt: now, Request: runpkg.RunRequest{
		Mode: runpkg.RunModeMerge, Issue: issue, Execution: execution, RetainItemWorkspace: true, DeferExecutionFinish: true,
	}, Result: runpkg.RunResult{NativeLanding: &runpkg.NativeLanding{
		ChangeID: "change_example", VersionID: "version_example", HeadSHA: strings.Repeat("c", 40),
		Path: "merge_resolution_pending", RefusalKind: workspace.LandRefusalConflict, ConflictFiles: []string{"main.go"},
	}}}

	observedCompletion := running
	observedCompletion.CompletionLane = "Blocked"
	if orch.completeNativeLandingRun(t.Context(), &state, event, observedCompletion) || state.Running[issue.ID].done != nil || releases != 0 {
		t.Fatal("conflict redispatched work after an external lane transition")
	}
	if !orch.completeNativeLandingRun(t.Context(), &state, event, running) {
		t.Fatal("landing completion did not handle the conflict")
	}
	next := state.Running[issue.ID]
	if next.done == nil || releases != 0 || len(state.Retry) != 0 || len(tick.updates) != 0 {
		t.Fatalf("conflict did not continue held work: dispatched=%t releases=%d retries=%d lane writes=%d", next.done != nil, releases, len(state.Retry), len(tick.updates))
	}
	defer next.cancel()
	completion := <-orch.runResults
	<-next.done
	request := completion.Request
	if request.Execution != execution || request.Execution.Recovery().Lease != lease || request.Attempt != running.Attempt || request.WorkAttemptID != running.WorkAttemptID || request.Generation != running.Generation || request.Mode != runpkg.RunModeImplement || !request.DeferExecutionFinish || !request.RetainItemWorkspace || request.AcquireModelPermit == nil || !next.ModelPermitExempt {
		t.Fatalf("conflict continued with the wrong execution or workspace: mode=%s retained=%t attempt=%d generation=%d", request.Mode, request.RetainItemWorkspace, request.Attempt, request.Generation)
	}
	landing := event.Result.NativeLanding
	expected := tracker.NativeChangeReference{ChangeID: landing.ChangeID, VersionID: landing.VersionID, HeadSHA: landing.HeadSHA}
	if request.NativeLandingRework == nil || *request.NativeLandingRework != expected {
		t.Fatalf("rework lost the conflicted source: %+v", request.NativeLandingRework)
	}
}

type nativeLandingReworkExecution struct {
	nativeLandingJourneyExecution
}

func (*nativeLandingReworkExecution) PrepareReview(context.Context, tracker.NativeChangeReference) error {
	return nil
}

func (*nativeLandingReworkExecution) PrepareSourceIteration(context.Context, tracker.NativeChangeReference) error {
	return nil
}

func (*nativeLandingReworkExecution) SourceReview(context.Context) (runpkg.NativeChange, error) {
	return runpkg.NativeChange{}, nil
}

func TestNativeLandingPendingMergeResolution(t *testing.T) {
	t.Parallel()
	head := strings.Repeat("c", 40)
	base := strings.Repeat("b", 40)
	workflow := []connector.WorkflowState{
		{Name: "Rework", Dispatchable: true, Transitions: []string{"Merging"}},
		{Name: "Merging", Dispatchable: true, Transitions: []string{"Rework", "Done"}},
		{Name: "Done", Terminal: true},
	}
	for _, test := range []struct {
		name           string
		retain         bool
		deferFinish    bool
		withSupervisor bool
		reworkExec     bool
		wantInPlace    bool
	}{
		{name: "retained execution and workspace start in-place repair", retain: true, deferFinish: true, withSupervisor: true, reworkExec: true, wantInPlace: true},
		{name: "fresh merging run without retained execution enters rework", retain: false, deferFinish: false, withSupervisor: true, reworkExec: false, wantInPlace: false},
		{name: "failed in-place handoff falls back to rework", retain: true, deferFinish: true, withSupervisor: true, reworkExec: false, wantInPlace: false},
		{name: "missing supervisor falls back to rework", retain: true, deferFinish: true, withSupervisor: false, reworkExec: true, wantInPlace: false},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			cfg := normalizeConfig(Config{
				ActiveStates:          []string{"Rework", "Merging"},
				TerminalStates:        []string{"Done"},
				FailureRetryBaseDelay: time.Minute,
				MaxRetryBackoff:       5 * time.Minute,
			})
			issue := completionTransitionIssue("Merging", "")
			issue.NativeLandingHeadSHA = head
			tick := &autoPromoteTickConnector{stateIssues: []connector.Issue{issue}}
			native := &nativeLandingReasonConnector{nativeWorkflowConnector: &nativeWorkflowConnector{autoPromoteTickConnector: tick, states: workflow}}
			var supervisor *runpkg.Supervisor
			if test.withSupervisor {
				var err error
				supervisor, err = runpkg.NewSupervisor(FakeRunner{}, runpkg.SupervisorConfig{})
				if err != nil {
					t.Fatal(err)
				}
			}
			releases := 0
			scheduling := &nativeCompletionScheduling{hubSchedulingSource: &hubSchedulingSource{}, release: func() { releases++ }}
			attempts := &recordingWorkAttemptStore{}
			orch := &Orchestrator{
				cfg:                 cfg,
				connector:           native,
				scheduling:          scheduling,
				workAttempts:        attempts,
				supervisor:          supervisor,
				runResults:          make(chan runpkg.Completion, 1),
				modelPermitRequests: make(chan modelPermitRequest),
			}
			state := newState(cfg)
			now := time.Date(2026, time.April, 20, 12, 0, 0, 0, time.UTC)
			running := Running{
				Issue:                       issue,
				Mode:                        runpkg.RunModeMerge,
				Attempt:                     1,
				WorkAttemptID:               42,
				Generation:                  7,
				CompletionOwnershipReleased: true,
				StartedAt:                   now.Add(-time.Minute),
			}
			state.Running[issue.ID] = running
			state.Claimed[issue.ID] = Claimed{Issue: issue, ClaimedAt: now.Add(-time.Minute)}
			lease := tracker.NativeLease{ID: "lease_example", WorkItemID: tracker.NativeWorkItemID(issue.ID), FencingToken: 4}
			var exec runpkg.Execution
			if test.reworkExec {
				exec = &nativeLandingReworkExecution{nativeLandingJourneyExecution: nativeLandingJourneyExecution{recovery: tracker.NativeRecovery{Lease: lease}}}
			} else if test.retain {
				exec = &nativeLandingJourneyExecution{recovery: tracker.NativeRecovery{Lease: lease}}
			}
			landing := &runpkg.NativeLanding{
				ChangeID:      "change_example",
				VersionID:     "version_example",
				HeadSHA:       head,
				BaseSHA:       base,
				Path:          "merge_resolution_pending",
				RefusalKind:   workspace.LandRefusalConflict,
				Refusal:       "rebasing the reviewed head conflicts",
				ConflictFiles: []string{"internal/app/main.go", "internal/app/handler.go"},
			}
			event := runpkg.Completion{
				IssueID:     issue.ID,
				CompletedAt: now,
				Request: runpkg.RunRequest{
					Mode:                 runpkg.RunModeMerge,
					Issue:                issue,
					Execution:            exec,
					RetainItemWorkspace:  test.retain,
					DeferExecutionFinish: test.deferFinish,
				},
				Result: runpkg.RunResult{NativeLanding: landing},
			}

			if !orch.completeNativeLandingRun(t.Context(), &state, event, running) {
				t.Fatal("completeNativeLandingRun did not handle merge_resolution_pending")
			}
			if test.wantInPlace {
				next := state.Running[issue.ID]
				if next.done == nil || releases != 0 || len(state.Retry) != 0 || len(tick.updates) != 0 {
					t.Fatalf("expected in-place repair, got dispatched=%t releases=%d retries=%d updates=%d", next.done != nil, releases, len(state.Retry), len(tick.updates))
				}
				defer next.cancel()
				completion := <-orch.runResults
				<-next.done
				expected := tracker.NativeChangeReference{ChangeID: landing.ChangeID, VersionID: landing.VersionID, HeadSHA: landing.HeadSHA}
				if completion.Request.Mode != runpkg.RunModeImplement || completion.Request.NativeLandingRework == nil || *completion.Request.NativeLandingRework != expected {
					t.Fatalf("in-place repair lost source identity: mode=%s rework=%+v", completion.Request.Mode, completion.Request.NativeLandingRework)
				}
				return
			}
			if len(tick.updates) != 1 || tick.updates[0].state != "Rework" {
				t.Fatalf("lane updates = %+v, want one transition to Rework", tick.updates)
			}
			if releases != 1 || len(state.Claimed) != 0 {
				t.Fatalf("claim was not released: releases=%d claimed=%d", releases, len(state.Claimed))
			}
			retry, ok := state.Retry[issue.ID]
			if !ok || retry.Issue.State != "Rework" || retry.Issue.NativeLandingHeadSHA != "" {
				t.Fatalf("retry did not move to Rework without stale landing head: ok=%t retry=%+v", ok, retry)
			}
			if mode := orch.dispatchMode(t.Context(), &state, retry.Issue); mode != runpkg.RunModeImplement {
				t.Fatalf("dispatchMode = %s, want %s", mode, runpkg.RunModeImplement)
			}
			for _, want := range []string{"internal/app/main.go", "internal/app/handler.go", shortCommit(base)} {
				if !strings.Contains(native.reasonDetail, want) {
					t.Fatalf("reason_detail %q missing %q", native.reasonDetail, want)
				}
			}
			if len(tick.comments) != 1 {
				t.Fatalf("comments = %+v, want 1", tick.comments)
			}
			for _, want := range []string{landing.ChangeID, landing.VersionID, shortCommit(head), shortCommit(base), "internal/app/main.go", "internal/app/handler.go"} {
				if !strings.Contains(tick.comments[0].body, want) {
					t.Fatalf("comment %q missing %q", tick.comments[0].body, want)
				}
			}
			if len(attempts.completions) != 1 {
				t.Fatalf("attempt completions = %d, want 1", len(attempts.completions))
			}
			var metadata map[string]any
			if err := json.Unmarshal([]byte(attempts.completions[0].WorkerMetadataJSON), &metadata); err != nil {
				t.Fatal(err)
			}
			if metadata["native_change_id"] != landing.ChangeID || metadata["native_version_id"] != landing.VersionID || metadata["native_head_sha"] != head || metadata["native_base_sha"] != base || metadata["native_landing_refusal"] != workspace.LandRefusalConflict {
				t.Fatalf("attempt metadata lost landing context: %#v", metadata)
			}
			if !reflect.DeepEqual(metadata["native_conflict_files"], []any{"internal/app/main.go", "internal/app/handler.go"}) {
				t.Fatalf("attempt metadata lost conflict files: %#v", metadata["native_conflict_files"])
			}
		})
	}
}
