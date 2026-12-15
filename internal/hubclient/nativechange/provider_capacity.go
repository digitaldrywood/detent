package nativechange

import (
	"context"
	"errors"
	"time"

	"github.com/digitaldrywood/detent/internal/hubclient/provider"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func (e *nativeExecution) validateProviderStart(ctx context.Context, identity tracker.NativeExecutionIdentity) error {
	err := provider.ValidateStart(ctx, e.ProviderCapacity(), identity, e.scheduler.providerReports, e.unavailable)
	if err != nil {
		now := e.scheduler.now().UTC()
		e.recordPreProviderRefusal(err)
		e.HostOperation("native.provider_start", now, err, false)
		signature := diagnosticErrorCode(err)
		if normalized, normErr := tracker.NormalizeStartRefusalSignature(signature); normErr == nil {
			signature = normalized
		} else {
			signature = "provider_start_refused"
		}
		e.preStartRefusal.CompareAndSwap(nil, &tracker.NativePreStartRefusal{
			Stage:     tracker.StartRefusalStageProviderStart,
			Signature: signature,
			RefusedAt: now,
		})
	}
	return err
}

func (e *nativeExecution) ProviderCapacity() *providercapacity.Reservation {
	if reservation := e.phaseReservation.Load(); reservation != nil {
		return reservation
	}
	return e.claim.lease.ProviderReservation
}

func (e *nativeExecution) PhaseCapacityProbe() (*providercapacity.Outage, bool) {
	if !e.phaseCapacityProbeSet.Load() {
		return nil, false
	}
	probe := e.phaseCapacityProbe.Load()
	if probe == nil {
		return nil, true
	}
	copy := *probe
	return &copy, true
}

func (e *nativeExecution) SetPhaseProvider(ctx context.Context, requirement providercapacity.Requirement) error {
	if e.scheduler.providerReports == nil && e.ProviderCapacity() == nil {
		return nil
	}
	if err := e.VerifyPhaseAuthority(ctx); err != nil {
		return e.unavailable(err)
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	identity := tracker.NativeExecutionIdentity{Role: requirement.Role, Backend: requirement.Backend, Model: requirement.Model}
	var expected providercapacity.Requirement
	if active := e.ProviderCapacity(); active != nil {
		expected = active.Requirement
		if expected.Role == requirement.Role && expected.Backend == requirement.Backend {
			return e.validateProviderStart(ctx, identity)
		}
	}
	if err := e.flushObservations(ctx); err != nil {
		return e.unavailable(err)
	}
	client, lease := e.claim.source.NativeClient(), e.claim.lease
	ttl := int64(e.scheduler.host.LeaseDuration() / time.Second)
	current, err := client.SetLeaseProviderPhase(ctx, lease, ttl, tracker.NativeProviderPhaseMutation{Expected: expected, Requirement: requirement, Sequence: e.data.Sequence})
	if err != nil {
		err = e.executionError(ctx, err)
		var refusal *APIError
		if errors.As(err, &refusal) && refusal.Code == "provider_capacity" {
			return errors.Join(runner.ErrExecutionAuthorityUnavailable, err)
		}
		return e.unavailable(err)
	}
	if current.ID != lease.ID || current.FencingToken != lease.FencingToken || current.ProviderReservation == nil || current.ProviderReservation.Role != requirement.Role || current.ProviderReservation.Backend != requirement.Backend {
		err := e.unavailable(errors.New("hub returned a different phase provider reservation"))
		e.recordPreProviderRefusal(err)
		return err
	}
	e.phaseReservation.Store(current.ProviderReservation)
	if current.CapacityProbe != nil {
		probe := *current.CapacityProbe
		e.phaseCapacityProbe.Store(&probe)
	} else {
		e.phaseCapacityProbe.Store(nil)
	}
	e.phaseCapacityProbeSet.Store(true)
	return e.validateProviderStart(ctx, identity)
}
