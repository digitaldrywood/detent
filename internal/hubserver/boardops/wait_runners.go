package boardops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/runnerauth"
)

type RunnerWaitOutcome struct {
	Result operatortool.RunnerWaitForChangesResult
	Err    error
}

type RunnerWaiter struct {
	mu             sync.Mutex
	canonicalIDs   []string
	sequence       int64
	grantVersion   string
	states         []workpage.RunnerWaitState
	observedAt     time.Time
	nextTransition time.Time
	key            []byte
	revalidate     func(context.Context, hubscope.NativeScope) (hubscope.NativeScope, error)
	done           chan RunnerWaitOutcome
	sent           bool
}

func (w *RunnerWaiter) Deliver(outcome RunnerWaitOutcome) {
	w.mu.Lock()
	if w.sent {
		w.mu.Unlock()
		return
	}
	w.sent = true
	w.mu.Unlock()
	select {
	case w.done <- outcome:
	default:
	}
}

func (w *RunnerWaiter) Position() (int64, string, []workpage.RunnerWaitState, time.Time) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sequence, w.grantVersion, slices.Clone(w.states), w.observedAt
}

func (w *RunnerWaiter) Advance(sequence int64, grantVersion string, states []workpage.RunnerWaitState, nextTransition, observedAt time.Time) {
	w.mu.Lock()
	w.sequence = sequence
	w.grantVersion = grantVersion
	w.states = slices.Clone(states)
	w.nextTransition = nextTransition
	w.observedAt = observedAt
	w.mu.Unlock()
}

func (w *RunnerWaiter) NextTransition() time.Time {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nextTransition
}

type RunnerWaitRegistration struct {
	Scope          hubscope.NativeScope
	Sequence       int64
	GrantVersion   string
	Access         viewstore.BoardDeliveryAccess
	NextTransition time.Time
	Waiter         *RunnerWaiter
}

type runnerWaitCheckOutput struct {
	result         operatortool.RunnerWaitForChangesResult
	scope          hubscope.NativeScope
	access         viewstore.BoardDeliveryAccess
	hasChanges     bool
	more           bool
	sequence       int64
	grantVersion   string
	states         []workpage.RunnerWaitState
	observedAt     time.Time
	nextTransition time.Time
}

func runnerAccessVersion(scope hubscope.NativeScope) string {
	h := sha256.New()
	write := func(v string) {
		_, _ = h.Write([]byte(v))
		_, _ = h.Write([]byte{0})
	}
	write("runner_access_v1")
	write(string(scope.Organization))
	write(scope.Credential.ID)
	write(string(scope.Credential.Scope))
	write(scope.Credential.HostedRole)
	write(string(scope.Credential.HostedKeyScope))
	write(string(scope.Credential.HostedProjectAccess))
	if scope.Credential.EntryKey != nil {
		write(scope.Credential.EntryKey.Access)
		write(string(scope.Credential.EntryKey.Permission))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func nextWindowUnix(at time.Time) int64 {
	if at.IsZero() {
		return 0
	}
	return at.UTC().Unix()
}

func toWaitState(obs runnerstore.ObservedState, nextWindow time.Time) workpage.RunnerWaitState {
	return workpage.RunnerWaitState{
		ConnectionStatus:   obs.ConnectionStatus,
		RoutingState:       obs.RoutingState,
		OccupiedSlots:      obs.OccupiedSlots,
		ConfiguredSlots:    obs.ConfiguredSlots,
		VerifiedReleaseKey: workpage.RunnerReleaseDigest(obs.VerifiedRunningRelease),
		NextWindowAt:       nextWindowUnix(nextWindow),
	}
}

func hasUnrecordedTimeTransition(diff, changedFields []string) bool {
	if len(diff) <= 1 {
		return false
	}
	for _, field := range diff {
		if !slices.Contains(changedFields, field) {
			return true
		}
	}
	return false
}

func runnerExpiryAt(rec runnerstore.WaitRunnerRecord) time.Time {
	var expiryAt time.Time
	if !rec.ExpiresAt.IsZero() {
		expiryAt = rec.ExpiresAt
	}
	if rec.CredentialExpiresAt != nil && !rec.CredentialExpiresAt.IsZero() && (expiryAt.IsZero() || rec.CredentialExpiresAt.Before(expiryAt)) {
		expiryAt = *rec.CredentialExpiresAt
	}
	return expiryAt
}

func connectionStatusGap(rec runnerstore.WaitRunnerRecord, beforeStatus, afterStatus string, at time.Time) bool {
	expiryAt := runnerExpiryAt(rec)
	switch {
	case beforeStatus == "online" && afterStatus == "expired":
		if rec.LastHeartbeatAt.IsZero() {
			return false
		}
		offlineAt := rec.LastHeartbeatAt.Add(runnerauth.HeartbeatTimeout)
		return !at.Before(offlineAt) && !expiryAt.IsZero() && offlineAt.Before(expiryAt)
	case beforeStatus == "online" && afterStatus == "revoked":
		if !rec.LastHeartbeatAt.IsZero() && !at.Before(rec.LastHeartbeatAt.Add(runnerauth.HeartbeatTimeout)) {
			return true
		}
		return !expiryAt.IsZero() && !at.Before(expiryAt)
	case beforeStatus == "offline" && afterStatus == "revoked":
		return !expiryAt.IsZero() && !at.Before(expiryAt)
	default:
		return false
	}
}

func hasUnrecordedSnapshotGap(rec runnerstore.WaitRunnerRecord, hasRec bool, now time.Time, before workpage.RunnerWaitState, after runnerstore.ObservedState, diff []string) bool {
	if before.OccupiedSlots-after.OccupiedSlots > 1 {
		return true
	}
	if hasRec && connectionStatusGap(rec, before.ConnectionStatus, after.ConnectionStatus, now) {
		return true
	}
	if len(diff) <= 1 {
		return false
	}
	for _, field := range diff {
		if field != "routing_state" && field != "configured_slots" {
			return true
		}
	}
	return false
}

func deltaNextAvailability(rec runnerstore.WaitRunnerRecord, hasRec bool, routingState string, occurredAt time.Time) time.Time {
	if !hasRec {
		return time.Time{}
	}
	deltaRec := rec
	if routingState == "outside_hours" {
		deltaRec.State = "active"
	} else {
		deltaRec.State = routingState
	}
	return deltaRec.NextAvailabilityTransition(occurredAt)
}

func availabilityGapMissed(rec runnerstore.WaitRunnerRecord, nextWindowUnix int64, now time.Time, hasDiff bool) bool {
	if nextWindowUnix <= 0 {
		return false
	}
	first := time.Unix(nextWindowUnix, 0).UTC()
	if now.Before(first) {
		return false
	}
	if !hasDiff {
		return true
	}
	second := rec.NextAvailabilityTransition(first)
	return !second.IsZero() && !now.Before(second)
}

func diffWaitState(before workpage.RunnerWaitState, after runnerstore.ObservedState) []string {
	var changed []string
	if before.ConnectionStatus != after.ConnectionStatus {
		changed = append(changed, "connection_status")
	}
	if before.RoutingState != after.RoutingState {
		changed = append(changed, "routing_state")
	}
	if before.OccupiedSlots != after.OccupiedSlots {
		changed = append(changed, "occupied_slots")
	}
	if before.ConfiguredSlots != after.ConfiguredSlots {
		changed = append(changed, "configured_slots")
	}
	if before.VerifiedReleaseKey != workpage.RunnerReleaseDigest(after.VerifiedRunningRelease) {
		changed = append(changed, "verified_running_release")
	}
	return changed
}

func (s *Service) executeRunnerWaitForChanges(ctx context.Context, call operatortool.Call, args operatortool.WaitForChangesArguments, hooks WaitHooks) (operatortool.Result, error) {
	ctx, err := operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeAdmin, ResourceKind: "runners", Action: call.Name})
	if err != nil {
		return operatortool.Result{}, err
	}
	resolve, ok := ctx.Value(hubscope.NativeOperatorScopeKey{}).(func(context.Context) (hubscope.NativeScope, error))
	if !ok {
		return operatortool.Result{}, operatortool.ErrAccessDenied
	}
	scope, err := resolve(ctx)
	if err != nil {
		return operatortool.Result{}, operatortool.ErrAccessDenied
	}
	scope.Action = call.Name

	canonicalIDs := operatortool.CanonicalWaitRunners(args.RunnerIDs)
	caller := waitPageCaller(scope)
	decoded, expired, key, err := hooks.WorkPage.ReadRunnerWaitCursor(ctx, caller, canonicalIDs, args.Cursor)
	if err != nil {
		return operatortool.Result{}, safeWaitError(err)
	}

	hasCursor := args.Cursor != ""
	since := int64(0)
	expectedGrant := ""
	var cursorStates []workpage.RunnerWaitState
	var cursorObservedAt time.Time
	if hasCursor {
		since = decoded.Sequence
		expectedGrant = decoded.GrantVersion
		cursorStates = decoded.Runners
		if decoded.Expires > 0 {
			cursorObservedAt = time.Unix(decoded.Expires, 0).UTC().Add(-workpage.WaitCursorTTL)
		}
	}

	timeoutSeconds := operatortool.DefaultWaitSeconds
	if args.TimeoutSeconds != nil {
		timeoutSeconds = *args.TimeoutSeconds
	}

	out, err := s.checkRunnerWaitForChanges(ctx, scope, canonicalIDs, since, expectedGrant, cursorStates, cursorObservedAt, hasCursor, expired, waitScanPageSize, key, hooks.WorkPage)
	if err != nil {
		return operatortool.Result{}, safeWaitError(err)
	}
	if out.result.ResyncRequired || out.hasChanges || timeoutSeconds == 0 {
		return operatortool.EncodeResult(out.result)
	}
	if hooks.RegisterRunner == nil || hooks.NewTimer == nil {
		return operatortool.Result{}, safeWaitError(hubapi.NativeWorkItemStorageUnavailable())
	}

	waiter := &RunnerWaiter{
		canonicalIDs:   canonicalIDs,
		sequence:       out.sequence,
		grantVersion:   out.grantVersion,
		states:         slices.Clone(out.states),
		observedAt:     out.observedAt,
		nextTransition: out.nextTransition,
		key:            key,
		revalidate:     hooks.RevalidateRunner,
		done:           make(chan RunnerWaitOutcome, 1),
	}
	subDone, remove, ok := hooks.RegisterRunner(RunnerWaitRegistration{
		Scope:          out.scope,
		Sequence:       out.sequence,
		GrantVersion:   out.grantVersion,
		Access:         out.access,
		NextTransition: out.nextTransition,
		Waiter:         waiter,
	})
	if !ok {
		return operatortool.Result{}, safeWaitError(hubapi.NativeWorkItemStorageUnavailable())
	}
	defer remove()

	timerCh, stopTimer := hooks.NewTimer(time.Duration(timeoutSeconds) * time.Second)
	defer stopTimer()

	select {
	case outcome := <-waiter.done:
		if outcome.Err != nil {
			return operatortool.Result{}, safeWaitError(outcome.Err)
		}
		return operatortool.EncodeResult(outcome.Result)
	case <-ctx.Done():
		return operatortool.Result{}, ctx.Err()
	case <-subDone:
		select {
		case outcome := <-waiter.done:
			if outcome.Err != nil {
				return operatortool.Result{}, safeWaitError(outcome.Err)
			}
			return operatortool.EncodeResult(outcome.Result)
		default:
			return operatortool.Result{}, safeWaitError(hubapi.NativeWorkItemStorageUnavailable())
		}
	case <-timerCh:
		remove()
		select {
		case outcome := <-waiter.done:
			if outcome.Err != nil {
				return operatortool.Result{}, safeWaitError(outcome.Err)
			}
			return operatortool.EncodeResult(outcome.Result)
		default:
		}
		timeoutScope := out.scope
		if hooks.RevalidateRunner != nil {
			revalidated, err := hooks.RevalidateRunner(ctx, timeoutScope)
			if err != nil {
				return operatortool.Result{}, safeWaitError(err)
			}
			timeoutScope = revalidated
		}
		seq, grant, states, observedAt := waiter.Position()
		timeoutResult, err := s.recheckRunnerWaitTimeout(ctx, timeoutScope, canonicalIDs, seq, grant, states, observedAt, waiter.NextTransition(), key, hooks.WorkPage)
		if err != nil {
			return operatortool.Result{}, safeWaitError(err)
		}
		return operatortool.EncodeResult(timeoutResult)
	}
}

func (s *Service) DeliverRunnerWaiter(ctx context.Context, scope hubscope.NativeScope, w *RunnerWaiter, pageSize int, wp *workpage.Service) (int64, string, time.Time, bool, bool, error) {
	seq, grant, states, observedAt := w.Position()
	if w.revalidate != nil {
		var err error
		scope, err = w.revalidate(ctx, scope)
		if err != nil {
			return seq, grant, w.NextTransition(), false, false, err
		}
	}
	out, err := s.checkRunnerWaitForChanges(ctx, scope, w.canonicalIDs, seq, grant, states, observedAt, true, false, min(pageSize, corestore.MaxPageSize), w.key, wp)
	if err != nil {
		return seq, grant, w.NextTransition(), false, false, err
	}
	if out.result.ResyncRequired || out.hasChanges {
		w.Deliver(RunnerWaitOutcome{Result: out.result})
		return out.sequence, out.grantVersion, out.nextTransition, true, false, nil
	}
	w.Advance(out.sequence, out.grantVersion, out.states, out.nextTransition, out.observedAt)
	return out.sequence, out.grantVersion, out.nextTransition, false, out.more, nil
}

func (s *Service) authorizeRunnerWaitTenant(ctx context.Context, r tenantstore.Reader, effective hubscope.NativeScope) error {
	if effective.Credential.EntryKey != nil && (effective.Credential.EntryKey.Access != "all" || len(effective.Credential.EntryKey.BlockedProjects) > 0) {
		return accessstore.ErrDenied
	}
	if s.deps.RequireRunnerAdministration != nil {
		return s.deps.RequireRunnerAdministration(ctx, r, effective)
	}
	return s.deps.AuthorizeAccessScope(ctx, r, effective, true)
}

func (s *Service) recheckRunnerWaitTimeout(
	ctx context.Context,
	scope hubscope.NativeScope,
	canonicalIDs []string,
	seq int64,
	expectedGrant string,
	states []workpage.RunnerWaitState,
	observedAt time.Time,
	nextTransition time.Time,
	key []byte,
	wp *workpage.Service,
) (operatortool.RunnerWaitForChangesResult, error) {
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return operatortool.RunnerWaitForChangesResult{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	authority := s.deps.AccessAuthority(scope, false)
	subject := viewstore.BoardDeliverySubject{
		CredentialID:   authority.CredentialID,
		CredentialHash: authority.Hash,
		UserID:         authority.UserID,
		MembershipID:   authority.MembershipID,
		SessionHash:    authority.SessionHash,
	}

	var effective hubscope.NativeScope
	var grantVersion string
	var head runnerstore.ChangeSequence
	var currentStates []workpage.RunnerWaitState
	var checkedAt time.Time
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		reader, ok := r.(runnerstore.RunnerChangeReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		checkedAt = s.deps.Clock().UTC()
		state, err := reader.RunnerChangeDeliveryState(ctx, []viewstore.BoardDeliverySubject{subject}, checkedAt)
		if err != nil {
			return err
		}
		if len(state.Access) != 1 || !state.Access[0].Live {
			return accessstore.ErrDenied
		}
		effective = effectiveWaitScope(scope, state.Access[0])
		if err := s.authorizeRunnerWaitTenant(ctx, r, effective); err != nil {
			return err
		}
		grantVersion = runnerAccessVersion(effective)
		head = state.Head
		if expectedGrant != "" && expectedGrant != grantVersion {
			records, err := reader.RunnerWaitRecords(ctx, canonicalIDs, checkedAt)
			if err != nil {
				return err
			}
			currentStates, _, _ = observeRunnerWaitRecords(canonicalIDs, records, checkedAt)
		}
		return nil
	})
	if err != nil {
		return operatortool.RunnerWaitForChangesResult{}, err
	}
	if expectedGrant != "" && expectedGrant != grantVersion {
		encoded, err := workpage.EncodeWaitCursor(wp.NewRunnerWaitCursor(waitPageCaller(effective), canonicalIDs, head.Sequence, grantVersion, currentStates), key)
		if err != nil {
			return operatortool.RunnerWaitForChangesResult{}, err
		}
		return operatortool.RunnerWaitForChangesResult{
			Cursor:         encoded,
			Sequence:       head.Sequence,
			Changes:        []operatortool.RunnerChange{},
			ResyncRequired: true,
			ResyncReason:   "permissions_changed",
		}, nil
	}
	if head.Sequence != seq || seq < head.ReplayFloor || (!nextTransition.IsZero() && !checkedAt.Before(nextTransition)) {
		out, err := s.checkRunnerWaitForChanges(ctx, scope, canonicalIDs, seq, expectedGrant, states, observedAt, true, false, waitScanPageSize, key, wp)
		if err != nil {
			return operatortool.RunnerWaitForChangesResult{}, err
		}
		if out.result.ResyncRequired || out.hasChanges {
			return out.result, nil
		}
		out.result.TimedOut = true
		return out.result, nil
	}
	encoded, err := workpage.EncodeWaitCursor(wp.NewRunnerWaitCursor(waitPageCaller(effective), canonicalIDs, seq, grantVersion, states), key)
	if err != nil {
		return operatortool.RunnerWaitForChangesResult{}, err
	}
	return operatortool.RunnerWaitForChangesResult{
		Cursor:   encoded,
		Sequence: seq,
		Changes:  []operatortool.RunnerChange{},
		TimedOut: true,
	}, nil
}

func observeRunnerWaitRecords(canonicalIDs []string, records []runnerstore.WaitRunnerRecord, now time.Time) ([]workpage.RunnerWaitState, []runnerstore.ObservedState, time.Time) {
	byID := make(map[string]runnerstore.WaitRunnerRecord, len(records))
	for _, rec := range records {
		byID[rec.RunnerID] = rec
	}
	states := make([]workpage.RunnerWaitState, len(canonicalIDs))
	observed := make([]runnerstore.ObservedState, len(canonicalIDs))
	var earliest time.Time
	for i, id := range canonicalIDs {
		rec, ok := byID[id]
		if !ok {
			obs := runnerstore.ObservedState{ConnectionStatus: "revoked", RoutingState: "disabled"}
			observed[i] = obs
			states[i] = toWaitState(obs, time.Time{})
			continue
		}
		obs, next := rec.Observe(now)
		observed[i] = obs
		states[i] = toWaitState(obs, rec.NextAvailabilityTransition(now))
		if !next.IsZero() && (earliest.IsZero() || next.Before(earliest)) {
			earliest = next
		}
	}
	return states, observed, earliest
}

func (s *Service) checkRunnerWaitForChanges(
	ctx context.Context,
	scope hubscope.NativeScope,
	canonicalIDs []string,
	since int64,
	expectedGrant string,
	cursorStates []workpage.RunnerWaitState,
	cursorObservedAt time.Time,
	hasCursor bool,
	cursorExpired bool,
	pageSize int,
	key []byte,
	wp *workpage.Service,
) (runnerWaitCheckOutput, error) {
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return runnerWaitCheckOutput{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	authority := s.deps.AccessAuthority(scope, false)
	subject := viewstore.BoardDeliverySubject{
		CredentialID:   authority.CredentialID,
		CredentialHash: authority.Hash,
		UserID:         authority.UserID,
		MembershipID:   authority.MembershipID,
		SessionHash:    authority.SessionHash,
	}

	var out runnerWaitCheckOutput
	changes := []operatortool.RunnerChange{}
	resyncRequired := false
	resyncReason := ""
	var head runnerstore.ChangeSequence
	var grantVersion string
	var workingStates []workpage.RunnerWaitState
	var observedNow time.Time

	indexByID := make(map[string]int, len(canonicalIDs))
	for i, id := range canonicalIDs {
		indexByID[id] = i
	}

	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		reader, ok := r.(runnerstore.RunnerChangeReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		state, err := reader.RunnerChangeDeliveryState(ctx, []viewstore.BoardDeliverySubject{subject}, s.deps.Clock().UTC())
		if err != nil {
			return err
		}
		if len(state.Access) != 1 || !state.Access[0].Live {
			return accessstore.ErrDenied
		}
		out.access = state.Access[0]
		out.scope = effectiveWaitScope(scope, out.access)
		if err := s.authorizeRunnerWaitTenant(ctx, r, out.scope); err != nil {
			return err
		}
		head = state.Head
		grantVersion = runnerAccessVersion(out.scope)
		now := s.deps.Clock().UTC()
		observedNow = now

		records, err := reader.RunnerWaitRecords(ctx, canonicalIDs, now)
		if err != nil {
			return err
		}
		if !hasCursor {
			if len(records) != len(canonicalIDs) {
				return corestore.ErrNotFound
			}
			for _, rec := range records {
				if rec.RemovedAt != nil {
					return corestore.ErrNotFound
				}
			}
		}

		currentStates, currentObserved, earliest := observeRunnerWaitRecords(canonicalIDs, records, now)
		out.nextTransition = earliest

		if !hasCursor {
			since = head.Sequence
			workingStates = currentStates
			return nil
		}
		if cursorExpired {
			resyncRequired, resyncReason, since, workingStates = true, "cursor_expired", head.Sequence, currentStates
			return nil
		}
		if expectedGrant != "" && expectedGrant != grantVersion {
			resyncRequired, resyncReason, since, workingStates = true, "permissions_changed", head.Sequence, currentStates
			return nil
		}
		if since < head.ReplayFloor || since > head.Sequence {
			resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
			return nil
		}

		recordByID := make(map[string]runnerstore.WaitRunnerRecord, len(records))
		for _, rec := range records {
			recordByID[rec.RunnerID] = rec
		}

		workingStates = slices.Clone(cursorStates)
		workingReleases := make([]string, len(canonicalIDs))
		releaseUnknown := make([]bool, len(canonicalIDs))
		for i := range canonicalIDs {
			key := workingStates[i].VerifiedReleaseKey
			switch {
			case key == "":
				workingReleases[i] = ""
			case key == workpage.RunnerReleaseDigest(currentObserved[i].VerifiedRunningRelease):
				workingReleases[i] = currentObserved[i].VerifiedRunningRelease
			case !strings.HasPrefix(key, "h:"):
				workingReleases[i] = key
			default:
				releaseUnknown[i] = true
			}
		}
		hadDelta := make([]bool, len(canonicalIDs))
		if since < head.Sequence {
			limit := min(pageSize, corestore.MaxPageSize)
			deltas, err := reader.RunnerChangeDeltas(ctx, since, head.Sequence, canonicalIDs, limit)
			if err != nil {
				return err
			}
			futureScheduleChanges := make(map[string]int)
			futureOccupiedChanges := make(map[string]int)
			for _, d := range deltas {
				if slices.Contains(d.ChangedFields, "availability_schedule") {
					futureScheduleChanges[d.RunnerID]++
				}
				if slices.Contains(d.ChangedFields, "occupied_slots") {
					futureOccupiedChanges[d.RunnerID]++
				}
			}
			for _, d := range deltas {
				idx, ok := indexByID[d.RunnerID]
				if !ok {
					continue
				}
				rec, hasRec := recordByID[d.RunnerID]
				if workingStates[idx].NextWindowAt > 0 && !d.OccurredAt.Before(time.Unix(workingStates[idx].NextWindowAt, 0).UTC()) {
					resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
					changes = []operatortool.RunnerChange{}
					break
				}
				isScheduleDelta := slices.Contains(d.ChangedFields, "availability_schedule")
				if isScheduleDelta {
					futureScheduleChanges[d.RunnerID]--
				}
				isOccupiedDelta := slices.Contains(d.ChangedFields, "occupied_slots")
				if isOccupiedDelta {
					futureOccupiedChanges[d.RunnerID]--
				}
				isOccupiedRevived := slices.Contains(d.ChangedFields, "occupied_slots_revived")
				isOccupiedExpired := slices.Contains(d.ChangedFields, "occupied_slots_expired")
				isConnectionStatusPrior := slices.Contains(d.ChangedFields, "connection_status_prior")

				nextObs := runnerstore.ObservedState{
					ConnectionStatus:       workingStates[idx].ConnectionStatus,
					RoutingState:           workingStates[idx].RoutingState,
					OccupiedSlots:          workingStates[idx].OccupiedSlots,
					ConfiguredSlots:        workingStates[idx].ConfiguredSlots,
					VerifiedRunningRelease: workingReleases[idx],
				}
				if d.ConnectionStatus != nil {
					nextObs.ConnectionStatus = *d.ConnectionStatus
				}
				if isConnectionStatusPrior && hadDelta[idx] && workingStates[idx].ConnectionStatus != nextObs.ConnectionStatus {
					resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
					changes = []operatortool.RunnerChange{}
					break
				}
				if d.RoutingState != nil {
					nextObs.RoutingState = *d.RoutingState
				}
				if d.ConfiguredSlots != nil {
					nextObs.ConfiguredSlots = *d.ConfiguredSlots
				}
				if d.VerifiedRunningRelease != nil {
					nextObs.VerifiedRunningRelease = *d.VerifiedRunningRelease
					releaseUnknown[idx] = false
				}
				if d.OccupiedSlots != nil {
					nextObs.OccupiedSlots = *d.OccupiedSlots
				} else if isOccupiedDelta {
					if futureOccupiedChanges[d.RunnerID] > 0 || len(deltas) == limit ||
						(hasRec && !rec.LatestExpiredLeaseAt.IsZero() &&
							(rec.LatestExpiredLeaseAt.After(d.OccurredAt) ||
								(!isOccupiedExpired && !cursorObservedAt.IsZero() && rec.LatestExpiredLeaseAt.After(cursorObservedAt)))) {
						resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
						changes = []operatortool.RunnerChange{}
						break
					}
					if isOccupiedRevived && workingStates[idx].OccupiedSlots >= currentObserved[idx].OccupiedSlots {
						resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
						changes = []operatortool.RunnerChange{}
						break
					}
					if isOccupiedExpired && hadDelta[idx] && workingStates[idx].OccupiedSlots != currentObserved[idx].OccupiedSlots {
						resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
						changes = []operatortool.RunnerChange{}
						break
					}
					nextObs.OccupiedSlots = currentObserved[idx].OccupiedSlots
				}

				diff := diffWaitState(workingStates[idx], nextObs)
				if hasUnrecordedTimeTransition(diff, d.ChangedFields) ||
					workingStates[idx].OccupiedSlots-nextObs.OccupiedSlots > 1 ||
					(hasRec && connectionStatusGap(rec, workingStates[idx].ConnectionStatus, nextObs.ConnectionStatus, d.OccurredAt)) {
					resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
					changes = []operatortool.RunnerChange{}
					break
				}
				nextWindowAt := workingStates[idx].NextWindowAt
				if isScheduleDelta {
					if futureScheduleChanges[d.RunnerID] > 0 || len(deltas) == limit {
						resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
						changes = []operatortool.RunnerChange{}
						break
					}
					nextWindowAt = nextWindowUnix(deltaNextAvailability(rec, hasRec, nextObs.RoutingState, d.OccurredAt))
				} else if workingStates[idx].RoutingState != nextObs.RoutingState {
					if futureScheduleChanges[d.RunnerID] > 0 || (len(deltas) == limit && hasRec && len(rec.Availability.Windows) > 0) {
						resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
						changes = []operatortool.RunnerChange{}
						break
					}
					nextWindowAt = nextWindowUnix(deltaNextAvailability(rec, hasRec, nextObs.RoutingState, d.OccurredAt))
				}
				if len(diff) == 0 {
					workingStates[idx].NextWindowAt = nextWindowAt
					since = d.Sequence
					continue
				}
				if releaseUnknown[idx] || (len(deltas) == limit && d.OccupiedSlots == nil && !isOccupiedDelta && (workingStates[idx].OccupiedSlots > 0 || currentObserved[idx].OccupiedSlots > 0)) {
					resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
					changes = []operatortool.RunnerChange{}
					break
				}
				nextState := toWaitState(nextObs, time.Time{})
				nextState.NextWindowAt = nextWindowAt
				workingStates[idx] = nextState
				workingReleases[idx] = nextObs.VerifiedRunningRelease
				hadDelta[idx] = true
				changes = append(changes, operatortool.RunnerChange{
					RunnerID:               d.RunnerID,
					Sequence:               d.Sequence,
					ConnectionStatus:       nextObs.ConnectionStatus,
					RoutingState:           nextObs.RoutingState,
					OccupiedSlots:          nextObs.OccupiedSlots,
					ConfiguredSlots:        nextObs.ConfiguredSlots,
					VerifiedRunningRelease: nextObs.VerifiedRunningRelease,
					ChangedFields:          diff,
				})
				since = d.Sequence
			}
			if !resyncRequired && len(deltas) < limit {
				since = head.Sequence
			}
		}

		if !resyncRequired && since == head.Sequence {
			for i, id := range canonicalIDs {
				rec, hasRec := recordByID[id]
				diff := diffWaitState(workingStates[i], currentObserved[i])
				if (len(diff) > 0 && hadDelta[i]) ||
					(hasRec && availabilityGapMissed(rec, workingStates[i].NextWindowAt, now, len(diff) > 0)) ||
					hasUnrecordedSnapshotGap(rec, hasRec, now, workingStates[i], currentObserved[i], diff) {
					resyncRequired, resyncReason, since, workingStates = true, "history_gap", head.Sequence, currentStates
					changes = []operatortool.RunnerChange{}
					break
				}
				if len(diff) == 0 {
					continue
				}
				workingStates[i] = currentStates[i]
				changes = append(changes, operatortool.RunnerChange{
					RunnerID:               id,
					Sequence:               head.Sequence,
					ConnectionStatus:       currentObserved[i].ConnectionStatus,
					RoutingState:           currentObserved[i].RoutingState,
					OccupiedSlots:          currentObserved[i].OccupiedSlots,
					ConfiguredSlots:        currentObserved[i].ConfiguredSlots,
					VerifiedRunningRelease: currentObserved[i].VerifiedRunningRelease,
					ChangedFields:          diff,
				})
			}
		}
		return nil
	})
	if err != nil {
		return runnerWaitCheckOutput{}, err
	}

	caller := waitPageCaller(out.scope)
	encoded, err := workpage.EncodeWaitCursor(wp.NewRunnerWaitCursor(caller, canonicalIDs, since, grantVersion, workingStates), key)
	if err != nil {
		return runnerWaitCheckOutput{}, err
	}

	out.sequence = since
	out.grantVersion = grantVersion
	out.states = workingStates
	out.hasChanges = len(changes) > 0
	out.more = !resyncRequired && !out.hasChanges && since < head.Sequence
	if out.more {
		out.observedAt = cursorObservedAt
	} else {
		out.observedAt = observedNow
	}
	out.result = operatortool.RunnerWaitForChangesResult{
		Cursor:         encoded,
		Sequence:       since,
		Changes:        changes,
		ResyncRequired: resyncRequired,
		ResyncReason:   resyncReason,
		HasMore:        !resyncRequired && since < head.Sequence,
	}
	return out, nil
}
