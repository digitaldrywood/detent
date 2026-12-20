package dispatch

import (
	"context"
	"errors"
	"net/http"
	"slices"

	"github.com/digitaldrywood/detent/internal/connector"
	"github.com/digitaldrywood/detent/internal/hubclient/api"
	"github.com/digitaldrywood/detent/internal/hubclient/claim"
	"github.com/digitaldrywood/detent/internal/hubclient/recovery"
	"github.com/digitaldrywood/detent/internal/orchestrator"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (s *Scheduler) claimPreviewCandidates(ctx context.Context, request orchestrator.SchedulingRequest, source *NativeConnector, claimRequest tracker.NativeClaim, combinedPreview bool) (claim.Result, error) {
	discoveryCtx := ctx
	if request.BeginDiscovery != nil {
		var finish context.CancelFunc
		discoveryCtx, finish = request.BeginDiscovery(ctx)
		defer finish()
	}
	providerEnabled := s.providerReports != nil
	if providerEnabled && request.ProviderRequirement == nil {
		return claim.Result{}, errors.Join(orchestrator.ErrSchedulingUnavailable, errors.New("provider dispatch needs the local runner's model resolver"))
	}
	s.mu.Lock()
	reports := append([]providercapacity.Report(nil), s.machine.ProviderReports...)
	checks := s.localChecks[request.ProjectID]
	s.mu.Unlock()
	var degraded error
	var catalogErr error
	if providerEnabled && len(reports) == 0 {
		observed, err := s.ProviderObservations()(discoveryCtx)
		var partial *providercapacity.PartialCatalogError
		switch {
		case err == nil:
			if len(observed) > 0 {
				if validateErr := providercapacity.Validate(observed); validateErr != nil {
					catalogErr = errors.Join(orchestrator.ErrSchedulingUnavailable, validateErr)
					degraded = errors.Join(degraded, validateErr)
				} else {
					reports = observed
				}
			}
		case errors.As(err, &partial) && len(observed) > 0:
			if validateErr := providercapacity.Validate(observed); validateErr != nil {
				catalogErr = errors.Join(orchestrator.ErrSchedulingUnavailable, err, validateErr)
				degraded = errors.Join(degraded, err, validateErr)
			} else {
				reports = observed
				degraded = errors.Join(degraded, err)
				if errors.Is(err, context.DeadlineExceeded) {
					catalogErr = errors.Join(orchestrator.ErrSchedulingUnavailable, err)
				}
			}
		default:
			catalogErr = errors.Join(orchestrator.ErrSchedulingUnavailable, err)
			degraded = errors.Join(degraded, err)
		}
		if catalogErr != nil && (len(reports) == 0 || discoveryCtx.Err() != nil) {
			if ctx.Err() != nil {
				return claim.Result{Degraded: degraded}, ctx.Err()
			}
			return claim.Result{Degraded: degraded}, catalogErr
		}
	}
	preview := tracker.NativeCapacityPreview{NativeClaim: claimRequest, CheckCapacity: combinedPreview}
	boundedPreview := combinedPreview
	if !boundedPreview {
		var err error
		boundedPreview, err = source.NativeClient().HubFeature(discoveryCtx, tracker.NativeDispatchWaitCapability)
		if err != nil {
			if discoveryCtx.Err() != nil && ctx.Err() == nil {
				return claim.Result{Degraded: degraded}, catalogErr
			}
			return claim.Result{Degraded: degraded}, err
		}
	}
	if providerEnabled {
		claimRequest.Capabilities = append(claimRequest.Capabilities, tracker.NativeProviderCapacityCapability)
	}
	evaluated := 0
	admissionDeferred := false
	claimAttempted := false
	var waiting error
	var storageOutage error
	for {
		if boundedPreview && request.CandidateLimit > 0 {
			preview.Limit = min(100, request.CandidateLimit-evaluated)
		}
		var page tracker.NativeCapacityPage
		if err := source.NativeClient().Transport().RequestWithHeaders(discoveryCtx, http.MethodPost, source.NativeClient().Scope()+"/claims/preview", http.Header{"X-Detent-Preview-Body": {"fragments"}}, preview, &page); err != nil {
			if discoveryCtx.Err() != nil && ctx.Err() == nil {
				return claim.Result{Degraded: degraded}, catalogErr
			}
			return claim.Result{Degraded: degraded}, err
		}
		if discoveryCtx.Err() != nil {
			if ctx.Err() != nil {
				return claim.Result{Degraded: degraded}, ctx.Err()
			}
			return claim.Result{Degraded: degraded}, catalogErr
		}
		if combinedPreview && page.CapacityFull {
			if storageOutage != nil {
				return claim.Result{Degraded: degraded}, storageOutage
			}
			return claim.Result{Degraded: degraded}, catalogErr
		}
		if len(page.Items) > 100 {
			return claim.Result{Degraded: degraded}, errors.Join(orchestrator.ErrSchedulingUnavailable, errors.New("provider candidate page exceeds the negotiated bound"))
		}
		for _, issue := range page.Items {
			if discoveryCtx.Err() != nil {
				if ctx.Err() != nil {
					return claim.Result{Degraded: degraded}, ctx.Err()
				}
				return claim.Result{Degraded: degraded}, catalogErr
			}
			if request.CandidateLimit > 0 && evaluated >= request.CandidateLimit {
				break
			}
			candidate := issueFromNative(issue)
			if request.CandidateKnownWait != nil && request.CandidateKnownWait(candidate) {
				continue
			}
			if issue.BodyRead != nil || slices.Contains(issue.OmittedFields, "body") {
				if err := restorePreviewBody(discoveryCtx, source.NativeClient(), &issue); err != nil {
					if discoveryCtx.Err() != nil && ctx.Err() == nil {
						return claim.Result{Degraded: degraded}, catalogErr
					}
					var failure *APIError
					if errors.As(err, &failure) && failure != nil && (failure.Status == http.StatusConflict || failure.Status == http.StatusNotFound) {
						waiting = err
						continue
					}
					if claim.StorageUnreachable(discoveryCtx, err) {
						if storageOutage == nil {
							storageOutage = claim.SchedulingError(err)
						}
						degraded = errors.Join(degraded, err)
						continue
					}
					return claim.Result{Degraded: degraded}, err
				}
				candidate = issueFromNative(issue)
			}
			evaluated++
			if request.CandidateReady != nil && !request.CandidateReady(discoveryCtx, candidate) {
				continue
			}
			claimRequest.ProviderCandidates = nil
			claimRequest.WorkItemID = issue.WorkItemID
			if providerEnabled {
				var requirement providercapacity.Requirement
				var err error
				if issue.NextProviderRequirement != nil && issue.NextProviderRequirement.Validate() == nil {
					requirement = *issue.NextProviderRequirement
					if len(reports) > 0 && !slices.ContainsFunc(reports, func(report providercapacity.Report) bool { return report.Supports(requirement) }) {
						err = providercapacity.ErrBackendAbsent
					}
				} else {
					resolve := request.ProviderRequirement
					if request.PlanProviderRequirement != nil && candidate.NativeLandingHeadSHA == "" {
						client := source.NativeClient()
						receipts, err := client.ItemPhaseReceipts(discoveryCtx, issue.WorkItemID)
						if err != nil {
							if claim.LaterClaimRefused(discoveryCtx, err) {
								waiting = err
								degraded = errors.Join(degraded, err)
								continue
							}
							if claim.StorageUnreachable(discoveryCtx, err) {
								if storageOutage == nil {
									storageOutage = claim.SchedulingError(err)
								}
								degraded = errors.Join(degraded, err)
								continue
							}
							return claim.Result{Degraded: degraded}, err
						}
						var recovery tracker.NativeRecovery
						if len(receipts) == 0 || slices.ContainsFunc(receipts, func(receipt tracker.NativePhaseReceipt) bool { return tracker.IsPlanPhase(receipt.Phase) }) {
							recovery, err = client.Recovery(discoveryCtx, issue.WorkItemID)
							if err != nil {
								if claim.LaterClaimRefused(discoveryCtx, err) {
									waiting = err
									degraded = errors.Join(degraded, err)
									continue
								}
								if claim.StorageUnreachable(discoveryCtx, err) {
									if storageOutage == nil {
										storageOutage = claim.SchedulingError(err)
									}
									degraded = errors.Join(degraded, err)
									continue
								}
								return claim.Result{Degraded: degraded}, err
							}
						}
						plan, ok, err := client.ResolvePlan(discoveryCtx, recovery, request.Policy, receipts)
						if err != nil {
							return claim.Result{Degraded: degraded}, err
						}
						if ok && plan.NeedsProvider() {
							resolve = request.PlanProviderRequirement
						}
					}
					requirement, err = resolve(discoveryCtx, candidate, reports)
				}
				if err != nil {
					if errors.Is(err, providercapacity.ErrBackendAbsent) {
						if waiting == nil {
							waiting = ErrNoClaimableWork
						}
					} else {
						waiting = errors.Join(orchestrator.ErrSchedulingUnavailable, err)
					}
					continue
				}
				if checks.BackendSignedOut(requirement.Backend) {
					waiting = errors.Join(orchestrator.ErrSchedulingUnavailable, errors.New("selected provider backend is not signed in"))
					continue
				}
				claimRequest.ProviderCandidates = []tracker.NativeCapacityCandidate{{WorkItemID: issue.WorkItemID, Revision: issue.Revision, Requirement: requirement}}
			}
			if claimAttempted {
				var err error
				claimRequest.SessionID, err = s.sessionID()
				if err != nil {
					return claim.Result{Degraded: degraded}, err
				}
			}
			claimAttempted = true
			lease, err, admitted := s.claimPreviewCandidate(ctx, request, source, claimRequest, candidate)
			if !admitted {
				admissionDeferred = true
				continue
			}
			if request.CandidateClaimObserved != nil {
				predicate := "hub_claim.accepted"
				if err != nil {
					predicate = "hub_claim." + diagnosticErrorCode(err)
				}
				var requirement *providercapacity.Requirement
				if len(claimRequest.ProviderCandidates) == 1 {
					requirement = &claimRequest.ProviderCandidates[0].Requirement
				}
				request.CandidateClaimObserved(ctx, candidate, err == nil, predicate, requirement)
			}
			if err == nil {
				if providerEnabled && lease.ProviderReservation == nil {
					return claim.Result{}, errors.Join(orchestrator.ErrSchedulingUnavailable, errors.New("hub omitted the required provider reservation"), source.NativeClient().Release(context.WithoutCancel(ctx), lease, "failed"))
				}
				hydrated, err := claim.Hydrate(ctx, nativeAdmissionSource{scheduler: s, source: source}, []tracker.NativeLease{lease}, false, nil)
				if err != nil {
					if claim.StorageUnreachable(ctx, err) {
						if storageOutage == nil {
							storageOutage = err
						}
						degraded = errors.Join(degraded, err)
						continue
					}
					return claim.Result{}, err
				}
				if len(hydrated.Candidates) == 0 {
					degraded = errors.Join(degraded, hydrated.Degraded)
					continue
				}
				if request.CandidateAdmitted != nil {
					request.CandidateAdmitted(candidate)
				}
				return claim.Result{Candidates: hydrated.Candidates, Degraded: errors.Join(degraded, hydrated.Degraded)}, nil
			}
			if claim.LaterClaimRefused(ctx, err) {
				waiting = err
				degraded = errors.Join(degraded, err)
				continue
			}
			if claim.StorageUnreachable(ctx, err) {
				if storageOutage == nil {
					storageOutage = claim.SchedulingError(err)
				}
				degraded = errors.Join(degraded, err)
				continue
			}
			var failure *APIError
			leaseConflict := errors.As(err, &failure) && failure != nil && failure.Code == "lease_conflict"
			providerDeferred := providerEnabled && failure != nil && (failure.Code == "provider_capacity" || failure.Code == "provider_incompatible" || failure.Code == "provider_candidate_changed")
			if !errors.Is(err, ErrNoClaimableWork) && !leaseConflict && !providerDeferred {
				return claim.Result{Degraded: degraded}, err
			}
			waiting = err
		}
		if discoveryCtx.Err() != nil {
			if ctx.Err() != nil {
				return claim.Result{Degraded: degraded}, ctx.Err()
			}
			return claim.Result{Degraded: degraded}, catalogErr
		}
		if !combinedPreview && providerEnabled && len(page.Items) == 0 && page.Next == 0 {
			if storageOutage != nil {
				return claim.Result{Degraded: degraded}, storageOutage
			}
			if catalogErr != nil {
				return claim.Result{Degraded: degraded}, catalogErr
			}
			if claimAttempted {
				var err error
				claimRequest.SessionID, err = s.sessionID()
				if err != nil {
					return claim.Result{Degraded: degraded}, err
				}
			}
			claimRequest.ProviderCandidates = nil
			claimRequest.WorkItemID = ""
			lease, err, admitted := s.claimPreviewCandidate(ctx, request, source, claimRequest, connector.Issue{})
			if !admitted {
				return claim.Result{Degraded: degraded}, nil
			}
			if err == nil {
				return claim.Result{}, errors.Join(orchestrator.ErrSchedulingUnavailable, errors.New("hub claimed work absent from its provider preview"), source.NativeClient().Release(context.WithoutCancel(ctx), lease, "failed"))
			}
			return claim.Result{Degraded: degraded}, err
		}
		if page.Next == 0 || request.CandidateLimit > 0 && evaluated >= request.CandidateLimit {
			if storageOutage != nil {
				return claim.Result{Degraded: degraded}, storageOutage
			}
			if catalogErr != nil {
				return claim.Result{Degraded: degraded}, catalogErr
			}
			if admissionDeferred {
				return claim.Result{Degraded: degraded}, nil
			}
			if page.Next != 0 && (waiting == nil || errors.Is(waiting, ErrNoClaimableWork)) {
				return claim.Result{Degraded: degraded}, nil
			}
			if waiting != nil {
				return claim.Result{Degraded: degraded}, waiting
			}
			return claim.Result{Degraded: degraded}, ErrNoClaimableWork
		}
		if page.Next == preview.After {
			return claim.Result{Degraded: degraded}, errors.Join(orchestrator.ErrSchedulingUnavailable, errors.New("hub repeated provider candidate cursor"))
		}
		preview.After = page.Next
	}
}

func nativeAdmissionProviderWait(err error) bool {
	var failure *APIError
	return errors.As(err, &failure) && failure != nil && (failure.Code == "provider_incompatible" || failure.Code == "provider_candidate_changed")
}

func (s *Scheduler) claimPreviewCandidate(ctx context.Context, request orchestrator.SchedulingRequest, source *NativeConnector, claim tracker.NativeClaim, candidate connector.Issue) (tracker.NativeLease, error, bool) {
	if request.CandidateAdmission != nil {
		release, allowed := request.CandidateAdmission(candidate)
		if !allowed {
			return tracker.NativeLease{}, nil, false
		}
		defer release()
	}
	return s.claimNative(ctx, source, claim)
}

type previewBodyReader struct{ client *api.NativeClient }

func (r previewBodyReader) Evidence(ctx context.Context, id tracker.NativeWorkItemID, cursor string) (tracker.NativeRecoveryPage, error) {
	return r.client.RecoveryEvidence(ctx, id, cursor)
}

func restorePreviewBody(ctx context.Context, client *api.NativeClient, issue *tracker.NativeIssue) error {
	if issue.BodyRead == nil {
		return errors.Join(orchestrator.ErrSchedulingUnavailable, errors.New("preview candidate omitted required issue body without fragment reference"))
	}
	if err := recovery.RestoreIssueBody(ctx, previewBodyReader{client: client}, issue, issue.BodyRead); err != nil {
		var failure *APIError
		if errors.As(err, &failure) {
			return err
		}
		return errors.Join(orchestrator.ErrSchedulingUnavailable, err)
	}
	issue.BodyRead = nil
	issue.OmittedFields = slices.DeleteFunc(slices.Clone(issue.OmittedFields), func(field string) bool { return field == "body" })
	return nil
}
