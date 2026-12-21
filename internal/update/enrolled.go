package update

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/digitaldrywood/detent/internal/runnerauth"
)

const enrolledTargetRefusal = runnerauth.UpdateTargetNotApplicableReason

func (s *Scheduler) EnrolledObservation(running runnerauth.BuildEvidence) *runnerauth.UpdateObservation {
	if s == nil {
		return nil
	}
	return s.enrolledObservation(running)
}

func (s *Scheduler) EnrolledUpdate(ctx context.Context, running runnerauth.BuildEvidence, request *runnerauth.UpdateRequest) *runnerauth.UpdateObservation {
	if s == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if request == nil {
		if s.operationMu.TryLock() {
			if ctx.Err() == nil {
				if _, pending := s.restartBehindControlLocked(ctx); pending {
					s.operationMu.Unlock()
					return s.enrolledObservation(running)
				}
				s.reclaimWorkerStaging(ctx)
				s.retryEnrolledWorkerPrepareLocked(ctx)
			}
			s.refreshEnrolledDiscoveryLocked(ctx)
			observed := s.enrolledObservation(running)
			if observed.Receipt != nil && observed.Receipt.Status == "running" {
				s.mu.RLock()
				needsReceipt := s.enrolledReceipt != nil && s.enrolledReceipt.Running == nil
				s.mu.RUnlock()
				if needsReceipt {
					s.setEnrolledReceipt(observed.Receipt)
					if s.persistCurrentState() != nil {
						s.operationMu.Unlock()
						return nil
					}
				}
			}
			s.operationMu.Unlock()
		}
		return s.enrolledObservation(running)
	}
	if request.Urgent || request.FollowHub {
		s.operationMu.Lock()
	} else if !s.operationMu.TryLock() {
		return s.enrolledObservation(running)
	}
	defer s.operationMu.Unlock()
	s.mu.RLock()
	pendingVerification := !s.enrolledStateValid && needsSignedReceiptVerification(s.cfg, s.enrolledReceipt)
	s.mu.RUnlock()
	if pendingVerification {
		s.refreshEnrolledDiscoveryLocked(ctx)
	}
	observed := s.enrolledObservation(running)
	s.mu.RLock()
	stateValid := s.enrolledStateValid
	s.mu.RUnlock()
	if !stateValid {
		return observed
	}
	if s.cfg.ReportLifecycle != nil {
		return s.applyHubRequestLocked(ctx, running, request, observed)
	}
	var installed *runnerauth.BuildEvidence
	if observed.Receipt != nil {
		installed = observed.Receipt.Applied
		if installed == nil {
			installed = observed.Receipt.VerifiedTarget
		}
	}
	retry := observed.Receipt != nil && observed.Receipt.Request == *request && observed.Receipt.FailureReason != "" && observed.Receipt.FailureReason != enrolledTargetRefusal && (observed.Receipt.Status == "refused" || observed.Receipt.Status == "uncertain")
	alreadyRunning := s.alreadyRunningEnrolledTarget(request, observed)
	if observed.Receipt != nil && observed.Receipt.Request.ID == request.ID {
		if observed.Supported && observed.Receipt.Request == *request && observed.Receipt.ExecutionReady() && !observed.Running.VerifiedRelease && running.Source == "release" && strings.TrimPrefix(request.Version, "v") == strings.TrimPrefix(running.Version, "v") && s.cfg.ReserveIdle != nil {
			releaseIdle, idle := s.cfg.ReserveIdle(ctx)
			if idle {
				result, _ := s.applyEnrolledRequestLocked(ctx, running, observed.Receipt, releaseIdle)
				return result
			}
			if releaseIdle != nil {
				releaseIdle()
			}
			return observed
		}
		if (!retry || s.cfg.Now().Before(observed.Receipt.ObservedAt.Add(s.cfg.CheckInterval))) && (!alreadyRunning || observed.Receipt.Status != "refused" && observed.Receipt.Status != "uncertain") {
			return observed
		}
	}
	if request.Validate() != nil {
		return observed
	}
	if alreadyRunning {
		return s.recordAlreadyRunningEnrolledLocked(running, request, observed)
	}
	state := s.Status().State
	installedCurrent := observed.Running.VerifiedRelease || state == "restart_requested" || state == "applied" || state == "applied_restart_deferred"
	if !retry && observed.Supported && request.Release && installedCurrent && installed != nil && installed.VerifiedRelease && strings.TrimPrefix(request.Version, "v") == strings.TrimPrefix(installed.Version, "v") {
		return observed
	}
	receipt := &runnerauth.UpdateReceipt{Request: *request, Status: "refused", FailureReason: enrolledTargetRefusal, ObservedAt: s.cfg.Now().UTC()}
	repair := request.Release && strings.TrimPrefix(request.Version, "v") == strings.TrimPrefix(running.Version, "v") && running.Source == "release" && !observed.Running.VerifiedRelease
	targetMatches := retry || request.ExpectedBuildRevision == observed.Revision && (request.Version == observed.AvailableVersion || repair)
	if request.FollowHub {
		comparison, err := CompareVersions(request.Version, running.Version)
		targetMatches = err == nil && (comparison > 0 || comparison == 0 && repair) && (retry || request.ExpectedBuildRevision == observed.Revision)
	}
	if request.Urgent {
		comparison, err := CompareVersions(request.Version, running.Version)
		targetMatches = err == nil && comparison > 0
		if applied := s.Status().LastAppliedVersion; applied != "" && (!retry || applied != request.Version) {
			comparison, err = CompareVersions(request.Version, applied)
			targetMatches = targetMatches && err == nil && comparison > 0
		}
	}
	if repair {
		if applied := s.Status().LastAppliedVersion; applied != "" {
			comparison, err := CompareVersions(request.Version, applied)
			targetMatches = targetMatches && err == nil && comparison >= 0
		}
	}
	if !observed.Supported || request.Service != observed.Service || !targetMatches || !request.Release && !observed.Pending {
		if installed != nil {
			observed.Receipt = receipt
			return observed
		}
		s.setEnrolledReceipt(receipt)
		if s.persistCurrentState() != nil {
			return nil
		}
		return s.enrolledObservation(running)
	}
	result, _ := s.applyEnrolledRequestLocked(ctx, running, receipt, nil)
	return result
}

type drainInterruptKey struct{}

type routineDrainScopeKey struct{}

type RoutineDrainScope func(context.Context) (context.Context, func(error) error, error)

var ErrDrainSuperseded = errors.New("automatic update drain superseded")

func WithDrainInterrupt(ctx context.Context, allow bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, drainInterruptKey{}, allow)
}

func DrainInterruptAllowed(ctx context.Context) bool {
	if ctx == nil {
		return true
	}
	allow, ok := ctx.Value(drainInterruptKey{}).(bool)
	if !ok {
		return true
	}
	return allow
}

func WithRoutineDrainScope(ctx context.Context, scope RoutineDrainScope) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if scope == nil {
		return ctx
	}
	return context.WithValue(ctx, routineDrainScopeKey{}, scope)
}

func routineDrainScopeFromContext(ctx context.Context) RoutineDrainScope {
	if ctx == nil {
		return nil
	}
	scope, ok := ctx.Value(routineDrainScopeKey{}).(RoutineDrainScope)
	if !ok {
		return nil
	}
	return scope
}

func (s *Scheduler) applyEnrolledRequestLocked(ctx context.Context, running runnerauth.BuildEvidence, receipt *runnerauth.UpdateReceipt, releaseIdle func()) (*runnerauth.UpdateObservation, bool) {
	request := &receipt.Request
	opts := s.cfg.ApplyOptions
	opts.ExpectedVersion = request.Version
	opts.FromRelease = request.FromRelease
	opts.Urgent = request.Urgent
	opts.FollowHub = request.FollowHub
	if report := s.cfg.ReportLifecycle; report != nil {
		if s.cfg.ReserveDrain == nil {
			s.cfg.Logger.Warn("enrolled runner update drain unavailable", "request_id", request.ID, "version", request.Version)
			return s.enrolledObservation(running), false
		}
		s.updateStatus(func(status *AutoStatus) {
			status.State = "draining"
			status.LastError = ""
		})
		drainCtx := WithDrainInterrupt(ctx, request.Urgent)
		var finishDrain func(error) error
		if !request.Urgent {
			if scope := routineDrainScopeFromContext(ctx); scope != nil {
				var scopeErr error
				drainCtx, finishDrain, scopeErr = scope(drainCtx)
				if scopeErr != nil {
					if errors.Is(scopeErr, ErrDrainSuperseded) {
						return s.enrolledObservation(running), true
					}
					s.updateStatus(func(status *AutoStatus) {
						if s.cfg.Enabled {
							status.State = "scheduled"
						} else {
							status.State = "disabled"
						}
						status.LastError = scopeErr.Error()
					})
					s.cfg.Logger.Warn("enrolled runner update drain did not complete", "request_id", request.ID, "version", request.Version, "error", scopeErr)
					return s.enrolledObservation(running), false
				}
			}
		}
		releaseDrain, drainErr := s.cfg.ReserveDrain(drainCtx)
		if finishDrain != nil {
			drainErr = finishDrain(drainErr)
		}
		if drainErr == nil && ctx.Err() != nil {
			drainErr = ctx.Err()
		}
		if drainErr != nil {
			if releaseDrain != nil {
				releaseDrain()
			}
			if errors.Is(drainErr, ErrDrainSuperseded) || errors.Is(context.Cause(drainCtx), ErrDrainSuperseded) {
				return s.enrolledObservation(running), true
			}
			s.updateStatus(func(status *AutoStatus) {
				if s.cfg.Enabled {
					status.State = "scheduled"
				} else {
					status.State = "disabled"
				}
				status.LastError = drainErr.Error()
			})
			s.cfg.Logger.Warn("enrolled runner update drain did not complete", "request_id", request.ID, "version", request.Version, "error", drainErr)
			return s.enrolledObservation(running), false
		}
		releaseIdle = releaseDrain
		opts.authorizeActivation = func(ctx context.Context) error {
			return report(ctx, runnerauth.LifecycleUpdating, "", request.Version, request.ID)
		}
	}
	receipt.Status = "applying"
	receipt.FailureReason = ""
	s.setEnrolledReceipt(receipt)
	if s.persistCurrentState() != nil {
		if releaseIdle != nil {
			releaseIdle()
		}
		return nil, false
	}
	var applied Status
	var err error
	if releaseIdle != nil {
		applied, err = s.applyWithOptionsLocked(ctx, releaseIdle, opts)
	} else {
		applied, err = s.applyRequestedLocked(ctx, opts)
	}
	if err != nil || applied.Action != ActionUpdated || applied.FailureReason != "" {
		receipt.Status = "refused"
		if applied.Action == ActionUpdated {
			if current := s.enrolledObservation(running).Receipt; current != nil {
				receipt = current
			}
			receipt.Status = "uncertain"
		}
		receipt.FailureReason = applied.FailureReason
		if receipt.FailureReason == "" {
			receipt.FailureReason = "Update apply failed or was refused"
		}
		receipt.ObservedAt = s.cfg.Now().UTC()
		attrs := []any{"status", receipt.Status, "request_id", request.ID, "version", request.Version, "failure_reason", receipt.FailureReason}
		if err != nil {
			attrs = append(attrs, "error", err)
		}
		s.cfg.Logger.Warn("enrolled runner update not applied", attrs...)
		s.setEnrolledReceipt(receipt)
		if s.persistCurrentState() != nil {
			return nil, false
		}
	}
	return s.enrolledObservation(running), false
}

func (s *Scheduler) enrolledObservation(running runnerauth.BuildEvidence) *runnerauth.UpdateObservation {
	status := s.Status()
	s.mu.RLock()
	receipt := cloneEnrolledReceipt(s.enrolledReceipt)
	var verifiedRunning *runnerauth.BuildEvidence
	if s.verifiedRunning != nil {
		verified := *s.verifiedRunning
		verifiedRunning = &verified
	}
	valid := s.enrolledStateValid
	discovery := s.enrolledDiscovery
	s.mu.RUnlock()
	now := s.cfg.Now().UTC()
	running.ObservedAt = now
	if !valid {
		receipt = nil
		verifiedRunning = nil
	}
	if (receipt != nil && receipt.AdvancedFollowHubRelease() && running.Matches(*receipt.Applied)) || (verifiedRunning != nil && verifiedRunning.VerifiedRelease && running.Matches(*verifiedRunning)) {
		running.VerifiedRelease = true
		running.Source = "release"
	}
	if receipt != nil {
		if receipt.Applied == nil && receipt.VerifiedTarget != nil && running.VerifiedRelease && running.Matches(*receipt.VerifiedTarget) {
			applied := *receipt.VerifiedTarget
			applied.ObservedAt = now
			receipt.Applied = &applied
		}
		if receipt.Applied != nil && running.VerifiedRelease && running.Matches(*receipt.Applied) {
			receipt.Status = "running"
			receipt.FailureReason = ""
			if receipt.Running == nil {
				witnessed := running
				receipt.Running = &witnessed
			}
		} else if receipt.Running != nil && receipt.FailureReason == "" {
			receipt.Status = "applied"
		} else if receipt.Applied != nil && status.State == "restart_requested" {
			receipt.Status = "restart_requested"
		} else if receipt.Status == "running" || receipt.Status == "draining" && status.State != "draining" && status.State != "applying" {
			receipt.Status = "uncertain"
		}
	}
	observation := &runnerauth.UpdateObservation{
		Discovery: "unknown", Protocol: 1, Service: "detent", Supported: valid && s.cfg.Updater != nil && s.cfg.ReserveDrain != nil && s.cfg.RequestRestart != nil && (s.cfg.ReceiptStore != nil || strings.TrimSpace(s.cfg.StatePath) != ""),
		Pending: status.State == "pending_idle", AvailableVersion: status.AvailableVersion,
		Running: running, Receipt: receipt, ObservedAt: now,
	}
	if status.LastError == "" {
		if status.AvailableVersion != "" {
			observation.Discovery = "available"
		} else if status.State == "up_to_date" || discovery == "up_to_date" {
			observation.Discovery = "up_to_date"
		}
	}
	if status.LastCheckAt != nil {
		observation.AvailableObservedAt = *status.LastCheckAt
	}
	observation.Revision = observation.BuildRevision()
	return observation
}

func (s *Scheduler) setEnrolledReceipt(receipt *runnerauth.UpdateReceipt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	copy := cloneEnrolledReceipt(receipt)
	copy.RetainPreviousFailure(s.enrolledReceipt)
	s.enrolledReceipt = copy
}

func cloneEnrolledReceipt(receipt *runnerauth.UpdateReceipt) *runnerauth.UpdateReceipt {
	if receipt == nil {
		return nil
	}
	copy := *receipt
	if receipt.PreviousFailure != nil {
		previous := *receipt.PreviousFailure
		copy.PreviousFailure = &previous
	}
	if receipt.Running != nil {
		running := *receipt.Running
		copy.Running = &running
	}
	if receipt.VerifiedTarget != nil {
		target := *receipt.VerifiedTarget
		copy.VerifiedTarget = &target
	}
	if receipt.Applied != nil {
		applied := *receipt.Applied
		copy.Applied = &applied
	}
	return &copy
}

func (s *Scheduler) recordEnrolledApplied(applied Status, executionArtifact bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enrolledReceipt == nil || s.enrolledReceipt.Status != "draining" && s.enrolledReceipt.Status != "applying" {
		return
	}
	s.enrolledReceipt.ExecutionArtifact = executionArtifact
	s.enrolledReceipt.Status = "applied"
	s.enrolledReceipt.ObservedAt = s.cfg.Now().UTC()
	s.enrolledReceipt.Applied = &runnerauth.BuildEvidence{
		Version: applied.LatestVersion, Commit: enrolledCommit(applied.LatestCommit), Source: string(InstallSourceRelease), SHA256: applied.BinarySHA256,
		OS: s.cfg.RunningBuild.OS, Architecture: s.cfg.RunningBuild.Architecture, VerifiedRelease: applied.VerifiedRelease, ObservedAt: s.cfg.Now().UTC(),
	}
	if applied.ReplacementPending {
		s.enrolledReceipt.VerifiedTarget = s.enrolledReceipt.Applied
		s.enrolledReceipt.Applied = nil
		s.enrolledReceipt.Status = "uncertain"
	}
}

func (s *Scheduler) enrolledApplyOptions(opts ApplyOptions) ApplyOptions {
	if s.cfg.ReportLifecycle != nil {
		opts.ExactRelease = true
	}
	receipt, _ := s.enrolledState()
	if receipt != nil && (receipt.Status == "applying" || receipt.Status == "draining") {
		opts.ExpectedVersion = receipt.Request.Version
		opts.FromRelease = receipt.Request.FromRelease
		opts.FollowHub = receipt.Request.FollowHub
		opts.Urgent = receipt.Request.Urgent
	}
	return opts
}

func (s *Scheduler) retryEnrolledWorkerPrepareLocked(ctx context.Context) {
	if s.cfg.ReportLifecycle == nil || s.cfg.WorkerArtifacts == nil || s.cfg.WorkerArtifacts.HasPrepared() {
		return
	}
	lastCheck := s.Status().LastCheckAt
	if lastCheck != nil && s.cfg.Now().Before(lastCheck.Add(s.cfg.CheckInterval)) {
		return
	}
	checkedAt := s.cfg.Now().UTC()
	s.updateStatus(func(status *AutoStatus) {
		status.LastCheckAt = &checkedAt
	})
	if _, err := s.prepareWorkersLocked(ctx); err != nil {
		if ctx.Err() == nil {
			s.cfg.Logger.Warn("retry runner worker artifact preparation failed", "error", err)
		}
		return
	}
	if err := s.verifyEnrolledStateLocked(ctx); err != nil {
		s.cfg.Logger.Warn("verify legacy enrolled update receipt failed", "error", err)
		s.updateStatus(func(status *AutoStatus) {
			status.LastCheckAt = &checkedAt
			status.LastError = "Configured release discovery is unavailable"
			s.enrolledDiscovery = "unknown"
		})
	}
}

func (s *Scheduler) refreshEnrolledDiscoveryLocked(ctx context.Context) {
	lastCheck := s.Status().LastCheckAt
	s.mu.RLock()
	pendingVerification := !s.enrolledStateValid && needsSignedReceiptVerification(s.cfg, s.enrolledReceipt)
	discovery := s.enrolledDiscovery
	s.mu.RUnlock()
	refresh := pendingVerification && (s.cfg.ReportLifecycle != nil || !s.cfg.Enabled) && (lastCheck == nil || !s.cfg.Now().Before(lastCheck.Add(s.cfg.CheckInterval)))
	if s.cfg.ReportLifecycle != nil && pendingVerification && (discovery == "" || refresh) && s.cfg.Updater != nil {
		checkedAt := s.cfg.Now().UTC()
		s.updateStatus(func(status *AutoStatus) {
			s.enrolledDiscovery = "unknown"
			status.LastCheckAt = &checkedAt
		})
		if err := s.verifyEnrolledStateLocked(ctx); err == nil {
			s.updateStatus(func(status *AutoStatus) { status.LastError = "" })
		} else {
			s.updateStatus(func(status *AutoStatus) { status.LastError = "Configured release discovery is unavailable" })
		}
		return
	}
	if s.cfg.WorkerArtifacts == nil && (discovery == "" || refresh) && s.cfg.Updater != nil {
		s.updateStatus(func(*AutoStatus) { s.enrolledDiscovery = "unknown" })
		if !s.cfg.Enabled {
			checkedAt := s.cfg.Now().UTC()
			s.updateStatus(func(status *AutoStatus) { status.LastCheckAt = &checkedAt })
			checked, err := s.checkLocked(ctx)
			if err == nil {
				s.updateStatus(func(status *AutoStatus) {
					status.LastError = ""
					if checked.UpdateAvailable || checked.RepairAvailable {
						s.enrolledDiscovery = "available"
						status.AvailableVersion = checked.LatestVersion
					} else {
						s.enrolledDiscovery = "up_to_date"
						status.AvailableVersion = ""
					}
				})
			} else {
				s.updateStatus(func(status *AutoStatus) { status.LastError = "Configured release discovery is unavailable" })
			}
		}
	}
}

func needsSignedReceiptVerification(cfg SchedulerConfig, receipt *runnerauth.UpdateReceipt) bool {
	if receipt == nil {
		return false
	}
	if receipt.AdvancedFollowHubRelease() {
		return true
	}
	if receipt.Status != "running" || receipt.FailureReason != "" || receipt.Applied == nil || !receipt.Applied.VerifiedRelease || receipt.Running == nil || receipt.VerifiedTarget != nil {
		return false
	}
	if _, ok := cfg.Updater.(*Service); !ok {
		return false
	}
	return cfg.RunningBuild.Validate() == nil && !cfg.RunningBuild.VerifiedRelease && cfg.RunningBuild.Matches(*receipt.Applied)
}

func verifySignedEnrolledReceipt(ctx context.Context, cfg SchedulerConfig, receipt *runnerauth.UpdateReceipt) error {
	if !needsSignedReceiptVerification(cfg, receipt) {
		return nil
	}
	service, ok := cfg.Updater.(*Service)
	if !ok || cfg.RunningBuild.Validate() != nil || !cfg.RunningBuild.Matches(*receipt.Applied) || receipt.Applied.OS != service.cfg.GOOS || receipt.Applied.Architecture != service.cfg.GOARCH {
		return errors.New("enrolled receipt requires matching signed release evidence")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, defaultHTTPClientTimeout)
	defer cancel()
	release, _, err := service.publishedRelease(ctx, "v"+displayVersion(receipt.Applied.Version))
	if err != nil {
		return err
	}
	status, prepared, err := service.prepareReleaseBinary(ctx, Status{LatestVersion: displayVersion(release.TagName), LatestTag: release.TagName}, release)
	if err != nil {
		return err
	}
	staging, err := os.MkdirTemp("", "detent-update-receipt-*")
	if err != nil {
		return err
	}
	defer removeWorkerStaging(staging)
	path := filepath.Join(staging, projectName)
	identity := binaryIdentityVerifier(service.cfg.BinaryVerifier, status.LatestVersion, status.LatestCommit)
	if err := replaceBinaryNow(ctx, Replacement{Context: ctx, Target: path, Binary: prepared.binary, Mode: prepared.mode, GOOS: service.cfg.GOOS, Verify: identity, Sign: service.cfg.BinarySigner}); err != nil {
		return err
	}
	installed, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(installed)
	if status.LatestCommit != receipt.Applied.Commit || hex.EncodeToString(sum[:]) != receipt.Applied.SHA256 {
		return errors.New("advanced follow-Hub receipt does not match its signed release")
	}
	return nil
}

func (s *Scheduler) enrolledState() (*runnerauth.UpdateReceipt, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	receipt := cloneEnrolledReceipt(s.enrolledReceipt)
	if receipt == nil {
		return nil, time.Time{}
	}
	return receipt, receipt.ObservedAt
}

func enrolledCommit(commit string) string {
	if commit == "" {
		return "none"
	}
	return commit
}

func (s *Scheduler) hasPendingTarget(targetVersion string, running runnerauth.BuildEvidence, installed *runnerauth.BuildEvidence) bool {
	if applied := s.Status().LastAppliedVersion; applied != "" {
		if comparison, err := CompareVersions(targetVersion, applied); err == nil && comparison < 0 {
			return true
		}
	}
	if installed == nil {
		return false
	}
	if comparison, err := CompareVersions(targetVersion, installed.Version); err == nil && comparison < 0 {
		return true
	}
	return strings.TrimPrefix(targetVersion, "v") == strings.TrimPrefix(installed.Version, "v") && !running.Matches(*installed)
}

func (s *Scheduler) RunningBuild() runnerauth.BuildEvidence { return s.cfg.RunningBuild }

func (s *Scheduler) restoreReadyAfterAbandonedDrain(ctx context.Context, lastErr error) {
	s.updateStatus(func(status *AutoStatus) {
		if status.State == "draining" {
			if s.cfg.Enabled {
				status.State = "scheduled"
			} else {
				status.State = "disabled"
			}
		}
		if lastErr != nil {
			status.LastError = lastErr.Error()
		}
	})
	if s.cfg.ReportLifecycle != nil {
		reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := s.cfg.ReportLifecycle(reportCtx, runnerauth.LifecycleReady, "", "", ""); err != nil {
			s.cfg.Logger.Warn("report update result", "error", err)
		}
	}
}

func (s *Scheduler) RestoreReadyIfDraining(ctx context.Context) {
	if s == nil {
		return
	}
	s.operationMu.Lock()
	defer s.operationMu.Unlock()
	if s.Status().State != "draining" {
		return
	}
	s.restoreReadyAfterAbandonedDrain(ctx, nil)
}

func (s *Scheduler) applyHubRequestLocked(ctx context.Context, running runnerauth.BuildEvidence, request *runnerauth.UpdateRequest, observed *runnerauth.UpdateObservation) *runnerauth.UpdateObservation {
	if s.Status().State == "restart_requested" {
		return s.enrolledObservation(running)
	}
	wasDraining := s.Status().State == "draining"
	if request.Validate() != nil {
		if wasDraining {
			s.restoreReadyAfterAbandonedDrain(ctx, nil)
			return s.enrolledObservation(running)
		}
		return observed
	}
	if _, pending := s.restartBehindControlLocked(ctx); pending {
		return s.enrolledObservation(running)
	}
	alreadyRunning := s.alreadyRunningEnrolledTarget(request, observed)
	if receipt := observed.Receipt; receipt != nil && receipt.Request.Matches(*request) {
		if receipt.ExecutionReady() || receipt.Status == "restart_requested" || receipt.Status == "running" {
			if wasDraining && receipt.Status != "restart_requested" {
				s.restoreReadyAfterAbandonedDrain(ctx, nil)
				return s.enrolledObservation(running)
			}
			return observed
		}
		if !alreadyRunning && (receipt.Status == "refused" || receipt.Status == "uncertain") {
			if wasDraining {
				s.restoreReadyAfterAbandonedDrain(ctx, nil)
				return s.enrolledObservation(running)
			}
			return observed
		}
	}
	if alreadyRunning {
		if wasDraining {
			s.restoreReadyAfterAbandonedDrain(ctx, nil)
		}
		return s.recordAlreadyRunningEnrolledLocked(running, request, observed)
	}
	if err := s.cfg.ReportLifecycle(ctx, runnerauth.LifecycleDraining, "", request.Version, request.ID); err != nil {
		s.cfg.Logger.Warn("report update drain", "error", err)
		if wasDraining {
			s.restoreReadyAfterAbandonedDrain(ctx, err)
			return s.enrolledObservation(running)
		}
		return observed
	}
	receipt := &runnerauth.UpdateReceipt{Request: *request, Status: "applying", ObservedAt: s.cfg.Now().UTC()}
	result, superseded := s.applyEnrolledRequestLocked(ctx, running, receipt, nil)
	state := s.Status().State
	if !superseded && state != "restart_requested" && state != "applied_restart_deferred" {
		reportCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if err := s.cfg.ReportLifecycle(reportCtx, runnerauth.LifecycleReady, "", "", ""); err != nil {
			s.cfg.Logger.Warn("report update result", "error", err)
		}
	}
	return result
}

func (s *Scheduler) alreadyRunningEnrolledTarget(request *runnerauth.UpdateRequest, observed *runnerauth.UpdateObservation) bool {
	if request == nil || observed == nil {
		return false
	}
	var installed *runnerauth.BuildEvidence
	if observed.Receipt != nil {
		installed = observed.Receipt.Applied
		if installed == nil {
			installed = observed.Receipt.VerifiedTarget
		}
	}
	return observed.Supported && request.Service == observed.Service && request.Release && observed.Running.VerifiedRelease && strings.TrimPrefix(request.Version, "v") == strings.TrimPrefix(observed.Running.Version, "v") && !s.hasPendingTarget(request.Version, observed.Running, installed)
}

func (s *Scheduler) recordAlreadyRunningEnrolledLocked(running runnerauth.BuildEvidence, request *runnerauth.UpdateRequest, observed *runnerauth.UpdateObservation) *runnerauth.UpdateObservation {
	witnessed := observed.Running
	applied := observed.Running
	executionArtifact := false
	if observed.Receipt != nil && observed.Receipt.Applied != nil && observed.Running.Matches(*observed.Receipt.Applied) && observed.Receipt.Applied.VerifiedRelease {
		applied = *observed.Receipt.Applied
		executionArtifact = observed.Receipt.ExecutionArtifact
	}
	receipt := &runnerauth.UpdateReceipt{
		ExecutionArtifact: executionArtifact,
		Request:           *request,
		Status:            "running",
		Applied:           &applied,
		Running:           &witnessed,
		ObservedAt:        s.cfg.Now().UTC(),
	}
	copied := cloneEnrolledReceipt(receipt)
	s.mu.RLock()
	copied.RetainPreviousFailure(s.enrolledReceipt)
	s.mu.RUnlock()
	if s.persistStateWithReceipt(copied) != nil {
		return nil
	}
	s.mu.Lock()
	if !running.VerifiedRelease && applied.VerifiedRelease {
		verified := applied
		s.verifiedRunning = &verified
	}
	s.enrolledReceipt = copied
	s.mu.Unlock()
	return s.enrolledObservation(running)
}
