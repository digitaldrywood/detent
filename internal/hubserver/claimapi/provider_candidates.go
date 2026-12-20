package claimapi

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/detailbatch"
	"github.com/digitaldrywood/detent/internal/hubserver/eventstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type previewBodyFragmentsContextKey struct{}

func WithPreviewBodyFragments(ctx context.Context) context.Context {
	return context.WithValue(ctx, previewBodyFragmentsContextKey{}, true)
}

func previewBodyFragments(ctx context.Context) bool {
	enabled, ok := ctx.Value(previewBodyFragmentsContextKey{}).(bool)
	return ok && enabled
}

func (d HTTPDeps) PreviewProviderCandidates(c echo.Context) error {
	var request tracker.NativeCapacityPreview
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return d.InvalidRequest(c, err)
	}
	if request.Limit < 0 || request.Limit > 100 {
		return d.HTTPError(c, hubapi.NativePublicInvalid("Candidate limit must be between 1 and 100"))
	}
	if request.LandingCapacity < 0 {
		return d.HTTPError(c, hubapi.NativePublicInvalid("Landing capacity must be non-negative"))
	}
	if err := ValidateProviderCandidates(request.ProviderCandidates); err != nil {
		return d.HTTPError(c, err)
	}
	ctx := c.Request().Context()
	if c.Request().Header.Get("X-Detent-Preview-Body") == "fragments" {
		ctx = WithPreviewBodyFragments(ctx)
	}
	page, err := d.PreviewCandidates(ctx, hubscope.NativeRequestScope(c), request, d.Now().UTC())
	if err != nil {
		return d.HTTPError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSONBlob(http.StatusOK, page)
}

func (d Deps) PreviewProviderCandidatesTenant(ctx context.Context, scope hubscope.NativeScope, request tracker.NativeCapacityPreview, now time.Time) ([]byte, error) {
	batch := detailbatch.New(detailbatch.Deps{Store: d.Details})
	ctx = batch.WithRequest(ctx)
	limit := request.Limit
	if limit == 0 {
		limit = 100
	}
	var candidates []claimstore.Candidate
	var plans []hubrecords.NativeClaimPlan
	var openBlockers map[tracker.NativeWorkItemID]int
	var phaseInputs map[int64]candidatePhaseInput
	var project projectstore.Record
	var projectPolicy policystore.Revision
	var identity runnerstore.Identity
	var checks runnerauth.LocalChecks
	var reports []providercapacity.Report
	var outages []providercapacity.Outage
	var capacityFull bool
	workspacePreview := slices.Contains(request.Capabilities, tracker.NativeWorkspaceCapability)
	snapshotRepository, ok := d.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return nil, hubapi.NativeRunEventStorageUnavailable()
	}
	err := snapshotRepository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := d.AuthorizeAccess(ctx, r, scope, false); err != nil {
			return err
		}
		var err error
		identity, err = r.RunnerIdentityByCredential(ctx, scope.Credential.ID)
		if err != nil {
			return err
		}
		if !RunnerIdentityCanClaim(identity, scope, request.MachineID, now) {
			return tracker.ErrMachineNotFound
		}
		allowed, err := r.RunnerProjectAuthorized(ctx, identity.RunnerID, scope.Project, now)
		if err != nil {
			return err
		}
		if !allowed {
			return tracker.ErrMachineNotFound
		}
		if !workspacePreview {
			checks, err = ReadRunnerLocalChecks(ctx, r, identity.RunnerID, scope.Project)
			if err != nil {
				return err
			}
			rawReports, err := r.RunnerProviderReports(ctx, identity.RunnerID)
			if err != nil {
				return err
			}
			if len(rawReports) > 0 {
				reports, err = runnerfleet.ApplyTenantProviderDeclarations(ctx, r, rawReports)
				if err != nil {
					return err
				}
				outages, err = r.ListProviderOutages(ctx)
				if err != nil {
					return err
				}
			}
		}
		if request.CheckCapacity {
			capacityFull, err = nativeClaimPreviewCapacityFull(ctx, r, identity, scope.Project, now)
			if err != nil || capacityFull {
				return err
			}
		}
		project, err = r.ProjectRecord(ctx, scope.Project)
		if err != nil {
			return err
		}
		if !NativeClaimProjectEnabledAt(project, now) {
			return ErrNoClaimableWork
		}
		projectPolicy, err = r.ProjectPolicy(ctx, scope.Project)
		if err != nil {
			return err
		}
		if projectPolicy.PolicyID != request.PolicyID {
			return hubapi.PolicyMismatch("Claim configuration changed; load the current project policy before previewing candidates")
		}
		query := NativeTenantCandidateQuery(scope, request.NativeClaim, "", now)
		query.IncludeRecordedRecovery = true
		query.Limit = limit
		if request.After > 0 {
			anchor, err := r.WorkItemByID(ctx, scope.Project, int64(request.After))
			if err != nil {
				return corestore.ErrInvalidCursor
			}
			query.AfterWorkItemID = anchor.NativeID
		}
		page, err := r.CandidatePage(ctx, query)
		if errors.Is(err, corestore.ErrInvalidCursor) && query.AfterWorkItemID != "" {
			return ProviderWait("provider_candidate_changed", "Work item changed after local model selection; refresh before claiming")
		}
		if err != nil {
			return err
		}
		candidates = page.Items
		shared := hubrecords.NativeClaimPlan{Project: project, Policy: projectPolicy}
		batchReader, canBatch := r.(tenantstore.ClaimPreviewPlanRowsReader)
		if canBatch && request.SessionID == "" && len(candidates) > 0 {
			rows, err := batchReader.ClaimPreviewPlanRows(ctx, scope.Project, candidates)
			if err != nil {
				return err
			}
			if len(rows) != len(candidates) {
				return corestore.ErrRevisionConflict
			}
			for index, row := range rows {
				candidate := candidates[index]
				if errors.Is(row.Err, corestore.ErrNotFound) {
					d.reportIncompletePreviewCandidate(ctx, scope, candidate, row.Err)
					continue
				}
				if row.Err != nil {
					return row.Err
				}
				if row.Item.Revision != candidate.Revision || row.Item.Archived {
					continue
				}
				plan := NativeClaimPlanFromBatch(shared, candidate, row)
				if err := ValidateClaimSnapshotPolicy(scope, plan); err != nil {
					return err
				}
				plans = append(plans, plan)
			}
			if !workspacePreview && (len(reports) > 0 || len(checks.BackendSignIn) > 0 || len(request.ProviderCandidates) > 0 || slices.Contains(request.Capabilities, tracker.NativeProviderCapacityCapability)) {
				phaseInputs, err = readCandidatePhaseInputs(ctx, r, scope.Project, plans)
				if err != nil {
					return err
				}
			}
			if err := readNativeClaimChangeFactsForPlans(ctx, r, scope, plans, phaseInputs); err != nil {
				return err
			}
			if err := d.ReadReleaseDeliveryFacts(ctx, r, scope, plans); err != nil {
				return err
			}
		} else {
			for _, candidate := range candidates {
				claim := request.NativeClaim
				claim.WorkItemID = candidate.WorkItemID
				plan, err := d.ReadNativeClaimPlanRows(ctx, scope, claim, now, r, &candidate, shared)
				if errors.Is(err, corestore.ErrNotFound) {
					d.reportIncompletePreviewCandidate(ctx, scope, candidate, err)
					continue
				}
				if errors.Is(err, ErrNoClaimableWork) {
					continue
				}
				if err != nil {
					return err
				}
				plans = append(plans, plan)
			}
			if !workspacePreview && (len(reports) > 0 || len(checks.BackendSignIn) > 0 || len(request.ProviderCandidates) > 0 || slices.Contains(request.Capabilities, tracker.NativeProviderCapacityCapability)) {
				phaseInputs, err = readCandidatePhaseInputs(ctx, r, scope.Project, plans)
				if err != nil {
					return err
				}
				if err := readNativeClaimChangeFactsForPlans(ctx, r, scope, plans, phaseInputs); err != nil {
					return err
				}
			}
		}
		ids := make([]tracker.NativeWorkItemID, 0, len(plans))
		for _, plan := range plans {
			ids = append(ids, plan.Candidate.WorkItemID)
		}
		if len(ids) > 0 {
			openBlockers, err = r.ClaimOpenBlockerCounts(ctx, tenantstore.ClaimBlockerQuery{Project: scope.Project, WorkItems: ids, CredentialID: scope.Credential.ID, Now: now, SampleLimit: hubrecords.NativeClaimBlockerLimit + 1})
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if capacityFull {
		return nativeClaimPreviewPage(`{"items":[],"capacity_full":true}`), nil
	}
	if err := d.PrepareNativeClaimLegacyAuditFacts(ctx, scope, plans); err != nil {
		return nil, err
	}
	if err := d.PrepareNativeClaimApprovals(ctx, scope, plans); err != nil {
		return nil, err
	}
	refs := []attachment.ArchiveReference{}
	if len(plans) > 0 {
		refs = append(refs, eventstore.Reference(projectPolicy.PayloadObjectKey, projectPolicy.PayloadSHA256, projectPolicy.PayloadBytes, projectPolicy.PayloadContentBytes))
	}
	for _, plan := range plans {
		v := plan.Version
		refs = append(refs, eventstore.Reference(v.PayloadObjectKey, v.PayloadSHA256, v.PayloadBytes, v.PayloadContentBytes))
		if hubapi.StringsEqualFold(plan.Candidate.State, "Merging") || plan.LandingPending {
			c := plan.ChangeRecord
			v := plan.ChangeVersion
			refs = append(refs, eventstore.Reference(c.PayloadObjectKey, c.PayloadSHA256, c.PayloadBytes, c.PayloadContentBytes), eventstore.Reference(v.PayloadObjectKey, v.PayloadSHA256, v.PayloadBytes, v.PayloadContentBytes))
			p := plan.ChangePolicy.Project
			refs = append(refs, eventstore.Reference(p.PayloadObjectKey, p.PayloadSHA256, p.PayloadBytes, p.PayloadContentBytes))
			if plan.ChangePolicy.HasReview {
				r := plan.ChangePolicy.Review
				refs = append(refs, eventstore.Reference(r.PayloadObjectKey, r.PayloadSHA256, r.PayloadBytes, r.PayloadContentBytes))
			}
		}
	}
	batch.Prefetch(ctx, string(scope.Organization), refs)
	var descriptor *policy.Descriptor
	if len(plans) > 0 {
		loaded, err := eventstore.NewContent(d.DetailsFor(ctx)).ProjectPolicy(ctx, projectPolicy)
		if err != nil {
			return nil, err
		}
		descriptor = &loaded
		if err := loaded.Requirements.Match(identity.RunnerID, string(identity.MachineID), identity.Tags); err != nil {
			return nil, &hubapi.NativeError{Code: "selector_no_match", Message: err.Error(), Status: http.StatusConflict}
		}
	}
	for index := range plans {
		claim := request.NativeClaim
		claim.WorkItemID = plans[index].Candidate.WorkItemID
		rows := plans[index]
		if rows.Replay == nil && rows.Project.Core.Profile == "native" && strings.EqualFold(rows.Candidate.State, "Blocked") {
			recovered, err := d.PlanNativeClaimRecovery(ctx, scope, claim, rows)
			if errors.Is(err, ErrNoClaimableWork) {
				plans[index] = hubrecords.NativeClaimPlan{}
				continue
			}
			if err != nil {
				return nil, err
			}
			rows = recovered
		}
		plan, err := d.HydrateNativeClaimPlan(ctx, scope, claim, now, rows, descriptor)
		if incompleteClaimCandidate(err) {
			d.reportIncompletePreviewCandidate(ctx, scope, rows.Candidate, err)
			plans[index] = hubrecords.NativeClaimPlan{}
			continue
		}
		if errors.Is(err, ErrNoClaimableWork) {
			plans[index] = hubrecords.NativeClaimPlan{}
			continue
		}
		if err != nil {
			return nil, err
		}
		plans[index] = plan
	}
	var resolver *runner.BoardIdentityResolver
	var providerConfigured bool
	if descriptor != nil && !workspacePreview && (len(reports) > 0 || len(checks.BackendSignIn) > 0 || len(request.ProviderCandidates) > 0 || slices.Contains(request.Capabilities, tracker.NativeProviderCapacityCapability)) {
		var err error
		resolver, providerConfigured, err = d.providerIdentityResolver(ctx, scope, project, *descriptor)
		if err != nil {
			return nil, err
		}
	}
	landingCapacityChecked := false
	landingCapacityAvailable := false
	var foreignBound foreignCompetitorBound
	page := nativeClaimPreviewPage(nativePreviewPagePrefix)
	var last tracker.WorkItemID
	for _, plan := range plans {
		if plan.Candidate.WorkItemID == "" {
			continue
		}
		contract, err := d.EvaluateContract(plan)
		if err != nil {
			return nil, err
		}
		landing := hubapi.StringsEqualFold(plan.Candidate.State, "Merging") || plan.LandingPending
		var selectedBackend string
		var requiredProvider *providercapacity.Requirement
		var nextProviderRequirement *providercapacity.Requirement
		if !workspacePreview {
			phaseInput := phaseInputs[plan.Item.ID]
			reviewState, reviewStateKnown, err := d.hydratePhaseReviewState(ctx, plan, phaseInput)
			if err != nil {
				return nil, err
			}
			if req, hasReq, resumedFromReceipt := resolveNextProviderRequirement(resolver, providerConfigured, plan, request.NativeClaim, phaseInput.receipts, reviewState, reviewStateKnown, landing, true); hasReq {
				selectedBackend = req.Backend
				if resumedFromReceipt || providerConfigured {
					requiredProvider = &req
				}
				if resumedFromReceipt {
					nextProviderRequirement = &req
				}
			}
		}
		if plan.LandingRequired || request.LandingCapacity > 0 {
			if !landingCapacityChecked {
				landingCapacityAvailable, err = d.NativeClaimLandingCapacityAvailable(ctx, scope.Organization, scope.Project, request.LandingCapacity, now)
				if err != nil {
					return nil, err
				}
				landingCapacityChecked = true
			}
		}
		eligibility := EvaluateCandidateEligibility(CandidateEligibilityInput{
			Plan:                     plan,
			Contract:                 contract,
			LandingRequired:          landing,
			LandingCapacityChecked:   plan.LandingRequired || request.LandingCapacity > 0,
			LandingCapacityAvailable: landingCapacityAvailable,
			LocalChecks:              checks,
			SelectedBackend:          selectedBackend,
			ProviderRequirement:      requiredProvider,
			ProviderReports:          reports,
			ProviderOutages:          outages,
			Now:                      now,
			SkipDispositionCheck:     true,
		})
		if !eligibility.Eligible {
			continue
		}
		if request.CheckCapacity {
			if !foreignBound.checked {
				foreignBound, err = d.nativeClaimForeignCompetitorBound(ctx, scope, request.NativeClaim, now)
				if err != nil {
					return nil, err
				}
			}
			if foreignBound.outranks(plan.Candidate) {
				continue
			}
		}
		issue := plan.Issue
		issue.NextProviderRequirement = nextProviderRequirement
		summary := hubrecords.SummarizeNativeClaimBlockers(openBlockers[issue.WorkItemID])
		issue.Blockers = nil
		issue.Dependencies = []tracker.NativeWorkItemID{}
		issue.DependencyReady = summary.DependencyReady
		issue.IgnoreDependencies = !plan.Project.Core.RequireDependencies
		issue.BlockersTruncated = summary.BlockersTruncated
		issue.Dependents = []tracker.NativeDependency{}
		issue.Related = nil
		issue.BlockedReason = tracker.DependencyReason{}
		issue.UnblocksReason = tracker.DependencyReason{}
		issue.OmittedFields = slices.Clone(issue.OmittedFields)
		for _, field := range []string{"dependents", "related", "blocked_reason", "unblocks_reason"} {
			if !slices.Contains(issue.OmittedFields, field) {
				issue.OmittedFields = append(issue.OmittedFields, field)
			}
		}
		cursor := tracker.WorkItemID(plan.Candidate.ID)
		var bodyRead func(string) (*tracker.NativeRecoveryBodyRead, error)
		if previewBodyFragments(ctx) && d.PreviewBodyRead != nil {
			changeID := plan.ChangeRecord.ID
			versionID := hubapi.ValueOrEmpty(plan.ChangeRecord.CurrentVersionID)
			itemID := issue.WorkItemID
			revision := issue.Revision
			bodyRead = func(body string) (*tracker.NativeRecoveryBodyRead, error) {
				return d.PreviewBodyRead(ctx, scope, itemID, revision, changeID, versionID, body)
			}
		}
		next, added, err := page.add(nativeClaimPreviewIssue{NativeIssue: d.IssueResponse(issue), Blockers: summary.Blockers}, bodyRead)
		if errors.Is(err, errPreviewInputsTooLarge) {
			d.reportIncompletePreviewCandidate(ctx, scope, plan.Candidate, err)
			last = cursor
			continue
		}
		if err != nil {
			return nil, err
		}
		if !added {
			return page.finish(last)
		}
		page = next
		last = cursor
	}
	if len(candidates) == limit {
		return page.finish(tracker.WorkItemID(candidates[len(candidates)-1].ID))
	}
	return page.finish(0)
}

func nativeClaimPreviewCapacityFull(ctx context.Context, r tenantstore.Reader, identity runnerstore.Identity, project tracker.ProjectID, now time.Time) (bool, error) {
	runnerLimit, projectLimit, projectConfigured, err := RunnerClaimCapacity(identity, project, now)
	if err != nil {
		return false, err
	}
	if runnerLimit <= 0 || projectConfigured && projectLimit <= 0 {
		return true, nil
	}
	machine, err := r.Machine(ctx, string(identity.MachineID))
	if err != nil {
		return false, err
	}
	if machine.Capacity <= 0 {
		return true, nil
	}
	usage, err := r.ClaimCapacityUsage(ctx, machine.ID, identity.RunnerID, project, now)
	if err != nil {
		return false, err
	}
	return usage.Host >= machine.Capacity || usage.Runner >= int64(runnerLimit) || projectConfigured && usage.Project >= int64(projectLimit), nil
}

func (d Deps) NativeClaimLandingCapacityAvailable(ctx context.Context, organization tracker.OrganizationID, project tracker.ProjectID, requested int, now time.Time) (bool, error) {
	allowed := false
	err := d.Repository.ReadTenant(ctx, organization, corestore.Serving, func(r tenantstore.Reader) error {
		usage, err := r.LandingCapacityUsage(ctx, project, now)
		if err != nil {
			return err
		}
		capacity := int64(requested)
		if usage.Limit > 0 && (capacity <= 0 || usage.Limit < capacity) {
			capacity = usage.Limit
		}
		allowed = !usage.Unknown && (capacity <= 0 || usage.Active < capacity)
		return nil
	})
	return allowed, err
}

func incompleteClaimCandidate(err error) bool {
	return errors.Is(err, corestore.ErrNotFound) || errors.Is(err, corestore.ErrRevisionConflict) || hubrecords.IsPermanentArtifactCorruption(err)
}

func (d Deps) reportIncompletePreviewCandidate(ctx context.Context, scope hubscope.NativeScope, candidate claimstore.Candidate, err error) {
	d.Logger.WarnContext(ctx, "skip incomplete preview candidate", "organization_id", scope.Organization, "project_id", scope.Project, "work_item_id", candidate.WorkItemID, "error", err)
}
