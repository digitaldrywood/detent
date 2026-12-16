package runnerops

import (
	"context"
	"slices"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/accessops"
	"github.com/digitaldrywood/detent/internal/hubserver/hostedplans"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/runneradvice"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) ReadHostedFleet(ctx context.Context, credential hubapi.APICredential) (HostedFleetResponse, error) {
	if s.deps.Repository == nil {
		return HostedFleetResponse{}, accessops.NativeUnavailable("Runner fleet storage is unavailable")
	}
	return s.readHostedFleetTenant(ctx, credential)
}

func ScopeHostUsage(runners []HostedFleetRunner) {
	used := map[string]int{}
	for _, runner := range runners {
		used[runner.MachineID] += len(runner.Leases)
	}
	for index := range runners {
		runners[index].HostUsed = used[runners[index].MachineID]
	}
}

func hostedFleetRunnerView(runner runnerauth.Runner, version string, visible map[tracker.ProjectID]bool, now time.Time) HostedFleetRunner {
	view := HostedFleetRunner{
		Update:    runner.UpdateView(now),
		Lifecycle: runner.Lifecycle,
		ID:        runner.RunnerID, MachineID: string(runner.MachineID), DisplayName: runner.DisplayName, Hostname: runner.Hostname, Health: runner.Status(now),
		State: runner.State, OS: runner.OS, Architecture: runner.Architecture, AntigravityHome: runner.AntigravityHome, Version: version, HostCapacity: runner.HostCapacity,
		HostUsed: runner.HostUsed, CapacityLimit: runner.CapacityLimit, ReportedCapacity: runner.ReportedCapacity,
		ProviderCapacity: runner.ProviderCapacity, LastHeartbeatAt: runner.LastHeartbeatAt, Leases: []HostedFleetLease{},
		IsolationTier: runner.IsolationTier, BackendIsolation: make(map[string][]string, len(runner.BackendIsolation)), Availability: runner.Availability,
		Problems: runner.Problems, Connectivity: runner.Connectivity, ConnectionHealth: runner.ConnectionHealth, CheckOnly: runner.IsCheckWorker(),
	}
	for backend, tiers := range runner.BackendIsolation {
		view.BackendIsolation[backend] = append([]string{}, tiers...)
	}
	if view.CheckOnly || view.ProviderCapacity == nil {
		view.ProviderCapacity = []providercapacity.View{}
	}
	if len(runner.Problems) > 0 && !slices.ContainsFunc(runner.Problems, func(problem runnerauth.Problem) bool { return problem.ProjectID == "" }) {
		capacityRunner := runner
		capacityRunner.Health = runner.ConnectionHealth
		view.CapacityHealth = capacityRunner.Status(now)
	}
	if view.Update.Status == "refused" || view.Update.Status == "uncertain" {
		if view.CapacityHealth == "" {
			view.CapacityHealth = view.Health
		}
		view.Health = "needs_attention"
	}
	view.Problems = slices.Clone(runner.Problems)
	if view.Problems == nil {
		view.Problems = []runnerauth.Problem{}
	}
	for _, lease := range runner.Leases {
		if !visible[lease.ProjectID] {
			continue
		}
		view.Leases = append(view.Leases, HostedFleetLease{LeaseID: lease.ID, WorkItemID: lease.WorkItemID, Title: lease.Title, ProjectID: lease.ProjectID, ExpiresAt: lease.ExpiresAt})
	}
	return view
}

func (s *Service) hostedFleetUsage(ctx context.Context) (HostedFleetUsage, error) {
	if s.deps.PlansService().Plans() == nil {
		return HostedFleetUsage{Allowances: map[string]HostedFleetAllowance{}}, nil
	}
	if s.deps.Repository == nil {
		return HostedFleetUsage{}, accessops.NativeUnavailable("Runner fleet storage is unavailable")
	}
	return s.hostedFleetUsageTenant(ctx)
}

func (s *Service) HostedPlanUsageTenant(ctx context.Context, unlimited ...string) (hostedplans.HostedEntitlement, error) {
	now := s.deps.Clock().UTC()
	var result hostedplans.HostedEntitlement
	plans := s.deps.PlansService()
	err := hubapi.FromFeatureError(plans.ReadBillingTenant(ctx, func(reader tenantstore.Reader) error {
		var err error
		result, err = hubapi.FeatureResult(plans.EntitlementRecord(ctx, reader, now))
		if err != nil {
			return err
		}
		metrics := append([]string{"usage_windows", "artifact_retained_bytes", "artifact_reserved_bytes"}, unlimited...)
		for _, metric := range hostedplans.AllowanceNames() {
			if _, limited := result.Allowances[metric]; limited && metric != "artifact_retained_bytes" && metric != "artifact_reserved_bytes" {
				metrics = append(metrics, metric)
			}
		}
		usage, err := hubapi.FeatureResult(plans.ReadConsumptionRecord(ctx, reader, now, metrics...))
		if err != nil {
			return err
		}
		result.Usage, result.Unavailable = usage.Usage, usage.Unavailable
		return nil
	}))
	return hostedplans.UsageView(result), err
}

func (s *Service) hostedFleetUsageTenant(ctx context.Context) (HostedFleetUsage, error) {
	plan, err := s.HostedPlanUsageTenant(ctx)
	if err != nil {
		return HostedFleetUsage{}, err
	}
	out := HostedFleetUsage{WindowEndsAt: plan.WindowEndsAt.Format(time.RFC3339), Allowances: map[string]HostedFleetAllowance{}}
	for metric, used := range plan.Usage {
		if limit, limited := plan.Allowances[metric]; limited {
			out.Allowances[metric] = HostedFleetAllowance{Used: used, Limit: limit}
		}
	}
	for _, metric := range plan.Unavailable {
		if _, limited := plan.Allowances[metric]; limited {
			out.Unavailable = append(out.Unavailable, metric)
		}
	}
	return out, nil
}

func ScopeProviderUsage(runners []HostedFleetRunner, reservations []runnerfleet.ProviderAccount) {
	for index := range runners {
		for position := range runners[index].ProviderCapacity {
			view := &runners[index].ProviderCapacity[position]
			view.Used = 0
			for _, reservation := range reservations {
				if runnerfleet.SharedProviderAccount(runnerfleet.ProviderAccount{RunnerID: runners[index].ID, Report: view.Report}, reservation) {
					view.Used++
				}
			}
			switch {
			case view.MaxConcurrent > 0 && view.Used >= view.MaxConcurrent:
				view.Reason = "Shared provider concurrency is fully reserved; wait for lease release or expiry"
			case view.MaxConcurrent == 0:
				view.Reason = "No provider account concurrency limit is configured; runner and host limits apply"
			default:
				view.Reason = "Declared provider concurrency is available"
			}
		}
	}
}

func (s *Service) ReadHostedRunnerHostHistory(ctx context.Context, credential hubapi.APICredential, runnerID string, from, to time.Time) ([]runneradvice.HostHour, error) {
	if s.deps.Repository == nil {
		return nil, accessops.NativeUnavailable("Runner fleet storage is unavailable")
	}
	return s.readHostedRunnerHostHistoryTenant(ctx, credential, runnerID, from, to)
}
