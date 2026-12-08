package claimapi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/agentidentity"
	"github.com/digitaldrywood/detent/internal/config"
	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubserver/billingstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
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
	nativeClaimRankProjects = 16
	nativeClaimRankBudget   = ClaimPreparationLimit
)

type nativeClaimRankPosition struct {
	rank      int
	preferred bool
	candidate claimstore.Candidate
}

func nativeClaimOutranks(left, right nativeClaimRankPosition) bool {
	l, r := left.candidate, right.candidate
	if left.preferred != right.preferred {
		if left.preferred {
			return l.LaneRank <= r.LaneRank
		}
		return l.LaneRank < r.LaneRank
	}
	return cmp.Or(
		cmp.Compare(left.rank, right.rank),
		cmp.Compare(l.LaneRank, r.LaneRank),
		cmp.Compare(l.Priority, r.Priority),
		cmp.Compare(l.AgingBoost, r.AgingBoost),
		l.CreatedAt.Compare(r.CreatedAt),
		cmp.Compare(l.StateRank, r.StateRank),
		cmp.Compare(l.LabelRank, r.LabelRank),
	) < 0
}

type nativeClaimRankCompetitor struct {
	scope      hubscope.NativeScope
	request    tracker.NativeClaim
	plans      []hubrecords.NativeClaimPlan
	cursor     claimstore.SelectionCursor
	incomplete bool
	signedOut  map[string]bool
}

func readNativeClaimRanking(ctx context.Context, r tenantstore.Reader, scope hubscope.NativeScope) (*runnerstore.ProjectRanking, error) {
	if scope.Credential.Runner.RunnerID == "" {
		return &runnerstore.ProjectRanking{}, nil
	}
	ranking, err := r.RunnerOutrankingProjects(ctx, scope.Credential.Runner.RunnerID, scope.Project, nativeClaimRankProjects)
	if errors.Is(err, corestore.ErrNotFound) {
		return &runnerstore.ProjectRanking{}, nil
	}
	if err != nil {
		return nil, err
	}
	if ranking.Preferred != "" && ranking.Preferred != scope.Project && !slices.ContainsFunc(ranking.Projects, func(project runnerstore.ProjectRank) bool { return project.ProjectID == ranking.Preferred }) {
		ranking.Projects = append(ranking.Projects, runnerstore.ProjectRank{ProjectID: ranking.Preferred, Rank: ranking.Own})
	}
	return &ranking, nil
}

func (d Deps) nativeClaimOutranked(ctx context.Context, scope hubscope.NativeScope, request tracker.NativeClaim, plan hubrecords.NativeClaimPlan, now time.Time) (bool, error) {
	if plan.Replay != nil || slices.Contains(request.Capabilities, tracker.NativeWorkspaceCapability) || plan.Ranking != nil && len(plan.Ranking.Projects) == 0 {
		return false, nil
	}
	repository, ok := d.Repository.(tenantstore.SnapshotRepository)
	if !ok {
		return false, hubapi.NativeRunEventStorageUnavailable()
	}
	var identity runnerstore.Identity
	var reports []providercapacity.Report
	var machine leasestore.Machine
	var competitors []nativeClaimRankCompetitor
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
		ranking := plan.Ranking
		if ranking == nil {
			if ranking, err = readNativeClaimRanking(ctx, r, scope); err != nil {
				return err
			}
		}
		projects, own := ranking.Projects, ranking.Own
		if len(projects) == 0 {
			return nil
		}
		preferred := ranking.Preferred
		reports, err = r.RunnerProviderReports(ctx, identity.RunnerID)
		if err != nil {
			return err
		}
		machine, err = r.Machine(ctx, string(identity.MachineID))
		if err != nil {
			return err
		}
		self := nativeClaimRankPosition{rank: own, preferred: preferred == scope.Project, candidate: plan.Candidate}
		quota := max(1, nativeClaimRankBudget/(len(projects)+1))
		for _, ranked := range projects {
			projectScope := scope
			projectScope.Project = ranked.ProjectID
			project, err := r.ProjectRecord(ctx, ranked.ProjectID)
			if errors.Is(err, corestore.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if !NativeClaimProjectEnabled(project) {
				continue
			}
			current, err := r.ProjectPolicy(ctx, ranked.ProjectID)
			if errors.Is(err, corestore.ErrNotFound) {
				continue
			}
			if err != nil {
				return err
			}
			if limit, limited := identity.ProjectCapacityLimits[ranked.ProjectID]; limited {
				_, used, err := r.RunnerProjectUsage(ctx, identity.RunnerID, ranked.ProjectID, now)
				if err != nil {
					return err
				}
				if used >= int64(limit) {
					continue
				}
			}
			allowed, err := d.SpriteAllocationAllowed(ctx, r, projectScope, identity, machine, true)
			if err != nil {
				return err
			}
			if !allowed {
				continue
			}
			projectRequest := request
			projectRequest.PolicyID, projectRequest.WorkItemID, projectRequest.SessionID, projectRequest.ProviderCandidates = current.PolicyID, "", "", nil
			query := NativeTenantCandidateQuery(projectScope, projectRequest, "", now)
			query.IncludeRecordedRecovery = true
			sourceRevision, err := nativeClaimSelectionSourceRevision(project, current, query)
			if err != nil {
				return err
			}
			cursor, err := r.SelectionCursor(ctx, identity.RunnerID, ranked.ProjectID)
			if errors.Is(err, corestore.ErrNotFound) {
				cursor = claimstore.SelectionCursor{OrganizationID: scope.Organization, RunnerID: identity.RunnerID, ProjectID: ranked.ProjectID, SourceRevision: sourceRevision}
			} else if err != nil {
				return err
			} else if cursor.SourceRevision != sourceRevision {
				cursor.SourceRevision, cursor.Position = sourceRevision, claimstore.CandidateCursor{}
			}
			query.After = cursor.Position
			query.Limit = quota + 1
			page, err := r.CandidatePage(ctx, query)
			if err != nil {
				return err
			}
			var outranking []claimstore.Candidate
			for _, candidate := range page.Items {
				if len(outranking) == quota || !nativeClaimOutranks(nativeClaimRankPosition{rank: ranked.Rank, preferred: ranked.ProjectID == preferred, candidate: candidate}, self) {
					break
				}
				outranking = append(outranking, candidate)
			}
			if len(outranking) == 0 {
				continue
			}
			incomplete := len(page.Items) > quota && nativeClaimOutranks(nativeClaimRankPosition{rank: ranked.Rank, preferred: ranked.ProjectID == preferred, candidate: page.Items[quota]}, self)
			cursor.Position = ClaimCandidateCursor(outranking[len(outranking)-1])
			rows, err := batch.ClaimPreviewPlanRows(ctx, ranked.ProjectID, outranking)
			if err != nil {
				return err
			}
			if len(rows) != len(outranking) {
				return corestore.ErrRevisionConflict
			}
			shared := hubrecords.NativeClaimPlan{Project: project, Policy: current}
			competitor := nativeClaimRankCompetitor{scope: projectScope, request: projectRequest, cursor: cursor, incomplete: incomplete}
			for index, row := range rows {
				if errors.Is(row.Err, corestore.ErrNotFound) {
					continue
				}
				if row.Err != nil {
					return row.Err
				}
				candidate := NativeClaimPlanFromBatch(shared, outranking[index], row)
				if candidate.Item.Revision != candidate.Candidate.Revision || candidate.Item.Archived {
					continue
				}
				if err := ValidateClaimSnapshotPolicy(projectScope, candidate); err != nil {
					return err
				}
				competitor.plans = append(competitor.plans, candidate)
			}
			if err := d.ReadReleaseDeliveryFacts(ctx, r, projectScope, competitor.plans); err != nil {
				return err
			}
			if err := ReadNativeClaimChangeFacts(ctx, r, projectScope, competitor.plans); err != nil {
				return err
			}
			if len(competitor.plans) > 0 || incomplete {
				checks, err := ReadRunnerLocalChecks(ctx, r, identity.RunnerID, ranked.ProjectID)
				if err != nil {
					return err
				}
				for _, backend := range checks.BackendSignIn {
					if backend.Status == runnerauth.BackendSignInFailed {
						if competitor.signedOut == nil {
							competitor.signedOut = make(map[string]bool)
						}
						competitor.signedOut[backend.ID] = true
					}
				}
				competitors = append(competitors, competitor)
			}
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	var pending []claimstore.SelectionCursor
	providerAvailable := make(map[string]bool)
	for _, competitor := range competitors {
		claimable, excluded, err := d.nativeClaimRankCompetitorClaimable(ctx, competitor, request, identity, machine, reports, providerAvailable, now)
		if err != nil || claimable {
			return claimable, err
		}
		if competitor.incomplete && !excluded {
			pending = append(pending, competitor.cursor)
		}
	}
	if len(pending) == 0 {
		return false, nil
	}
	return true, d.WriteNativeClaimCommand(ctx, scope, func(ctx context.Context, w tenantstore.Writer) error {
		for _, cursor := range pending {
			if _, err := w.PutSelectionCursor(ctx, cursor, cursor.Revision); err != nil {
				return err
			}
		}
		return nil
	})
}

func (d Deps) nativeClaimRankCompetitorClaimable(ctx context.Context, competitor nativeClaimRankCompetitor, request tracker.NativeClaim, identity runnerstore.Identity, machine leasestore.Machine, reports []providercapacity.Report, providerAvailable map[string]bool, now time.Time) (bool, bool, error) {
	plans := competitor.plans
	if err := d.PrepareNativeClaimLegacyAuditFacts(ctx, competitor.scope, plans); err != nil {
		return false, false, err
	}
	if err := d.PrepareNativeClaimApprovals(ctx, competitor.scope, plans); err != nil {
		return false, false, err
	}
	var descriptor *policy.Descriptor
	var resolver *runner.BoardIdentityResolver
	for _, rows := range plans {
		if rows.Project.Core.Profile == "native" && hubapi.StringsEqualFold(rows.Candidate.State, "Blocked") {
			recovered, err := d.PlanNativeClaimRecovery(ctx, competitor.scope, competitor.request, rows)
			if errors.Is(err, ErrNoClaimableWork) {
				continue
			}
			if err != nil {
				return false, false, err
			}
			rows = recovered
		}
		plan, err := d.HydrateNativeClaimPlan(ctx, competitor.scope, competitor.request, now, rows, descriptor)
		if errors.Is(err, ErrNoClaimableWork) || errors.Is(err, corestore.ErrNotFound) {
			continue
		}
		if err != nil {
			return false, false, err
		}
		descriptor = &plan.Descriptor
		if plan.Descriptor.Requirements.Match(identity.RunnerID, string(identity.MachineID), identity.Tags) != nil {
			return false, true, nil
		}
		if !d.nativeClaimIssueContractAllowed(plan) {
			continue
		}
		landing := hubapi.StringsEqualFold(plan.Candidate.State, "Merging") || plan.LandingPending
		if landing && !plan.ChangeReady {
			continue
		}
		if plan.LandingRequired {
			available, reason, err := d.nativeClaimForeignLandingAvailable(ctx, competitor.scope, request, now)
			if err != nil {
				return false, false, err
			}
			if !available {
				if reason != "" {
					refused := competitor.request
					refused.WorkItemID = plan.Candidate.WorkItemID
					if err := d.recordRequestedClaimRefusal(ctx, competitor.scope, refused, now, true, reason, nil); err != nil && !errors.Is(err, corestore.ErrRevisionConflict) {
						return false, false, err
					}
				}
				continue
			}
		}
		if len(reports) > 0 {
			if resolver == nil {
				resolver, err = d.nativeClaimRankResolver(ctx, competitor.scope, plan)
				if err != nil {
					return false, false, err
				}
			}
			index := nativeClaimRankProviderIndex(resolver, plan, request, reports, landing)
			if index < 0 || competitor.signedOut[reports[index].Backend] {
				continue
			}
			if landing {
				report := reports[index]
				available, known := providerAvailable[report.Backend]
				if !known {
					available, err = d.nativeClaimRankProviderAvailable(ctx, competitor.scope.Organization, identity.RunnerID, report, now)
					if err != nil {
						return false, false, err
					}
					providerAvailable[report.Backend] = available
				}
				if !available {
					continue
				}
			}
		}
		allowed, err := d.nativeClaimRankBudgetAllowed(ctx, competitor.scope, plan, machine, now)
		if err != nil {
			return false, false, err
		}
		if !allowed {
			continue
		}
		return true, false, nil
	}
	return false, false, nil
}

func (d Deps) nativeClaimRankBudgetAllowed(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.NativeClaimPlan, machine leasestore.Machine, now time.Time) (bool, error) {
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

func (d Deps) nativeClaimRankResolver(ctx context.Context, scope hubscope.NativeScope, plan hubrecords.NativeClaimPlan) (*runner.BoardIdentityResolver, error) {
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

func nativeClaimRankProviderIndex(resolver *runner.BoardIdentityResolver, plan hubrecords.NativeClaimPlan, request tracker.NativeClaim, reports []providercapacity.Report, landing bool) int {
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

func (d Deps) nativeClaimRankProviderAvailable(ctx context.Context, org tracker.OrganizationID, runnerID string, report providercapacity.Report, now time.Time) (bool, error) {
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

func (d Deps) nativeClaimForeignLandingAvailable(ctx context.Context, scope hubscope.NativeScope, request tracker.NativeClaim, now time.Time) (bool, string, error) {
	if request.LandingCapacity <= 0 && !slices.Contains(request.Capabilities, tracker.NativeLandingCapacityCapability) {
		available, err := d.NativeClaimLandingCapacityAvailable(ctx, scope.Organization, scope.Project, 0, now)
		return available, "", err
	}
	var usage claimstore.LandingCapacityUsage
	err := d.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		var err error
		usage, err = r.LandingCapacityUsage(ctx, scope.Project, now)
		return err
	})
	if err != nil {
		return false, "", fmt.Errorf("read foreign landing capacity: %w", err)
	}
	switch {
	case usage.Limit > 0 && usage.Active >= usage.Limit:
		return false, "Project landing capacity is full", nil
	case usage.Active > 0 || usage.Unknown:
		return false, "Project landing capacity cannot be determined without the incoming ceiling", nil
	}
	return true, "", nil
}
