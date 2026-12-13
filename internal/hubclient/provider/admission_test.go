package provider

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/digitaldrywood/detent/internal/providercapacity"
	"github.com/digitaldrywood/detent/internal/runner"
	"github.com/digitaldrywood/detent/internal/tracker"
)

func TestValidateStart(t *testing.T) {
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
		MaxConcurrent:      2,
		Availability:       "available",
		ObservedAt:         now,
	}

	reject := func(err error) error {
		return errors.Join(runner.ErrExecutionAuthorityUnavailable, err)
	}

	for _, test := range []struct {
		name        string
		reservation *providercapacity.Reservation
		identity    tracker.NativeExecutionIdentity
		reports     []providercapacity.Report
		noSource    bool
		wantErr     bool
		wantCode    string
	}{
		{
			name: "non-catalog antigravity explicit stage model",
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
				Report:      antigravityReport,
			},
			identity: tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			reports:  []providercapacity.Report{antigravityReport},
		},
		{
			name: "non-catalog claude explicit stage model",
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "plan", Backend: "claude", Model: "claude-fable-5-2"},
				Report:      claudeReport,
			},
			identity: tracker.NativeExecutionIdentity{Role: "plan", Backend: "claude", Model: "claude-fable-5-2"},
			reports:  []providercapacity.Report{claudeReport},
		},
		{
			name: "different model on same role backend and account succeeds",
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
				Report:      antigravityReport,
			},
			identity: tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-high"},
			reports:  []providercapacity.Report{antigravityReport},
		},
		{
			name: "role mismatch rejected",
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
				Report:      antigravityReport,
			},
			identity: tracker.NativeExecutionIdentity{Role: "rework", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			reports:  []providercapacity.Report{antigravityReport},
			wantErr:  true,
			wantCode: "provider_identity_mismatch_role",
		},
		{
			name: "backend mismatch rejected",
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
				Report:      antigravityReport,
			},
			identity: tracker.NativeExecutionIdentity{Role: "code", Backend: "claude", Model: "gemini-4-neon-medium"},
			reports:  []providercapacity.Report{antigravityReport, claudeReport},
			wantErr:  true,
			wantCode: "provider_identity_mismatch_backend",
		},
		{
			name: "account alias change rejected",
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
				Report:      antigravityReport,
			},
			identity: tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			reports: func() []providercapacity.Report {
				changed := antigravityReport
				changed.AccountAlias = "other"
				return []providercapacity.Report{changed}
			}(),
			wantErr: true,
		},
		{
			name: "shared account alias change rejected",
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "plan", Backend: "claude", Model: "claude-fable-5-2"},
				Report:      claudeReport,
			},
			identity: tracker.NativeExecutionIdentity{Role: "plan", Backend: "claude", Model: "claude-fable-5-2"},
			reports: func() []providercapacity.Report {
				changed := claudeReport
				changed.SharedAccountAlias = "other-team"
				return []providercapacity.Report{changed}
			}(),
			wantErr: true,
		},
		{
			name: "decreased max_concurrent rejected",
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
				Report:      antigravityReport,
			},
			identity: tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			reports: func() []providercapacity.Report {
				decreased := antigravityReport
				decreased.MaxConcurrent = 1
				return []providercapacity.Report{decreased}
			}(),
			wantErr: true,
		},
		{
			name: "missing report source rejected",
			reservation: &providercapacity.Reservation{
				Requirement: providercapacity.Requirement{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
				Report:      antigravityReport,
			},
			identity: tracker.NativeExecutionIdentity{Role: "code", Backend: "antigravity", Model: "gemini-4-neon-medium"},
			noSource: true,
			wantErr:  true,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			var source func(context.Context) ([]providercapacity.Report, error)
			if !test.noSource {
				source = func(context.Context) ([]providercapacity.Report, error) { return test.reports, nil }
			}
			err := ValidateStart(t.Context(), test.reservation, test.identity, source, reject)
			if !test.wantErr {
				if err != nil {
					t.Fatalf("ValidateStart() error = %v, want nil", err)
				}
				return
			}
			if !errors.Is(err, runner.ErrExecutionAuthorityUnavailable) {
				t.Fatalf("ValidateStart() error = %v, want ErrExecutionAuthorityUnavailable", err)
			}
			if test.wantCode != "" {
				var mismatch *IdentityMismatchError
				if !errors.As(err, &mismatch) || mismatch.DiagnosticCode() != test.wantCode {
					t.Fatalf("ValidateStart() mismatch = %v, want diagnostic code %q", err, test.wantCode)
				}
			}
		})
	}
}
