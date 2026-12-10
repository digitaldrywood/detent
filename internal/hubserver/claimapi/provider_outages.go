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
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	minOutageProbeTTL = time.Second
	maxOutageProbeTTL = 2 * time.Hour
)

func (d HTTPDeps) ListProviderOutages(c echo.Context) error {
	now := d.Now().UTC()
	list, err := d.ListOutages(c.Request().Context(), hubscope.NativeRequestScope(c), now)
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
	now := d.Now().UTC()
	response, err := d.MutateOutage(c.Request().Context(), hubscope.NativeRequestScope(c), request, now)
	if err != nil {
		return d.HTTPError(c, err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, response)
}

func (d Deps) ListProviderOutagesTenant(ctx context.Context, scope hubscope.NativeScope, now time.Time) (tracker.ProviderOutageList, error) {
	items := []providercapacity.Outage{}
	err := d.Repository.ReadTenant(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := d.AuthorizeAccess(ctx, r, scope, false); err != nil {
			return err
		}
		rows, err := r.ListProviderOutages(ctx)
		if err != nil {
			return err
		}
		items = make([]providercapacity.Outage, 0, len(rows))
		for _, row := range rows {
			items = append(items, row.EvaluateProbe(now))
		}
		return nil
	})
	if err != nil {
		return tracker.ProviderOutageList{}, err
	}
	return tracker.ProviderOutageList{Items: items, ServerTime: now}, nil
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

func (d Deps) MutateProviderOutageTenant(ctx context.Context, scope hubscope.NativeScope, mutation tracker.ProviderOutageMutation, now time.Time) (tracker.ProviderOutageMutationResponse, error) {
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
	var response tracker.ProviderOutageMutationResponse
	response.ServerTime = now
	err := d.Repository.WriteTenant(ctx, scope.Organization, corestore.Serving, func(w tenantstore.Writer) error {
		if err := d.AuthorizeAccess(ctx, w, scope, true); err != nil {
			return err
		}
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
			observedAt := now
			if mutation.ObservedAt != nil && !mutation.ObservedAt.IsZero() && !mutation.ObservedAt.After(now) {
				observedAt = mutation.ObservedAt.UTC()
			}
			readOutage := w.ProviderOutage
			if mutation.CapacityProbe {
				readOutage = w.MatchingProviderOutage
			}
			existing, found, err := readOutage(ctx, outageScope)
			if err != nil {
				return err
			}
			priorLastProbeAt := existing.LastProbeAt
			priorNextProbeAt := existing.NextProbeAt
			priorResumeAt := existing.ResumeAt
			if !mutation.CapacityProbe && found && observedAt.Before(existing.LastObservedAt) {
				evaluated := existing.EvaluateProbe(now)
				response.Outage = &evaluated
				return nil
			}
			if mutation.CapacityProbe {
				if !found {
					return ProviderWait("provider_probe_stale", "Provider outage probe ownership has changed")
				}
				if err := validateActiveProbeLease(ctx, w, probeOwner.LeaseID, probeOwner.FencingToken, now); err != nil {
					return err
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
				existing.ResumeAt = providercapacity.OutageResumeAt(existing.ResetAt, observedAt)
				if mutation.ResumeAt != nil && !mutation.ResumeAt.IsZero() {
					existing.ResumeAt = mutation.ResumeAt.UTC()
				}
				attempts := max(existing.ProbeAttempts, 1)
				existing.LastProbeAt = observedAt
				existing.LastProbeResult = cmp.Or(strings.TrimSpace(mutation.LastProbeResult), "capacity_exhausted")
				existing.LastProbeDetail = cmp.Or(strings.TrimSpace(mutation.LastProbeDetail), existing.Reason)
				delay := providercapacity.OutageProbeDelay
				if providercapacity.IsProviderOutageKind(existing.Kind) {
					delay = providercapacity.OutageProbeDelayForAttempt(attempts)
					existing.ResumeAt = observedAt.Add(delay)
				}
				existing.NextProbeAt = providercapacity.OutageBoundedProbeAt(existing.ResumeAt, observedAt.Add(delay), observedAt)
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
				evaluated := saved.EvaluateProbe(now)
				response.Outage = &evaluated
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
			existing.ResumeAt = providercapacity.OutageResumeAt(existing.ResetAt, observedAt)
			if mutation.ResumeAt != nil && !mutation.ResumeAt.IsZero() {
				existing.ResumeAt = mutation.ResumeAt.UTC()
			}
			if !existing.ProbeClaimActive(now) {
				clearProbeClaim(&existing)
				scheduleAt := observedAt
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
				if found && !priorLastProbeAt.IsZero() && !observedAt.After(priorLastProbeAt) {
					if !priorNextProbeAt.IsZero() && existing.NextProbeAt.Before(priorNextProbeAt) {
						existing.NextProbeAt = priorNextProbeAt
					}
					if !priorResumeAt.IsZero() && existing.ResumeAt.Before(priorResumeAt) {
						existing.ResumeAt = priorResumeAt
					}
				}
			}
			existing.UpdatedAt = now
			saved, err := w.UpsertProviderOutage(ctx, existing)
			if err != nil {
				return err
			}
			evaluated := saved.EvaluateProbe(now)
			response.Outage = &evaluated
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
				evaluated := existing.EvaluateProbe(now)
				response.Outage = &evaluated
				return nil
			}
			observedAt := now
			if mutation.ObservedAt != nil && !mutation.ObservedAt.IsZero() && !mutation.ObservedAt.After(now) {
				observedAt = mutation.ObservedAt.UTC()
			}
			clearProbeClaim(&existing)
			existing.LastProbeAt = observedAt
			existing.QuotaReadUnsupported = mutation.QuotaReadUnsupported
			if existing.QuotaReadUnsupported {
				if existing.NextProbeAt.Before(existing.ResumeAt) {
					existing.NextProbeAt = existing.ResumeAt
				}
			} else {
				existing.NextProbeAt = observedAt.Add(providercapacity.OutageProbeDelay)
			}
			if mutation.NextProbeAt != nil && !mutation.NextProbeAt.IsZero() {
				existing.NextProbeAt = mutation.NextProbeAt.UTC()
				if existing.QuotaReadUnsupported && existing.NextProbeAt.Before(existing.ResumeAt) {
					existing.NextProbeAt = existing.ResumeAt
				}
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
				evaluated := current.EvaluateProbe(now)
				response.Outage = &evaluated
				return nil
			}
			evaluated := saved.EvaluateProbe(now)
			response.Outage = &evaluated
			return nil

		case "credential_changed":
			scheduled, ok, err := w.ScheduleProviderOutageProbe(ctx, outageScope, now)
			if err != nil {
				return err
			}
			if !ok {
				return nil
			}
			evaluated := scheduled.EvaluateProbe(now)
			response.Outage = &evaluated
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
				lease, err := w.Lease(ctx, leaseID)
				if errors.Is(err, corestore.ErrNotFound) {
					return ProviderWait("provider_probe_stale", "Provider outage probe lease is no longer active")
				}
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
			evaluated := claimed.EvaluateProbe(now)
			response.Outage = &evaluated
			return nil

		case "defer_probe":
			if err := validateActiveProbeLease(ctx, w, probeOwner.LeaseID, probeOwner.FencingToken, now); err != nil {
				return err
			}
			existing, found, err := w.MatchingProviderOutage(ctx, outageScope)
			if err != nil {
				return err
			}
			if !found {
				return ProviderWait("provider_probe_stale", "Provider outage probe ownership has changed")
			}
			failedAt := now
			if mutation.ObservedAt != nil && !mutation.ObservedAt.IsZero() && !mutation.ObservedAt.After(now) {
				failedAt = mutation.ObservedAt.UTC()
			}
			attempts := max(existing.ProbeAttempts, 1)
			delay := providercapacity.OutageProbeDelayForAttempt(attempts)
			nextProbeAt := providercapacity.OutageBoundedProbeAt(existing.ResumeAt, failedAt.Add(delay), failedAt)
			saved, err := w.DeferProviderOutageProbe(ctx, claimstore.ProviderOutageProbeDefer{
				Scope:           outageScope,
				Owner:           probeOwner,
				FailedAt:        failedAt,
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
			evaluated := saved.EvaluateProbe(now)
			response.Outage = &evaluated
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
			evaluated := released.EvaluateProbe(now)
			response.Outage = &evaluated
			return nil

		case "recover":
			var observed claimstore.ProviderOutageObserved
			if mutation.CapacityProbe {
				if err := validateActiveProbeLease(ctx, w, probeOwner.LeaseID, probeOwner.FencingToken, now); err != nil {
					return err
				}
				if mutation.ObservedAt != nil && !mutation.ObservedAt.After(now) {
					observed.ObservedAt = mutation.ObservedAt.UTC()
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
	return response, nil
}

func validateActiveProbeLease(ctx context.Context, w tenantstore.Writer, leaseID string, fencingToken int64, now time.Time) error {
	if leaseID == "" {
		return nil
	}
	if fencingToken <= 0 {
		return ProviderWait("provider_probe_stale", "Provider outage probe lease is expired or stale")
	}
	lease, err := w.Lease(ctx, leaseID)
	if errors.Is(err, corestore.ErrNotFound) {
		return ProviderWait("provider_probe_stale", "Provider outage probe lease is no longer active")
	}
	if err != nil {
		return err
	}
	if lease.ReleasedAt != nil || !lease.ExpiresAt.After(now) || lease.FencingToken != fencingToken {
		return ProviderWait("provider_probe_stale", "Provider outage probe lease is expired or stale")
	}
	return nil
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
