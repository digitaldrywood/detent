package runnerops

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/changelanding"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/healthstore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectops"
	"github.com/digitaldrywood/detent/internal/hubserver/runneradvice"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerfleet"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerupdate"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Service) ReadHostedRunnerNamesTenant(ctx context.Context, includeActive bool) (map[string]HostedRunnerName, error) {
	names := map[string]HostedRunnerName{}
	err := s.deps.Repository.ReadTenant(ctx, tracker.OrganizationID(s.deps.AppOrganizationID()), corestore.Serving, func(r tenantstore.Reader) error {
		reader, ok := r.(runnerstore.FleetReader)
		if !ok {
			return errors.New("runner fleet reader unavailable")
		}
		rows, err := reader.FleetNames(ctx, 10000)
		if err != nil {
			return err
		}
		for _, row := range rows {
			if includeActive || row.Removed {
				names[row.RunnerID] = HostedRunnerName{DisplayName: row.DisplayName, Hostname: row.Hostname}
			}
		}
		return nil
	})
	return names, err
}

func (s *Service) readHostedFleetTenant(ctx context.Context, credential hubapi.APICredential) (HostedFleetResponse, error) {
	projects, err := s.deps.HostedReadableProjects(ctx, credential)
	if err != nil {
		return HostedFleetResponse{}, err
	}
	now := s.deps.Clock().UTC()
	result, _, err := s.ReadHostedFleetSnapshotTenant(ctx, credential, projects, "", now)
	if err != nil {
		return HostedFleetResponse{}, err
	}
	plans := s.deps.PlansService()
	if plans.Plans() != nil {
		entitlement, readErr := hubapi.FeatureResult(plans.Entitlement(ctx, nil, now))
		if readErr != nil {
			return HostedFleetResponse{}, readErr
		}
		if !slices.Contains(entitlement.Features, "native_execution") {
			for index := range result.Runners {
				if capacity := result.Runners[index].Capacity; capacity != nil {
					zero := 0
					capacity.Limits = append(capacity.Limits, runnerauth.CapacityLimit{Owner: "plan", Limit: &zero, Constraint: "The current plan does not permit native execution.", ObservedAt: now})
					capacity.Effective = &zero
					capacity.Status = "partially_applied"
					for project, projectCapacity := range capacity.Projects {
						projectCapacity.Effective = &zero
						capacity.Projects[project] = projectCapacity
					}
				}
			}
		}
	}
	result.Usage, err = s.hostedFleetUsage(ctx)
	return result, err
}

func (s *Service) ReadHostedFleetSnapshotTenant(ctx context.Context, credential hubapi.APICredential, projects []BootstrapProject, selectedProject tracker.ProjectID, now time.Time) (HostedFleetResponse, []runnerfleet.ProviderAccount, error) {
	visible := map[tracker.ProjectID]bool{}
	manageable := map[tracker.ProjectID]bool{}
	names := map[tracker.ProjectID]string{}
	for _, project := range projects {
		names[tracker.ProjectID(project.ID)] = project.Name
		if selectedProject == "" || tracker.ProjectID(project.ID) == selectedProject {
			visible[tracker.ProjectID(project.ID)] = true
		}
		manageable[tracker.ProjectID(project.ID)] = project.CanManageRunners
	}
	if selectedProject != "" && !visible[selectedProject] {
		return HostedFleetResponse{}, nil, operatortool.ErrAccessDenied
	}
	reservations := []runnerfleet.ProviderAccount{}
	type fleetSpriteSource struct {
		runner runnerauth.Runner
		facts  runnerfleet.MachineSpriteFacts
	}
	sprites := []fleetSpriteSource{}
	result := HostedFleetResponse{Runners: []HostedFleetRunner{}, RunnerNames: map[string]HostedRunnerName{}, Current: s.deps.DetentVersion(s.deps.Version), MinimumRunnerVersion: runnerupdate.MinimumVersion(s.deps.Version)}
	read := func(r tenantstore.Reader) error {
		if selectedProject != "" {
			scope := hubscope.NativeScope{Organization: tracker.OrganizationID(s.deps.AppOrganizationID()), Project: selectedProject, Credential: credential}
			if err := s.deps.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
				return err
			}
		}
		reader, ok := r.(runnerstore.FleetReader)
		if !ok {
			return errors.New("runner fleet reader unavailable")
		}
		if selectedProject == "" {
			names, err := reader.FleetNames(ctx, 10000)
			if err != nil {
				return err
			}
			for _, name := range names {
				if name.Removed {
					result.RunnerNames[name.RunnerID] = HostedRunnerName{DisplayName: name.DisplayName, Hostname: name.Hostname}
				}
			}
		}
		records, err := reader.FleetRecords(ctx, 10000)
		if err != nil {
			return err
		}
		leases, err := reader.FleetLeases(ctx, now, 10000)
		if err != nil {
			return err
		}
		allManageable := false
		if credential.HostedRole == "member" {
			count, err := reader.FleetProjectCount(ctx, 10000)
			if err != nil {
				return err
			}
			allManageable = count > 0 && count == len(projects)
			for _, allowed := range manageable {
				allManageable = allManageable && allowed
			}
		}
		result.Editable = credential.HostedRole == "owner" || credential.HostedRole == "admin" || credential.HostedRole == "member" && allManageable
		managementProjects := map[string][]tracker.ProjectID{}
		for _, lease := range leases {
			managementProjects[lease.RunnerID] = append(managementProjects[lease.RunnerID], lease.Lease.ProjectID)
		}

		urgent, err := r.RunnerUrgentUpdate(ctx)
		if err != nil {
			return err
		}
		setupAttention := map[string]bool{}
		if len(records) > 0 {
			healthReader, ok := r.(healthstore.Reader)
			if !ok {
				return errors.New("health findings reader unavailable")
			}
			fingerprints := make([]string, 0, len(records))
			for _, record := range records {
				fingerprints = append(fingerprints, healthstore.FindingFingerprint("runner_setup_failures", "runner", record.Identity.RunnerID))
			}
			attentionFindings, err := healthReader.OpenHealthFindingsByFingerprints(ctx, fingerprints)
			if err != nil {
				return err
			}
			for _, finding := range attentionFindings {
				if len(finding.Projects) == 0 || slices.ContainsFunc(finding.Projects, func(project tracker.ProjectID) bool { return visible[project] }) {
					setupAttention[finding.SubjectID] = true
				}
			}
		}
		principal := ""
		if credential.HostedRole == "reporter" {
			principal = (hubscope.NativeScope{Credential: credential}).Actor().PrincipalID
		}
		leases = slices.DeleteFunc(leases, func(lease runnerstore.FleetLease) bool {
			return !visible[lease.Lease.ProjectID] || credential.HostedRole == "reporter" && (principal == "" || lease.ActorPrincipalID != principal)
		})
		for _, lease := range leases {
			if lease.Reservation != nil {
				reservations = append(reservations, runnerfleet.ProviderAccount{RunnerID: lease.RunnerID, Report: lease.Reservation.Report})
			}
		}
		runnerLeases := map[string][]runnerauth.RunnerLease{}
		hostSlots := map[tracker.MachineID]map[string]bool{}
		for _, lease := range leases {
			key := string(lease.Lease.ID)
			if lease.LandingCapacity > 0 {
				if group := changelanding.LandingCapacityKey(lease.MachineID, string(lease.Lease.ProjectID), lease.SessionID); group != "" {
					key = group
				}
			}
			if hostSlots[lease.MachineID] == nil {
				hostSlots[lease.MachineID] = map[string]bool{}
			}
			hostSlots[lease.MachineID][key] = true
			runnerLeases[lease.RunnerID] = append(runnerLeases[lease.RunnerID], lease.Lease)
		}
		checkOnlyRunners := map[string]bool{}
		spriteRunnerIDs := make([]string, 0, len(records))
		for _, record := range records {
			if runnerauth.HasCheckWorkerTag(record.Identity.Tags) {
				checkOnlyRunners[record.Identity.RunnerID] = true
				continue
			}
			if record.Machine.SpriteName != "" && !untaggedSpriteServingAgentWork(record, len(managementProjects[record.Identity.RunnerID]) > 0) {
				spriteRunnerIDs = append(spriteRunnerIDs, record.Identity.RunnerID)
			}
		}
		if len(spriteRunnerIDs) > 0 {
			if remoteStore, ok := r.(leasestore.RemoteCheckJobStore); ok {
				serving, err := remoteStore.ListRemoteCheckRunners(ctx, spriteRunnerIDs)
				if err != nil {
					return err
				}
				for runnerID, ok := range serving {
					if ok {
						checkOnlyRunners[runnerID] = true
					}
				}
			}
		}
		providerViews := tenantFleetProviderViews(records, leases, checkOnlyRunners, now)
		canViewAccountLabels := hubscope.CanViewProviderAccountLabels(credential)
		for _, record := range records {
			identity, machine := record.Identity, record.Machine
			runner := runnerFromFleetRecord(record, now, urgent, checkOnlyRunners[identity.RunnerID])
			if selectedProject != "" && !runner.AllowsProject(selectedProject) {
				continue
			}
			runner.HostUsed = len(hostSlots[identity.MachineID])
			runner.ProviderCapacity = redactProviderAccountLabels(providerViews[identity.RunnerID], canViewAccountLabels)
			runner.Leases = runnerLeases[identity.RunnerID]
			runner.Problems = slices.DeleteFunc(slices.Clone(runner.Problems), func(problem runnerauth.Problem) bool {
				return problem.ProjectID != "" && !visible[tracker.ProjectID(problem.ProjectID)]
			})
			if runner.ConnectionHealth == "online" {
				runner.Health = "online"
				if len(runner.Problems) > 0 || setupAttention[identity.RunnerID] {
					runner.Health = "needs_attention"
				}
			}

			view := hostedFleetRunnerView(runner, machine.Version, visible, now)
			view.HasHeartbeat = identity.LastHeartbeatAt.After(identity.CreatedAt)
			view.ClaimRefusalReason = runnerupdate.ClaimRefusal(runnerupdate.MinimumVersion(s.deps.Version), machine.Version)
			view.Revision = identity.Revision
			routing := runner.Routing
			routing.UpdateRequest = nil
			routing.ProjectIDs = slices.DeleteFunc(slices.Clone(routing.ProjectIDs), func(project tracker.ProjectID) bool { return !visible[project] })
			for project := range routing.ProjectRanks {
				if !visible[project] {
					delete(routing.ProjectRanks, project)
				}
			}
			for project := range routing.ProjectCapacityLimits {
				if !visible[project] {
					delete(routing.ProjectCapacityLimits, project)
				}
			}
			view.Routing = &routing
			view.Editable = credential.HostedRole == "owner" || credential.HostedRole == "admin"
			if credential.HostedRole == "member" {
				view.Editable = identity.Scope == "organization" && allManageable || identity.Scope != "organization" && len(identity.ProjectIDs) > 0
				for _, project := range identity.ProjectIDs {
					if !manageable[project] {
						view.Editable = false
					}
				}
				for _, project := range managementProjects[identity.RunnerID] {
					if !manageable[project] {
						view.Editable = false
					}
				}
			}

			if !view.Editable {
				view.EditRefusalReason = hostedRunnerEditRefusal(credential.HostedRole, identity, managementProjects[identity.RunnerID], projects, manageable, names)
			}

			owned := record.OwnerPrincipalID == credential.ID && credential.ID != "" || credential.Hosted != nil && record.OwnerUserID != "" && record.OwnerUserID == credential.Hosted.Subject
			view.CanEditProjects = view.Editable && owned
			view.CanConvertScope = view.Editable && (owned || hubscope.CanManageProjectSecrets(credential))
			capacity := runner.CapacityView("", now)
			capacity.Projects = map[tracker.ProjectID]runnerauth.ProjectCapacityView{}
			projectUsed := map[tracker.ProjectID]int{}
			for _, lease := range runner.Leases {
				projectUsed[lease.ProjectID]++
			}
			capacityProjects := map[tracker.ProjectID]bool{}
			for project := range identity.ProjectRanks {
				capacityProjects[project] = true
			}
			for project := range identity.ProjectCapacityLimits {
				capacityProjects[project] = true
			}
			for _, project := range identity.ProjectIDs {
				capacityProjects[project] = true
			}
			if selectedProject != "" {
				capacityProjects[selectedProject] = true
			}
			for project := range capacityProjects {
				if !visible[project] || !runner.AllowsProject(project) {
					continue
				}
				projectCapacity := runnerauth.ProjectCapacityView{Used: projectUsed[project]}
				if limit, ok := identity.ProjectCapacityLimits[project]; ok {
					projectCapacity.Desired = &limit
					projectCapacity.Applied = &limit
				}
				if capacity.Effective != nil {
					effective := *capacity.Effective
					if projectCapacity.Applied != nil {
						effective = min(effective, *projectCapacity.Applied)
					}
					projectCapacity.Effective = &effective
				}
				capacity.Projects[project] = projectCapacity
			}
			view.Capacity = &capacity
			view.ProjectCheckouts = map[tracker.ProjectID]HostedRunnerCheckout{}
			for project, checks := range record.Checks {
				if !visible[project] || identity.Scope != "organization" && !slices.Contains(identity.ProjectIDs, project) {
					continue
				}
				status := "preparing"
				if checks.Checkout == "failed" {
					status = "missing"
				} else if checks.Setup == "failed" {
					status = "setup_failed"
				} else if checks.Checkout == "passed" && checks.Setup == "passed" {
					status = "ready"
				}
				view.ProjectCheckouts[project] = HostedRunnerCheckout{Status: status, Message: checks.CheckoutMessage, FixCommand: checks.CheckoutFix}
			}
			result.Runners = append(result.Runners, view)
			sprites = append(sprites, fleetSpriteSource{runner: runner, facts: projectops.SpriteFactsForMachine(machine)})
		}
		return nil
	}
	organization := tracker.OrganizationID(s.deps.AppOrganizationID())
	var err error
	if repository, ok := s.deps.Repository.(tenantstore.SnapshotRepository); ok {
		err = repository.ReadTenantSnapshot(ctx, organization, corestore.Serving, read)
	} else if selectedProject != "" {
		return HostedFleetResponse{}, nil, operatortool.ErrServiceUnavailable
	} else {
		err = s.deps.Repository.ReadTenant(ctx, organization, corestore.Serving, read)
	}
	if err != nil {
		return HostedFleetResponse{}, nil, fmt.Errorf("read tenant fleet: %w", err)
	}
	spriteContext, cancelSprites := context.WithTimeout(ctx, 5*time.Second)
	defer cancelSprites()
	if len(sprites) == 1 {
		if err := s.hostedFleetSprite(ctx, spriteContext, credential, &result.Runners[0], sprites[0].runner, sprites[0].facts, visible); err != nil {
			return HostedFleetResponse{}, nil, fmt.Errorf("read runner sprite: %w", err)
		}
	} else if len(sprites) > 1 {
		errs := make([]error, len(sprites))
		jobs := make(chan int, len(sprites))
		for index := range sprites {
			jobs <- index
		}
		close(jobs)
		var workers sync.WaitGroup
		for range min(8, len(sprites)) {
			workers.Go(func() {
				for index := range jobs {
					source := sprites[index]
					errs[index] = s.hostedFleetSprite(ctx, spriteContext, credential, &result.Runners[index], source.runner, source.facts, visible)
				}
			})
		}
		workers.Wait()
		for _, spriteErr := range errs {
			if spriteErr != nil {
				return HostedFleetResponse{}, nil, fmt.Errorf("read runner sprite: %w", spriteErr)
			}
		}
	}
	slices.SortFunc(result.Runners, func(a, b HostedFleetRunner) int {
		return cmp.Or(cmp.Compare(a.DisplayName, b.DisplayName), cmp.Compare(a.ID, b.ID))
	})
	return result, reservations, nil
}

func RunnerFromFleetRecord(record runnerstore.FleetRecord, now time.Time, urgent runnerstore.UrgentUpdate) runnerauth.Runner {
	return runnerFromFleetRecord(record, now, urgent, false)
}

func untaggedSpriteServingAgentWork(record runnerstore.FleetRecord, hasActiveLease bool) bool {
	if hasActiveLease || len(record.Reports) > 0 {
		return true
	}
	for _, checks := range record.Checks {
		if checks.ProviderReady() {
			return true
		}
	}
	return false
}

func runnerFromFleetRecord(record runnerstore.FleetRecord, now time.Time, urgent runnerstore.UrgentUpdate, checkOnly bool) runnerauth.Runner {
	identity, machine := record.Identity, record.Machine
	runner := runnerauth.Runner{
		Binding:          runnerauth.Binding{RunnerID: identity.RunnerID, MachineID: identity.MachineID},
		CheckOnly:        checkOnly || runnerauth.HasCheckWorkerTag(identity.Tags),
		OrganizationID:   identity.OrganizationID,
		Revision:         identity.Revision,
		LastHeartbeatAt:  identity.LastHeartbeatAt,
		Hostname:         machine.Hostname,
		HostDisplayName:  machine.DisplayName,
		HostCapacity:     int(machine.Capacity),
		HostRevision:     record.HostRevision,
		ReportedCapacity: int(identity.ReportedCapacity),
		CapacityConfig:   identity.CapacityConfig,
		OS:               identity.OS,
		Architecture:     identity.Architecture,
		BackendIsolation: record.Isolation,
		Update:           record.Update.Observation,
		Problems:         slices.Clone(record.Problems),
		Operations:       slices.Clone(identity.Operations),
		Routing: runnerauth.Routing{
			ProjectRankOverrides:  maps.Clone(identity.ProjectRanks),
			UpdateRequest:         record.Update.Desired,
			CapacityRequest:       identity.CapacityRequest,
			Scope:                 identity.Scope,
			State:                 identity.State,
			DisplayName:           identity.DisplayName,
			ProjectIDs:            slices.Clone(identity.ProjectIDs),
			Tags:                  slices.Clone(identity.Tags),
			CapacityLimit:         int(identity.CapacityLimit),
			ProjectCapacityLimits: maps.Clone(identity.ProjectCapacityLimits),
			ProjectRanks:          maps.Clone(identity.ProjectRanks),
			MachineUse:            identity.MachineUse,
			IsolationTier:         identity.IsolationTier,
			HostServices:          slices.Clone(identity.HostServices),
			Availability: runnerauth.Availability{
				Timezone:     identity.Availability.Timezone,
				Windows:      slices.Clone(identity.Availability.Windows),
				WindowSlots:  maps.Clone(identity.Availability.WindowSlots),
				HardDeadline: identity.Availability.HardDeadline,
			},
		},
	}
	runner.Health = "online"
	if record.CredentialRevoked {
		runner.Health = "revoked"
	} else if !identity.ExpiresAt.After(now) || now.Before(record.CredentialCreatedAt) || record.CredentialExpiresAt != nil && !record.CredentialExpiresAt.After(now) {
		runner.Health = "expired"
	} else if now.Before(identity.LastHeartbeatAt) || !now.Before(identity.LastHeartbeatAt.Add(runnerauth.HeartbeatTimeout)) {
		runner.Health = "offline"
	}
	runner.ConnectionHealth = runner.Health
	runnerupdate.ApplyUrgentRouting(&runner, runnerupdate.UrgentUpdate{Revision: urgent.Revision, Request: urgent.Request}, machine.Version)
	runnerfleet.ApplyProblemView(&runner, machine.SpriteName, now)
	return runner
}

type tenantFleetAccount struct{ provider, shared, runner, alias string }

func tenantFleetAccountKey(runner string, report providercapacity.Report) tenantFleetAccount {
	if report.SharedAccountAlias != "" {
		return tenantFleetAccount{provider: report.Provider, shared: report.SharedAccountAlias}
	}
	return tenantFleetAccount{provider: report.Provider, runner: runner, alias: report.AccountAlias}
}

func TenantFleetProviderViews(records []runnerstore.FleetRecord, leases []runnerstore.FleetLease, now time.Time) map[string][]providercapacity.View {
	return tenantFleetProviderViews(records, leases, nil, now)
}

func tenantFleetProviderViews(records []runnerstore.FleetRecord, leases []runnerstore.FleetLease, checkOnly map[string]bool, now time.Time) map[string][]providercapacity.View {
	type account struct {
		limit, used int
		state       string
		reset       time.Time
	}
	accounts := map[tenantFleetAccount]account{}
	fresh := map[string]bool{}
	for _, record := range records {
		if record.CredentialRevoked || now.Before(record.CredentialCreatedAt) || record.CredentialExpiresAt != nil && !record.CredentialExpiresAt.After(now) || checkOnly[record.Identity.RunnerID] || runnerauth.HasCheckWorkerTag(record.Identity.Tags) {
			continue
		}
		for _, report := range record.Reports {
			key := tenantFleetAccountKey(record.Identity.RunnerID, report)
			a := accounts[key]
			a.limit = runnerfleet.ProviderConcurrencyLimit(a.limit, report.MaxConcurrent)
			state := report.State(now)
			if a.state != "exhausted" && (state == "exhausted" || a.state != "unknown") {
				a.state = state
			}
			if report.ResetAt.After(a.reset) && state == "exhausted" {
				a.reset = report.ResetAt
			}
			accounts[key] = a
			if !now.Before(report.ObservedAt) && now.Before(report.ObservedAt.Add(providercapacity.MaxAge)) {
				fresh[record.Identity.RunnerID+"\x00"+report.Provider+"\x00"+report.Backend+"\x00"+report.AccountAlias+"\x00"+report.SharedAccountAlias] = true
			}
		}
	}
	groups := map[string]map[tenantFleetAccount]bool{}
	for _, lease := range leases {
		reservation := lease.Reservation
		if reservation == nil {
			continue
		}
		key := tenantFleetAccountKey(lease.RunnerID, reservation.Report)
		if reservation.Backend == "git" && reservation.Role == "merge" {
			group := changelanding.LandingCapacityKey(lease.MachineID, string(lease.Lease.ProjectID), lease.SessionID)
			if group != "" {
				group += "/" + lease.RunnerID
				if groups[group] == nil {
					groups[group] = map[tenantFleetAccount]bool{}
				}
				if groups[group][key] {
					continue
				}
				groups[group][key] = true
			}
		}
		a := accounts[key]
		a.used++
		if !fresh[lease.RunnerID+"\x00"+reservation.Report.Provider+"\x00"+reservation.Report.Backend+"\x00"+reservation.Report.AccountAlias+"\x00"+reservation.Report.SharedAccountAlias] {
			a.limit = runnerfleet.ProviderConcurrencyLimit(a.limit, reservation.Report.MaxConcurrent)
		}
		accounts[key] = a
	}
	views := map[string][]providercapacity.View{}
	for _, record := range records {
		if checkOnly[record.Identity.RunnerID] || runnerauth.HasCheckWorkerTag(record.Identity.Tags) {
			continue
		}
		for _, report := range record.Reports {
			a := accounts[tenantFleetAccountKey(record.Identity.RunnerID, report)]
			view := providercapacity.View{Report: report, Used: a.used, State: a.state, Reason: "Declared provider concurrency is available"}
			view.MaxConcurrent = runnerfleet.ProviderConcurrencyLimit(report.MaxConcurrent, a.limit)
			ownState := report.State(now)
			if ownState == "exhausted" || ownState == "unknown" && view.State != "exhausted" {
				view.State = ownState
			}
			if a.state == "exhausted" && a.reset.After(view.ResetAt) {
				view.ResetAt = a.reset
			}
			if view.MaxConcurrent > 0 && a.used >= view.MaxConcurrent {
				view.Reason = "Shared provider concurrency is fully reserved; wait for lease release or expiry"
			} else if view.MaxConcurrent == 0 {
				view.Reason = "No provider account concurrency limit is configured; runner and host limits apply"
			}
			views[record.Identity.RunnerID] = append(views[record.Identity.RunnerID], view)
		}
	}
	return views
}

func (s *Service) readHostedRunnerHostHistoryTenant(ctx context.Context, credential hubapi.APICredential, runnerID string, from, to time.Time) ([]runneradvice.HostHour, error) {
	if runnerID == "" {
		return nil, hubapi.NativePublicInvalid("Runner ID is required for host history")
	}
	projects, err := s.deps.HostedReadableProjects(ctx, credential)
	if err != nil {
		return nil, err
	}
	if credential.HostedRole == "reporter" {
		return nil, hubapi.NativeNotFound()
	}
	err = s.deps.Repository.ReadTenant(ctx, tracker.OrganizationID(s.deps.AppOrganizationID()), corestore.Serving, func(r tenantstore.Reader) error {
		total := 0
		after := tracker.ProjectID("")
		for {
			all, err := r.Projects(ctx, after, corestore.MaxPageSize)
			if err != nil {
				return err
			}
			for _, project := range all {
				if project.DeletedAt == nil {
					total++
					if total > len(projects) {
						return hubapi.NativeNotFound()
					}
				}
			}
			if len(all) < corestore.MaxPageSize {
				break
			}
			after = all[len(all)-1].ID
		}
		if total != len(projects) {
			return hubapi.NativeNotFound()
		}
		identity, err := r.RunnerIdentity(ctx, runnerID)
		if errors.Is(err, corestore.ErrNotFound) || identity.RemovedAt != nil {
			return hubapi.NativeNotFound()
		}
		return err
	})
	if err != nil {
		return nil, err
	}
	return s.deps.ReadRunnerHostHistory(ctx, tracker.OrganizationID(s.deps.AppOrganizationID()), runnerID, from, to)
}

func hostedRunnerEditRefusal(role string, identity runnerstore.Identity, running []tracker.ProjectID, projects []BootstrapProject, manageable map[tracker.ProjectID]bool, names map[tracker.ProjectID]string) string {
	const refusal = "Runner changes need manage_runner on every allowed project and every project with running work; ask an owner or admin"
	if role != "member" {
		return refusal
	}
	required := slices.Concat(identity.ProjectIDs, running)
	if identity.Scope == "organization" {
		for _, project := range projects {
			required = append(required, tracker.ProjectID(project.ID))
		}
	} else if len(required) == 0 {
		return "An unassigned runner needs an owner or admin"
	}
	slices.Sort(required)
	for _, project := range slices.Compact(required) {
		if name, visible := names[project]; visible && !manageable[project] {
			return fmt.Sprintf("project %q (%s) lacks a manage_runner grant; ask an owner or admin", name, project)
		}
	}
	return refusal
}

func redactProviderAccountLabels(views []providercapacity.View, allow bool) []providercapacity.View {
	if allow || len(views) == 0 {
		return views
	}
	redacted := slices.Clone(views)
	for i := range redacted {
		redacted[i].AccountLabel = ""
	}
	return redacted
}
