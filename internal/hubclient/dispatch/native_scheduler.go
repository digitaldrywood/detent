package dispatch

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient/claim"
	"github.com/digitaldrywood/detent/internal/isolation"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/policy"
	"github.com/digitaldrywood/detent/internal/procgroup"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
	"github.com/digitaldrywood/detent/internal/workspace"
)

type nativeClaim struct {
	lifecycle            *sync.Mutex
	lost                 bool
	releasing            bool
	landingCapacity      int
	execution            Execution
	availabilityDeadline time.Time
	source               *NativeConnector
	lease                tracker.NativeLease
	recovery             tracker.NativeRecovery
	deadline             time.Time
	serverTimeLocal      time.Time
	leaseChanged         chan struct{}
}

func (c *nativeClaim) signalLeaseChange() {
	if c.leaseChanged != nil {
		close(c.leaseChanged)
		c.leaseChanged = nil
	}
}

func (s *Scheduler) ConnectorForProject(project string) (connector.Connector, bool) {
	source := s.nativeProject(project)
	if source == nil {
		return nil, false
	}
	return source, true
}

func (s *Scheduler) ProjectAtZeroCapacity(project string) bool {
	source := s.nativeProject(project)
	return source != nil && s.client.ProjectAtZeroCapacity(source.NativeClient().ProjectID())
}

func (s *Scheduler) ObserveNativeAdmission(project string, current tracker.NativeAdmissionContext) {
	if s.client.Enrollment() == nil || s.nativeProject(project) == nil {
		return
	}
	revision := s.client.RoutingRevision()
	if revision < 1 {
		return
	}
	current.WorkflowStates = slices.Clone(current.WorkflowStates)
	current.Authors = slices.Clone(current.Authors)
	current.Assignees = slices.Clone(current.Assignees)
	current.LabelInclude = slices.Clone(current.LabelInclude)
	current.LabelExclude = slices.Clone(current.LabelExclude)
	s.mu.Lock()
	s.nativeAdmissions[project] = tracker.NativeAdmissionObservation{Context: current, RunnerRevision: revision}
	s.mu.Unlock()
}

func (s *Scheduler) Heartbeat(ctx context.Context) error {
	if s.controlPaused.Load() {
		return nil
	}
	var result error
	if s.refreshProjects != nil {
		result = s.refreshProjects(ctx, s)
	}
	var projectOwner func(context.Context, string, *runnerauth.ProjectConfigurationRequest) runnerauth.ProjectConfiguration
	if s.client.Enrolled() {
		s.mu.Lock()
		projectOwner = s.projectConfiguration
		s.mu.Unlock()
	}
	for _, source := range s.nativeProjectSnapshot() {
		if _, err := s.heartbeatNativeMachineOutcome(ctx, source, projectOwner, false, true); err != nil {
			result = errors.Join(result, err)
		}
	}
	if result == nil {
		s.mu.Lock()
		s.heartbeatRetryAfter = time.Time{}
		s.mu.Unlock()
	}
	return result
}

func (s *Scheduler) HeartbeatLivenessPending() bool {
	projects := s.nativeProjectSnapshot()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heartbeatRetryAfter.IsZero() || !s.now().Before(s.heartbeatRetryAfter) {
		return false
	}
	for _, source := range projects {
		if source == nil {
			continue
		}
		project := source.NativeClient().ProjectID()
		if s.nativeHeartbeatErrors[project] == nil && !s.nativeHeartbeats[project].IsZero() {
			return true
		}
	}
	return false
}

func (s *Scheduler) RefreshHeartbeatLiveness(ctx context.Context) error {
	if s.controlPaused.Load() || !s.HeartbeatLivenessPending() {
		return nil
	}
	var projectOwner func(context.Context, string, *runnerauth.ProjectConfigurationRequest) runnerauth.ProjectConfiguration
	if s.client.Enrolled() {
		s.mu.Lock()
		projectOwner = s.projectConfiguration
		s.mu.Unlock()
	}
	var result error
	for _, source := range s.nativeProjectSnapshot() {
		if source == nil {
			continue
		}
		project := source.NativeClient().ProjectID()
		s.mu.Lock()
		backedOff := s.nativeHeartbeatErrors[project] != nil || s.nativeHeartbeats[project].IsZero()
		s.mu.Unlock()
		if backedOff {
			continue
		}
		accepted, err := s.heartbeatNativeMachineOutcome(ctx, source, projectOwner, false, true)
		if err != nil && !accepted {
			result = errors.Join(result, err)
		}
	}
	return result
}

func (s *Scheduler) SetHeartbeatBackoff(delay time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if delay <= 0 {
		s.heartbeatRetryAfter = time.Time{}
		return
	}
	s.heartbeatRetryAfter = s.now().Add(delay)
}

func (s *Scheduler) recordNativeHeartbeatFailure(project tracker.ProjectID, err error) {
	if err == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.nativeHeartbeatErrors == nil {
		s.nativeHeartbeatErrors = make(map[tracker.ProjectID]error)
	}
	s.nativeHeartbeatErrors[project] = err
	if s.heartbeatInterval > 0 {
		provisional := s.now().Add(s.heartbeatInterval)
		if s.heartbeatRetryAfter.Before(provisional) {
			s.heartbeatRetryAfter = provisional
		}
	}
}

func (s *Scheduler) ensureNativeMachine(ctx context.Context, source *NativeConnector) error {
	return s.heartbeatNativeMachine(ctx, source, nil, true, false)
}

func isNonFatalProviderCatalogErr(requireProviderReports bool, err error) bool {
	return !requireProviderReports && errors.Is(err, providercapacity.ErrCatalogUnavailable) && !errors.Is(err, context.DeadlineExceeded)
}

func (s *Scheduler) heartbeatNativeMachine(ctx context.Context, source *NativeConnector, projectOwner func(context.Context, string, *runnerauth.ProjectConfigurationRequest) runnerauth.ProjectConfiguration, requireProviderReports bool, runtimeHeartbeat bool) error {
	_, err := s.heartbeatNativeMachineOutcome(ctx, source, projectOwner, requireProviderReports, runtimeHeartbeat)
	return err
}

func (s *Scheduler) heartbeatNativeMachineOutcome(ctx context.Context, source *NativeConnector, projectOwner func(context.Context, string, *runnerauth.ProjectConfigurationRequest) runnerauth.ProjectConfiguration, requireProviderReports bool, runtimeHeartbeat bool) (heartbeatAccepted bool, retErr error) {
	if s.controlPaused.Load() {
		return false, nil
	}
	project := source.NativeClient().ProjectID()
	s.mu.Lock()
	if s.nativeHeartbeatMu == nil {
		s.nativeHeartbeatMu = make(map[tracker.ProjectID]*sync.Mutex)
	}
	heartbeat := s.nativeHeartbeatMu[project]
	if heartbeat == nil {
		heartbeat = &sync.Mutex{}
		s.nativeHeartbeatMu[project] = heartbeat
	}
	now := s.now()
	previousConfiguration := s.configHeartbeats[project]
	s.mu.Unlock()
	var ownerView *runnerauth.ProjectConfiguration
	if projectOwner != nil && (previousConfiguration.IsZero() || !now.Before(previousConfiguration.Add(s.heartbeatInterval))) {
		supported, err := source.NativeClient().HubFeature(ctx, tracker.NativeHubProjectConfigurationCapability)
		if err != nil {
			return false, err
		}
		if supported {
			view := projectOwner(ctx, string(project), nil)
			ownerView = &view
		}
	}
	heartbeat.Lock()
	locked := true
	defer func() {
		if locked {
			heartbeat.Unlock()
		}
	}()
	now = s.now()
	s.mu.Lock()
	last := s.nativeHeartbeats[project]
	lastReportErr := s.providerReportErr[project]
	retryAfter := s.heartbeatRetryAfter
	retryErr := s.nativeHeartbeatErrors[project]
	cachedIsolationErr := s.isolationProbeErr
	isolationVerified := reportHasVerifiedTier(s.isolationProbeReport)
	cachedProviderErr := s.providerProbeErr
	providerAvailable := len(s.providerProbeReports) > 0
	owner := s.updateOwner
	runtimeHeartbeatOnly := s.updateOnHeartbeat
	s.mu.Unlock()
	if !runtimeHeartbeat && retryErr != nil && !retryAfter.IsZero() && now.Before(retryAfter) {
		heartbeat.Unlock()
		locked = false
		return false, retryErr
	}
	if !runtimeHeartbeat && cachedIsolationErr != nil && !isolationVerified && !retryAfter.IsZero() && now.Before(retryAfter) {
		heartbeat.Unlock()
		locked = false
		return false, errors.Join(orchestrator.ErrSchedulingUnavailable, cachedIsolationErr)
	}
	if !runtimeHeartbeat && cachedProviderErr != nil && !providerAvailable && !retryAfter.IsZero() && now.Before(retryAfter) {
		heartbeat.Unlock()
		locked = false
		return false, cachedProviderErr
	}
	isolationDue := cachedIsolationErr != nil && (retryAfter.IsZero() || !now.Before(retryAfter))
	providerDue := cachedProviderErr != nil && (retryAfter.IsZero() || !now.Before(retryAfter))
	if ownerView == nil && retryErr == nil && !isolationDue && !providerDue && (!requireProviderReports || lastReportErr == nil) && !last.IsZero() && now.Before(last.Add(s.heartbeatInterval)) {
		heartbeat.Unlock()
		locked = false
		if runtimeHeartbeat && runtimeHeartbeatOnly && owner != nil {
			if request := s.client.UpdateRequest(); request != nil {
				owner(ctx, request)
			}
		}
		if runtimeHeartbeat {
			var cachedErr error
			if cachedIsolationErr != nil {
				cachedErr = errors.Join(cachedErr, orchestrator.ErrSchedulingUnavailable, cachedIsolationErr)
			}
			if cachedProviderErr != nil && !isNonFatalProviderCatalogErr(requireProviderReports, cachedProviderErr) {
				cachedErr = errors.Join(cachedErr, cachedProviderErr)
			}
			if cachedErr != nil {
				return true, cachedErr
			}
		}
		return true, nil
	}
	defer func() {
		if retErr != nil && !heartbeatAccepted && !errors.Is(ctx.Err(), context.Canceled) {
			s.recordNativeHeartbeatFailure(project, retErr)
		}
	}()
	var update *runnerauth.UpdateObservation
	var updateSupported bool
	if owner != nil && s.client.Enrolled() {
		supported, err := source.NativeClient().HubFeature(ctx, tracker.NativeRunnerUpdateCapability)
		if err != nil {
			return false, err
		}
		updateSupported = supported
		if supported {
			update = owner(ctx, nil)
		}
	}
	var projectConfig *runnerauth.ProjectConfiguration
	if ownerView != nil {
		view := *ownerView
		if err := s.enrichProjectDiagnostics(ctx, source, &view, update); err != nil {
			return false, err
		}
		projectConfig = &view
	}
	var capacityConfig *runnerauth.CapacityConfig
	var capacitySupported bool
	if s.capacityConfiguration != nil && s.client.Enrolled() {
		supported, err := source.NativeClient().HubFeature(ctx, tracker.NativeRunnerCapacityCapability)
		if err != nil {
			return false, err
		}
		capacitySupported = supported
		if supported {
			capacityConfig = s.capacityConfiguration(ctx, nil)
		}
	}
	var report isolation.Report
	var problems []runnerauth.Problem
	if s.problems != nil {
		problems = s.problems()
	}
	stopProbeLiveness := func() {}
	if s.heartbeatInterval > 0 && (s.isolationReport != nil || s.providerReports != nil) {
		stopProbeLiveness = s.startProbeLivenessKeepalive(ctx, source, project, !last.IsZero())
	}
	defer func() {
		stopProbeLiveness()
	}()
	var isolationErr error
	if s.isolationReport != nil {
		var isolationProblems []runnerauth.Problem
		report, isolationProblems, isolationErr = s.probeIsolation(ctx)
		problems = append(problems, isolationProblems...)
	}
	if last.IsZero() {
		var required []string
		if s.providerReports != nil {
			required = append(required, tracker.NativeProviderCapacityCapability)
		}
		if err := source.NativeClient().Negotiate(ctx, required...); err != nil {
			return false, err
		}
	}
	var reports []providercapacity.Report
	var providerErr error
	if s.providerReports != nil {
		var providerProblems []runnerauth.Problem
		reports, providerProblems, providerErr = s.observeProviderReports(ctx)
		problems = append(problems, providerProblems...)
	}
	stopProbeLiveness()
	var localChecks *runnerauth.LocalChecks
	var repository *string
	var admission *tracker.NativeAdmissionObservation
	for name, candidate := range s.nativeProjectSnapshot() {
		if candidate != source {
			continue
		}
		s.mu.Lock()
		if current, ok := s.nativeAdmissions[name]; ok {
			admission = &current
		}
		s.mu.Unlock()
		s.mu.Lock()
		checks, ok := s.localChecks[name]
		s.mu.Unlock()
		if ok {
			localChecks = &checks
		}
		if s.checkoutRepository != nil {
			supported, err := source.NativeClient().HubFeature(ctx, tracker.NativeCheckoutRepositoryCapability)
			if err != nil {
				return false, err
			}
			if supported {
				checkout := s.checkoutRepository(name)
				repository = &checkout
			}
		}
		break
	}
	s.mu.Lock()
	s.machine.Update = update
	s.machine.CapacityConfig = capacityConfig
	if capacityConfig != nil {
		s.machine.Capacity = min(capacityConfig.RuntimeLimit, capacityConfig.ClientLimit, capacityConfig.LocalLimit)
	}
	if s.providerReports != nil {
		s.machine.ProviderReports = append([]providercapacity.Report{}, reports...)
	}
	if s.isolationReport != nil {
		s.machine.BackendIsolation = report
	}
	s.machine.Problems = problems
	machine := s.machine
	s.mu.Unlock()
	if s.availableCapacity != nil {
		machine.Capacity = max(0, min(machine.Capacity, s.availableCapacity(ctx, machine.Capacity)))
	}
	machine.ProjectConfiguration = projectConfig
	machine.LocalChecks = localChecks
	machine.Admission = admission
	machine.CheckoutRepository = repository
	if s.skills != nil {
		supported, err := source.NativeClient().HubFeature(ctx, tracker.NativeRunnerSkillsCapability)
		if err != nil {
			return false, err
		}
		if supported {
			for name, configured := range s.nativeProjectSnapshot() {
				if configured != source {
					continue
				}
				report := s.skills(name)
				if report != nil {
					machine.Skills = &report
				}
				break
			}
		}
	}
	register := s.client.Enrollment() == nil || last.IsZero()
	if !s.client.Enrolled() && localChecks != nil {
		supported, err := source.NativeClient().HubFeature(ctx, tracker.NativeLocalChecksCapability)
		if err != nil {
			return false, err
		}
		register = !supported
	}
	if err := s.sendNativeMachineHeartbeat(ctx, source, machine, register); err != nil {
		return false, err
	}
	heartbeatAccepted = true

	machine.HostMetrics = nil
	nonFatalCatalogErr := isNonFatalProviderCatalogErr(requireProviderReports, providerErr)
	s.mu.Lock()
	if s.providerReports != nil && len(s.machine.ProviderReports) > 0 {
		if declarations := s.client.ProviderCapacityDeclarations(); len(declarations) > 0 {
			s.machine.ProviderReports = providercapacity.ApplyDeclarations(s.machine.ProviderReports, declarations)
		}
	}
	delete(s.nativeHeartbeatErrors, project)
	if providerErr == nil {
		delete(s.providerReportErr, project)
	} else {
		if s.providerReportErr == nil {
			s.providerReportErr = make(map[tracker.ProjectID]error)
		}
		s.providerReportErr[project] = providerErr
	}
	s.nativeHeartbeats[project] = s.now()
	if projectConfig != nil {
		if s.configHeartbeats == nil {
			s.configHeartbeats = make(map[tracker.ProjectID]time.Time)
		}
		s.configHeartbeats[project] = s.now()
	}
	s.mu.Unlock()
	heartbeat.Unlock()
	locked = false
	if providerErr == nil || len(reports) > 0 || nonFatalCatalogErr {
		s.reconcileReleasedExecutions(ctx, source)
	}

	if projectConfig != nil {
		if request := s.client.ProjectConfigurationRequest(); request != nil && request.ProjectID == string(project) && request.RequestID != projectConfig.RequestID {
			view := projectOwner(ctx, string(project), request)
			if err := s.enrichProjectDiagnostics(ctx, source, &view, update); err != nil {
				return heartbeatAccepted, errors.Join(providerErr, err)
			}
			machine.ProjectConfiguration = &view
			heartbeat.Lock()
			err := s.sendNativeMachineHeartbeat(ctx, source, machine, false)
			heartbeat.Unlock()
			if err != nil {
				return heartbeatAccepted, errors.Join(providerErr, err)
			}
		}
	}
	if providerErr != nil && len(reports) == 0 && !nonFatalCatalogErr {
		return heartbeatAccepted, providerErr
	}
	if updateSupported && (!runtimeHeartbeatOnly || runtimeHeartbeat) {
		if request := s.client.UpdateRequest(); request != nil {
			if applied := owner(ctx, request); applied != nil && (machine.Update == nil || applied.Revision != machine.Update.Revision || !reflect.DeepEqual(applied.Receipt, machine.Update.Receipt)) {
				s.mu.Lock()
				s.machine.Update = applied
				s.mu.Unlock()
				machine.Update = applied
				heartbeat.Lock()
				err := s.sendNativeMachineHeartbeat(ctx, source, machine, false)
				heartbeat.Unlock()
				if err != nil {
					return heartbeatAccepted, err
				}
			}
		}
	}
	var appliedCapacity *runnerauth.CapacityConfig
	if capacitySupported {
		if request := s.client.CapacityRequest(); request != nil {
			appliedCapacity = s.capacityConfiguration(ctx, request)
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if appliedCapacity != nil {
		s.machine.CapacityConfig = appliedCapacity
		s.machine.Capacity = min(appliedCapacity.RuntimeLimit, appliedCapacity.ClientLimit, appliedCapacity.LocalLimit)
	}
	s.nativeHeartbeats[project] = s.now()
	var probeErr error
	if isolationErr != nil && (runtimeHeartbeat || !reportHasVerifiedTier(report)) {
		probeErr = errors.Join(probeErr, orchestrator.ErrSchedulingUnavailable, isolationErr)
	}
	if providerErr != nil && !nonFatalCatalogErr && (runtimeHeartbeat || len(reports) == 0) {
		probeErr = errors.Join(probeErr, providerErr)
	}
	return heartbeatAccepted, probeErr
}

func providerCapacityProblem(subject, output string, reportedAt time.Time) runnerauth.Problem {
	problem := runnerauth.NewProblem("backend_probe_failed")
	problem.Subject = subject
	problem.Check = "provider capacity observation"
	problem.ErrorOutput = output
	problem.ReportedAt = reportedAt
	return runnerauth.SanitizeProblem(problem)
}

func (s *Scheduler) probeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if _, hasDeadline := ctx.Deadline(); !hasDeadline && s.leaseTTL > 0 {
		return context.WithTimeout(ctx, s.leaseTTL)
	}
	return ctx, func() {}
}

func (s *Scheduler) startProbeLivenessKeepalive(ctx context.Context, source *NativeConnector, project tracker.ProjectID, registered bool) func() {
	interval := s.heartbeatInterval
	if interval <= 0 || (!registered && !s.client.Enrolled()) {
		return func() {}
	}
	keepaliveCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		timer := time.NewTimer(interval)
		defer timer.Stop()
		failedTargets := make(map[tracker.ProjectID]bool)
		for {
			select {
			case <-keepaliveCtx.Done():
				return
			case <-timer.C:
				s.mu.Lock()
				machine := s.machine
				if s.isolationReport != nil {
					machine.BackendIsolation = cloneIsolationReport(s.lastIsolation)
				} else {
					machine.BackendIsolation = cloneIsolationReport(s.machine.BackendIsolation)
				}
				if s.providerReports != nil && !registered {
					machine.ProviderReports = nil
				} else {
					machine.ProviderReports = append([]providercapacity.Report(nil), s.machine.ProviderReports...)
				}
				machine.Problems = slices.Clone(s.machine.Problems)
				s.mu.Unlock()
				if s.availableCapacity != nil {
					machine.Capacity = max(0, min(machine.Capacity, s.availableCapacity(keepaliveCtx, machine.Capacity)))
				}
				targets := s.nativeProjectSnapshot()
				if len(targets) == 0 {
					targets = map[string]*NativeConnector{"": source}
				}
				for _, target := range targets {
					targetProject := target.NativeClient().ProjectID()
					if failedTargets[targetProject] {
						continue
					}
					s.mu.Lock()
					targetBackedOff := s.nativeHeartbeatErrors[targetProject] != nil
					targetRegistered := !s.nativeHeartbeats[targetProject].IsZero()
					s.mu.Unlock()
					if targetBackedOff {
						continue
					}
					if targetProject != project && !targetRegistered && !s.client.Enrolled() {
						continue
					}
					if err := s.sendNativeMachineHeartbeat(keepaliveCtx, target, machine, false); err == nil {
						s.mu.Lock()
						s.nativeHeartbeats[targetProject] = s.now()
						s.mu.Unlock()
					} else {
						failedTargets[targetProject] = true
					}
				}
				timer.Reset(interval)
			}
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() {
			cancel()
			<-done
		})
	}
}

func (s *Scheduler) observeProviderReports(ctx context.Context) ([]providercapacity.Report, []runnerauth.Problem, error) {
	s.mu.Lock()
	if s.providerProbeErr != nil && !s.heartbeatRetryAfter.IsZero() && s.now().Before(s.heartbeatRetryAfter) {
		reports := append([]providercapacity.Report(nil), s.providerProbeReports...)
		problems := slices.Clone(s.providerProbeProblems)
		err := s.providerProbeErr
		s.mu.Unlock()
		return reports, problems, err
	}
	s.mu.Unlock()
	probeCtx, cancel := s.probeContext(ctx)
	defer cancel()
	reports, err := s.providerReports(probeCtx)
	var problems []runnerauth.Problem
	var reportErr error
	var partial *providercapacity.PartialCatalogError
	if errors.As(err, &partial) {
		var validateErr error
		if len(reports) > 0 {
			validateErr = providercapacity.Validate(reports)
		}
		if validateErr != nil {
			reports = nil
			reportErr = errors.Join(orchestrator.ErrSchedulingUnavailable, validateErr)
			problems = append(problems, providerCapacityProblem("provider_capacity", validateErr.Error(), s.now().UTC()))
		} else {
			hasTimeout := false
			for _, failure := range partial.Failures {
				if errors.Is(failure.Err, context.DeadlineExceeded) {
					hasTimeout = true
					continue
				}
				subject := "provider_capacity"
				if failure.Backend != "" {
					subject = "provider_capacity/" + failure.Backend
				}
				problems = append(problems, providerCapacityProblem(subject, fmt.Sprintf("%s: %s", providercapacity.ErrCatalogUnavailable.Error(), failure.Error()), s.now().UTC()))
			}
			if len(reports) == 0 {
				reports = nil
				reportErr = errors.Join(orchestrator.ErrSchedulingUnavailable, err)
				if len(problems) == 0 && !hasTimeout && !errors.Is(err, context.DeadlineExceeded) {
					problems = append(problems, providerCapacityProblem("provider_capacity", err.Error(), s.now().UTC()))
				}
			} else if hasTimeout {
				reportErr = errors.Join(orchestrator.ErrSchedulingUnavailable, err)
			}
		}
	} else {
		if err == nil {
			err = providercapacity.Validate(reports)
		}
		if err != nil {
			reports = nil
			reportErr = errors.Join(orchestrator.ErrSchedulingUnavailable, err)
			if !errors.Is(err, context.DeadlineExceeded) {
				problems = append(problems, providerCapacityProblem("provider_capacity", err.Error(), s.now().UTC()))
			}
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if reportErr != nil {
		if !errors.Is(ctx.Err(), context.Canceled) && (!errors.Is(reportErr, providercapacity.ErrCatalogUnavailable) || errors.Is(reportErr, context.DeadlineExceeded)) {
			if s.heartbeatInterval > 0 {
				provisional := s.now().Add(s.heartbeatInterval)
				if s.heartbeatRetryAfter.Before(provisional) {
					s.heartbeatRetryAfter = provisional
				}
			}
			s.providerProbeReports = append([]providercapacity.Report(nil), reports...)
			s.providerProbeProblems = slices.Clone(problems)
			s.providerProbeErr = reportErr
		} else {
			s.providerProbeReports = nil
			s.providerProbeProblems = nil
			s.providerProbeErr = nil
		}
		return reports, problems, reportErr
	}
	s.providerProbeReports = nil
	s.providerProbeProblems = nil
	s.providerProbeErr = nil
	return reports, problems, nil
}

func (s *Scheduler) probeIsolation(ctx context.Context) (isolation.Report, []runnerauth.Problem, error) {
	s.mu.Lock()
	if s.isolationProbeErr != nil && !s.heartbeatRetryAfter.IsZero() && s.now().Before(s.heartbeatRetryAfter) {
		report := cloneIsolationReport(s.isolationProbeReport)
		problems := slices.Clone(s.isolationProbeProblems)
		err := s.isolationProbeErr
		s.mu.Unlock()
		return report, problems, err
	}
	s.mu.Unlock()
	probeCtx, cancel := s.probeContext(ctx)
	defer cancel()
	if s.leaseHold != nil {
		release, err := s.leaseHold(probeCtx)
		if err != nil {
			slog.Default().Warn("sprite isolation probe hold unavailable", "error", err)
		} else {
			defer release()
		}
	}
	report, problems := s.isolationReport(probeCtx)
	s.mu.Lock()
	defer s.mu.Unlock()
	probeErr := probeCtx.Err()
	incomplete := slices.ContainsFunc(problems, func(p runnerauth.Problem) bool { return p.Code == "backend_probe_failed" })
	if probeErr != nil || incomplete {
		problem := runnerauth.NewProblem("backend_probe_failed")
		problem.Subject = "backend_isolation"
		problem.Check = "runner isolation probe"
		if probeErr != nil {
			problem.ErrorOutput = probeErr.Error()
		} else {
			for _, p := range problems {
				if p.Code == "backend_probe_failed" {
					problem.ErrorOutput = p.ErrorOutput
					break
				}
			}
		}
		problem.ReportedAt = s.now().UTC()
		if s.lastIsolation != nil {
			report = reuseIncompleteIsolation(report, s.lastIsolation, problems, probeErr != nil)
			s.lastIsolation = cloneIsolationReport(report)
			problem.CachedCapabilities = true
			problems = slices.DeleteFunc(problems, func(p runnerauth.Problem) bool {
				return p.Code == "backend_probe_failed"
			})
			problem.Message += " Reported capabilities combine completed checks with cached capabilities; the last complete runner isolation probe finished at " + s.lastIsolationAt.UTC().Format(time.RFC3339Nano) + "."
		} else {
			problem.Message += " No completed runner isolation probe is cached; reported capabilities contain only completed backend checks."
		}
		problems = append(problems, problem)
		var err error
		switch {
		case probeErr != nil:
			err = fmt.Errorf("runner isolation probe: %w", probeErr)
		case problem.ErrorOutput != "":
			err = fmt.Errorf("runner isolation probe incomplete: %s", problem.ErrorOutput)
		default:
			err = errors.New("runner isolation probe incomplete")
		}
		if !errors.Is(ctx.Err(), context.Canceled) {
			if s.heartbeatInterval > 0 {
				provisional := s.now().Add(s.heartbeatInterval)
				if s.heartbeatRetryAfter.Before(provisional) {
					s.heartbeatRetryAfter = provisional
				}
			}
			s.isolationProbeReport = cloneIsolationReport(report)
			s.isolationProbeProblems = slices.Clone(problems)
			s.isolationProbeErr = err
		}
		return report, problems, err
	}
	s.lastIsolation = cloneIsolationReport(report)
	s.lastIsolationAt = s.now().UTC()
	s.isolationProbeReport = nil
	s.isolationProbeProblems = nil
	s.isolationProbeErr = nil
	return report, problems, nil
}

func cloneIsolationReport(report isolation.Report) isolation.Report {
	if report == nil {
		return nil
	}
	cloned := make(isolation.Report, len(report))
	for backend, tiers := range report {
		cloned[backend] = slices.Clone(tiers)
	}
	return cloned
}

func reportHasVerifiedTier(report isolation.Report) bool {
	for _, tiers := range report {
		if len(tiers) > 0 {
			return true
		}
	}
	return false
}

func reuseIncompleteIsolation(current, cached isolation.Report, problems []runnerauth.Problem, interrupted bool) isolation.Report {
	report := make(isolation.Report, len(current)+len(cached))
	for backend, tiers := range current {
		report[backend] = slices.Clone(tiers)
	}
	for backend, tiers := range cached {
		_, observed := current[backend]
		if interrupted && !observed {
			report[backend] = []string{}
		}
		for _, tier := range tiers {
			incomplete := interrupted && !observed
			failed := false
			for _, problem := range problems {
				if problem.Subject != backend && (tier != isolation.Sandbox || problem.Subject != backend+"/sandbox") {
					continue
				}
				switch problem.Code {
				case "backend_probe_failed":
					incomplete = true
				case "backend_missing", "tier_unavailable":
					failed = true
				}
			}
			if incomplete && !failed && !slices.Contains(report[backend], tier) {
				report[backend] = append(report[backend], tier)
			}
		}
	}
	return report
}

func (s *Scheduler) reserveNativeClaim() (func(), bool) {
	if s.controlPaused.Load() {
		return nil, false
	}
	if s.client != nil && s.client.Enrolled() {
		draining := s.client.Draining()
		if draining {
			return nil, false
		}
	}
	s.mu.Lock()
	admission := s.claimAdmission
	s.mu.Unlock()
	if admission != nil {
		return admission()
	}
	return func() {}, true
}

func (s *Scheduler) claimNative(ctx context.Context, source *NativeConnector, request tracker.NativeClaim) (tracker.NativeLease, error, bool) {
	release, allowed := s.reserveNativeClaim()
	if !allowed {
		return tracker.NativeLease{}, nil, false
	}
	defer release()
	lease, err := source.NativeClient().Claim(ctx, request)
	if err == nil && (s.controlPaused.Load() || ctx.Err() != nil) {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if releaseErr := source.NativeClient().Release(cleanupCtx, lease, "released"); releaseErr != nil && !nativeLeaseLost(releaseErr) {
			return tracker.NativeLease{}, errors.Join(ctx.Err(), releaseErr), true
		}
		if err := ctx.Err(); err != nil {
			return tracker.NativeLease{}, err, true
		}
		return tracker.NativeLease{}, nil, false
	}
	return lease, err, true
}

func (s *Scheduler) fetchNativeCandidate(ctx context.Context, request orchestrator.SchedulingRequest, source *NativeConnector) ([]connector.Issue, error) {
	defer s.holdNativeFetch(ctx)()
	if err := s.PrepareProject(ctx, request.ProjectID); err != nil {
		return nil, errors.Join(orchestrator.ErrSchedulingUnavailable, err)
	}
	if err := s.ensureNativeMachine(ctx, source); err != nil {
		return nil, schedulingError(err)
	}
	if s.projectRequirementsBlocked != nil && s.projectRequirementsBlocked(request.ProjectID) {
		return nil, nil
	}
	if len(request.DispatchPriorityByState) != 0 || len(request.DispatchPriorityByLabel) != 0 || request.PrioritizeUnblockers {
		supported, err := source.NativeClient().HubFeature(ctx, tracker.NativeDispatchPriorityCapability)
		if err != nil {
			return nil, schedulingError(err)
		}
		if !supported {
			request.DispatchPriorityByState, request.DispatchPriorityByLabel, request.PrioritizeUnblockers = nil, nil, false
		}
	}
	if request.LandingCapacity > 0 {
		if err := source.NativeClient().Negotiate(ctx, tracker.NativeLandingCapacityCapability); err != nil {
			return nil, schedulingError(err)
		}
	}
	releaseAdmission, allowed := s.reserveNativeClaim()
	if !allowed {
		return nil, nil
	}
	releaseAdmission()

	session, err := s.sessionID()
	if err != nil {
		return nil, err
	}
	claimStarted := s.now()
	var availabilityDeadline time.Time
	if s.client.Enrolled() {
		availability, _, err := s.client.AvailabilityState()
		if err != nil {
			return nil, err
		}
		availabilityDeadline, err = availability.Deadline(claimStarted)
		if err != nil {
			return nil, err
		}
	}
	claimRequest := tracker.NativeClaim{
		LandingCapacity:         request.LandingCapacity,
		DispatchPriorityByState: request.DispatchPriorityByState,
		DispatchPriorityByLabel: request.DispatchPriorityByLabel,
		PrioritizeUnblockers:    request.PrioritizeUnblockers,
		PolicyID:                request.Policy.ID,
		MachineID:               s.machine.ID, SessionID: session, TTLSeconds: int64(s.leaseTTL / time.Second), ProtocolMajor: 2,
		Capabilities: []string{"native_issues", "scoped_collaboration", tracker.NativeExecutionCapability}, WorkflowStates: request.WorkflowStates,
		Authors: request.Filter.Authors, Assignees: request.Filter.Assignees, LabelInclude: request.Filter.LabelInclude, LabelExclude: request.Filter.LabelExclude,
	}
	if stop := request.LegacyPlanStop; stop != "" && request.Policy.Gates.PlanStopDigest == policy.Digest([]byte(stop)) {
		claimRequest.LegacyPlanStop = stop
		if len(claimRequest.WorkflowStates) != 0 {
			claimRequest.WorkflowStates = append(slices.Clone(claimRequest.WorkflowStates), stop)
		}
	}
	landingCapacitySupported, err := source.NativeClient().HubFeature(ctx, tracker.NativeLandingCapacityCapability)
	if err != nil {
		return nil, schedulingError(err)
	}
	if landingCapacitySupported {
		claimRequest.Capabilities = append(claimRequest.Capabilities, tracker.NativeLandingCapacityCapability)
	}
	s.mu.Lock()
	machineCapacity := s.machine.Capacity
	limit := min(max(1, request.AdmissionLimit), machineCapacity)
	s.mu.Unlock()
	if request.CandidateLimit > 0 {
		limit = min(limit, request.CandidateLimit)
	}
	leases, err := s.reconnectNativeClaims(ctx, request, source, limit)
	if err != nil {
		return nil, schedulingError(err)
	}
	var hydrated claim.Result
	preview := false
	reconnecting := len(leases) > 0
	if reconnecting {
		err = nil
	} else if len(request.Filter.Assignees) == 0 && !source.NativeClient().ClaimHint() {
		return nil, nil
	} else {
		preview = s.providerReports != nil || request.CandidateReady != nil
		combinedPreview := false
		if s.client.Enrolled() && preview {
			combinedPreview, err = source.NativeClient().HubFeature(ctx, tracker.NativeClaimPreviewCapacityCapability)
			if err != nil {
				return nil, schedulingError(err)
			}
		}
		if s.client.Enrolled() && !combinedPreview {
			file, loadErr := runnerauth.Load(s.client.IdentityFile())
			if loadErr != nil {
				return nil, schedulingError(loadErr)
			}
			var owner runnerauth.Runner
			path := "/api/v2/organizations/" + string(file.Identity.OrganizationID) + "/runners/" + file.Identity.RunnerID + "/routing"
			if err := s.client.Request(ctx, http.MethodGet, path, nil, &owner); err != nil {
				return nil, schedulingError(err)
			}
			limit = min(limit, owner.HostCapacity-owner.HostUsed, owner.RemainingCapacity(source.NativeClient().ProjectID()))
			if limit <= 0 {
				return nil, nil
			}
		}
		if preview {
			hydrated, err = s.claimPreviewCandidates(ctx, request, source, claimRequest, combinedPreview)
		} else {
			for len(leases) < limit {
				if len(leases) > 0 {
					claimRequest.SessionID, err = s.sessionID()
					if err != nil {
						break
					}
				}
				var lease tracker.NativeLease
				var admitted bool
				lease, err, admitted = s.claimNative(ctx, source, claimRequest)
				if err != nil || !admitted {
					break
				}
				leases = append(leases, lease)
			}
		}
	}
	if errors.Is(err, ErrNoClaimableWork) {
		source.NativeClient().ClaimsExhausted()
		err = nil
	}
	if nativeAdmissionCapacityFull(err) || nativeAdmissionProviderWait(err) {
		err = nil
	}
	if preview {
		if err != nil {
			return nil, schedulingError(err)
		}
	} else {
		hydrated, err = claim.Hydrate(ctx, nativeAdmissionSource{scheduler: s, source: source}, leases, reconnecting, err)
		if err != nil {
			return nil, err
		}
	}
	issues := make([]connector.Issue, 0, len(hydrated.Candidates))
	claims := make([]nativeClaim, 0, len(hydrated.Candidates))
	for _, candidate := range hydrated.Candidates {
		issues = append(issues, candidate.Issue)
		claims = append(claims, nativeClaim{landingCapacity: request.LandingCapacity, availabilityDeadline: availabilityDeadline, source: source, lease: candidate.Lease, recovery: candidate.Recovery, deadline: nativeLeaseDeadline(claimStarted, candidate.Lease), serverTimeLocal: claimStarted})
	}
	if hydrated.Degraded != nil {
		slog.Default().Warn("native candidate fetch degraded", "project_id", source.NativeClient().ProjectID(), "retained", len(claims), "error", hydrated.Degraded)
	}
	s.mu.Lock()
	for _, claim := range claims {
		issueID := string(claim.recovery.Issue.WorkItemID)
		s.claims[issueID] = nativeTrackerLease(claim.lease)
		previous := s.nativeClaims[issueID]
		previous.signalLeaseChange()
		s.nativeClaims[issueID] = claim
		s.claimPolicies[issueID] = claimPolicy{project: request.ProjectID, descriptor: request.Policy}
		claim.source.NativeClient().Transport().RememberLease(claim.source.NativeClient().Scope(), tracker.NativeWorkItemID(issueID), claim.lease)
	}
	s.mu.Unlock()
	return issues, nil
}

func (s *Scheduler) reconcileReleasedExecutions(ctx context.Context, source *NativeConnector) {
	if s.client.Enrollment() == nil || s.releasedStopped == nil {
		return
	}
	file, err := runnerauth.Load(s.client.IdentityFile())
	if err != nil {
		slog.Default().Warn("released execution reconciliation skipped", "project_id", source.NativeClient().ProjectID(), "error", fmt.Errorf("load runner identity: %w", err))
		return
	}
	released := s.client.ReleasedExecutions(file.Identity.RunnerID)
	for _, reference := range released {
		if reference.ProjectID != source.NativeClient().ProjectID() {
			continue
		}
		if err := s.reconcileReleasedExecution(ctx, source, file.Identity, reference); err != nil {
			slog.Default().Warn("released execution reconciliation failed", "project_id", source.NativeClient().ProjectID(), "work_item_id", reference.WorkItemID, "attempt_id", reference.AttemptID, "error", err)
		}
	}
}

func (s *Scheduler) reconcileReleasedExecution(ctx context.Context, source *NativeConnector, identity runnerauth.Identity, reference runnerauth.ReleasedExecution) error {
	path, err := nativeItemPath(reference.WorkItemID)
	if err != nil {
		return fmt.Errorf("item path: %w", err)
	}
	var attempt tracker.NativeAttempt
	if err := source.NativeClient().Transport().Request(ctx, http.MethodGet, source.NativeClient().Scope()+path+"/attempts/"+reference.AttemptID+"?view=cleanup", nil, &attempt); err != nil {
		return fmt.Errorf("read attempt: %w", err)
	}
	if attempt.AttemptID != reference.AttemptID || attempt.MachineID != identity.MachineID || attempt.RunnerID != identity.RunnerID || attempt.ClaimReleasedAt == nil || attempt.CleanupAcknowledgedAt != nil || attempt.Identity == nil || attempt.Outcome != "" && attempt.Outcome != "interrupted" && attempt.Outcome != "cancelled" || attempt.Runtime == nil || attempt.Runtime.WorkerLaunch == nil {
		return nil
	}
	launch := attempt.Runtime.WorkerLaunch
	if launch.PID <= 0 || launch.GroupID <= 0 || launch.ProcessStart.IsZero() {
		return nil
	}
	s.mu.Lock()
	claim, known := s.nativeClaims[string(reference.WorkItemID)]
	s.mu.Unlock()
	if known && claim.lease.ID == attempt.LeaseID {
		return nil
	}
	observations, err := procgroup.Observe([]procgroup.Identity{{PID: launch.PID, GroupID: launch.GroupID, StartedAt: launch.ProcessStart}})
	if err != nil {
		return fmt.Errorf("observe worker: %w", err)
	}
	if len(observations) != 1 || !observations[0].GroupObserved || observations[0].Alive || observations[0].Stale {
		return nil
	}
	stopped, err := s.releasedStopped(ctx, reference.WorkItemID, attempt)
	if err != nil {
		return fmt.Errorf("check providers stopped: %w", err)
	}
	if !stopped {
		return nil
	}
	if s.hubProcessReceipts {
		stopped, err := source.NativeClient().ReleasedProvidersStopped(ctx, attempt.AttemptID)
		if err != nil {
			return fmt.Errorf("observe Hub provider processes: %w", err)
		}
		if !stopped {
			return nil
		}
	}
	if s.retireReleasedScratch != nil {
		if launch.ScratchRoot == "" {
			return nil
		}
		owner := workspace.AttemptWorkspace{Organization: string(identity.OrganizationID), Project: string(reference.ProjectID), Attempt: attempt.AttemptID}
		retired, err := s.retireReleasedScratch(ctx, owner, launch.ScratchRoot)
		if err != nil {
			return fmt.Errorf("retire released attempt scratch: %w", err)
		}
		if !retired {
			return nil
		}
	}
	if err := cancelNativeReleasedAttempt(ctx, source.NativeClient(), reference.WorkItemID, attempt); err != nil {
		return fmt.Errorf("acknowledge released attempt: %w", err)
	}
	return nil
}

func (s *Scheduler) reconnectNativeClaims(ctx context.Context, request orchestrator.SchedulingRequest, source *NativeConnector, limit int) ([]tracker.NativeLease, error) {
	if limit <= 0 || s.client.Enrollment() == nil {
		return nil, nil
	}
	slots := s.client.ClaimSlots()
	file, err := runnerauth.Load(s.client.IdentityFile())
	if err != nil {
		return nil, err
	}
	pending := false
	s.mu.Lock()
	for _, slot := range slots {
		if slot.RunnerID != file.Identity.RunnerID {
			continue
		}
		known := false
		for _, claim := range s.nativeClaims {
			if claim.lease.ID == slot.ID {
				known = true
				break
			}
		}
		pending = pending || !known
	}
	s.mu.Unlock()
	if !pending {
		return nil, nil
	}
	var owner runnerauth.Runner
	path := "/api/v2/organizations/" + string(file.Identity.OrganizationID) + "/runners/" + file.Identity.RunnerID + "/routing"
	if err := s.client.Request(ctx, http.MethodGet, path, nil, &owner); err != nil {
		return nil, err
	}
	var leases []tracker.NativeLease
	for _, held := range owner.Leases {
		if held.ProjectID != source.NativeClient().ProjectID() || held.Policy.ID != request.Policy.ID || len(held.Exclusions) != 0 {
			continue
		}
		s.mu.Lock()
		_, adopted := s.nativeClaims[string(held.WorkItemID)]
		s.mu.Unlock()
		if adopted {
			continue
		}
		recovery, err := source.NativeClient().Recovery(ctx, held.WorkItemID)
		if err != nil {
			return nil, err
		}
		if recovery.ContinuationEligible == nil {
			return nil, ErrUnavailable
		}
		interrupted := false
		for _, attempt := range recovery.Attempts {
			if attempt.LeaseID != held.ID || attempt.FencingToken != held.FencingToken {
				continue
			}
			interrupted = interrupted || attempt.Status == "interrupted"
			adopted = adopted || attempt.Status != "running" && attempt.Status != "interrupted"
		}
		if adopted {
			continue
		}
		candidate := issueFromNative(recovery.Issue)
		if request.CandidateKnownWait != nil && request.CandidateKnownWait(candidate) ||
			request.CandidateReady != nil && !request.CandidateReady(ctx, candidate) {
			continue
		}
		renewable := *recovery.ContinuationEligible
		if renewable && !interrupted {
			renewable, err = s.nativeClaimRenewable(ctx, nativeClaim{source: source, lease: tracker.NativeLease{ID: held.ID, WorkItemID: held.WorkItemID, FencingToken: held.FencingToken}, recovery: recovery, deadline: held.ExpiresAt})
			if err != nil {
				return nil, err
			}
		}
		if !renewable {
			if err := source.NativeClient().ReleaseAttempt(ctx, tracker.NativeLease{ID: held.ID, FencingToken: held.FencingToken}, "cancelled", true); err != nil && !nativeLeaseLost(err) {
				return nil, err
			}
			continue
		}
		lease, err := source.NativeClient().Renew(ctx, tracker.NativeLease{ID: held.ID, FencingToken: held.FencingToken}, int64(s.leaseTTL/time.Second))
		if nativeLeaseLost(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		leases = append(leases, lease)
		if len(leases) == limit {
			break
		}
	}
	return leases, nil
}

func (s *Scheduler) renewNativeClaim(ctx context.Context, issueID string, claim nativeClaim, landingCapacity int) (orchestrator.Claimed, error) {
	s.mu.Lock()
	pinned := s.claimPolicies[issueID]
	s.mu.Unlock()
	if claim.lost || pinned.descriptor.ID != claim.lease.PolicyID || s.nativeProject(pinned.project) != claim.source {
		return orchestrator.Claimed{}, s.nativeClaimError(ctx, issueID, claim.lease.FencingToken, orchestrator.ErrSchedulingClaimLost)
	}
	renewable, err := s.nativeClaimRenewable(ctx, claim)
	if err != nil {
		return orchestrator.Claimed{}, s.nativeClaimError(ctx, issueID, claim.lease.FencingToken, err)
	}
	if !renewable {
		return orchestrator.Claimed{}, s.nativeClaimError(ctx, issueID, claim.lease.FencingToken, orchestrator.ErrSchedulingClaimLost)
	}
	renewStarted := s.now()
	lease, err := claim.source.NativeClient().RenewCapacity(ctx, claim.lease, int64(s.leaseTTL/time.Second), landingCapacity)
	if err != nil {
		return orchestrator.Claimed{}, s.nativeClaimError(ctx, issueID, claim.lease.FencingToken, err)
	}
	renewed, ok := s.applyNativeLeaseRenewal(issueID, renewStarted, claim.lease, lease, false)
	if !ok {
		return orchestrator.Claimed{}, orchestrator.ErrSchedulingClaimLost
	}
	return renewed, nil
}

func (s *Scheduler) applyNativeLeaseRenewal(issueID string, started time.Time, expected, lease tracker.NativeLease, allowReplacement bool) (orchestrator.Claimed, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	current, found := s.nativeClaims[issueID]
	if !found || current.lost {
		return orchestrator.Claimed{}, false
	}
	if current.lease.FencingToken != expected.FencingToken {
		if !allowReplacement {
			return orchestrator.Claimed{}, false
		}
		claimed := claimedIssue(connector.Issue{ID: issueID}, nativeTrackerLease(current.lease))
		claimed.LocalLeaseDeadline = current.deadline
		return claimed, true
	}
	if current.lease.ID != lease.ID || current.lease.FencingToken != lease.FencingToken {
		return orchestrator.Claimed{}, false
	}
	if !current.deadline.IsZero() && !s.now().Before(current.deadline) {
		current.lost = true
		current.signalLeaseChange()
		s.nativeClaims[issueID] = current
		return orchestrator.Claimed{}, false
	}
	if current.lease.RenewedAt.After(lease.RenewedAt) {
		lease = current.lease
	} else {
		current.signalLeaseChange()
		current.lease = lease
		current.deadline = nativeLeaseDeadline(started, lease)
		current.serverTimeLocal = started
		s.nativeClaims[issueID] = current
	}
	s.claims[issueID] = nativeTrackerLease(lease)
	claimed := claimedIssue(connector.Issue{ID: issueID}, nativeTrackerLease(lease))
	claimed.LocalLeaseDeadline = current.deadline
	return claimed, true
}

func isDefinitiveAuthorityLoss(err error) bool {
	var apiErr *APIError
	lostAuthority := errors.As(err, &apiErr) && apiErr != nil &&
		(apiErr.Code == "policy_mismatch" || apiErr.Code == "selector_no_match")
	return nativeAuthorityLost(err) || lostAuthority || errors.Is(err, runner.ErrExecutionAuthorityUnavailable)
}

func (s *Scheduler) nativeClaimRenewable(ctx context.Context, claim nativeClaim) (bool, error) {
	var observation *tracker.NativeRuntimeObservation
	localWorker := false
	if execution := claim.execution; execution != nil {
		state, err := execution.ClaimState(ctx)
		if errors.Is(err, orchestrator.ErrSchedulingClaimAwaitingDelivery) && !s.now().Before(claim.deadline) {
			return false, nil
		}
		if state.Override < 0 && errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
			return false, errors.Join(orchestrator.ErrSchedulingClaimLost, err)
		}
		if errors.Is(err, runner.ErrProviderSessionUnretired) && !s.now().Before(claim.deadline) {
			if _, validateErr := claim.source.NativeClient().ValidateLease(ctx, claim.lease); validateErr != nil {
				return false, validateErr
			}
		}
		if err != nil || state.Override != 0 {
			return state.Override > 0, err
		}
		localWorker, observation = state.LocalWorker, state.Observation
	}
	if observation == nil {
		for _, attempt := range claim.recovery.Attempts {
			if attempt.LeaseID == claim.lease.ID && attempt.FencingToken == claim.lease.FencingToken {
				observation = attempt.Runtime
				break
			}
		}
	}
	if observation == nil {
		return claim.deadline.IsZero() || s.now().Before(claim.deadline), nil
	}
	if observation.Phase == "completed" {
		return false, nil
	}
	if localWorker && observation.WorkerLaunch != nil {
		return false, nil
	}
	if !observation.HeartbeatAt.IsZero() {
		return s.now().Sub(observation.HeartbeatAt) < s.leaseTTL, nil
	}
	if observation.LocalAttemptID == 0 || observation.Generation == 0 {
		return claim.deadline.IsZero() || s.now().Before(claim.deadline), nil
	}
	return false, nil
}

func (s *Scheduler) nativeClaimError(ctx context.Context, issueID string, token tracker.FencingToken, err error) error {
	if isDefinitiveAuthorityLoss(err) {
		if s.invalidateNativeClaim(ctx, issueID, token, err) {
			return errors.Join(orchestrator.ErrSchedulingClaimLost, runner.ErrExecutionAuthorityUnavailable, err)
		}
		return errors.Join(orchestrator.ErrSchedulingClaimLost, err)
	}
	return err
}

func (s *Scheduler) invalidateNativeClaim(ctx context.Context, issueID string, token tracker.FencingToken, cause error) bool {
	s.mu.Lock()
	if current, ok := s.nativeClaims[issueID]; ok && current.lease.FencingToken == token {
		current.lost = true
		current.signalLeaseChange()
		s.nativeClaims[issueID] = current
		if execution := current.execution; execution != nil && execution.OwnsWork() {
			s.mu.Unlock()
			execution.Cancel(errors.Join(runner.ErrExecutionAuthorityUnavailable, cause))
			return true
		}
		s.mu.Unlock()
		if err := current.source.NativeClient().ReleaseAttempt(ctx, current.lease, "cancelled", true); err != nil && !nativeLeaseLost(err) {
			slog.Default().Warn("native claim release unavailable", "work_item_id", issueID, "error", err)
			return true
		}
		s.mu.Lock()
		if successor, ok := s.nativeClaims[issueID]; !ok || successor.lease.ID != current.lease.ID || successor.lease.FencingToken != token {
			s.mu.Unlock()
			return false
		}
		current.source.NativeClient().SlotFreed()
		delete(s.claims, issueID)
		delete(s.nativeClaims, issueID)
		delete(s.claimPolicies, issueID)
	}
	s.mu.Unlock()
	return false
}

func (s *Scheduler) ForgetClaim(issueID string) {
	s.mu.Lock()
	claim, ok := s.nativeClaims[issueID]
	s.mu.Unlock()
	if ok {
		s.invalidateNativeClaim(context.Background(), issueID, claim.lease.FencingToken, orchestrator.ErrSchedulingClaimLost)
	}
}

func (s *Scheduler) cleanupNativeClaim(ctx context.Context, issueID string, token tracker.FencingToken) {
	s.mu.Lock()
	claim, ok := s.nativeClaims[issueID]
	s.mu.Unlock()
	if ok && claim.lost && claim.lease.FencingToken == token {
		s.invalidateNativeClaim(ctx, issueID, token, orchestrator.ErrSchedulingClaimLost)
	}
}

// NativeClient returns the hub client the scheduler built for a configured
// native project. The workspace lane claims through the same client the issue
// lane does, so the two share one connection pool and one registered machine
// rather than the runner opening a second identity for the same hub.
func (s *Scheduler) NativeClient(project string) (*NativeClient, bool) {
	if s == nil {
		return nil, false
	}
	source := s.nativeProject(project)
	if source == nil || source.NativeClient() == nil {
		return nil, false
	}
	return source.NativeClient(), true
}

// MachineID is the machine identity this scheduler registers and claims under.
// The workspace lane claims under the same one: a
// workspace's owner tuple on the machine, and a retained worktree may only be
// served by the machine that produced it.
func (s *Scheduler) MachineID() tracker.MachineID {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.machine.ID
}

func (s *Scheduler) CommitIdentity() workspace.CommitIdentity {
	s.mu.Lock()
	defer s.mu.Unlock()
	return workspace.CommitIdentity{Name: "Detent runner", Email: string(s.machine.ID) + "@runners.detent.invalid"}
}

func (s *Scheduler) ReportCommitPolicy(project string, report workspace.CommitReport) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.localChecks == nil {
		s.localChecks = make(map[string]runnerauth.LocalChecks)
	}
	checks := s.localChecks[project]
	checks.CommitName = report.Identity.Name
	checks.CommitEmail = report.Identity.Email
	checks.CommitSigning = report.Signing
	s.localChecks[project] = checks
}
