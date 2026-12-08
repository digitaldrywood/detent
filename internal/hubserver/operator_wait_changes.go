package hubserver

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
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

type boardWaitOutcome struct {
	result operatortool.WaitForChangesResult
	err    error
}

type boardWaiter struct {
	mu           sync.Mutex
	workItems    map[tracker.NativeWorkItemID]struct{}
	canonicalIDs []string
	sequence     int64
	grantVersion string
	key          []byte
	done         chan boardWaitOutcome
	sent         bool
}

func (w *boardWaiter) deliver(outcome boardWaitOutcome) {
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

func (w *boardWaiter) position() (int64, string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sequence, w.grantVersion
}

func (w *boardWaiter) advance(sequence int64, grantVersion string) {
	w.mu.Lock()
	w.sequence = sequence
	w.grantVersion = grantVersion
	w.mu.Unlock()
}

type waitCheckOutput struct {
	result       operatortool.WaitForChangesResult
	access       viewstore.BoardDeliveryAccess
	hasChanges   bool
	more         bool
	sequence     int64
	grantVersion string
}

func (s *Service) executeWaitForChanges(ctx context.Context, call operatortool.Call) (operatortool.Result, error) {
	args, err := operatortool.DecodeWaitForChangesArguments(call.Arguments)
	if err != nil {
		return operatortool.Result{}, err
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

	caller := workPageCaller(scope)
	wp := s.workPageService()
	decoded, expired, key, err := wp.ReadWaitCursor(ctx, caller, scope.Project, canonicalIDs, args.Cursor)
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

	out, err := s.checkWaitForChanges(ctx, scope, selected, canonicalIDs, since, expectedGrant, hasCursor, expired, hasAfter, waitScanPageSize, waitInitialMaxPage, key)
	if err != nil {
		return operatortool.Result{}, safeWaitError(err)
	}
	if out.result.ResyncRequired || out.hasChanges || timeoutSeconds == 0 {
		return operatortool.EncodeResult(out.result)
	}

	d := s.dashboard
	if d == nil {
		return operatortool.Result{}, safeWaitError(hubapi.NativeWorkItemStorageUnavailable())
	}

	waiter := &boardWaiter{
		workItems:    selected,
		canonicalIDs: canonicalIDs,
		sequence:     out.sequence,
		grantVersion: out.grantVersion,
		key:          key,
		done:         make(chan boardWaitOutcome, 1),
	}
	now := s.config.Clock()
	sub := &dashboardSubscription{
		scope:        scope,
		sequence:     out.sequence,
		grantVersion: out.grantVersion,
		access:       out.access,
		authAt:       now.Add(20 * time.Second),
		waiter:       waiter,
	}
	if !d.add(sub) {
		return operatortool.Result{}, safeWaitError(hubapi.NativeWorkItemStorageUnavailable())
	}
	defer d.remove(sub)

	timer := d.config.NewTimer(time.Duration(timeoutSeconds) * time.Second)
	defer timer.Stop()

	select {
	case outcome := <-waiter.done:
		if outcome.err != nil {
			return operatortool.Result{}, safeWaitError(outcome.err)
		}
		return operatortool.EncodeResult(outcome.result)
	case <-ctx.Done():
		return operatortool.Result{}, ctx.Err()
	case <-sub.done:
		select {
		case outcome := <-waiter.done:
			if outcome.err != nil {
				return operatortool.Result{}, safeWaitError(outcome.err)
			}
			return operatortool.EncodeResult(outcome.result)
		default:
			return operatortool.Result{}, safeWaitError(hubapi.NativeWorkItemStorageUnavailable())
		}
	case <-timer.C:
		d.remove(sub)
		select {
		case outcome := <-waiter.done:
			if outcome.err != nil {
				return operatortool.Result{}, safeWaitError(outcome.err)
			}
			return operatortool.EncodeResult(outcome.result)
		default:
		}
		seq, grant := waiter.position()
		encoded, err := workpage.EncodeWaitCursor(wp.NewWaitCursor(caller, scope.Project, canonicalIDs, seq, grant), key)
		if err != nil {
			return operatortool.Result{}, safeWaitError(err)
		}
		return operatortool.EncodeResult(operatortool.WaitForChangesResult{
			ProjectID: string(scope.Project),
			Cursor:    encoded,
			Sequence:  seq,
			Changes:   []operatortool.WorkItemChange{},
			TimedOut:  true,
		})
	}
}

func (s *Service) deliverBoardWaiter(ctx context.Context, d *dashboardDelivery, sub *dashboardSubscription) (bool, error) {
	w := sub.waiter
	seq, grant := w.position()
	out, err := s.checkWaitForChanges(ctx, sub.scope, w.workItems, w.canonicalIDs, seq, grant, true, false, false, min(d.config.PageSize, corestore.MaxPageSize), 1, w.key)
	if err != nil {
		return false, err
	}
	sub.sequence = out.sequence
	sub.grantVersion = out.grantVersion
	w.advance(out.sequence, out.grantVersion)
	if out.result.ResyncRequired || out.hasChanges {
		sub.terminal = true
		w.deliver(boardWaitOutcome{result: out.result})
		return false, nil
	}
	return out.more, nil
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
) (waitCheckOutput, error) {
	repository, ok := s.config.TenantRepository.(tenantstore.SnapshotRepository)
	if !ok {
		return waitCheckOutput{}, hubapi.NativeWorkItemStorageUnavailable()
	}
	now := s.config.Clock()
	authority := s.accessAuthority(scope, false)
	subject := viewstore.BoardDeliverySubject{
		CredentialID:   authority.CredentialID,
		CredentialHash: authority.Hash,
		UserID:         authority.UserID,
		MembershipID:   authority.MembershipID,
		SessionHash:    authority.SessionHash,
	}

	var out waitCheckOutput
	changes := []operatortool.WorkItemChange{}
	resyncRequired := false
	resyncReason := ""
	var head viewstore.BoardSequence
	var grantVersion string

	err := repository.ReadTenantSnapshot(ctx, scope.Organization, corestore.Serving, func(r tenantstore.Reader) error {
		if err := s.AuthorizeAccessScope(ctx, r, scope, false); err != nil {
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
		head = state.Head

		grantVersion, err = s.boardAccessVersion(ctx, r, scope)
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
				if scope.Credential.HostedRole == "reporter" && !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(row.ActorPrincipalID)}) {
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

		for page := 0; page < maxPages && since < head.Sequence; page++ {
			rows, err := r.BoardDeltas(ctx, scope.Project, since, min(pageSize, corestore.MaxPageSize))
			if err != nil {
				return err
			}
			if len(rows) == 0 && since < head.Sequence {
				resyncRequired, resyncReason, since = true, "history_gap", head.Sequence
				changes = []operatortool.WorkItemChange{}
				return nil
			}
			for _, row := range rows {
				if row.Sequence > head.Sequence {
					break
				}
				if row.Sequence != since+1 {
					resyncRequired, resyncReason, since = true, "history_gap", head.Sequence
					changes = []operatortool.WorkItemChange{}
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
				if scope.Credential.HostedRole == "reporter" {
					if cached && !scope.ReporterOwns(tracker.Actor{PrincipalID: hubapi.StringValue(itemRow.ActorPrincipalID)}) {
						continue
					}
					if !cached && row.Kind != "delete" {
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
				if cached {
					change.State = hubapi.StringValue(itemRow.WorkflowStateName)
				}
				if row.EntityID != "" && row.EntityID != string(itemID) {
					change.EntityID = row.EntityID
				}
				if row.RelatedID != "" && row.RelatedID != string(itemID) {
					change.RelatedID = row.RelatedID
				}
				changes = append(changes, change)
			}
			if len(changes) > 0 {
				break
			}
		}
		return nil
	})
	if err != nil {
		return waitCheckOutput{}, err
	}

	caller := workPageCaller(scope)
	encoded, err := workpage.EncodeWaitCursor(s.workPageService().NewWaitCursor(caller, scope.Project, canonicalIDs, since, grantVersion), key)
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
		HasMore:        !resyncRequired && out.hasChanges && since < head.Sequence,
	}
	return out, nil
}

func waitDeltaWorkItemID(row viewstore.BoardDelta) (tracker.NativeWorkItemID, bool) {
	switch row.Topic {
	case "card":
		if row.Status == viewstore.BoardDeltaRelationshipsOnly {
			return "", false
		}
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
	if errors.Is(err, accessstore.ErrDenied) {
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
