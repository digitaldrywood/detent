package executionapi

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/gate"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubcontent"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workflowmetrics"
)

type RuntimeDeps struct {
	Repository           tenantstore.Repository
	Now                  func() time.Time
	HTTPError            func(echo.Context, error, ...any) error
	AuthorizeAccess      func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error
	DetailContext        func(ctx context.Context) context.Context
	RequestDetails       func(ctx context.Context) context.Context
	DetailsFor           func(ctx context.Context) attachment.DetailStore
	HydrateAttempt       func(ctx context.Context, snapshot hubrecords.TenantAttemptSnapshot, now time.Time) (tracker.NativeAttempt, error)
	HydrateChange        func(ctx context.Context, scope hubscope.NativeScope, item tracker.NativeWorkItemID, changeRecord eventstore.Change, versionRecord *eventstore.Version, policyRows hubrecords.CurrentChangePolicyRows, now time.Time) (tracker.ChangeDetail, error)
	HydrateWorkItem      func(ctx context.Context, row corestore.WorkItem, version eventstore.CollaborationVersion) (tracker.NativeIssue, error)
	HydrateRelationships func(ctx context.Context, scope hubscope.NativeScope, issue *tracker.NativeIssue) error
	ReadAdmission        func(ctx context.Context, scope hubscope.NativeScope, issue tracker.NativeIssue, evidence *tracker.NativeRuntimeEvidence, supplied []tracker.NativeAdmissionContext) error
	ReadSourceRecovery   func(ctx context.Context, scope hubscope.NativeScope, item string, evidence *tracker.NativeRuntimeEvidence) error
	ReadWorkItem         func(ctx context.Context, scope hubscope.NativeScope, id string) (corestore.WorkItem, eventstore.CollaborationVersion, error)
	AttachChange         func(result *tracker.NativeRuntimeEvidence, detail tracker.ChangeDetail)
	Explain              func(evidence tracker.NativeRuntimeEvidence, failure *explain.FailureSignature) (explain.IssueExplanation, error)
	ArchiveJSON          func(c echo.Context, status int, value any) error
	ReadOperatorEvidence func(context.Context, hubscope.NativeScope, tracker.NativeIssue, bool) (tracker.NativeRuntimeEvidence, error)
}

func ValidateNativeRuntime(nativeRejection func(error, string, string) error, validateNativeGitHubScope func(*tracker.NativeGitHubScope) error, r *tracker.NativeRuntimeObservation) error {
	if r == nil {
		return nil
	}
	if launch := r.WorkerLaunch; launch != nil {
		digest, err := hex.DecodeString(launch.ExecutionSHA256)
		if err != nil || len(digest) != 32 || !hubapi.ValidCommitID(launch.ExecutionCommit) ||
			len(launch.ExecutionVersion) == 0 || len(launch.ExecutionVersion) > 128 || len(launch.ControlVersion) == 0 || len(launch.ControlVersion) > 128 ||
			len(launch.PolicyID) == 0 || len(launch.PolicyID) > 128 || len(launch.PolicyRevision) > 256 ||
			launch.PID <= 0 || launch.GroupID < 0 || launch.Protocol <= 0 || launch.SelectedAt.IsZero() || launch.ProcessStart.IsZero() || len(launch.ScratchRoot) > 4096 || strings.ContainsRune(launch.ScratchRoot, 0) {
			return nativeRejection(hubapi.NativePublicInvalid("Invalid execution worker launch identity"), "runtime_validation", "data.runtime.worker_launch")
		}
	}
	r.Pipeline, r.PipelineDropped = sanitizeRuntimePipeline(r.Pipeline, r.PipelineDropped)
	if g := r.Validation; g != nil {
		commandInvalid := (strings.TrimSpace(g.Command) == "") || (len(g.Command) > 4096)
		failedOutputTooLarge := (g.ExitCode != 0) && (len(g.Output) > tracker.NativeFinalizationTextLimit)
		successfulOutputTooLarge := (g.ExitCode == 0) && (len(g.Output) > 64*1024)
		durationInvalid := g.DurationNS <= 0
		exitCodeInvalid := (g.ExitCode < 0) || (g.ExitCode > 255)
		failedStageInvalid := (g.ExitCode != 0) && (g.Stage != gate.StageSourceFinalization)
		stageInvalid := (g.Stage != "") && (g.Stage != gate.StageSourceFinalization)
		headInvalid := (!hubapi.ValidCommitID(g.HeadSHA)) || (!hubapi.ValidCommitID(g.TreeSHA))
		evidenceInvalid := !g.Evidence.Valid() || !g.ValidPipeline("finalization")
		if (commandInvalid) || (failedOutputTooLarge || successfulOutputTooLarge) || (durationInvalid) || (exitCodeInvalid) || (failedStageInvalid || stageInvalid) || (headInvalid) || (evidenceInvalid) {
			return nativeRejection(hubapi.NativePublicInvalid("Invalid source validation evidence"), "runtime_validation", "data.runtime.validation")
		}
	}
	if r.Validation != nil && r.Validation.Pipeline != nil {
		r.Validation.Pipeline.Timings = gate.PublicPipeline(r.Validation.Pipeline.Timings)
	}
	if r.Completion != nil && (r.Completion.ObservedAt.IsZero() || r.Phase != "completed") {
		return nativeRejection(hubapi.NativePublicInvalid("Host completion observations require a completed phase and observation time"), "runtime_validation", "data.runtime.completion")
	}
	if r.Completion != nil {
		r.Completion.Source = "host_native_completion"
		r.Completion.Coverage = "recorded_host_completion_branch_only; independent_of_provider_disposition_and_claim_release"
	}
	if !validNativeRuntimePhase(r.Phase) || r.LocalAttemptID < 0 || len(r.Phases) > 128 || r.PhasesDropped < 0 {
		return nativeRejection(hubapi.NativePublicInvalid("Runtime observations require bounded phase and attempt identity"), "runtime_validation", "data.runtime")
	}
	for i, p := range r.Phases {
		failureReason := ""
		switch {
		case !validNativeRuntimePhase(p.Name):
			failureReason = "invalid_name"
		case p.StartedAt.IsZero():
			failureReason = "missing_start"
		case !p.FinishedAt.IsZero() && p.FinishedAt.Before(p.StartedAt):
			failureReason = "finish_before_start"
		}
		if failureReason != "" {
			err := nativeRejection(hubapi.NativePublicInvalid("Invalid runtime phase interval"), "runtime_validation", "data.runtime.phases")
			var failure *hubapi.NativeError
			if errors.As(err, &failure) {
				failure.LogAttributes = append(failure.LogAttributes, "phase_index", i, "phase_failure", failureReason)
			}
			return err
		}
	}
	r.Identity = sanitizeRuntimeIdentity(r.Identity)
	r.Activity = sanitizeRuntimeActivity(r.Activity, r.LocalAttemptID, r.Generation)
	if l := r.Landing; l != nil {
		if len(l.ConflictFiles) > 1024 {
			return nativeRejection(hubapi.NativePublicInvalid("Too many landing conflict files"), "runtime_validation", "data.runtime.landing")
		}
		for _, path := range l.ConflictFiles {
			if len(path) == 0 || len(path) > 4096 || strings.ContainsRune(path, 0) {
				return nativeRejection(hubapi.NativePublicInvalid("Invalid landing conflict file"), "runtime_validation", "data.runtime.landing")
			}
		}
		l.Pipeline, l.PipelineDropped = sanitizeRuntimePipeline(l.Pipeline, l.PipelineDropped)
		if l.Path != "" && !slices.Contains([]string{"clean_push", "batch_member", "rebase_short_validation", "rebase_push", "merge_resolution_pending", "merge_resolution", "merge_resolution_failed"}, l.Path) || len(l.Packages) > 1024 {
			return nativeRejection(hubapi.NativePublicInvalid("Invalid landing validation scope"), "runtime_validation", "data.runtime.landing")
		}
		if l.Refusal != "" && l.Refusal != l.RefusalKind || l.FromState != "" || l.TargetState != "" {
			return nativeRejection(hubapi.NativePublicInvalid("Landing state observations belong to the workflow owner"), "runtime_validation", "data.runtime.landing")
		}
		l.Refusal = l.RefusalKind
		if ci := l.CI; ci != nil {
			if ci.HeadSHA != l.HeadSHA || !hubapi.ValidCommitID(ci.HeadSHA) || ci.PullRequest <= 0 || !slices.Contains([]string{"pending", "failure", "success"}, ci.State) || len(ci.RequiredChecks) > 256 || len(ci.PendingChecks) > 256 || len(ci.MissingChecks) > 256 || len(ci.FailedChecks) > 256 || len(ci.TriggerLabel) > 256 || l.Landed && ci.State != "success" {
				return nativeRejection(hubapi.NativePublicInvalid("Invalid landing CI evidence"), "runtime_validation", "data.runtime.landing")
			}
		}
		if g := l.Gate; g != nil {
			if strings.TrimSpace(g.Command) == "" || len(g.Command) > 4096 || len(g.Output) > 64*1024 || g.DurationNS < 0 || g.ExitCode < -1 || !hubapi.ValidCommitID(g.HeadSHA) || !hubapi.ValidCommitID(g.TreeSHA) || !g.Evidence.Valid() || !g.ValidPipeline("landing_validation") || l.Landed && g.ExitCode != 0 || l.GateFailed && g.ExitCode == 0 {
				return nativeRejection(hubapi.NativePublicInvalid("Invalid landing gate evidence"), "runtime_validation", "data.runtime.landing")
			}
		}
		if l.ChangeID != "" && !hubapi.ValidID(l.ChangeID, "change") || l.VersionID != "" && (l.ChangeID == "" || !hubapi.ValidID(l.VersionID, "version")) || l.HeadSHA != "" && !hubapi.ValidCommitID(l.HeadSHA) {
			return nativeRejection(hubapi.NativePublicInvalid("Invalid landing identity"), "runtime_validation", "data.runtime.landing")
		}
		if l.Gate != nil && l.Gate.Pipeline != nil {
			l.Gate.Pipeline.Timings = gate.PublicPipeline(l.Gate.Pipeline.Timings)
		}
		waitingCI := (l.Waiting || l.CI != nil && l.CI.State == "pending") && !l.GateFailed && l.RefusalKind == ""
		if l.Landed {
			if !hubapi.ValidID(l.ChangeID, "change") || !hubapi.ValidID(l.VersionID, "version") || !hubapi.ValidCommitID(l.HeadSHA) || l.RefusalKind != "" || l.GateFailed || l.Waiting || !hubapi.ValidCommitID(l.MergeSHA) || !slices.Contains([]string{"squash", "merge", "rebase"}, l.Method) || !ValidExecutionName(l.BaseRef) {
				return nativeRejection(hubapi.NativePublicInvalid("Invalid landing receipt"), "runtime_validation", "data.runtime.landing")
			}
		} else if l.MergeSHA != "" || !waitingCI && (!l.GateFailed || l.RefusalKind != "") && !slices.Contains([]string{"head_moved", "missing_head", "conflict", "nothing_to_land", "base_protected", "base_moved", "checks_pending", "checks_failed", "hook_declined", "security_audit_findings"}, l.RefusalKind) {
			return nativeRejection(hubapi.NativePublicInvalid("Invalid landing refusal"), "runtime_validation", "data.runtime.landing")
		}
	}
	r.REST = sanitizeRuntimeREST(r.REST)
	if r.GitHub != nil && validateNativeGitHubScope != nil {
		if err := validateNativeGitHubScope(r.GitHub); err != nil {
			r.GitHub = nil
		}
	}
	return nil
}

func (d RuntimeDeps) GetNativeExplanation(c echo.Context) error {
	ctx := context.WithValue(c.Request().Context(), hubcontent.ExplanationReadKey{}, true)
	c.SetRequest(c.Request().WithContext(ctx))
	if len(c.QueryParams()) != 0 {
		return d.HTTPError(c, hubapi.NativePublicInvalid("Unsupported explanation selector"))
	}
	evidence, err := d.ReadNativeRuntime(ctx, hubscope.NativeRequestScope(c), c.Param("item"), "")
	if err != nil {
		return d.HTTPError(c, err)
	}
	result, err := d.Explain(evidence, nil)
	if err != nil {
		return d.HTTPError(c, err)
	}
	return c.JSON(http.StatusOK, result)
}

func (d RuntimeDeps) GetNativeRuntime(c echo.Context) error {
	for key, values := range c.QueryParams() {
		if key != "native_attempt_id" && key != "attempt_id" && key != "admission" && key != "evidence_after" || len(values) != 1 {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Unsupported runtime selector"))
		}
	}
	selector := c.QueryParam("native_attempt_id")
	if c.QueryParam("attempt_id") != "" {
		if selector != "" {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Select one attempt identity"))
		}
		selector = c.QueryParam("attempt_id")
	}
	if c.QueryParams().Has("evidence_after") {
		after := c.QueryParam("evidence_after")
		if after != "" && after != "start" && !hubapi.ValidID(after, "att") || !hubapi.ValidID(selector, "attempt") || c.QueryParams().Has("admission") {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Invalid attempt evidence cursor"))
		}
		ctx := d.RequestDetails(d.DetailContext(c.Request().Context()))
		evidence, _, _, err := d.ReadSelectedNativeRuntimeTenant(ctx, hubscope.NativeRequestScope(c), c.Param("item"), RuntimeAttemptSelector{AttemptID: selector, EvidenceAfter: after, FirstEvidencePage: after == ""})
		if err != nil {
			return d.HTTPError(c, err)
		}
		return d.ArchiveJSON(c, http.StatusOK, evidence)
	}
	var admission []tracker.NativeAdmissionContext
	if raw := c.QueryParam("admission"); raw != "" {
		var current tracker.NativeAdmissionContext
		if len(raw) > 8192 {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Admission context exceeds its bound"))
		}
		decoder := json.NewDecoder(strings.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&current); err != nil {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Invalid admission context"))
		}
		if err := decoder.Decode(new(any)); err != io.EOF {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Invalid admission context"))
		}
		if err := ValidateNativeAdmissionContext(current); err != nil {
			return d.HTTPError(c, err)
		}
		if hubscope.NativeRequestScope(c).Credential.Runner.RunnerID == "" {
			return d.HTTPError(c, hubapi.NativePublicInvalid("Admission context requires the current registered runner"))
		}
		admission = append(admission, current)
	}
	result, err := d.ReadNativeRuntime(c.Request().Context(), hubscope.NativeRequestScope(c), c.Param("item"), selector, admission...)
	if err != nil {
		return d.HTTPError(c, err)
	}
	return d.ArchiveJSON(c, http.StatusOK, result)
}

func (d RuntimeDeps) ReadNativeRuntime(ctx context.Context, scope hubscope.NativeScope, item, attemptID string, admission ...tracker.NativeAdmissionContext) (tracker.NativeRuntimeEvidence, error) {
	ctx = d.RequestDetails(d.DetailContext(ctx))
	return d.ReadNativeRuntimeTenant(ctx, scope, item, attemptID, admission...)
}

func sanitizeRuntimePipeline(timings []gate.PipelineTiming, dropped int) ([]gate.PipelineTiming, int) {
	if dropped < 0 {
		dropped = 0
	}
	if len(timings) == 0 {
		return nil, dropped
	}
	out := make([]gate.PipelineTiming, 0, min(len(timings), 1024))
	for _, timing := range timings {
		if !timing.Valid() || len(out) >= 1024 {
			dropped++
			continue
		}
		out = append(out, timing.Public())
	}
	if len(out) == 0 {
		return nil, dropped
	}
	return out, dropped
}

func sanitizeRuntimeActivity(activity *workflowmetrics.ActivityProfile, localAttemptID int64, generation uint64) *workflowmetrics.ActivityProfile {
	if activity == nil {
		return nil
	}
	if activity.Schema != 1 || activity.AttemptID != localAttemptID || activity.Generation != generation {
		return nil
	}
	copyProfile := *activity
	if len(copyProfile.Spans) > 1024 {
		dropped := len(copyProfile.Spans) - 1024
		copyProfile.ProjectionOmitted += uint64(dropped)
		copyProfile.Spans = copyProfile.Spans[dropped:]
	}
	if len(copyProfile.Sources) > 64 {
		copyProfile.Sources = copyProfile.Sources[:64]
	}
	profile := workflowmetrics.PublicActivityProfile(copyProfile)
	return &profile
}

func sanitizeRuntimeREST(rest *tracker.NativeRESTEvidence) *tracker.NativeRESTEvidence {
	if rest == nil {
		return nil
	}
	copyREST := *rest
	if copyREST.Requests < 0 {
		copyREST.Requests = 0
	}
	if copyREST.WindowsDropped < 0 {
		copyREST.WindowsDropped = 0
	}
	if copyREST.DivergencesDropped < 0 {
		copyREST.DivergencesDropped = 0
	}
	copyREST.Source = "ordinary_response_headers"
	copyREST.Coverage = "selected_client_only; subprocesses_other_clients_hosts_and_account_consumer_attribution_unavailable"
	windows := make([]tracker.NativeRESTWindow, 0, min(len(rest.Windows), 64))
	for _, w := range rest.Windows {
		if !validNativeRESTCredential(w.CredentialIdentity) ||
			!slices.Contains([]string{"core", "search", "graphql", "integration_manifest", "unknown", ""}, w.Resource) ||
			!slices.Contains([]string{"search", "label issues", "repository issues", "issue comments", "issue field values", "issue dependencies", "issue reads", "pull requests", "reviews", "mutations", "workflow runs", "check run annotations", "check runs", "commit statuses", "other"}, w.EndpointFamily) ||
			w.Requests < 0 ||
			len(windows) >= 64 {
			copyREST.WindowsDropped++
			continue
		}
		w.BudgetScope = "native_landing"
		windows = append(windows, w)
	}
	if len(windows) == 0 {
		windows = nil
	}
	copyREST.Windows = windows
	divergences := make([]tracker.NativeRESTDivergence, 0, min(len(rest.Divergences), 64))
	for _, d := range rest.Divergences {
		if !validNativeRESTCredential(d.CredentialIdentity) ||
			!slices.Contains([]string{"core", "search", "graphql", "integration_manifest", "unknown", ""}, d.Resource) ||
			!slices.Contains([]string{"expected_shared_credential", "unattributed"}, d.Attribution) ||
			d.ObservedRequests < 0 || d.DetentRequests < 0 || d.AttributedRequests < 0 || d.UnattributedRequests < 0 ||
			len(divergences) >= 64 {
			copyREST.DivergencesDropped++
			continue
		}
		divergences = append(divergences, d)
	}
	if len(divergences) == 0 {
		divergences = nil
	}
	copyREST.Divergences = divergences
	if copyREST.Requests == 0 && len(copyREST.Windows) == 0 && len(copyREST.Divergences) == 0 && copyREST.WindowsDropped == 0 && copyREST.DivergencesDropped == 0 {
		return nil
	}
	return &copyREST
}

func sanitizeRuntimeIdentity(identity agentidentity.Identity) agentidentity.Identity {
	identity = identity.Normalize()
	identity.Route = ""
	identity.Selection = agentidentity.Selection{}
	for _, field := range []*string{
		&identity.BackendID,
		&identity.BackendKind,
		&identity.Role,
	} {
		if *field != "" && !ValidExecutionName(*field) {
			*field = ""
		}
	}
	for _, field := range []*agentidentity.Value{
		&identity.Provider,
		&identity.RequestedModel,
		&identity.ResolvedModel,
		&identity.ReasoningEffort,
		&identity.ServiceTier,
	} {
		if field.Value != "" && !ValidExecutionName(field.Value) {
			*field = agentidentity.Value{}
		}
	}
	return identity
}

func validNativeRuntimePhase(phase string) bool {
	switch phase {
	case "implementation", "rework", "planning", "merging", "finalizing", "security_audit", "review", "validation", "completed", "waiting_cache_admission", "waiting_cache_consumers":
		return true
	default:
		return false
	}
}

func validNativeRESTCredential(identity string) bool {
	if digest, ok := strings.CutPrefix(identity, "github-rest:"); ok {
		if len(digest) != 12 {
			return false
		}
		_, err := hex.DecodeString(digest)
		return err == nil
	}
	if id, ok := strings.CutPrefix(identity, "github-app-installation:"); ok {
		number, err := strconv.ParseInt(id, 10, 64)
		return err == nil && number > 0
	}
	return false
}
