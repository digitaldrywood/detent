package platformstore

import (
	"context"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/apikey"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestKeyStreamWatchDuringMutation(t *testing.T) {
	t.Parallel()
	repository := &Repository{}
	before, releaseBefore := repository.WatchKeyStream("key_example", "org_example", "project_example", nil)
	finish := repository.keyStreams.beginChange(keyStreamScope{key: "key_example"})
	during, releaseDuring := repository.WatchKeyStream("key_example", "org_example", "project_example", nil)
	repository.keyStreams.invalidateMatching(t.Context(), keyStreamScope{key: "key_example"})
	if !before() || !during() {
		t.Fatal("a stream registered before or during the mutation was allowed to write")
	}
	finish()
	after, releaseAfter := repository.WatchKeyStream("key_example", "org_example", "project_example", nil)
	releaseBefore()
	releaseDuring()
	finishNext := repository.keyStreams.beginChange(keyStreamScope{key: "key_example"})
	repository.keyStreams.invalidateMatching(t.Context(), keyStreamScope{key: "key_example"})
	if !after() {
		t.Fatal("releasing old registrations detached a stream registered after the mutation")
	}
	finishNext()
	releaseAfter()
	if got := len(repository.keyStreams.watchers); got != 0 {
		t.Fatalf("idle watchers retained = %d, want 0", got)
	}
	if got := len(repository.keyStreams.mutations); got != 0 {
		t.Fatalf("idle mutations retained = %d, want 0", got)
	}
}

func TestKeyStreamPollBudgetBoundsAndRotatesScopes(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		total int
		limit int
		ticks int
	}{
		{name: "within_budget", total: 3, limit: 5, ticks: 1},
		{name: "exceeds_budget_rotates", total: 5, limit: 3, ticks: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repository := &Repository{}
			var want []keyStreamScope
			for i := range tc.total {
				scope := keyStreamScope{
					key:          fmt.Sprintf("key_%02d", i),
					organization: tracker.OrganizationID(fmt.Sprintf("org_%02d", i%2)),
					project:      tracker.ProjectID(fmt.Sprintf("project_%02d", i)),
				}
				want = append(want, scope)
				_, release := repository.WatchKeyStream(scope.key, scope.organization, scope.project, nil)
				t.Cleanup(release)
			}
			slices.SortFunc(want, compareKeyStreamScope)

			visited := make(map[keyStreamScope]struct{}, tc.total)
			for range tc.ticks {
				got := repository.keyStreams.nextPollScopes(tc.limit)
				if len(got) > tc.limit {
					t.Fatalf("poll tick selected %d scopes, want at most %d", len(got), tc.limit)
				}
				for _, scope := range got {
					visited[scope] = struct{}{}
				}
			}
			for _, scope := range want {
				if _, ok := visited[scope]; !ok {
					t.Fatalf("scope %+v was not visited within %d bounded ticks", scope, tc.ticks)
				}
			}
		})
	}
}

func TestKeyStreamWatchCrossInstanceRevocationPostgres(t *testing.T) {
	t.Parallel()
	sqlDB := template.Database(t)
	db := repository(t, sqlDB, testConfig(t))
	seedOrganizations(t, db)
	peerCfg := testConfig(t)
	peerCfg.KeyStreamPollInterval = 15 * time.Millisecond
	peer := repository(t, sqlDB, peerCfg)
	org := tracker.OrganizationID("org_first")

	for _, tc := range []struct {
		name           string
		mutate         func(ctx context.Context, keyID string) error
		wantInvalidate bool
	}{
		{
			name: "revoked",
			mutate: func(ctx context.Context, keyID string) error {
				return db.RevokeKey(ctx, "user_alice", keyID)
			},
			wantInvalidate: true,
		},
		{
			name: "blocked_org",
			mutate: func(ctx context.Context, keyID string) error {
				return db.BlockKey(ctx, org, keyID, "")
			},
			wantInvalidate: true,
		},
		{
			name: "blocked_project",
			mutate: func(ctx context.Context, keyID string) error {
				return db.BlockKey(ctx, org, keyID, "project_target")
			},
			wantInvalidate: true,
		},
		{
			name: "policy_blocked",
			mutate: func(ctx context.Context, _ string) error {
				return db.SetPersonalKeyPolicy(ctx, org, "blocked")
			},
			wantInvalidate: true,
		},
		{
			name: "blocked_unrelated_project",
			mutate: func(ctx context.Context, keyID string) error {
				return db.BlockKey(ctx, org, keyID, "project_other")
			},
			wantInvalidate: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := db.SetPersonalKeyPolicy(t.Context(), org, "allowed"); err != nil {
				t.Fatal(err)
			}
			keyID := "key_cross_" + tc.name
			if err := db.CreateKey(t.Context(), Key{
				ID:            keyID,
				Hash:          apikey.HashToken("token_" + tc.name),
				Name:          tc.name,
				Kind:          "personal",
				OwnerSubject:  "user_alice",
				OwnerEmail:    "alice@example.test",
				Permission:    string(apikey.ScopeRead),
				AccessContext: "global",
			}); err != nil {
				t.Fatal(err)
			}

			invalidated := make(chan struct{}, 1)
			var calls atomic.Int32
			changed, release := peer.WatchKeyStream(keyID, org, tracker.ProjectID("project_target"), func(context.Context) {
				calls.Add(1)
				select {
				case invalidated <- struct{}{}:
				default:
				}
			})
			t.Cleanup(release)

			if err := tc.mutate(t.Context(), keyID); err != nil {
				t.Fatal(err)
			}
			if tc.wantInvalidate {
				select {
				case <-invalidated:
				case <-t.Context().Done():
					t.Fatalf("peer repository did not observe %s: %v", tc.name, t.Context().Err())
				}
				if !changed() || calls.Load() != 1 {
					t.Fatalf("changed=%v calls=%d, want true and 1", changed(), calls.Load())
				}
			} else {
				peer.pollKeyStreamsOnce(t.Context())
				if changed() || calls.Load() != 0 {
					t.Fatalf("unrelated mutation invalidated stream: changed=%v calls=%d", changed(), calls.Load())
				}
			}
		})
	}
}
