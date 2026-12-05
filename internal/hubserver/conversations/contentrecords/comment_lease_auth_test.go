package contentrecords

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/hubserver/accessstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type stubCommentFenceWriter struct {
	tenantstore.Writer
	items             map[tracker.ProjectID]map[tracker.NativeWorkItemID]corestore.WorkItem
	attempts          map[int64]leasestore.Attempt
	unreleasedByIssue map[int64]leasestore.Lease
	leases            map[string]leasestore.Lease
	runners           map[string]runnerstore.Identity
	credentials       map[string]accessstore.Credential
	projectAuthorized map[tracker.ProjectID]bool
}

func (w *stubCommentFenceWriter) LockWorkItem(_ context.Context, project tracker.ProjectID, nativeID tracker.NativeWorkItemID) (corestore.WorkItem, error) {
	if item, ok := w.items[project][nativeID]; ok {
		return item, nil
	}
	return corestore.WorkItem{}, corestore.ErrNotFound
}

func (w *stubCommentFenceWriter) LatestAttempt(_ context.Context, issueID int64) (leasestore.Attempt, error) {
	if attempt, ok := w.attempts[issueID]; ok {
		return attempt, nil
	}
	return leasestore.Attempt{}, corestore.ErrNotFound
}

func (w *stubCommentFenceWriter) LockUnreleasedIssueLease(_ context.Context, issueID int64) (leasestore.Lease, error) {
	if lease, ok := w.unreleasedByIssue[issueID]; ok {
		return lease, nil
	}
	return leasestore.Lease{}, corestore.ErrNotFound
}

func (w *stubCommentFenceWriter) RunnerForLease(_ context.Context, leaseID string) (runnerstore.Identity, error) {
	if identity, ok := w.runners[leaseID]; ok {
		return identity, nil
	}
	return runnerstore.Identity{}, corestore.ErrNotFound
}

func (w *stubCommentFenceWriter) LockLease(_ context.Context, leaseID string) (leasestore.Lease, error) {
	if lease, ok := w.leases[leaseID]; ok {
		return lease, nil
	}
	return leasestore.Lease{}, corestore.ErrNotFound
}

func (w *stubCommentFenceWriter) AccessCredential(_ context.Context, id string) (accessstore.Credential, error) {
	if cred, ok := w.credentials[id]; ok {
		return cred, nil
	}
	return accessstore.Credential{}, corestore.ErrNotFound
}

func (w *stubCommentFenceWriter) RunnerProjectAuthorized(_ context.Context, _ string, project tracker.ProjectID, _ time.Time) (bool, error) {
	return w.projectAuthorized[project], nil
}

func TestAuthorizeWorkerItemFenceCommentLeaseMatrix(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	org := tracker.OrganizationID("org_example")
	project := tracker.ProjectID("prj_example")
	otherProject := tracker.ProjectID("prj_other")
	tokenHash := apikey.HashToken("example-worker-token")
	credID := "cred_worker_1"
	runnerID := "runner_1"
	machineID := tracker.MachineID("machine_1")
	leaseID := tracker.LeaseID("lease_1")
	releasedAt := now.Add(-time.Second)
	expires := now.Add(5 * time.Minute)
	expired := now.Add(-time.Second)

	leasedItem := corestore.WorkItem{ID: 101, ProjectID: project, NativeID: "wi_leased", Revision: 3, EventSequence: 4}
	siblingItem := corestore.WorkItem{ID: 102, ProjectID: project, NativeID: "wi_sibling", Revision: 2, EventSequence: 1}
	freshItem := corestore.WorkItem{ID: 104, ProjectID: project, NativeID: "wi_fresh", Revision: 1, EventSequence: 0}
	otherProjectItem := corestore.WorkItem{ID: 103, ProjectID: otherProject, NativeID: "wi_other_project", Revision: 1, EventSequence: 1}

	baseScope := hubscope.NativeScope{
		Organization: org,
		Project:      project,
		Credential: hubapi.APICredential{
			ID:     credID,
			Hash:   tokenHash,
			Scope:  hubapi.APIScopeWorker,
			Runner: runnerauth.Identity{Binding: runnerauth.Binding{RunnerID: runnerID}},
		},
	}
	baseMutation := tracker.Mutation{IdempotencyKey: "comment-key", LeaseID: leaseID, FencingToken: 7}
	records := NewAttachmentRecords(AttachmentRecordDeps{
		Now: func() time.Time { return now },
		LeaseMatches: func(identity runnerstore.Identity, orgID tracker.OrganizationID, reqRunnerID, reqCredID string, reqMachineID tracker.MachineID, at time.Time) bool {
			return identity.OrganizationID == orgID && identity.RunnerID == reqRunnerID && identity.TokenID == reqCredID && identity.MachineID == reqMachineID && identity.ExpiresAt.After(at)
		},
	})

	newWriter := func() *stubCommentFenceWriter {
		activeLease := leasestore.Lease{
			OrganizationID: org,
			LeaseID:        string(leaseID),
			IssueID:        leasedItem.ID,
			MachineID:      string(machineID),
			FencingToken:   7,
			ExpiresAt:      expires,
		}
		return &stubCommentFenceWriter{
			items: map[tracker.ProjectID]map[tracker.NativeWorkItemID]corestore.WorkItem{
				project:      {leasedItem.NativeID: leasedItem, siblingItem.NativeID: siblingItem, freshItem.NativeID: freshItem},
				otherProject: {otherProjectItem.NativeID: otherProjectItem},
			},
			attempts:          map[int64]leasestore.Attempt{leasedItem.ID: {ID: "attempt_1", IssueID: leasedItem.ID}},
			unreleasedByIssue: map[int64]leasestore.Lease{leasedItem.ID: activeLease},
			leases:            map[string]leasestore.Lease{string(leaseID): activeLease},
			runners: map[string]runnerstore.Identity{
				string(leaseID): {
					OrganizationID: org,
					RunnerID:       runnerID,
					MachineID:      machineID,
					TokenID:        credID,
					State:          "active",
					Operations:     []string{runnerauth.Read, runnerauth.Claim, runnerauth.Collaborate},
					ExpiresAt:      expires,
				},
			},
			credentials: map[string]accessstore.Credential{
				credID: {
					OrganizationID: org,
					ID:             credID,
					Hash:           tokenHash,
					Scope:          string(hubapi.APIScopeWorker),
					Kind:           "service",
					ExpiresAt:      &expires,
				},
			},
			projectAuthorized: map[tracker.ProjectID]bool{project: true},
		}
	}

	for _, tc := range []struct {
		name     string
		mutate   func(w *stubCommentFenceWriter, scope *hubscope.NativeScope, row *corestore.WorkItem, cmd *tracker.Mutation)
		checkErr func(t *testing.T, err error)
	}{
		{
			name: "active fenced lease on target item allowed",
			checkErr: func(t *testing.T, err error) {
				if err != nil {
					t.Fatalf("AuthorizeAttachmentCommentLease = %v, want nil", err)
				}
			},
		},
		{
			name: "sibling item rejected with stale fencing token",
			mutate: func(_ *stubCommentFenceWriter, _ *hubscope.NativeScope, row *corestore.WorkItem, _ *tracker.Mutation) {
				*row = siblingItem
			},
			checkErr: func(t *testing.T, err error) {
				if !errors.Is(err, tracker.ErrStaleFencingToken) {
					t.Fatalf("sibling item err = %v, want ErrStaleFencingToken", err)
				}
			},
		},
		{
			name: "real lease used against another project item rejected",
			mutate: func(_ *stubCommentFenceWriter, scope *hubscope.NativeScope, row *corestore.WorkItem, _ *tracker.Mutation) {
				scope.Project = otherProject
				*row = otherProjectItem
			},
			checkErr: func(t *testing.T, err error) {
				if !errors.Is(err, tracker.ErrStaleFencingToken) {
					t.Fatalf("cross-project real lease err = %v, want ErrStaleFencingToken", err)
				}
			},
		},
		{
			name: "another project without runner grant rejected as not found",
			mutate: func(w *stubCommentFenceWriter, scope *hubscope.NativeScope, row *corestore.WorkItem, _ *tracker.Mutation) {
				scope.Project = otherProject
				*row = otherProjectItem
				lease := w.leases[string(leaseID)]
				lease.IssueID = otherProjectItem.ID
				w.leases[string(leaseID)] = lease
			},
			checkErr: func(t *testing.T, err error) {
				if !hubapi.IsNativeNotFound(err) {
					t.Fatalf("other project err = %v, want NativeNotFound", err)
				}
			},
		},
		{
			name: "fencing token mismatch rejected",
			mutate: func(_ *stubCommentFenceWriter, _ *hubscope.NativeScope, _ *corestore.WorkItem, cmd *tracker.Mutation) {
				cmd.FencingToken++
			},
			checkErr: func(t *testing.T, err error) {
				if !errors.Is(err, tracker.ErrStaleFencingToken) {
					t.Fatalf("fencing mismatch err = %v, want ErrStaleFencingToken", err)
				}
			},
		},
		{
			name: "released lease rejected",
			mutate: func(w *stubCommentFenceWriter, _ *hubscope.NativeScope, _ *corestore.WorkItem, _ *tracker.Mutation) {
				lease := w.leases[string(leaseID)]
				lease.ReleasedAt = &releasedAt
				w.leases[string(leaseID)] = lease
			},
			checkErr: func(t *testing.T, err error) {
				if !errors.Is(err, tracker.ErrStaleFencingToken) {
					t.Fatalf("released lease err = %v, want ErrStaleFencingToken", err)
				}
			},
		},
		{
			name: "expired lease rejected",
			mutate: func(w *stubCommentFenceWriter, _ *hubscope.NativeScope, _ *corestore.WorkItem, _ *tracker.Mutation) {
				lease := w.leases[string(leaseID)]
				lease.ExpiresAt = expired
				w.leases[string(leaseID)] = lease
			},
			checkErr: func(t *testing.T, err error) {
				if !errors.Is(err, tracker.ErrStaleFencingToken) {
					t.Fatalf("expired lease err = %v, want ErrStaleFencingToken", err)
				}
			},
		},
		{
			name: "lease from another organization rejected",
			mutate: func(w *stubCommentFenceWriter, _ *hubscope.NativeScope, _ *corestore.WorkItem, _ *tracker.Mutation) {
				lease := w.leases[string(leaseID)]
				lease.OrganizationID = "org_foreign"
				w.leases[string(leaseID)] = lease
			},
			checkErr: func(t *testing.T, err error) {
				if !errors.Is(err, tracker.ErrStaleFencingToken) {
					t.Fatalf("other org lease err = %v, want ErrStaleFencingToken", err)
				}
			},
		},
		{
			name: "missing lease id with fencing token rejected",
			mutate: func(_ *stubCommentFenceWriter, _ *hubscope.NativeScope, _ *corestore.WorkItem, cmd *tracker.Mutation) {
				cmd.LeaseID = ""
			},
			checkErr: func(t *testing.T, err error) {
				if !errors.Is(err, tracker.ErrStaleFencingToken) {
					t.Fatalf("missing lease id err = %v, want ErrStaleFencingToken", err)
				}
			},
		},
		{
			name: "leaseless write on leased item rejected",
			mutate: func(_ *stubCommentFenceWriter, _ *hubscope.NativeScope, _ *corestore.WorkItem, cmd *tracker.Mutation) {
				cmd.LeaseID = ""
				cmd.FencingToken = 0
			},
			checkErr: func(t *testing.T, err error) {
				if !errors.Is(err, tracker.ErrStaleFencingToken) {
					t.Fatalf("leaseless write on leased item err = %v, want ErrStaleFencingToken", err)
				}
			},
		},
		{
			name: "leaseless comment on never-attempted unleased item rejected",
			mutate: func(_ *stubCommentFenceWriter, _ *hubscope.NativeScope, row *corestore.WorkItem, cmd *tracker.Mutation) {
				*row = freshItem
				cmd.LeaseID = ""
				cmd.FencingToken = 0
			},
			checkErr: func(t *testing.T, err error) {
				if !errors.Is(err, tracker.ErrStaleFencingToken) {
					t.Fatalf("leaseless comment on unleased item err = %v, want ErrStaleFencingToken", err)
				}
			},
		},
		{
			name: "runner without collaborate permission rejected",
			mutate: func(w *stubCommentFenceWriter, _ *hubscope.NativeScope, _ *corestore.WorkItem, _ *tracker.Mutation) {
				identity := w.runners[string(leaseID)]
				identity.Operations = []string{runnerauth.Read}
				w.runners[string(leaseID)] = identity
			},
			checkErr: func(t *testing.T, err error) {
				if err == nil || errors.Is(err, tracker.ErrStaleFencingToken) || hubapi.IsNativeNotFound(err) {
					t.Fatalf("missing collaborate op err = %v, want RunnerUnauthorized", err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newWriter()
			scope := baseScope
			row := leasedItem
			cmd := baseMutation
			if tc.mutate != nil {
				tc.mutate(w, &scope, &row, &cmd)
			}
			err := records.AuthorizeAttachmentCommentLease(t.Context(), w, scope, row, cmd)
			tc.checkErr(t, err)
		})
	}
}
