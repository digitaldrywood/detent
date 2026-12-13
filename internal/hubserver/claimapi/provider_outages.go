package claimapi

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	minOutageProbeTTL = time.Second
	maxOutageProbeTTL = 2 * time.Hour
)

func (d HTTPDeps) ListProviderOutages(c echo.Context) error {
	list, err := d.ListOutages(c.Request().Context(), hubscope.NativeRequestScope(c))
	if err != nil {
		return d.HTTPError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, list)
}

func (d HTTPDeps) MutateProviderOutage(c echo.Context) error {
	var request tracker.ProviderOutageMutation
	if err := hubapi.DecodeAPIJSON(c, &request); err != nil {
		return d.InvalidRequest(c, err)
	}
	response, err := d.MutateOutage(c.Request().Context(), hubscope.NativeRequestScope(c), request)
	if err != nil {
		return d.HTTPError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, response)
}

func (d Deps) nowUTC() time.Time {
	if d.Now != nil {
		return d.Now().UTC()
	}
	return time.Now().UTC()
}

func (d Deps) ListProviderOutagesTenant(ctx context.Context, scope hubscope.NativeScope) (tracker.ProviderOutageList, error) {
	var rows []providercapacity.Outage
	err := d.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := d.AuthorizeAccess(ctx, r, scope, false); err != nil {
			return err
		}
		var readErr error
		rows, readErr = r.ListProviderOutages(ctx)
		return readErr
	})
	if err != nil {
		return tracker.ProviderOutageList{}, err
	}
	evaluatedAt := d.nowUTC()
	items := make([]providercapacity.Outage, 0, len(rows))
	for _, row := range rows {
		items = append(items, row.EvaluateProbe(evaluatedAt))
	}
	return tracker.ProviderOutageList{Items: items, ServerTime: evaluatedAt}, nil
}

func isSubscriptionUsageOutage(mutation tracker.ProviderOutageMutation) bool {
	billing := strings.ToLower(strings.TrimSpace(mutation.Billing))
	errorType := strings.ToLower(strings.TrimSpace(mutation.ErrorType))
	kind := strings.ToLower(strings.TrimSpace(mutation.Kind))
	if errorType == "usage_limit" && billing == "subscription" {
		return true
	}
	if kind == "subscription_window_exhausted" && billing != "metered" && billing != "api_key" {
		return true
	}
	return false
}

func (d Deps) MutateProviderOutageTenant(ctx context.Context, scope hubscope.NativeScope, mutation tracker.ProviderOutageMutation) (tracker.ProviderOutageMutationResponse, error) {
	action := strings.ToLower(strings.TrimSpace(mutation.Action))
	switch action {
	case "report", "observe_status", "credential_changed", "claim_probe", "defer_probe", "release_probe", "recover", "clear":
	default:
		return tracker.ProviderOutageMutationResponse{}, hubapi.NativePublicInvalid("Provider outage action must be report, observe_status, credential_changed, claim_probe, defer_probe, release_probe, recover or clear")
	}
	if action != "clear" {
		if err := mutation.Scope.Validate(); err != nil {
			return tracker.ProviderOutageMutationResponse{}, hubapi.NativePublicInvalid(err.Error())
		}
	}
	var (
		response  tracker.ProviderOutageMutationResponse
		persisted *providercapacity.Outage
	)
	err := d.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		persisted = nil
		response.Cleared = nil
		if err := d.AuthorizeAccess(ctx, w, scope, true); err != nil {
			return err
		}
		now := d.nowUTC()
		runnerID := strings.TrimSpace(scope.Credential.Runner.RunnerID)
		if runnerID == "" && scope.Credential.ID != "" {
			if identity, err := w.RunnerIdentityByCredential(ctx, scope.Credential.ID); err == nil {
				runnerID = identity.RunnerID
			}
		}
		outageScope := mutation.Scope.Normalize()
		probeOwner := claimstore.ProviderOutageProbeOwner{
			ClaimID:      strings.TrimSpace(mutation.ProbeClaimID),
			IssueID:      strings.TrimSpace(mutation.ProbeIssueID),
			RunnerID:     runnerID,
			LeaseID:      strings.TrimSpace(string(mutation.LeaseID)),
			FencingToken: mutation.FencingToken,
			ProbeAttempt: mutation.ProbeAttempt,
		}
		switch action {
		case "report":
			if strings.EqualFold(strings.TrimSpace(mutation.ErrorType), "transient_overload") || isSubscriptionUsageOutage(mutation) {
				return nil
			}
			observedAt := resolveObservedAt(mutation, now)
			if mutation.CapacityProbe {
				if err := validateActiveProbeLease(ctx, w, probeOwner.LeaseID, probeOwner.FencingToken, now); err != nil {
					return err
				}
				existing, found, err := w.OwnedProviderOutageProbe(ctx, outageScope, probeOwner, now)
				if err != nil {
					return err
				}
				if !found {
					return ProviderWait("provider_probe_stale", "Provider outage probe ownership has changed")
				}
				existing.Kind = strings.TrimSpace(mutation.Kind)
				existing.Reason = strings.TrimSpace(mutation.Reason)
				existing.Trigger = strings.TrimSpace(mutation.Trigger)
				existing.LastObservedAt = observedAt
				existing.ResetAt = time.Time{}
				if mutation.ResetAt != nil && !mutation.ResetAt.IsZero() {
					existing.ResetAt = mutation.ResetAt.UTC()
				}
				existing.ResumeAt = providercapacity.OutageResumeAt(existing.ResetAt, now)
				attempts := max(existing.ProbeAttempts, 1)
				existing.LastProbeAt = observedAt
				existing.LastProbeResult = cmp.Or(strings.TrimSpace(mutation.LastProbeResult), "capacity_exhausted")
				existing.LastProbeDetail = cmp.Or(strings.TrimSpace(mutation.LastProbeDetail), existing.Reason)
				delay := providercapacity.OutageProbeDelay
				if providercapacity.IsProviderOutageKind(existing.Kind) {
					delay = providercapacity.OutageProbeDelayForAttempt(attempts)
					existing.ResumeAt = now.Add(delay)
				}
				existing.NextProbeAt = providercapacity.OutageBoundedProbeAt(existing.ResumeAt, now.Add(delay), now)
				if existing.QuotaReadUnsupported && existing.NextProbeAt.Before(existing.ResumeAt) {
					existing.NextProbeAt = existing.ResumeAt
				}
				existing.UpdatedAt = now
				saved, err := w.ReportProviderOutageProbeFailure(ctx, existing, probeOwner)
				if errors.Is(err, claimstore.ErrProviderProbeNotOwned) {
					return ProviderWait("provider_probe_stale", "Provider outage probe ownership has changed")
				}
				if err != nil {
					return err
				}
				savedCopy := saved
				persisted = &savedCopy
				return nil
			}
			existing, found, err := w.ProviderOutage(ctx, outageScope)
			if err != nil {
				return err
			}
			priorLastProbeAt := existing.LastProbeAt
			priorNextProbeAt := existing.NextProbeAt
			priorResumeAt := existing.ResumeAt
			if found && observedAt.Before(existing.LastObservedAt) {
				existingCopy := existing
				persisted = &existingCopy
				return nil
			}
			if !found {
				existing = providercapacity.Outage{
					Scope:      outageScope,
					DetectedAt: observedAt,
				}
			}
			existing.Scope = outageScope
			existing.Kind = strings.TrimSpace(mutation.Kind)
			existing.Reason = strings.TrimSpace(mutation.Reason)
			existing.Trigger = strings.TrimSpace(mutation.Trigger)
			existing.LastObservedAt = observedAt
			existing.ResetAt = time.Time{}
			if mutation.ResetAt != nil && !mutation.ResetAt.IsZero() {
				existing.ResetAt = mutation.ResetAt.UTC()
			}
			existing.ResumeAt = providercapacity.OutageResumeAt(existing.ResetAt, now)
			if !existing.ProbeClaimActive(now) {
				clearProbeClaim(&existing)
				if found && !priorLastProbeAt.IsZero() && !observedAt.After(priorLastProbeAt) && !priorNextProbeAt.IsZero() {
					existing.NextProbeAt = priorNextProbeAt
					if !priorResumeAt.IsZero() {
						existing.ResumeAt = priorResumeAt
					}
				} else {
					scheduleAt := now
					if found && !priorLastProbeAt.IsZero() && scheduleAt.Before(priorLastProbeAt) {
						scheduleAt = priorLastProbeAt
					}
					delay := providercapacity.OutageProbeDelay
					if providercapacity.IsProviderOutageKind(existing.Kind) {
						delay = providercapacity.OutageProbeDelayForAttempt(existing.ProbeAttempts)
						existing.ResumeAt = scheduleAt.Add(delay)
					}
					existing.NextProbeAt = providercapacity.OutageBoundedProbeAt(existing.ResumeAt, scheduleAt.Add(delay), scheduleAt)
					if existing.QuotaReadUnsupported && existing.NextProbeAt.Before(existing.ResumeAt) {
						existing.NextProbeAt = existing.ResumeAt
					}
				}
			}
			existing.UpdatedAt = now
			saved, err := w.UpsertProviderOutage(ctx, existing)
			if err != nil {
				return err
			}
			savedCopy := saved
			persisted = &savedCopy
			return nil

		case "observe_status":
			observed, err := requiredObservedOutage(mutation, "Provider outage status observation")
			if err != nil {
				return err
			}
			existing, found, err := w.ProviderOutage(ctx, outageScope)
			if err != nil || !found {
				return err
			}
			if existing.ProbeClaimActive(now) || !matchesObservedOutage(existing, observed) {
				existingCopy := existing
				persisted = &existingCopy
				return nil
			}
			clearProbeClaim(&existing)
			existing.LastProbeAt = now
			existing.QuotaReadUnsupported = mutation.QuotaReadUnsupported
			if existing.QuotaReadUnsupported {
				if existing.NextProbeAt.Before(existing.ResumeAt) {
					existing.NextProbeAt = existing.ResumeAt
				}
			} else {
				existing.NextProbeAt = now.Add(providercapacity.OutageProbeDelay)
			}
			existing.ProbeAttempts++
			existing.LastProbeResult = cmp.Or(strings.TrimSpace(mutation.LastProbeResult), "status_unknown")
			existing.LastProbeDetail = strings.TrimSpace(mutation.LastProbeDetail)
			existing.UpdatedAt = now
			saved, updated, err := w.ObserveProviderOutageStatus(ctx, existing, observed)
			if err != nil {
				return err
			}
			if !updated {
				current, stillFound, readErr := w.ProviderOutage(ctx, outageScope)
				if readErr != nil || !stillFound {
					return readErr
				}
				currentCopy := current
				persisted = &currentCopy
				return nil
			}
			savedCopy := saved
			persisted = &savedCopy
			return nil

		case "credential_changed":
			scheduled, ok, err := w.ScheduleProviderOutageProbe(ctx, outageScope, now)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			scheduledCopy := scheduled
			persisted = &scheduledCopy
			return nil

		case "claim_probe":
			issueID := strings.TrimSpace(mutation.ProbeIssueID)
			if issueID == "" {
				return hubapi.NativePublicInvalid("Probe claim requires probe_issue_id")
			}
			leaseID := strings.TrimSpace(string(mutation.LeaseID))
			if mutation.FencingToken < 0 || (leaseID != "" && mutation.FencingToken <= 0) || (leaseID == "" && mutation.FencingToken > 0) {
				return hubapi.NativePublicInvalid("Lease-backed probe claim requires both lease_id and positive fencing_token")
			}
			ttl := providercapacity.DefaultOutageProbeTTL
			if mutation.ProbeTTLSeconds > 0 {
				ttl = time.Duration(mutation.ProbeTTLSeconds) * time.Second
				ttl = max(minOutageProbeTTL, min(ttl, maxOutageProbeTTL))
			}
			expiresAt := now.Add(ttl)
			if leaseID != "" {
				lease, err := lockProbeLease(ctx, w, leaseID)
				if err != nil {
					return err
				}
				if lease.ReleasedAt != nil || !lease.ExpiresAt.After(now) || lease.FencingToken != mutation.FencingToken {
					return ProviderWait("provider_probe_stale", "Provider outage probe lease is expired or stale")
				}
				if runnerID != "" && lease.RunnerID != nil && strings.TrimSpace(*lease.RunnerID) != "" && strings.TrimSpace(*lease.RunnerID) != runnerID {
					return ProviderWait("provider_probe_stale", "Provider outage probe lease belongs to another runner")
				}
				if scope.Project != "" && lease.ProjectID != nil && *lease.ProjectID != "" && *lease.ProjectID != scope.Project {
					return ProviderWait("provider_probe_stale", "Provider outage probe lease belongs to another project")
				}
				if scope.Project != "" && lease.IssueID > 0 {
					item, err := w.WorkItemByID(ctx, scope.Project, lease.IssueID)
					if errors.Is(err, corestore.ErrNotFound) {
						return ProviderWait("provider_probe_stale", "Provider outage probe lease work item is no longer active")
					}
					if err != nil {
						return err
					}
					if string(item.NativeID) != "" && string(item.NativeID) != issueID {
						return ProviderWait("provider_probe_stale", "Provider outage probe lease belongs to another work item")
					}
				}
				if lease.ExpiresAt.Before(expiresAt) {
					expiresAt = lease.ExpiresAt
				}
			}
			claimed, err := w.ClaimProviderOutageProbe(ctx, claimstore.ProviderOutageProbeClaim{
				Scope:        outageScope,
				IssueID:      issueID,
				RunnerID:     runnerID,
				LeaseID:      leaseID,
				FencingToken: mutation.FencingToken,
				ClaimedAt:    now,
				ExpiresAt:    expiresAt,
			})
			if errors.Is(err, claimstore.ErrProviderProbeUnavailable) {
				current, found, readErr := w.MatchingProviderOutage(ctx, outageScope)
				if readErr == nil && found {
					return ProviderWait("provider_capacity", current.EvaluateProbe(now).ProbeExplanation)
				}
				return ProviderWait("provider_capacity", "Provider outage probe is not eligible to claim")
			}
			if err != nil {
				return err
			}
			claimedCopy := claimed
			persisted = &claimedCopy
			return nil

		case "defer_probe":
			if err := validateActiveProbeLease(ctx, w, probeOwner.LeaseID, probeOwner.FencingToken, now); err != nil {
				return err
			}
			existing, found, err := w.OwnedProviderOutageProbe(ctx, outageScope, probeOwner, now)
			if err != nil {
				return err
			}
			if !found {
				return ProviderWait("provider_probe_stale", "Provider outage probe ownership has changed")
			}
			attempts := max(existing.ProbeAttempts, 1)
			delay := providercapacity.OutageProbeDelayForAttempt(attempts)
			nextProbeAt := providercapacity.OutageBoundedProbeAt(existing.ResumeAt, now.Add(delay), now)
			saved, err := w.DeferProviderOutageProbe(ctx, claimstore.ProviderOutageProbeDefer{
				Scope:           existing.Scope,
				Owner:           probeOwner,
				FailedAt:        now,
				NextProbeAt:     nextProbeAt,
				LastProbeResult: cmp.Or(strings.TrimSpace(mutation.LastProbeResult), "failed"),
				LastProbeDetail: strings.TrimSpace(mutation.LastProbeDetail),
				UpdatedAt:       now,
			})
			if errors.Is(err, claimstore.ErrProviderProbeNotOwned) {
				return ProviderWait("provider_probe_stale", "Provider outage probe ownership has changed")
			}
			if err != nil {
				return err
			}
			savedCopy := saved
			persisted = &savedCopy
			return nil

		case "release_probe":
			if err := validateActiveProbeLease(ctx, w, probeOwner.LeaseID, probeOwner.FencingToken, now); err != nil {
				return err
			}
			released, err := w.ReleaseProviderOutageProbe(ctx, outageScope, probeOwner, now)
			if errors.Is(err, claimstore.ErrProviderProbeNotOwned) {
				return ProviderWait("provider_probe_stale", "Provider outage probe ownership has changed")
			}
			if err != nil {
				return err
			}
			releasedCopy := released
			persisted = &releasedCopy
			return nil

		case "recover":
			var observed claimstore.ProviderOutageObserved
			if mutation.CapacityProbe {
				if err := validateActiveProbeLease(ctx, w, probeOwner.LeaseID, probeOwner.FencingToken, now); err != nil {
					return err
				}
				if mutation.ObservedAt != nil && !mutation.ObservedAt.IsZero() {
					observed.ObservedAt = resolveObservedAt(mutation, now)
				}
			} else {
				var err error
				observed, err = requiredObservedOutage(mutation, "Live-status provider outage recovery")
				if err != nil {
					return err
				}
			}
			deleted, found, err := w.RecoverProviderOutage(ctx, outageScope, probeOwner, observed, mutation.CapacityProbe, now)
			if errors.Is(err, claimstore.ErrProviderProbeNotOwned) {
				return ProviderWait("provider_probe_stale", "Provider outage probe ownership has changed")
			}
			if err != nil || !found {
				return err
			}
			response.Cleared = []providercapacity.Outage{deleted}
			return nil

		case "clear":
			cleared, err := w.ClearProviderOutages(ctx, mutation.ScopeFilter)
			if err != nil {
				return err
			}
			response.Cleared = cleared
			return nil
		}
		return nil
	})
	if err != nil {
		return tracker.ProviderOutageMutationResponse{}, err
	}
	evaluatedAt := d.nowUTC()
	response.ServerTime = evaluatedAt
	if persisted != nil {
		evaluated := persisted.EvaluateProbe(evaluatedAt)
		response.Outage = &evaluated
	}
	return response, nil
}

func lockProbeLease(ctx context.Context, w tenantstore.Writer, leaseID string) (leasestore.Lease, error) {
	locker, ok := w.(leasestore.FencedLeaseLocker)
	if !ok {
		return leasestore.Lease{}, hubapi.NativeRunEventStorageUnavailable()
	}
	lease, err := locker.LockLease(ctx, leaseID)
	if errors.Is(err, corestore.ErrNotFound) || errors.Is(err, tracker.ErrLeaseNotFound) {
		return leasestore.Lease{}, ProviderWait("provider_probe_stale", "Provider outage probe lease is no longer active")
	}
	if err != nil {
		return leasestore.Lease{}, err
	}
	return lease, nil
}

func validateActiveProbeLease(ctx context.Context, w tenantstore.Writer, leaseID string, fencingToken int64, now time.Time) error {
	if leaseID == "" {
		return nil
	}
	if fencingToken <= 0 {
		return ProviderWait("provider_probe_stale", "Provider outage probe lease is expired or stale")
	}
	lease, err := lockProbeLease(ctx, w, leaseID)
	if err != nil {
		return err
	}
	if lease.ReleasedAt != nil || !lease.ExpiresAt.After(now) || lease.FencingToken != fencingToken {
		return ProviderWait("provider_probe_stale", "Provider outage probe lease is expired or stale")
	}
	return nil
}

func resolveObservedAt(mutation tracker.ProviderOutageMutation, now time.Time) time.Time {
	if mutation.ObservedAt == nil || mutation.ObservedAt.IsZero() {
		return now
	}
	observedAt := mutation.ObservedAt.UTC()
	if mutation.ReportedAt != nil && !mutation.ReportedAt.IsZero() {
		age := max(mutation.ReportedAt.UTC().Sub(observedAt), 0)
		return now.Add(-age)
	}
	if observedAt.After(now) {
		return now
	}
	return observedAt
}

func clearProbeClaim(outage *providercapacity.Outage) {
	outage.ProbeClaimID = ""
	outage.ProbeIssueID = ""
	outage.ProbeRunnerID = ""
	outage.ProbeLeaseID = ""
	outage.ProbeFencingToken = 0
	outage.ProbeClaimedAt = time.Time{}
	outage.ProbeExpiresAt = time.Time{}
}

func requiredObservedOutage(mutation tracker.ProviderOutageMutation, operation string) (claimstore.ProviderOutageObserved, error) {
	if mutation.ExpectedDetectedAt == nil || mutation.ExpectedDetectedAt.IsZero() ||
		mutation.ExpectedProbeAttempts == nil || *mutation.ExpectedProbeAttempts < 0 ||
		mutation.ExpectedUpdatedAt == nil || mutation.ExpectedUpdatedAt.IsZero() {
		return claimstore.ProviderOutageObserved{}, hubapi.NativePublicInvalid(operation + " requires expected_detected_at, expected_probe_attempts and expected_updated_at")
	}
	return claimstore.ProviderOutageObserved{
		DetectedAt:       mutation.ExpectedDetectedAt.UTC(),
		ProbeAttempts:    *mutation.ExpectedProbeAttempts,
		HasProbeAttempts: true,
		UpdatedAt:        mutation.ExpectedUpdatedAt.UTC(),
	}, nil
}

func matchesObservedOutage(existing providercapacity.Outage, observed claimstore.ProviderOutageObserved) bool {
	if !observed.DetectedAt.IsZero() && !existing.DetectedAt.Equal(observed.DetectedAt) {
		return false
	}
	if observed.HasProbeAttempts && existing.ProbeAttempts != observed.ProbeAttempts {
		return false
	}
	if !observed.UpdatedAt.IsZero() && !existing.UpdatedAt.Equal(observed.UpdatedAt) {
		return false
	}
	return true
}

func ClaimTenantProviderOutageProbe(
	ctx context.Context,
	w tenantstore.Writer,
	report providercapacity.Report,
	issueID string,
	runnerID string,
	leaseID string,
	fencingToken int64,
	now time.Time,
	expiresAt time.Time,
) error {
	outage, matched, err := w.MatchingProviderOutageForReport(ctx, report)
	if err != nil || !matched {
		return err
	}
	if _, err := w.ClaimProviderOutageProbe(ctx, claimstore.ProviderOutageProbeClaim{
		Scope:        outage.Scope,
		IssueID:      issueID,
		RunnerID:     runnerID,
		LeaseID:      leaseID,
		FencingToken: fencingToken,
		ClaimedAt:    now,
		ExpiresAt:    expiresAt,
	}); err != nil {
		if errors.Is(err, claimstore.ErrProviderProbeUnavailable) {
			return ProviderWait("provider_capacity", outage.EvaluateProbe(now).ProbeExplanation)
		}
		return err
	}
	return nil
}

func RetireTenantProviderOutageProbe(
	ctx context.Context,
	w tenantstore.Writer,
	oldReport providercapacity.Report,
	keepReport *providercapacity.Report,
	issueID string,
	runnerID string,
	leaseID string,
	fencingToken int64,
	now time.Time,
) error {
	if strings.TrimSpace(leaseID) == "" || fencingToken <= 0 {
		return nil
	}
	outages, err := w.ListProviderOutagesByLease(ctx, leaseID, fencingToken)
	if err != nil {
		return err
	}
	if len(outages) == 0 {
		return nil
	}
	var (
		keepScope   providercapacity.OutageScope
		keepMatched bool
	)
	if keepReport != nil {
		keepOutage, matched, err := w.MatchingProviderOutageForReport(ctx, *keepReport)
		if err != nil {
			return err
		}
		if matched {
			keepScope = keepOutage.Scope.Normalize()
			keepMatched = true
		}
	}
	for _, outage := range outages {
		if !outage.ProbeClaimActive(now) || outage.ProbeLeaseID != leaseID || outage.ProbeFencingToken != fencingToken {
			continue
		}
		if !outage.Scope.MatchesReport(oldReport) {
			continue
		}
		if keepMatched && outage.Scope.Normalize() == keepScope {
			continue
		}
		if _, err := w.ReleaseProviderOutageProbe(ctx, outage.Scope, claimstore.ProviderOutageProbeOwner{
			IssueID:      issueID,
			RunnerID:     runnerID,
			LeaseID:      leaseID,
			FencingToken: fencingToken,
		}, now); err != nil && !errors.Is(err, claimstore.ErrProviderProbeNotOwned) {
			return err
		}
	}
	return nil
}
