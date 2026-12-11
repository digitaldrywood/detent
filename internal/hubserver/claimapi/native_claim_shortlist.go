package claimapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimsource"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/selector"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	nativeShortlistPageSize = 32
	nativeShortlistMaxPages = 3
)

type shortlistProjectContext struct {
	scope            hubscope.NativeScope
	request          tracker.NativeClaim
	project          projectstore.Record
	policy           policystore.Revision
	checks           runnerauth.LocalChecks
	descriptor       *policy.Descriptor
	resolver         *runner.BoardIdentityResolver
	spriteAllowed    bool
	landingChecked   bool
	landingAvailable bool
	landingUnknown   bool
	selectorRejected bool
	missing          bool
}

type shortlistCandidate struct {
	project *shortlistProjectContext
	ranked  claimstore.RankedCandidate
	plan    hubrecords.NativeClaimPlan
}

type foreignCompetitorBound struct {
	checked      bool
	incomplete   bool
	best         *claimstore.RankedCandidate
	ownRank      int
	ownPreferred bool
}

func (b foreignCompetitorBound) outranks(local claimstore.Candidate) bool {
	if b.incomplete {
		return true
	}
	if b.best == nil {
		return false
	}
	return rankedCandidateOutranks(*b.best, local, b.ownRank, b.ownPreferred)
}

func rankedCandidateOutranks(foreign claimstore.RankedCandidate, local claimstore.Candidate, localRank int, localPreferred bool) bool {
	foreignPrefRank := 1
	if foreign.Preferred {
		foreignPrefRank = 0
	}
	localPrefRank := 1
	if localPreferred {
		localPrefRank = 0
	}
	return cmp.Or(
		cmp.Compare(foreign.ProjectRank, localRank),
		cmp.Compare(foreignPrefRank, localPrefRank),
		cmp.Compare(foreign.LaneRank, local.LaneRank),
		cmp.Compare(foreign.Priority, local.Priority),
		cmp.Compare(foreign.AgingBoost, local.AgingBoost),
		foreign.CreatedAt.Compare(local.CreatedAt),
		cmp.Compare(foreign.StateRank, local.StateRank),
		cmp.Compare(foreign.LabelRank, local.LabelRank),
		cmp.Compare(foreign.UnblockerRank, local.UnblockerRank),
		cmp.Compare(foreign.Rank, local.Rank),
		cmp.Compare(foreign.ProjectID, local.ProjectID),
		cmp.Compare(foreign.WorkItemID, local.WorkItemID),
	) < 0
}

func (d Deps) nativeClaimOutranked(ctx context.Context, scope hubscope.NativeScope, request tracker.NativeClaim, plan hubrecords.NativeClaimPlan, now time.Time) (bool, error) {
	bound, err := d.nativeClaimForeignCompetitorBound(ctx, scope, request, now)
	if err != nil {
		return false, err
	}
	return bound.outranks(plan.Candidate), nil
}

func (d Deps) nativeClaimForeignCompetitorBound(ctx context.Context, scope hubscope.NativeScope, request tracker.NativeClaim, now time.Time) (foreignCompetitorBound, error) {
	if slices.Contains(request.Capabilities, tracker.NativeWorkspaceCapability) || scope.Credential.Runner.RunnerID == "" {
		return foreignCompetitorBound{checked: true}, nil
	}
	repository, ok := d.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return foreignCompetitorBound{}, hubapi.NativeRunEventStorageUnavailable()
	}
	contKey := shortlistContinuationKey{
		organization: scope.Organization,
		project:      scope.Project,
		runnerID:     scope.Credential.Runner.RunnerID,
		selectorHash: claimSelectorFingerprint(request),
	}
	saved, hasSaved := claimContinuations.getShortlist(contKey)
	var after claimstore.RankedShortlistCursor
	skippedProjectSeqs := make(map[tracker.ProjectID]int64)
	providerAvailable := make(map[string]bool)
	projectContexts := make(map[tracker.ProjectID]*shortlistProjectContext)
	var ownRank int
	var ownPreferred bool
	for pageIdx := range nativeShortlistMaxPages {
		var identity runnerstore.Identity
		var reports []providercapacity.Report
		var machine leasestore.Machine
		var shortlist []shortlistCandidate
		var pageNext claimstore.RankedShortlistCursor
		var pageCount int
		err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
			batch, ok := r.(tenantstore.ClaimPreviewPlanRowsReader)
			if !ok {
				return hubapi.NativeRunEventStorageUnavailable()
			}
			var err error
			identity, err = r.RunnerIdentityByCredential(ctx, scope.Credential.ID)
			if err != nil {
				return err
			}
			if pageIdx == 0 {
				if ranking, rankErr := r.RunnerOutrankingProjects(ctx, identity.RunnerID, scope.Project, 1); rankErr == nil {
					ownRank = ranking.Own
					ownPreferred = ranking.Preferred == scope.Project
				} else if !errors.Is(rankErr, corestore.ErrNotFound) {
					return rankErr
				}
				if hasSaved {
					valid := len(saved.projectSeqs) > 0
					for pid, seq := range saved.projectSeqs {
						cur, seqErr := r.BoardSequence(ctx, pid)
						if seqErr != nil || cur.Sequence != seq {
							valid = false
							break
						}
					}
					if valid {
						after = saved.cursor
						maps.Copy(skippedProjectSeqs, saved.projectSeqs)
					} else {
						claimContinuations.clearShortlist(contKey)
						hasSaved = false
					}
				}
			}
			reports, err = r.RunnerProviderReports(ctx, identity.RunnerID)
			if err != nil {
				return err
			}
			reports, err = runnerfleet.ApplyTenantProviderDeclarations(ctx, r, reports)
			if err != nil {
				return err
			}
			machine, err = r.Machine(ctx, string(identity.MachineID))
			if err != nil {
				return err
			}
			target := claimstore.Candidate{ProjectID: scope.Project}
			query := claimstore.RankedShortlistQuery{
				RunnerID:                identity.RunnerID,
				TargetCandidate:         &target,
				ExcludeTargetProject:    true,
				RankCutoffOnly:          true,
				States:                  request.WorkflowStates,
				Authors:                 request.Authors,
				Assignees:               request.Assignees,
				IncludeLabels:           request.LabelInclude,
				ExcludeLabels:           request.LabelExclude,
				PrioritizeUnblockers:    request.PrioritizeUnblockers,
				StatePriority:           request.DispatchPriorityByState,
				LabelPriority:           request.DispatchPriorityByLabel,
				AvailableAt:             now,
				IncludeRecordedRecovery: true,
				After:                   after,
				Limit:                   nativeShortlistPageSize,
			}
			page, err := r.RankedCandidateShortlist(ctx, query)
			if err != nil {
				return err
			}
			pageCount = len(page.Items)
			pageNext = page.Next
			if pageCount == 0 {
				return nil
			}
			byProject := make(map[tracker.ProjectID][]claimstore.Candidate)
			projectOrder := make([]tracker.ProjectID, 0)
			for _, item := range page.Items {
				if _, seen := byProject[item.ProjectID]; !seen {
					projectOrder = append(projectOrder, item.ProjectID)
				}
				byProject[item.ProjectID] = append(byProject[item.ProjectID], item.Candidate)
				if _, recorded := skippedProjectSeqs[item.ProjectID]; !recorded {
					if seq, seqErr := r.BoardSequence(ctx, item.ProjectID); seqErr == nil {
						skippedProjectSeqs[item.ProjectID] = seq.Sequence
					}
				}
			}
			loadedPlans := make(map[tracker.ProjectID]map[tracker.NativeWorkItemID]hubrecords.NativeClaimPlan, len(projectOrder))
			for _, projectID := range projectOrder {
				pctx, ok := projectContexts[projectID]
				if !ok {
					pctx = &shortlistProjectContext{scope: scope}
					pctx.scope.Project = projectID
					project, err := r.ProjectRecord(ctx, projectID)
					if errors.Is(err, corestore.ErrNotFound) {
						pctx.missing = true
						projectContexts[projectID] = pctx
						continue
					}
					if err != nil {
						return err
					}
					if !NativeClaimProjectEnabled(project) {
						pctx.missing = true
						projectContexts[projectID] = pctx
						continue
					}
					current, err := r.ProjectPolicy(ctx, projectID)
					if errors.Is(err, corestore.ErrNotFound) {
						pctx.missing = true
						projectContexts[projectID] = pctx
						continue
					}
					if err != nil {
						return err
					}
					allowed, err := d.SpriteAllocationAllowed(ctx, r, pctx.scope, identity, machine, true)
					if err != nil {
						return err
					}
					checks, err := ReadRunnerLocalChecks(ctx, r, identity.RunnerID, projectID)
					if err != nil {
						return err
					}
					projectRequest := request
					projectRequest.PolicyID, projectRequest.WorkItemID, projectRequest.SessionID, projectRequest.ProviderCandidates = current.PolicyID, "", "", nil
					pctx.project = project
					pctx.policy = current
					pctx.request = projectRequest
					pctx.spriteAllowed = allowed
					pctx.checks = checks
					projectContexts[projectID] = pctx
				}
				if pctx.missing || !pctx.spriteAllowed || pctx.selectorRejected {
					continue
				}
				candidates := byProject[projectID]
				rows, err := batch.ClaimPreviewPlanRows(ctx, projectID, candidates)
				if err != nil {
					return err
				}
				if len(rows) != len(candidates) {
					return corestore.ErrRevisionConflict
				}
				shared := hubrecords.NativeClaimPlan{Project: pctx.project, Policy: pctx.policy}
				plans := make([]hubrecords.NativeClaimPlan, 0, len(rows))
				for index, row := range rows {
					if errors.Is(row.Err, corestore.ErrNotFound) {
						continue
					}
					if row.Err != nil {
						return row.Err
					}
					candidatePlan := NativeClaimPlanFromBatch(shared, candidates[index], row)
					if candidatePlan.Item.Revision != candidatePlan.Candidate.Revision || candidatePlan.Item.Archived {
						continue
					}
					if err := ValidateClaimSnapshotPolicy(pctx.scope, candidatePlan); err != nil {
						return err
					}
					plans = append(plans, candidatePlan)
				}
				if len(plans) == 0 {
					continue
				}
				if err := d.ReadReleaseDeliveryFacts(ctx, r, pctx.scope, plans); err != nil {
					return err
				}
				if err := ReadNativeClaimChangeFacts(ctx, r, pctx.scope, plans); err != nil {
					return err
				}
				indexMap := make(map[tracker.NativeWorkItemID]hubrecords.NativeClaimPlan, len(plans))
				for _, p := range plans {
					indexMap[p.Candidate.WorkItemID] = p
				}
				loadedPlans[projectID] = indexMap
			}
			for _, item := range page.Items {
				pctx := projectContexts[item.ProjectID]
				if pctx == nil || pctx.missing || !pctx.spriteAllowed || pctx.selectorRejected {
					continue
				}
				if loaded, ok := loadedPlans[item.ProjectID][item.WorkItemID]; ok {
					shortlist = append(shortlist, shortlistCandidate{project: pctx, ranked: item, plan: loaded})
				}
			}
			return nil
		})
		if err != nil {
			return foreignCompetitorBound{}, err
		}
		if pageCount == 0 {
			claimContinuations.clearShortlist(contKey)
			return foreignCompetitorBound{checked: true, ownRank: ownRank, ownPreferred: ownPreferred}, nil
		}
		for _, entry := range shortlist {
			claimable, err := d.shortlistCandidateEligible(ctx, entry.project, entry.plan, request, identity, machine, reports, providerAvailable, now)
			if err != nil {
				return foreignCompetitorBound{}, err
			}
			if claimable {
				claimContinuations.clearShortlist(contKey)
				winner := entry.ranked
				return foreignCompetitorBound{checked: true, best: &winner, ownRank: ownRank, ownPreferred: ownPreferred}, nil
			}
		}
		if pageCount < nativeShortlistPageSize {
			claimContinuations.clearShortlist(contKey)
			return foreignCompetitorBound{checked: true, ownRank: ownRank, ownPreferred: ownPreferred}, nil
		}
		after = pageNext
		if pageIdx == nativeShortlistMaxPages-1 {
			claimContinuations.setShortlist(contKey, shortlistContinuationValue{
				cursor:      after,
				projectSeqs: maps.Clone(skippedProjectSeqs),
			})
			return foreignCompetitorBound{checked: true, incomplete: true, ownRank: ownRank, ownPreferred: ownPreferred}, nil
		}
	}
	claimContinuations.clearShortlist(contKey)
	return foreignCompetitorBound{checked: true, ownRank: ownRank, ownPreferred: ownPreferred}, nil
}

func (d Deps) shortlistCandidateEligible(ctx context.Context, pctx *shortlistProjectContext, rows hubrecords.NativeClaimPlan, request tracker.NativeClaim, identity runnerstore.Identity, machine leasestore.Machine, reports []providercapacity.Report, providerAvailable map[string]bool, now time.Time) (bool, error) {
	if pctx.selectorRejected {
		return false, nil
	}
	plans := []hubrecords.NativeClaimPlan{rows}
	if err := d.PrepareNativeClaimLegacyAuditFacts(ctx, pctx.scope, plans); err != nil {
		return false, err
	}
	if err := d.PrepareNativeClaimApprovals(ctx, pctx.scope, plans); err != nil {
		return false, err
	}
	rows = plans[0]
	if rows.Project.Core.Profile == "native" && hubapi.StringsEqualFold(rows.Candidate.State, "Blocked") {
		recovered, err := d.PlanNativeClaimRecovery(ctx, pctx.scope, pctx.request, rows)
		if errors.Is(err, ErrNoClaimableWork) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		rows = recovered
	}
	plan, err := d.HydrateNativeClaimPlan(ctx, pctx.scope, pctx.request, now, rows, pctx.descriptor)
	if errors.Is(err, ErrNoClaimableWork) || errors.Is(err, corestore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	pctx.descriptor = &plan.Descriptor
	contract, err := d.EvaluateContract(plan)
	if err != nil {
		return false, err
	}
	landing := hubapi.StringsEqualFold(plan.Candidate.State, "Merging") || plan.LandingPending
	if plan.LandingRequired && !pctx.landingChecked {
		available, unknown, err := d.shortlistForeignLandingAvailable(ctx, pctx.scope, request, now)
		if err != nil {
			return false, err
		}
		pctx.landingChecked = true
		pctx.landingAvailable = available
		pctx.landingUnknown = unknown
	}
	var selectedBackend string
	var selectedReport *providercapacity.Report
	if len(reports) > 0 {
		if pctx.resolver == nil {
			pctx.resolver, err = d.shortlistProviderResolver(ctx, pctx.scope, plan)
			if err != nil {
				return false, err
			}
		}
		index := shortlistProviderIndex(pctx.resolver, plan, request, reports, landing)
		if index < 0 {
			return false, nil
		}
		selectedReport = &reports[index]
		selectedBackend = selectedReport.Backend
	}
	decision := EvaluateCandidateEligibility(CandidateEligibilityInput{
		Plan:                     plan,
		Contract:                 contract,
		Requirements:             &plan.Descriptor.Requirements,
		RunnerID:                 identity.RunnerID,
		MachineID:                string(identity.MachineID),
		RunnerTags:               identity.Tags,
		LandingRequired:          landing,
		LandingCapacityChecked:   plan.LandingRequired,
		LandingCapacityAvailable: pctx.landingAvailable,
		LandingCapacityUnknown:   pctx.landingUnknown,
		LocalChecks:              pctx.checks,
		SelectedBackend:          selectedBackend,
	})
	if !decision.Eligible {
		if decision.ReasonCode == "selector_no_match" {
			pctx.selectorRejected = true
		}
		return false, nil
	}
	if landing && selectedReport != nil {
		available, known := providerAvailable[selectedReport.Backend]
		if !known {
			available, err = d.shortlistProviderAvailable(ctx, pctx.scope.Organization, identity.RunnerID, *selectedReport, now)
			if err != nil {
				return false, err
			}
			providerAvailable[selectedReport.Backend] = available
		}
		if !available {
			return false, nil
		}
	}
	allowed, err := d.shortlistBudgetAllowed(ctx, pctx.scope, plan, machine, now)
	if err != nil || !allowed {
		return false, err
	}
	source := plan.Source
	if !source.Loaded {
		source, err = claimsource.Read(ctx, claimsource.Deps{Repository: d.Repository, Details: d.DetailsFor(ctx), Checkpoint: d.ReadCheckpoint}, pctx.scope.Organization, pctx.scope.Project, plan.Item)
		if errors.Is(err, corestore.ErrNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	sourceDecision := EvaluateCandidateEligibility(CandidateEligibilityInput{
		Plan:                 plan,
		Contract:             contract,
		RunnerID:             identity.RunnerID,
		MachineID:            string(identity.MachineID),
		Source:               source,
		CheckSource:          true,
		SkipDispositionCheck: true,
	})
	return sourceDecision.Eligible, nil
}

func (d Deps) shortlistBudgetAllowed(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.NativeClaimPlan, machine leasestore.Machine, now time.Time) (bool, error) {
	runnerAPI := true
	if plan.Descriptor.Configuration != nil {
		workflow, err := hubrecords.ProjectPolicyWorkflow(ctx, string(scope.Organization)+"/"+string(scope.Project), plan.Descriptor)
		if err != nil {
			return false, err
		}
		runnerAPI = workflow.Config.Budget.EffectiveBillingMode() == config.BillingModeMetered
	}
	allowed := false
	err := d.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		input, err := d.ReadMonthlyBudget(ctx, r, scope, now)
		if err != nil {
			return err
		}
		_, err = r.BillingMonthlyAdmission(ctx, tracker.WorkItemID(plan.Item.ID))
		if err != nil && !errors.Is(err, corestore.ErrNotFound) {
			return err
		}
		input.Exposure, input.Admitted = d.MonthlyCostExposure(machine, false, runnerAPI), err == nil
		decision, err := billingstore.EvaluateMonthlyBudget(input)
		allowed = decision.Allowed
		return err
	})
	return allowed, err
}

func (d Deps) shortlistProviderResolver(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.NativeClaimPlan) (*runner.BoardIdentityResolver, error) {
	workflow, err := hubrecords.ProjectPolicyWorkflow(ctx, string(scope.Organization)+"/"+string(scope.Project), plan.Descriptor)
	if err != nil {
		return nil, err
	}
	workflow.Config.Plan.Enabled = plan.Descriptor.Gates.PlanEnabled
	selection, err := d.ProjectModel(ctx, plan.Project.Settings)
	if err != nil {
		return nil, err
	}
	workflow.Config.Agents.ModelSelection = selection.Effective
	return runner.NewBoardIdentityResolver(workflow.Config, selector.Context{})
}

func shortlistProviderIndex(resolver *runner.BoardIdentityResolver, plan hubrecords.NativeClaimPlan, request tracker.NativeClaim, reports []providercapacity.Report, landing bool) int {
	var requirement providercapacity.Requirement
	if candidate := nativeClaimProviderCandidate(request, plan.Item.NativeID); candidate != nil && int64(candidate.Revision) == plan.Item.Revision {
		requirement = candidate.Requirement
	} else {
		issue := plan.Issue
		candidate := connector.Issue{Title: issue.Title, Description: issue.Body, Labels: issue.Labels, State: issue.State}
		var identity agentidentity.Identity
		var err error
		if landing {
			identity, err = resolver.IdentityForRole(candidate, runner.RoleMerge)
		} else {
			identity, err = resolver.Identity(candidate)
		}
		if err != nil {
			return -1
		}
		requirement = providercapacity.Requirement{Role: identity.Role, Backend: identity.BackendID, Model: cmp.Or(identity.RequestedModel.Value, "provider_default")}
	}
	if requirement.Validate() != nil {
		return -1
	}
	return slices.IndexFunc(reports, func(report providercapacity.Report) bool { return report.Supports(requirement) })
}

func (d Deps) shortlistProviderAvailable(ctx context.Context, org tracker.OrganizationID, runnerID string, report providercapacity.Report, now time.Time) (bool, error) {
	key := runnerstore.ProviderAccountKey{RunnerID: runnerID, Provider: report.Provider, Backend: report.Backend, AccountAlias: report.AccountAlias, SharedAccountAlias: report.SharedAccountAlias}
	var available bool
	err := d.Repository.ReadTenant(ctx, org, corestore.Serving, func(r tenantstore.Reader) error {
		capacity, err := r.RunnerProviderAccount(ctx, key, now)
		if err != nil || !capacity.SelectedReport {
			return err
		}
		if capacity.MaxConcurrent == 0 {
			available = true
			return nil
		}
		used, err := r.ProviderReservationUsage(ctx, report, runnerID, "", now)
		available = used < capacity.MaxConcurrent
		return err
	})
	return available, err
}

func (d Deps) shortlistForeignLandingAvailable(ctx context.Context, scope hubscope.NativeScope, request tracker.NativeClaim, now time.Time) (bool, bool, error) {
	if request.LandingCapacity <= 0 && !slices.Contains(request.Capabilities, tracker.NativeLandingCapacityCapability) {
		available, err := d.NativeClaimLandingCapacityAvailable(ctx, scope.Organization, scope.Project, 0, now)
		return available, false, err
	}
	var usage claimstore.LandingCapacityUsage
	err := d.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		usage, err = r.LandingCapacityUsage(ctx, scope.Project, now)
		return err
	})
	if err != nil {
		return false, false, fmt.Errorf("read foreign landing capacity: %w", err)
	}
	switch {
	case usage.Limit > 0 && usage.Active >= usage.Limit:
		return false, false, nil
	case usage.Active > 0 || usage.Unknown:
		return false, true, nil
	}
	return true, false, nil
}
