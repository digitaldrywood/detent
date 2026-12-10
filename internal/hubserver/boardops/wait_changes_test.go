package boardops

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/explain"
	"github.com/digitaldrywood/detent/internal/hubsecrets"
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

type fakeWaitRepo struct {
	tenantstore.Repository
	mu           sync.Mutex
	secret       accessstore.Secret
	project      corestore.Project
	items        map[tracker.NativeWorkItemID]corestore.WorkItem
	deltas       []viewstore.BoardDelta
	replayFloor  int64
	memberRole   string
	onAfterDelta func(after int64, rows []viewstore.BoardDelta)
}

func (r *fakeWaitRepo) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(&fakeWaitReader{repo: r})
}

func (r *fakeWaitRepo) ReadTenantSnapshot(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(&fakeWaitReader{repo: r})
}

func (r *fakeWaitRepo) appendDelta(delta viewstore.BoardDelta) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	delta.Sequence = int64(len(r.deltas)) + 1
	r.deltas = append(r.deltas, delta)
	return delta.Sequence
}

type fakeWaitReader struct {
	tenantstore.Reader
	repo *fakeWaitRepo
}

func (r *fakeWaitReader) AccessSecret(_ context.Context, _ tracker.ProjectID, _ string) (accessstore.Secret, error) {
	return r.repo.secret, nil
}

func (r *fakeWaitReader) AccessCredential(_ context.Context, id string) (accessstore.Credential, error) {
	return accessstore.Credential{ID: id, Scope: "operator", KeyScope: "read", ProjectAccess: "all"}, nil
}

func (r *fakeWaitReader) Project(_ context.Context, _ tracker.ProjectID) (corestore.Project, error) {
	return r.repo.project, nil
}

func (r *fakeWaitReader) WorkItem(_ context.Context, _ tracker.ProjectID, id tracker.NativeWorkItemID) (corestore.WorkItem, error) {
	r.repo.mu.Lock()
	defer r.repo.mu.Unlock()
	item, ok := r.repo.items[id]
	if !ok {
		return corestore.WorkItem{}, corestore.ErrNotFound
	}
	return item, nil
}

func (r *fakeWaitReader) BoardAccessRevisions(_ context.Context, _, _ string) ([3]int64, error) {
	return [3]int64{1, 1, 1}, nil
}

func (r *fakeWaitReader) BoardDeliveryState(_ context.Context, _ tracker.ProjectID, subjects []viewstore.BoardDeliverySubject, _ time.Time) (viewstore.BoardDeliveryState, error) {
	r.repo.mu.Lock()
	head := viewstore.BoardSequence{Sequence: int64(len(r.repo.deltas)), ReplayFloor: r.repo.replayFloor}
	memberRole := r.repo.memberRole
	r.repo.mu.Unlock()
	access := make([]viewstore.BoardDeliveryAccess, len(subjects))
	for i := range subjects {
		access[i] = viewstore.BoardDeliveryAccess{Live: true, MemberRole: memberRole}
	}
	return viewstore.BoardDeliveryState{
		Head:        head,
		ProjectLive: true,
		Access:      access,
	}, nil
}

func (r *fakeWaitReader) BoardDeltas(_ context.Context, _ tracker.ProjectID, after int64, limit int) ([]viewstore.BoardDelta, error) {
	r.repo.mu.Lock()
	var rows []viewstore.BoardDelta
	for _, d := range r.repo.deltas {
		if d.Sequence > after {
			rows = append(rows, d)
			if len(rows) >= limit {
				break
			}
		}
	}
	hook := r.repo.onAfterDelta
	r.repo.mu.Unlock()
	if hook != nil {
		hook(after, rows)
	}
	return rows, nil
}

func newFakeWaitEnv(t *testing.T) (*Service, *workpage.Service, *fakeWaitRepo, hubscope.NativeScope, context.Context) {
	t.Helper()
	now := time.Date(2026, 12, 9, 20, 0, 0, 0, time.UTC)
	masterKey := sha256.Sum256([]byte("test-wait-master-key"))
	keysJSON := `{"1":"` + base64.StdEncoding.EncodeToString(masterKey[:]) + `"}`
	keyring, err := hubsecrets.FromEnvironment(func(name string) string {
		switch name {
		case "DETENT_HUB_SECRET_KEYS":
			return keysJSON
		case "DETENT_HUB_SECRET_KEY_VERSION":
			return "1"
		default:
			return ""
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	org := tracker.OrganizationID("org_example")
	project := tracker.ProjectID("prj_example")
	secret, _, err := workpage.NewSecret(keyring, func() time.Time { return now }, org)
	if err != nil {
		t.Fatal(err)
	}
	todo := "Todo"
	repo := &fakeWaitRepo{
		secret:  secret,
		project: corestore.Project{OrganizationID: org, ID: project, Slug: "example"},
		items: map[tracker.NativeWorkItemID]corestore.WorkItem{
			"wi_selected": {OrganizationID: org, ProjectID: project, NativeID: "wi_selected", Revision: 1, WorkflowStateName: &todo},
		},
	}
	repo.appendDelta(viewstore.BoardDelta{
		WorkItemID:     "wi_selected",
		Topic:          "work_item",
		EntityID:       "wi_selected",
		EntityRevision: new(int64(1)),
		Kind:           "upsert",
		Status:         "Todo",
		RelatedID:      "wi_selected",
	})

	svc := New(Deps{
		TenantRepository: repo,
		Clock:            func() time.Time { return now },
		SecretKeys:       keyring,
		AuthorizeAccessScope: func(context.Context, accessstore.Reader, hubscope.NativeScope, bool) error {
			return nil
		},
		AccessAuthority: func(scope hubscope.NativeScope, _ bool) accessstore.Authority {
			return accessstore.Authority{CredentialID: scope.Credential.ID}
		},
	})
	wp := workpage.New(workpage.Deps{
		Repository: repo,
		Keys:       keyring,
		Now:        func() time.Time { return now },
	})
	scope := hubscope.NativeScope{
		Organization: org,
		Project:      project,
		Credential:   hubapi.APICredential{ID: "key_example"},
	}
	identity := operatortool.Identity{
		PrincipalID:    "user_example",
		OrganizationID: string(org),
		CredentialID:   "key_example",
	}
	ctx := operatortool.WithConnection(t.Context(), operatortool.Connection{
		ID:       "conn_example",
		Identity: identity,
		Resolve: func(context.Context) (operatortool.Authority, error) {
			return operatortool.Authority{
				Identity: identity,
				Check:    func(context.Context, operatortool.Requirement) error { return nil },
			}, nil
		},
	})
	ctx = context.WithValue(ctx, hubscope.NativeOperatorScopeKey{}, func(context.Context) (hubscope.NativeScope, error) {
		return scope, nil
	})
	return svc, wp, repo, scope, ctx
}

func runWaitCall(t *testing.T, svc *Service, ctx context.Context, args operatortool.WaitForChangesArguments, hooks WaitHooks) operatortool.WaitForChangesResult {
	t.Helper()
	rawArgs, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	res, err := svc.ExecuteWaitForChanges(ctx, operatortool.Call{Name: operatortool.WaitForChanges, Arguments: rawArgs}, hooks)
	if err != nil {
		t.Fatalf("ExecuteWaitForChanges() error = %v", err)
	}
	var out operatortool.WaitForChangesResult
	if err := json.Unmarshal(res.Content, &out); err != nil {
		t.Fatalf("unmarshal WaitForChangesResult: %v", err)
	}
	return out
}

func TestWaitForChangesTimeoutDeliveryOverlap(t *testing.T) {
	t.Parallel()

	t.Run("timeout before deliver preserves safe cursor for replay", func(t *testing.T) {
		t.Parallel()
		svc, wp, repo, scope, ctx := newFakeWaitEnv(t)

		deltaScanned := make(chan struct{})
		releaseDeliver := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-releaseDeliver:
			default:
				close(releaseDeliver)
			}
		})
		repo.onAfterDelta = func(after int64, rows []viewstore.BoardDelta) {
			if after == 1 && len(rows) > 0 {
				close(deltaScanned)
				<-releaseDeliver
			}
		}

		var registered WaitRegistration
		regCh := make(chan struct{})
		timerCh := make(chan time.Time, 1)
		waitSec := 5
		hooks := WaitHooks{
			WorkPage: wp,
			Register: func(reg WaitRegistration) (<-chan struct{}, func(), bool) {
				registered = reg
				close(regCh)
				return make(chan struct{}), func() {}, true
			},
			NewTimer: func(time.Duration) (<-chan time.Time, func()) {
				return timerCh, func() {}
			},
		}

		resCh := make(chan operatortool.WaitForChangesResult, 1)
		go func() {
			resCh <- runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
				ProjectID:      string(scope.Project),
				WorkItemIDs:    []string{"wi_selected"},
				TimeoutSeconds: &waitSec,
			}, hooks)
		}()

		<-regCh
		wantSeq := repo.appendDelta(viewstore.BoardDelta{
			WorkItemID:     "wi_selected",
			Topic:          "work_item",
			EntityID:       "wi_selected",
			EntityRevision: new(int64(2)),
			Kind:           "upsert",
			Status:         "In Progress",
			RelatedID:      "wi_selected",
		})

		deliverDone := make(chan error, 1)
		go func() {
			_, _, _, _, err := svc.DeliverBoardWaiter(ctx, scope, registered.Waiter, 64, wp)
			deliverDone <- err
		}()

		<-deltaScanned
		timerCh <- time.Now()
		timedOut := <-resCh
		close(releaseDeliver)
		if err := <-deliverDone; err != nil {
			t.Fatalf("DeliverBoardWaiter() error = %v", err)
		}

		if !timedOut.TimedOut || len(timedOut.Changes) != 0 || timedOut.Sequence != 1 {
			t.Fatalf("timed out result = %+v, want timed_out=true changes=[] sequence=1", timedOut)
		}

		repo.mu.Lock()
		repo.onAfterDelta = nil
		repo.mu.Unlock()
		zero := 0
		replayed := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
			ProjectID:      string(scope.Project),
			WorkItemIDs:    []string{"wi_selected"},
			Cursor:         timedOut.Cursor,
			TimeoutSeconds: &zero,
		}, WaitHooks{WorkPage: wp})
		if len(replayed.Changes) != 1 || replayed.Changes[0].Sequence != wantSeq || replayed.Changes[0].State != "In Progress" {
			t.Fatalf("replay from timeout cursor = %+v, want change at seq %d state In Progress", replayed, wantSeq)
		}
	})

	t.Run("concurrent delivery and timeout either delivers or replays without loss", func(t *testing.T) {
		t.Parallel()
		for range 16 {
			svc, wp, repo, scope, ctx := newFakeWaitEnv(t)

			var registered WaitRegistration
			regCh := make(chan struct{})
			timerCh := make(chan time.Time, 1)
			waitSec := 5
			hooks := WaitHooks{
				WorkPage: wp,
				Register: func(reg WaitRegistration) (<-chan struct{}, func(), bool) {
					registered = reg
					close(regCh)
					return make(chan struct{}), func() {}, true
				},
				NewTimer: func(time.Duration) (<-chan time.Time, func()) {
					return timerCh, func() {}
				},
			}

			resCh := make(chan operatortool.WaitForChangesResult, 1)
			go func() {
				resCh <- runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
					ProjectID:      string(scope.Project),
					WorkItemIDs:    []string{"wi_selected"},
					TimeoutSeconds: &waitSec,
				}, hooks)
			}()

			<-regCh
			wantSeq := repo.appendDelta(viewstore.BoardDelta{
				WorkItemID:     "wi_selected",
				Topic:          "work_item",
				EntityID:       "wi_selected",
				EntityRevision: new(int64(2)),
				Kind:           "upsert",
				Status:         "Done",
				RelatedID:      "wi_selected",
			})

			start := make(chan struct{})
			deliverDone := make(chan error, 1)
			go func() {
				<-start
				_, _, _, _, err := svc.DeliverBoardWaiter(ctx, scope, registered.Waiter, 64, wp)
				deliverDone <- err
			}()
			go func() {
				<-start
				timerCh <- time.Now()
			}()
			close(start)

			got := <-resCh
			if err := <-deliverDone; err != nil {
				t.Fatalf("DeliverBoardWaiter() error = %v", err)
			}

			if len(got.Changes) == 1 {
				if got.Changes[0].Sequence != wantSeq || got.Changes[0].State != "Done" {
					t.Fatalf("immediate delivery = %+v, want seq %d state Done", got, wantSeq)
				}
				continue
			}
			if !got.TimedOut || got.Sequence >= wantSeq {
				t.Fatalf("timeout result advanced past undelivered change: %+v (wantSeq=%d)", got, wantSeq)
			}
			zero := 0
			replayed := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
				ProjectID:      string(scope.Project),
				WorkItemIDs:    []string{"wi_selected"},
				Cursor:         got.Cursor,
				TimeoutSeconds: &zero,
			}, WaitHooks{WorkPage: wp})
			if len(replayed.Changes) != 1 || replayed.Changes[0].Sequence != wantSeq || replayed.Changes[0].State != "Done" {
				t.Fatalf("replay from timeout cursor missed change: %+v (wantSeq=%d)", replayed, wantSeq)
			}
		}
	})
}

func TestWaitForChangesZeroTimeoutScanBudgetSetsHasMore(t *testing.T) {
	t.Parallel()
	svc, wp, repo, scope, ctx := newFakeWaitEnv(t)

	const unrelatedCount = waitInitialMaxPage * waitScanPageSize
	for i := range unrelatedCount {
		repo.appendDelta(viewstore.BoardDelta{
			WorkItemID:     "wi_unrelated",
			Topic:          "work_item",
			EntityID:       "wi_unrelated",
			EntityRevision: new(int64(i + 2)),
			Kind:           "upsert",
			Status:         "Todo",
			RelatedID:      "wi_unrelated",
		})
	}
	wantSeq := repo.appendDelta(viewstore.BoardDelta{
		WorkItemID:     "wi_selected",
		Topic:          "work_item",
		EntityID:       "wi_selected",
		EntityRevision: new(int64(2)),
		Kind:           "upsert",
		Status:         "In Progress",
		RelatedID:      "wi_selected",
	})

	after := int64(1)
	zero := 0
	first := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
		ProjectID:      string(scope.Project),
		WorkItemIDs:    []string{"wi_selected"},
		AfterSequence:  &after,
		TimeoutSeconds: &zero,
	}, WaitHooks{WorkPage: wp})
	if len(first.Changes) != 0 || !first.HasMore || first.Sequence != 1+unrelatedCount {
		t.Fatalf("first scan = %+v, want empty changes with has_more=true at sequence %d", first, 1+unrelatedCount)
	}

	second := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
		ProjectID:      string(scope.Project),
		WorkItemIDs:    []string{"wi_selected"},
		Cursor:         first.Cursor,
		TimeoutSeconds: &zero,
	}, WaitHooks{WorkPage: wp})
	if len(second.Changes) != 1 || second.Changes[0].Sequence != wantSeq || second.Changes[0].State != "In Progress" || second.HasMore {
		t.Fatalf("second scan = %+v, want selected change at seq %d with has_more=false", second, wantSeq)
	}
}

func TestWaitForChangesCommitBetweenInitialCheckAndRegister(t *testing.T) {
	t.Parallel()
	svc, wp, repo, scope, ctx := newFakeWaitEnv(t)

	waitSec := 5
	var wantSeq int64
	hooks := WaitHooks{
		WorkPage: wp,
		Register: func(reg WaitRegistration) (<-chan struct{}, func(), bool) {
			wantSeq = repo.appendDelta(viewstore.BoardDelta{
				WorkItemID:     "wi_selected",
				Topic:          "work_item",
				EntityID:       "wi_selected",
				EntityRevision: new(int64(2)),
				Kind:           "upsert",
				Status:         "In Progress",
				RelatedID:      "wi_selected",
			})
			go func() {
				_, _, _, _, _ = svc.DeliverBoardWaiter(ctx, scope, reg.Waiter, 64, wp)
			}()
			return make(chan struct{}), func() {}, true
		},
		NewTimer: func(time.Duration) (<-chan time.Time, func()) {
			return make(chan time.Time), func() {}
		},
	}

	got := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
		ProjectID:      string(scope.Project),
		WorkItemIDs:    []string{"wi_selected"},
		TimeoutSeconds: &waitSec,
	}, hooks)
	if len(got.Changes) != 1 || got.Changes[0].Sequence != wantSeq || got.Changes[0].State != "In Progress" {
		t.Fatalf("commit between initial check and register = %+v, want seq %d state In Progress", got, wantSeq)
	}
}

func TestWaitForChangesReporterReplayFailsClosedOnMissingOrReassignedItem(t *testing.T) {
	t.Parallel()
	svc, wp, repo, scope, ctx := newFakeWaitEnv(t)

	scope.Credential.HostedRole = "reporter"
	owner := scope.Actor().PrincipalID
	item := repo.items["wi_selected"]
	item.ActorPrincipalID = &owner
	repo.items["wi_selected"] = item
	ctx = context.WithValue(ctx, hubscope.NativeOperatorScopeKey{}, func(context.Context) (hubscope.NativeScope, error) {
		return scope, nil
	})

	zero := 0
	initial := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
		ProjectID:      string(scope.Project),
		WorkItemIDs:    []string{"wi_selected"},
		TimeoutSeconds: &zero,
	}, WaitHooks{WorkPage: wp})

	other := "user_other"
	item.ActorPrincipalID = &other
	repo.items["wi_selected"] = item
	repo.appendDelta(viewstore.BoardDelta{
		WorkItemID:     "wi_selected",
		Topic:          "work_item",
		EntityID:       "wi_selected",
		EntityRevision: new(int64(2)),
		Kind:           "upsert",
		Status:         "Done",
		RelatedID:      "wi_selected",
	})
	delete(repo.items, "wi_selected")
	lastSeq := repo.appendDelta(viewstore.BoardDelta{
		WorkItemID: "wi_selected",
		Topic:      "work_item",
		EntityID:   "wi_selected",
		Kind:       "delete",
		RelatedID:  "wi_selected",
	})

	replayed := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
		ProjectID:      string(scope.Project),
		WorkItemIDs:    []string{"wi_selected"},
		Cursor:         initial.Cursor,
		TimeoutSeconds: &zero,
	}, WaitHooks{WorkPage: wp})
	if len(replayed.Changes) != 0 || replayed.Sequence != lastSeq {
		t.Fatalf("reporter replay leaked unowned/missing item deltas: %+v (want empty changes at seq %d)", replayed, lastSeq)
	}
}

func TestWaitForChangesRoleDowngradeAfterScopeResolution(t *testing.T) {
	t.Parallel()

	for _, roleCase := range []struct {
		name      string
		scopeRole string
	}{
		{name: "member_to_reporter", scopeRole: "member"},
		{name: "viewer_to_reporter", scopeRole: "viewer"},
	} {
		t.Run(roleCase.name, func(t *testing.T) {
			t.Parallel()
			svc, wp, repo, scope, ctx := newFakeWaitEnv(t)

			scope.Credential.HostedRole = roleCase.scopeRole
			owner := scope.Actor().PrincipalID
			other := "user_other"
			todo := "Todo"
			repo.items["wi_owned"] = corestore.WorkItem{
				OrganizationID:    scope.Organization,
				ProjectID:         scope.Project,
				NativeID:          "wi_owned",
				Revision:          1,
				WorkflowStateName: &todo,
				ActorPrincipalID:  &owner,
			}
			repo.items["wi_unowned"] = corestore.WorkItem{
				OrganizationID:    scope.Organization,
				ProjectID:         scope.Project,
				NativeID:          "wi_unowned",
				Revision:          1,
				WorkflowStateName: &todo,
				ActorPrincipalID:  &other,
			}

			ctx = context.WithValue(ctx, hubscope.NativeOperatorScopeKey{}, func(context.Context) (hubscope.NativeScope, error) {
				repo.mu.Lock()
				repo.memberRole = "reporter"
				repo.mu.Unlock()
				return scope, nil
			})

			zero := 0
			after := int64(0)
			repo.appendDelta(viewstore.BoardDelta{
				WorkItemID:     "wi_unowned",
				Topic:          "work_item",
				EntityID:       "wi_unowned",
				EntityRevision: new(int64(2)),
				Kind:           "upsert",
				Status:         "In Progress",
				RelatedID:      "wi_unowned",
			})
			ownedInitialSeq := repo.appendDelta(viewstore.BoardDelta{
				WorkItemID:     "wi_owned",
				Topic:          "work_item",
				EntityID:       "wi_owned",
				EntityRevision: new(int64(2)),
				Kind:           "upsert",
				Status:         "In Progress",
				RelatedID:      "wi_owned",
			})

			for _, tc := range []struct {
				name string
				args operatortool.WaitForChangesArguments
			}{
				{
					name: "initial_head",
					args: operatortool.WaitForChangesArguments{
						ProjectID:      string(scope.Project),
						WorkItemIDs:    []string{"wi_owned", "wi_unowned"},
						TimeoutSeconds: &zero,
					},
				},
				{
					name: "initial_after_sequence",
					args: operatortool.WaitForChangesArguments{
						ProjectID:      string(scope.Project),
						WorkItemIDs:    []string{"wi_owned", "wi_unowned"},
						AfterSequence:  &after,
						TimeoutSeconds: &zero,
					},
				},
			} {
				raw, err := json.Marshal(tc.args)
				if err != nil {
					t.Fatal(err)
				}
				_, err = svc.ExecuteWaitForChanges(ctx, operatortool.Call{Name: operatortool.WaitForChanges, Arguments: raw}, WaitHooks{WorkPage: wp})
				if !errors.Is(err, explain.ErrNotFound) {
					t.Fatalf("%s: expected ErrNotFound for unowned item after %s downgrade, got %v", tc.name, roleCase.name, err)
				}
			}

			ownedOnly := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
				ProjectID:      string(scope.Project),
				WorkItemIDs:    []string{"wi_owned"},
				AfterSequence:  &after,
				TimeoutSeconds: &zero,
			}, WaitHooks{WorkPage: wp})
			if len(ownedOnly.Changes) != 1 || ownedOnly.Changes[0].WorkItemID != "wi_owned" || ownedOnly.Changes[0].Sequence != ownedInitialSeq || ownedOnly.Changes[0].State != "In Progress" {
				t.Fatalf("owned-only after_sequence after %s downgrade = %+v, want wi_owned seq %d In Progress", roleCase.name, ownedOnly, ownedInitialSeq)
			}

			caller := waitPageCaller(scope)
			_, _, key, err := wp.ReadWaitCursor(ctx, caller, scope.Project, []string{"wi_owned", "wi_unowned"}, "")
			if err != nil {
				t.Fatal(err)
			}
			encodedCursor, err := workpage.EncodeWaitCursor(wp.NewWaitCursor(caller, scope.Project, []string{"wi_owned", "wi_unowned"}, ownedInitialSeq, ""), key)
			if err != nil {
				t.Fatal(err)
			}
			repo.appendDelta(viewstore.BoardDelta{
				WorkItemID:     "wi_unowned",
				Topic:          "work_item",
				EntityID:       "wi_unowned",
				EntityRevision: new(int64(3)),
				Kind:           "upsert",
				Status:         "Done",
				RelatedID:      "wi_unowned",
			})
			ownedSeq := repo.appendDelta(viewstore.BoardDelta{
				WorkItemID:     "wi_owned",
				Topic:          "work_item",
				EntityID:       "wi_owned",
				EntityRevision: new(int64(3)),
				Kind:           "upsert",
				Status:         "Done",
				RelatedID:      "wi_owned",
			})

			replayed := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
				ProjectID:      string(scope.Project),
				WorkItemIDs:    []string{"wi_owned", "wi_unowned"},
				Cursor:         encodedCursor,
				TimeoutSeconds: &zero,
			}, WaitHooks{WorkPage: wp})
			if len(replayed.Changes) != 1 || replayed.Changes[0].WorkItemID != "wi_owned" || replayed.Changes[0].Sequence != ownedSeq || replayed.Changes[0].State != "Done" {
				t.Fatalf("replay after %s downgrade leaked unowned item or missed owned item: %+v", roleCase.name, replayed)
			}
		})
	}
}

type fakeDetailStore struct {
	mu   sync.Mutex
	data map[string][]byte
}

func (f *fakeDetailStore) StoreDetail(_ context.Context, org string, payload []byte) (attachment.ArchiveReference, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.data == nil {
		f.data = map[string][]byte{}
	}
	sum := sha256.Sum256(payload)
	digest := hex.EncodeToString(sum[:])
	key, err := attachment.ArchiveKey(org, digest)
	if err != nil {
		return attachment.ArchiveReference{}, err
	}
	f.data[key] = append([]byte(nil), payload...)
	return attachment.ArchiveReference{
		Key:              key,
		SHA256:           digest,
		CompressedSize:   int64(len(payload)),
		UncompressedSize: int64(len(payload)),
		Codec:            "gzip",
		SchemaVersion:    1,
		Kind:             "archive",
		Retention:        attachment.ArchiveRetention,
	}, nil
}

func (f *fakeDetailStore) ReadDetail(_ context.Context, _ string, ref attachment.ArchiveReference) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	raw, ok := f.data[ref.Key]
	if !ok {
		return nil, corestore.ErrNotFound
	}
	return append([]byte(nil), raw...), nil
}

func TestWaitForChangesDeliversRelationshipsOnlyCardDelta(t *testing.T) {
	t.Parallel()
	svc, wp, repo, scope, ctx := newFakeWaitEnv(t)
	details := &fakeDetailStore{}
	allowedProjects := map[tracker.ProjectID]bool{scope.Project: true}
	svc.deps.RunDetailStore = func() attachment.DetailStore { return details }
	svc.deps.RelationshipProjectAccess = func(_ context.Context, _ hubscope.NativeScope, projects map[tracker.ProjectID]bool) (map[tracker.ProjectID]bool, error) {
		out := map[tracker.ProjectID]bool{}
		for p := range projects {
			if allowedProjects[p] {
				out[p] = true
			}
		}
		return out, nil
	}
	repo.items["wi_dep"] = corestore.WorkItem{NativeID: "wi_dep", ActorPrincipalID: new("prn_owner")}
	repo.items["wi_other"] = corestore.WorkItem{NativeID: "wi_other", ActorPrincipalID: new("prn_other")}

	storeCard := func(itemID tracker.NativeWorkItemID, blockers []tracker.NativeDependency) *attachment.ArchiveReference {
		t.Helper()
		ref, err := viewstore.NewContent(details).PrepareBoard(t.Context(), tracker.NativeBoardCard{
			Issue: tracker.NativeIssue{
				NativeReference: tracker.NativeReference{
					OrganizationID: scope.Organization,
					ProjectID:      scope.Project,
					WorkItemID:     itemID,
					Revision:       1,
				},
				Blockers: blockers,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		return &ref
	}

	zero := 0
	initial := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
		ProjectID:      string(scope.Project),
		WorkItemIDs:    []string{"wi_dep"},
		TimeoutSeconds: &zero,
	}, WaitHooks{WorkPage: wp})

	// 1. Hidden cross-project blocker change is suppressed and advances the cursor with an empty change list.
	hiddenPrev := storeCard("wi_dep", []tracker.NativeDependency{{ID: "wi_hidden", ProjectID: "prj_hidden", State: "Todo"}})
	hiddenCurr := storeCard("wi_dep", []tracker.NativeDependency{{ID: "wi_hidden", ProjectID: "prj_hidden", State: "Done", Terminal: true}})
	hiddenSeq := repo.appendDelta(viewstore.BoardDelta{
		WorkItemID:     "wi_dep",
		Topic:          "card",
		EntityID:       "wi_dep",
		EntityRevision: new(int64(1)),
		Kind:           "upsert",
		Status:         viewstore.BoardDeltaRelationshipsOnly,
		Previous:       hiddenPrev,
		Current:        hiddenCurr,
	})
	afterHidden := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
		ProjectID:      string(scope.Project),
		WorkItemIDs:    []string{"wi_dep"},
		Cursor:         initial.Cursor,
		TimeoutSeconds: &zero,
	}, WaitHooks{WorkPage: wp})
	if len(afterHidden.Changes) != 0 || afterHidden.Sequence != hiddenSeq || afterHidden.ResyncRequired {
		t.Fatalf("after hidden blocker = %+v, want empty changes at seq %d", afterHidden, hiddenSeq)
	}

	// 2. Visible same-project blocker change is delivered.
	repo.appendDelta(viewstore.BoardDelta{
		WorkItemID:     "wi_other",
		Topic:          "card",
		EntityID:       "wi_other",
		EntityRevision: new(int64(1)),
		Kind:           "upsert",
		Status:         viewstore.BoardDeltaRelationshipsOnly,
		Current:        &attachment.ArchiveReference{Key: "other"},
	})
	visiblePrev := storeCard("wi_dep", []tracker.NativeDependency{{ID: "wi_blocker", ProjectID: scope.Project, State: "Todo"}})
	visibleCurr := storeCard("wi_dep", []tracker.NativeDependency{{ID: "wi_blocker", ProjectID: scope.Project, State: "Done", Terminal: true}})
	depSeq := repo.appendDelta(viewstore.BoardDelta{
		WorkItemID:     "wi_dep",
		Topic:          "card",
		EntityID:       "wi_dep",
		EntityRevision: new(int64(1)),
		Kind:           "upsert",
		Status:         viewstore.BoardDeltaRelationshipsOnly,
		Previous:       visiblePrev,
		Current:        visibleCurr,
	})

	replayed := runWaitCall(t, svc, ctx, operatortool.WaitForChangesArguments{
		ProjectID:      string(scope.Project),
		WorkItemIDs:    []string{"wi_dep"},
		Cursor:         afterHidden.Cursor,
		TimeoutSeconds: &zero,
	}, WaitHooks{WorkPage: wp})
	if len(replayed.Changes) != 1 {
		t.Fatalf("changes = %+v, want 1 relationships card delta", replayed.Changes)
	}
	ch := replayed.Changes[0]
	if ch.WorkItemID != "wi_dep" || ch.Sequence != depSeq || ch.Topic != "card" || ch.Kind != "upsert" || ch.Status != viewstore.BoardDeltaRelationshipsOnly {
		t.Fatalf("change = %+v, want relationships card upsert for wi_dep at seq %d", ch, depSeq)
	}
}

func TestWaitForChangesRevalidateRejectsRevokedKeyOnDeliveryAndTimeout(t *testing.T) {
	t.Parallel()
	revokedErr := &apikey.Refusal{Code: "key_inactive", Message: "The key is expired or revoked"}

	for _, tc := range []struct {
		name      string
		trigger   string
		wantCode  string
		wantError error
	}{
		{name: "revoked before change delivery", trigger: "change", wantCode: "key_inactive"},
		{name: "revoked before idle timeout", trigger: "timeout", wantCode: "key_inactive"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			svc, wp, repo, scope, ctx := newFakeWaitEnv(t)
			var registered WaitRegistration
			regCh := make(chan struct{}, 1)
			timerCh := make(chan time.Time, 1)
			subDone := make(chan struct{})

			hooks := WaitHooks{
				WorkPage: wp,
				Register: func(reg WaitRegistration) (<-chan struct{}, func(), bool) {
					registered = reg
					regCh <- struct{}{}
					return subDone, func() {}, true
				},
				NewTimer: func(time.Duration) (<-chan time.Time, func()) {
					return timerCh, func() {}
				},
				Revalidate: func(context.Context, hubscope.NativeScope) (hubscope.NativeScope, error) {
					return hubscope.NativeScope{}, revokedErr
				},
			}

			waitSec := 5
			rawArgs, err := json.Marshal(operatortool.WaitForChangesArguments{
				ProjectID:      string(scope.Project),
				WorkItemIDs:    []string{"wi_selected"},
				TimeoutSeconds: &waitSec,
			})
			if err != nil {
				t.Fatal(err)
			}

			type callRes struct {
				res operatortool.Result
				err error
			}
			done := make(chan callRes, 1)
			go func() {
				res, err := svc.ExecuteWaitForChanges(ctx, operatortool.Call{
					Name:      operatortool.WaitForChanges,
					Arguments: rawArgs,
				}, hooks)
				done <- callRes{res: res, err: err}
			}()

			<-regCh
			if tc.trigger == "change" {
				repo.appendDelta(viewstore.BoardDelta{
					WorkItemID:     "wi_selected",
					Topic:          "work_item",
					EntityID:       "wi_selected",
					EntityRevision: new(int64(2)),
					Kind:           "upsert",
					Status:         "Done",
					RelatedID:      "wi_selected",
				})
				_, _, _, _, deliverErr := svc.DeliverBoardWaiter(ctx, registered.Scope, registered.Waiter, 64, wp)
				if deliverErr == nil {
					t.Fatal("DeliverBoardWaiter succeeded after revocation")
				}
				registered.Waiter.Deliver(WaitOutcome{Err: deliverErr})
			} else {
				timerCh <- time.Now()
			}

			got := <-done
			var refusal *apikey.Refusal
			if !errors.As(got.err, &refusal) || refusal.Code != tc.wantCode {
				t.Fatalf("ExecuteWaitForChanges err = %v (res=%s), want refusal %q", got.err, string(got.res.Content), tc.wantCode)
			}
			if len(got.res.Content) != 0 {
				t.Fatalf("revoked wait returned content %s, want empty", string(got.res.Content))
			}
		})
	}
}
