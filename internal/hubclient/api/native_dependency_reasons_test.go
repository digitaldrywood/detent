package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestRefreshDependencyReasonsBoundsRevisionConflicts(t *testing.T) {
	t.Parallel()
	const staleBasis = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	for _, tc := range []struct {
		name           string
		blockedReason  tracker.DependencyReason
		unblocksReason tracker.DependencyReason
		post           func(req tracker.UpdateDependencyReason, attempt int, issue *tracker.NativeIssue, cancel context.CancelFunc) (int, any)
		wantPosts      int
		wantBlocked    int
		wantUnblocks   int
		wantErrCode    string
		wantCanceled   bool
		wantMinElapsed time.Duration
	}{
		{
			name:           "persistent conflict stops after max attempts",
			blockedReason:  tracker.DependencyReason{CurrentBasis: staleBasis},
			unblocksReason: tracker.DependencyReason{Basis: staleBasis, CurrentBasis: staleBasis, Revision: 1},
			post: func(tracker.UpdateDependencyReason, int, *tracker.NativeIssue, context.CancelFunc) (int, any) {
				return http.StatusConflict, map[string]string{"code": "revision_conflict", "message": "Resource has changed"}
			},
			wantPosts:      dependencyReasonMaxAttempts,
			wantBlocked:    dependencyReasonMaxAttempts,
			wantErrCode:    "revision_conflict",
			wantMinElapsed: dependencyReasonBaseBackoff / 2,
		},
		{
			name:           "transient conflict converges on fresh read",
			blockedReason:  tracker.DependencyReason{CurrentBasis: staleBasis},
			unblocksReason: tracker.DependencyReason{Basis: staleBasis, CurrentBasis: staleBasis, Revision: 1},
			post: func(_ tracker.UpdateDependencyReason, attempt int, issue *tracker.NativeIssue, _ context.CancelFunc) (int, any) {
				if attempt == 1 {
					issue.BlockedReason = tracker.DependencyReason{Basis: staleBasis, CurrentBasis: staleBasis, Revision: 1}
					return http.StatusConflict, map[string]string{"code": "revision_conflict", "message": "Resource has changed"}
				}
				return http.StatusOK, tracker.DependencyReason{Basis: staleBasis, CurrentBasis: staleBasis, Revision: 1}
			},
			wantPosts:      1,
			wantBlocked:    1,
			wantMinElapsed: dependencyReasonBaseBackoff / 2,
		},
		{
			name:           "context cancellation stops retry during backoff",
			blockedReason:  tracker.DependencyReason{CurrentBasis: staleBasis},
			unblocksReason: tracker.DependencyReason{Basis: staleBasis, CurrentBasis: staleBasis, Revision: 1},
			post: func(_ tracker.UpdateDependencyReason, _ int, _ *tracker.NativeIssue, cancel context.CancelFunc) (int, any) {
				cancel()
				return http.StatusConflict, map[string]string{"code": "revision_conflict", "message": "Resource has changed"}
			},
			wantPosts:    1,
			wantBlocked:  1,
			wantCanceled: true,
		},
		{
			name:           "persistent conflict on blocked still refreshes unblocks",
			blockedReason:  tracker.DependencyReason{CurrentBasis: staleBasis},
			unblocksReason: tracker.DependencyReason{CurrentBasis: staleBasis},
			post: func(req tracker.UpdateDependencyReason, _ int, issue *tracker.NativeIssue, _ context.CancelFunc) (int, any) {
				if req.Kind == "blocked" {
					return http.StatusConflict, map[string]string{"code": "revision_conflict", "message": "Resource has changed"}
				}
				updated := tracker.DependencyReason{Basis: req.Basis, CurrentBasis: req.Basis, Revision: req.ExpectedRevision + 1}
				issue.UnblocksReason = updated
				return http.StatusOK, updated
			},
			wantPosts:    dependencyReasonMaxAttempts + 1,
			wantBlocked:  dependencyReasonMaxAttempts,
			wantUnblocks: 1,
			wantErrCode:  "revision_conflict",
		},
		{
			name:           "stale fencing token stops immediately",
			blockedReason:  tracker.DependencyReason{CurrentBasis: staleBasis},
			unblocksReason: tracker.DependencyReason{CurrentBasis: staleBasis},
			post: func(tracker.UpdateDependencyReason, int, *tracker.NativeIssue, context.CancelFunc) (int, any) {
				return http.StatusConflict, map[string]string{"code": "stale_fencing_token", "message": "Lease lost"}
			},
			wantPosts:   1,
			wantBlocked: 1,
			wantErrCode: "stale_fencing_token",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				issue := tracker.NativeIssue{
					NativeReference: tracker.NativeReference{
						OrganizationID: "org_test",
						ProjectID:      "prj_test",
						WorkItemID:     "wi_source",
						Revision:       1,
					},
					Title:          "Source item",
					BlockedReason:  tc.blockedReason,
					UnblocksReason: tc.unblocksReason,
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				posts := 0
				byKind := map[string]int{}
				client, err := New(Config{
					URL:         "http://hub.test",
					TokenSource: func() string { return "token" },
					HTTPClient: &http.Client{Transport: executionRoundTrip(func(r *http.Request) (*http.Response, error) {
						rec := httptest.NewRecorder()
						switch {
						case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/work-items/wi_source"):
							rec.WriteHeader(http.StatusOK)
							if err := json.NewEncoder(rec).Encode(issue); err != nil {
								return nil, err
							}
						case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/work-items/wi_source/dependency-reasons"):
							var req tracker.UpdateDependencyReason
							if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
								return nil, err
							}
							posts++
							byKind[req.Kind]++
							status, payload := tc.post(req, byKind[req.Kind], &issue, cancel)
							rec.WriteHeader(status)
							if err := json.NewEncoder(rec).Encode(payload); err != nil {
								return nil, err
							}
						default:
							t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
						}
						return rec.Result(), nil
					})},
				})
				if err != nil {
					t.Fatal(err)
				}
				native, err := client.Native("org_test", "prj_test")
				if err != nil {
					t.Fatal(err)
				}
				started := time.Now()
				err = native.RefreshDependencyReasons(ctx, "wi_source", func(context.Context, string) (string, error) {
					return "Waits on prerequisite.", nil
				})
				elapsed := time.Since(started)
				if posts != tc.wantPosts || byKind["blocked"] != tc.wantBlocked || byKind["unblocks"] != tc.wantUnblocks {
					t.Fatalf("posts=%d (blocked=%d unblocks=%d), want %d (blocked=%d unblocks=%d); err=%v", posts, byKind["blocked"], byKind["unblocks"], tc.wantPosts, tc.wantBlocked, tc.wantUnblocks, err)
				}
				if tc.wantCanceled {
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("got err=%v, want context.Canceled", err)
					}
				} else if tc.wantErrCode != "" {
					if got := HubErrorCode(err); got != tc.wantErrCode {
						t.Fatalf("got err code %q (%v), want %q", got, err, tc.wantErrCode)
					}
				} else if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if elapsed < tc.wantMinElapsed {
					t.Fatalf("backoff elapsed=%s, want >= %s", elapsed, tc.wantMinElapsed)
				}
			})
		})
	}
}
