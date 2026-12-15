package boardops

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/hubserver/viewstore"
	"github.com/digitaldrywood/detent/internal/hubserver/workpage"
	"github.com/digitaldrywood/detent/internal/operatortool"
	"github.com/digitaldrywood/detent/internal/tracker"
)

const (
	waitScanPageSize   = corestore.MaxPageSize
	waitInitialMaxPage = 16
)

type WaitOutcome struct {
	Result operatortool.WaitForChangesResult
	Err    error
}

type Waiter struct {
	mu           sync.Mutex
	workItems    map[tracker.NativeWorkItemID]struct{}
	canonicalIDs []string
	sequence     int64
	grantVersion string
	key          []byte
	revalidate   func(context.Context, hubscope.NativeScope) (hubscope.NativeScope, error)
	done         chan WaitOutcome
	sent         bool
}

func (w *Waiter) Deliver(outcome WaitOutcome) {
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

func (w *Waiter) Position() (int64, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sequence, w.grantVersion
}

func (w *Waiter) Advance(sequence int64, grantVersion string) {
	w.mu.Lock()
	w.sequence = sequence
	w.grantVersion = grantVersion
	w.mu.Unlock()
}

type WaitRegistration struct {
	Scope        hubscope.NativeScope
	Sequence     int64
	GrantVersion string
	Access       viewstore.BoardDeliveryAccess
	Waiter       *Waiter
}

type WaitHooks struct {
	WorkPage         *workpage.Service
	Register         func(WaitRegistration) (done <-chan struct{}, remove func(), ok bool)
	RegisterRunner   func(RunnerWaitRegistration) (done <-chan struct{}, remove func(), ok bool)
	NewTimer         func(time.Duration) (<-chan time.Time, func())
	Revalidate       func(context.Context, hubscope.NativeScope) (hubscope.NativeScope, error)
	RevalidateRunner func(context.Context, hubscope.NativeScope) (hubscope.NativeScope, error)
}

type waitCheckOutput struct {
	result       operatortool.WaitForChangesResult
	scope        hubscope.NativeScope
	access       viewstore.BoardDeliveryAccess
	hasChanges   bool
	more         bool
	sequence     int64
	grantVersion string
}

func effectiveWaitScope(scope hubscope.NativeScope, access viewstore.BoardDeliveryAccess) hubscope.NativeScope {
	effective := scope
	if access.MemberRole != "" {
		if effective.Credential.HostedRole == "" {
			effective.Credential.HostedRole = access.MemberRole
		} else if access.MemberRole == "reporter" || effective.Credential.HostedRole == "reporter" {
			effective.Credential.HostedRole = "reporter"
		} else {
			effective.Credential.HostedRole = hubapi.LesserHostedRole(access.MemberRole, effective.Credential.HostedRole)
		}
	}
	return effective
}

func waitPageCaller(scope hubscope.NativeScope) workpage.Caller {
	caller := workpage.Caller{
		Organization: scope.Organization,
		CredentialID: scope.Credential.ID,
		HostedRole:   scope.Credential.HostedRole,
		PrincipalID:  scope.Actor().PrincipalID,
		Hosted:       scope.Credential.Hosted != nil,
	}
	if scope.Credential.Hosted != nil {
		caller.SessionID = scope.Credential.Hosted.SessionID
	}
	return caller
}

func (s *Service) ExecuteWaitForChanges(ctx context.Context, call operatortool.Call, hooks WaitHooks) (operatortool.Result, error) {
	args, err := operatortool.DecodeWaitForChangesArguments(call.Arguments)
	if err != nil {
		return operatortool.Result{}, err
	}
	if len(args.RunnerIDs) > 0 {
		return s.executeRunnerWaitForChanges(ctx, call, args, hooks)
	}
	ctx, err = operatortool.AuthorizeCurrent(ctx, operatortool.Requirement{Scope: apikey.ScopeRead, Action: call.Name, ProjectID: args.ProjectID})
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
	scope.Project = tracker.ProjectID(args.ProjectID)
	scope.Action = call.Name

	canonicalIDs := operatortool.CanonicalWaitWorkItems(args.WorkItemIDs)
	selected := make(map[tracker.NativeWorkItemID]struct{}, len(canonicalIDs))
	for _, id := range canonicalIDs {
		selected[tracker.NativeWorkItemID(id)] = struct{}{}
	}

	caller := waitPageCaller(scope)
	decoded, expired, key, err := hooks.WorkPage.ReadWaitCursor(ctx, caller, scope.Project, canonicalIDs, args.Cursor)
	if err != nil {
		return operatortool.Result{}, safeWaitError(err)
	}

	hasCursor := args.Cursor != ""
	hasAfter := args.AfterSequence != nil
	since := int64(0)
	expectedGrant := ""
	if hasCursor {
		since = decoded.Sequence
		expectedGrant = decoded.GrantVersion
	} else if hasAfter {
		since = *args.AfterSequence
	}

	timeoutSeconds := operatortool.DefaultWaitSeconds
	if args.TimeoutSeconds != nil {
		timeoutSeconds = *args.TimeoutSeconds
	}

	out, err := s.checkWaitForChanges(ctx, scope, selected, canonicalIDs, since, expectedGrant, hasCursor, expired, hasAfter, waitScanPageSize, waitInitialMaxPage, key, hooks.WorkPage)
	if err != nil {
		return operatortool.Result{}, safeWaitError(err)
	}
	if out.result.ResyncRequired || out.hasChanges || timeoutSeconds == 0 {
		return operatortool.EncodeResult(out.result)
	}
	if hooks.Register == nil || hooks.NewTimer == nil {
		return operatortool.Result{}, safeWaitError(hubapi.NativeWorkItemStorageUnavailable())
	}

	waiter := &Waiter{
		workItems:    selected,
		canonicalIDs: canonicalIDs,
		sequence:     out.sequence,
		grantVersion: out.grantVersion,
		key:          key,
		revalidate:   hooks.Revalidate,
		done:         make(chan WaitOutcome, 1),
	}
	subDone, remove, ok := hooks.Register(WaitRegistration{
		Scope:        out.scope,
		Sequence:     out.sequence,
		GrantVersion: out.grantVersion,
		Access:       out.access,
		Waiter:       waiter,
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
		if hooks.Revalidate != nil {
			revalidated, err := hooks.Revalidate(ctx, timeoutScope)
			if err != nil {
				return operatortool.Result{}, safeWaitError(err)
			}
			timeoutScope = revalidated
		}
		seq, grant := waiter.Position()
		timeoutResult, err := s.recheckWaitTimeout(ctx, timeoutScope, canonicalIDs, seq, grant, key, hooks.WorkPage)
		if err != nil {
			return operatortool.Result{}, safeWaitError(err)
		}
		return operatortool.EncodeResult(timeoutResult)
	}
}

func (s *Service) recheckWaitTimeout(
	ctx context.Context,
	scope hubscope.NativeScope,
	canonicalIDs []string,
	seq int64,
	expectedGrant string,
	key []byte,
	wp *workpage.Service,
) (operatortool.WaitForChangesResult, error) {
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return operatortool.WaitForChangesResult{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	now := s.deps.Clock()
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
	var headSeq int64
	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.deps.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		project, err := r.Project(ctx, scope.Project)
		if err != nil {
			return err
		}
		if project.DeletedAt != nil {
			return corestore.ErrNotFound
		}
		deliveryReader, ok := r.(viewstore.BoardDeliveryReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		state, err := deliveryReader.BoardDeliveryState(ctx, scope.Project, []viewstore.BoardDeliverySubject{subject}, now)
		if err != nil {
			return err
		}
		if !state.ProjectLive {
			return corestore.ErrNotFound
		}
		if len(state.Access) != 1 || !state.Access[0].Live {
			return accessstore.ErrDenied
		}
		effective = effectiveWaitScope(scope, state.Access[0])
		grantVersion, err = s.BoardAccessVersion(ctx, r, effective)
		if err != nil {
			return err
		}
		headSeq = state.Head.Sequence
		return nil
	})
	if err != nil {
		return operatortool.WaitForChangesResult{}, err
	}
	if expectedGrant != "" && expectedGrant != grantVersion {
		encoded, err := workpage.EncodeWaitCursor(wp.NewWaitCursor(waitPageCaller(effective), scope.Project, canonicalIDs, headSeq, grantVersion), key)
		if err != nil {
			return operatortool.WaitForChangesResult{}, err
		}
		return operatortool.WaitForChangesResult{
			ProjectID:      string(scope.Project),
			Cursor:         encoded,
			Sequence:       headSeq,
			Changes:        []operatortool.WorkItemChange{},
			ResyncRequired: true,
			ResyncReason:   "permissions_changed",
		}, nil
	}
	encoded, err := workpage.EncodeWaitCursor(wp.NewWaitCursor(waitPageCaller(effective), scope.Project, canonicalIDs, seq, grantVersion), key)
	if err != nil {
		return operatortool.WaitForChangesResult{}, err
	}
	return operatortool.WaitForChangesResult{
		ProjectID: string(scope.Project),
		Cursor:    encoded,
		Sequence:  seq,
		Changes:   []operatortool.WorkItemChange{},
		TimedOut:  true,
	}, nil
}

func (s *Service) DeliverBoardWaiter(ctx context.Context, scope hubscope.NativeScope, w *Waiter, pageSize int, wp *workpage.Service) (int64, string, bool, bool, error) {
	seq, grant := w.Position()
	if w.revalidate != nil {
		var err error
		scope, err = w.revalidate(ctx, scope)
		if err != nil {
			return seq, grant, false, false, err
		}
	}
	out, err := s.checkWaitForChanges(ctx, scope, w.workItems, w.canonicalIDs, seq, grant, true, false, false, min(pageSize, corestore.MaxPageSize), 1, w.key, wp)
	if err != nil {
		return seq, grant, false, false, err
	}
	if out.result.ResyncRequired || out.hasChanges {
		w.Deliver(WaitOutcome{Result: out.result})
		return out.sequence, out.grantVersion, true, false, nil
	}
	w.Advance(out.sequence, out.grantVersion)
	return out.sequence, out.grantVersion, false, out.more, nil
}

func (s *Service) checkWaitForChanges(
	ctx context.Context,
	scope hubscope.NativeScope,
	selected map[tracker.NativeWorkItemID]struct{},
	canonicalIDs []string,
	since int64,
	expectedGrant string,
	hasCursor bool,
	cursorExpired bool,
	hasAfter bool,
	pageSize int,
	maxPages int,
	key []byte,
	wp *workpage.Service,
) (waitCheckOutput, error) {
	repository, ok := s.deps.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return waitCheckOutput{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	now := s.deps.Clock()
	authority := s.deps.AccessAuthority(scope, false)
	subject := viewstore.BoardDeliverySubject{
		CredentialID:   authority.CredentialID,
		CredentialHash: authority.Hash,
		UserID:         authority.UserID,
		MembershipID:   authority.MembershipID,
		SessionHash:    authority.SessionHash,
	}

	type waitCandidate struct {
		row    viewstore.BoardDelta
		itemID tracker.NativeWorkItemID
	}

	var out waitCheckOutput
	changes := []operatortool.WorkItemChange{}
	var candidates []waitCandidate
	resyncRequired := false
	resyncReason := ""
	var head viewstore.BoardSequence
	var grantVersion string

	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.deps.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
			return err
		}
		project, err := r.Project(ctx, scope.Project)
		if err != nil {
			return err
		}
		if project.DeletedAt != nil {
			return corestore.ErrNotFound
		}
		deliveryReader, ok := r.(viewstore.BoardDeliveryReader)
		if !ok {
			return hubapi.NativeWorkItemStorageUnavailable()
		}
		state, err := deliveryReader.BoardDeliveryState(ctx, scope.Project, []viewstore.BoardDeliverySubject{subject}, now)
		if err != nil {
			return err
		}
		if !state.ProjectLive {
			return corestore.ErrNotFound
		}
		if len(state.Access) != 1 || !state.Access[0].Live {
			return accessstore.ErrDenied
		}
		out.access = state.Access[0]
		out.scope = effectiveWaitScope(scope, out.access)
		head = state.Head

		grantVersion, err = s.BoardAccessVersion(ctx, r, out.scope)
		if err != nil {
			return err
		}

		items := make(map[tracker.NativeWorkItemID]corestore.WorkItem, len(canonicalIDs))
		missing := make(map[tracker.NativeWorkItemID]bool)
		if !hasCursor {
			for _, id := range canonicalIDs {
				itemID := tracker.NativeWorkItemID(id)
				row, err := r.WorkItem(ctx, scope.Project, itemID)
				if err != nil {
					return err
				}
				if out.scope.Credential.HostedRole == "reporter" && !out.scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
					return corestore.ErrNotFound
				}
				items[itemID] = row
			}
			if !hasAfter {
				since = head.Sequence
			}
		}

		if cursorExpired {
			resyncRequired, resyncReason, since = true, "cursor_expired", head.Sequence
			return nil
		}
		if expectedGrant != "" && expectedGrant != grantVersion {
			resyncRequired, resyncReason, since = true, "permissions_changed", head.Sequence
			return nil
		}
		if since < head.ReplayFloor || since > head.Sequence {
			resyncRequired, resyncReason, since = true, "history_gap", head.Sequence
			return nil
		}
		if since == head.Sequence {
			return nil
		}

		hasDefiniteChange := false
		for page := 0; page < maxPages && since < head.Sequence; page++ {
			rows, err := r.BoardDeltas(ctx, scope.Project, since, min(pageSize, corestore.MaxPageSize))
			if err != nil {
				return err
			}
			if len(rows) == 0 && since < head.Sequence {
				resyncRequired, resyncReason, since = true, "history_gap", head.Sequence
				candidates = nil
				return nil
			}
			for _, row := range rows {
				if row.Sequence > head.Sequence {
					break
				}
				if row.Sequence != since+1 {
					resyncRequired, resyncReason, since = true, "history_gap", head.Sequence
					candidates = nil
					return nil
				}
				since = row.Sequence

				itemID, matched := waitDeltaWorkItemID(row)
				if !matched {
					continue
				}
				if _, wanted := selected[itemID]; !wanted {
					continue
				}

				if out.scope.Credential.HostedRole == "reporter" {
					itemRow, cached := items[itemID]
					if !cached && !missing[itemID] {
						loaded, loadErr := r.WorkItem(ctx, scope.Project, itemID)
						if errors.Is(loadErr, corestore.ErrNotFound) {
							missing[itemID] = true
						} else if loadErr != nil {
							return loadErr
						} else {
							items[itemID] = loaded
							itemRow = loaded
							cached = true
						}
					}
					if !cached || !out.scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(itemRow.ActorPrincipalID)}) {
						continue
					}
				}

				candidates = append(candidates, waitCandidate{row: row, itemID: itemID})
				if row.Topic != "card" || row.Status != viewstore.BoardDeltaRelationshipsOnly {
					hasDefiniteChange = true
				}
			}
			if hasDefiniteChange || len(candidates) >= pageSize {
				break
			}
		}
		return nil
	})
	if err != nil {
		return waitCheckOutput{}, err
	}

	for _, candidate := range candidates {
		row := candidate.row
		itemID := candidate.itemID
		if row.Topic == "card" && row.Status == viewstore.BoardDeltaRelationshipsOnly {
			visible, err := s.waitRelationshipDeltaVisible(ctx, out.scope, row)
			if err != nil {
				return waitCheckOutput{}, err
			}
			if !visible {
				continue
			}
		}
		kind := row.Kind
		if row.Topic == "card" {
			if row.Current == nil {
				kind = "delete"
			} else {
				kind = "upsert"
			}
		}
		change := operatortool.WorkItemChange{
			WorkItemID:     string(itemID),
			Sequence:       row.Sequence,
			Topic:          row.Topic,
			Kind:           kind,
			Status:         row.Status,
			EntityRevision: row.EntityRevision,
		}
		if row.Topic == "work_item" && row.Status != "" {
			change.State = row.Status
			change.Status = ""
		}
		if row.EntityID != "" && row.EntityID != string(itemID) {
			change.EntityID = row.EntityID
		}
		if row.RelatedID != "" && row.RelatedID != string(itemID) {
			change.RelatedID = row.RelatedID
		}
		changes = append(changes, change)
	}

	caller := waitPageCaller(out.scope)
	encoded, err := workpage.EncodeWaitCursor(wp.NewWaitCursor(caller, scope.Project, canonicalIDs, since, grantVersion), key)
	if err != nil {
		return waitCheckOutput{}, err
	}

	out.sequence = since
	out.grantVersion = grantVersion
	out.hasChanges = len(changes) > 0
	out.more = !resyncRequired && !out.hasChanges && since < head.Sequence
	out.result = operatortool.WaitForChangesResult{
		ProjectID:      string(scope.Project),
		Cursor:         encoded,
		Sequence:       since,
		Changes:        changes,
		ResyncRequired: resyncRequired,
		ResyncReason:   resyncReason,
		HasMore:        !resyncRequired && since < head.Sequence,
	}
	return out, nil
}

func (s *Service) waitRelationshipDeltaVisible(ctx context.Context, scope hubscope.NativeScope, row viewstore.BoardDelta) (bool, error) {
	if row.Previous == nil || row.Current == nil {
		return false, nil
	}
	if s.deps.RunDetailStore == nil || s.deps.RelationshipProjectAccess == nil {
		return false, hubapi.NativeWorkItemStorageUnavailable()
	}
	content := viewstore.NewContent(s.deps.RunDetailStore())
	var stored [2]tracker.NativeIssue
	for position, ref := range []*attachment.ArchiveReference{row.Previous, row.Current} {
		card, err := content.Board(ctx, scope.Organization, *ref)
		if err != nil {
			return false, err
		}
		if card.Issue.ProjectID != scope.Project || card.Issue.WorkItemID != row.WorkItemID {
			return false, viewstore.ErrInvalidView
		}
		stored[position] = card.Issue
	}
	var hydrated map[tracker.NativeWorkItemID]bool
	if scope.Credential.HostedRole == "reporter" {
		if s.deps.HydrateWorkItemRelationshipFacts == nil {
			return false, hubapi.NativeWorkItemStorageUnavailable()
		}
		current := stored[1]
		if err := s.deps.HydrateWorkItemRelationshipFacts(ctx, scope, &current); err != nil {
			return false, err
		}
		hydrated = make(map[tracker.NativeWorkItemID]bool)
		for _, links := range [][]tracker.NativeDependency{current.Blockers, current.Dependents, current.Related} {
			for _, link := range links {
				hydrated[link.ID] = true
			}
		}
	}
	unchanged, err := s.boardRelationshipsUnchangedForViewer(ctx, scope, stored, hydrated)
	if err != nil {
		return false, err
	}
	return !unchanged, nil
}

func waitDeltaWorkItemID(row viewstore.BoardDelta) (tracker.NativeWorkItemID, bool) {
	switch row.Topic {
	case "card":
		return row.WorkItemID, row.WorkItemID != ""
	case "work_item", "activity", "human_action":
		id := row.RelatedID
		if id == "" {
			id = row.EntityID
		}
		if id == "" {
			id = string(row.WorkItemID)
		}
		return tracker.NativeWorkItemID(id), id != ""
	case "workspace", "action_run":
		if row.WorkItemID != "" {
			return row.WorkItemID, true
		}
		return "", false
	default:
		return "", false
	}
}

func safeWaitError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var refusal *apikey.Refusal
	if errors.As(err, &refusal) {
		return refusal
	}
	if errors.Is(err, operatortool.ErrAccessDenied) || errors.Is(err, accessstore.ErrDenied) {
		return operatortool.ErrAccessDenied
	}
	if errors.Is(err, corestore.ErrNotFound) {
		return explain.ErrNotFound
	}
	var native *hubapi.NativeError
	if errors.As(err, &native) {
		switch native.Status {
		case http.StatusUnauthorized, http.StatusForbidden:
			return operatortool.ErrAccessDenied
		case http.StatusNotFound:
			return explain.ErrNotFound
		case http.StatusBadRequest:
			return operatortool.ErrInvalidArguments
		}
	}
	return hubapi.SafeWorkReadError(err)
}
