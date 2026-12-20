package operatorcommands

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"

	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubscope"
	"github.com/digitaldrywood/detent/internal/hubserver/policystore"
	"github.com/digitaldrywood/detent/internal/hubserver/projectstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/progresscheck"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestScheduledCIClassificationCachedDecisionDeadline(t *testing.T) {
	const callerBudget = 2 * time.Minute
	const readTime = 75 * time.Second
	input := progresscheck.CIFailure{Repository: "owner/repository", HeadSHA: strings.Repeat("a", 40), RunID: "1", RunAttempt: "1", JobID: "2", JobName: "test", ExitStatus: "failure"}
	body, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	want := progresscheck.CIDecision{Outcome: progresscheck.CISource, Target: "TestExample", Reason: "assertion failed"}
	for _, tc := range []struct {
		name              string
		cancelAt, elapsed time.Duration
		wantErr           error
	}{
		{name: "cached decision completes after one minute", elapsed: readTime},
		{name: "caller cancels pending decision read", cancelAt: time.Second, elapsed: time.Second, wantErr: context.Canceled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), callerBudget)
				defer cancel()
				if tc.cancelAt > 0 {
					timer := time.AfterFunc(tc.cancelAt, cancel)
					defer timer.Stop()
				}
				scope := hubscope.NativeScope{Organization: "org_example", Project: "prj_example"}
				repo := &classificationDeadlineRepository{
					scope: scope, input: input, decision: want, duration: readTime,
					check: func(ctx context.Context) {
						t.Helper()
						if deadline, ok := ctx.Deadline(); !ok || !deadline.Equal(started.Add(callerBudget)) {
							t.Errorf("read deadline = %v from request start, want %v", deadline.Sub(started), callerBudget)
						}
					},
				}
				request := httptest.NewRequestWithContext(ctx, http.MethodPost, "/scheduled-ci-decisions", bytes.NewReader(body))
				request.Header.Set(echo.HeaderContentType, echo.MIMEApplicationJSON)
				response := httptest.NewRecorder()
				c := echo.New().NewContext(request, response)
				c.Set("native_scope", scope)
				returnError := func(_ echo.Context, err error) error { return err }
				deps := ScheduledCIDeps{Repository: repo, Error: returnError, Invalid: returnError}
				if err := deps.Classify(c); !errors.Is(err, tc.wantErr) {
					t.Errorf("Classify returned %v, want %v", err, tc.wantErr)
				}
				if elapsed := time.Since(started); elapsed != tc.elapsed {
					t.Errorf("Classify returned after %s, want %s", elapsed, tc.elapsed)
				}
				if tc.wantErr == nil {
					var got progresscheck.CIDecision
					if err := json.Unmarshal(response.Body.Bytes(), &got); err != nil || response.Code != http.StatusOK || got != want {
						t.Errorf("cached response = %d, %+v, error %v, want 200 and %+v", response.Code, got, err, want)
					}
				}
			})
		})
	}
}

type classificationDeadlineRepository struct {
	tenantstore.Repository
	tenantstore.Reader
	policystore.ScheduledReader
	scope    hubscope.NativeScope
	input    progresscheck.CIFailure
	decision progresscheck.CIDecision
	duration time.Duration
	check    func(context.Context)
}

func (r *classificationDeadlineRepository) ReadTenant(ctx context.Context, org tracker.OrganizationID, workload corestore.Workload, read func(tenantstore.Reader) error) error {
	if org != r.scope.Organization || workload != corestore.Serving {
		return errors.New("classification read used an unexpected tenant scope")
	}
	r.check(ctx)
	return read(r)
}

func (r *classificationDeadlineRepository) ProjectMetadata(ctx context.Context, project tracker.ProjectID) (projectstore.Metadata, error) {
	if project != r.scope.Project {
		return projectstore.Metadata{}, errors.New("metadata read used an unexpected project")
	}
	r.check(ctx)
	return projectstore.Metadata{Settings: projectstore.Settings{CheckoutRepository: r.input.Repository}}, nil
}

func (r *classificationDeadlineRepository) ReadScheduledDecision(ctx context.Context, project tracker.ProjectID, input progresscheck.CIFailure, _ string, _ time.Time) (progresscheck.CIDecision, bool, error) {
	if project != r.scope.Project || input.Repository != r.input.Repository || input.JobID != r.input.JobID {
		return progresscheck.CIDecision{}, false, errors.New("decision read used an unexpected identity")
	}
	r.check(ctx)
	timer := time.NewTimer(r.duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return progresscheck.CIDecision{}, false, ctx.Err()
	case <-timer.C:
		return r.decision, false, nil
	}
}

type slowCITestBackend struct {
	duration time.Duration
	gotReq   runner.AgentTurnRequest
}

func (b *slowCITestBackend) RunTurn(ctx context.Context, req runner.AgentTurnRequest, onUpdate runner.AgentUpdateHandler) (runner.AgentTurnResult, error) {
	b.gotReq = req
	timer := time.NewTimer(b.duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return runner.AgentTurnResult{}, ctx.Err()
	case <-timer.C:
	}
	if onUpdate != nil {
		if err := onUpdate(runner.AgentUpdate{Type: runner.AgentUpdateMessageDelta, Delta: `{"outcome":"source","target":"TestX","reason":"failed"}`}); err != nil {
			return runner.AgentTurnResult{}, err
		}
	}
	return runner.AgentTurnResult{}, nil
}

func TestCITextBackendInheritsEnclosingBudget(t *testing.T) {
	t.Run("proceeds beyond 20s and first turn under enclosing operation budget", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), scheduledClassificationTimeout)
			defer cancel()
			backend := &slowCITestBackend{duration: 35 * time.Second}
			got, err := (CITextBackend{Backend: backend}).Generate(ctx, "classify", "failure")
			if err != nil {
				t.Fatalf("Generate() error = %v, want nil past 20s under 1m budget", err)
			}
			if !strings.Contains(got, `"outcome":"source"`) {
				t.Fatalf("Generate() = %q, want classification JSON", got)
			}
			if backend.gotReq.MaxTurns != 0 || backend.gotReq.TurnTimeout != 0 || backend.gotReq.MaxDuration != 0 {
				t.Fatalf("gotReq MaxTurns=%d TurnTimeout=%v MaxDuration=%v, want all 0",
					backend.gotReq.MaxTurns, backend.gotReq.TurnTimeout, backend.gotReq.MaxDuration)
			}
		})
	})

	t.Run("outer cancellation stops Generate", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			timer := time.AfterFunc(5*time.Second, cancel)
			defer timer.Stop()
			backend := &slowCITestBackend{duration: 35 * time.Second}
			if _, err := (CITextBackend{Backend: backend}).Generate(ctx, "classify", "failure"); !errors.Is(err, context.Canceled) {
				t.Fatalf("Generate() error = %v, want context.Canceled", err)
			}
		})
	})
}
