package claimapi

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/hubserver/claimstore"
	"github.com/digitaldrywood/detent/internal/hubserver/corestore"
	"github.com/digitaldrywood/detent/internal/hubserver/hubapi"
	"github.com/digitaldrywood/detent/internal/hubserver/runnerstore"
	"github.com/digitaldrywood/detent/internal/hubserver/tenantstore"
	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runnerauth"
	"github.com/digitaldrywood/detent/internal/tracker"
)

type fakeProviderStore struct {
	tenantstore.Writer
	checks       runnerauth.LocalChecks
	checksErr    error
	reports      []providercapacity.Report
	declarations []providercapacity.Declaration
	capacity     runnerstore.ProviderAccountCapacity
	onLock       func(runnerstore.ProviderAccountKey) runnerstore.ProviderAccountCapacity
	used         int
	usageCalls   int
	reservation  *claimstore.ProviderReservation
}

func (f *fakeProviderStore) RunnerLocalChecks(context.Context, string, tracker.ProjectID) (runnerauth.LocalChecks, error) {
	if f.checksErr != nil {
		return runnerauth.LocalChecks{}, f.checksErr
	}
	return f.checks, nil
}

func (f *fakeProviderStore) RunnerProviderReports(context.Context, string) ([]providercapacity.Report, error) {
	return f.reports, nil
}

func (f *fakeProviderStore) ProviderCapacityDeclarations(context.Context) ([]providercapacity.Declaration, error) {
	return f.declarations, nil
}

func (f *fakeProviderStore) LockRunnerProviderAccount(_ context.Context, key runnerstore.ProviderAccountKey, _ time.Time) (runnerstore.ProviderAccountCapacity, error) {
	if f.onLock != nil {
		return f.onLock(key), nil
	}
	return f.capacity, nil
}

func (f *fakeProviderStore) ProviderReservationUsage(context.Context, providercapacity.Report, string, string, time.Time) (int, error) {
	f.usageCalls++
	return f.used, nil
}

func (f *fakeProviderStore) ProviderReservation(context.Context, tracker.LeaseID) (claimstore.ProviderReservation, error) {
	if f.reservation == nil {
		return claimstore.ProviderReservation{}, corestore.ErrNotFound
	}
	return *f.reservation, nil
}

func (f *fakeProviderStore) ListProviderOutages(context.Context) ([]providercapacity.Outage, error) {
	return nil, nil
}

func (f *fakeProviderStore) ListProviderOutagesByLease(context.Context, string, int64) ([]providercapacity.Outage, error) {
	return nil, nil
}

func (f *fakeProviderStore) MatchingProviderOutageForReport(context.Context, providercapacity.Report) (providercapacity.Outage, bool, error) {
	return providercapacity.Outage{}, false, nil
}

func TestSelectTenantProviderRequirement(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	antigravityReport := providercapacity.Report{
		Provider:      "antigravity",
		Backend:       "antigravity",
		AccountAlias:  "work",
		Models:        []string{"provider_default"},
		MaxConcurrent: 2,
		Availability:  "unknown",
		ObservedAt:    now,
	}
	claudeReport := providercapacity.Report{
		Provider:           "anthropic",
		Backend:            "claude",
		AccountAlias:       "work",
		SharedAccountAlias: "team",
		Models:             []string{"provider_default"},
		MaxConcurrent:      1,
		Availability:       "available",
		ObservedAt:         now,
	}

	for _, test := range []struct {
		name        string
		store       *fakeProviderStore
		requirement providercapacity.Requirement
		wantCode    string
	}{
		{
			name: "non-catalog antigravity explicit stage model reserves without provider_default remapping",
			store: &fakeProviderStore{
				checksErr: corestore.ErrNotFound,
				reports:   []providercapacity.Report{antigravityReport},
				capacity:  runnerstore.ProviderAccountCapacity{SelectedReport: true, MaxConcurrent: 2},
				used:      1,
			},
			requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
		},
		{
			name: "non-catalog claude explicit stage model reserves without provider_default remapping",
			store: &fakeProviderStore{
				checksErr: corestore.ErrNotFound,
				reports:   []providercapacity.Report{claudeReport},
				capacity:  runnerstore.ProviderAccountCapacity{SelectedReport: true, MaxConcurrent: 1},
				used:      0,
			},
			requirement: providercapacity.Requirement{Role: "plan", Backend: "claude", Model: "claude-fable-5-2"},
		},
		{
			name: "shared account max_concurrent enforcement refuses with provider_capacity",
			store: &fakeProviderStore{
				checksErr: corestore.ErrNotFound,
				reports:   []providercapacity.Report{claudeReport},
				capacity:  runnerstore.ProviderAccountCapacity{SelectedReport: true, MaxConcurrent: 1},
				used:      1,
			},
			requirement: providercapacity.Requirement{Role: "plan", Backend: "claude", Model: "claude-fable-5-2"},
			wantCode:    "provider_capacity",
		},
		{
			name: "signed-out backend refuses with provider_incompatible",
			store: &fakeProviderStore{
				checks: runnerauth.LocalChecks{
					BackendSignIn: []runnerauth.BackendSignIn{{ID: "antigravity", Status: runnerauth.BackendSignInFailed}},
				},
				reports:  []providercapacity.Report{antigravityReport},
				capacity: runnerstore.ProviderAccountCapacity{SelectedReport: true, MaxConcurrent: 2},
			},
			requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			wantCode:    "provider_incompatible",
		},
		{
			name: "absent backend refuses with provider_incompatible",
			store: &fakeProviderStore{
				checksErr: corestore.ErrNotFound,
				reports:   []providercapacity.Report{antigravityReport},
				capacity:  runnerstore.ProviderAccountCapacity{SelectedReport: true, MaxConcurrent: 2},
			},
			requirement: providercapacity.Requirement{Role: "plan", Backend: "claude", Model: "claude-fable-5-2"},
			wantCode:    "provider_incompatible",
		},
		{
			name: "declaration alias change between selection and lock refuses without reserving retired pool",
			store: func() *fakeProviderStore {
				store := &fakeProviderStore{
					checksErr: corestore.ErrNotFound,
					reports: []providercapacity.Report{{
						Provider:     "openai",
						Backend:      "codex",
						AccountAlias: "runner-a",
						Models:       []string{"provider_default"},
						Availability: "unknown",
						ObservedAt:   now,
					}},
					declarations: []providercapacity.Declaration{{
						Provider:           "openai",
						Backend:            "codex",
						AccountAlias:       "team-codex",
						SharedAccountAlias: "retired-pool",
						MaxConcurrent:      1,
					}},
				}
				store.onLock = func(key runnerstore.ProviderAccountKey) runnerstore.ProviderAccountCapacity {
					if key.SharedAccountAlias == "retired-pool" {
						store.declarations[0].SharedAccountAlias = "active-pool"
						return runnerstore.ProviderAccountCapacity{SelectedReport: false}
					}
					return runnerstore.ProviderAccountCapacity{SelectedReport: true, MaxConcurrent: 1}
				}
				return store
			}(),
			requirement: providercapacity.Requirement{Role: "code", Backend: "codex", Model: "sol"},
			wantCode:    "provider_incompatible",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got, err := SelectTenantProviderRequirement(t.Context(), test.store, "runner_1", "prj_1", test.requirement, now)
			if test.wantCode == "" {
				if err != nil {
					t.Fatalf("SelectTenantProviderRequirement() error = %v", err)
				}
				if got.Requirement != test.requirement {
					t.Fatalf("reservation requirement = %+v, want %+v", got.Requirement, test.requirement)
				}
				return
			}
			var nativeErr *hubapi.NativeError
			if !errors.As(err, &nativeErr) || nativeErr.Code != test.wantCode {
				t.Fatalf("SelectTenantProviderRequirement() error = %v, want code %q", err, test.wantCode)
			}
			if got.Report.SharedAccountAlias == "retired-pool" || test.wantCode == "provider_incompatible" && test.store.usageCalls != 0 {
				t.Fatalf("stale refusal reserved or counted usage: reservation=%+v usageCalls=%d", got, test.store.usageCalls)
			}
		})
	}
}

func TestValidateTenantProviderAttempt(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	antigravityReport := providercapacity.Report{
		Provider:      "antigravity",
		Backend:       "antigravity",
		AccountAlias:  "work",
		Models:        []string{"provider_default"},
		MaxConcurrent: 2,
		Availability:  "unknown",
		ObservedAt:    now,
	}
	reservation := claimstore.ProviderReservation{
		LeaseID: "lease_1",
		Reservation: providercapacity.Reservation{
			Requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			Report:      antigravityReport,
			Reason:      "Current provider account capacity is available",
		},
	}

	for _, test := range []struct {
		name     string
		reports  []providercapacity.Report
		used     int
		identity *tracker.NativeExecutionIdentity
		wantCode string
	}{
		{
			name:     "explicit stage model matches reservation without provider_default remapping",
			reports:  []providercapacity.Report{antigravityReport},
			used:     2,
			identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
		},
		{
			name:     "different model on same role backend and account succeeds",
			reports:  []providercapacity.Report{antigravityReport},
			used:     1,
			identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-high"},
		},
		{
			name:     "backend mismatch refuses with provider_incompatible",
			reports:  []providercapacity.Report{antigravityReport},
			used:     1,
			identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "claude", Model: "gemini-4-neon-medium"},
			wantCode: "provider_incompatible",
		},
		{
			name:     "role mismatch refuses with provider_incompatible",
			reports:  []providercapacity.Report{antigravityReport},
			used:     1,
			identity: &tracker.NativeExecutionIdentity{Role: "rework", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			wantCode: "provider_incompatible",
		},
		{
			name: "account change refuses with provider_incompatible",
			reports: func() []providercapacity.Report {
				changed := antigravityReport
				changed.AccountAlias = "other"
				return []providercapacity.Report{changed}
			}(),
			used:     1,
			identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			wantCode: "provider_incompatible",
		},
		{
			name:     "max_concurrent exceeded refuses with provider_capacity",
			reports:  []providercapacity.Report{antigravityReport},
			used:     3,
			identity: &tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			wantCode: "provider_capacity",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			store := &fakeProviderStore{
				reservation: &reservation,
				reports:     test.reports,
				used:        test.used,
			}
			err := ValidateTenantProviderAttempt(t.Context(), store, "runner_1", tracker.NativeRunData{LeaseID: "lease_1", Identity: test.identity}, now)
			if test.wantCode == "" {
				if err != nil {
					t.Fatalf("ValidateTenantProviderAttempt() error = %v", err)
				}
				return
			}
			var nativeErr *hubapi.NativeError
			if !errors.As(err, &nativeErr) || nativeErr.Code != test.wantCode {
				t.Fatalf("ValidateTenantProviderAttempt() error = %v, want code %q", err, test.wantCode)
			}
		})
	}
}
