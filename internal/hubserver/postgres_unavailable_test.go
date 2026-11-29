package hubserver

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/testenv"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestPostgresRequestConnectionLoss(t *testing.T) {
	f := newPostgresDefaultNativeFixture(t, Config{})
	admin := conversationTestAdmin(t, f.service)
	admin.SetMaxOpenConns(2)
	issue := f.create(t, "Example connection loss")
	path := f.base + "/work-items/" + string(issue.WorkItemID)

	for _, tc := range []struct {
		name         string
		method       string
		relation     string
		lock         string
		waiting      string
		terminations int
		status       int
		code         string
	}{
		{"credential lookup recovers", http.MethodGet, "public.api_tokens", "LOCK TABLE api_tokens IN ACCESS EXCLUSIVE MODE", "AccessShareLock", 1, http.StatusOK, ""},
		{"read recovers", http.MethodGet, "public.issues", "LOCK TABLE issues IN ACCESS EXCLUSIVE MODE", "AccessShareLock", 1, http.StatusOK, ""},
		{"read retry also fails", http.MethodGet, "public.issues", "LOCK TABLE issues IN ACCESS EXCLUSIVE MODE", "AccessShareLock", 2, http.StatusServiceUnavailable, "service_unavailable"},
		{"write rolls back", http.MethodPatch, "public.issues", "LOCK TABLE issues IN SHARE MODE", "RowExclusiveLock", 1, http.StatusServiceUnavailable, "service_unavailable"},
		{"commit result uncertain", http.MethodPatch, "public.test_commit_barrier", "LOCK TABLE test_commit_barrier IN ACCESS EXCLUSIVE MODE", "AccessShareLock", 1, http.StatusConflict, "idempotency_in_progress"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.status == http.StatusConflict {
				if _, err := admin.ExecContext(t.Context(), `
					CREATE TABLE test_commit_barrier (id integer);
					CREATE FUNCTION test_commit_barrier() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
					SET search_path = pg_catalog AS $$
					BEGIN
						PERFORM id FROM public.test_commit_barrier;
						RETURN NULL;
					END;
					$$;
					CREATE CONSTRAINT TRIGGER test_commit_barrier AFTER UPDATE ON issues
					DEFERRABLE INITIALLY DEFERRED FOR EACH ROW EXECUTE FUNCTION test_commit_barrier();
				`); err != nil {
					t.Fatal(err)
				}
			}
			var payload any
			if tc.method == http.MethodPatch {
				payload = tracker.UpdateIssue{
					Mutation:         tracker.Mutation{IdempotencyKey: "example-interrupted-update"},
					ExpectedRevision: issue.Revision, Title: new("Example interrupted update"),
				}
			}
			response := requestWithTerminatedBackends(t, f, admin, newHubAPIRequest(t, tc.method, path, f.token, payload), tc.relation, tc.lock, tc.waiting, tc.terminations)
			requireNativeStatus(t, response, tc.status)
			if tc.code != "" {
				var failure hubapi.APIErrorResponse
				decodeHubResponse(t, response, &failure)
				if failure.Code != tc.code {
					t.Fatalf("code = %q, want %q", failure.Code, tc.code)
				}
			}
			if tc.status == http.StatusOK {
				var result tracker.NativeIssue
				decodeHubResponse(t, response, &result)
				if result.WorkItemID != issue.WorkItemID || result.Title != issue.Title {
					t.Fatalf("retried read returned item %q with title %q", result.WorkItemID, result.Title)
				}
			}
			if tc.method == http.MethodPatch {
				response := performHubAPIRequest(t, f.service, http.MethodGet, path, f.token, nil)
				requireNativeStatus(t, response, http.StatusOK)
				var current tracker.NativeIssue
				decodeHubResponse(t, response, &current)
				if current.Revision != issue.Revision || current.Title != issue.Title {
					t.Fatalf("interrupted write changed revision/title to %d/%q", current.Revision, current.Title)
				}
			}
			if tc.status == http.StatusConflict {
				for range 2 {
					response := performHubAPIRequest(t, f.service, tc.method, path, f.token, payload)
					requireNativeStatus(t, response, http.StatusOK)
					var current tracker.NativeIssue
					decodeHubResponse(t, response, &current)
					if current.Revision != issue.Revision+1 || current.Title != "Example interrupted update" {
						t.Fatalf("same-key retry returned revision/title %d/%q", current.Revision, current.Title)
					}
				}
			}
		})
	}
}

func requestWithTerminatedBackends(t *testing.T, f nativeFixture, admin *sql.DB, request *http.Request, relation, lock, waiting string, terminations int) *httptest.ResponseRecorder {
	t.Helper()
	ctx := testenv.WaitContext(t, t.Context())
	blocker, err := admin.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer blocker.Rollback()
	if _, err := blocker.ExecContext(ctx, lock); err != nil {
		t.Fatal(err)
	}

	requestCtx, cancel := context.WithCancel(ctx)
	response := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		f.service.Handler().ServeHTTP(response, request.WithContext(requestCtx))
	}()
	defer func() {
		cancel()
		_ = blocker.Rollback()
		<-done
	}()

	var previous int
	for i := range terminations {
		var pid int
		testenv.WaitUntil(t, ctx, func() error {
			select {
			case <-done:
				t.Fatalf("request returned %d before backend termination %d: %s", response.Code, i+1, response.Body.String())
			default:
			}
			err := admin.QueryRowContext(ctx, `
				SELECT pid FROM pg_locks
				WHERE relation = $1::text::regclass AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
				  AND NOT granted AND mode = $2 AND pid <> $3
			`, relation, waiting, previous).Scan(&pid)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				t.Fatal(err)
			}
			return err
		})
		var terminated bool
		if err := admin.QueryRowContext(ctx, "SELECT pg_terminate_backend($1, 5000)", pid).Scan(&terminated); err != nil || !terminated {
			t.Fatalf("terminate backend %d: terminated=%t err=%v", pid, terminated, err)
		}
		previous = pid
	}
	if err := blocker.Rollback(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		return response
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		return nil
	}
}
