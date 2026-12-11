package claimapi

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/digitaldrywood/detent/internal/artifact"
	"github.com/digitaldrywood/detent/internal/attachment"
	"github.com/digitaldrywood/detent/internal/hubserver/artifactstore"
	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubrecords"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/leasestore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type fakeClassificationRepo struct {
	tenantstore.Repository
	reader tenantstore.Reader
	writer tenantstore.Writer
}

func (f fakeClassificationRepo) ReadTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Reader) error) error {
	return fn(f.reader)
}

func (f fakeClassificationRepo) WriteTenant(_ context.Context, _ tracker.OrganizationID, _ corestore.Workload, fn func(tenantstore.Writer) error) error {
	return fn(f.writer)
}

type fakeClassificationReader struct {
	tenantstore.Reader
	leasestore.CheckpointAttemptReader
	hubrecords.AttemptArchiveReader
	attempts []leasestore.Attempt
}

func (f *fakeClassificationReader) SourceCheckpointAttempts(context.Context, int64, int) ([]leasestore.Attempt, error) {
	return f.attempts, nil
}

func (f *fakeClassificationReader) ArchiveObjectByKey(context.Context, string) (artifactstore.ArchiveObject, error) {
	return artifactstore.ArchiveObject{}, corestore.ErrNotFound
}

type fakeClassificationWriter struct {
	tenantstore.Writer
	leasestore.CheckpointSourceWriter
	facts []leasestore.CheckpointSourceFact
}

func (f *fakeClassificationWriter) SetCheckpointSource(_ context.Context, fact leasestore.CheckpointSourceFact) error {
	f.facts = append(f.facts, fact)
	return nil
}

func TestClassifyClaimCandidateSourceHandlesCorruptCheckpoints(t *testing.T) {
	t.Parallel()
	key1 := "checkpoint-1"
	key2 := "checkpoint-2"
	attempt1 := leasestore.Attempt{ID: "attempt_1", OrganizationID: "org_example", IssueID: 42, Sequence: 1, CheckpointObjectKey: &key1}
	attempt2 := leasestore.Attempt{ID: "attempt_2", OrganizationID: "org_example", IssueID: 42, Sequence: 2, CheckpointObjectKey: &key2}
	scope := hubscope.NativeScope{Organization: "org_example", Project: "proj_example"}
	candidate := claimstore.Candidate{ID: 42, WorkItemID: "wi_example", SourceUnclassified: true}

	for _, tc := range []struct {
		name           string
		attempts       []leasestore.Attempt
		readCheckpoint func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error)
		cancelCtx      bool
		wantState      claimSourceState
		wantErr        error
		wantFacts      []leasestore.CheckpointSourceFact
	}{
		{
			name:     "corrupt checkpoint records preserves false and continues",
			attempts: []leasestore.Attempt{attempt1, attempt2},
			readCheckpoint: func(_ context.Context, snapshot hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
				if snapshot.Attempt.ID == attempt1.ID {
					return nil, artifact.ErrIntegrity
				}
				return &tracker.NativeCheckpoint{Storage: "local_only", Availability: "available", WorktreeState: "clean"}, nil
			},
			wantState: claimSourceKnown,
			wantFacts: []leasestore.CheckpointSourceFact{
				{AttemptID: attempt1.ID, IssueID: 42, Sequence: 1, CheckpointObjectKey: key1, PreservesSource: false},
				{AttemptID: attempt2.ID, IssueID: 42, Sequence: 2, CheckpointObjectKey: key2, PreservesSource: true},
			},
		},
		{
			name:     "missing checkpoint records preserves false",
			attempts: []leasestore.Attempt{attempt1},
			readCheckpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
				return nil, artifact.ErrMissing
			},
			wantState: claimSourceKnown,
			wantFacts: []leasestore.CheckpointSourceFact{
				{AttemptID: attempt1.ID, IssueID: 42, Sequence: 1, CheckpointObjectKey: key1, PreservesSource: false},
			},
		},
		{
			name:     "unclassified wrapped storage error stays unverifiable",
			attempts: []leasestore.Attempt{attempt1},
			readCheckpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
				return nil, errors.Join(artifact.ErrStorage, errors.New("db connection reset"))
			},
			wantState: claimSourceUnverifiable,
		},
		{
			name:     "invalid checkpoint reference records preserves false",
			attempts: []leasestore.Attempt{attempt1},
			readCheckpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
				return nil, attachment.ErrInvalid
			},
			wantState: claimSourceKnown,
			wantFacts: []leasestore.CheckpointSourceFact{
				{AttemptID: attempt1.ID, IssueID: 42, Sequence: 1, CheckpointObjectKey: key1, PreservesSource: false},
			},
		},
		{
			name:     "transient storage error stays unverifiable",
			attempts: []leasestore.Attempt{attempt1},
			readCheckpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
				return nil, errors.Join(artifact.ErrIntegrity, artifact.ErrStorage)
			},
			wantState: claimSourceUnverifiable,
		},
		{
			name:      "canceled context returns pending error",
			attempts:  []leasestore.Attempt{attempt1},
			cancelCtx: true,
			readCheckpoint: func(context.Context, hubrecords.TenantAttemptSnapshot) (*tracker.NativeCheckpoint, error) {
				return nil, context.Canceled
			},
			wantState: claimSourcePending,
			wantErr:   context.Canceled,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if tc.cancelCtx {
				cancel()
			}
			writer := &fakeClassificationWriter{}
			deps := Deps{
				Repository:     fakeClassificationRepo{reader: &fakeClassificationReader{attempts: tc.attempts}, writer: writer},
				Logger:         slog.New(slog.DiscardHandler),
				ReadCheckpoint: tc.readCheckpoint,
			}
			budget := claimSourceBudget{remaining: ClaimSourceClassificationLimit}
			state, err := deps.classifyClaimCandidateSource(ctx, scope, candidate, &budget)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("classifyClaimCandidateSource error = %v, want %v", err, tc.wantErr)
			}
			if state != tc.wantState {
				t.Fatalf("classifyClaimCandidateSource state = %v, want %v", state, tc.wantState)
			}
			if len(writer.facts) != len(tc.wantFacts) {
				t.Fatalf("written facts = %#v, want %#v", writer.facts, tc.wantFacts)
			}
			for i, want := range tc.wantFacts {
				if writer.facts[i] != want {
					t.Fatalf("fact[%d] = %#v, want %#v", i, writer.facts[i], want)
				}
			}
		})
	}
}
